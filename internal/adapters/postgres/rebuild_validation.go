package postgres

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/operations"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Bound input records before applying coverage predicates. LIMIT on the missing
// output alone can still walk every covered record in a large corpus. Clean
// pages are evaluated read-only without inserting or deleting scratch rows;
// only observed gaps enter projection_rebuild_dirty_records.
const rebuildValidationBatch = 2048

// Bound multi-page validation per call when resuming from a persisted cursor.
// Each page commits its own short transaction so the shared routing lock is
// released between pages and exclusive cutovers are never stalled.
const (
	rebuildValidationMaxPages = 32
	rebuildValidationBudget   = 2 * time.Second
)

// rebuildValidationCleanupBatch bounds the terminal scratch rows one dispatcher
// poll reclaims without holding the exclusive routing fence.
const (
	rebuildValidationCleanupBatch   = 1024
	rebuildValidationCleanupTimeout = 2 * time.Second
	rebuildRoutingLockTimeout       = "250ms"
)

func isLockNotAvailable(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "55P03"
}

func tryAcquireRebuildRoutingFence(ctx context.Context, tx pgx.Tx) (bool, error) {
	var acquired bool
	if err := tx.QueryRow(ctx, `WITH mode AS MATERIALIZED (SELECT pg_try_advisory_xact_lock_shared($2) AS acquired) SELECT CASE WHEN acquired THEN pg_try_advisory_xact_lock($1) ELSE false END FROM mode`, projectionRoutingLock, journalModeLock).Scan(&acquired); err != nil {
		return false, err
	}
	return acquired, nil
}

// acquireRebuildRoutingFenceBlocking waits up to rebuildRoutingLockTimeout for
// the shared journal mode lock and exclusive projection routing fence so steady
// live ingestion cannot starve rebuild registration or cutover, then restores
// the session lock_timeout before subsequent statements run.
func acquireRebuildRoutingFenceBlocking(ctx context.Context, tx pgx.Tx) (bool, error) {
	var prevTimeout string
	if err := tx.QueryRow(ctx, `SHOW lock_timeout`).Scan(&prevTimeout); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('lock_timeout',$1,true)`, rebuildRoutingLockTimeout); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `WITH mode AS MATERIALIZED (SELECT pg_advisory_xact_lock_shared($2)) SELECT pg_advisory_xact_lock($1) FROM mode`, projectionRoutingLock, journalModeLock); err != nil {
		if isLockNotAvailable(err) {
			return false, nil
		}
		return false, err
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('lock_timeout',$1,true)`, prevTimeout); err != nil {
		return false, err
	}
	return true, nil
}

func acquireRebuildRoutingFence(ctx context.Context, tx pgx.Tx) (bool, error) {
	acquired, err := tryAcquireRebuildRoutingFence(ctx, tx)
	if err != nil || acquired {
		return acquired, err
	}
	return acquireRebuildRoutingFenceBlocking(ctx, tx)
}

const markRebuildRecordsSQL = `INSERT INTO projection_rebuild_dirty_records(organization,operation_id,record_id,version_id)
 SELECT DISTINCT r.organization,s.operation_id,r.id,COALESCE(r.current_version_id,'')
 FROM unnest($1::text[],$2::text[]) k(organization,record_id)
 JOIN records r ON (r.organization,r.id)=(k.organization,k.record_id)
 JOIN projection_rebuild_validation s ON (s.organization,s.corpus_id)=(r.organization,r.corpus_id)
 JOIN operations o ON (o.organization,o.id)=(s.organization,s.operation_id) AND o.state='running'
 ORDER BY r.organization,s.operation_id,r.id
 ON CONFLICT(organization,operation_id,record_id) DO UPDATE SET
 version_id=EXCLUDED.version_id,revision=projection_rebuild_dirty_records.revision+1,checked=false`

const markRebuildVersionSQL = `INSERT INTO projection_rebuild_dirty_records(organization,operation_id,record_id,version_id)
 SELECT v.organization,s.operation_id,v.record_id,COALESCE(r.current_version_id,'')
 FROM record_versions v JOIN records r ON (r.organization,r.id)=(v.organization,v.record_id)
 JOIN projection_rebuild_validation s ON (s.organization,s.corpus_id)=(r.organization,r.corpus_id)
 JOIN operations o ON (o.organization,o.id)=(s.organization,s.operation_id) AND o.state='running'
 WHERE v.organization=$1 AND v.id=$2 ORDER BY s.operation_id
 ON CONFLICT(organization,operation_id,record_id) DO UPDATE SET version_id=EXCLUDED.version_id,revision=projection_rebuild_dirty_records.revision+1,checked=false`

