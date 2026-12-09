package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/plugins/registry"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type evalBatchQueryTrace struct {
	mu      sync.Mutex
	queries []string
	batches int
}

func (t *evalBatchQueryTrace) reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.queries = nil
	t.batches = 0
}

func (t *evalBatchQueryTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	t.mu.Lock()
	t.queries = append(t.queries, data.SQL)
	t.mu.Unlock()
	return ctx
}

func (*evalBatchQueryTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (t *evalBatchQueryTrace) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	t.mu.Lock()
	t.batches++
	t.mu.Unlock()
	return ctx
}

func (*evalBatchQueryTrace) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}
func (*evalBatchQueryTrace) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData)     {}

func (t *evalBatchQueryTrace) exchanges() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.queries) + t.batches
}

func (t *evalBatchQueryTrace) countMatching(substr string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for _, sql := range t.queries {
		if strings.Contains(sql, substr) {
			n++
		}
	}
	return n
}

type evalBatchMemoryBlobs struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func (m *evalBatchMemoryBlobs) Put(_ context.Context, org string, data []byte) (content.Blob, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b := content.Blob{
		Key:    content.Hash([]byte(org)) + "/sha256/" + content.Hash(data),
		SHA256: content.Hash(data),
		Size:   int64(len(data)),
	}
	m.objects[b.Key] = data
	return b, nil
}

func (m *evalBatchMemoryBlobs) Read(_ context.Context, b content.Blob) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.objects[b.Key]
	if !ok {
		return nil, content.ErrArtifactMissing
	}
	return data, nil
}

func newTracedSingleConnPool(tb testing.TB, ctx context.Context, pool *pgxpool.Pool, trace *evalBatchQueryTrace) *pgxpool.Pool {
	tb.Helper()
	cfg := pool.Config().Copy()
	cfg.MaxConns = 1
	cfg.ConnConfig.Tracer = trace
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(traced.Close)
	if err := traced.Ping(ctx); err != nil {
		tb.Fatal(err)
	}
	return traced
}

func evalRegisteredSpace(owner, name string, dimensions int, role string) content.RegisteredSpace {
	manifest := fmt.Sprintf(`{"model":"fixture/hash-%d","dimensions":%d,"metric":"cosine"}`, dimensions, dimensions)
	return content.RegisteredSpace{
		VectorSpace: content.VectorSpace{
			ID:         name + "@1",
			Manifest:   json.RawMessage(manifest),
			Dimensions: dimensions,
		},
		Name:               name,
		Version:            "1",
		OwnerPluginID:      owner,
		OwnerPluginVersion: "0.1.0",
		Model:              fmt.Sprintf("fixture/hash-%d", dimensions),
		Metric:             "cosine",
		Indexes:            []string{"text"},
		QueryModalities:    []string{"text"},
		Role:               role,
	}
}

type coverOwnerFixture struct {
	pool        *pgxpool.Pool
	traced      *pgxpool.Pool
	trace       *evalBatchQueryTrace
	org         string
	corpusID    string
	version     content.Version
	generation  content.Generation
	seg         content.Segmentation
	ownerSpaces []content.RegisteredSpace
	otherSpace  content.RegisteredSpace
	artifacts   []content.Embedding
}

