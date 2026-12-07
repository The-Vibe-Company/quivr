package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	s3store "github.com/The-Vibe-Company/quivr/internal/adapters/s3"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// BenchmarkCommitIngestionOffloaded runs fresh 64-Record commits against real
// PostgreSQL and the production S3 client. It injects 1 ms at each traced SQL
// exchange (including one per pgx batch) and 5 ms per HTTP request. One untimed
// group warms the statements and connections before sampling fresh metadata.
func BenchmarkCommitIngestionOffloaded(b *testing.B) {
	ctx := b.Context()
	pool := queueWorkPool(b, ctx)
	if err := Migrate(ctx, pool); err != nil {
		b.Fatal(err)
	}
	const org = "offloaded-commit"
	seedQueueCorpus(b, ctx, pool, org)
	if _, err := pool.Exec(ctx, `
INSERT INTO version_metadata_compaction(enabled) VALUES(true);
INSERT INTO projection_generations(id,collection,profile_version,active)
VALUES('fixture-generation','fixture','1',true)`); err != nil {
		b.Fatal(err)
	}
	generation, err := (ProjectionStore{Pool: pool}).Generation(ctx, org, "corpus")
	if err != nil {
		b.Fatal(err)
	}
	trace := &offloadCommitTrace{}
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = trace
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		b.Fatal(err)
	}
	defer traced.Close()

	objects := &versionObjectServer{data: map[string][]byte{}}
	type rpcInterval struct{ start, end time.Time }
	var mu sync.Mutex
	var calls []rpcInterval
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		if !offloadBenchmarkDelay(r.Context(), 5*time.Millisecond) {
			return
		}
		objects.ServeHTTP(w, r)
		mu.Lock()
		calls = append(calls, rpcInterval{start, time.Now()})
		mu.Unlock()
	}))
	defer server.Close()
	blobs := s3store.New(s3store.Config{Endpoint: server.URL, Bucket: "versions", AccessKey: "fixture", SecretKey: "fixture"})
	store := MaterializationStore{Pool: traced, Blobs: blobs}

	var samples []time.Duration
	var trips, rpcs, waves int
	b.StopTimer()
	for group := 0; group <= b.N; group++ {
		entries := make([]content.IngestionCommit, content.MaxIngestionCommitGroup)
		for i := range entries {
			key := fmt.Sprintf("document-%d-%d", group, i)
			cmd := content.Command{
				Key: key, Source: content.Source{CorpusID: "corpus", Namespace: "articles", RecordKey: key},
				Content:    content.Text{Kind: "text", Text: "A ferry crosses the harbor."},
				Provenance: map[string]any{"batch": group, "source": i % 56, "details": strings.Repeat("imported report ", 60)},
				Extensions: content.Extensions{"example.editorial": {
					SchemaVersion: "1", Data: map[string]any{"key": key, "notes": strings.Repeat("ferry arrival ", 150)},
				}},
			}
			entries[i] = offloadedCommitEntry(b, ctx, pool, org, cmd, generation)
		}
		trace.trips = 0
		mu.Lock()
		calls = calls[:0]
		mu.Unlock()
		if group > 0 {
			b.StartTimer()
		}
		start := time.Now()
		outcomes := store.CommitIngestion(ctx, entries)
		elapsed := time.Since(start)
		if group > 0 {
			b.StopTimer()
		}
		if err := errors.Join(outcomes...); err != nil {
			b.Fatal(err)
		}
		var offloaded int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM record_versions WHERE organization=$1
 AND provenance_blob_id IS NOT NULL AND extensions_blob_id IS NOT NULL`, org).Scan(&offloaded); err != nil || offloaded != (group+1)*len(entries) {
			b.Fatalf("offloaded %d Versions after group %d: %v", offloaded, group, err)
		}
		if group == 0 {
			continue
		}
		samples = append(samples, elapsed)
		trips += trace.trips
		mu.Lock()
		rpcs += len(calls)
		// The longest sequence of non-overlapping requests counts waves
		// with a full slot of network latency on the critical path.
		slices.SortFunc(calls, func(a, b rpcInterval) int { return a.end.Compare(b.end) })
		var lastEnd time.Time
		for _, call := range calls {
			if !call.start.Before(lastEnd) {
				waves++
				lastEnd = call.end
			}
		}
		mu.Unlock()
	}
	slices.Sort(samples)
	b.ReportMetric(float64(samples[(len(samples)-1)/2].Nanoseconds())/1e6, "ms/p50")
	b.ReportMetric(float64(samples[(len(samples)*95+99)/100-1].Nanoseconds())/1e6, "ms/p95")
	b.ReportMetric(float64(trips)/float64(b.N), "pg-rtt/batch")
	b.ReportMetric(float64(rpcs)/float64(b.N), "blob-rpc/batch")
	b.ReportMetric(float64(waves)/float64(b.N), "blob-waves/batch")
}

func offloadedCommitEntry(t testing.TB, ctx context.Context, pool *pgxpool.Pool, org string, cmd content.Command, generation content.Generation) content.IngestionCommit {
	t.Helper()
	r, err := (SubmissionStore{Pool: pool}).Accept(ctx, corpus.Scope{Organization: org}, cmd)
	if err != nil {
		t.Fatal(err)
	}
	work, _, err := (MaterializationStore{Pool: pool}).Work(ctx, org, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	version := content.Version{ID: work.VersionID, RecordID: work.RecordID, Manifest: content.ManifestFor(cmd)}
	seg, err := content.PluginSegmentation(org, version, "plugin:example.tokenizer@1", json.RawMessage(`{}`), []content.SegmentInput{
		{PartKey: version.Manifest.Parts[0].Key, End: len([]rune(cmd.Content.Text))},
	})
	if err != nil {
		t.Fatal(err)
	}
	blob := content.Blob{Key: "fixture/text", SHA256: content.Hash([]byte(cmd.Content.Text)), Size: int64(len(cmd.Content.Text))}
	return content.IngestionCommit{Context: ctx, Kind: content.CommitPublication, Organization: org, RecordID: work.RecordID,
		Publication: content.PublicationCommit{Work: work, Publication: content.Publication{Normalized: blob}, Segmentation: seg, Generation: generation}}
}

type offloadCommitTrace struct{ trips int }

func (t *offloadCommitTrace) exchange(ctx context.Context) context.Context {
	t.trips++
	offloadBenchmarkDelay(ctx, time.Millisecond)
	return ctx
}

func (t *offloadCommitTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return t.exchange(ctx)
}

func (*offloadCommitTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (t *offloadCommitTrace) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	return t.exchange(ctx)
}

func (*offloadCommitTrace) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}
func (*offloadCommitTrace) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData)     {}

func offloadBenchmarkDelay(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}
