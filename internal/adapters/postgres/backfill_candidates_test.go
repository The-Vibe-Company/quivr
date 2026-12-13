package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/backfill"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/operations"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type backfillQueryCapture struct {
	mu      sync.Mutex
	queries []capturedBackfillQuery
}

type capturedBackfillQuery struct {
	sql  string
	args []any
}

func (c *backfillQueryCapture) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	c.mu.Lock()
	c.queries = append(c.queries, capturedBackfillQuery{
		sql:  d.SQL,
		args: append([]any(nil), d.Args...),
	})
	c.mu.Unlock()
	return ctx
}

func (*backfillQueryCapture) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (c *backfillQueryCapture) takeWindowQueries() []capturedBackfillQuery {
	return c.takeQueriesContaining("WITH record_window AS MATERIALIZED")
}

func (c *backfillQueryCapture) takeQueriesContaining(fragment string) []capturedBackfillQuery {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []capturedBackfillQuery
	for _, q := range c.queries {
		if strings.Contains(q.sql, fragment) {
			out = append(out, q)
		}
	}
	c.queries = nil
	return out
}

// seedBackfillWindowCorpus seeds a Corpus with plugin registration, active plan,
// routed generation, and storage rows ready for fast generate_series population.
func seedBackfillWindowCorpus(t *testing.T, ctx context.Context, pool *pgxpool.Pool, org, corpusID string) (opID string, g content.Generation) {
	t.Helper()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("seed %s: %v", sql, err)
		}
	}
	const (
		pluginID = "example.window_fill"
		regID    = "reg-window-fill"
		planID   = "plan-window-fill"
		genID    = "gen-window-fill"
		served   = "example.window_fill.served@1"
		target   = "example.window_fill.target@1"
	)
	exec(`INSERT INTO organization_journals(organization) VALUES($1) ON CONFLICT DO NOTHING`, org)
	exec(`INSERT INTO corpora(organization,id,request_key,canonical_request,name,retrieval)
VALUES($1,$2,$2,'','Window Corpus','{}') ON CONFLICT DO NOTHING`, org, corpusID)
	exec(`INSERT INTO content_blobs(organization,blob_id,object_key,sha256,byte_length)
VALUES($1,'blob','blob','blob',1) ON CONFLICT DO NOTHING`, org)
	exec(`INSERT INTO vector_spaces(id,manifest,role,metric,owner_plugin_id)
VALUES($1,'{}','served','cosine',$3),($2,'{}','evaluation','cosine',$3)
ON CONFLICT DO NOTHING`, served, target, pluginID)
	exec(`INSERT INTO plugin_registrations(id,plugin_id,version,endpoint,manifest_digest,contributions,roles,state)
VALUES($1,$2,'0.1.0','http://127.0.0.1:1','digest-'||$1,ARRAY['ingestion'],ARRAY['ingestion:'||$2],'active')
ON CONFLICT DO NOTHING`, regID, pluginID)
	exec(`INSERT INTO pipeline_plans(id) VALUES($1) ON CONFLICT DO NOTHING`, planID)
	exec(`INSERT INTO pipeline_plan_roles(plan_id,role,registration_id)
VALUES($1,'ingestion',$2),($1,'ingestion:'||$3,$2) ON CONFLICT DO NOTHING`, planID, regID, pluginID)
	exec(`INSERT INTO active_pipeline_plan(plan_id) VALUES($1)
ON CONFLICT(singleton) DO UPDATE SET plan_id=EXCLUDED.plan_id`, planID)
	exec(`INSERT INTO projection_generations(id,collection,profile_version,active,space_id,source_namespace_projected,spaces,spaces_projected)
VALUES($1,'WindowFill','fill',false,$2,true,
 jsonb_build_array(
  jsonb_build_object('id',$2::text,'metric','cosine','role','served','owner_plugin_id',$4::text),
  jsonb_build_object('id',$3::text,'metric','cosine','role','evaluation','owner_plugin_id',$4::text)
 ),true)
ON CONFLICT DO NOTHING`, genID, served, target, pluginID)
	exec(`INSERT INTO corpus_projection_routes(organization,corpus_id,generation_id)
VALUES($1,$2,$3) ON CONFLICT DO NOTHING`, org, corpusID, genID)
	exec(`INSERT INTO storage_organizations(organization) VALUES($1) ON CONFLICT DO NOTHING`, org)
	exec(`INSERT INTO storage_spaces(space_id) VALUES($1),($2) ON CONFLICT DO NOTHING`, served, target)

	opID = "op-backfill-" + corpusID
	exec(`INSERT INTO operations(organization,id,kind,corpus_id,request_key,canonical_request,state,target_generation_id)
VALUES($1,$2,'backfill',$3,'req-'||$2,''::bytea,'running',$4)`, org, opID, corpusID, genID)
	exec(`INSERT INTO backfills(organization,operation_id,registration_id,spaces,plan_id,checkpoint,estimate)
VALUES($1,$2,$3,ARRAY[$4],$5,'','{}')`, org, opID, regID, target, planID)

	g = content.Generation{
		ID:                       genID,
		Collection:               "WindowFill",
		ProfileVersion:           "fill",
		SpaceID:                  served,
		SourceNamespaceProjected: true,
		SpacesProjected:          true,
		Spaces: []content.GenerationSpace{
			{ID: served, Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: pluginID},
			{ID: target, Metric: "cosine", Role: content.SpaceEvaluation, OwnerPluginID: pluginID},
		},
	}
	return opID, g
}

