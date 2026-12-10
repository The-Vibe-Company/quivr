package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/history"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// HistoryStore compacts detail without removing replay or monitoring identities.
type HistoryStore struct{ Pool *pgxpool.Pool }

var _ history.Store = HistoryStore{}

// PruneHistory gives every table a turn even when a protected row or a busy
// Organization blocks another table. Each transaction processes one Organization
// and at most batch candidates; checkpoints advance over retained rows too.
func (s HistoryStore) PruneHistory(ctx context.Context, p history.Policy, batch int) (int, error) {
	if p.Disabled {
		return 0, nil
	}
	if batch < 1 || batch > 1000 || p.ImportDetail <= 0 || p.AlertDetail <= 0 {
		return 0, errors.New("invalid history retention policy")
	}
	total := 0
	var failure error
	for _, stage := range historyStages {
		if ctx.Err() != nil {
			return total, errors.Join(failure, ctx.Err())
		}
		n, err := s.historyBatch(ctx, p, stage, batch)
		total += n
		if err != nil {
			failure = errors.Join(failure, fmt.Errorf("history %s: %w", stage.kind, err))
		}
	}
	return total, failure
}

type historyStage struct {
	kind, table, keys, guard, mutation string
	tableLock                          string
	imports, clock                     bool
	nextOrgSQL, lockSQL, mutationSQL   string
}

const (
	tableLockHistoryBatchCap = 100
	historyBatchBeginSQL     = `BEGIN; SET LOCAL lock_timeout='100ms'; SET LOCAL statement_timeout='3s'`
)

// Scalar point probes intentionally exclude whole-table hash alternatives.
var historyWatermark = `LEAST(COALESCE((SELECT p.pruned_through FROM change_journal_prunes p WHERE p.organization=c.organization),0),` + journalHeadSQL("c.organization") + `)`

const historyPendingEvaluation = `COALESCE((SELECT true FROM evaluation_intents i WHERE i.organization=c.organization AND i.record_version_id=c.record_version_id AND i.state='pending' LIMIT 1),false)`

