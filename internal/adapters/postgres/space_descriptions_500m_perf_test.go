package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Compile-time check: Postgres SpaceStore satisfies retrieval.VectorSpaceBatchDescriber.
var _ retrieval.VectorSpaceBatchDescriber = SpaceStore{}

type spaceDesc500mPerfExchangeTracer struct {
	mu      sync.Mutex
	queries int
	batches int
}

func (tr *spaceDesc500mPerfExchangeTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	tr.mu.Lock()
	tr.queries++
	tr.mu.Unlock()
	return ctx
}

func (*spaceDesc500mPerfExchangeTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
}

func (tr *spaceDesc500mPerfExchangeTracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	tr.mu.Lock()
	tr.batches++
	tr.mu.Unlock()
	return ctx
}

func (*spaceDesc500mPerfExchangeTracer) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {
}

func (*spaceDesc500mPerfExchangeTracer) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {
}

func (tr *spaceDesc500mPerfExchangeTracer) spaceDesc500mPerfTake() (queries, batches int) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	queries, batches = tr.queries, tr.batches
	tr.queries, tr.batches = 0, 0
	return queries, batches
}

func spaceDesc500mPerfAssertRowBound(t *testing.T, raw []byte, bound float64) {
	t.Helper()
	type planNode struct {
		Kind        string     `json:"Node Type"`
		Relation    string     `json:"Relation Name"`
		Rows        float64    `json:"Actual Rows"`
		Loops       float64    `json:"Actual Loops"`
		Filtered    float64    `json:"Rows Removed by Filter"`
		Rechecked   float64    `json:"Rows Removed by Index Recheck"`
		IndexCond   string     `json:"Index Cond"`
		RecheckCond string     `json:"Recheck Cond"`
		Plans       []planNode `json:"Plans"`
	}
	var explained []struct{ Plan planNode }
	if err := json.Unmarshal(raw, &explained); err != nil || len(explained) != 1 {
		t.Fatalf("invalid EXPLAIN: %s (%v)", raw, err)
	}
	visited := map[string]float64{}
	var walk func(planNode)
	walk = func(node planNode) {
		switch node.Relation {
		case "records", "record_versions", "projection_coverage", "tombstones":
			if node.Relation != "tombstones" && node.Loops > 0 && (node.Kind == "Seq Scan" || (node.IndexCond == "" && node.RecheckCond == "")) {
				t.Fatalf("scanned %s without an index condition: %s", node.Relation, raw)
			}
			visited[node.Relation] += (node.Rows + node.Filtered + node.Rechecked) * node.Loops
		}
		for _, child := range node.Plans {
			walk(child)
		}
	}
	walk(explained[0].Plan)
	for relation, rows := range visited {
		if rows > bound {
			t.Fatalf("visited %.0f %s rows, target bound %.0f: %s", rows, relation, bound, raw)
		}
	}
}

func spaceDesc500mPerfCountParens(sql string) int {
	depth := 0
	for _, r := range sql {
		switch r {
		case '(':
			depth++
		case ')':
			depth--
		}
	}
	return depth
}

func TestSpaceDesc500mPerfBatchInterfaceAndEmptyInput(t *testing.T) {
	t.Parallel()
	var store SpaceStore
	gens, spaces, err := store.DescribeVectorSpacesBatch(t.Context(), "example", nil)
	if err != nil {
		t.Fatalf("empty batch returned error: %v", err)
	}
	if len(gens) != 0 || len(spaces) != 0 {
		t.Fatalf("empty batch returned non-empty maps: gens=%v spaces=%v", gens, spaces)
	}
}