// seedBackfillVersions populates versions [low..high] for corpusID.
// When coverTarget is true, every seeded segment also holds target-space
// coverage so BackfillCandidates treats those versions as already complete.
func seedBackfillVersions(t *testing.T, ctx context.Context, pool *pgxpool.Pool, org, corpusID string, low, high int, withdrawn, coverServed, coverTarget bool, acceptedAt time.Time) {
	t.Helper()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("seed versions [%d..%d]: %v", low, high, err)
		}
	}
	const (
		pluginID = "example.window_fill"
		genID    = "gen-window-fill"
		served   = "example.window_fill.served@1"
		target   = "example.window_fill.target@1"
	)
	prefix := corpusID + "-"
	exec(`INSERT INTO records(organization,id,corpus_id,namespace,record_key,withdrawn,current_version_id)
SELECT $1,$2||'r-'||lpad(i::text,8,'0'),$3,'ns','k-'||i,$4,$2||'v-'||lpad(i::text,8,'0')
FROM generate_series($5::int,$6::int) i`, org, prefix, corpusID, withdrawn, low, high)
	exec(`INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,source_position,text_blob_id,manifest_blob_id,provenance,baseline_ready)
SELECT $1,$2||'v-'||lpad(i::text,8,'0'),$2||'r-'||lpad(i::text,8,'0'),'text','d-'||i,1,'','blob','blob','{}',true
FROM generate_series($3::int,$4::int) i`, org, prefix, low, high)
	exec(`INSERT INTO accepted_revisions(organization,record_id,slot,digest,version_id,acceptance_order,source_position,command,source_media_type)
SELECT $1,$2||'r-'||lpad(i::text,8,'0'),'text','d-'||i,$2||'v-'||lpad(i::text,8,'0'),1,'','{}','text/plain'
FROM generate_series($3::int,$4::int) i`, org, prefix, low, high)
	exec(`INSERT INTO ingestion_receipts(organization,id,request_key,canonical_request,command,corpus_id,record_id,acceptance_order,slot,digest,version_id,state,outcome,accepted_at)
SELECT $1,$2||'rc-'||i,$2||'rq-'||i,''::bytea,'{}',$3,$2||'r-'||lpad(i::text,8,'0'),1,'text','d-'||i,$2||'v-'||lpad(i::text,8,'0'),'resolved','created',$4
FROM generate_series($5::int,$6::int) i`, org, prefix, corpusID, acceptedAt, low, high)
	exec(`INSERT INTO version_parts(organization,version_id,part_key,role,blob_id)
SELECT $1,$2||'v-'||lpad(i::text,8,'0'),'body','body','blob'
FROM generate_series($3::int,$4::int) i`, org, prefix, low, high)
	exec(`INSERT INTO segmentations(organization,id,version_id,recipe,digest)
SELECT $1,$2||'seg-'||lpad(i::text,8,'0'),$2||'v-'||lpad(i::text,8,'0'),$3,'dg-'||i
FROM generate_series($4::int,$5::int) i`, org, prefix, "plugin:"+pluginID+"@0.1.0", low, high)
	exec(`INSERT INTO segments(organization,id,segmentation_id,version_id,part_key,start_offset,end_offset,text_sha256)
SELECT $1,$2||'s-'||lpad(i::text,8,'0'),$2||'seg-'||lpad(i::text,8,'0'),$2||'v-'||lpad(i::text,8,'0'),'body',0,10,'sha-'||i
FROM generate_series($3::int,$4::int) i`, org, prefix, low, high)
	if !coverServed {
		return
	}
	exec(`INSERT INTO projection_coverage(organization,version_id,generation_id,segmentation_id,role)
SELECT $1,$2||'v-'||lpad(i::text,8,'0'),$3,$2||'seg-'||lpad(i::text,8,'0'),'served'
FROM generate_series($4::int,$5::int) i`, org, prefix, genID, low, high)
	exec(`INSERT INTO storage_segments(organization_id,segment_id)
SELECT o.id,$2||'s-'||lpad(i::text,8,'0')
FROM storage_organizations o CROSS JOIN generate_series($3::int,$4::int) i
WHERE o.organization=$1`, org, prefix, low, high)

	// One embedding_files + compact_embedding_coverage row per seeded version
	// matches real ingestion cardinality so planner checks verify indexed
	// lookups into compact_embedding_coverage as well as records/versions.
	coverSpace := func(space string) {
		exec(`WITH inserted_files AS (
 INSERT INTO embedding_files(organization_id,version_id,segmentation_id,space_id,corpus_id,recipe,producer,object_key,sha256,byte_length,dimensions,row_count,presence)
 SELECT o.id,$2||'v-'||lpad(i::text,8,'0'),$2||'seg-'||lpad(i::text,8,'0'),sp.id,$3,$4,$4,'key-'||$2||'-'||i||'-'||$5,sha256(convert_to($2||i||$5,'UTF8')),16,4,1,decode('01','hex')
 FROM storage_organizations o
 JOIN storage_spaces sp ON sp.space_id=$5
 JOIN generate_series($6::int,$7::int) i ON true
 WHERE o.organization=$1
 RETURNING id,organization_id,space_id,version_id
), inserted_embeddings AS (
 INSERT INTO compact_embeddings(organization_id,segment_id,space_id,file_id,ordinal,vector_sha256,artifact_sha256)
 SELECT f.organization_id,k.id,f.space_id,f.id,0,sha256('vec'),sha256(convert_to(f.version_id||$5,'UTF8'))
 FROM inserted_files f
 JOIN storage_segments k ON k.organization_id=f.organization_id AND k.segment_id=$2||'s-'||substring(f.version_id from length($2)+3)
)
INSERT INTO compact_embedding_coverage(organization_id,file_id,generation_id,covered)
SELECT f.organization_id,f.id,$8,decode('01','hex')
FROM inserted_files f`, org, prefix, corpusID, "plugin:"+pluginID+"@0.1.0", space, low, high, genID)
	}
	coverSpace(served)
	if coverTarget {
		coverSpace(target)
	}
}

