package postgres

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The fixture manager is shared by the internal and external test packages.
// TestMain initializes it before any tests start and closes it after they exit.
var adapterDatabases struct {
	admin     *pgxpool.Pool
	config    *pgxpool.Config
	migrated  string
	indexed   string
	bootstrap string
}

// PrepareAdapterDatabases keeps the templates disconnected after preparation.
// The standalone lane can clone public-schema objects, advisory-lock domains,
// and database-local notifications without copying state from the configured DB.
func PrepareAdapterDatabases(ctx context.Context, url string, isolate, benchmarks bool, bootstrap func(context.Context, *pgxpool.Pool) error) error {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return err
	}
	adapterDatabases.config = cfg
	adminCfg := cfg.Copy()
	adminCfg.MinConns, adminCfg.MinIdleConns, adminCfg.MaxConns = 0, 0, 4
	admin, err := pgxpool.NewWithConfig(ctx, adminCfg)
	if err != nil {
		return err
	}
	adapterDatabases.admin = admin
	if !isolate || benchmarks {
		if err := bootstrap(ctx, admin); err != nil || !isolate {
			return err
		}
	}

	migrated, err := createAdapterDatabase(ctx, "template0")
	if err != nil {
		return err
	}
	adapterDatabases.migrated = migrated.ConnConfig.Database
	if err := prepareAdapterTemplate(ctx, migrated, Migrate); err != nil {
		return fmt.Errorf("migrate template: %w", err)
	}
	indexed, err := createAdapterDatabase(ctx, adapterDatabases.migrated)
	if err != nil {
		return err
	}
	adapterDatabases.indexed = indexed.ConnConfig.Database
	if err := prepareAdapterTemplate(ctx, indexed, EnsureIndexes); err != nil {
		return fmt.Errorf("index template: %w", err)
	}
	prepared, err := createAdapterDatabase(ctx, adapterDatabases.migrated)
	if err != nil {
		return err
	}
	adapterDatabases.bootstrap = prepared.ConnConfig.Database
	return prepareAdapterTemplate(ctx, prepared, bootstrap)
}

func prepareAdapterTemplate(ctx context.Context, cfg *pgxpool.Config, prepare func(context.Context, *pgxpool.Pool) error) error {
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer pool.Close()
	return prepare(ctx, pool)
}

func CloseAdapterDatabases() error {
	if adapterDatabases.admin == nil {
		return nil
	}
	defer adapterDatabases.admin.Close()
	var errs []error
	for _, name := range []string{adapterDatabases.bootstrap, adapterDatabases.indexed, adapterDatabases.migrated} {
		if name != "" {
			errs = append(errs, dropAdapterDatabase(name))
		}
	}
	return errors.Join(errs...)
}

// IsolatedAdapterDatabases reports that the standalone fixtures are available.
func IsolatedAdapterDatabases() bool { return adapterDatabases.bootstrap != "" }

// AdapterPoolConfig keeps benchmarks and the restricted or full-stack lanes
// on the configured database. Each standalone test gets a fresh clone.
func AdapterPoolConfig(t testing.TB, ctx context.Context) *pgxpool.Config {
	t.Helper()
	if adapterDatabases.config == nil {
		t.Skip("real PostgreSQL suite runs inside make adapter-postgres")
	}
	if _, test := t.(*testing.T); test && IsolatedAdapterDatabases() {
		return adapterDatabaseConfig(t, ctx, adapterDatabases.bootstrap)
	}
	return adapterDatabases.config.Copy()
}

// EmptyAdapterPool lets upgrade tests select and apply their own migrations.
func EmptyAdapterPool(t testing.TB, ctx context.Context) *pgxpool.Pool {
	t.Helper()
	return openAdapterDatabase(t, ctx, "template0")
}

// MigratedAdapterPool starts at the current schema with no app bootstrap data.
func MigratedAdapterPool(t testing.TB, ctx context.Context) *pgxpool.Pool {
	t.Helper()
	if adapterDatabases.migrated != "" {
		return openAdapterDatabase(t, ctx, adapterDatabases.migrated)
	}
	pool := EmptyAdapterPool(t, ctx)
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	return pool
}

// indexedAdapterPool clones the schema and optional indexes together for
// tests that would otherwise install every index before loading any data.
func indexedAdapterPool(t *testing.T, ctx context.Context) *pgxpool.Pool {
	t.Helper()
	if adapterDatabases.indexed != "" {
		return openAdapterDatabase(t, ctx, adapterDatabases.indexed)
	}
	pool := MigratedAdapterPool(t, ctx)
	if err := EnsureIndexes(ctx, pool); err != nil {
		t.Fatal(err)
	}
	return pool
}

func openAdapterDatabase(t testing.TB, ctx context.Context, template string) *pgxpool.Pool {
	t.Helper()
	cfg := adapterDatabaseConfig(t, ctx, template)
	// Match the smallest default pool on CI, independent of host CPU count.
	cfg.MaxConns = 4
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func adapterDatabaseConfig(t testing.TB, ctx context.Context, template string) *pgxpool.Config {
	t.Helper()
	if adapterDatabases.config == nil {
		t.Skip("real PostgreSQL suite runs inside make adapter-postgres")
	}
	cfg, err := createAdapterDatabase(ctx, template)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := dropAdapterDatabase(cfg.ConnConfig.Database); err != nil {
			t.Error(err)
		}
	})
	return cfg
}

func createAdapterDatabase(ctx context.Context, template string) (*pgxpool.Config, error) {
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return nil, err
	}
	name := "quivr_adapter_" + hex.EncodeToString(suffix[:])
	_, err := adapterDatabases.admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()+" TEMPLATE "+pgx.Identifier{template}.Sanitize())
	if err != nil {
		return nil, fmt.Errorf("create database %s from %s: %w", name, template, err)
	}
	cfg := adapterDatabases.config.Copy()
	cfg.ConnConfig.Database = name
	return cfg, nil
}

func dropAdapterDatabase(name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	// All test pools must close before this cleanup runs. A plain drop reports
	// surviving sessions instead of silently terminating them.
	_, err := adapterDatabases.admin.Exec(ctx, "DROP DATABASE "+pgx.Identifier{name}.Sanitize())
	if err != nil {
		return fmt.Errorf("drop database %s: %w", name, err)
	}
	return nil
}
