package postgres_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/pluginhttp"
	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/normalization"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/jackc/pgx/v5/pgxpool"
)

type verifiedSource struct{ blob content.VerifiedBlob }

func (v verifiedSource) VerifiedBlob(context.Context, string, string) (content.VerifiedBlob, error) {
	return v.blob, nil
}

type objectMemory struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func (m *objectMemory) Put(_ context.Context, org string, data []byte) (content.Blob, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b := content.Blob{Key: content.Hash([]byte(org)) + "/sha256/" + content.Hash(data), SHA256: content.Hash(data), Size: int64(len(data))}
	m.objects[b.Key] = data
	return b, nil
}
func (m *objectMemory) Read(_ context.Context, b content.Blob) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.objects[b.Key]
	if !ok {
		return nil, content.ErrArtifactMissing
	}
	return data, nil
}

type staticSigner struct{}

func (staticSigner) PresignGet(_ context.Context, key string, ttl time.Duration) (string, time.Time, error) {
	return "http://objects.invalid/" + key, time.Now().Add(ttl), nil
}

// TestNormalizationRerunsConvergeOnOnePublishedManifest re-runs and races the
// normalization and publication steps of one routed Blob Version, like a
// worker restarted mid-workflow, against the real canonical store: one
// recorded output, one published Version carrying normalization provenance.
func TestNormalizationRerunsConvergeOnOnePublishedManifest(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := adapterPool(t, ctx)
	run := time.Now().UTC().Format("20060102T150405.000000000")
	org := "adapter-normalization-" + run
	scope := corpus.Scope{Organization: org, Actions: []string{"corpora:write", "content:write", "content:read"}, Corpora: []string{"*"}}
	c, _, err := (corpus.Service{Store: postgres.Store{Pool: pool}}).Create(ctx, scope, corpus.CreateInput{Key: "normalization", Name: "Normalization"})
	if err != nil {
		t.Fatal(err)
	}

	manifestPath := filepath.Join(t.TempDir(), plugins.ManifestFile)
	if err := os.WriteFile(manifestPath, []byte("id: acme.markdown\nversion: 1.0.0\ncompatibility:\n  engine: \">=0.1.0 <0.3.0\"\n  plugin_api: \">=0.1.0 <0.2.0\"\ncontributions:\n  normalizer:\n    media_types: [text/markdown]\nextensions:\n  acme.markdown.outline:\n    \"1\": {type: object, properties: {heading_count: {type: integer}}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	var digest atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v0/discovery" {
			_ = json.NewEncoder(w).Encode(map[string]any{"plugin_api": "0.1.0", "plugin": map[string]any{"id": "acme.markdown", "version": "1.0.0"}, "manifest_digest": digest.Load(), "contributions": []string{"normalizer"}})
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		calls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"manifest": map[string]any{"kind": "manifest", "parts": []any{
			map[string]any{"key": "title", "role": "title", "content": map[string]any{"kind": "text", "text": "Lighthouse guide"}},
			map[string]any{"key": "section-1", "role": "section", "content": map[string]any{"kind": "text", "text": "The keeper lights the lamp."}},
		}}, "extensions": map[string]any{"acme.markdown.outline": map[string]any{"schema_version": "1", "data": map[string]any{"heading_count": 1}}}})
	}))
	defer server.Close()
	pin, err := plugins.LoadPin(plugins.PinConfig{Manifest: manifestPath, Endpoint: server.URL, Routes: []plugins.RouteConfig{{MediaType: "text/markdown"}}})
	if err != nil {
		t.Fatal(err)
	}
	digest.Store(pin.ManifestDigest)

	input := []byte("# Lighthouse guide\n\nThe keeper lights the lamp.")
	blob := content.VerifiedBlob{ID: "blob_" + run, MediaType: "text/markdown", Blob: content.Blob{Key: "inputs/" + run, SHA256: content.Hash(input), Size: int64(len(input))}}
	store := contentStores(pool)
	objects := &objectMemory{objects: map[string][]byte{}}
	contents := content.Service{Submissions: store, Receipts: store, RecordStore: store, Versions: store, Materialization: store, Catalog: store, Blobs: objects, BlobSource: verifiedSource{blob}, Relations: store, Routes: liveOf(t, pin), Normalizations: store}
	receipt, err := contents.Accept(ctx, scope, content.Command{Key: "routed-" + run, Source: content.Source{CorpusID: c.ID, Namespace: "docs", RecordKey: "guide"}, Content: content.Text{Kind: "blob", BlobID: blob.ID, MediaType: "text/markdown"}})
	if err != nil {
		t.Fatal(err)
	}
	normalizer := normalization.Service{Content: contents, Store: store, Signer: staticSigner{}, Plugin: pluginhttp.Normalizer{}, Pin: liveOf(t, pin)}

	// Publication before normalization waits; it never publishes the source Blob Part.
	if err := contents.Materialize(ctx, org, receipt.ID); err == nil {
		t.Fatal("published before normalization")
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); errs <- normalizer.Normalize(ctx, org, receipt.ID) }()
	}
	wg.Wait()
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := normalizer.Normalize(ctx, org, receipt.ID); err != nil {
				errs <- err
				return
			}
			errs <- contents.Materialize(ctx, org, receipt.ID)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	var rows, versions int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM normalizations WHERE organization=$1", org).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM record_versions WHERE organization=$1", org).Scan(&versions); err != nil {
		t.Fatal(err)
	}
	if rows != 1 || versions != 1 {
		t.Fatalf("normalizations %d, versions %d", rows, versions)
	}
	resolved, err := contents.Receipt(ctx, scope, receipt.ID)
	if err != nil || resolved.Outcome != "created" {
		t.Fatalf("receipt %+v %v", resolved, err)
	}
	v, err := contents.Version(ctx, scope, resolved.RecordID, resolved.VersionID)
	if err != nil {
		t.Fatal(err)
	}
	if v.SourceMediaType != "text/markdown" {
		t.Fatalf("normalized Version source media type = %q, want text/markdown", v.SourceMediaType)
	}
	if len(v.Manifest.Parts) != 2 || v.Manifest.Parts[1].Content.Text != "The keeper lights the lamp." {
		t.Fatalf("published manifest %+v", v.Manifest)
	}
	n, _ := v.Provenance["normalization"].(map[string]any)
	recorded, _, _ := store.Normalized(ctx, org, resolved.VersionID)
	if n["invocation_id"] != recorded.Provenance.InvocationID || n["input_sha256"] != blob.Blob.SHA256 || n["plugin_id"] != "acme.markdown" {
		t.Fatalf("provenance %+v, recorded %+v", v.Provenance, recorded)
	}
	// The plugin's extensions are recorded once and published on the Version.
	if ext, ok := v.Extensions["acme.markdown.outline"]; !ok || ext.SchemaVersion != "1" || ext.Data["heading_count"] != float64(1) {
		t.Fatalf("published extensions %+v", v.Extensions)
	}
	if recorded.Extensions["acme.markdown.outline"].Data["heading_count"] != float64(1) {
		t.Fatalf("recorded extensions %+v", recorded.Extensions)
	}
	if ids, _ := v.Provenance["source_blob_ids"].([]any); len(ids) != 1 || ids[0] != blob.ID {
		t.Fatalf("source provenance %+v", v.Provenance)
	}
	if calls.Load() < 1 {
		t.Fatal("the plugin was never invoked")
	}
}