func newCoverOwnerFixture(tb testing.TB, ctx context.Context, segmentCount int) coverOwnerFixture {
	tb.Helper()
	pool := MigratedAdapterPool(tb, ctx)
	if err := (JournalStore{Pool: pool}).Initialize(ctx); err != nil {
		tb.Fatal(err)
	}
	servedSpace := evalRegisteredSpace("example.serving", "example.serving.primary", 8, content.SpaceServed)
	evalSmall := evalRegisteredSpace("example.eval", "example.eval.small", 8, content.SpaceEvaluation)
	evalLarge := evalRegisteredSpace("example.eval", "example.eval.large", 12, content.SpaceEvaluation)
	otherSpace := evalRegisteredSpace("example.other", "example.other.space", 8, content.SpaceEvaluation)
	allSpaces := []content.RegisteredSpace{servedSpace, evalSmall, evalLarge, otherSpace}
	if err := (SpaceStore{Pool: pool}).RegisterSpaces(ctx, allSpaces); err != nil {
		tb.Fatal(err)
	}
	proj := ProjectionStore{Pool: pool}
	if err := proj.BootstrapGeneration(ctx, "eval_batch_collection", servedSpace.ID); err != nil {
		tb.Fatal(err)
	}
	if _, err := proj.AlignDefaultGeneration(ctx); err != nil {
		tb.Fatal(err)
	}

	org := "eval-cover-org"
	c, _, err := (Store{Pool: pool}).Create(ctx, org, corpus.CreateInput{Key: "docs", Name: "Docs"})
	if err != nil {
		tb.Fatal(err)
	}
	blobs := &evalBatchMemoryBlobs{objects: map[string][]byte{}}
	contents := content.Service{
		Submissions:     SubmissionStore{Pool: pool},
		Receipts:        ReceiptStore{Pool: pool},
		RecordStore:     RecordStore{Pool: pool},
		Versions:        VersionStore{Pool: pool},
		Materialization: MaterializationStore{Pool: pool},
		Baseline:        proj,
		Embeddings:      EmbeddingStore{Pool: pool},
		Blobs:           blobs,
	}
	scope := corpus.Scope{
		Organization: org,
		Actions:      []string{"corpora:write", "content:write", "content:read"},
		Corpora:      []string{"*"},
	}

	var textBuilder strings.Builder
	inputs := make([]content.SegmentInput, segmentCount)
	for i := range segmentCount {
		start := textBuilder.Len()
		fmt.Fprintf(&textBuilder, "segment-%03d ", i)
		end := textBuilder.Len()
		inputs[i] = content.SegmentInput{PartKey: "body", Start: start, End: end}
	}
	receipt, err := contents.Accept(ctx, scope, content.Command{
		Key:     "doc-1",
		Source:  content.Source{CorpusID: c.ID, Namespace: "docs", RecordKey: "doc-1"},
		Content: content.Text{Kind: "text", Text: textBuilder.String()},
	})
	if err != nil {
		tb.Fatal(err)
	}
	if err := contents.Materialize(ctx, org, receipt.ID); err != nil {
		tb.Fatal(err)
	}
	receipt, err = (ReceiptStore{Pool: pool}).Receipt(ctx, org, receipt.ID)
	if err != nil {
		tb.Fatal(err)
	}
	version, err := contents.Version(ctx, scope, receipt.RecordID, receipt.VersionID)
	if err != nil {
		tb.Fatal(err)
	}

	seg, err := content.PluginSegmentation(org, version, "plugin:example.eval@0.1.0", json.RawMessage(`{}`), inputs)
	if err != nil {
		tb.Fatal(err)
	}
	if err := contents.SaveSegmentation(ctx, org, version, seg); err != nil {
		tb.Fatal(err)
	}
	g, err := proj.Generation(ctx, org, c.ID)
	if err != nil {
		tb.Fatal(err)
	}
	g, err = (IngestionEvaluationStore{Pool: pool}).PrepareEvaluation(ctx, org, c.ID, []string{evalSmall.ID, evalLarge.ID, otherSpace.ID})
	if err != nil {
		tb.Fatal(err)
	}

	ownerSpaces := []content.RegisteredSpace{evalSmall, evalLarge}
	artifacts := make([]content.Embedding, 0, segmentCount*len(ownerSpaces))
	for _, sp := range ownerSpaces {
		vec := make([]float32, sp.Dimensions)
		vec[0] = 1
		batch := make([]content.EmbeddingData, len(seg.Segments))
		for i, p := range seg.Segments {
			batch[i] = content.EmbeddingData{
				Artifact: content.EmbeddingInput(org, c.ID, version, seg, p, sp.VectorSpace, seg.Recipe),
				Vector:   vec,
			}
		}
		saved, err := contents.SaveEmbeddingGroup(ctx, seg, sp.VectorSpace, batch)
		if err != nil {
			tb.Fatal(err)
		}
		for _, item := range saved {
			artifacts = append(artifacts, item.Artifact)
		}
	}

	trace := &evalBatchQueryTrace{}
	traced := newTracedSingleConnPool(tb, ctx, pool, trace)
	return coverOwnerFixture{
		pool:        pool,
		traced:      traced,
		trace:       trace,
		org:         org,
		corpusID:    c.ID,
		version:     version,
		generation:  g,
		seg:         seg,
		ownerSpaces: ownerSpaces,
		otherSpace:  otherSpace,
		artifacts:   artifacts,
	}
}