// The earliest decided evaluation per pair is a permanent deduplication fact.
// Keeping it also protects events still undispatched and later Version reverts.
var historyStages = []historyStage{
	{kind: "receipts", table: "ingestion_receipts", keys: "organization,id", imports: true,
		guard: `c.state='resolved' AND c.accepted_at<now()-make_interval(secs=>$4::double precision)
 AND (octet_length(c.canonical_request)>0 OR c.command<>'{}'::jsonb)
 AND (octet_length(c.request_digest)=32 OR (c.request_digest IS NULL AND octet_length(c.canonical_request)>0))
 AND NOT COALESCE((SELECT NOT o.dispatched FROM ingestion_outbox o WHERE (o.organization,o.receipt_id)=(c.organization,c.id)),false)
 AND NOT COALESCE((SELECT NOT o.dispatched FROM bulk_ingestion_outbox o WHERE (o.organization,o.receipt_id)=(c.organization,c.id)),false)`,
		mutation: `UPDATE ingestion_receipts h SET request_digest=COALESCE(h.request_digest,sha256(h.canonical_request)),canonical_request=''::bytea,command='{}'::jsonb`},
	{kind: "revisions", table: "accepted_revisions", keys: "organization,record_id,slot", imports: true,
		guard: `c.command<>'{}'::jsonb AND c.accepted_at<now()-make_interval(secs=>$4::double precision)
 AND COALESCE((SELECT (` + deadVersionSQL + `) AND NOT v.quarantined AND v.processing='idle'
 FROM record_versions v JOIN LATERAL (SELECT * FROM records r WHERE (r.organization,r.id)=(v.organization,v.record_id) LIMIT 1) r ON true
 WHERE (v.organization,v.id)=(c.organization,c.version_id) LIMIT 1),false)
 AND NOT COALESCE((SELECT true FROM ingestion_receipts rc WHERE rc.organization=c.organization AND rc.record_id=c.record_id AND rc.slot=c.slot AND rc.state='pending' LIMIT 1),false)`,
		mutation: `UPDATE accepted_revisions h SET command='{}'::jsonb`},
	{kind: "evaluations", table: "evaluation_intents", keys: "organization,subscription_version_id,sequence", clock: true,
		guard: `c.state='done' AND c.retention_started_at<now()-make_interval(secs=>$4::double precision)
 AND c.sequence<=` + journalHeadSQL("c.organization") + `
 AND c.sequence<=COALESCE((SELECT p.position FROM monitoring_checkpoints p WHERE p.organization=c.organization),0)
 AND (c.kind<>'evaluation' OR c.outcome NOT IN ` + decidedOutcomes + ` OR COALESCE((
  SELECT true FROM evaluation_intents d WHERE d.organization=c.organization
   AND d.subscription_version_id=c.subscription_version_id AND d.record_version_id=c.record_version_id
   AND d.sequence<c.sequence AND d.kind='evaluation' AND d.state='done' AND d.outcome IN ` + decidedOutcomes + ` LIMIT 1),false))
 AND NOT ` + historyPendingEvaluation + `
 AND COALESCE((SELECT ` + deadVersionSQL + ` FROM record_versions v
 JOIN LATERAL (SELECT * FROM records r WHERE (r.organization,r.id)=(v.organization,v.record_id) LIMIT 1) r ON true
 WHERE (v.organization,v.id)=(c.organization,c.record_version_id) AND NOT v.quarantined LIMIT 1),false)`,
		mutation: `DELETE FROM evaluation_intents h`},
	{kind: "notices", table: "monitoring_notices", keys: "organization,event_id", clock: true,
		guard:    `octet_length(c.body)>0 AND c.delivery_id IS NULL AND c.retention_started_at<now()-make_interval(secs=>$4::double precision) AND c.position<=` + historyWatermark,
		mutation: `UPDATE monitoring_notices h SET body=''::bytea`},
	{kind: "matches", table: "matches", keys: "organization,id", clock: true,
		guard: `c.evidence<>'null'::jsonb AND c.retention_started_at<now()-make_interval(secs=>$4::double precision) AND c.position<=` + historyWatermark + `
 AND NOT COALESCE((SELECT true FROM deliveries d WHERE d.organization=c.organization AND d.match_id=c.id AND d.state<>'delivered' LIMIT 1),false)
 AND NOT ` + historyPendingEvaluation,
		mutation: `UPDATE matches h SET evidence='null'::jsonb`},
	// A pending dirty revision is never purged. Drain even readers that
	// captured a revision before it became clean so a recreated revision
	// cannot be mistakenly acknowledged by either version of the reconciler.
	{kind: "queue_observations", table: "parallel_queue_observations", keys: "organization,record_id", imports: true,
		tableLock: "ACCESS EXCLUSIVE",
		guard:     `c.revision=c.applied_revision AND c.changed_at<now()-make_interval(secs=>$4::double precision)`,
		mutation:  `DELETE FROM parallel_queue_observations h`},
	// Claim rows are serialization locks. The durable receipt, operation and
	// monitoring tables own replay. Drain writers to exclude the gap between
	// INSERT ON CONFLICT DO NOTHING and SELECT FOR UPDATE in old binaries too.
	{kind: "request_claims", table: "journal_request_claims", keys: "organization,family,request_key", imports: true, clock: true,
		tableLock: "SHARE ROW EXCLUSIVE",
		guard:     `c.retention_started_at<now()-make_interval(secs=>$4::double precision)`,
		mutation:  `DELETE FROM journal_request_claims h`},
}

func init() {
	for i := range historyStages {
		historyStages[i].prepare()
	}
}

func historyKeyCursorSQL(keys []string, expr string) string {
	parts := make([]string, len(keys))
	for i, key := range keys {
		if key == "sequence" {
			parts[i] = fmt.Sprintf("COALESCE((%s->>%d)::bigint,0)", expr, i)
		} else {
			parts[i] = fmt.Sprintf("COALESCE(%s->>%d,'')", expr, i)
		}
	}
	return strings.Join(parts, ",")
}