type readCountingBlobs struct {
	inner *objectMemory
	reads atomic.Int32
	puts  atomic.Int32
}

func (b *readCountingBlobs) Put(ctx context.Context, org string, data []byte) (content.Blob, error) {
	b.puts.Add(1)
	return b.inner.Put(ctx, org, data)
}

func (b *readCountingBlobs) Read(ctx context.Context, blob content.Blob) ([]byte, error) {
	b.reads.Add(1)
	return b.inner.Read(ctx, blob)
}

func seedNormalizationVersion(t *testing.T, ctx context.Context, pool *pgxpool.Pool, org, recordID, versionID string) {
	t.Helper()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO corpora(organization,id,request_key,canonical_request,name,retrieval)
 VALUES($1,'corpus','corpus',decode('','hex'),'Normalization fixture','{}')`, org)
	exec(`INSERT INTO content_blobs(organization,blob_id,object_key,sha256,byte_length)
 VALUES($1,'blob','normalization-fixture','normalization-fixture',1)`, org)
	exec(`INSERT INTO records(organization,id,corpus_id,namespace,record_key)
 VALUES($1,$2,'corpus','normalization',$2)`, org, recordID)
	exec(`INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,source_position,
 text_blob_id,manifest_blob_id,provenance,baseline_ready,quarantined,processing,enrichment_state)
 VALUES($1,$2,$3,'first',$2,1,'','blob','blob','{}',true,false,'idle','idle')`, org, versionID, recordID)
}

// TestSaveNormalizedFirstWriteMatchesRead owns the fast path: the first write
// returns exactly what a later Normalized read returns, without a Blobs.Read.
func TestSaveNormalizedFirstWriteMatchesRead(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := adapterPool(t, ctx)
	run := time.Now().UTC().Format("20060102T150405.000000000")
	media := &content.NormalizedMedia{
		Parts: []content.BlobPartFacts{{PartKey: "body", Width: 640, Height: 480, ExifOrientation: 6, OrientationNormalized: true}},
		Derivatives: []content.Derivative{{
			PartKey: "body", Kind: content.DerivativeImageRendition, Variant: content.VariantThumbnail,
			MediaType: "image/png", Width: 160, Height: 120,
			Blob: content.Blob{Key: "thumbnail/key", SHA256: "thumbnail-sha", Size: 10}, Producer: "example.normalize@1.2.3",
		}},
	}
	extensions := content.Extensions{"example.normalize.metadata": {SchemaVersion: "1", Data: map[string]any{"heading": "Preserved"}}}
	scenarios := []struct {
		name        string
		normalized  content.Normalized
		wantOutcome string
	}{
		{
			name: "fallback",
			normalized: content.Normalized{
				Outcome:     content.OutcomeFallback,
				Manifest:    content.Blob{Key: "manifest/key", SHA256: "manifest-sha", Size: 42},
				Provenance:  content.Normalization{IdempotencyKey: "idem", InvocationID: "call-fallback", PluginID: "example.normalize", PluginVersion: "1.2.3", PluginAPI: "1", Contribution: "normalizer", InputSHA256: "input-sha"},
				InputBlobID: "input-blob",
				Extensions:  extensions,
				Failure:     &content.NormalizationFailure{Code: "plugin_timeout", Message: "took too long", Retryable: true, Plan: "plan-7"},
				Conflict:    &content.NormalizationConflict{InvocationID: "other-call", ManifestSHA256: "other-sha"},
				Media:       media,
			},
			wantOutcome: content.OutcomeFallback,
		},
		{
			name: "normalized-defaults-and-compacts-invocation",
			normalized: content.Normalized{
				Manifest:    content.Blob{Key: "manifest/key", SHA256: "manifest-sha", Size: 42},
				Provenance:  content.Normalization{IdempotencyKey: "idem", InvocationID: "call-success", PluginID: "example.normalize", PluginVersion: "1.2.3", PluginAPI: "1", Contribution: "normalizer", InputSHA256: "input-sha"},
				InputBlobID: "input-blob",
				Extensions:  extensions,
				Media:       media,
			},
			wantOutcome: content.OutcomeNormalized,
		},
		{
			name: "failed",
			normalized: content.Normalized{
				Outcome:     content.OutcomeFailed,
				Manifest:    content.Blob{Key: "manifest/key", SHA256: "manifest-sha", Size: 42},
				Provenance:  content.Normalization{IdempotencyKey: "idem", InvocationID: "call-failed", PluginID: "example.normalize", PluginVersion: "1.2.3", PluginAPI: "1", Contribution: "normalizer", InputSHA256: "input-sha"},
				InputBlobID: "input-blob",
				Extensions:  extensions,
				Failure:     &content.NormalizationFailure{Code: "unsafe_content", Message: "withheld"},
				Media:       media,
			},
			wantOutcome: content.OutcomeFailed,
		},
	}
	for _, detail := range []bool{false, true} {
		for i, scenario := range scenarios {
			t.Run(fmt.Sprintf("detail=%v/%s", detail, scenario.name), func(t *testing.T) {
				org := fmt.Sprintf("normalization-parity-%s-%v-%d", run, detail, i)
				seedNormalizationVersion(t, ctx, pool, org, "record", "version")
				blobs := &readCountingBlobs{inner: &objectMemory{objects: map[string][]byte{}}}
				store := postgres.NormalizationStore{Pool: pool, Blobs: blobs, RetainImportAuditDetail: detail}
				first, err := store.SaveNormalized(ctx, org, "version", scenario.normalized)
				if err != nil {
					t.Fatal(err)
				}
				if reads := blobs.reads.Load(); reads != 0 {
					t.Fatalf("first write read %d outcome blobs, want 0", reads)
				}
				if first.Outcome != scenario.wantOutcome {
					t.Fatalf("outcome %q, want %q", first.Outcome, scenario.wantOutcome)
				}
				read, found, err := store.Normalized(ctx, org, "version")
				if err != nil || !found {
					t.Fatalf("read back found=%v err=%v", found, err)
				}
				wantReads := int32(0)
				if !detail {
					wantReads = 1
				}
				if reads := blobs.reads.Load(); reads != wantReads {
					t.Fatalf("read back read %d outcome blobs, want %d", reads, wantReads)
				}
				if !reflect.DeepEqual(first, read) {
					t.Fatalf("first write %+v does not match later read %+v", first, read)
				}
				if first.Extensions == nil || first.Media == nil {
					t.Fatalf("first write lost extensions %+v or media %+v", first.Extensions, first.Media)
				}
				if scenario.normalized.Failure != nil && first.Failure == nil {
					t.Fatal("first write dropped failure")
				}
				if first.Outcome == content.OutcomeFallback && (first.Provenance.Fallback == nil || first.Provenance.Fallback.Code != scenario.normalized.Failure.Code) {
					t.Fatalf("first write fallback %+v", first.Provenance.Fallback)
				}
				if detail {
					if first.Conflict != nil {
						t.Fatalf("retained detail invented conflict %+v", first.Conflict)
					}
					if first.Provenance.InvocationID != scenario.normalized.Provenance.InvocationID {
						t.Fatalf("retained detail invocation %q", first.Provenance.InvocationID)
					}
				} else {
					wantInvocation := scenario.normalized.Provenance.InvocationID
					if scenario.normalized.Failure == nil {
						wantInvocation = ""
					}
					if first.Provenance.InvocationID != wantInvocation {
						t.Fatalf("compacted invocation %q, want %q", first.Provenance.InvocationID, wantInvocation)
					}
					if scenario.normalized.Conflict != nil && (first.Conflict == nil || first.Conflict.InvocationID != scenario.normalized.Conflict.InvocationID) {
						t.Fatalf("compacted conflict %+v", first.Conflict)
					}
				}
			})
		}
	}
}

// TestSaveNormalizedConcurrentConflictReturnsWinner owns the conflict path:
// every racing writer returns the one recorded outcome, whichever inserted it.
func TestSaveNormalizedConcurrentConflictReturnsWinner(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := adapterPool(t, ctx)
	org := "normalization-concurrent-" + time.Now().UTC().Format("20060102T150405.000000000")
	seedNormalizationVersion(t, ctx, pool, org, "record", "version")
	blobs := &readCountingBlobs{inner: &objectMemory{objects: map[string][]byte{}}}
	store := postgres.NormalizationStore{Pool: pool, Blobs: blobs}
	const workers = 8
	results := make([]content.Normalized, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = store.SaveNormalized(ctx, org, "version", content.Normalized{
				Manifest:    content.Blob{Key: fmt.Sprintf("manifest-%d", i), SHA256: fmt.Sprintf("sha-%d", i), Size: int64(i + 1)},
				Provenance:  content.Normalization{IdempotencyKey: "idem", InvocationID: fmt.Sprintf("call-%d", i), PluginID: "example.normalize", PluginVersion: "1.0.0", PluginAPI: "1", Contribution: "normalizer", InputSHA256: "input-sha"},
				InputBlobID: "input-blob",
				Extensions:  content.Extensions{"example.normalize.metadata": {SchemaVersion: "1", Data: map[string]any{"worker": i}}},
			})
		}(i)
	}
	wg.Wait()
	stored, found, err := store.Normalized(ctx, org, "version")
	if err != nil || !found {
		t.Fatalf("read winner found=%v err=%v", found, err)
	}
	for i := range results {
		if errs[i] != nil {
			t.Fatalf("worker %d: %v", i, errs[i])
		}
		if !reflect.DeepEqual(results[i], stored) {
			t.Fatalf("worker %d returned %+v, stored %+v", i, results[i], stored)
		}
	}
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM normalizations WHERE organization=$1`, org).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("normalizations rows %d, want 1", rows)
	}
}