func TestCoverOwnerProjectionBatchesSpaceChecksAndPreservesValidationOrder(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	f := newCoverOwnerFixture(t, ctx, 100)

	// 1. 100-segment document across 2 spaces (200 artifacts) issues a single
	// batched vector_spaces ownership query instead of 200 per-artifact RTTs.
	tx, err := f.traced.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	f.trace.reset()
	err = coverOwnerProjection(ctx, tx, f.org, f.generation, f.seg, f.artifacts)
	if err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("coverOwnerProjection(200 artifacts): %v", err)
	}
	spaceQueries := f.trace.countMatching("FROM vector_spaces")
	if spaceQueries != 1 {
		_ = tx.Rollback(ctx)
		t.Fatalf("vector_spaces queries = %d for %d artifacts across %d spaces, want 1", spaceQueries, len(f.artifacts), len(f.ownerSpaces))
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var coveredRows int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM projection_coverage WHERE organization=$1 AND version_id=$2 AND generation_id=$3 AND plugin_id='example.eval' AND role='evaluation'`, f.org, f.version.ID, f.generation.ID).Scan(&coveredRows); err != nil || coveredRows != 1 {
		t.Fatalf("projection_coverage rows = %d (err=%v), want 1", coveredRows, err)
	}

	// 2. Validation runs over all artifacts before checking space ownership,
	// preserving content.ErrInvalid precedence over content.ErrConflict.
	invalidCases := []struct {
		name   string
		mutate func(*content.Embedding)
	}{
		{name: "wrong_org", mutate: func(e *content.Embedding) { e.Organization = "other-org" }},
		{name: "wrong_version", mutate: func(e *content.Embedding) { e.VersionID = "other-version" }},
		{name: "wrong_segmentation", mutate: func(e *content.Embedding) { e.SegmentationID = "other-seg" }},
		{name: "unknown_segment", mutate: func(e *content.Embedding) { e.SegmentID = "missing-seg" }},
		{name: "uncarried_space", mutate: func(e *content.Embedding) { e.SpaceID = "uncarried.space@1" }},
	}
	for _, tc := range invalidCases {
		t.Run("invalid_before_conflict/"+tc.name, func(t *testing.T) {
			tx, err := f.traced.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			mixed := []content.Embedding{f.artifacts[0], f.artifacts[1]}
			// First artifact uses a carried space owned by another plugin (ErrConflict).
			mixed[0].SpaceID = f.otherSpace.ID
			// Second artifact violates request validation (ErrInvalid).
			tc.mutate(&mixed[1])
			f.trace.reset()
			err = coverOwnerProjection(ctx, tx, f.org, f.generation, f.seg, mixed)
			if !errors.Is(err, content.ErrInvalid) {
				t.Fatalf("got err=%v, want content.ErrInvalid", err)
			}
			if got := f.trace.countMatching("FROM vector_spaces"); got != 0 {
				t.Fatalf("vector_spaces queries on invalid input = %d, want 0", got)
			}
		})
	}

	// 3. Valid artifacts referencing a space owned by another plugin return
	// content.ErrConflict in a single deduplicated ownership query.
	t.Run("unowned_space_conflict", func(t *testing.T) {
		tx, err := f.traced.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		unowned := append([]content.Embedding(nil), f.artifacts[:4]...)
		unowned[1].SpaceID = f.otherSpace.ID
		unowned[3].SpaceID = f.otherSpace.ID
		f.trace.reset()
		err = coverOwnerProjection(ctx, tx, f.org, f.generation, f.seg, unowned)
		if !errors.Is(err, content.ErrConflict) {
			t.Fatalf("got err=%v, want content.ErrConflict", err)
		}
		if got := f.trace.countMatching("FROM vector_spaces"); got != 1 {
			t.Fatalf("vector_spaces queries on unowned space = %d, want 1", got)
		}
	})

	// 4. Nil/empty artifacts (as used by historical-recipe promotion) skips the
	// vector_spaces query cleanly.
	t.Run("empty_artifacts", func(t *testing.T) {
		tx, err := f.traced.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		f.trace.reset()
		err = coverOwnerProjection(ctx, tx, f.org, f.generation, f.seg, nil)
		if err != nil {
			t.Fatalf("coverOwnerProjection(nil): %v", err)
		}
		if got := f.trace.countMatching("FROM vector_spaces"); got != 0 {
			t.Fatalf("vector_spaces queries on empty artifacts = %d, want 0", got)
		}
	})
}

type queueEvalTargetSpec struct {
	pluginID       string
	registrationID string
	spaces         []string
}

type queueEvalFixture struct {
	pool         *pgxpool.Pool
	traced       *pgxpool.Pool
	trace        *evalBatchQueryTrace
	org          string
	recordID     string
	versionID    string
	generationID string
	planID       string
	servingOwner string
	targets      []queueEvalTargetSpec
}

func evalPluginManifest(pluginID string, spaceNames []string) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "id: %s\nversion: 0.1.0\ncompatibility:\n  engine: \">=0.1.0 <0.3.0\"\n  plugin_api: \">=0.6.0 <0.9.0\"\ncontributions:\n  ingestion:\n    spaces:\n", pluginID)
	for i, name := range spaceNames {
		dims := 8 + i*4
		fmt.Fprintf(&b, "      %s:\n        version: \"1\"\n        model: fixture/hash-%d\n        dimensions: %d\n        metric: cosine\n        indexes: [text]\n        query_modalities: [text]\n", name, dims, dims)
	}
	b.WriteString("    timeout_ms: 5000\n    query_timeout_ms: 1000\nrun:\n  command: [quivr-fake-plugin]\n")
	return []byte(b.String())
}

func newQueueEvalFixture(tb testing.TB, ctx context.Context, targetCount int) queueEvalFixture {
	tb.Helper()
	pool := MigratedAdapterPool(tb, ctx)
	if err := (JournalStore{Pool: pool}).Initialize(ctx); err != nil {
		tb.Fatal(err)
	}
	servingOwner := "example.serving"
	servingSpaceName := "example.serving.primary"
	servingPin, err := plugins.LoadPinManifest(
		evalPluginManifest(servingOwner, []string{servingSpaceName}),
		servingOwner,
		plugins.PinConfig{
			Endpoint: "http://127.0.0.1:19000",
			Spaces:   map[string]string{servingSpaceName: content.SpaceServed},
		},
	)
	if err != nil {
		tb.Fatal(err)
	}

	servingSet, err := plugins.NewPinSet([]*plugins.Pin{servingPin})
	if err != nil {
		tb.Fatal(err)
	}
	if err := servingSet.ConfigureIngestion(plugins.IngestionRouting{Default: servingOwner}); err != nil {
		tb.Fatal(err)
	}
	seed := registry.FromPins(servingSet)
	regSpaces := []content.RegisteredSpace{evalRegisteredSpace(servingOwner, servingSpaceName, 8, content.SpaceServed)}

	for i := range targetCount {
		pluginID := fmt.Sprintf("example.eval_%02d", i)
		// Vary the number of spaces (1, 2, 3) across targets to exercise ragged arrays.
		spaceCount := (i % 3) + 1
		spaceNames := make([]string, spaceCount)
		spaceRoles := make(map[string]string, spaceCount)
		for j := range spaceCount {
			name := fmt.Sprintf("%s.space_%d", pluginID, j)
			spaceNames[j] = name
			role := content.SpaceEvaluation
			if j == 0 {
				role = content.SpaceServed
			}
			spaceRoles[name] = role
			regSpaces = append(regSpaces, evalRegisteredSpace(pluginID, name, 8+j*4, role))
		}
		pin, err := plugins.LoadPinManifest(
			evalPluginManifest(pluginID, spaceNames),
			pluginID,
			plugins.PinConfig{
				Endpoint: fmt.Sprintf("http://127.0.0.1:%d", 19100+i),
				Spaces:   spaceRoles,
			},
		)
		if err != nil {
			tb.Fatal(err)
		}
		singleSet, err := plugins.NewPinSet([]*plugins.Pin{pin})
		if err != nil {
			tb.Fatal(err)
		}
		singleSeed := registry.FromPins(singleSet)
		reg := singleSeed.Registrations[0]
		seed.Registrations = append(seed.Registrations, reg)
		seed.Roles = append(seed.Roles, registry.Assignment{
			Role:           "ingestion-evaluation:text/plain:" + pluginID,
			RegistrationID: reg.ID,
			PluginID:       reg.PluginID,
			Version:        reg.Version,
		})
	}

	if err := (SpaceStore{Pool: pool}).RegisterSpaces(ctx, regSpaces); err != nil {
		tb.Fatal(err)
	}
	proj := ProjectionStore{Pool: pool}
	if err := proj.BootstrapGeneration(ctx, "eval_queue_collection", servingSpaceName+"@1"); err != nil {
		tb.Fatal(err)
	}
	if _, err := proj.AlignDefaultGeneration(ctx); err != nil {
		tb.Fatal(err)
	}
	plan, err := (PluginStore{Pool: pool}).ApplyConfiguration(ctx, seed)
	if err != nil {
		tb.Fatal(err)
	}

	org := "eval-queue-org"
	c, _, err := (Store{Pool: pool}).Create(ctx, org, corpus.CreateInput{Key: "docs", Name: "Docs"})
	if err != nil {
		tb.Fatal(err)
	}
	blobs := &evalBatchMemoryBlobs{objects: map[string][]byte{}}
	contents := content.Service{
		Submissions:     SubmissionStore{Pool: pool},
		Receipts:        ReceiptStore{Pool: pool},
		RecordStore:     RecordStore{Pool: pool},
		Versions:        VersionStore{Pool: pool},
		Materialization: MaterializationStore{Pool: pool},
		Baseline:        proj,
		Embeddings:      EmbeddingStore{Pool: pool},
		Blobs:           blobs,
	}
	scope := corpus.Scope{
		Organization: org,
		Actions:      []string{"corpora:write", "content:write", "content:read"},
		Corpora:      []string{"*"},
	}
	receipt, err := contents.Accept(ctx, scope, content.Command{
		Key:     "doc-queue-1",
		Source:  content.Source{CorpusID: c.ID, Namespace: "docs", RecordKey: "doc-queue-1"},
		Content: content.Text{Kind: "text", Text: "alpha beta gamma"},
	})
	if err != nil {
		tb.Fatal(err)
	}
	if err := contents.Materialize(ctx, org, receipt.ID); err != nil {
		tb.Fatal(err)
	}
	receipt, err = (ReceiptStore{Pool: pool}).Receipt(ctx, org, receipt.ID)
	if err != nil {
		tb.Fatal(err)
	}
	g, err := proj.Generation(ctx, org, c.ID)
	if err != nil {
		tb.Fatal(err)
	}

	// Discover the exact registered targets from the active plan for verification.
	rows, err := pool.Query(ctx, ingestionEvaluationTargetsSQL, org, receipt.VersionID, plan.Plan, servingOwner)
	if err != nil {
		tb.Fatal(err)
	}
	var targets []queueEvalTargetSpec
	for rows.Next() {
		var r registry.Registration
		var settings []byte
		if err := rows.Scan(&r.ID, &r.PluginID, &r.Version, &r.Endpoint, &r.ManifestDigest, &r.Manifest, &settings); err != nil {
			rows.Close()
			tb.Fatal(err)
		}
		if err := json.Unmarshal(settings, &r.Settings); err != nil {
			rows.Close()
			tb.Fatal(err)
		}
		pin, err := r.Pin()
		if err != nil {
			rows.Close()
			tb.Fatal(err)
		}
		var spaces []string
		for _, sp := range pin.EnabledSpaces() {
			spaces = append(spaces, sp.Key)
		}
		targets = append(targets, queueEvalTargetSpec{pluginID: r.PluginID, registrationID: r.ID, spaces: spaces})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		tb.Fatal(err)
	}
	if len(targets) != targetCount {
		tb.Fatalf("expected %d evaluation targets, found %d", targetCount, len(targets))
	}

	// Pre-record generation ingestion routing once so benchmark iterations isolate
	// the evaluation queueing hot path cleanly.
	tx, err := pool.Begin(ctx)
	if err != nil {
		tb.Fatal(err)
	}
	if err := recordGenerationIngestion(ctx, tx, g.ID, plan.Plan); err != nil {
		_ = tx.Rollback(ctx)
		tb.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		tb.Fatal(err)
	}

	trace := &evalBatchQueryTrace{}
	traced := newTracedSingleConnPool(tb, ctx, pool, trace)
	return queueEvalFixture{
		pool:         pool,
		traced:       traced,
		trace:        trace,
		org:          org,
		recordID:     receipt.RecordID,
		versionID:    receipt.VersionID,
		generationID: g.ID,
		planID:       plan.Plan,
		servingOwner: servingOwner,
		targets:      targets,
	}
}

func TestQueueIngestionEvaluationsBatchesAndPreservesQueueAndConflictSemantics(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	f := newQueueEvalFixture(t, ctx, 20)

	// 1. Work-queue fallback:
	// (a) explicit selectedQueue(ctx) wins over ingestion_receipts
	t.Run("work_queue_selected_context", func(t *testing.T) {
		tx, err := f.traced.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, `UPDATE ingestion_receipts SET work_queue='live' WHERE organization=$1 AND version_id=$2`, f.org, f.versionID); err != nil {
			t.Fatal(err)
		}
		f.trace.reset()
		err = queueIngestionEvaluations(workqueue.WithClass(ctx, workqueue.Bulk), tx, f.org, f.recordID, f.versionID, f.generationID, f.planID, f.servingOwner)
		if err != nil {
			t.Fatalf("queueIngestionEvaluations: %v", err)
		}
		inserts := f.trace.countMatching("INSERT INTO ingestion_evaluations")
		if inserts != 1 {
			t.Fatalf("INSERT INTO ingestion_evaluations statements = %d for 20 targets, want 1", inserts)
		}
		planInserts := f.trace.countMatching("INSERT INTO pipeline_plan_work")
		if planInserts != 1 {
			t.Fatalf("INSERT INTO pipeline_plan_work statements = %d for 20 targets, want 1 (inside the single CTE)", planInserts)
		}
		assertQueuedTargets(t, ctx, tx, f, workqueue.Bulk)
	})

	// (b) no selectedQueue(ctx) -> earliest ingestion_receipts.work_queue by accepted_at
	t.Run("work_queue_receipt_fallback", func(t *testing.T) {
		tx, err := f.traced.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, `UPDATE ingestion_receipts SET work_queue='bulk', accepted_at='2026-01-01T00:00:00Z' WHERE organization=$1 AND version_id=$2`, f.org, f.versionID); err != nil {
			t.Fatal(err)
		}
		// Insert a later receipt for the same version with work_queue='live' to verify ORDER BY accepted_at LIMIT 1.
		if _, err := tx.Exec(ctx, `INSERT INTO ingestion_receipts(organization,id,corpus_id,record_id,version_id,request_key,canonical_request,command,acceptance_order,slot,digest,state,outcome,work_queue,accepted_at)
		 SELECT organization,'later-receipt',corpus_id,record_id,version_id,'later-key',canonical_request,command,acceptance_order+1,slot,digest,state,outcome,'live','2026-02-01T00:00:00Z'
		 FROM ingestion_receipts WHERE organization=$1 AND version_id=$2 LIMIT 1`, f.org, f.versionID); err != nil {
			t.Fatal(err)
		}
		if err := queueIngestionEvaluations(ctx, tx, f.org, f.recordID, f.versionID, f.generationID, f.planID, f.servingOwner); err != nil {
			t.Fatalf("queueIngestionEvaluations: %v", err)
		}
		assertQueuedTargets(t, ctx, tx, f, workqueue.Bulk)
	})

	// (c) no selectedQueue(ctx) and no ingestion_receipts row -> defaults to 'live'
	t.Run("work_queue_default_live", func(t *testing.T) {
		tx, err := f.traced.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, `UPDATE ingestion_receipts SET version_id=NULL WHERE organization=$1 AND version_id=$2`, f.org, f.versionID); err != nil {
			t.Fatal(err)
		}
		if err := queueIngestionEvaluations(ctx, tx, f.org, f.recordID, f.versionID, f.generationID, f.planID, f.servingOwner); err != nil {
			t.Fatalf("queueIngestionEvaluations: %v", err)
		}
		assertQueuedTargets(t, ctx, tx, f, workqueue.Live)
	})

	// 2. Partial and full conflict semantics:
	// - Targets already present in ingestion_evaluations must NOT insert into pipeline_plan_work.
	// - A target not in ingestion_evaluations whose pipeline_plan_work row already exists
	//   must still insert into ingestion_evaluations without failing the batch.
	// - Full replay inserts nothing and succeeds.
	t.Run("conflict_semantics", func(t *testing.T) {
		tx, err := f.traced.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)

		preExistingEval := f.targets[:3]
		for _, spec := range preExistingEval {
			id := content.StableID("ingestion-evaluation", f.org, f.versionID, f.generationID, spec.registrationID)
			if _, err := tx.Exec(ctx, `INSERT INTO ingestion_evaluations(organization,id,record_id,version_id,generation_id,plugin_id,registration_id,plan_id,spaces,work_queue)
			 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,'live')`,
				f.org, id, f.recordID, f.versionID, f.generationID, spec.pluginID, spec.registrationID, f.planID, spec.spaces); err != nil {
				t.Fatal(err)
			}
		}

		preExistingPlanTarget := f.targets[3]
		preExistingPlanWorkID := content.StableID("ingestion-evaluation", f.org, f.versionID, f.generationID, preExistingPlanTarget.registrationID)
		if _, err := tx.Exec(ctx, `INSERT INTO pipeline_plan_work(kind,organization,work_id,plan_id,ingestion_registration_id)
		 VALUES('evaluation',$1,$2,$3,$4)`, f.org, preExistingPlanWorkID, f.planID, preExistingPlanTarget.registrationID); err != nil {
			t.Fatal(err)
		}

		if err := queueIngestionEvaluations(ctx, tx, f.org, f.recordID, f.versionID, f.generationID, f.planID, f.servingOwner); err != nil {
			t.Fatalf("partial conflict queueIngestionEvaluations: %v", err)
		}

		// Verify all 20 ingestion_evaluations rows exist.
		var evalCount int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM ingestion_evaluations WHERE organization=$1 AND version_id=$2`, f.org, f.versionID).Scan(&evalCount); err != nil || evalCount != 20 {
			t.Fatalf("ingestion_evaluations count = %d (err=%v), want 20", evalCount, err)
		}

		// Verify the 3 pre-existing evaluation rows did NOT get pipeline_plan_work rows inserted,
		// while the other 17 targets all have pipeline_plan_work rows.
		rows, err := tx.Query(ctx, `SELECT work_id, ingestion_registration_id FROM pipeline_plan_work WHERE kind='evaluation' AND organization=$1`, f.org)
		if err != nil {
			t.Fatal(err)
		}
		gotWork := map[string]string{}
		for rows.Next() {
			var wid, reg string
			if err := rows.Scan(&wid, &reg); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			gotWork[wid] = reg
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		for _, spec := range preExistingEval {
			id := content.StableID("ingestion-evaluation", f.org, f.versionID, f.generationID, spec.registrationID)
			if _, exists := gotWork[id]; exists {
				t.Fatalf("conflicting ingestion_evaluations row %s unexpectedly inserted into pipeline_plan_work", id)
			}
		}
		for _, spec := range f.targets[3:] {
			id := content.StableID("ingestion-evaluation", f.org, f.versionID, f.generationID, spec.registrationID)
			if reg, exists := gotWork[id]; !exists || reg != spec.registrationID {
				t.Fatalf("missing or mismatched pipeline_plan_work for %s: got %q, want %q", id, reg, spec.registrationID)
			}
		}
		if len(gotWork) != 17 {
			t.Fatalf("pipeline_plan_work count = %d, want 17", len(gotWork))
		}

		// Full replay must succeed without altering either table.
		if err := queueIngestionEvaluations(ctx, tx, f.org, f.recordID, f.versionID, f.generationID, f.planID, f.servingOwner); err != nil {
			t.Fatalf("replay queueIngestionEvaluations: %v", err)
		}
		var planWorkAfter int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM pipeline_plan_work WHERE kind='evaluation' AND organization=$1`, f.org).Scan(&planWorkAfter); err != nil || planWorkAfter != 17 {
			t.Fatalf("pipeline_plan_work count after replay = %d (err=%v), want 17", planWorkAfter, err)
		}
	})
}

func assertQueuedTargets(t *testing.T, ctx context.Context, tx pgx.Tx, f queueEvalFixture, wantQueue string) {
	t.Helper()
	type evalRow struct {
		pluginID, registrationID, planID, workQueue string
		spaces                                      []string
	}
	rows, err := tx.Query(ctx, `SELECT id, plugin_id, registration_id, plan_id, spaces, work_queue FROM ingestion_evaluations WHERE organization=$1 AND version_id=$2`, f.org, f.versionID)
	if err != nil {
		t.Fatal(err)
	}
	gotEvals := map[string]evalRow{}
	for rows.Next() {
		var id string
		var r evalRow
		if err := rows.Scan(&id, &r.pluginID, &r.registrationID, &r.planID, &r.spaces, &r.workQueue); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		gotEvals[id] = r
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	pwRows, err := tx.Query(ctx, `SELECT work_id, plan_id, ingestion_registration_id FROM pipeline_plan_work WHERE kind='evaluation' AND organization=$1`, f.org)
	if err != nil {
		t.Fatal(err)
	}
	type pwRow struct{ planID, registrationID string }
	gotPW := map[string]pwRow{}
	for pwRows.Next() {
		var id string
		var r pwRow
		if err := pwRows.Scan(&id, &r.planID, &r.registrationID); err != nil {
			pwRows.Close()
			t.Fatal(err)
		}
		gotPW[id] = r
	}
	pwRows.Close()
	if err := pwRows.Err(); err != nil {
		t.Fatal(err)
	}

	if len(gotEvals) != len(f.targets) || len(gotPW) != len(f.targets) {
		t.Fatalf("row counts: ingestion_evaluations=%d pipeline_plan_work=%d, want %d each", len(gotEvals), len(gotPW), len(f.targets))
	}
	for _, spec := range f.targets {
		id := content.StableID("ingestion-evaluation", f.org, f.versionID, f.generationID, spec.registrationID)
		got, ok := gotEvals[id]
		if !ok {
			t.Fatalf("missing ingestion_evaluations row for %s (%s)", spec.pluginID, id)
		}
		if got.pluginID != spec.pluginID || got.registrationID != spec.registrationID || got.planID != f.planID || got.workQueue != wantQueue || !slices.Equal(got.spaces, spec.spaces) {
			t.Fatalf("ingestion_evaluations[%s] = %+v, want plugin=%s reg=%s plan=%s queue=%s spaces=%v", id, got, spec.pluginID, spec.registrationID, f.planID, wantQueue, spec.spaces)
		}
		pw, ok := gotPW[id]
		if !ok || pw.planID != f.planID || pw.registrationID != spec.registrationID {
			t.Fatalf("pipeline_plan_work[%s] = %+v (ok=%v), want plan=%s reg=%s", id, pw, ok, f.planID, spec.registrationID)
		}
	}
}

// BenchmarkIngestionEvaluationBatching measures wall-time latency, memory, and
// exact PostgreSQL query exchanges for coverOwnerProjection (100-segment doc
// across 2 spaces = 200 artifacts) and queueIngestionEvaluations (20 targets).
func BenchmarkIngestionEvaluationBatching(b *testing.B) {
	ctx := b.Context()

	b.Run("CoverOwnerProjection_100Segments_2Spaces", func(b *testing.B) {
		f := newCoverOwnerFixture(b, ctx, 100)
		runEvalBatchBench(b, ctx, f.traced, f.trace, "FROM vector_spaces", "space-checks/op", func(tx pgx.Tx) error {
			return coverOwnerProjection(ctx, tx, f.org, f.generation, f.seg, f.artifacts)
		})
	})

	b.Run("QueueIngestionEvaluations_20Targets", func(b *testing.B) {
		f := newQueueEvalFixture(b, ctx, 20)
		runEvalBatchBench(b, ctx, f.traced, f.trace, "INSERT INTO ingestion_evaluations", "eval-inserts/op", func(tx pgx.Tx) error {
			return queueIngestionEvaluations(ctx, tx, f.org, f.recordID, f.versionID, f.generationID, f.planID, f.servingOwner)
		})
	})
}

func runEvalBatchBench(b *testing.B, ctx context.Context, pool *pgxpool.Pool, trace *evalBatchQueryTrace, matchSQL, metricName string, fn func(pgx.Tx) error) {
	b.Helper()
	b.ResetTimer()
	b.StopTimer()
	samples := make([]time.Duration, 0, b.N)
	var totalExchanges int
	var totalMatched int
	// Round 0 warms prepared statements on the single pooled connection.
	for round := 0; round <= b.N; round++ {
		tx, err := pool.Begin(ctx)
		if err != nil {
			b.Fatal(err)
		}
		trace.reset()
		if round > 0 {
			b.StartTimer()
		}
		start := time.Now()
		err = fn(tx)
		elapsed := time.Since(start)
		b.StopTimer()
		ex := trace.exchanges()
		matched := trace.countMatching(matchSQL)
		_ = tx.Rollback(ctx)
		if err != nil {
			b.Fatal(err)
		}
		if round > 0 {
			samples = append(samples, elapsed)
			totalExchanges += ex
			totalMatched += matched
		}
	}
	slices.Sort(samples)
	b.ReportMetric(float64(samples[(len(samples)-1)/2])/float64(time.Millisecond), "ms/p50")
	b.ReportMetric(float64(samples[(len(samples)*95+99)/100-1])/float64(time.Millisecond), "ms/p95")
	b.ReportMetric(float64(totalExchanges)/float64(b.N), "pg-exchanges/op")
	b.ReportMetric(float64(totalMatched)/float64(b.N), metricName)
}
