package postgres_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/adapters/s3"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/normalization"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// BenchmarkRoutedBlobStage1 measures the normalization and canonical publication
// portion of Stage 1 for fresh records. It uses a real migrated PostgreSQL,
// the S3 adapter against a conditional-write HTTP endpoint, and fixed delays
// of 1 ms per measured pgx exchange and 5 ms per S3 request. Acceptance,
// plugin transport and subsequent retrieval derivation are outside the timer.
func BenchmarkRoutedBlobStage1(b *testing.B) {
	ctx := b.Context()
	pool := adapterPool(b, ctx)
	trace := &routedBenchTrace{}
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = trace
	cfg.MaxConns = 1
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		b.Fatal(err)
	}
	defer traced.Close()
	if err := traced.Ping(ctx); err != nil {
		b.Fatal(err)
	}

	var calls atomic.Int64
	objects := map[string][]byte{}
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		<-time.After(5 * time.Millisecond)
		switch r.Method {
		case http.MethodPut:
			raw, err := io.ReadAll(r.Body)
			sum := sha256.Sum256(raw)
			checksum := base64.StdEncoding.EncodeToString(sum[:])
			if err != nil || r.Header.Get("If-None-Match") != "*" || r.Header.Get("X-Amz-Checksum-Sha256") != checksum {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if _, exists := objects[r.URL.Path]; exists {
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
			objects[r.URL.Path] = raw
			w.Header().Set("X-Amz-Checksum-Sha256", checksum)
		case http.MethodGet:
			mu.Lock()
			raw, exists := objects[r.URL.Path]
			mu.Unlock()
			if !exists {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", fmt.Sprint(len(raw)))
			_, _ = w.Write(raw)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()
	blobs := s3.New(s3.Config{Endpoint: srv.URL, AccessKey: "example", SecretKey: "example", Bucket: "objects"})
	const mediaType = "image/png"
	manifestPath := filepath.Join(b.TempDir(), plugins.ManifestFile)
	if err := os.WriteFile(manifestPath, []byte("id: example.images\nversion: 1.0.0\ncompatibility:\n  engine: \">=0.1.0 <0.3.0\"\n  plugin_api: \">=0.22.0 <0.23.0\"\ncontributions:\n  normalizer:\n    media_types: [image/png]\n"), 0o600); err != nil {
		b.Fatal(err)
	}
	pin, err := plugins.LoadPin(plugins.PinConfig{Manifest: manifestPath, Endpoint: srv.URL, Routes: []plugins.RouteConfig{{MediaType: mediaType}}})
	if err != nil {
		b.Fatal(err)
	}
	set, err := plugins.NewPinSet([]*plugins.Pin{pin})
	if err != nil {
		b.Fatal(err)
	}
	live, err := plugins.NewLive("", set)
	if err != nil {
		b.Fatal(err)
	}
	corpora := postgres.Store{Pool: pool}
	materialization := postgres.MaterializationStore{Pool: traced}
	normalizations := postgres.NormalizationStore{Pool: traced, Blobs: blobs}
	uploads := postgres.UploadStore{Pool: traced}
	contents := content.Service{Corpora: corpora, Submissions: postgres.SubmissionStore{Pool: pool}, Materialization: materialization, Normalizations: normalizations, Supersession: normalizations, BlobSource: uploads, Blobs: blobs, Routes: live}
	normalizer := normalization.Service{Content: contents, Store: normalizations, Signer: staticSigner{}, Plugin: routedBenchPlugin{}, Pin: live}

	org := fmt.Sprintf("benchmark-routed-blob-%d", time.Now().UnixNano())
	c, _, err := corpora.Create(ctx, org, corpus.CreateInput{Key: "photos", Name: "Photos"})
	if err != nil {
		b.Fatal(err)
	}
	scope := corpus.Scope{Organization: org, Actions: []string{"content:write"}, Corpora: []string{"*"}}
	input := content.Blob{Key: "uploads/image", SHA256: content.Hash([]byte("immutable input fixture")), Size: 23}
	if _, err := pool.Exec(ctx, `INSERT INTO verified_blobs(organization,blob_id,object_key,sha256,byte_length,media_type) VALUES($1,'image',$2,$3,$4,$5)`, org, input.Key, input.SHA256, input.Size, mediaType); err != nil {
		b.Fatal(err)
	}

	samples := make([]time.Duration, b.N)
	var pg, updates, s3Calls int64
	b.ResetTimer()
	for i := range b.N {
		b.StopTimer()
		key := fmt.Sprint(i)
		receipt, err := contents.Accept(ctx, scope, content.Command{Key: key, Source: content.Source{CorpusID: c.ID, Namespace: "photos", RecordKey: key}, Content: content.Text{Kind: "blob", BlobID: "image", MediaType: mediaType}})
		if err != nil {
			b.Fatal(err)
		}
		// Use fresh object keys for each observation so cross-document
		// deduplication doesn't hide the per-receipt manifest replay.
		normalizer.Plugin = routedBenchPlugin{caption: "Harbour lights " + key}
		trace.exchanges, trace.updates = 0, 0
		calls.Store(0)
		b.StartTimer()
		start := time.Now()
		stage := &content.Stage1Normalization{}
		err = contents.MaterializeStage1(ctx, org, receipt.ID, stage)
		if errors.Is(err, content.ErrNormalizationPending) {
			if err = normalizer.NormalizeStage1(ctx, org, receipt.ID, stage); err == nil {
				err = contents.MaterializeStage1(ctx, org, receipt.ID, stage)
			}
		}
		samples[i] = time.Since(start)
		b.StopTimer()
		if err != nil {
			b.Fatal(err)
		}
		pg += trace.exchanges
		updates += trace.updates
		s3Calls += calls.Load()
	}
	slices.Sort(samples)
	b.ReportMetric(float64(samples[(b.N*50-1)/100])/float64(time.Millisecond), "p50_ms")
	b.ReportMetric(float64(samples[(b.N*95-1)/100])/float64(time.Millisecond), "p95_ms")
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "docs/s")
	b.ReportMetric(float64(pg)/float64(b.N), "pg_RTT/doc")
	b.ReportMetric(float64(updates)/float64(b.N), "receipt_updates/doc")
	b.ReportMetric(float64(s3Calls)/float64(b.N), "s3_RPC/doc")
}

type routedBenchPlugin struct{ caption string }

func (routedBenchPlugin) CheckDiscovery(context.Context, *plugins.Pin) error { return nil }

func (p routedBenchPlugin) Normalize(_ context.Context, _ *plugins.Pin, _ []byte, oc plugins.OutputContext) (plugins.NormalizerResponse, error) {
	return plugins.NormalizerResponse{Manifest: content.Manifest{Parts: []content.Part{
		{Key: "image", Role: "image", Content: content.Text{Kind: "blob", BlobID: oc.Input.BlobID, MediaType: oc.Input.MediaType}},
		{Key: "caption", Role: "caption", ParentKey: "image", Content: content.Text{Kind: "text", Text: p.caption}},
	}}}, nil
}

type routedBenchTrace struct {
	exchanges, updates int64
}

type routedBenchSQLKey struct{}

func (t *routedBenchTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	t.exchanges++
	<-time.After(time.Millisecond)
	return context.WithValue(ctx, routedBenchSQLKey{}, data.SQL)
}

func (t *routedBenchTrace) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	t.observe(ctx.Value(routedBenchSQLKey{}).(string), data.CommandTag.RowsAffected())
}

func (t *routedBenchTrace) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	t.exchanges++
	<-time.After(time.Millisecond)
	return ctx
}

func (t *routedBenchTrace) TraceBatchQuery(_ context.Context, _ *pgx.Conn, data pgx.TraceBatchQueryData) {
	t.observe(data.SQL, data.CommandTag.RowsAffected())
}

func (*routedBenchTrace) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

func (t *routedBenchTrace) observe(sql string, rows int64) {
	if strings.HasPrefix(strings.TrimSpace(sql), "UPDATE ingestion_receipts ") {
		t.updates += rows
	}
}
