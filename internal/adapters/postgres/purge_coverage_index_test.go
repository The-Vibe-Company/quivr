package postgres

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// seedGenerationCoverage creates the retired and live generations plus enough
// unrelated generations and Versions to make an organization-wide scan
// visibly more expensive than a generation prefix seek. Plugin ids alternate
// with the Version so the generation index order (plugin_id, version_id)
// differs from a naive version-first keyset and any missing Sort shows up.
func seedGenerationCoverage(t *testing.T, ctx context.Context, p *pgxpool.Pool, target, live, otherGenerations, otherVersions int) {
	t.Helper()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := p.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("seed %q: %v", sql, err)
		}
	}
	exec(`INSERT INTO corpora(organization,id,request_key,canonical_request,name,retrieval)
VALUES('example','target','target','','Target','{}')`)
	exec(`INSERT INTO projection_generations(id,collection,profile_version) VALUES
 ('generation-old','collection-old','v1'),
 ('generation-live','collection-live','v1')`)
	if otherGenerations > 0 {
		exec(`INSERT INTO projection_generations(id,collection,profile_version)
SELECT 'generation-other-'||g,'collection-other-'||g,'v1' FROM generate_series(1,$1) g`, otherGenerations)
	}
	total := target + live + otherVersions
	if total == 0 {
		return
	}
	exec(`INSERT INTO content_blobs(organization,blob_id,object_key,sha256,byte_length)
SELECT 'example','blob-'||i,'blob-'||i,'sha-'||i,1 FROM generate_series(1,$1) i`, total)
	exec(`INSERT INTO records(organization,id,corpus_id,namespace,record_key,current_version_id,desired_version_id)
SELECT 'example','record-'||i,'target','ns',i::text,'version-'||i,'version-'||i FROM generate_series(1,$1) i`, total)
	exec(`INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,source_position,text_blob_id,manifest_blob_id,provenance,baseline_ready,processing,enrichment_state)
SELECT 'example','version-'||i,'record-'||i,'text',i::text,i,i::text,'blob-'||i,'blob-'||i,'{}',true,'idle','idle' FROM generate_series(1,$1) i`, total)
	exec(`INSERT INTO segmentations(organization,id,version_id,recipe,digest)
SELECT 'example','seg-'||i,'version-'||i,
 CASE WHEN i%2=0 THEN 'plugin:beta@1' ELSE 'plugin:alpha@1' END,i::text
FROM generate_series(1,$1) i`, total)
	if target > 0 {
		exec(`INSERT INTO projection_coverage(organization,version_id,generation_id,segmentation_id,plugin_id)
SELECT 'example','version-'||i,'generation-old','seg-'||i,'' FROM generate_series(1,$1) i`, target)
	}
	if live > 0 {
		exec(`INSERT INTO projection_coverage(organization,version_id,generation_id,segmentation_id,plugin_id)
SELECT 'example','version-'||i,'generation-live','seg-'||i,''
FROM generate_series($1::int,$2::int) i`, target+1, target+live)
	}
	if otherGenerations > 0 && otherVersions > 0 {
		exec(`INSERT INTO projection_coverage(organization,version_id,generation_id,segmentation_id,plugin_id)
SELECT 'example','version-'||i,g.id,'seg-'||i,''
FROM generate_series($1::int,$2::int) i CROSS JOIN projection_generations g
WHERE g.id LIKE 'generation-other-%'`, target+live+1, total)
	}
	exec(`ANALYZE projection_coverage,projection_generations,records,record_versions,segmentations`)
}