// seedBackfillPagingCorpus is the mixed 4,121-Version fixture from the scope
// count timeout. The paging and count tests each exercise their own query.
func seedBackfillPagingCorpus(t *testing.T, ctx context.Context, pool *pgxpool.Pool, org, corpusID string, after time.Time) (string, content.Generation) {
	t.Helper()
	opID, g := seedBackfillWindowCorpus(t, ctx, pool, org, corpusID)
	before := after.Add(-24 * time.Hour)
	if _, err := pool.Exec(ctx, `UPDATE backfills SET accepted_after=$3 WHERE organization=$1 AND operation_id=$2`, org, opID, after); err != nil {
		t.Fatal(err)
	}

	// Unpublished records with NULL current_version_id must not interfere with
	// keyset cursor ordering or window termination.
	if _, err := pool.Exec(ctx, `INSERT INTO records(organization,id,corpus_id,namespace,record_key,current_version_id)
VALUES($1,'null-r-1',$2,'ns','null-1',NULL),($1,'null-r-2',$2,'ns','null-2',NULL)`, org, corpusID); err != nil {
		t.Fatal(err)
	}

	// Window 1 (1..2000): 100% covered or ineligible across every exclusion reason.
	seedBackfillVersions(t, ctx, pool, org, corpusID, 1, 700, false, true, true, after)    // already covered
	seedBackfillVersions(t, ctx, pool, org, corpusID, 701, 1200, true, true, false, after) // withdrawn
	seedBackfillVersions(t, ctx, pool, org, corpusID, 1201, 1500, false, true, false, after)
	if _, err := pool.Exec(ctx, `INSERT INTO tombstones(organization,record_id)
SELECT $1,$2||'r-'||lpad(i::text,8,'0') FROM generate_series(1201,1500) i`, org, corpusID+"-"); err != nil {
		t.Fatal(err)
	}
	seedBackfillVersions(t, ctx, pool, org, corpusID, 1501, 1800, false, false, false, after) // unenriched
	seedBackfillVersions(t, ctx, pool, org, corpusID, 1801, 2000, false, true, false, before) // before accepted_after

	// Window 2 (2001..4000): a second full window that is 100% already covered.
	seedBackfillVersions(t, ctx, pool, org, corpusID, 2001, 4000, false, true, true, after)

	// Window 3 (4001..4120): 120 versions with mixed gaps so eligible count (> 50)
	// exceeds the page limit and forces multi-page resumption within the window.
	seedBackfillVersions(t, ctx, pool, org, corpusID, 4001, 4050, false, true, false, after) // 50 eligible
	seedBackfillVersions(t, ctx, pool, org, corpusID, 4051, 4060, false, true, true, after)  // 10 covered gap
	seedBackfillVersions(t, ctx, pool, org, corpusID, 4061, 4070, true, true, false, after)  // 10 withdrawn gap
	seedBackfillVersions(t, ctx, pool, org, corpusID, 4071, 4120, false, true, false, after) // 50 eligible

	// The last short page has an ineligible suffix after its final candidate.
	seedBackfillVersions(t, ctx, pool, org, corpusID, 4121, 4121, true, false, false, after)

	return opID, g
}

