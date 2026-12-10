package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type journalFinish func() error
type journalPreparation func(context.Context, pgx.Tx) (journalFinish, error)
type journalGroupKey struct{}
type journalEvent struct {
	eventInput
	trace string
}
type journalGroup struct {
	organization       string
	locked             bool
	events             []journalEvent
	records            map[string]bool
	beforeFinishes     []journalFinish
	entries            []content.IngestionCommit
	preparedVectors    map[string]bool
	segmented          map[string]bool
	modalitySummarized map[string]bool
	digests            map[string]string
}

var errJournalReplay = errors.New("journal receipt already resolved")

func journalGroupOf(ctx context.Context) *journalGroup {
	group, _ := ctx.Value(journalGroupKey{}).(*journalGroup)
	return group
}

// CommitIngestion reports success per member only after a durable group commit.
// Invalid metadata or an unavailable object excludes its dependents before
// publication. If the journal transaction fails, single-member retries isolate
// the failure after the transaction rolls back.
func (s MaterializationStore) CommitIngestion(ctx context.Context, entries []content.IngestionCommit) []error {
	outcomes := make([]error, len(entries))
	err := s.commitIngestionGroup(ctx, entries, outcomes)
	if err == nil {
		return outcomes
	}
	for i, e := range entries {
		if e.Context == nil {
			outcomes[i] = content.ErrInvalid
			continue
		}
		if e.Context.Err() != nil {
			outcomes[i] = e.Context.Err()
			continue
		}
		if outcomes[i] != nil {
			continue
		}
		// A cancelled sibling may abort the group, but healthy members retain
		// their own activity/stage context and can commit independently.
		if e.Kind == content.CommitPublication {
			if err := s.commitIngestionGroup(e.Context, entries[i:i+1], outcomes[i:i+1]); err != nil {
				outcomes[i] = err
			}
			continue
		}
		outcomes[i] = retryJournalWrite(e.Context, "ingestion fallback", func(ctx context.Context) error {
			switch e.Kind {
			case content.CommitMaterialization:
				return s.publishAttempt(ctx, e.Publication.Work, e.Publication.Publication)
			case content.CommitBaseline:
				return (ProjectionStore{Pool: s.Pool}).promoteAttempt(ctx, e.Organization, e.Segmentation, e.Generation)
			case content.CommitVectors:
				return (EmbeddingStore{Pool: s.Pool}).commitEnrichmentAttempt(ctx, e.Organization, e.Segmentation, e.Generation, e.Artifacts)
			default:
				return content.ErrInvalid
			}
		})
	}
	return outcomes
}

type ingestionMemberContext struct {
	context.Context
	values context.Context
}

func (c ingestionMemberContext) Value(key any) any { return c.values.Value(key) }