func countGenerationCoverage(t *testing.T, ctx context.Context, p *pgxpool.Pool, generation string) int {
	t.Helper()
	var count int
	if err := p.QueryRow(ctx, `SELECT count(*) FROM projection_coverage WHERE organization='example' AND generation_id=$1`, generation).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// Retiring one generation must delete only that generation's projection
// coverage, leave a neighbouring generation untouched, and finish through
// several bounded Stage 1 batches. The retired generation is deliberately
// comparable in size to the live corpus instead of a tiny needle in a huge
// organization-wide haystack.
func TestGenerationPurgeScopesCoverageToRetiredGeneration(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	p := indexedAdapterPool(t, ctx)
	seedGenerationCoverage(t, ctx, p, 3000, 3000, 1, 3000)
	if _, err := p.Exec(ctx, `INSERT INTO projection_purges(organization,kind,corpus_id,generation_id,version_id,cleanup_stage,noticed_at)
VALUES('example','generation','target','generation-old','',1,now()-interval '2 hours')`); err != nil {
		t.Fatal(err)
	}
	store := PurgeStore{Pool: p}
	item := retrieval.PurgeItem{Kind: retrieval.PurgeGeneration, Organization: "example", CorpusID: "target", GenerationID: "generation-old"}
	liveRows := countGenerationCoverage(t, ctx, p, "generation-live")
	oldRows := countGenerationCoverage(t, ctx, p, "generation-old")
	const limit = 250
	batches := 0
	for done := false; !done; {
		if batches == 100 {
			t.Fatal("generation coverage purge did not finish within its batch budget")
		}
		before := oldRows
		var err error
		done, err = store.RecordPurge(ctx, item, 0, true, limit)
		if err != nil {
			t.Fatal(err)
		}
		batches++
		oldRows = countGenerationCoverage(t, ctx, p, "generation-old")
		if removed := before - oldRows; removed > limit {
			t.Fatalf("one batch removed %d retired-generation rows; limit=%d", removed, limit)
		}
		if got := countGenerationCoverage(t, ctx, p, "generation-live"); got != liveRows {
			t.Fatalf("live generation rows changed from %d to %d", liveRows, got)
		}
		if done {
			break
		}
	}
	if batches < 2 {
		t.Fatalf("generation coverage purge finished in %d batch; want multiple bounded batches", batches)
	}
	if oldRows != 0 {
		t.Fatalf("retired generation left %d coverage rows", oldRows)
	}
}

// Retiring a generation for one Corpus must not delete the same generation id
// when another Corpus still owns coverage in it.
func TestGenerationPurgePreservesSharedGenerationNeighborCorpus(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	p := indexedAdapterPool(t, ctx)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := p.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("seed %q: %v", sql, err)
		}
	}
	exec(`INSERT INTO corpora(organization,id,request_key,canonical_request,name,retrieval) VALUES
 ('example','target','target','','Target','{}'),
 ('example','neighbor','neighbor','','Neighbor','{}')`)
	exec(`INSERT INTO projection_generations(id,collection,profile_version) VALUES
 ('generation-old','collection-old','v1'),
 ('generation-live','collection-live','v1')`)
	exec(`INSERT INTO content_blobs(organization,blob_id,object_key,sha256,byte_length)
SELECT 'example','blob-'||i,'blob-'||i,'sha-'||i,1 FROM generate_series(1,6) i`)
	exec(`INSERT INTO records(organization,id,corpus_id,namespace,record_key,current_version_id,desired_version_id)
SELECT 'example','record-'||i,CASE WHEN i<=3 THEN 'target' ELSE 'neighbor' END,'ns',i::text,'version-'||i,'version-'||i
FROM generate_series(1,6) i`)
	exec(`INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,source_position,text_blob_id,manifest_blob_id,provenance,baseline_ready,processing,enrichment_state)
SELECT 'example','version-'||i,'record-'||i,'text',i::text,i,i::text,'blob-'||i,'blob-'||i,'{}',true,'idle','idle'
FROM generate_series(1,6) i`)
	exec(`INSERT INTO segmentations(organization,id,version_id,recipe,digest)
SELECT 'example','seg-'||i,'version-'||i,'plugin:fixture@1',i::text FROM generate_series(1,6) i`)
	exec(`INSERT INTO projection_coverage(organization,version_id,generation_id,segmentation_id,plugin_id)
SELECT 'example','version-'||i,g.id,'seg-'||i,''
FROM generate_series(1,6) i CROSS JOIN projection_generations g`)
	exec(`ANALYZE projection_coverage,records,record_versions,segmentations`)

	item := retrieval.PurgeItem{Kind: retrieval.PurgeGeneration, Organization: "example", CorpusID: "target", GenerationID: "generation-old"}
	stage, cursor := 1, json.RawMessage(`[]`)
	for stage < 3 {
		tx, err := p.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		next, nextCursor, err := purgeCoverageBatch(ctx, tx, item, stage, cursor, 2)
		if err != nil {
			tx.Rollback(context.Background())
			t.Fatal(err)
		}
		if err = tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		stage, cursor = next, nextCursor
	}
	var targetOld, neighborOld, live int
	if err := p.QueryRow(ctx, `SELECT
 count(*) FILTER (WHERE pc.generation_id='generation-old' AND r.corpus_id='target'),
 count(*) FILTER (WHERE pc.generation_id='generation-old' AND r.corpus_id='neighbor'),
 count(*) FILTER (WHERE pc.generation_id='generation-live')
FROM projection_coverage pc
JOIN record_versions v ON (v.organization,v.id)=(pc.organization,pc.version_id)
JOIN records r ON (r.organization,r.id)=(v.organization,v.record_id)
WHERE pc.organization='example'`).Scan(&targetOld, &neighborOld, &live); err != nil {
		t.Fatal(err)
	}
	if targetOld != 0 || neighborOld != 3 || live != 6 {
		t.Fatalf("old target=%d old neighbor=%d live=%d; want 0, 3, 6", targetOld, neighborOld, live)
	}
}

