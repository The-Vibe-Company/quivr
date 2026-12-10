package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/plugins/registry"
	"github.com/The-Vibe-Company/quivr/internal/routing"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type rttTimingKey struct{}

type rttEntry struct {
	sql  string
	args []any
	dur  time.Duration
}

type routingRTTTracer struct {
	mu           sync.Mutex
	queryRTTs    int
	batchRTTs    int
	batchQueries int
	txControl    int
	sql          []string
	entries      []rttEntry
}

func (t *routingRTTTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	t.mu.Lock()
	t.queryRTTs++
	verb := strings.ToLower(strings.TrimSpace(d.SQL))
	if verb == "begin" || verb == "commit" || verb == "rollback" {
		t.txControl++
	}
	t.sql = append(t.sql, d.SQL)
	t.mu.Unlock()
	return context.WithValue(ctx, rttTimingKey{}, rttEntry{sql: d.SQL, args: d.Args, dur: time.Duration(time.Now().UnixNano())})
}

func (t *routingRTTTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	if e, ok := ctx.Value(rttTimingKey{}).(rttEntry); ok {
		e.dur = time.Duration(time.Now().UnixNano()) - e.dur
		t.mu.Lock()
		t.entries = append(t.entries, e)
		t.mu.Unlock()
	}
}

func (t *routingRTTTracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	t.mu.Lock()
	t.batchRTTs++
	t.mu.Unlock()
	return context.WithValue(ctx, rttTimingKey{}, rttEntry{sql: "[BATCH]", dur: time.Duration(time.Now().UnixNano())})
}

func (t *routingRTTTracer) TraceBatchQuery(_ context.Context, _ *pgx.Conn, d pgx.TraceBatchQueryData) {
	t.mu.Lock()
	t.batchQueries++
	t.sql = append(t.sql, "[batch] "+d.SQL)
	t.mu.Unlock()
}

func (t *routingRTTTracer) TraceBatchEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchEndData) {
	if e, ok := ctx.Value(rttTimingKey{}).(rttEntry); ok {
		d := time.Duration(time.Now().UnixNano()) - e.dur
		t.mu.Lock()
		t.entries = append(t.entries, rttEntry{sql: e.sql, dur: d})
		t.mu.Unlock()
	}
}

type rttStats struct {
	wireRTTs     int
	sqlRTTs      int
	queryRTTs    int
	batchRTTs    int
	batchQueries int
	sql          []string
	entries      []rttEntry
}

func (t *routingRTTTracer) reset() {
	t.mu.Lock()
	t.queryRTTs = 0
	t.batchRTTs = 0
	t.batchQueries = 0
	t.txControl = 0
	t.sql = nil
	t.entries = nil
	t.mu.Unlock()
}

func (t *routingRTTTracer) take() rttStats {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := rttStats{
		wireRTTs:     t.queryRTTs + t.batchRTTs,
		sqlRTTs:      (t.queryRTTs - t.txControl) + t.batchRTTs,
		queryRTTs:    t.queryRTTs,
		batchRTTs:    t.batchRTTs,
		batchQueries: t.batchQueries,
		sql:          t.sql,
		entries:      t.entries,
	}
	t.queryRTTs = 0
	t.batchRTTs = 0
	t.batchQueries = 0
	t.txControl = 0
	t.sql = nil
	t.entries = nil
	return s
}

var (
	_ pgx.QueryTracer = (*routingRTTTracer)(nil)
	_ pgx.BatchTracer = (*routingRTTTracer)(nil)
)

type routingBatchFixture struct {
	pool       *pgxpool.Pool
	traced     *pgxpool.Pool
	tracer     *routingRTTTracer
	org        string
	corpusID   string
	genID      string
	planA      string
	planB      string
	pluginA    string
	pluginB    string
	spaceA     string
	spaceAEval string
	spaceB     string
	regA       registry.Registration
	regB       registry.Registration
	pinSetA    *plugins.PinSet
	pinSetB    *plugins.PinSet
}