func TestSpaceDesc500mPerfPresenceSQLAvoidsFullCorpusScan(t *testing.T) {
	t.Parallel()
	sql := spaceOwnerPresenceSQL
	if depth := spaceDesc500mPerfCountParens(sql); depth != 0 {
		t.Fatalf("unbalanced parens in spaceOwnerPresenceSQL: depth=%d", depth)
	}
	required := []string{
		"WITH RECURSIVE zz(p_ver,r_ver) AS",
		"ORDER BY pc.version_id LIMIT 1",
		"ORDER BY r.current_version_id LIMIT 1",
		"pc.version_id>=zz.r_ver AND pc.version_id>zz.p_ver",
		"r.current_version_id>=p0.version_id",
		"r.current_version_id>=next_p.version_id",
		"r.current_version_id=zz.p_ver",
		"gap.corpus_id=$2",
		"WHERE zz.p_ver=zz.r_ver AND",
	}
	for _, want := range required {
		if !strings.Contains(sql, want) {
			t.Fatalf("spaceOwnerPresenceSQL missing %q:\n%s", want, sql)
		}
	}
	// Ensure the old unbounded full-corpus records scan branch is gone.
	forbidden := "UNION ALL\n  SELECT r.* FROM records r WHERE r.organization=$1 AND r.corpus_id=$2"
	if strings.Contains(sql, forbidden) {
		t.Fatalf("spaceOwnerPresenceSQL still contains unbounded records scan:\n%s", sql)
	}

	// Verify visibility wrapping keeps balanced parens and exact arg numbering.
	delegated := visibility.WithPrincipals(t.Context(), []string{"role:reader"})
	args := []any{"example", "corpus-a"}
	descSQL := describeVectorSpacesSQL(delegated, &args)
	if depth := spaceDesc500mPerfCountParens(descSQL); depth != 0 {
		t.Fatalf("unbalanced parens in delegated describeVectorSpacesSQL: depth=%d", depth)
	}
	if len(args) != 4 {
		t.Fatalf("delegated describeVectorSpacesSQL args len=%d, want 4", len(args))
	}
	if !strings.Contains(descSQL, "$3::text[]") || !strings.Contains(descSQL, "$4::text[]") {
		t.Fatalf("delegated describeVectorSpacesSQL missing visibility placeholders $3/$4:\n%s", descSQL)
	}
}

// Reproduces the 500M-scale Audit B scenario: in a shared default generation
// where an optional/image plugin has >=1 coverage row in another Corpus,
// probing a large text-only Corpus must NOT scan all records of that Corpus,
// while preserving 100% parity across shared, per-corpus, empty, multi-plugin,
// and visibility-restricted Corpora.
func TestSpaceDesc500mPerfSharedGenOptionalPluginDoesNotScanLargeCorpus(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	pool := indexedAdapterPool(t, ctx)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO corpora(organization,id,request_key,canonical_request,name,retrieval)
SELECT 'example',id,id,'',id,'{}' FROM unnest(ARRAY['large-text','small-image','empty','multi-plugin','owned-sparse']) id;
INSERT INTO content_blobs(organization,blob_id,object_key,sha256,byte_length)
VALUES('example','blob','fixture','fixture',1);
INSERT INTO vector_spaces(id,manifest,owner_plugin_id,role)
VALUES
 ('text-served','{}','example.text','served'),
 ('image-served','{}','example.image','served'),
 ('eval-space','{}','example.eval','evaluation');
INSERT INTO projection_generations(id,collection,profile_version,active,space_id,spaces_projected,spaces)
VALUES('shared-gen','shared-gen','fixture',true,'text-served',true,
 '[{"id":"text-served","role":"served","owner_plugin_id":"example.text"},
   {"id":"image-served","role":"served","owner_plugin_id":"example.image"},
   {"id":"eval-space","role":"evaluation","owner_plugin_id":"example.eval"}]');
INSERT INTO projection_generations(id,collection,profile_version,active,space_id,spaces_projected,spaces,organization,corpus_id)
VALUES('owned-gen','owned-gen','fixture',false,'text-served',true,
 '[{"id":"text-served","role":"served","owner_plugin_id":"example.text"}]','example','owned-sparse');
INSERT INTO corpus_projection_routes(organization,corpus_id,generation_id)
VALUES('example','owned-sparse','owned-gen');
INSERT INTO visibility_grants(organization,corpus_id,source_namespace,visibility,allowed_principals)
VALUES('example','multi-plugin','docs','public','{}')`)

	seedCorpus := func(corpusID string, count int, coverText bool) {
		t.Helper()
		exec(`INSERT INTO records(organization,id,corpus_id,namespace,record_key,current_version_id)
SELECT 'example',$1||'-rec-'||lpad(i::text,5,'0'),$1,'docs',i::text,$1||'-ver-'||lpad(i::text,5,'0')
FROM generate_series(1,$2::int) i`, corpusID, count)
		exec(`INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,
 source_position,text_blob_id,manifest_blob_id,provenance,baseline_ready)