type purgeCoveragePlan struct {
	NodeType            string              `json:"Node Type"`
	Relation            string              `json:"Relation Name"`
	Index               string              `json:"Index Name"`
	Condition           string              `json:"Index Cond"`
	ActualRows          float64             `json:"Actual Rows"`
	RowsRemovedByFilter float64             `json:"Rows Removed by Filter"`
	Plans               []purgeCoveragePlan `json:"Plans"`
}

type purgeCoverageTrace struct {
	query string
	args  []any
}

func (t *purgeCoverageTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if strings.Contains(d.SQL, "FROM projection_coverage pc") {
		t.query, t.args = d.SQL, d.Args
	}
	return ctx
}

func (*purgeCoverageTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func planReferences(plan purgeCoveragePlan, relation string) bool {
	if plan.Relation == relation {
		return true
	}
	for _, child := range plan.Plans {
		if planReferences(child, relation) {
			return true
		}
	}
	return false
}

func assertGenerationCoveragePlan(t *testing.T, raw []byte, limit int, generic bool) {
	t.Helper()
	var plans []struct{ Plan purgeCoveragePlan }
	if err := json.Unmarshal(raw, &plans); err != nil || len(plans) != 1 {
		t.Fatalf("decode EXPLAIN: %s err=%v", raw, err)
	}
	usedIndex := false
	var walk func(purgeCoveragePlan)
	walk = func(plan purgeCoveragePlan) {
		if plan.Index == "projection_coverage_by_generation_plugin" {
			usedIndex = true
			if !strings.Contains(plan.Condition, "organization") || !strings.Contains(plan.Condition, "generation_id") {
				t.Errorf("generation index seek missing organization/generation predicate: %+v", plan)
			}
			if generic {
				// A true generic plan keeps the generation literal opaque as $3.
				// If PostgreSQL constant-folded it the "generic" case would really
				// be testing a custom plan and prove nothing.
				if !strings.Contains(plan.Condition, "$3") {
					t.Errorf("forced generic plan folded the generation parameter into a constant: %+v", plan)
				}
				if plan.RowsRemovedByFilter != 0 {
					t.Errorf("forced generic generation index scan filtered %.0f rows; want 0: %+v", plan.RowsRemovedByFilter, plan)
				}
			}
		}
		if plan.Relation == "projection_coverage" {
			if plan.NodeType == "Seq Scan" {
				t.Errorf("Stage 1 scanned every generation in the organization: %+v", plan)
			}
			if plan.ActualRows > float64(limit) {
				t.Errorf("Stage 1 read %.0f projection_coverage rows for limit=%d: %+v", plan.ActualRows, limit, plan)
			}
		}
		if strings.Contains(plan.NodeType, "Sort") && planReferences(plan, "projection_coverage") {
			t.Errorf("Stage 1 contains a Sort over projection_coverage: %+v", plan)
		}
		for _, child := range plan.Plans {
			walk(child)
		}
	}
	walk(plans[0].Plan)
	if !usedIndex {
		t.Fatalf("Stage 1 did not seek projection_coverage_by_generation_plugin: %s", raw)
	}
}

func purgeCoverageSQLLiteral(t *testing.T, v any) string {
	t.Helper()
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
	switch value := v.(type) {
	case string:
		return quote(value)
	case []byte:
		return quote(string(value))
	case json.RawMessage:
		return quote(string(value))
	case int:
		return strconv.Itoa(value)
	case int64:
		return strconv.FormatInt(value, 10)
	case bool:
		return strconv.FormatBool(value)
	default:
		t.Fatalf("unsupported Stage 1 argument type %T", v)
		return ""
	}
}

func explainGenerationCoverage(t *testing.T, ctx context.Context, p *pgxpool.Pool, query string, args []any, limit int, generic bool) {
	t.Helper()
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	explained := "EXPLAIN (ANALYZE, FORMAT JSON) " + query
	explainArgs := args
	if generic {
		// EXPLAIN <query> plans the inner statement as a utility statement with
		// PARAM_FLAG_CONST and never consults plancache, so force_generic_plan
		// would silently be a no-op. Prepare the exact Stage 1 query, force a
		// generic cached plan, and EXPLAIN EXECUTE so PostgreSQL really emits a
		// generic plan whose generation parameter stays opaque as $3.
		if _, err = tx.Exec(ctx, `PREPARE stage1_gen(text, text, text, int, jsonb) AS `+query); err != nil {
			t.Fatalf("PREPARE Stage 1 generic: %v\n%s", err, query)
		}
		defer func() { _, _ = tx.Exec(context.Background(), `DEALLOCATE stage1_gen`) }()
		if _, err = tx.Exec(ctx, `SET LOCAL plan_cache_mode = force_generic_plan`); err != nil {
			t.Fatal(err)
		}
		literals := make([]string, len(args))
		for i, arg := range args {
			literals[i] = purgeCoverageSQLLiteral(t, arg)
		}
		explained = "EXPLAIN (ANALYZE, FORMAT JSON) EXECUTE stage1_gen(" + strings.Join(literals, ", ") + ")"
		explainArgs = nil
	}
	var raw []byte
	if err = tx.QueryRow(ctx, explained, explainArgs...).Scan(&raw); err != nil {
		t.Fatalf("EXPLAIN Stage 1 generic=%t: %v\n%s", generic, err, explained)
	}
	name := "custom"
	if generic {
		name = "generic"
	}
	t.Run(name, func(t *testing.T) { assertGenerationCoveragePlan(t, raw, limit, generic) })
}

// Stage 1 must seek projection_coverage_by_generation_plugin on the retired
// generation rather than sequentially scanning every generation in the
// organization, and it must do so under both custom and forced generic plans.
// Actual row counts bound the work to the batch size, so an index scan that
// still walks every remaining generation row would fail even without a Sort.
func TestGenerationCoverageCandidatesSeekGenerationIndex(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	p := indexedAdapterPool(t, ctx)
	seedGenerationCoverage(t, ctx, p, 3000, 3000, 1, 3000)
	trace := &purgeCoverageTrace{}
	cfg := p.Config().Copy()
	cfg.ConnConfig.Tracer = trace
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer traced.Close()
	item := retrieval.PurgeItem{Kind: retrieval.PurgeGeneration, Organization: "example", CorpusID: "target", GenerationID: "generation-old"}
	const limit = 32
	tx, err := traced.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = purgeCoverageBatch(ctx, tx, item, 1, json.RawMessage(`[]`), limit); err != nil {
		tx.Rollback(context.Background())
		t.Fatal(err)
	}
	if err = tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if trace.query == "" {
		t.Fatal("Stage 1 did not issue a projection_coverage candidate query")
	}
	explainGenerationCoverage(t, ctx, p, trace.query, trace.args, limit, false)
	explainGenerationCoverage(t, ctx, p, trace.query, trace.args, limit, true)
}

// A legacy three-element array cursor must restart Stage 1 from the beginning
// instead of being mistaken for the new object cursor, and the returned cursor
// must use the distinguishable object shape.
func TestGenerationCoverageRestartsLegacyArrayCursor(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	p := indexedAdapterPool(t, ctx)
	seedGenerationCoverage(t, ctx, p, 6, 1, 0, 0)
	item := retrieval.PurgeItem{Kind: retrieval.PurgeGeneration, Organization: "example", CorpusID: "target", GenerationID: "generation-old"}
	legacy := json.RawMessage(`["version-6","generation-old","beta"]`)
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stage, cursor, err := purgeCoverageBatch(ctx, tx, item, 1, legacy, 2)
	if err != nil {
		tx.Rollback(context.Background())
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if stage != 1 {
		t.Fatalf("legacy cursor advanced to stage %d; want bounded Stage 1 progress", stage)
	}
	var object map[string]string
	if err = json.Unmarshal(cursor, &object); err != nil {
		t.Fatalf("Stage 1 cursor %s is not a JSON object: %v", cursor, err)
	}
	if object["plugin"] != "alpha" || object["version"] != "version-3" {
		t.Fatalf("legacy cursor resumed at %v; want the first keyset position {plugin:alpha version:version-3}", object)
	}
	var remaining []string
	rows, err := p.Query(ctx, `SELECT version_id FROM projection_coverage WHERE organization='example' AND generation_id='generation-old' ORDER BY plugin_id,version_id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var v string
		if err = rows.Scan(&v); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		remaining = append(remaining, v)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(remaining, ","), "version-1") || strings.Contains(strings.Join(remaining, ","), "version-3") {
		t.Fatalf("legacy cursor skipped early keyset rows; remaining=%v", remaining)
	}
	if !strings.Contains(strings.Join(remaining, ","), "version-6") {
		t.Fatalf("legacy cursor jumped past the array position; remaining=%v", remaining)
	}
	for stage < 3 {
		tx, err = p.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		stage, cursor, err = purgeCoverageBatch(ctx, tx, item, stage, cursor, 2)
		if err != nil {
			tx.Rollback(context.Background())
			t.Fatal(err)
		}
		if err = tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if got := countGenerationCoverage(t, ctx, p, "generation-old"); got != 0 {
		t.Fatalf("retired generation left %d coverage rows", got)
	}
}