func (st *historyStage) prepare() {
	keys := strings.Split(st.keys, ",")
	pairsH := make([]string, len(keys))
	pairsC := make([]string, len(keys))
	pairsT := make([]string, len(keys))
	desc := make([]string, len(keys))
	for i, key := range keys {
		pairsH[i] = "h." + key
		pairsC[i] = "c." + key
		pairsT[i] = "t." + key
		desc[i] = key + " DESC"
	}
	tKeys := strings.Join(pairsT, ",")
	checkpointCursor := historyKeyCursorSQL(keys, "checkpoint.cursor")
	st.nextOrgSQL = `WITH checkpoint AS MATERIALIZED (` +
		`SELECT cursor FROM history_retention_progress WHERE kind=$1 FOR UPDATE SKIP LOCKED` +
		`), next_org AS MATERIALIZED (` +
		`SELECT checkpoint.cursor,` +
		`(SELECT t.organization FROM ` + st.table + ` t WHERE (` + tKeys + `)>(` + checkpointCursor + `) ORDER BY ` + tKeys + ` LIMIT 1) AS org ` +
		`FROM checkpoint` +
		`), reset AS (` +
		`UPDATE history_retention_progress h SET cursor='[]'::jsonb ` +
		`FROM next_org n WHERE h.kind=$1 AND n.org IS NULL AND n.cursor<>'[]'::jsonb` +
		`) SELECT n.cursor, n.org FROM next_org n`

	if st.tableLock != "" {
		st.lockSQL = `LOCK TABLE ` + st.table + ` IN ` + st.tableLock + ` MODE NOWAIT`
	}

	paramCursor := historyKeyCursorSQL(keys, "$1::jsonb")
	join := `(` + strings.Join(pairsH, ",") + `)=(` + strings.Join(pairsC, ",") + `)`
	var b strings.Builder
	b.WriteString(`WITH candidates AS MATERIALIZED (SELECT * FROM `)
	b.WriteString(st.table)
	b.WriteString(` WHERE organization=$2 AND (`)
	b.WriteString(st.keys)
	b.WriteString(`)>(`)
	b.WriteString(paramCursor)
	b.WriteString(`) ORDER BY `)
	b.WriteString(st.keys)
	b.WriteString(` LIMIT $3 FOR UPDATE), `)
	if st.clock {
		// First observation starts a full window, conservatively for old and
		// previous-binary rows too. Clock initialization and reclamation target
		// disjoint rows of this bounded, locked candidate page.
		b.WriteString(`clocked AS (UPDATE `)
		b.WriteString(st.table)
		b.WriteString(` h SET retention_started_at=now() FROM candidates c WHERE `)
		b.WriteString(join)
		b.WriteString(` AND c.retention_started_at IS NULL RETURNING 1), `)
	}
	b.WriteString(`mutated AS (`)
	b.WriteString(st.mutation)
	if strings.HasPrefix(st.mutation, "DELETE") {
		b.WriteString(` USING candidates c WHERE `)
	} else {
		b.WriteString(` FROM candidates c WHERE `)
	}
	b.WriteString(join)
	b.WriteString(` AND `)
	b.WriteString(st.guard)
	b.WriteString(` RETURNING 1), next_cursor AS (`)
	b.WriteString(`SELECT COALESCE((SELECT jsonb_build_array(`)
	b.WriteString(st.keys)
	b.WriteString(`) FROM candidates ORDER BY `)
	b.WriteString(strings.Join(desc, ","))
	b.WriteString(` LIMIT 1),'[]'::jsonb) AS cursor), progress AS (`)
	b.WriteString(`UPDATE history_retention_progress h SET cursor=n.cursor FROM next_cursor n WHERE h.kind=$5 AND h.cursor IS DISTINCT FROM n.cursor`)
	b.WriteString(`) SELECT (SELECT count(*) FROM mutated)`)
	st.mutationSQL = b.String()
}