SELECT 'example',$1||'-ver-'||lpad(i::text,5,'0'),$1||'-rec-'||lpad(i::text,5,'0'),'current',i::text,1,'','blob','blob','{}',true
FROM generate_series(1,$2::int) i`, corpusID, count)
		if coverText {
			exec(`INSERT INTO segmentations(organization,id,version_id,recipe,digest)
SELECT 'example',$1||'-txt-seg-'||lpad(i::text,5,'0'),$1||'-ver-'||lpad(i::text,5,'0'),'plugin:example.text@1.0.0',i::text
FROM generate_series(1,$2::int) i`, corpusID, count)
			exec(`INSERT INTO projection_coverage(organization,version_id,generation_id,segmentation_id,plugin_id,role)
SELECT 'example',$1||'-ver-'||lpad(i::text,5,'0'),'shared-gen',$1||'-txt-seg-'||lpad(i::text,5,'0'),'example.text','served'
FROM generate_series(1,$2::int) i`, corpusID, count)
		}
	}

	// Large text-only Corpus (5,000 records, 0 image rows) vs tiny image-only
	// Corpus (3 image rows, including one version_id mid-way through large-text's
	// key range). Each version holds at most one role='served' owner row to
	// satisfy projection_coverage_served.
	seedCorpus("large-text", 5000, true)
	seedCorpus("small-image", 3, false)
	exec(`INSERT INTO records(organization,id,corpus_id,namespace,record_key,current_version_id)
VALUES('example','small-image-rec-mid','small-image','docs','mid','large-text-ver-02500-img');
INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,
 source_position,text_blob_id,manifest_blob_id,provenance,baseline_ready)
VALUES('example','large-text-ver-02500-img','small-image-rec-mid','current','mid',1,'','blob','blob','{}',true);
INSERT INTO segmentations(organization,id,version_id,recipe,digest)
SELECT 'example','small-image-img-seg-'||lpad(i::text,5,'0'),'small-image-ver-'||lpad(i::text,5,'0'),'plugin:example.image@1.0.0',i::text
FROM generate_series(1,3) i
UNION ALL
SELECT 'example','small-image-img-seg-mid','large-text-ver-02500-img','plugin:example.image@1.0.0','mid';
INSERT INTO projection_coverage(organization,version_id,generation_id,segmentation_id,plugin_id,role)
SELECT 'example','small-image-ver-'||lpad(i::text,5,'0'),'shared-gen','small-image-img-seg-'||lpad(i::text,5,'0'),'example.image','served'
FROM generate_series(1,3) i
UNION ALL
SELECT 'example','large-text-ver-02500-img','shared-gen','small-image-img-seg-mid','example.image','served'`)

	// Multi-plugin Corpus: records 4..49 are served by example.text; records
	// 1, 2, 3, 50 are served by example.image (1..3 are withdrawn/quarantined/
	// tombstoned; only 50 is eligible and restricted to role:image-reader).
	seedCorpus("multi-plugin", 50, false)
	exec(`INSERT INTO segmentations(organization,id,version_id,recipe,digest)
SELECT 'example','multi-plugin-txt-seg-'||lpad(i::text,5,'0'),'multi-plugin-ver-'||lpad(i::text,5,'0'),'plugin:example.text@1.0.0',i::text
FROM generate_series(4,49) i;
INSERT INTO projection_coverage(organization,version_id,generation_id,segmentation_id,plugin_id,role)
SELECT 'example','multi-plugin-ver-'||lpad(i::text,5,'0'),'shared-gen','multi-plugin-txt-seg-'||lpad(i::text,5,'0'),'example.text','served'
FROM generate_series(4,49) i;
INSERT INTO segmentations(organization,id,version_id,recipe,digest)
SELECT 'example','multi-plugin-img-seg-'||lpad(i::text,5,'0'),'multi-plugin-ver-'||lpad(i::text,5,'0'),'plugin:example.image@1.0.0',i::text
FROM unnest(ARRAY[1,2,3,50]) i;
INSERT INTO projection_coverage(organization,version_id,generation_id,segmentation_id,plugin_id,role)
SELECT 'example','multi-plugin-ver-'||lpad(i::text,5,'0'),'shared-gen','multi-plugin-img-seg-'||lpad(i::text,5,'0'),'example.image','served'
FROM unnest(ARRAY[1,2,3,50]) i;
UPDATE records SET withdrawn=true WHERE organization='example' AND id='multi-plugin-rec-00001';
UPDATE record_versions SET quarantined=true WHERE organization='example' AND id='multi-plugin-ver-00002';
INSERT INTO tombstones(organization,record_id) VALUES('example','multi-plugin-rec-00003');
UPDATE records SET record_acl=ARRAY['role:image-reader'] WHERE organization='example' AND id='multi-plugin-rec-00050'`)

	// Per-corpus owned generation with 500 records and only #500 covered.
	seedCorpus("owned-sparse", 500, false)
	exec(`INSERT INTO segmentations(organization,id,version_id,recipe,digest)
