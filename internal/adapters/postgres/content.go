package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// MaterializationStore persists receipt work and canonical publication.
type MaterializationStore struct {
	Pool  *pgxpool.Pool
	Blobs content.Blobs
}

func lockJournal(ctx context.Context, tx pgx.Tx, org string) error {
	// Keep the routing-before-journal lock order, sending its statements in
	// one round trip. This avoids extending every writer's critical section
	// with network waits and does not create no-op journal row versions.
	return tx.SendBatch(ctx, journalBatch(org)).Close()
}

func journalBatch(org string) *pgx.Batch {
	batch := routingLockBatch()
	queueJournalHead(batch, org)
	return batch
}

func queueJournalHead(batch *pgx.Batch, org string) {
	batch.Queue(`INSERT INTO organization_journals(organization) SELECT $1 WHERE NOT `+parallelJournalSQL+` ON CONFLICT DO NOTHING`, org)
	batch.Queue(`SELECT last_sequence FROM organization_journals WHERE organization=$1 AND NOT `+parallelJournalSQL+` FOR UPDATE`, org)
}

func (group *journalGroup) holdsJournal(org string) bool {
	return group.locked && group.organization == org
}

// readJournal sends the fence and its first guarded read together. They are
// separate statements: the read gets a fresh snapshot after the lock has been
// acquired, including the preceding writer's commit under READ COMMITTED.
func readJournal(ctx context.Context, tx pgx.Tx, org, query string, args []any, destinations ...any) error {
	if group := journalGroupOf(ctx); group != nil {
		if !group.holdsJournal(org) {
			return content.ErrInvalid
		}
		return tx.QueryRow(ctx, query, args...).Scan(destinations...)
	}
	return readAfterLocks(ctx, tx, journalBatch(org), query, args, destinations...)
}

// Keep the guarded SELECT separate so it observes the commits of writers
// that held the preceding locks, even in a single network exchange.
func readAfterLocks(ctx context.Context, tx pgx.Tx, batch *pgx.Batch, query string, args []any, destinations ...any) error {
	batch.Queue(query, args...)
	results := tx.SendBatch(ctx, batch)
	defer results.Close()
	for range batch.Len() - 1 {
		if _, err := results.Exec(); err != nil {
			return err
		}
	}
	if err := results.QueryRow().Scan(destinations...); err != nil {
		return err
	}
	return results.Close()
}

// eventInput is one public journal fact. VersionID is internal: it names the
// Record Version a monitoring trigger event concerns and is never exposed.
type eventInput struct{ Organization, CorpusID, Kind, Resource, ResourceID, MutationID, VersionID string }

// eventID is the stable public identity of an event.
func eventID(event eventInput) string {
	identity := event.MutationID
	if identity == "" {
		identity = event.ResourceID
	}
	return content.StableID("event", event.Organization, event.Kind, event.Resource, identity)
}

func appendEvent(ctx context.Context, tx pgx.Tx, event eventInput) error {
	_, err := appendEventAt(ctx, tx, event)
	return err
}

// appendEventAt appends one event and returns its journal position. Callers
// hold the scoped canonical fence; parallel positions become visible only
// through the publisher's complete prefix.
const appendEventSQL = `WITH mode AS MATERIALIZED (SELECT ` + parallelJournalSQL + ` AS parallel),
 writer AS MATERIALIZED (SELECT pg_current_xact_id() AS xid FROM mode WHERE parallel),
 legacy AS (UPDATE organization_journals SET last_sequence=last_sequence+1
 WHERE organization=$1 AND NOT (SELECT parallel FROM mode) RETURNING last_sequence),
 position AS (
 SELECT last_sequence AS sequence,NULL::xid8 AS xid FROM legacy
 UNION ALL SELECT nextval('change_event_positions'),xid FROM writer
 ) INSERT INTO change_events(organization,sequence,event_id,corpus_id,event_type,resource_type,resource_id,record_version_id,trace_context,writer_xid)
 SELECT $1,sequence,$2,$3,$4,$5,$6,NULLIF($7,''),$8,xid FROM position RETURNING sequence`

func eventArguments(ctx context.Context, event eventInput) []any {
	return []any{event.Organization, eventID(event), event.CorpusID, event.Kind, event.Resource, event.ResourceID, event.VersionID, telemetry.Encode(ctx)}
}