func (s MaterializationStore) commitIngestionGroup(ctx context.Context, entries []content.IngestionCommit, outcomes []error) error {
	if len(entries) == 0 {
		return nil
	}
	if len(entries) > content.MaxIngestionCommitGroup {
		return content.ErrInvalid
	}
	org := entries[0].Organization
	seen := map[string]bool{}
	for _, e := range entries {
		if e.Organization != org || e.RecordID == "" || seen[e.RecordID] || e.Context == nil {
			return content.ErrInvalid
		}
		seen[e.RecordID] = true
		switch e.Kind {
		case content.CommitPublication, content.CommitMaterialization:
			w, p := e.Publication.Work, e.Publication.Publication
			if w.Organization != org || w.RecordID != e.RecordID || p.Quarantine != nil {
				return content.ErrInvalid
			}
			if err := e.Context.Err(); err != nil {
				return err
			}
		}
	}
	staged, err := s.stageIngestionMetadata(ctx, org, entries, outcomes)
	if err != nil {
		return err
	}
	preparations := make([]journalPreparation, 0, len(entries))
	metadata := make([]versionMetadataWrite, 0, len(entries))
	healthy := make([]content.IngestionCommit, 0, len(entries))
	for i, e := range entries {
		if outcomes[i] != nil {
			continue
		}
		healthy = append(healthy, e)
		prepared := staged[i]
		metadata = append(metadata, prepared)
		preparations = append(preparations, func(groupCtx context.Context, tx pgx.Tx) (journalFinish, error) {
			member := context.WithValue(ingestionMemberContext{groupCtx, e.Context}, journalGroupKey{}, journalGroupOf(groupCtx))
			switch e.Kind {
			case content.CommitPublication, content.CommitMaterialization:
				w, p := e.Publication.Work, e.Publication.Publication
				finish, err := preparePublication(member, tx, w, p, prepared)
				if finish == nil && err == nil && e.Kind == content.CommitPublication {
					// Another worker may have materialized the receipt while its
					// provider ran. Resolution alone does not prove keyword readiness.
					return nil, ErrGenerationChanged
				}
				if err != nil || finish == nil || e.Kind == content.CommitMaterialization {
					return finish, err
				}
				seg, g := e.Publication.Segmentation, e.Publication.Generation
				if seg.VersionID != w.VersionID {
					return nil, content.ErrInvalid
				}
				segmented, err := prepareSegmentation(member, tx, org, seg)
				if err != nil {
					return nil, err
				}
				return func() error {
					if err := finish(); err != nil {
						return err
					}
					if segmented != nil {
						if err := segmented(); err != nil {
							return err
						}
					}
					return promoteCanonical(member, tx, org, seg, g)
				}, nil
			case content.CommitBaseline:
				return func() error { return promoteCanonical(member, tx, org, e.Segmentation, e.Generation) }, nil
			case content.CommitVectors:
				return prepareEnrichment(member, tx, org, e.Segmentation, e.Generation, e.Artifacts)
			default:
				return nil, content.ErrInvalid
			}
		})
	}
	if len(healthy) == 0 {
		return nil
	}
	return commitJournalGroup(ctx, s.Pool, org, preparations, metadata, healthy)
}

func (s MaterializationStore) stageIngestionMetadata(ctx context.Context, org string, entries []content.IngestionCommit, outcomes []error) ([]versionMetadataWrite, error) {
	prepareCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	db := database(ctx, s.Pool)
	for _, e := range entries {
		if e.Kind != content.CommitPublication && e.Kind != content.CommitMaterialization {
			continue
		}
		stop := context.AfterFunc(e.Context, cancel)
		defer stop()
		if len(entries) == 1 {
			prepareCtx = ingestionMemberContext{prepareCtx, e.Context}
			db = database(e.Context, s.Pool)
		}
		if database(e.Context, s.Pool) != db {
			// A member bound to another audited transaction needs its own reads.
			return nil, content.ErrInvalid
		}
	}
	return prepareIngestionMetadata(prepareCtx, db, s.Blobs, org, entries, outcomes)
}

func queueJournalGroupLocks(locks *pgx.Batch, org string, entries []content.IngestionCommit) {
	locks.Queue(lockProjectionRoutingSQL, projectionRoutingLock, journalModeLock)
	keys := make([]string, len(entries))
	var vectorRecords, vectorVersions []string
	for i, entry := range entries {
		keys[i] = entry.RecordID
		if entry.Kind == content.CommitVectors {
			vectorRecords = append(vectorRecords, entry.RecordID)
			vectorVersions = append(vectorVersions, entry.Segmentation.VersionID)
		}
	}
	queueJournalRecordLocks(locks, org, keys)
	if len(vectorVersions) != 0 {
		// Validate that the grouped Record locks protect the actual Versions.
		locks.Queue(`SELECT count(*) FROM unnest($2::text[],$3::text[]) k(record_id,version_id)
 JOIN record_versions v ON (v.organization,v.record_id,v.id)=($1,k.record_id,k.version_id)`, org, vectorRecords, vectorVersions).QueryRow(func(row pgx.Row) error {
			var found int
			if err := row.Scan(&found); err != nil {
				return err
			}
			if found != len(vectorVersions) {
				return ErrGenerationChanged
			}
			return nil
		})
	}
	if len(entries) > 1 {
		queuePublicationGroupGuards(locks, org, entries)
	}
}

