package postgres_test

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/app"
	"github.com/The-Vibe-Company/quivr/internal/plugins/devhost/fakeplugin"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestMain(m *testing.M) {
	// The same binary also serves as the controllable fake plugin process.
	fakeplugin.MaybeRun()
	os.Exit(runAdapterSuite(m))
}

func runAdapterSuite(m *testing.M) (code int) {
	defer func() {
		if err := postgres.CloseAdapterDatabases(); err != nil {
			fmt.Fprintln(os.Stderr, "adapter database cleanup failed:", err)
			code = 1
		}
	}()
	if path := os.Getenv("QUIVR_ADAPTER_CONFIG"); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		var cfg struct {
			DatabaseURL string `json:"database_url"`
		}
		if err := json.Unmarshal(data, &cfg); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		flag.Parse()
		// Benchmarks retain their configured database. The full-stack fixture
		// contains pinned spaces, and the restricted login lacks CREATEDB.
		isolate := postgresOnly() && os.Getenv("QUIVR_EXTERNAL_POSTGRES") != "1"
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		benchmarks := flag.Lookup("test.bench").Value.String() != ""
		err = postgres.PrepareAdapterDatabases(ctx, cfg.DatabaseURL, isolate, benchmarks, bootstrap)
		if err != nil {
			fmt.Fprintln(os.Stderr, "adapter database bootstrap failed:", err)
			return 1
		}
	}
	return m.Run()
}

// The restricted-login and full-stack lanes use a configured shared database.
func parallelAdapterTest(t *testing.T) {
	t.Helper()
	if postgres.IsolatedAdapterDatabases() || os.Getenv("QUIVR_ADAPTER_CONFIG") == "" {
		t.Parallel()
	}
}

// postgresOnly reports a run against PostgreSQL alone (make adapter-postgres).
// Only then may a test that also needs the tokenizer, TEI or S3 skip; inside
// make verify a missing dependency still fails it.
func postgresOnly() bool { return os.Getenv("QUIVR_ADAPTER_POSTGRES_ONLY") == "1" }

func bootstrap(ctx context.Context, pool *pgxpool.Pool) error {
	var served int
	if pool.QueryRow(ctx, `SELECT count(*) FROM vector_spaces WHERE role='served'`).Scan(&served) != nil || served == 0 {
		if err := app.BootstrapDatabase(ctx, pool, app.Config{}.DeploymentSpaces(nil)); err != nil {
			return err
		}
	}
	// A bare adapter database has no API/worker maintenance loop. Initialize
	// its queue observations as startup does before testing real write paths.
	for {
		more, err := (postgres.QueueSnapshots{Pool: pool}).Maintain(ctx)
		if err != nil {
			return err
		}
		if !more {
			return nil
		}
	}
}