// Outside a journal group, the append and its Record's queue observation
// travel in one round trip: the caller holds the journal lock until commit.
// Inside a group, the append runs directly and the Record joins the group's
// single observation before commit.
func appendEventAt(ctx context.Context, tx pgx.Tx, event eventInput) (int64, error) {
	var sequence int64
	if journalGroupOf(ctx) != nil {
		err := tx.QueryRow(ctx, appendEventSQL, eventArguments(ctx, event)...).Scan(&sequence)
		if err == nil && event.Resource == "record" {
			err = observeQueueRecords(ctx, tx, []string{event.Organization}, []string{event.ResourceID})
		}
		return sequence, err
	}
	batch := &pgx.Batch{}
	queueEvent(ctx, batch, event)
	results := tx.SendBatch(ctx, batch)
	defer results.Close()
	if err := results.QueryRow().Scan(&sequence); err != nil {
		return 0, err
	}
	for range batch.Len() - 1 {
		if _, err := results.Exec(); err != nil {
			return 0, err
		}
	}
	return sequence, results.Close()
}

func (group *journalGroup) addEvent(event eventInput, trace string) {
	group.events = append(group.events, journalEvent{event, trace})
	if event.Resource == "record" {
		group.records[event.ResourceID] = true
	}
}

// queueEvent appends one event and observes its Record. A trailing observation
// of the same Record moves after the next append, which changes no canonical
// state it reads.
func queueEvent(ctx context.Context, batch *pgx.Batch, event eventInput) {
	if group := journalGroupOf(ctx); group != nil {
		group.addEvent(event, telemetry.Encode(ctx))
		return
	}
	if event.Resource == "record" && trailingObservation(batch.QueuedQueries, event.Organization, event.ResourceID) {
		batch.QueuedQueries = batch.QueuedQueries[:len(batch.QueuedQueries)-len(recordObservationSQL)]
	}
	batch.Queue(appendEventSQL, eventArguments(ctx, event)...)
	if event.Resource == "record" {
		queueRecordObservations(batch, []string{event.Organization}, []string{event.ResourceID})
	}
}

// trailingObservation reports whether queued ends with the observation of one Record.
func trailingObservation(queued []*pgx.QueuedQuery, org, record string) bool {
	if len(queued) < len(recordObservationSQL) {
		return false
	}
	for i, q := range queued[len(queued)-len(recordObservationSQL):] {
		if q.SQL != recordObservationSQL[i] || len(q.Arguments) != 2 {
			return false
		}
		orgs, okOrg := q.Arguments[0].([]string)
		records, okRecord := q.Arguments[1].([]string)
		if !okOrg || !okRecord || len(orgs) != 1 || len(records) != 1 || orgs[0] != org || records[0] != record {
			return false
		}
	}
	return true
}

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return corpus.ErrNotFound
	}
	return err
}

func (s MaterializationStore) Work(ctx context.Context, org, id string) (content.Work, bool, error) {
	w, done, _, err := s.work(ctx, org, id, false)
	return w, done, err
}

// PublicationWork joins supersession only when both reads use this database.
// The canonical publication transaction still verifies the reservation.
func (s MaterializationStore) PublicationWork(ctx context.Context, org, id string, supersession content.Supersession) (w content.Work, done, obsolete, handled bool, err error) {
	store, ok := supersession.(NormalizationStore)
	if !ok || store.Pool != s.Pool {
		return w, false, false, false, nil
	}
	w, done, obsolete, err = s.work(ctx, org, id, true)
	return w, done, obsolete, true, err
}

func (s MaterializationStore) work(ctx context.Context, org, id string, checkSupersession bool) (content.Work, bool, bool, error) {
	w := content.Work{Organization: org, ReceiptID: id}
	var command []byte
	var state string
	var obsolete bool
	// Use the receipt that reserved the Version, as the canonical Version and
	// Record reads do. Another receipt can reference the same accepted slot.
	const fields = `SELECT rc.record_id,a.command,rc.state,rc.slot,rc.digest,a.version_id,
 a.acceptance_order,a.source_position,coalesce(a.predecessor_id,''),a.source_media_type,
 CASE WHEN rc.acceptance_order=a.acceptance_order THEN rc.accepted_at ELSE (
  SELECT accepted_at FROM ingestion_receipts original
  WHERE (original.organization,original.record_id,original.acceptance_order)=(a.organization,a.record_id,a.acceptance_order)
 ) END`
	const accepted = ` FROM ingestion_receipts rc
 JOIN accepted_revisions a ON (a.organization,a.record_id,a.slot)=(rc.organization,rc.record_id,rc.slot)`
	const receipt = ` WHERE rc.organization=$1 AND rc.id=$2`
	query := fields + accepted + receipt
	dest := []any{&w.RecordID, &command, &state, &w.Slot, &w.Digest,
		&w.VersionID, &w.Order, &w.Position, &w.PredecessorID, &w.Command.SourceMediaType, &w.AcceptedAt}
	if checkSupersession {
		query = fields + `, r.id IS NULL OR ` + recordGoneSQL + ` OR coalesce(nullif(r.desired_version_id,'')<>a.version_id,false)` +
			accepted + ` LEFT JOIN records r ON (r.organization,r.id)=(a.organization,a.record_id)` + receipt
		dest = append(dest, &obsolete)
	}
	if err := s.Pool.QueryRow(ctx, query, org, id).Scan(dest...); err != nil {
		return w, false, false, err
	}
	err := json.Unmarshal(command, &w.Command)
	return w, state == "resolved", obsolete, err
}

