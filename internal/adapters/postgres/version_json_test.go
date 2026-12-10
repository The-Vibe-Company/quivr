package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	s3store "github.com/The-Vibe-Company/quivr/internal/adapters/s3"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/transport/httpapi"
	"github.com/The-Vibe-Company/quivr/internal/uploads"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The test server supplies bytes over the wire. The production S3 client
// computes and verifies the object digest, including on a same-length GET.
type versionObjectServer struct {
	mu   sync.Mutex
	data map[string][]byte
	gets atomic.Int64
}

func newVersionObjectStore(t testing.TB) (*s3store.Store, *versionObjectServer) {
	t.Helper()
	objects := &versionObjectServer{data: map[string][]byte{}}
	server := httptest.NewServer(objects)
	t.Cleanup(server.Close)
	return s3store.New(s3store.Config{Endpoint: server.URL, Bucket: "versions", AccessKey: "fixture", SecretKey: "fixture"}), objects
}

func (o *versionObjectServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	o.mu.Lock()
	defer o.mu.Unlock()
	switch r.Method {
	case http.MethodPut:
		if _, exists := o.data[r.URL.Path]; exists {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		o.data[r.URL.Path] = raw
		w.Header().Set("x-amz-checksum-sha256", r.Header.Get("x-amz-checksum-sha256"))
	case http.MethodGet:
		o.gets.Add(1)
		raw, ok := o.data[r.URL.Path]
		if !ok {
			http.Error(w, "missing object", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(raw)))
		_, _ = w.Write(raw)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

const versionFixtureKey = "version-fixture-key-0123456789abcdef"

func versionHTTP(t testing.TB, pool *pgxpool.Pool, service content.Service, scope corpus.Scope) http.Handler {
	t.Helper()
	h, err := httpapi.New(Store{Pool: pool}, service, retrieval.Service{}, uploads.Service{},
		map[string]corpus.Scope{versionFixtureKey: scope}, []byte("version-fixture-cursor-0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func versionHTTPRequest(ctx context.Context, recordID, versionID string) *http.Request {
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/v0/records/"+recordID+"/versions/"+versionID, nil)
	r.Header.Set("Authorization", "Bearer "+versionFixtureKey)
	return r
}

type pausedMetadataPut struct {
	content.Blobs
	started chan struct{}
	resume  chan struct{}
}

func (p pausedMetadataPut) Put(ctx context.Context, org string, raw []byte) (content.Blob, error) {
	close(p.started)
	select {
	case <-p.resume:
		return p.Blobs.Put(ctx, org, raw)
	case <-ctx.Done():
		return content.Blob{}, ctx.Err()
	}
}

func TestVersionMetadataCompactionCanBeDisabledDuringUpload(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	pool := MigratedAdapterPool(t, ctx)
	const org = "metadata-compaction"
	seedQueueCorpus(t, ctx, pool, org)
	seedQueueRecord(t, ctx, pool, org, "record", "version", "slot", "idle", 1, true)
	if _, err := pool.Exec(ctx, `
 UPDATE record_versions SET provenance=jsonb_build_object('producer',repeat('a',512));
 INSERT INTO version_metadata_compaction(enabled) VALUES(true)`); err != nil {
		t.Fatal(err)
	}
	blobs, _ := newVersionObjectStore(t)
	paused := pausedMetadataPut{Blobs: blobs, started: make(chan struct{}), resume: make(chan struct{})}
	compactor := VersionMetadataCompactor{Pool: pool, Blobs: paused}
	result := make(chan error, 1)
	go func() {
		_, err := compactor.CompactBatch(ctx, 1)
		result <- err
	}()
	select {
	case <-paused.started:
	case err := <-result:
		t.Fatalf("compaction returned before the upload: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	// The operator's update must commit while the object store is blocked.
	_, disableErr := pool.Exec(ctx, `
 SET lock_timeout='250ms';
 UPDATE version_metadata_compaction SET enabled=false;
 RESET lock_timeout`)
	close(paused.resume)
	if err := <-result; disableErr != nil || !errors.Is(err, ErrVersionMetadataCompactionDisabled) {
		t.Fatalf("disable during upload: disable=%v, compaction=%v", disableErr, err)
	}
	var preserved bool
	if err := pool.QueryRow(ctx, `SELECT provenance_blob_id IS NULL
 AND provenance=jsonb_build_object('producer',repeat('a',512))
 AND (SELECT version_id='' FROM version_metadata_compaction)
 FROM record_versions WHERE organization=$1 AND id='version'`, org).Scan(&preserved); err != nil || !preserved {
		t.Fatalf("disabled compaction changed inline metadata or checkpoint: %t, %v", preserved, err)
	}
}

// Exercises the migration's default, publication, HTTP representation,
// restartable backfill, shared references through withdrawal, and S3 integrity
// as one real PostgreSQL lifecycle.
func TestVersionMetadataOffload(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	pool := MigratedAdapterPool(t, ctx)
	const org = "version-metadata"
	const shared = 1000
	scope := corpus.Scope{Organization: org, Actions: []string{"content:write", "content:read", "corpora:write", "search:query"}, Corpora: []string{"*"}}
	blobs, objects := newVersionObjectStore(t)
	versions := VersionStore{Pool: pool}
	corpora := Store{Pool: pool}
	service := content.Service{Corpora: corpora, RecordStore: RecordStore{Pool: pool}, Versions: versions,
		Submissions: SubmissionStore{Pool: pool}, Receipts: ReceiptStore{Pool: pool},
		Materialization: MaterializationStore{Pool: pool, Blobs: blobs}, Blobs: blobs, Baseline: ProjectionStore{Pool: pool}}
	c, _, err := (corpus.Service{Store: corpora}).Create(ctx, scope, corpus.CreateInput{Key: "articles", Name: "Articles"})
	if err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	publish := func(ctx context.Context, key, producer string, ext content.Extensions) content.Receipt {
		t.Helper()
		r, err := service.Accept(ctx, scope, content.Command{Key: key, Source: content.Source{CorpusID: c.ID, Namespace: "articles", RecordKey: key},
			Provenance: map[string]any{"producer": producer}, Extensions: ext, Content: content.Text{Kind: "text", Text: "A ferry crosses the harbor."}})
		if err != nil {
			t.Fatal(err)
		}
		if err = service.Materialize(ctx, org, r.ID); err != nil {
			t.Fatal(err)
		}
		r, err = service.Receipts.Receipt(ctx, org, r.ID)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	largeProvenance := strings.Repeat("imported report ", 95)
	largeExtensions := content.Extensions{
		content.CommonMetadataNamespace: {SchemaVersion: "1", Data: map[string]any{"language": "en"}},
		"example.editorial":             {SchemaVersion: "1", Data: map[string]any{"headline": "Harbor report", "extra": strings.Repeat("ferry arrival ", 285)}},
	}
	smallExtensions := content.Extensions{content.CommonMetadataNamespace: {SchemaVersion: "1", Data: map[string]any{"language": "en"}}}
	legacy := publish(ctx, "legacy", largeProvenance, largeExtensions)
	exec(`INSERT INTO projection_generations(id,collection,profile_version,active) VALUES('metadata-generation','metadata','1',true)`)
	version, err := service.ProcessingVersion(ctx, org, legacy.ID)
	if err != nil {
		t.Fatal(err)
	}
	seg, err := content.PluginSegmentation(org, version, "plugin:example.tokenizer@1", json.RawMessage(`{}`), []content.SegmentInput{
		{PartKey: version.Manifest.Parts[0].Key, Start: 0, End: 7},
	})
	if err != nil {
		t.Fatal(err)
	}
	segment := seg.Segments[0]
	if err = service.SaveSegmentation(ctx, org, version, seg); err != nil {
		t.Fatal(err)
	}
	projection := ProjectionStore{Pool: pool}
	generation, err := projection.Generation(ctx, org, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = service.Promote(ctx, org, seg, generation); err != nil {
		t.Fatal(err)
	}
	candidates := []content.Candidate{{SegmentID: segment.ID, VersionID: legacy.VersionID, GenerationID: generation.ID}}
	compactCandidate := candidates[0]
	compactCandidate.Text = "A ferry"
	compactCandidate.DisplayPayload = &content.DisplayPayload{Compact: true, VersionID: legacy.VersionID}
	if got, err := projection.Hydrate(ctx, scope, []content.Candidate{compactCandidate}); err != nil || len(got) != 1 || !got[0].VerifiedText {
		t.Fatalf("compact candidate with inline metadata should use hot hydration: %+v, %v", got, err)
	}
	hydrate := func(candidates []content.Candidate) content.Hydrated {
		t.Helper()
		got, err := service.Hydrate(ctx, scope, candidates)
		if err != nil || len(got) != 1 || got[0].Segment.Text != "A ferry" {
			t.Fatalf("hydrate packed text: %+v, %v", got, err)
		}
		return got[0]
	}
	inlineMetadata := hydrate(candidates).CommonMetadata
	if !bytes.Contains(inlineMetadata, []byte(`"en"`)) {
		t.Fatalf("missing inline common metadata: %s", inlineMetadata)
	}
	h := versionHTTP(t, pool, service, scope)
	get := func(r content.Receipt) []byte {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, versionHTTPRequest(ctx, r.RecordID, r.VersionID))
		if w.Code != http.StatusOK {
			t.Fatalf("Version %s returned %d: %s", r.VersionID, w.Code, w.Body)
		}
		return w.Body.Bytes()
	}
	inline := get(legacy)
	if !bytes.Contains(inline, []byte(largeProvenance)) || !bytes.Contains(inline, []byte("Harbor report")) {
		t.Fatalf("legacy response omitted metadata: %s", inline)
	}
	compactor := VersionMetadataCompactor{Pool: pool, Blobs: blobs}
	if _, err := compactor.CompactBatch(ctx, 1); !errors.Is(err, ErrVersionMetadataCompactionDisabled) {
		t.Fatalf("compaction during upgrade: %v", err)
	}
	exec(`INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,source_position,text_blob_id,manifest_blob_id,provenance,extensions)
 SELECT organization,'history-'||i,record_id,'history-'||i,digest,acceptance_order,source_position,text_blob_id,manifest_blob_id,provenance,extensions
 FROM record_versions CROSS JOIN generate_series(1,$3::int) i WHERE organization=$1 AND id=$2`, org, legacy.VersionID, shared-2)
	exec(`INSERT INTO version_metadata_compaction(enabled) VALUES (true)`)
	group, finishGroup := service.BeginIngestionBatch(ctx)
	defer finishGroup()
	fresh := publish(group, "fresh", largeProvenance, largeExtensions)
	finishGroup()
	small := publish(ctx, "small", "editor", smallExtensions)
	if result := get(small); !bytes.Contains(result, []byte(`"producer":"editor"`)) || !bytes.Contains(result, []byte(`"language":"en"`)) {
		t.Fatalf("small payload lost: %s", result)
	}
	// Only the common metadata stays inline beside the offloaded object. A
	// Version read still returns the other extensions from that object.
	const inlineStub = `{"quivr.metadata":{"schema_version":"1","data":{"language":"en"}}}`
	var provenanceID, extensionsID string
	err = pool.QueryRow(ctx, `SELECT provenance_blob_id,extensions_blob_id FROM record_versions
 WHERE organization=$1 AND id=$2 AND provenance='{}' AND extensions=$3::jsonb`, org, fresh.VersionID, inlineStub).Scan(&provenanceID, &extensionsID)
	if err != nil || provenanceID == extensionsID {
		t.Fatalf("new Version did not offload both payloads: %s, %s, %v", provenanceID, extensionsID, err)
	}
	if result := get(fresh); !bytes.Contains(result, []byte(`"headline":"Harbor report"`)) || !bytes.Contains(result, []byte(`"language":"en"`)) {
		t.Fatalf("offloaded Version lost its extensions beside the inline stub: %s", result)
	}
	var smallInline bool
	err = pool.QueryRow(ctx, `SELECT extensions_blob_id IS NULL AND provenance_blob_id IS NULL AND extensions<>'{}' AND provenance<>'{}'
 FROM record_versions WHERE organization=$1 AND id=$2`, org, small.VersionID).Scan(&smallInline)
	if err != nil || !smallInline {
		t.Fatalf("small payload was offloaded: %v", err)
	}

	if visited, err := compactor.CompactBatch(ctx, 1); err != nil || visited != 1 {
		t.Fatalf("first compaction page: visited=%d, err=%v", visited, err)
	}
	compact := func() int {
		t.Helper()
		resumed := VersionMetadataCompactor{Pool: pool, Blobs: blobs}
		visited := 0
		for {
			n, err := resumed.CompactBatch(ctx, 64)
			if err != nil {
				t.Fatalf("resume compaction after %d Versions: %v", visited, err)
			}
			if n == 0 {
				return visited
			}
			visited += n
		}
	}
	if n := compact(); n != shared {
		t.Fatalf("resume visited %d Versions, want %d after the first batch", n, shared)
	}
	if got := get(legacy); !bytes.Equal(got, inline) {
		t.Fatalf("offload changed Version JSON\ninline: %s\noffloaded: %s", inline, got)
	}
	gotMetadata := hydrate(candidates).CommonMetadata
	var inlineCompact, gotCompact bytes.Buffer
	if err := json.Compact(&inlineCompact, inlineMetadata); err != nil {
		t.Fatal(err)
	}
	if err := json.Compact(&gotCompact, gotMetadata); err != nil || !bytes.Equal(inlineCompact.Bytes(), gotCompact.Bytes()) {
		t.Fatalf("offload changed common metadata: inline=%s offloaded=%s err=%v", inlineMetadata, gotMetadata, err)
	}
	if got := hydrate([]content.Candidate{compactCandidate}).CommonMetadata; !bytes.Equal(got, gotMetadata) {
		t.Fatalf("compact display without metadata lost the extensions Blob: got %s, want %s", got, gotMetadata)
	}
	evaluator := EvaluationStore{Pool: pool, Blobs: blobs}
	m, err := evaluator.RecordMetadata(ctx, org, legacy.RecordID, legacy.VersionID)
	editorial, _ := m.Extensions["example.editorial"].(map[string]any)
	data, _ := editorial["data"].(map[string]any)
	if err != nil || m.Provenance.Producer != largeProvenance || data["headline"] != "Harbor report" {
		t.Fatalf("evaluation lost offloaded metadata: %v", err)
	}
	if n := compact(); n != shared+1 {
		t.Fatalf("second complete pass visited %d Versions, want %d", n, shared+1)
	}
	var owners int
	var extensionsKey string
	err = pool.QueryRow(ctx, `SELECT count(*),max(x.object_key) FROM record_versions v
 JOIN content_blobs x ON (x.organization,x.blob_id)=(v.organization,v.extensions_blob_id)
 JOIN content_blobs p ON (p.organization,p.blob_id)=(v.organization,v.provenance_blob_id)
 WHERE v.organization=$1 AND v.provenance_blob_id=$2 AND v.extensions_blob_id=$3
 AND v.extensions=$4::jsonb AND v.provenance='{}'`, org, provenanceID, extensionsID, inlineStub).Scan(&owners, &extensionsKey)
	if err != nil || owners != shared {
		t.Fatalf("Versions sharing one blob per payload: got %d, want %d, err=%v", owners, shared, err)
	}
	if _, err = service.Withdraw(ctx, scope, content.Withdrawal{Key: "withdraw-fresh", Source: fresh.Source}); err != nil {
		t.Fatal(err)
	}
	if got := get(legacy); !bytes.Equal(got, inline) {
		t.Fatal("withdrawing a shared Blob owner changed another Version")
	}
	objects.mu.Lock()
	objects.data["/versions/"+extensionsKey][0] ^= 1
	objects.mu.Unlock()
	if _, err = service.Version(ctx, scope, legacy.RecordID, legacy.VersionID); !errors.Is(err, content.ErrArtifactCorrupt) {
		t.Fatalf("same-length tampered extensions accepted: %v", err)
	}
	batch, err := service.TrustedVersionsContent(ctx, org, c.ID, []string{legacy.VersionID, small.VersionID})
	if err != nil || len(batch) != 1 || batch[small.VersionID].ID != small.VersionID {
		t.Fatalf("corrupt Version disrupted adjacent derivation work: %v, %v", batch, err)
	}
	otherScope := scope
	otherScope.Corpora = []string{"another-corpus"}
	beforeGET := objects.gets.Load()
	denied := httptest.NewRecorder()
	versionHTTP(t, pool, service, otherScope).ServeHTTP(denied, versionHTTPRequest(ctx, legacy.RecordID, legacy.VersionID))
	if denied.Code != http.StatusNotFound || objects.gets.Load() != beforeGET {
		t.Fatalf("out-of-scope Version reached object storage: HTTP %d, %s", denied.Code, denied.Body)
	}
	exec(`UPDATE corpora SET archived=true WHERE organization=$1 AND id=$2`, org, c.ID)
	denied = httptest.NewRecorder()
	h.ServeHTTP(denied, versionHTTPRequest(ctx, legacy.RecordID, legacy.VersionID))
	if denied.Code != http.StatusNotFound || objects.gets.Load() != beforeGET {
		t.Fatalf("archived Version reached object storage: HTTP %d, %s", denied.Code, denied.Body)
	}

	// A still-inline historical copy remains readable after storage damage.
	// Compaction must verify the existing object before clearing that copy.
	rawExtensions, err := json.Marshal(largeExtensions)
	if err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,source_position,text_blob_id,manifest_blob_id,provenance,extensions)
 SELECT organization,'000-uncompacted',record_id,'000-uncompacted',digest,acceptance_order,source_position,text_blob_id,manifest_blob_id,'{}',$3
 FROM record_versions WHERE organization=$1 AND id=$2`, org, legacy.VersionID, rawExtensions)
	if _, err = compactor.CompactBatch(ctx, 1); !errors.Is(err, content.ErrArtifactCorrupt) {
		t.Fatalf("compaction reused the corrupt object: %v", err)
	}
	var preserved bool
	err = pool.QueryRow(ctx, `SELECT extensions_blob_id IS NULL AND extensions=$2::jsonb FROM record_versions
 WHERE organization=$1 AND id='000-uncompacted'`, org, rawExtensions).Scan(&preserved)
	if err != nil || !preserved {
		t.Fatalf("compaction cleared last readable metadata copy: %v", err)
	}
}