VALUES('example','owned-sparse-txt-seg-00500','owned-sparse-ver-00500','plugin:example.text@1.0.0','500');
INSERT INTO projection_coverage(organization,version_id,generation_id,segmentation_id,plugin_id,role)
VALUES('example','owned-sparse-ver-00500','owned-gen','owned-sparse-txt-seg-00500','example.text','served')`)

	store := SpaceStore{Pool: pool}
	for _, stats := range []string{"stale", "fresh"} {
		if stats == "fresh" {
			exec("ANALYZE")
		}
		t.Run(stats, func(t *testing.T) {
			// Audit B proof: probing image-served on 5,000-record text-only Corpus
			// visits O(|image rows|) <= 16 rows instead of scanning 5,000 records.
			var present bool
			imgArgs := []any{"example", "large-text", "shared-gen", "example.image", "image-served"}
			if err := pool.QueryRow(ctx, spaceOwnerPresenceSQL, imgArgs...).Scan(&present); err != nil {
				t.Fatal(err)
			}
			if present {
				t.Fatal("large-text unexpectedly reported image-served present")
			}
			var raw []byte
			if err := pool.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+spaceOwnerPresenceSQL, imgArgs...).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			spaceDesc500mPerfAssertRowBound(t, raw, 16)

			// Verify full DescribeVectorSpaces parity across all 5 corpora.
			expectPresence := func(ctx context.Context, corpusID string, want map[string]int64, wantEmpty bool) {
				t.Helper()
				_, spaces, err := store.DescribeVectorSpaces(ctx, "example", corpusID)
				if err != nil {
					t.Fatalf("DescribeVectorSpaces(%s): %v", corpusID, err)
				}
				if len(spaces) != len(want) {
					t.Fatalf("%s: got %d spaces, want %d", corpusID, len(spaces), len(want))
				}
				for _, sp := range spaces {
					wantVal, ok := want[sp.ID]
					if !ok {
						t.Fatalf("%s: unexpected space %q", corpusID, sp.ID)
					}
					if sp.ServingSegments == nil || *sp.ServingSegments != wantVal || sp.CorpusEmpty != wantEmpty {
						t.Fatalf("%s space %s: got serving=%v empty=%t, want %d empty=%t",
							corpusID, sp.ID, sp.ServingSegments, sp.CorpusEmpty, wantVal, wantEmpty)
					}
				}
			}

			expectPresence(ctx, "large-text", map[string]int64{"text-served": 1, "image-served": 0, "eval-space": 0}, false)
			expectPresence(ctx, "small-image", map[string]int64{"text-served": 0, "image-served": 1, "eval-space": 0}, false)
			expectPresence(ctx, "empty", map[string]int64{"text-served": 0, "image-served": 0, "eval-space": 0}, true)
			expectPresence(ctx, "multi-plugin", map[string]int64{"text-served": 1, "image-served": 1, "eval-space": 0}, false)
			expectPresence(ctx, "owned-sparse", map[string]int64{"text-served": 1}, false)

			// Delegated visibility: user without role:image-reader sees text-served=1, image-served=0.
			textOnlyUser := visibility.WithPrincipals(ctx, []string{"role:text-reader"})
			expectPresence(textOnlyUser, "multi-plugin", map[string]int64{"text-served": 1, "image-served": 0, "eval-space": 0}, false)
			imageUser := visibility.WithPrincipals(ctx, []string{"role:image-reader"})
			expectPresence(imageUser, "multi-plugin", map[string]int64{"text-served": 1, "image-served": 1, "eval-space": 0}, false)
		})
	}
}

// Verifies DescribeVectorSpacesBatch returns exact parity with per-corpus
// DescribeVectorSpaces across canonical, empty, mixed-case JSON, and delegated
// visibility corpora, executes canonical batches in 1 pipelined exchange, and
// leaves a MaxConns=1 pool healthy after errors and fallback queries.
func TestSpaceDesc500mPerfDescribeVectorSpacesBatchParityAndSingleExchange(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	basePool := indexedAdapterPool(t, ctx)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := basePool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	corpora := []string{"batch-a", "batch-b", "batch-empty", "batch-mixed"}
	exec(`INSERT INTO corpora(organization,id,request_key,canonical_request,name,retrieval)