func (s MaterializationStore) Progress(ctx context.Context, org, id, state, code string) error {
	_, err := s.Pool.Exec(ctx, "UPDATE ingestion_receipts SET processing=$3,error_code=$4 WHERE organization=$1 AND id=$2 AND state='pending'", org, id, state, code)
	return err
}
func (s MaterializationStore) Publish(ctx context.Context, w content.Work, publication content.Publication) error {
	if publication.Quarantine == nil {
		if handled, err := content.EnqueueIngestion(ctx, content.IngestionCommit{Kind: content.CommitMaterialization, Organization: w.Organization, RecordID: w.RecordID, Publication: content.PublicationCommit{Work: w, Publication: publication}}); handled {
			return err
		}
	}
	err := retryJournalWrite(ctx, "Publish", func(ctx context.Context) error {
		return s.publishAttempt(ctx, w, publication)
	})
	return err
}

// Prepare the immutable objects before taking publication locks. An already
// resolved receipt or existing Version never requires a metadata object read.
func (s MaterializationStore) publicationMetadata(ctx context.Context, w content.Work) (versionMetadataWrite, error) {
	db := database(ctx, s.Pool)
	return prepareVersionMetadata(ctx, db, s.Blobs, w, nil, func() (bool, error) {
		var enabled bool
		err := db.QueryRow(ctx, `SELECT `+versionMetadataEnabledSQL+` AND `+publicationMetadataEligibleSQL+`
 FROM (VALUES ($2::text,$3::text,$4::text,$5::text,$6::text)) m(receipt_id,version_id,record_id,slot,digest)`,
			w.Organization, w.ReceiptID, w.VersionID, w.RecordID, w.Slot, w.Digest).Scan(&enabled)
		return enabled, err
	})
}

// $1 is the Organization and m is the candidate publication.
const publicationMetadataEligibleSQL = `EXISTS(SELECT 1 FROM ingestion_receipts WHERE organization=$1 AND id=m.receipt_id AND state='pending')
 AND NOT EXISTS(SELECT 1 FROM record_versions WHERE organization=$1 AND id=m.version_id)
 AND EXISTS(SELECT 1 FROM accepted_revisions WHERE organization=$1 AND record_id=m.record_id AND slot=m.slot AND digest=m.digest)
 AND EXISTS(SELECT 1 FROM records WHERE organization=$1 AND id=m.record_id AND NOT withdrawn)`

func (s MaterializationStore) publishAttempt(ctx context.Context, w content.Work, publication content.Publication) error {
	metadata, err := s.publicationMetadata(ctx, w)
	if err != nil {
		return err
	}
	tx, err := database(ctx, s.Pool).Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	finish, err := preparePublication(ctx, tx, w, publication, metadata)
	if err != nil {
		return err
	}
	if finish == nil {
		return nil
	}
	if err = finish(); err != nil {
		if errors.Is(err, errJournalReplay) {
			return nil
		}
		return err
	}
	return tx.Commit(ctx)
}

