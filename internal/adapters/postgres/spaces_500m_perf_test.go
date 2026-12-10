package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/content"
)

// spaces500mPerfRecords is a 130M-Record Corpus as corpus_record_totals
// reports it, spread over its 16 shards.
const spaces500mPerfRecords int64 = 130_000_000

// spaces500mPerfSetTotals replaces the Corpus's record totals with records
// spread over the 16 shards.
func spaces500mPerfSetTotals(t *testing.T, ctx context.Context, f evaluationCoverage, records int64) {
	t.Helper()
	if _, err := f.pool.Exec(ctx, `DELETE FROM corpus_record_totals WHERE organization=$1 AND corpus_id=$2`, f.org, f.corpusID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO corpus_record_totals(organization,corpus_id,shard,eligible,catalog)
 SELECT $1,$2,s,n/16+(s<n%16)::int,n/16+(s<n%16)::int FROM generate_series(0,15) s,(SELECT $3::bigint AS n) c`, f.org, f.corpusID, records); err != nil {
		t.Fatal(err)
	}
}

// spaces500mPerfCounts is the comparable part of a coverage listing.
func spaces500mPerfCounts(spaces []content.SpaceCoverage, total int64) string {
	out := fmt.Sprintf("total=%d", total)
	for _, sp := range spaces {
		out += fmt.Sprintf(" %s/%s:segments=%d,versions=%d,total=%d,serving=%d", sp.ID, sp.GenerationRole, sp.Segments, sp.VersionsCovered, *sp.TotalSegments, *sp.ServingSegments)
	}
	return out
}

// A Corpus whose record totals exceed the scan limit is never counted: the
// size check reads at most 16 rows and returns content.ErrCoverageDeferred
// with the routed generation, instead of joining every Record until the one
// minute refresh deadline. Below the limit, and with the limit removed, the
// count is exactly the unguarded one.
func TestVectorSpaces500mDefersLargeCorpus(t *testing.T) {
	parallelAdapterTest(t)
	ctx := t.Context()
	f := newEvaluationCoverage(t, ctx)
	guarded := postgres.SpaceStore{Pool: f.pool}
	unbounded := postgres.SpaceStore{Pool: f.pool, CoverageScanRecords: -1}

	want, wantSpaces, wantTotal, err := unbounded.VectorSpaces(ctx, f.org, f.corpusID)
	if err != nil {
		t.Fatal(err)
	}
	g, spaces, total, err := guarded.VectorSpaces(ctx, f.org, f.corpusID)
	if err != nil || g.ID != want.ID || spaces500mPerfCounts(spaces, total) != spaces500mPerfCounts(wantSpaces, wantTotal) {
		t.Fatalf("small corpus: %s %v, want %s", spaces500mPerfCounts(spaces, total), err, spaces500mPerfCounts(wantSpaces, wantTotal))
	}

	spaces500mPerfSetTotals(t, ctx, f, postgres.DefaultCoverageScanRecords)
	if _, spaces, total, err = guarded.VectorSpaces(ctx, f.org, f.corpusID); err != nil ||
		spaces500mPerfCounts(spaces, total) != spaces500mPerfCounts(wantSpaces, wantTotal) {
		t.Fatalf("corpus at the limit: %v", err)
	}

	spaces500mPerfSetTotals(t, ctx, f, spaces500mPerfRecords)
	started := time.Now()
	g, spaces, total, err = guarded.VectorSpaces(ctx, f.org, f.corpusID)
	elapsed := time.Since(started)
	t.Logf("%d-record corpus deferred in %s", spaces500mPerfRecords, elapsed)
	if !errors.Is(err, content.ErrCoverageDeferred) || g.ID != want.ID || spaces != nil || total != 0 {
		t.Fatalf("large corpus: generation %q spaces %+v total %d err %v", g.ID, spaces, total, err)
	}
	if _, spaces, total, err = unbounded.VectorSpaces(ctx, f.org, f.corpusID); err != nil ||
		spaces500mPerfCounts(spaces, total) != spaces500mPerfCounts(wantSpaces, wantTotal) {
		t.Fatalf("removed limit: %v", err)
	}
	low := postgres.SpaceStore{Pool: f.pool, CoverageScanRecords: 1}
	spaces500mPerfSetTotals(t, ctx, f, 2)
	if _, _, _, err = low.VectorSpaces(ctx, f.org, f.corpusID); !errors.Is(err, content.ErrCoverageDeferred) {
		t.Fatalf("configured limit: %v", err)
	}
}