// Both generation overlays and rollback fallback selection participate in the
// gap predicate. Immutable plan identities alone do not capture an epoch swap.
var rebuildFingerprintSQL = `SELECT jsonb_build_object('epoch',COALESCE((SELECT epoch FROM routing_switch_state WHERE singleton),''),
 'plan',COALESCE((SELECT plan_id FROM active_pipeline_plan),''),'routed',to_jsonb(rg),'target',to_jsonb(tg))
 FROM operations o JOIN ` + effectiveGenerationsSQL + ` tg ON tg.id=o.target_generation_id
 JOIN ` + effectiveGenerationsSQL + ` rg ON rg.id=` + routedGenerationSQL("o.organization", "o.corpus_id") + `
 WHERE o.organization=$1 AND o.id=$2`

func rebuildFingerprint(ctx context.Context, tx pgx.Tx, org, id string) ([]byte, error) {
	var raw []byte
	err := tx.QueryRow(ctx, rebuildFingerprintSQL, org, id).Scan(&raw)
	return raw, err
}

// Registration drains previously admitted coverage preparation before enabling
// observation. It does no corpus scan and uses a bounded lock wait so steady
// live ingestion cannot starve registration.
func (s RebuildStore) initializeRebuildValidation(ctx context.Context, org, id string) (bool, error) {
	var exists bool
	if err := s.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM projection_rebuild_validation WHERE organization=$1 AND operation_id=$2)`, org, id).Scan(&exists); err != nil || exists {
		return exists, err
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	acquired, err := acquireRebuildRoutingFence(ctx, tx)
	if err != nil || !acquired {
		return false, err
	}
	if err = lockJournal(ctx, tx, org); err != nil {
		return false, err
	}
	op, err := lockOperation(ctx, tx, org, id)
	if err != nil {
		return false, err
	}
	if op.State != operations.StateRunning {
		return false, operations.ErrNotRunning
	}
	fingerprint, err := rebuildFingerprint(ctx, tx, org, id)
	if err != nil {
		return false, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO projection_rebuild_validation(organization,operation_id,corpus_id,fingerprint) VALUES($1,$2,$3,$4) ON CONFLICT DO NOTHING`, org, id, op.CorpusID, fingerprint)
	if err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

// Owner compatibility intentionally includes current ineligible versions too,
// preserving activation's original population independently of gap eligibility.
var rebuildOwnerGapSQL = `EXISTS(SELECT FROM ` + effectiveGenerationsSQL + ` tg
 JOIN projection_coverage pc ON (pc.organization,pc.version_id,pc.generation_id)=(v.organization,v.id,tg.id) AND ` + effectiveCoverageSQL("pc") + `
 JOIN accepted_revisions ar ON (ar.organization,ar.record_id,ar.slot)=(v.organization,v.record_id,v.slot)
 WHERE tg.id=$3 AND $4::jsonb->>'default'<>''
 AND pc.plugin_id<>COALESCE(tg.ingestion_routing->'routes'->>COALESCE(NULLIF(ar.source_media_type,''),'text/plain'),tg.ingestion_routing->>'default',''))`

type rebuildValidationRecord struct {
	record, version string
	gap, ownerGap   bool
}

func (s RebuildStore) advanceRebuildValidation(ctx context.Context, org, id string, recheckStale bool) error {
	initialized, err := s.initializeRebuildValidation(ctx, org, id)
	if err != nil || !initialized {
		return err
	}
	start := time.Now()
	for page := 0; page < rebuildValidationMaxPages; page++ {
		more, err := s.advanceRebuildValidationPage(ctx, org, id, recheckStale)
		if err != nil || !more || time.Since(start) >= rebuildValidationBudget || ctx.Err() != nil {
			return err
		}
	}
	return nil
}

const rebuildValidationAcquireLockSQL = `SELECT set_config('quivr.rebuild_validation_lock', CASE WHEN pg_try_advisory_xact_lock_shared($1) THEN '1' ELSE '0' END, true) = '1'`

