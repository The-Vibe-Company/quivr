package postgres

import (
	"context"
	"strings"
	"testing"
	"time"
)

// PostgreSQL leaves both vacuum timestamps NULL until a vacuum runs. A real
// scrape must still expose tuple statistics and add the age after maintenance.
func TestTableMaintenanceMetricsVacuumAge(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	pool := MigratedAdapterPool(t, ctx)
	metrics := NewTableMaintenanceMetrics(pool)
	const ratio = "quivr_postgres_dead_live_tuple_ratio{table=\"record_versions\"} 0\n"
	const age = "quivr_postgres_last_vacuum_age_seconds{table=\"record_versions\"} "
	var scrape strings.Builder
	metrics.Write(ctx, &scrape)
	if !strings.Contains(scrape.String(), ratio) || strings.Contains(scrape.String(), age) {
		t.Fatalf("want tuple ratio and no vacuum age before the first vacuum:\n%s", &scrape)
	}

	if _, err := pool.Exec(ctx, "VACUUM record_versions"); err != nil {
		t.Fatal(err)
	}
	scrape.Reset()
	metrics.Write(ctx, &scrape)
	if !strings.Contains(scrape.String(), ratio) || !strings.Contains(scrape.String(), age) {
		t.Fatalf("want tuple ratio and vacuum age after vacuum:\n%s", &scrape)
	}
}