func preparePublication(ctx context.Context, tx pgx.Tx, w content.Work, publication content.Publication, metadata versionMetadataWrite) (journalFinish, error) {
	var err error

	var state string
	var reserved *string
	var withdrawn, exists, created bool
	guard := `SELECT rc.state,
 (SELECT a.digest FROM accepted_revisions a WHERE a.organization=$1 AND a.record_id=$3 AND a.slot=$4),
 coalesce((SELECT r.withdrawn FROM records r WHERE r.organization=$1 AND r.id=$3),false),
 EXISTS(SELECT 1 FROM record_versions WHERE organization=$1 AND id=$5)
 FROM ingestion_receipts rc WHERE rc.organization=$1 AND rc.id=$2`
	args := []any{w.Organization, w.ReceiptID, w.RecordID, w.Slot, w.VersionID}
	read := func(fence bool) error {
		if fence {
			err := readJournal(ctx, tx, w.Organization, guard+" FOR UPDATE OF rc", args, &state, &reserved, &withdrawn, &exists)
			if err == nil && created {
				exists = false
			}
			return err
		}
		return tx.QueryRow(ctx, guard, args...).Scan(&state, &reserved, &withdrawn, &exists)
	}
	if journalGroupOf(ctx) == nil {
		if err = lockProjectionRouting(ctx, tx); err != nil {
			return nil, err
		}
		if err = lockJournalRecord(ctx, tx, w.Organization, w.RecordID); err != nil {
			return nil, err
		}
	}
	if err = read(false); err != nil {
		return nil, err
	}
	// Resolved receipts are immutable. A committed replay needs no writes or
	// journal acquisition, and must not validate another publication's blobs.
	if state == "resolved" {
		return nil, nil
	}
	if journalGroupOf(ctx) != nil && (reserved == nil || *reserved != w.Digest || withdrawn || exists) {
		return nil, ErrGenerationChanged
	}
	var stage pgx.Tx
	if reserved != nil && *reserved == w.Digest && !withdrawn && !exists {
		stage, err = prepareJournal(ctx, tx, func(stage pgx.Tx) error {
			var err error
			created, err = insertPublicationVersion(ctx, stage, w, publication, metadata)
			return err
		})
		if err != nil {
			return nil, err
		}
		if journalGroupOf(ctx) != nil && !created {
			return nil, ErrGenerationChanged
		}
	}
	return func() error {

		if err = read(true); err != nil {
			return err
		}
		if state == "resolved" {
			return errJournalReplay
		}
		// Discard prepared blobs on a duplicate or source conflict. Rolling back
		// releases the fence, so the guarded read must acquire a fresh one.
		if stage != nil && reserved != nil && (*reserved != w.Digest || withdrawn || exists) {
			if journalGroupOf(ctx) != nil {
				return ErrGenerationChanged
			}
			if err = stage.Rollback(ctx); err != nil {
				return err
			}
			created = false
			if err = read(true); err != nil {
				return err
			}
			if state == "resolved" {
				return nil
			}
			stage = nil
		}
		if reserved == nil {
			return pgx.ErrNoRows
		}
		writes := &pgx.Batch{}
		outcome := "created"
		versionID := w.VersionID
		code := ""
		processing := "idle"
		if *reserved != w.Digest || withdrawn {
			outcome = "conflict"
			versionID = ""
			code = "source_revision_conflict"
			processing = "blocked"
		} else {
			if exists {
				outcome = "duplicate"
			} else {
				if stage == nil {
					return ErrGenerationChanged
				}
				queueEvent(ctx, writes, eventInput{Organization: w.Organization, CorpusID: w.Command.Source.CorpusID, Kind: "record.materialized", Resource: "record", ResourceID: w.RecordID, MutationID: w.VersionID})
				if q := publication.Quarantine; q != nil {
					queueEvent(ctx, writes, eventInput{Organization: w.Organization, CorpusID: w.Command.Source.CorpusID, Kind: "record.quarantined", Resource: "record", ResourceID: w.RecordID, MutationID: content.StableID("quarantine", w.VersionID, q.Code)})
				}

			}
		}
		writes.Queue("UPDATE ingestion_receipts SET state='resolved',outcome=$3,version_id=nullif($4,''),processing=$5,error_code=$6 WHERE organization=$1 AND id=$2", w.Organization, w.ReceiptID, outcome, versionID, processing, code)
		queueEvent(ctx, writes, eventInput{Organization: w.Organization, CorpusID: w.Command.Source.CorpusID, Kind: "receipt.resolved", Resource: "receipt", ResourceID: w.ReceiptID})
		observeRecordInBatch(ctx, writes, w.Organization, w.RecordID)
		if err = tx.SendBatch(ctx, writes).Close(); err != nil {
			return err
		}
		if versionID != "" {
			serves, err := pinnedOwnerServes(ctx, tx, w.Organization, versionID)
			if err != nil {
				return err
			}
			if !serves {
				if err = queueServingProjection(ctx, tx, w.Organization, versionID); err != nil {
					return err
				}
			}
		}
		return nil
	}, nil
}
