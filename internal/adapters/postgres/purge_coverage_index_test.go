package postgres

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// seedGenerationCoverage creates the retired and live generations plus enough
// unrelated generations and Versions to make an organization-wide scan
// visibly more expensive than a generation prefix seek.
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
SELECT 'example','seg-'||i,'version-'||i,'fixture',i::text FROM generate_series(1,$1) i`, total)
	if target > 0 {
		exec(`INSERT INTO projection_coverage(organization,version_id,generation_id,segmentation_id,plugin_id)
SELECT 'example','version-'||i,'generation-old','seg-'||i,'fixture' FROM generate_series(1,$1) i`, target)
	}
	if live > 0 {
		exec(`INSERT INTO projection_coverage(organization,version_id,generation_id,segmentation_id,plugin_id)
SELECT 'example','version-'||i,'generation-live','seg-'||i,'fixture' FROM generate_series($1::int,$2::int) i`, target+1, target+live)
	}
	if otherGenerations > 0 && otherVersions > 0 {
		exec(`INSERT INTO projection_coverage(organization,version_id,generation_id,segmentation_id,plugin_id)
SELECT 'example','version-'||i,g.id,'seg-'||i,'fixture'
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
// several bounded Stage 1 batches.
func TestGenerationPurgeScopesCoverageToRetiredGeneration(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	p := indexedAdapterPool(t, ctx)
	seedGenerationCoverage(t, ctx, p, 5, 5, 0, 0)
	if _, err := p.Exec(ctx, `INSERT INTO projection_purges(organization,kind,corpus_id,generation_id,version_id,cleanup_stage,noticed_at)
VALUES('example','generation','target','generation-old','',1,now()-interval '2 hours')`); err != nil {
		t.Fatal(err)
	}
	store := PurgeStore{Pool: p}
	item := retrieval.PurgeItem{Kind: retrieval.PurgeGeneration, Organization: "example", CorpusID: "target", GenerationID: "generation-old"}
	liveRows := countGenerationCoverage(t, ctx, p, "generation-live")
	oldRows := countGenerationCoverage(t, ctx, p, "generation-old")
	batches := 0
	for done := false; !done; {
		if batches == 20 {
			t.Fatal("generation coverage purge did not finish within its batch budget")
		}
		before := oldRows
		var err error
		done, err = store.RecordPurge(ctx, item, 0, true, 2)
		if err != nil {
			t.Fatal(err)
		}
		batches++
		oldRows = countGenerationCoverage(t, ctx, p, "generation-old")
		if removed := before - oldRows; removed > 2 {
			t.Fatalf("one batch removed %d retired-generation rows; limit=2", removed)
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

type purgeCoveragePlan struct {
	NodeType  string              `json:"Node Type"`
	Relation  string              `json:"Relation Name"`
	Index     string              `json:"Index Name"`
	Condition string              `json:"Index Cond"`
	Plans     []purgeCoveragePlan `json:"Plans"`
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

// Stage 1 must seek projection_coverage_by_generation_plugin on the retired
// generation rather than sequentially scanning every generation in the
// organization.
func TestGenerationCoverageCandidatesSeekGenerationIndex(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	p := indexedAdapterPool(t, ctx)
	seedGenerationCoverage(t, ctx, p, 5, 0, 100, 500)
	trace := &purgeCoverageTrace{}
	cfg := p.Config().Copy()
	cfg.ConnConfig.Tracer = trace
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer traced.Close()
	item := retrieval.PurgeItem{Kind: retrieval.PurgeGeneration, Organization: "example", CorpusID: "target", GenerationID: "generation-old"}
	tx, err := traced.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = purgeCoverageBatch(ctx, tx, item, 1, json.RawMessage(`[]`), 1); err != nil {
		tx.Rollback(context.Background())
		t.Fatal(err)
	}
	if err = tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if trace.query == "" {
		t.Fatal("Stage 1 did not issue a projection_coverage candidate query")
	}
	var raw []byte
	if err = p.QueryRow(ctx, "EXPLAIN (FORMAT JSON) "+trace.query, trace.args...).Scan(&raw); err != nil {
		t.Fatalf("EXPLAIN Stage 1: %v\n%s", err, trace.query)
	}
	var plans []struct{ Plan purgeCoveragePlan }
	if err = json.Unmarshal(raw, &plans); err != nil || len(plans) != 1 {
		t.Fatalf("decode EXPLAIN: %s err=%v", raw, err)
	}
	usedIndex := false
	var walk func(purgeCoveragePlan)
	walk = func(plan purgeCoveragePlan) {
		if plan.Relation == "projection_coverage" && plan.NodeType == "Seq Scan" {
			t.Errorf("Stage 1 scanned every generation in the organization: %+v", plan)
		}
		if plan.Index == "projection_coverage_by_generation_plugin" {
			usedIndex = true
			if !strings.Contains(plan.Condition, "organization") || !strings.Contains(plan.Condition, "generation_id") {
				t.Errorf("generation index seek missing organization/generation predicate: %+v", plan)
			}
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