type windowBackfillPlugin struct {
	backfill.Deriver
}

func (windowBackfillPlugin) Owns(context.Context, string) bool { return true }

func (windowBackfillPlugin) Ingestion(context.Context, string) (string, string, error) {
	return "plan-window-fill", "reg-window-fill", nil
}

type unavailableBackfillContent struct {
	backfill.Content
	versions []string
	failOnce string
}

var errTemporaryBackfillRead = errors.New("temporary canonical read failure")

func (c *unavailableBackfillContent) TrustedVersion(_ context.Context, _, _, _, versionID string) (content.Version, error) {
	if versionID == c.failOnce {
		c.failOnce = ""
		return content.Version{}, errTemporaryBackfillRead
	}
	c.versions = append(c.versions, versionID)
	return content.Version{}, corpus.ErrNotFound
}

// Owns the per-step window budget and durable paging through the real worker
// and database. Candidate outcomes use the worker's unavailable-Version path.
func TestBackfillCandidatesKeysetWindowAdvancementAndPaging(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	basePool := indexedAdapterPool(t, ctx)
	capture := &backfillQueryCapture{}
	cfg := basePool.Config()
	cfg.ConnConfig.Tracer = capture
	tracedPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tracedPool.Close)

	const org = "example-window"
	const corpusID = "multi"
	after := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	opID, g := seedBackfillPagingCorpus(t, ctx, basePool, org, corpusID, after)
	// Paging starts with the one-time count already recorded.
	if _, err := basePool.Exec(ctx, `UPDATE operations SET counters='{"versions_in_scope":100}'
WHERE organization=$1 AND id=$2`, org, opID); err != nil {
		t.Fatalf("record initial scope count: %v", err)
	}

	var wantIDs []string
	for i := 4001; i <= 4050; i++ {
		wantIDs = append(wantIDs, fmt.Sprintf("%s-v-%08d", corpusID, i))
	}
	for i := 4071; i <= 4120; i++ {
		wantIDs = append(wantIDs, fmt.Sprintf("%s-v-%08d", corpusID, i))
	}

	store := BackfillStore{Pool: tracedPool}
	canonical := &unavailableBackfillContent{failOnce: "multi-v-00004117"}
	worker := backfill.Backfiller{
		Store: store, Content: canonical, Plugin: windowBackfillPlugin{}, Pinned: windowBackfillPlugin{},
		Settings: backfill.Settings{Rate: 30, Concurrency: 1},
	}
	ops := OperationStore{Pool: basePool}
	versionID := func(i int) string { return fmt.Sprintf("%s-v-%08d", corpusID, i) }
	var checkpoint string
	for i, step := range []struct {
		next    int
		windows int
		skipped int
		done    bool
		err     error
	}{
		{next: 4000, windows: 2}, // Scan-only: the next window contains candidates.
		{next: 4030, windows: 1, skipped: 30},
		{next: 4080, windows: 1, skipped: 60},
		{next: 4110, windows: 1, skipped: 90},
		{next: 4116, windows: 1, skipped: 96, err: errTemporaryBackfillRead},
		{next: 4121, windows: 1, skipped: 100}, // Includes the ineligible suffix.
		{next: 4121, windows: 1, skipped: 100, done: true},
	} {
		progress, err := worker.Step(ctx, org, opID)
		if !errors.Is(err, step.err) {
			t.Fatalf("step %d after %q: got error %v, want %v", i+1, checkpoint, err, step.err)
		}
		queries := capture.takeWindowQueries()
		if len(queries) != step.windows {
			t.Fatalf("step %d ran %d window queries, want %d", i+1, len(queries), step.windows)
		}
		if cursor := queries[0].args[10]; cursor != checkpoint {
			t.Fatalf("step %d began scanning after %q, want %q", i+1, cursor, checkpoint)
		}
		if i == 0 && queries[1].args[10] != versionID(2000) {
			t.Fatalf("second window began after %q, want %q", queries[1].args[10], versionID(2000))
		}
		op, err := ops.Operation(ctx, org, opID)
		if err != nil {
			t.Fatalf("step %d reading progress: %v", i+1, err)
		}
		checkpoint = versionID(step.next)
		wantState := operations.StateRunning
		if step.done {
			wantState = operations.StateSucceeded
		}
		if op.Backfill.Checkpoint != checkpoint || op.Counters["versions_skipped"] != step.skipped ||
			progress.Done != step.done || op.State != wantState {
			t.Fatalf("step %d checkpoint=%q skipped=%d done=%v state=%s, want %q %d %v %s",
				i+1, op.Backfill.Checkpoint, op.Counters["versions_skipped"], progress.Done, op.State,
				checkpoint, step.skipped, step.done, wantState)
		}
	}
	collected := canonical.versions
	if len(collected) != len(wantIDs) {
		t.Fatalf("collected %d candidates, want %d", len(collected), len(wantIDs))
	}
	for i := range wantIDs {
		if collected[i] != wantIDs[i] {
			t.Fatalf("candidate[%d] = %q, want %q", i, collected[i], wantIDs[i])
		}
	}

	// Zero limit returns an empty slice without querying windows.
	capture.takeWindowQueries()
	zero, resume, err := store.BackfillCandidates(ctx, org, opID, g, 0)
	if err != nil || len(zero) != 0 || resume != "" {
		t.Fatalf("limit=0 got (%d, %q, %v), want (0, empty resume, nil)", len(zero), resume, err)
	}
	if qs := capture.takeWindowQueries(); len(qs) != 0 {
		t.Fatalf("limit=0 executed %d window queries, want 0", len(qs))
	}

	// Canceled context fails cleanly before looping.
	canceledCtx, cancelNow := context.WithCancel(ctx)
	cancelNow()
	if _, _, err := store.BackfillCandidates(canceledCtx, org, opID, g, 10); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled BackfillCandidates err = %v, want context.Canceled", err)
	}

	// Empty corpus terminates cleanly in one window query.
	emptyOpID, emptyG := seedBackfillWindowCorpus(t, ctx, basePool, org, "empty-corpus")
	capture.takeWindowQueries()
	empty, resume, err := store.BackfillCandidates(ctx, org, emptyOpID, emptyG, 50)
	if err != nil || len(empty) != 0 || resume != "" {
		t.Fatalf("empty corpus got (%d, %q, %v), want (0, empty resume, nil)", len(empty), resume, err)
	}
	if qs := capture.takeWindowQueries(); len(qs) != 1 {
		t.Fatalf("empty corpus ran %d window queries, want 1", len(qs))
	}

	// All-covered multi-window corpus terminates cleanly without looping forever.
	coveredOpID, coveredG := seedBackfillWindowCorpus(t, ctx, basePool, org, "covered-corpus")
	seedBackfillVersions(t, ctx, basePool, org, "covered-corpus", 1, 2300, false, true, true, after)
	capture.takeWindowQueries()
	covered, resume, err := store.BackfillCandidates(ctx, org, coveredOpID, coveredG, 50)
	if err != nil || len(covered) != 0 || resume != "" {
		t.Fatalf("all-covered corpus got (%d, %q, %v), want (0, empty resume, nil)", len(covered), resume, err)
	}
	if qs := capture.takeWindowQueries(); len(qs) != 2 {
		t.Fatalf("all-covered 2300-row corpus ran %d window queries, want 2", len(qs))
	}
}