func testPluginRegistration(t *testing.T, pluginID, servedSpace, evalSpace string) (registry.Registration, *plugins.PinSet) {
	t.Helper()
	servedName, _, _ := strings.Cut(servedSpace, "@")
	evalName, _, _ := strings.Cut(evalSpace, "@")
	manifest := fmt.Sprintf(`id: %s
version: 0.1.0
compatibility:
  engine: ">=0.1.0 <0.3.0"
  plugin_api: ">=0.8.0 <0.9.0"
contributions:
  ingestion:
    spaces:
      %s:
        version: "1"
        model: fake/routing
        dimensions: 4
        metric: cosine
        indexes: [text]
        query_modalities: [text]
      %s:
        version: "1"
        model: fake/routing
        dimensions: 4
        metric: cosine
        indexes: [text]
        query_modalities: [text]
    timeout_ms: 5000
    query_timeout_ms: 1000
    limits:
      max_segments: 256
`, pluginID, servedName, evalName)
	pin, err := plugins.LoadPinManifest([]byte(manifest), "routing fixture", plugins.PinConfig{
		Endpoint: "http://127.0.0.1:1",
		Spaces:   map[string]string{servedName: plugins.SpaceServed, evalName: plugins.SpaceEvaluation},
	})
	if err != nil {
		t.Fatal(err)
	}
	set, err := plugins.NewPinSet([]*plugins.Pin{pin})
	if err != nil {
		t.Fatal(err)
	}
	r := registry.FromPins(set).Registrations[0]
	r.State = registry.StateActive
	return r, set
}