const rebuildValidationLockRowSQL = `SELECT s.fingerprint,s.scan_cursor,s.scanned,s.corpus_id,o.target_generation_id
 FROM projection_rebuild_validation s
 JOIN operations o ON (o.organization,o.id)=(s.organization,s.operation_id)
 WHERE current_setting('quivr.rebuild_validation_lock',true)='1'
  AND s.organization=$1 AND s.operation_id=$2 AND o.state='running'
 FOR UPDATE OF s`

var rebuildValidationPreambleStateSQL = `WITH active_plan AS MATERIALIZED (
 SELECT COALESCE((SELECT plan_id FROM active_pipeline_plan),'') AS plan_id
 WHERE current_setting('quivr.rebuild_validation_lock',true)='1'
),
expected_routing AS MATERIALIZED (
 SELECT jsonb_build_object(
  'default',COALESCE((SELECT pr.plugin_id FROM pipeline_plan_roles rr JOIN plugin_registrations pr ON pr.id=rr.registration_id WHERE rr.plan_id=ap.plan_id AND rr.role IN ('ingestion','ingestion-default') LIMIT 1),''),
  'routes',COALESCE((SELECT jsonb_object_agg(substring(rr.role from 17),pr.plugin_id) FROM pipeline_plan_roles rr JOIN plugin_registrations pr ON pr.id=rr.registration_id WHERE rr.plan_id=ap.plan_id AND rr.role LIKE 'ingestion-route:%'),'{}'::jsonb)
 ) AS routing
 FROM active_plan ap
)
SELECT jsonb_build_object(
  'epoch',COALESCE((SELECT epoch FROM routing_switch_state WHERE singleton),''),
  'plan',ap.plan_id,
  'routed',to_jsonb(rg),
  'target',to_jsonb(tg)
 ),
 exp.routing,
 tg.ingestion_routing IS NOT NULL AND (
  exp.routing->>'default'='' OR (
   COALESCE(tg.ingestion_routing->>'default','')=COALESCE(exp.routing->>'default','')
   AND COALESCE(tg.ingestion_routing->'routes','{}'::jsonb)=COALESCE(exp.routing->'routes','{}'::jsonb)
  )
 )
FROM operations o
JOIN active_plan ap ON true
JOIN expected_routing exp ON true
JOIN ` + effectiveGenerationsSQL + ` tg ON tg.id=o.target_generation_id
JOIN ` + effectiveGenerationsSQL + ` rg ON rg.id=` + routedGenerationSQL("o.organization", "o.corpus_id") + `
WHERE current_setting('quivr.rebuild_validation_lock',true)='1'
 AND o.organization=$1 AND o.id=$2`

type rebuildValidationPreamble struct {
	shared      bool
	previous    []byte
	cursor      string
	scanned     bool
	corpusID    string
	target      string
	fingerprint []byte
	expected    []byte
	compatible  bool
}

// loadRebuildValidationPreamble pipelines the per-page routing fence, validation
// row lock, and combined fingerprint/routing/compatibility read in one round
// trip. Each queued statement executes sequentially on the server, so the row
// lock and state read take fresh READ COMMITTED snapshots after the fence and
// row lock are acquired, and the transaction-local setting gates subsequent
// statements to zero rows without locking when the shared fence is contended.
func loadRebuildValidationPreamble(ctx context.Context, tx pgx.Tx, org, id string) (rebuildValidationPreamble, error) {
	var out rebuildValidationPreamble
	batch := &pgx.Batch{}
	batch.Queue(rebuildValidationAcquireLockSQL, projectionRoutingLock)
	batch.Queue(rebuildValidationLockRowSQL, org, id)
	batch.Queue(rebuildValidationPreambleStateSQL, org, id)
	results := tx.SendBatch(ctx, batch)
	if err := results.QueryRow().Scan(&out.shared); err != nil {
		_ = results.Close()
		return out, err
	}
	if !out.shared {
		return out, results.Close()
	}
	err := results.QueryRow().Scan(&out.previous, &out.cursor, &out.scanned, &out.corpusID, &out.target)
	if errors.Is(err, pgx.ErrNoRows) {
		_ = results.Close()
		return out, operations.ErrNotRunning
	}
	if err != nil {
		_ = results.Close()
		return out, err
	}
	if err = results.QueryRow().Scan(&out.fingerprint, &out.expected, &out.compatible); err != nil {
		_ = results.Close()
		return out, err
	}
	return out, results.Close()
}

