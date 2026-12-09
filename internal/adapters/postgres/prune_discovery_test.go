package postgres

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// Prune discovery must include organizations in any of the three sources,
// and visit index boundaries instead of scanning their history.
func TestPruneOrganizationDiscoverySeeks(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pool := MigratedAdapterPool(t, ctx)
	if _, err := pool.Exec(ctx, `
INSERT INTO organization_journals (organization) VALUES ('head-only'), ('events-a');
INSERT INTO change_events (organization,sequence,event_id,corpus_id,event_type,resource_type,resource_id)
 SELECT CASE WHEN i%2=0 THEN 'events-a' ELSE 'events-b' END, i, i::text, 'corpus', 'record.accepted', 'record', i::text
 FROM generate_series(1,4096) i;
INSERT INTO change_feed_starts (id,organization,corpus_id,snapshot,position,ceiling,expires_at)
 SELECT i::text, 'start-only', 'corpus', pg_current_snapshot(), 0, 0, now()
 FROM generate_series(1,4096) i;
ANALYZE change_events;
ANALYZE change_feed_starts;`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, query, indexCondition string
		args                        []any
		want                        []string
	}{
		{
			name: "all", query: pruneOrganizationsSQL, indexCondition: "Index Cond: (organization >",
			want: []string{"events-a", "events-b", "head-only", "start-only"},
		},
		{
			name: "named", query: namedPruneOrganizationsSQL, indexCondition: "Index Cond: (organization =",
			args: []any{[]string{"start-only", "missing", "events-b", "head-only", "events-b"}},
			want: []string{"events-b", "head-only", "start-only"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := pool.Query(ctx, tc.query, tc.args...)
			if err != nil {
				t.Fatal(err)
			}
			orgs, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil || !slices.Equal(orgs, tc.want) {
				t.Fatalf("discovery returned %v, want %v (err=%v)", orgs, tc.want, err)
			}
			rows, err = pool.Query(ctx, "EXPLAIN (ANALYZE, COSTS OFF, TIMING OFF) "+tc.query, tc.args...)
			if err != nil {
				t.Fatal(err)
			}
			lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				t.Fatal(err)
			}
			plan := strings.Join(lines, "\n")
			if strings.Count(plan, tc.indexCondition) < 2 ||
				strings.Contains(plan, "Seq Scan on change_events") || strings.Contains(plan, "Seq Scan on change_feed_starts") {
				t.Fatalf("expected an organization index seek for both events and starts:\n%s", plan)
			}
		})
	}
}