// seedRoutingBatchFixture creates a fresh isolated database with n records
// distributed across coverage states so scan, reconcile, recovery, and serving
// projection paths all exercise realistic mixed batches.
func seedRoutingBatchFixture(t *testing.T, ctx context.Context, n int) *routingBatchFixture {
	t.Helper()
	pool := MigratedAdapterPool(t, ctx)
	tracer := &routingRTTTracer{}
	traced := tracedPool(t, ctx, pool, tracer)

	f := &routingBatchFixture{
		pool:       pool,
		traced:     traced,
		tracer:     tracer,
		org:        "org-routing-batch",
		corpusID:   "corpus-routing-batch",
		genID:      "gen-routing-batch",
		planA:      "plan-a",
		planB:      "plan-b",
		pluginA:    "example.owner_a",
		pluginB:    "example.owner_b",
		spaceA:     "example.owner_a.small@1",
		spaceAEval: "example.owner_a.large@1",
		spaceB:     "example.owner_b.small@1",
	}
	f.regA, f.pinSetA = testPluginRegistration(t, f.pluginA, f.spaceA, f.spaceAEval)
	f.regB, f.pinSetB = testPluginRegistration(t, f.pluginB, f.spaceB, "example.owner_b.large@1")

	for _, sp := range []struct{ id, owner, role string }{
		{f.spaceA, f.pluginA, content.SpaceServed},
		{f.spaceAEval, f.pluginA, content.SpaceEvaluation},
		{f.spaceB, f.pluginB, content.SpaceServed},
		{"example.owner_b.large@1", f.pluginB, content.SpaceEvaluation},
	} {
		if _, err := pool.Exec(ctx, `INSERT INTO vector_spaces(id,manifest,role,metric,owner_plugin_id) VALUES($1,'{}',$3,'cosine',$2)`, sp.id, sp.owner, sp.role); err != nil {
			t.Fatal(err)
		}
	}
	ps := PluginStore{Pool: pool}
	if _, _, err := ps.RegisterPlugin(ctx, f.regA, "reg-a"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ps.RegisterPlugin(ctx, f.regB, "reg-b"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO pipeline_plans(id) VALUES($1),($2)`, f.planA, f.planB); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO pipeline_plan_roles(plan_id,role,registration_id) VALUES
		($1,'ingestion',$3),($1,'ingestion:'||$5,$3),($1,'ingestion:'||$6,$4),
		($2,'ingestion',$4),($2,'ingestion:'||$6,$4),($2,'ingestion:'||$5,$3)`,
		f.planA, f.planB, f.regA.ID, f.regB.ID, f.pluginA, f.pluginB); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO active_pipeline_plan(plan_id) VALUES($1) ON CONFLICT(singleton) DO UPDATE SET plan_id=EXCLUDED.plan_id`, f.planA); err != nil {
		t.Fatal(err)
	}

	spacesJSON, _ := json.Marshal([]content.GenerationSpace{
		{ID: f.spaceA, Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: f.pluginA},
		{ID: f.spaceAEval, Metric: "cosine", Role: content.SpaceEvaluation, OwnerPluginID: f.pluginA},
		{ID: f.spaceB, Metric: "cosine", Role: content.SpaceEvaluation, OwnerPluginID: f.pluginB},
	})
	routeJSON, _ := json.Marshal(content.IngestionRouting{Default: f.pluginA})
	if _, err := pool.Exec(ctx, `INSERT INTO projection_generations(id,collection,profile_version,active,space_id,source_namespace_projected,spaces,spaces_projected,ingestion_routing,coverage_routed)
		VALUES($1,'RoutingBatch','v1',true,$2,true,$3,true,$4,true)`, f.genID, f.spaceA, spacesJSON, routeJSON); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO corpora(organization,id,request_key,canonical_request,name,retrieval) VALUES($1,$2,'k','{}','Routing Batch','{}')`, f.org, f.corpusID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO corpus_projection_routes(organization,corpus_id,generation_id) VALUES($1,$2,$3)`, f.org, f.corpusID, f.genID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO content_blobs(organization,blob_id,object_key,sha256,byte_length) VALUES($1,'blob-text','k/text','sha-text',10),($1,'blob-manifest','k/manifest','sha-manifest',2)`, f.org); err != nil {
		t.Fatal(err)
	}

	// Distribution across i = 1..n:
	// - i % 16 == 0: withdrawn (ineligible)
	// - i % 8 == 1:  no projection_coverage for pluginA
	// - i % 4 == 2:  covered in spaceA only, missing target spaceAEval (2 missing segments)
	// - others:      covered in both spaceA and spaceAEval (0 missing segments)
	stmts := []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO records(organization,id,corpus_id,namespace,record_key,acceptance_order,desired_order,desired_version_id,current_version_id,withdrawn)
		 SELECT $1, 'rec-'||lpad(i::text,4,'0'), $2, 'ns', 'key-'||lpad(i::text,4,'0'), i, i, 'ver-'||lpad(i::text,4,'0'), 'ver-'||lpad(i::text,4,'0'), (i % 16 = 0)
		 FROM generate_series(1, $3::int) i`, []any{f.org, f.corpusID, n}},
		{`INSERT INTO accepted_revisions(organization,record_id,slot,digest,version_id,acceptance_order,source_position,command,source_media_type)
		 SELECT $1, 'rec-'||lpad(i::text,4,'0'), 's1', 'dig-'||lpad(i::text,4,'0'), 'ver-'||lpad(i::text,4,'0'), i, '', '{}', 'text/plain'
		 FROM generate_series(1, $2::int) i`, []any{f.org, n}},
		{`INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,source_position,text_blob_id,manifest_blob_id,provenance,baseline_ready,quarantined,processing)
		 SELECT $1, 'ver-'||lpad(i::text,4,'0'), 'rec-'||lpad(i::text,4,'0'), 's1', 'dig-'||lpad(i::text,4,'0'), i, '', 'blob-text', 'blob-manifest', '{}', true, false, 'idle'
		 FROM generate_series(1, $2::int) i`, []any{f.org, n}},
		{`INSERT INTO version_parts(organization,version_id,part_key,role,blob_id)
		 SELECT $1, 'ver-'||lpad(i::text,4,'0'), 'body', 'body', 'blob-text'
		 FROM generate_series(1, $2::int) i`, []any{f.org, n}},
		{`INSERT INTO ingestion_receipts(organization,id,request_key,canonical_request,command,corpus_id,record_id,acceptance_order,slot,digest,version_id,state,outcome,processing,work_queue)
		 SELECT $1, 'rcpt-'||lpad(i::text,4,'0'), 'rkey-'||lpad(i::text,4,'0'), '{}', '{}', $2, 'rec-'||lpad(i::text,4,'0'), i, 's1', 'dig-'||lpad(i::text,4,'0'), 'ver-'||lpad(i::text,4,'0'), 'resolved', 'created', 'idle', CASE WHEN i % 2 = 0 THEN 'bulk' ELSE 'live' END
		 FROM generate_series(1, $3::int) i`, []any{f.org, f.corpusID, n}},
		{`INSERT INTO segmentations(organization,id,version_id,recipe,digest)
		 SELECT $1, 'segm-'||lpad(i::text,4,'0'), 'ver-'||lpad(i::text,4,'0'), 'plugin:'||$3||'@0.1.0', 'sdig-'||lpad(i::text,4,'0')
		 FROM generate_series(1, $2::int) i`, []any{f.org, n, f.pluginA}},
		{`INSERT INTO segments(organization,id,segmentation_id,version_id,part_key,start_offset,end_offset,text_sha256)
		 SELECT $1, 'seg-'||lpad(i::text,4,'0')||'-'||s, 'segm-'||lpad(i::text,4,'0'), 'ver-'||lpad(i::text,4,'0'), 'body', s*5, s*5+4, 'tsha-'||lpad(i::text,4,'0')||'-'||s
		 FROM generate_series(1, $2::int) i CROSS JOIN generate_series(0, 1) s`, []any{f.org, n}},
		{`INSERT INTO projection_coverage(organization,version_id,generation_id,segmentation_id,plugin_id,role)
		 SELECT $1, 'ver-'||lpad(i::text,4,'0'), $4, 'segm-'||lpad(i::text,4,'0'), $3, 'served'
		 FROM generate_series(1, $2::int) i WHERE i % 8 <> 1`, []any{f.org, n, f.pluginA, f.genID}},
	}
	for idx, st := range stmts {
		if _, err := pool.Exec(ctx, st.sql, st.args...); err != nil {
			t.Fatalf("seed stmt %d: %v", idx, err)
		}
	}

	var orgNum int64
	if err := pool.QueryRow(ctx, `INSERT INTO storage_organizations(organization) VALUES($1) ON CONFLICT(organization) DO UPDATE SET organization=EXCLUDED.organization RETURNING id`, f.org).Scan(&orgNum); err != nil {
		t.Fatal(err)
	}
	var spaceANum, spaceAEvalNum int
	if err := pool.QueryRow(ctx, `INSERT INTO storage_spaces(space_id) VALUES($1) ON CONFLICT(space_id) DO UPDATE SET space_id=EXCLUDED.space_id RETURNING id`, f.spaceA).Scan(&spaceANum); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO storage_spaces(space_id) VALUES($1) ON CONFLICT(space_id) DO UPDATE SET space_id=EXCLUDED.space_id RETURNING id`, f.spaceAEval).Scan(&spaceAEvalNum); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO storage_segments(organization_id,segment_id)
		SELECT $1, 'seg-'||lpad(i::text,4,'0')||'-'||s FROM generate_series(1, $2::int) i CROSS JOIN generate_series(0, 1) s`, orgNum, n); err != nil {
		t.Fatal(err)
	}
	coverSpace := func(spaceNum int, spaceTag string, filterSQL string) {
		if _, err := pool.Exec(ctx, `WITH files AS (
			INSERT INTO embedding_files(organization_id,version_id,segmentation_id,space_id,corpus_id,recipe,producer,object_key,sha256,byte_length,dimensions,row_count,presence)
			SELECT $1, 'ver-'||lpad(i::text,4,'0'), 'segm-'||lpad(i::text,4,'0'), $2, $3, 'plugin:'||$4||'@0.1.0', 'test', 'obj/'||$5::text||'/'||lpad(i::text,4,'0'), decode(md5('f-'||$5::text||'-'||lpad(i::text,4,'0')), 'hex'), 32, 4, 2, E'\\x03'::bytea
			FROM generate_series(1, $6::int) i WHERE `+filterSQL+`
			RETURNING id, segmentation_id
		), cov AS (
			INSERT INTO compact_embedding_coverage(organization_id,file_id,generation_id,covered)
			SELECT $1, id, $7, E'\\x03'::bytea FROM files
		)
		INSERT INTO compact_embeddings(organization_id,segment_id,space_id,file_id,ordinal,vector_sha256,artifact_sha256)
		SELECT $1, ss.id, $2, f.id, s, decode(md5('v-'||$5::text||'-'||f.segmentation_id||'-'||s), 'hex'), decode(md5('a-'||$5::text||'-'||f.segmentation_id||'-'||s), 'hex')
		FROM files f
		JOIN segments sg ON sg.organization=$8 AND sg.segmentation_id=f.segmentation_id
		JOIN storage_segments ss ON ss.organization_id=$1 AND ss.segment_id=sg.id
		JOIN LATERAL (SELECT CASE WHEN sg.id LIKE '%-0' THEN 0 ELSE 1 END AS s) ord ON true`,
			orgNum, spaceNum, f.corpusID, f.pluginA, spaceTag, n, f.genID, f.org); err != nil {
			t.Fatalf("cover space %s: %v", spaceTag, err)
		}
	}
	coverSpace(spaceANum, "a", "i % 8 <> 1")
	coverSpace(spaceAEvalNum, "aeval", "i % 8 <> 1 AND i % 4 <> 2")

	return f
}

// Owns batched scanRoutingRecords and reconcileRouting: constant O(1) PG round
// trips on a 256-record batch, exact gap counters, gap delta updates when
// records become ineligible, and revision-fenced dirty record deletion.
func TestRoutingScanAndReconcileBatch256(t *testing.T) {
	if IsolatedAdapterDatabases() {
		t.Parallel()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	f := seedRoutingBatchFixture(t, ctx, routingBatch)

	store := RoutingStore{Pool: f.traced}
	op, err := store.AcceptRouting(ctx, f.org, routing.Command{Kind: routing.KindPromotion, Target: f.spaceAEval, Key: "promo-256"})
	if err != nil {
		t.Fatal(err)
	}
	for {
		var phase string
		if err = f.pool.QueryRow(ctx, `SELECT phase FROM routing_operations WHERE id=$1`, op.ID).Scan(&phase); err != nil {
			t.Fatal(err)
		}
		if phase == "scan" {
			break
		}
		if _, err = store.StepRouting(ctx, f.org, op.ID); err != nil {
			t.Fatal(err)
		}
	}

	// Measure one full 256-record scanRoutingRecords step.
	f.tracer.reset()
	scanStart := time.Now()
	if _, err = store.StepRouting(ctx, f.org, op.ID); err != nil {
		t.Fatal(err)
	}
	scanDur := time.Since(scanStart)
	scanStats := f.tracer.take()

	var versionsMissing, segmentsMissing, requiredMissing, scanned int64
	if err = f.pool.QueryRow(ctx, `SELECT COALESCE((counters->>'versions_missing')::bigint,0),COALESCE((counters->>'segments_missing')::bigint,0),COALESCE((counters->>'required_missing')::bigint,0),COALESCE((counters->>'records_scanned')::bigint,0) FROM routing_operations WHERE id=$1`, op.ID).Scan(&versionsMissing, &segmentsMissing, &requiredMissing, &scanned); err != nil {
		t.Fatal(err)
	}
	t.Logf("SCAN 256 records: wireRTTs=%d sqlRTTs=%d batchRTTs=%d dur=%v scanned=%d versions_missing=%d segments_missing=%d required_missing=%d",
		scanStats.wireRTTs, scanStats.sqlRTTs, scanStats.batchRTTs, scanDur, scanned, versionsMissing, segmentsMissing, requiredMissing)
	if scanned != 256 || versionsMissing != 64 || segmentsMissing != 128 || requiredMissing != 64 {
		t.Fatalf("unexpected scan counters: scanned=%d versions=%d segments=%d required=%d", scanned, versionsMissing, segmentsMissing, requiredMissing)
	}
	if scanStats.sqlRTTs > 8 {
		t.Fatalf("scanRoutingRecords used %d SQL RTTs for 256 records, want <= 8", scanStats.sqlRTTs)
	}

	// Next scan step encounters an empty page (past rec-0256) and transitions to reconcile.
	f.tracer.reset()
	if _, err = store.StepRouting(ctx, f.org, op.ID); err != nil {
		t.Fatal(err)
	}
	emptyStats := f.tracer.take()
	var phase string
	if err = f.pool.QueryRow(ctx, `SELECT phase FROM routing_operations WHERE id=$1`, op.ID).Scan(&phase); err != nil {
		t.Fatal(err)
	}
	if phase != "reconcile" {
		t.Fatalf("phase after trailing empty scan = %q, want reconcile", phase)
	}
	if emptyStats.sqlRTTs > 4 {
		t.Fatalf("empty scan page used %d SQL RTTs, want <= 4", emptyStats.sqlRTTs)
	}

	// Withdraw two previously gapped records (i=2, i=6) so reconciliation must
	// delete their gaps and decrement counters accurately.
	if _, err = f.pool.Exec(ctx, `UPDATE records SET withdrawn=true WHERE organization=$1 AND id IN ('rec-0002','rec-0006')`, f.org); err != nil {
		t.Fatal(err)
	}
	if _, err = f.pool.Exec(ctx, `INSERT INTO routing_dirty_records(epoch,organization,record_id,revision)
		SELECT $1, $2, 'rec-'||lpad(i::text,4,'0'), 1 FROM generate_series(1, $3::int) i`, op.ID, f.org, routingBatch); err != nil {
		t.Fatal(err)
	}

	// Measure reconcileRouting on 256 dirty records.
	f.tracer.reset()
	recStart := time.Now()
	if _, err = store.StepRouting(ctx, f.org, op.ID); err != nil {
		t.Fatal(err)
	}
	recDur := time.Since(recStart)
	recStats := f.tracer.take()

	var remainingDirty int
	if err = f.pool.QueryRow(ctx, `SELECT count(*) FROM routing_dirty_records WHERE epoch=$1`, op.ID).Scan(&remainingDirty); err != nil {
		t.Fatal(err)
	}
	if err = f.pool.QueryRow(ctx, `SELECT COALESCE((counters->>'versions_missing')::bigint,0),COALESCE((counters->>'segments_missing')::bigint,0),COALESCE((counters->>'required_missing')::bigint,0) FROM routing_operations WHERE id=$1`, op.ID).Scan(&versionsMissing, &segmentsMissing, &requiredMissing); err != nil {
		t.Fatal(err)
	}
	t.Logf("RECONCILE 256 dirty records: wireRTTs=%d sqlRTTs=%d batchRTTs=%d dur=%v remainingDirty=%d versions_missing=%d segments_missing=%d required_missing=%d",
		recStats.wireRTTs, recStats.sqlRTTs, recStats.batchRTTs, recDur, remainingDirty, versionsMissing, segmentsMissing, requiredMissing)
	if remainingDirty != 0 {
		t.Fatalf("remaining dirty records = %d, want 0", remainingDirty)
	}
	if versionsMissing != 62 || segmentsMissing != 124 || requiredMissing != 62 {
		t.Fatalf("reconciled counters: versions=%d segments=%d required=%d, want 62/124/62", versionsMissing, segmentsMissing, requiredMissing)
	}
	if recStats.sqlRTTs > 8 {
		t.Fatalf("reconcileRouting used %d SQL RTTs for 256 dirty records, want <= 8", recStats.sqlRTTs)
	}

	// Verify revision-fenced deletion: a row whose revision advanced beyond the
	// observed revision survives the batch delete.
	if _, err = f.pool.Exec(ctx, `INSERT INTO routing_dirty_records(epoch,organization,record_id,revision) VALUES($1,$2,'rec-0001',2),($1,$2,'rec-0002',1)`, op.ID, f.org); err != nil {
		t.Fatal(err)
	}
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	w := &routingWork{org: f.org, id: op.ID, command: routing.Command{Kind: routing.KindPromotion, Target: f.spaceAEval}, settings: routingSettings{Owner: f.pluginA}}
	// Pass stale revision=1 for rec-0001 (DB has 2) and matching revision=1 for rec-0002.
	if err = store.countRoutingRecords(ctx, tx, w, []routingRecord{{org: f.org, id: "rec-0001", revision: 1}, {org: f.org, id: "rec-0002", revision: 1}}, true); err != nil {
		t.Fatal(err)
	}
	var surviving []string
	rows, err := tx.Query(ctx, `SELECT record_id FROM routing_dirty_records WHERE epoch=$1 ORDER BY record_id`, op.ID)
	if err != nil {
		t.Fatal(err)
	}
	surviving, err = pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if len(surviving) != 1 || surviving[0] != "rec-0001" {
		t.Fatalf("surviving dirty records = %v, want [rec-0001]", surviving)
	}
}

// Owns rollback fallback inheritance vs computed fallback and unchanged-format
// gap preservation in batched countRoutingRecords.
func TestRoutingScanRollbackFallbackAndPreservation(t *testing.T) {
	if IsolatedAdapterDatabases() {
		t.Parallel()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	f := seedRoutingBatchFixture(t, ctx, 4)

	// Make rec-0004 an application/pdf record whose format stays unchanged on pluginA,
	// while text/plain switches from pluginA -> pluginB in the rollback epoch.
	if _, err := f.pool.Exec(ctx, `UPDATE accepted_revisions SET source_media_type='application/pdf' WHERE organization=$1 AND record_id='rec-0004'`, f.org); err != nil {
		t.Fatal(err)
	}
	prevEpoch := "epoch-prev"
	currEpoch := "epoch-rollback"
	// Seed prior-epoch gaps:
	// - rec-0002 (text/plain): has an inherited fallback from an even older owner.
	// - rec-0004 (application/pdf, unchanged): has a prior gap that must be preserved with cutover_required=false.
	if _, err := f.pool.Exec(ctx, `INSERT INTO routing_coverage_gaps(epoch,organization,record_id,corpus_id,version_id,owner_plugin_id,space_id,missing_segments,fallback_owner,fallback_space,cutover_required) VALUES
		($1,$2,'rec-0002',$3,'ver-0002',$4,$5,2,'inherited.owner','inherited.space@1',true),
		($1,$2,'rec-0004',$3,'ver-0004',$4,$5,3,'pdf.fallback','pdf.space@1',true)`,
		prevEpoch, f.org, f.corpusID, f.pluginA, f.spaceA); err != nil {
		t.Fatal(err)
	}

	nextSpaces, _ := json.Marshal([]content.GenerationSpace{
		{ID: f.spaceB, Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: f.pluginB},
		{ID: f.spaceA, Metric: "cosine", Role: content.SpaceEvaluation, OwnerPluginID: f.pluginA},
	})
	nextRoute, _ := json.Marshal(content.IngestionRouting{
		Default: f.pluginB,
		Routes:  map[string]string{"application/pdf": f.pluginA},
	})
	if _, err := f.pool.Exec(ctx, `INSERT INTO routing_generation_settings(epoch,generation_id,space_id,spaces,ingestion_routing,coverage_routed)
		VALUES($1,$2,$3,$4,$5,true)`, currEpoch, f.genID, f.spaceB, nextSpaces, nextRoute); err != nil {
		t.Fatal(err)
	}

	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	w := &routingWork{
		org:           f.org,
		id:            currEpoch,
		previousEpoch: prevEpoch,
		previousPlan:  f.planA,
		command:       routing.Command{Kind: routing.KindRollback, Target: f.planB},
		settings: routingSettings{
			Routing: &content.IngestionRouting{Default: f.pluginB, Routes: map[string]string{"application/pdf": f.pluginA}},
			Spaces: []content.RegisteredSpace{
				{ID: f.spaceB, OwnerPluginID: f.pluginB, Role: content.SpaceServed},
				{ID: f.spaceA, OwnerPluginID: f.pluginA, Role: content.SpaceServed},
			},
		},
	}
	store := RoutingStore{Pool: f.pool}
	batch := []routingRecord{
		{org: f.org, id: "rec-0001"},
		{org: f.org, id: "rec-0002"},
		{org: f.org, id: "rec-0003"},
		{org: f.org, id: "rec-0004"},
	}
	if err = store.countRoutingRecords(ctx, tx, w, batch, false); err != nil {
		t.Fatal(err)
	}

	type gapCheck struct {
		owner, space, fbOwner, fbSpace string
		missing                        int64
		required                       bool
	}
	got := map[string]gapCheck{}
	rows, err := tx.Query(ctx, `SELECT record_id,owner_plugin_id,space_id,missing_segments,fallback_owner,fallback_space,cutover_required FROM routing_coverage_gaps WHERE epoch=$1`, currEpoch)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var recID string
		var g gapCheck
		if err = rows.Scan(&recID, &g.owner, &g.space, &g.missing, &g.fbOwner, &g.fbSpace, &g.required); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		got[recID] = g
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}

	// rec-0002 must inherit fallback from previousEpoch.
	if g := got["rec-0002"]; g.fbOwner != "inherited.owner" || g.fbSpace != "inherited.space@1" || !g.required || g.missing != 1 {
		t.Fatalf("rec-0002 gap = %+v, want inherited fallback with required=true missing=1", g)
	}
	// rec-0003 has no prior gap, so rollback computes fallback from old generation (pluginA / spaceA).
	if g := got["rec-0003"]; g.fbOwner != f.pluginA || g.fbSpace != f.spaceA || !g.required || g.missing != 1 {
		t.Fatalf("rec-0003 gap = %+v, want computed fallback (%s, %s) with required=true missing=1", g, f.pluginA, f.spaceA)
	}
	// rec-0004 (unchanged application/pdf) preserves its prior gap with cutover_required=false.
	if g := got["rec-0004"]; g.fbOwner != "pdf.fallback" || g.fbSpace != "pdf.space@1" || g.required || g.missing != 3 {
		t.Fatalf("rec-0004 preserved gap = %+v, want pdf.fallback/pdf.space@1 required=false missing=3", g)
	}
	if w.missingDelta != 4 || w.requiredDelta != 3 || w.segmentsDelta != 6 {
		t.Fatalf("deltas = (missing=%d, segments=%d, required=%d), want (4, 6, 3)", w.missingDelta, w.segmentsDelta, w.requiredDelta)
	}
}