SELECT 'example',id,id,'',id,'{}' FROM unnest($1::text[]) id`, corpora)
	exec(`INSERT INTO content_blobs(organization,blob_id,object_key,sha256,byte_length)
VALUES('example','blob','fixture','fixture',1);
INSERT INTO vector_spaces(id,manifest,owner_plugin_id,role)
VALUES('served','{"kind":"served"}','example.owner','served'),('img','{"kind":"img"}','example.image','served');
INSERT INTO projection_generations(id,collection,profile_version,active,space_id,spaces_projected,spaces)
VALUES
 ('gen-shared','gen-shared','fixture',true,'served',true,
  '[{"id":"served","role":"served","owner_plugin_id":"example.owner"},{"id":"img","role":"served","owner_plugin_id":"example.image"}]'),
 ('gen-mixed','gen-mixed','fixture',false,'served',true,
  '[{"ID":"served","Role":"served","OWNER_PLUGIN_ID":"example.owner"}]');
INSERT INTO corpus_projection_routes(organization,corpus_id,generation_id)
VALUES('example','batch-mixed','gen-mixed');
INSERT INTO visibility_grants(organization,corpus_id,source_namespace,visibility,allowed_principals)
VALUES
 ('example','batch-a','docs','public','{}'),
 ('example','batch-b','docs','restricted',ARRAY['role:reader']),
 ('example','batch-mixed','docs','public','{}')`)

	for _, cid := range []string{"batch-a", "batch-b", "batch-mixed"} {
		exec(`INSERT INTO records(organization,id,corpus_id,namespace,record_key,current_version_id)
VALUES('example',$1||'-r1',$1,'docs','k1',$1||'-v1')`, cid)
		exec(`INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,source_position,text_blob_id,manifest_blob_id,provenance,baseline_ready)
VALUES('example',$1||'-v1',$1||'-r1','current','d1',1,'','blob','blob','{}',true)`, cid)
		exec(`INSERT INTO segmentations(organization,id,version_id,recipe,digest)
VALUES('example',$1||'-s1',$1||'-v1','plugin:example.owner@1.0.0','d1')`, cid)
	}
	exec(`INSERT INTO projection_coverage(organization,version_id,generation_id,segmentation_id,plugin_id,role)