func (s RebuildStore) advanceRebuildValidationPage(ctx context.Context, org, id string, recheckStale bool) (bool, error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	p, err := loadRebuildValidationPreamble(ctx, tx, org, id)
	if err != nil || !p.shared {
		return false, err
	}
	cursor, scanned, corpusID, target := p.cursor, p.scanned, p.corpusID, p.target
	fingerprint, expected := p.fingerprint, p.expected
	fingerprintChanged := !bytes.Equal(p.previous, fingerprint)
	startedFromZero := cursor == ""
	if fingerprintChanged {
		cursor, scanned, startedFromZero = "", false, true
	}
	if !p.compatible {
		if _, err = tx.Exec(ctx, `UPDATE projection_rebuild_validation SET owner_gap=true,fingerprint=$3 WHERE organization=$1 AND operation_id=$2`, org, id, fingerprint); err != nil {
			return false, err
		}
		return false, tx.Commit(ctx)
	}
	foundGaps := false
	if !scanned {
		// Evaluate the bounded page read-only first. Clean rows need no scratch
		// insert or delete because writers arriving after this read still
		// insert unchecked dirty rows that this scan never deletes.
		rows, err := tx.Query(ctx, `WITH page AS MATERIALIZED (
 SELECT * FROM records WHERE organization=$1 AND corpus_id=$2 AND current_version_id>$5 ORDER BY current_version_id LIMIT $6
)
SELECT r.id,r.current_version_id,COALESCE((`+rebuildGapSQL+`),false),COALESCE((`+rebuildOwnerGapSQL+`),false)
FROM page r
LEFT JOIN LATERAL (SELECT * FROM record_versions WHERE organization=r.organization AND id=r.current_version_id LIMIT 1) v ON true
ORDER BY r.current_version_id`, org, corpusID, target, expected, cursor, rebuildValidationBatch)
		if err != nil {
			return false, err
		}
		pageRows, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (rebuildValidationRecord, error) {
			var out rebuildValidationRecord
			err := r.Scan(&out.record, &out.version, &out.gap, &out.ownerGap)
			return out, err
		})
		if err != nil {
			return false, err
		}
		gapIDs := make([]string, 0)
		for _, r := range pageRows {
			cursor = r.version
			if r.gap || r.ownerGap {
				gapIDs = append(gapIDs, r.record)
			}
		}
		// Only observed gaps enter the dirty ledger; lock and recheck them in
		// record_id order before marking checked=true.
		if len(gapIDs) > 0 {
			slices.Sort(gapIDs)
			if _, err = tx.Exec(ctx, `INSERT INTO projection_rebuild_dirty_records(organization,operation_id,record_id)
 SELECT $1,$2,k FROM unnest($3::text[]) k ORDER BY k ON CONFLICT DO NOTHING`, org, id, gapIDs); err != nil {
				return false, err
			}
			rows, err = tx.Query(ctx, `SELECT record_id FROM projection_rebuild_dirty_records WHERE organization=$1 AND operation_id=$2 AND record_id=ANY($3::text[]) ORDER BY record_id FOR UPDATE`, org, id, gapIDs)
			if err != nil {
				return false, err
			}
			if _, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
				return false, err
			}
			gapsRemaining, err := s.checkRebuildRecords(ctx, tx, org, id, corpusID, target, expected, gapIDs)
			if err != nil {
				return false, err
			}
			foundGaps = gapsRemaining > 0
		}
		scanned = len(pageRows) < rebuildValidationBatch
	}
	// Only unchecked mutations need reconciliation. Checked rows represent
	// known gaps and return to this queue when coverage/eligibility changes.
	rows, err := tx.Query(ctx, `SELECT record_id FROM projection_rebuild_dirty_records WHERE organization=$1 AND operation_id=$2 AND NOT checked ORDER BY record_id LIMIT $3 FOR UPDATE`, org, id, rebuildValidationBatch)
	if err != nil {
		return false, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return false, err
	}
	if len(ids) > 0 {
		gapsRemaining, err := s.checkRebuildRecords(ctx, tx, org, id, corpusID, target, expected, ids)
		if err != nil {
			return false, err
		}
		if gapsRemaining > 0 {
			foundGaps = true
		}
	}
	var staleCount int
	if recheckStale && len(ids) == 0 && !foundGaps {
		// Self-heal any checked=true row whose concurrent CoverRebuild
		// committed after this scan first observed it missing.
		rows, err = tx.Query(ctx, `WITH page AS MATERIALIZED (
 SELECT record_id FROM projection_rebuild_dirty_records WHERE organization=$1 AND operation_id=$5 AND checked ORDER BY version_id LIMIT $6
)
SELECT d.record_id
FROM page p
JOIN projection_rebuild_dirty_records d ON (d.organization,d.operation_id,d.record_id)=($1,$5,p.record_id)
LEFT JOIN LATERAL (SELECT * FROM records WHERE organization=$1 AND id=d.record_id LIMIT 1) r ON true
LEFT JOIN LATERAL (SELECT * FROM record_versions WHERE organization=r.organization AND id=r.current_version_id LIMIT 1) v ON true
WHERE NOT COALESCE((`+rebuildGapSQL+`),false) AND NOT COALESCE((`+rebuildOwnerGapSQL+`),false)
ORDER BY d.record_id
FOR UPDATE OF d`, org, corpusID, target, expected, id, rebuildValidationBatch)
		if err != nil {
			return false, err
		}
		staleIDs, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return false, err
		}
		staleCount = len(staleIDs)
		if staleCount > 0 {
			gapsRemaining, err := s.checkRebuildRecords(ctx, tx, org, id, corpusID, target, expected, staleIDs)
			if err != nil {
				return false, err
			}
			if gapsRemaining > 0 {
				foundGaps = true
			}
		}
	}
	_, err = tx.Exec(ctx, `UPDATE projection_rebuild_validation SET fingerprint=$3,scan_cursor=$4,scanned=$5,owner_gap=CASE WHEN $6 THEN false ELSE owner_gap END WHERE organization=$1 AND operation_id=$2`, org, id, fingerprint, cursor, scanned, fingerprintChanged)
	if err != nil {
		return false, err
	}
	if err = tx.Commit(ctx); err != nil {
		return false, err
	}
	more := !startedFromZero && !foundGaps && (!scanned || len(ids) == rebuildValidationBatch || staleCount == rebuildValidationBatch)
	return more, nil
}

