package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// storageError contains only engine-owned codes, never a store's diagnostic.
type storageError struct{ code string }

func (e *storageError) Error() string { return e.code }

// runStorage runs maintenance without starting plugins, Temporal or search.
func runStorage(cfg Config, args []string, out io.Writer) error {
	if len(args) == 0 {
		return &storageError{code: "storage_usage"}
	}
	if args[0] != "status" && args[0] != "compact-version-metadata" {
		return &storageError{code: "storage_unknown_command"}
	}
	if len(args) != 1 {
		return &storageError{code: "storage_invalid_arguments"}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	poolConfig, err := cfg.poolConfig("storage")
	if err != nil {
		return &storageError{code: "storage_invalid_database_settings"}
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		return &storageError{code: "storage_database_unavailable"}
	}
	defer pool.Close()
	if err := postgres.SchemaReady(ctx, pool); err != nil {
		return &storageError{code: "storage_status_failed"}
	}
	if args[0] == "status" {
		return json.NewEncoder(out).Encode(map[string]bool{"compact": true})
	}
	if err := cfg.loadObjectStoreSecrets(); err != nil {
		return err
	}
	blobs, err := cfg.newObjectStore()
	if err != nil {
		return err
	}
	// poolConfig sets the session bound in milliseconds. End the page
	// before PostgreSQL closes the connection, even during object I/O when
	// the driver may only see a closed connection instead of SQLSTATE 25P04.
	millis, err := strconv.ParseInt(poolConfig.ConnConfig.RuntimeParams["transaction_timeout"], 10, 64)
	if err != nil || millis <= 0 {
		return &storageError{code: "storage_invalid_database_settings"}
	}
	pageTimeout := time.Duration(millis) * time.Millisecond * 9 / 10
	compactor := postgres.VersionMetadataCompactor{Pool: pool, Blobs: blobs}
	var scanned int64
	const maxBatch = 64
	batch, conflicts := maxBatch, 0
	for {
		start := time.Now()
		page, cancel := context.WithTimeout(ctx, pageTimeout)
		visited, err := compactor.CompactBatch(page, batch)
		elapsed := errors.Is(page.Err(), context.DeadlineExceeded)
		cancel()
		if err != nil && batch > 1 && ctx.Err() == nil && (elapsed || compactPageTimedOut(err)) {
			// The checkpoint is transactional. Retry a smaller page when many
			// distinct external objects exceed the whole-page time bound.
			batch /= 2
			continue
		}
		if errors.Is(err, content.ErrConflict) && ctx.Err() == nil && conflicts < 3 {
			conflicts++
			continue
		}
		if errors.Is(err, postgres.ErrVersionMetadataCompactionDisabled) {
			return &storageError{code: "storage_version_metadata_compaction_disabled"}
		}
		if err != nil {
			return &storageError{code: "storage_version_metadata_compaction_failed"}
		}
		if visited == 0 {
			return json.NewEncoder(out).Encode(map[string]int64{"versions_scanned": scanned})
		}
		scanned += int64(visited)
		conflicts = 0
		if visited == batch && time.Since(start) < min(pageTimeout, 30*time.Second)/3 {
			batch = min(maxBatch, 2*batch)
		}
	}
}

func compactPageTimedOut(err error) bool {
	var pg *pgconn.PgError
	return errors.Is(err, context.DeadlineExceeded) ||
		(errors.As(err, &pg) && pg.Code == "25P04") // PostgreSQL transaction_timeout
}