func (s HistoryStore) historyBatch(parent context.Context, p history.Policy, stage historyStage, batch int) (int, error) {
	ctx, cancel := context.WithTimeout(parent, 4*time.Second)
	defer cancel()
	conn, err := s.Pool.Acquire(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Release()
	defer func() {
		if conn.Conn().PgConn().TxStatus() != 'I' {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 500*time.Millisecond)
			defer cancel()
			_, _ = conn.Exec(cleanup, "rollback")
		}
	}()
	// Open the transaction and arm lock/statement timeouts before any
	// extended-protocol Parse in the setup batch acquires table locks.
	if _, err = conn.Exec(ctx, historyBatchBeginSQL); err != nil {
		return 0, err
	}

	// An ordinary application write initializes only this stage's checkpoint.
	// The transaction deadline also bounds conflicts with another worker.
	// Keeping INSERT and SELECT as separate statements in one batch gives
	// SELECT a fresh READ COMMITTED snapshot after ON CONFLICT DO NOTHING.
	setup := &pgx.Batch{}
	setup.Queue(`INSERT INTO history_retention_progress(kind) VALUES($1) ON CONFLICT DO NOTHING`, stage.kind)
	setup.Queue(stage.nextOrgSQL, stage.kind)
	if stage.tableLock != "" {
		// Tighten statement_timeout before the locked cleanup batch begins so
		// PostgreSQL arms the 250ms timer at the start of that pipeline.
		setup.Queue(`SELECT set_config('statement_timeout','250ms',true)`)
	}
	setupResults := conn.SendBatch(ctx, setup)
	if _, err = setupResults.Exec(); err != nil {
		_ = setupResults.Close()
		return 0, err
	}
	var cursor json.RawMessage
	var org *string
	if err = setupResults.QueryRow().Scan(&cursor, &org); err != nil {
		_ = setupResults.Close()
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil
		}
		return 0, err
	}
	if stage.tableLock != "" {
		if _, err = setupResults.Exec(); err != nil {
			_ = setupResults.Close()
			return 0, err
		}
	}
	if err = setupResults.Close(); err != nil {
		return 0, err
	}
	if org == nil {
		return 0, historyCommit(ctx, conn)
	}

	age := p.AlertDetail
	if stage.imports {
		age = p.ImportDetail
	}
	var work *pgx.Batch
	var lockStatements int
	if stage.tableLock != "" {
		batch = min(batch, tableLockHistoryBatchCap)
		// Acquire the fence immediately or leave this page for the next pass.
		// In particular, never queue an exclusive lock in front of writers.
		work = &pgx.Batch{}
		work.Queue(stage.lockSQL)
		lockStatements = 1
	} else {
		// Writers changing eligibility take the journal before row locks.
		work = journalBatch(*org)
		lockStatements = work.Len()
	}
	work.Queue(stage.mutationSQL, cursor, *org, batch, age.Seconds(), stage.kind)
	work.Queue("commit")

	results := conn.SendBatch(ctx, work)
	defer results.Close()
	for range lockStatements {
		if _, err = results.Exec(); err != nil {
			var pgErr *pgconn.PgError
			if stage.tableLock != "" && errors.As(err, &pgErr) && pgErr.Code == "55P03" {
				return 0, nil
			}
			return 0, err
		}
	}
	var removed int
	if err = results.QueryRow().Scan(&removed); err != nil {
		// A canceled cleanup rolls back without advancing the checkpoint.
		var pgErr *pgconn.PgError
		if stage.tableLock != "" && errors.As(err, &pgErr) && pgErr.Code == "57014" {
			return 0, nil
		}
		return 0, err
	}
	tag, err := results.Exec()
	if err != nil {
		return 0, err
	}
	if tag.String() != "COMMIT" {
		return 0, pgx.ErrTxCommitRollback
	}
	if err = results.Close(); err != nil {
		return 0, err
	}
	return removed, nil
}

func historyCommit(ctx context.Context, conn *pgxpool.Conn) error {
	tag, err := conn.Exec(ctx, "commit")
	if err != nil {
		return err
	}
	if tag.String() != "COMMIT" {
		return pgx.ErrTxCommitRollback
	}
	return nil
}