// Owns the scope count's buffer-work budget on the mixed paging fixture
// before autoanalyze can correct the planner's cardinality estimates.
func TestBackfillScopeCountUsesIndexedLookups(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	pool := indexedAdapterPool(t, ctx)

	// Exclude autoanalyze on the newly loaded scope relations. This lock is
	// compatible with the fixture inserts and the count's AccessShareLock.
	statsLock, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer statsLock.Rollback(context.Background())
	if _, err := statsLock.Exec(ctx, `LOCK TABLE records, record_versions, accepted_revisions,
 ingestion_receipts, tombstones, projection_coverage IN SHARE UPDATE EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}

	const org = "example-window"
	opID, _ := seedBackfillPagingCorpus(t, ctx, pool, org, "multi", time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC))
	capture := &backfillQueryCapture{}
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = capture
	cfg.ConnConfig.RuntimeParams["random_page_cost"] = "1.1" // The adapter CI setting.
	tracedPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer tracedPool.Close()

	if _, err := (BackfillStore{Pool: tracedPool}).CarryBackfillSpaces(ctx, org, opID); err != nil {
		t.Fatalf("carry spaces and count scope: %v", err)
	}
	op, err := (OperationStore{Pool: pool}).Operation(ctx, org, opID)
	if err != nil || op.Counters["versions_in_scope"] != 100 {
		t.Fatalf("versions_in_scope = %d (%v), want 100", op.Counters["versions_in_scope"], err)
	}
	queries := capture.takeQueriesContaining("SELECT count(*) FROM")
	if len(queries) != 1 {
		t.Fatalf("observed %d count queries, want 1", len(queries))
	}

	var raw []byte
	if err := tracedPool.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, SETTINGS, TIMING OFF, FORMAT JSON) "+queries[0].sql, queries[0].args...).Scan(&raw); err != nil {
		t.Fatalf("explain scope count: %v", err)
	}
	// The original plan touches 232k buffers. Allow headroom above the 130k
	// from the indexed lookups, without permitting repeated generation scans.
	const maxBlocks = 175_000
	blocks := queueWorkBlocks(t, raw)
	if blocks > maxBlocks {
		t.Fatalf("scope count touched %d shared blocks, budget %d\n%s", blocks, maxBlocks, raw)
	}
	t.Logf("scope count touched %d shared blocks\n%s", blocks, raw)
}

// Owns the EXPLAIN access-path contract of BackfillCandidates: each window uses
// records_by_current_version Index Scan bounded to the window size (never a
// full-corpus Seq Scan or unbounded current_versions materialization), and
// buffer work stays O(window) as the Corpus grows from 2,500 to 10,000 rows
// under both stale and fresh statistics.
func TestBackfillCandidatesUsesBoundedIndexScan(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	basePool := indexedAdapterPool(t, ctx)
	capture := &backfillQueryCapture{}
	cfg := basePool.Config()
	cfg.ConnConfig.Tracer = capture
	tracedPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tracedPool.Close)

	const org = "example-explain"
	const corpusID = "scale"
	opID, g := seedBackfillWindowCorpus(t, ctx, basePool, org, corpusID)
	accepted := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)

	// Seed a neighbour corpus and tombstones to ensure planner rejects full-table
	// scans and hash anti-joins on tombstones even before ANALYZE.
	if _, err := basePool.Exec(ctx, `INSERT INTO corpora(organization,id,request_key,canonical_request,name,retrieval)
VALUES($1,'other','other','','Other','{}')`, org); err != nil {
		t.Fatal(err)
	}
	seedBackfillVersions(t, ctx, basePool, org, "other", 1, 2000, false, true, false, accepted)
	if _, err := basePool.Exec(ctx, `INSERT INTO tombstones(organization,record_id)
SELECT $1,'other-r-'||lpad(i::text,8,'0') FROM generate_series(1,2000) i`, org); err != nil {
		t.Fatal(err)
	}

	const pageLimit = 200
	windowBound := float64(backfillCandidateWindowSize(pageLimit))
	store := BackfillStore{Pool: tracedPool}

	var baselineBlocks int
	for _, size := range []int{2500, 10000} {
		low := 1
		if size == 10000 {
			low = 2501
		}
		seedBackfillVersions(t, ctx, basePool, org, corpusID, low, size, false, true, false, accepted)

		for _, stats := range []string{"stale", "fresh"} {
			if stats == "fresh" {
				if _, err := basePool.Exec(ctx, `ANALYZE`); err != nil {
					t.Fatal(err)
				}
			}
			t.Run(fmt.Sprintf("rows=%d/%s", size, stats), func(t *testing.T) {
				capture.takeWindowQueries()
				candidates, _, err := store.BackfillCandidates(ctx, org, opID, g, pageLimit)
				if err != nil {
					t.Fatalf("BackfillCandidates: %v", err)
				}
				if len(candidates) != pageLimit {
					t.Fatalf("got %d candidates, want %d", len(candidates), pageLimit)
				}
				qs := capture.takeWindowQueries()
				if len(qs) != 1 {
					t.Fatalf("expected 1 bounded window query, got %d", len(qs))
				}
				var raw []byte
				if err := basePool.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+qs[0].sql, qs[0].args...).Scan(&raw); err != nil {
					t.Fatalf("EXPLAIN BackfillCandidates window: %v", err)
				}
				assertBackfillWindowPlanBounded(t, raw, windowBound)
				blocks := queueWorkBlocks(t, raw)
				t.Logf("rows=%d stats=%s: page=%d window=%d shared_buffers=%d", size, stats, pageLimit, int(windowBound), blocks)
				if size == 2500 && stats == "fresh" {
					baselineBlocks = blocks
				} else if size == 10000 && stats == "fresh" && baselineBlocks > 0 && blocks > 2*baselineBlocks+200 {
					t.Fatalf("window buffer reads grew with corpus size: 2500 rows=%d -> 10000 rows=%d\nplan: %s", baselineBlocks, blocks, raw)
				}
			})
		}
	}
}

func assertBackfillWindowPlanBounded(t *testing.T, raw []byte, windowBound float64) {
	t.Helper()
	type planNode struct {
		Kind        string     `json:"Node Type"`
		Relation    string     `json:"Relation Name"`
		IndexName   string     `json:"Index Name"`
		CTEName     string     `json:"CTE Name"`
		SubplanName string     `json:"Subplan Name"`
		Rows        float64    `json:"Actual Rows"`
		Loops       float64    `json:"Actual Loops"`
		Filtered    float64    `json:"Rows Removed by Filter"`
		Plans       []planNode `json:"Plans"`
	}
	var explained []struct{ Plan planNode }
	if err := json.Unmarshal(raw, &explained); err != nil || len(explained) != 1 {
		t.Fatalf("invalid EXPLAIN JSON: %s (%v)", raw, err)
	}
	usedCurrentVersionIndex := false
	var recordsVisited float64
	var walk func(planNode)
	walk = func(n planNode) {
		switch n.Relation {
		case "records":
			if n.Kind == "Seq Scan" {
				t.Fatalf("BackfillCandidates window did Seq Scan on records: %s", raw)
			}
			if n.IndexName == "records_by_current_version" {
				usedCurrentVersionIndex = true
			}
			recordsVisited += (n.Rows + n.Filtered) * n.Loops
		case "record_versions", "accepted_revisions", "ingestion_receipts", "projection_coverage", "segments", "tombstones", "compact_embeddings", "compact_embedding_coverage":
			if n.Kind == "Seq Scan" && n.Loops > 0 {
				t.Fatalf("BackfillCandidates window did Seq Scan on %s: %s", n.Relation, raw)
			}
		}
		if n.SubplanName == "CTE current_versions" && n.Rows > windowBound {
			t.Fatalf("current_versions CTE materialized %.0f rows, want <= %.0f: %s", n.Rows, windowBound, raw)
		}
		for _, child := range n.Plans {
			walk(child)
		}
	}
	walk(explained[0].Plan)
	if !usedCurrentVersionIndex {
		t.Fatalf("BackfillCandidates window did not use records_by_current_version index: %s", raw)
	}
	if recordsVisited > windowBound {
		t.Fatalf("BackfillCandidates window visited %.0f records rows, want <= %.0f: %s", recordsVisited, windowBound, raw)
	}
}