func (s RebuildStore) checkRebuildRecords(ctx context.Context, tx pgx.Tx, org, id, corpusID, target string, expected []byte, ids []string) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	rows, err := tx.Query(ctx, `SELECT r.id,COALESCE(v.id,''),COALESCE((`+rebuildGapSQL+`),false),COALESCE((`+rebuildOwnerGapSQL+`),false)
 FROM unnest($5::text[]) k(record_id)
 JOIN LATERAL (SELECT * FROM records WHERE organization=$1 AND id=k.record_id LIMIT 1) r ON true
 LEFT JOIN LATERAL (SELECT * FROM record_versions WHERE organization=r.organization AND id=r.current_version_id LIMIT 1) v ON true`, org, corpusID, target, expected, ids)
	if err != nil {
		return 0, err
	}
	checked, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (rebuildValidationRecord, error) {
		var out rebuildValidationRecord
		err := r.Scan(&out.record, &out.version, &out.gap, &out.ownerGap)
		return out, err
	})
	if err != nil {
		return 0, err
	}
	// Rows disappeared from canonical state are clean; no foreign-key cascade
	// or mutable record lock is needed while owning their observation rows.
	gaps := make([]string, 0, len(checked))
	versions := make([]string, 0, len(checked))
	owners := make([]bool, 0, len(checked))
	for _, r := range checked {
		if r.gap || r.ownerGap {
			gaps = append(gaps, r.record)
			versions = append(versions, r.version)
			owners = append(owners, r.ownerGap)
		}
	}
	// Known gaps stay queued as checked; every other observed row is clean.
	// Both statements share one round trip over rows this transaction owns.
	writes := &pgx.Batch{}
	if len(gaps) > 0 {
		writes.Queue(`UPDATE projection_rebuild_dirty_records d SET checked=true,version_id=k.version_id,owner_gap=k.owner_gap
 FROM unnest($3::text[],$4::text[],$5::bool[]) k(record_id,version_id,owner_gap)
 WHERE d.organization=$1 AND d.operation_id=$2 AND d.record_id=k.record_id`, org, id, gaps, versions, owners)
	}
	if len(gaps) < len(ids) {
		writes.Queue(`DELETE FROM projection_rebuild_dirty_records WHERE organization=$1 AND operation_id=$2 AND record_id=ANY($3::text[]) AND NOT(record_id=ANY($4::text[]))`, org, id, ids, gaps)
	}
	return len(gaps), tx.SendBatch(ctx, writes).Close()
}