// pipelinedPoolTx wraps a *pgxpool.Conn whose BEGIN statement was pipelined in
// the first pgx.Batch exchange alongside the group lock fence.
type pipelinedPoolTx struct {
	conn      *pgxpool.Conn
	closed    bool
	savepoint int
}

type closedTxRow struct{ err error }

func (r closedTxRow) Scan(...any) error { return r.err }

type closedTxBatchResults struct{ err error }

func (r closedTxBatchResults) Exec() (pgconn.CommandTag, error) { return pgconn.CommandTag{}, r.err }
func (r closedTxBatchResults) Query() (pgx.Rows, error)         { return nil, r.err }
func (r closedTxBatchResults) QueryRow() pgx.Row                { return closedTxRow{err: r.err} }
func (r closedTxBatchResults) Close() error                     { return r.err }

func (t *pipelinedPoolTx) release(ctx context.Context) {
	if !t.conn.Conn().IsClosed() && t.conn.Conn().PgConn().TxStatus() != 'I' {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		_, _ = t.conn.Exec(cleanup, "rollback")
	}
	t.conn.Release()
}

func (t *pipelinedPoolTx) Begin(ctx context.Context) (pgx.Tx, error) {
	if t.closed {
		return nil, pgx.ErrTxClosed
	}
	t.savepoint++
	name := fmt.Sprintf("_quivr_sp_%d", t.savepoint)
	if _, err := t.conn.Exec(ctx, "savepoint "+name); err != nil {
		return nil, err
	}
	return &pipelinedSavepointTx{parent: t, name: name}, nil
}

func (t *pipelinedPoolTx) Commit(ctx context.Context) error {
	if t.closed {
		return pgx.ErrTxClosed
	}
	tag, err := t.conn.Exec(ctx, "commit")
	t.closed = true
	if err != nil {
		return err
	}
	if tag.String() != "COMMIT" {
		return pgx.ErrTxCommitRollback
	}
	return nil
}

func (t *pipelinedPoolTx) Rollback(ctx context.Context) error {
	if t.closed {
		return pgx.ErrTxClosed
	}
	t.closed = true
	if t.conn.Conn().IsClosed() || t.conn.Conn().PgConn().TxStatus() == 'I' {
		return nil
	}
	_, err := t.conn.Exec(ctx, "rollback")
	return err
}

func (t *pipelinedPoolTx) CopyFrom(ctx context.Context, tableName pgx.Identifier, columnNames []string, rowSrc pgx.CopyFromSource) (int64, error) {
	if t.closed {
		return 0, pgx.ErrTxClosed
	}
	return t.conn.CopyFrom(ctx, tableName, columnNames, rowSrc)
}

func (t *pipelinedPoolTx) SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults {
	if t.closed {
		return closedTxBatchResults{err: pgx.ErrTxClosed}
	}
	return t.conn.SendBatch(ctx, b)
}

func (t *pipelinedPoolTx) LargeObjects() pgx.LargeObjects {
	return pgx.LargeObjects{}
}

func (t *pipelinedPoolTx) Prepare(ctx context.Context, name, sql string) (*pgconn.StatementDescription, error) {
	if t.closed {
		return nil, pgx.ErrTxClosed
	}
	return t.conn.Conn().Prepare(ctx, name, sql)
}

func (t *pipelinedPoolTx) Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error) {
	if t.closed {
		return pgconn.CommandTag{}, pgx.ErrTxClosed
	}
	return t.conn.Exec(ctx, sql, arguments...)
}

func (t *pipelinedPoolTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if t.closed {
		return nil, pgx.ErrTxClosed
	}
	return t.conn.Query(ctx, sql, args...)
}

func (t *pipelinedPoolTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if t.closed {
		return closedTxRow{err: pgx.ErrTxClosed}
	}
	return t.conn.QueryRow(ctx, sql, args...)
}

func (t *pipelinedPoolTx) Conn() *pgx.Conn {
	return t.conn.Conn()
}