VALUES
 ('example','batch-a-v1','gen-shared','batch-a-s1','example.owner','served'),
 ('example','batch-b-v1','gen-shared','batch-b-s1','example.owner','served'),
 ('example','batch-mixed-v1','gen-mixed','batch-mixed-s1','example.owner','served')`)

	tracer := &spaceDesc500mPerfExchangeTracer{}
	cfg := basePool.Config()
	cfg.MaxConns, cfg.MinConns = 1, 0
	cfg.ConnConfig.Tracer = tracer
	cfg.ConnConfig.OnNotice = func(_ *pgconn.PgConn, notice *pgconn.Notice) {
		if notice.Code == "25P01" {
			t.Errorf("coverage batch required an explicit transaction: %s", notice.Message)
		}
	}
	if IsolatedAdapterDatabases() {
		// Make the default PostgreSQL compiler consider even this small
		// fixture. The real presence probe can exceed its cost threshold
		// before the background indexes arrive.
		exec("CREATE EXTENSION IF NOT EXISTS pg_stat_statements")
		cfg.ConnConfig.RuntimeParams["jit"] = "on"
		cfg.ConnConfig.RuntimeParams["jit_above_cost"] = "0"
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	store := SpaceStore{Pool: pool}

	// Read the same noncanonical generation without a server-side type
	// description. The client must still send the space and route as JSON.
	unprepared := basePool.Config()
	unprepared.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeExec
	direct, err := pgxpool.NewWithConfig(ctx, unprepared)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(direct.Close)

	for _, delegated := range []bool{false, true} {
		t.Run(fmt.Sprintf("delegated=%t", delegated), func(t *testing.T) {
			runCtx := ctx
			if delegated {
				runCtx = visibility.WithPrincipals(ctx, []string{"role:other"})
			}
			// Canonical corpora (with a duplicate ID to verify dedup) execute in 1 batch exchange.
			canonical := []string{"batch-a", "batch-b", "batch-empty", "batch-a"}
			tracer.spaceDesc500mPerfTake()
			gotGens, gotSpaces, err := store.DescribeVectorSpacesBatch(runCtx, "example", canonical)
			if err != nil {
				t.Fatalf("DescribeVectorSpacesBatch(canonical): %v", err)
			}
			queries, batches := tracer.spaceDesc500mPerfTake()
			if queries != 0 || batches != 1 {
				t.Fatalf("canonical batch exchanges: queries=%d batches=%d, want queries=0 batches=1", queries, batches)
			}
			for _, cid := range []string{"batch-a", "batch-b", "batch-empty"} {
				wantG, wantS, err := store.DescribeVectorSpaces(runCtx, "example", cid)
				if err != nil {
					t.Fatalf("DescribeVectorSpaces(%s): %v", cid, err)
				}
				if !reflect.DeepEqual(gotGens[cid], wantG) || !reflect.DeepEqual(gotSpaces[cid], wantS) {
					t.Fatalf("corpus %s mismatch:\n got g=%+v s=%+v\nwant g=%+v s=%+v",
						cid, gotGens[cid], gotSpaces[cid], wantG, wantS)
				}
			}

			if IsolatedAdapterDatabases() && !delegated {
				var calls, compiled int
				err := basePool.QueryRow(ctx, `SELECT sum(calls)::int, sum(jit_functions)::int
 FROM pg_stat_statements WHERE dbid=(SELECT oid FROM pg_database WHERE datname=current_database())
 AND query ILIKE '%vector_spaces%' AND query ILIKE '%projection_coverage%'`).Scan(&calls, &compiled)
				if err != nil || calls < 2 || compiled != 0 {
					t.Fatalf("single and batched descriptions: calls=%d JIT functions=%d err=%v", calls, compiled, err)
				}
				var jit bool
				if err := pool.QueryRow(ctx, "SELECT current_setting('jit')::bool").Scan(&jit); err != nil || !jit {
					t.Fatalf("description changed the next request's JIT setting: jit=%v err=%v", jit, err)
				}
			}

			// Including mixed-case JSON corpus works on MaxConns=1 without deadlocking.
			allGens, allSpaces, err := store.DescribeVectorSpacesBatch(runCtx, "example", corpora)
			if err != nil {
				t.Fatalf("DescribeVectorSpacesBatch(all): %v", err)
			}
			wantMixedG, wantMixedS, err := (SpaceStore{Pool: direct}).DescribeVectorSpaces(runCtx, "example", "batch-mixed")
			if err != nil {
				t.Fatalf("DescribeVectorSpaces(batch-mixed): %v", err)
			}
			if wantMixedG.ID != "gen-mixed" || len(wantMixedS) != 1 || wantMixedS[0].ID != "served" ||
				wantMixedS[0].ServingSegments == nil || *wantMixedS[0].ServingSegments != 1 {
				t.Fatalf("mixed-case generation lost its served space: %+v %+v", wantMixedG, wantMixedS)
			}
			if !reflect.DeepEqual(allGens["batch-mixed"], wantMixedG) || !reflect.DeepEqual(allSpaces["batch-mixed"], wantMixedS) {
				t.Fatalf("batch-mixed mismatch:\n got g=%+v s=%+v\nwant g=%+v s=%+v",
					allGens["batch-mixed"], allSpaces["batch-mixed"], wantMixedG, wantMixedS)
			}
		})
	}

	// Missing corpus fails with corpus.ErrNotFound and keeps the single pooled connection healthy.
	if _, _, err := store.DescribeVectorSpacesBatch(ctx, "example", []string{"batch-a", "missing-corpus", "batch-b"}); !errors.Is(err, corpus.ErrNotFound) {
		t.Fatalf("missing corpus err=%v, want corpus.ErrNotFound", err)
	}
	if _, _, err := store.DescribeVectorSpaces(ctx, "example", "batch-a"); err != nil {
		t.Fatalf("connection unhealthy after failed batch: %v", err)
	}
}