// Select bounded ledger inputs before canonical checks. Forward ordering still
// honors the dispatch cursor, and an exhausted forward page wraps for repair.
func (s RebuildStore) rebuildValidationCandidates(ctx context.Context, org, id, after string, limit int) ([]retrieval.RebuildCandidate, error) {
	var corpusID, target string
	if err := s.Pool.QueryRow(ctx, `SELECT corpus_id,target_generation_id FROM operations WHERE organization=$1 AND id=$2`, org, id).Scan(&corpusID, &target); err != nil {
		return nil, err
	}
	query := `WITH page AS MATERIALIZED (SELECT record_id FROM projection_rebuild_dirty_records WHERE organization=$1 AND operation_id=$6 AND version_id>$5 ORDER BY version_id LIMIT $4)
 SELECT r.id,v.id,r.namespace,` + rebuildVectorsRequiredSQL + ` FROM page p JOIN records r ON r.organization=$1 AND r.id=p.record_id
 JOIN record_versions v ON (v.organization,v.id)=(r.organization,r.current_version_id) WHERE ` + rebuildGapSQL + ` ORDER BY v.id`
	rows, err := s.Pool.Query(ctx, query, org, corpusID, target, limit, after, id)
	if err != nil {
		return nil, err
	}
	return collectRebuildCandidates(rows)
}

// Dispatcher polling reclaims terminal scratch state even if its rebuild
// workflow has stopped. It skips lock acquisition entirely when no terminal
// ledger exists, deletes scratch rows in lock-free batches while the parent
// validation row remains discoverable, and only acquires the exclusive routing
// fence briefly to remove the final validation row with strict orphan safety.
func (s OperationStore) cleanupRebuildValidation(parent context.Context) error {
	ctx, cancel := context.WithTimeout(parent, rebuildValidationCleanupTimeout)
	defer cancel()
	var org, id string
	err := s.Pool.QueryRow(ctx, `SELECT s.organization,s.operation_id FROM projection_rebuild_validation s JOIN operations o ON (o.organization,o.id)=(s.organization,s.operation_id) WHERE o.state NOT IN ('queued','running') ORDER BY s.organization,s.operation_id LIMIT 1`).Scan(&org, &id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// Delete the locked batch by tuple identity: a TID scan linear in the page.
	// Because projection_rebuild_validation still tracks this terminal
	// Operation, draining dirty rows needs no exclusive routing fence.
	tag, err := s.Pool.Exec(ctx, `DELETE FROM projection_rebuild_dirty_records WHERE ctid=ANY(ARRAY(
 SELECT ctid FROM projection_rebuild_dirty_records WHERE organization=$1 AND operation_id=$2 ORDER BY record_id LIMIT $3 FOR UPDATE SKIP LOCKED))`, org, id, rebuildValidationCleanupBatch)
	if err != nil || tag.RowsAffected() >= rebuildValidationCleanupBatch {
		return err
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// Drain writers that observed running before cancellation committed. Without
	// this fence their late UPSERT could recreate a ledger row after the
	// validation row was removed, leaving an orphan no dispatcher could find.
	acquired, err := tryAcquireRebuildRoutingFence(ctx, tx)
	if err != nil || !acquired {
		return err
	}
	err = tx.QueryRow(ctx, `SELECT s.organization,s.operation_id FROM projection_rebuild_validation s JOIN operations o ON (o.organization,o.id)=(s.organization,s.operation_id) WHERE s.organization=$1 AND s.operation_id=$2 AND o.state NOT IN ('queued','running') FOR UPDATE OF s SKIP LOCKED`, org, id).Scan(&org, &id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `DELETE FROM projection_rebuild_dirty_records WHERE ctid=ANY(ARRAY(
 SELECT ctid FROM projection_rebuild_dirty_records WHERE organization=$1 AND operation_id=$2 ORDER BY record_id LIMIT $3 FOR UPDATE SKIP LOCKED))`, org, id, rebuildValidationCleanupBatch); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `DELETE FROM projection_rebuild_validation s WHERE organization=$1 AND operation_id=$2 AND NOT COALESCE((SELECT true FROM projection_rebuild_dirty_records d WHERE d.organization=s.organization AND d.operation_id=s.operation_id ORDER BY d.record_id LIMIT 1),false)`, org, id); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