type pipelinedSavepointTx struct {
	parent *pipelinedPoolTx
	name   string
	closed bool
}

func (s *pipelinedSavepointTx) isClosed() bool {
	return s.closed || s.parent == nil || s.parent.closed
}

func (s *pipelinedSavepointTx) Begin(ctx context.Context) (pgx.Tx, error) {
	if s.isClosed() {
		return nil, pgx.ErrTxClosed
	}
	return s.parent.Begin(ctx)
}

func (s *pipelinedSavepointTx) Commit(ctx context.Context) error {
	if s.isClosed() {
		return pgx.ErrTxClosed
	}
	s.closed = true
	_, err := s.parent.conn.Exec(ctx, "release savepoint "+s.name)
	return err
}

func (s *pipelinedSavepointTx) Rollback(ctx context.Context) error {
	if s.isClosed() {
		return pgx.ErrTxClosed
	}
	s.closed = true
	batch := &pgx.Batch{}
	batch.Queue("rollback to savepoint " + s.name)
	batch.Queue("release savepoint " + s.name)
	return s.parent.conn.SendBatch(ctx, batch).Close()
}

func (s *pipelinedSavepointTx) CopyFrom(ctx context.Context, tableName pgx.Identifier, columnNames []string, rowSrc pgx.CopyFromSource) (int64, error) {
	if s.isClosed() {
		return 0, pgx.ErrTxClosed
	}
	return s.parent.CopyFrom(ctx, tableName, columnNames, rowSrc)
}

func (s *pipelinedSavepointTx) SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults {
	if s.isClosed() {
		return closedTxBatchResults{err: pgx.ErrTxClosed}
	}
	return s.parent.SendBatch(ctx, b)
}

func (s *pipelinedSavepointTx) LargeObjects() pgx.LargeObjects {
	return s.parent.LargeObjects()
}

func (s *pipelinedSavepointTx) Prepare(ctx context.Context, name, sql string) (*pgconn.StatementDescription, error) {
	if s.isClosed() {
		return nil, pgx.ErrTxClosed
	}
	return s.parent.Prepare(ctx, name, sql)
}

func (s *pipelinedSavepointTx) Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error) {
	if s.isClosed() {
		return pgconn.CommandTag{}, pgx.ErrTxClosed
	}
	return s.parent.Exec(ctx, sql, arguments...)
}

func (s *pipelinedSavepointTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if s.isClosed() {
		return nil, pgx.ErrTxClosed
	}
	return s.parent.Query(ctx, sql, args...)
}

func (s *pipelinedSavepointTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if s.isClosed() {
		return closedTxRow{err: pgx.ErrTxClosed}
	}
	return s.parent.QueryRow(ctx, sql, args...)
}

func (s *pipelinedSavepointTx) Conn() *pgx.Conn {
	return s.parent.Conn()
}

func commitJournalGroup(ctx context.Context, pool *pgxpool.Pool, org string, preparations []journalPreparation, metadata []versionMetadataWrite, entries []content.IngestionCommit) error {
	memberError := func() error {
		for _, entry := range entries {
			if err := entry.Context.Err(); err != nil {
				return err
			}
		}
		return nil
	}
	return retryJournalWrite(ctx, "ingestion group", func(ctx context.Context) error {
		if err := memberError(); err != nil {
			return err
		}
		var tx pgx.Tx
		locks := &pgx.Batch{}
		db := database(ctx, pool)
		if p, ok := db.(*pgxpool.Pool); ok {
			conn, err := p.Acquire(ctx)
			if err != nil {
				return err
			}
			ptx := &pipelinedPoolTx{conn: conn}
			defer ptx.release(ctx)
			locks.Queue("begin")
			tx = ptx
		} else {
			var err error
			tx, err = db.Begin(ctx)
			if err != nil {
				return err
			}
			defer tx.Rollback(context.WithoutCancel(ctx))
		}
		queueJournalGroupLocks(locks, org, entries)
		if err := tx.SendBatch(ctx, locks).Close(); err != nil {
			return err
		}
		return runJournalGroupInTx(ctx, tx, org, preparations, metadata, entries, memberError)
	})
}

func runJournalGroupInTx(ctx context.Context, tx pgx.Tx, org string, preparations []journalPreparation, metadata []versionMetadataWrite, entries []content.IngestionCommit, memberError func() error) error {
	group := &journalGroup{
		organization:       org,
		records:            map[string]bool{},
		entries:            entries,
		preparedVectors:    map[string]bool{},
		segmented:          map[string]bool{},
		modalitySummarized: map[string]bool{},
	}
	ctx = context.WithValue(ctx, journalGroupKey{}, group)
	bulk, preReads, afterPreReads, err := group.prepareBulk(ctx, tx, metadata)
	if err != nil {
		return err
	}
	finishes := make([]journalFinish, 0, len(preparations))
	if !bulk {
		for _, prepare := range preparations {
			finish, err := prepare(ctx, tx)
			if err != nil {
				return err
			}
			if finish != nil {
				finishes = append(finishes, finish)
			}
		}
		if len(finishes) == 0 {
			return nil
		}
	}
	if err = memberError(); err != nil {
		return err
	}
	pipelined, err := group.pipeline(ctx, tx, preReads, afterPreReads)
	if err != nil {
		return err
	}
	group.locked = true
	if !pipelined {
		if bulk {
			// Roll back all speculative writes before the single-member path
			// handles exceptional routing, evaluation, or receipt states.
			return ErrGenerationChanged
		}
		for _, finish := range group.beforeFinishes {
			if err = finish(); err != nil {
				return err
			}
		}
		for _, finish := range finishes {
			if err = finish(); err != nil {
				return err
			}
		}
		if err = group.append(ctx, tx); err != nil {
			return err
		}
	}
	// AfterFunc links cancellation during I/O, but its callback may lag.
	// Recheck members synchronously at the durable commit boundary.
	if err = memberError(); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Allocate stable positions and observe final canonical state once per
// Record. Every event retains its member's trace.
func (group *journalGroup) append(ctx context.Context, tx pgx.Tx) error {
	writes := &pgx.Batch{}
	group.queueAppend(writes)
	return tx.SendBatch(ctx, writes).Close()
}

func (group *journalGroup) queueAppend(writes *pgx.Batch) {
	if n := len(group.events); n > 0 {
		ids := make([]string, n)
		corpora := make([]string, n)
		kinds := make([]string, n)
		resources := make([]string, n)
		records := make([]string, n)
		versions := make([]string, n)
		traces := make([]string, n)
		for i, e := range group.events {
			ids[i] = eventID(e.eventInput)
			corpora[i] = e.CorpusID
			kinds[i] = e.Kind
			resources[i] = e.Resource
			records[i] = e.ResourceID
			versions[i] = e.VersionID
			traces[i] = e.trace
		}
		writes.Queue(`WITH inputs AS MATERIALIZED (
 SELECT * FROM unnest($3::text[],$4::text[],$5::text[],$6::text[],$7::text[],$8::text[],$9::text[])
 WITH ORDINALITY e(id,corpus,kind,resource,record,version,trace,n) ORDER BY e.n),
 `+batchPositionsSQL("$2")+`
 INSERT INTO change_events(organization,sequence,event_id,corpus_id,event_type,resource_type,resource_id,record_version_id,trace_context,writer_xid)
 SELECT $1,CASE WHEN p.parallel THEN nextval('change_event_positions') ELSE p.base+e.n END,
 e.id,e.corpus,e.kind,e.resource,e.record,NULLIF(e.version,''),e.trace,p.xid
 FROM inputs e CROSS JOIN positions p ORDER BY e.n`, group.organization, n, ids, corpora, kinds, resources, records, versions, traces)
	}
	if nr := len(group.records); nr > 0 {
		records := make([]string, 0, nr)
		for record := range group.records {
			records = append(records, record)
		}
		slices.Sort(records)
		orgs := make([]string, nr)
		for i := range orgs {
			orgs[i] = group.organization
		}
		queueRecordObservations(writes, orgs, records)
	}
}
