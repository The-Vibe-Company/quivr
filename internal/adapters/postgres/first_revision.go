package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
	"github.com/jackc/pgx/v5"
)

// firstRevision carries the same canonical values for single and batched writes.
type firstRevision struct {
	RecordID    string   `json:"record_id"`
	ReceiptID   string   `json:"receipt_id"`
	CorpusID    string   `json:"corpus_id"`
	Namespace   string   `json:"namespace"`
	RecordKey   string   `json:"record_key"`
	Position    string   `json:"position"`
	VersionID   string   `json:"version_id"`
	Slot        string   `json:"slot"`
	Digest      string   `json:"digest"`
	Title       string   `json:"title"`
	MediaType   string   `json:"media_type"`
	Key         string   `json:"request_key"`
	RequestHash []byte   `json:"request_hash"`
	ConnectorID string   `json:"connector_id"`
	ACL         []string `json:"acl"`

	canonical []byte // Passed separately in binary format.
}

func makeFirstRevision(org string, c content.Command, canonical []byte, requestDigest [32]byte, recordID, receiptID, slot, digest string) firstRevision {
	return firstRevision{
		RecordID: recordID, ReceiptID: receiptID, CorpusID: c.Source.CorpusID,
		Namespace: c.Source.Namespace, RecordKey: c.Source.RecordKey, Position: c.Position,
		VersionID: content.StableID("version", org, recordID, slot), Slot: slot, Digest: digest,
		canonical: canonical, Title: content.Title(c), MediaType: c.SourceMediaType, Key: c.Key,
		RequestHash: requestDigest[:],
		ConnectorID: c.ConnectorInstanceID, ACL: c.ACL,
	}
}

// AcceptFirstRevisions tries one transaction for independent first revisions.
// On a clean miss the speculative transaction is rolled back. Entries that
// passed the first incomplete step can be retried in smaller batches.
func (s SubmissionStore) AcceptFirstRevisions(ctx context.Context, scope corpus.Scope, commands []content.Command, entryWait time.Duration) (content.FirstRevisionBatch, error) {
	if len(commands) < 2 || len(commands) > content.MaxTrustedAcceptBatch {
		return content.FirstRevisionBatch{}, nil
	}
	if _, enforced := visibility.Principals(ctx); enforced || database(ctx, s.Pool) != s.Pool {
		return content.FirstRevisionBatch{}, nil
	}
	org := scope.Organization
	revisions := make([]firstRevision, 0, len(commands))
	receipts := make([]content.Receipt, 0, len(commands))
	records := make(map[string]bool, len(commands))
	receiptIndex := make(map[string]int, len(commands))
	for i, c := range commands {
		recordID := content.StableID("record", org, c.Source.CorpusID, c.Source.Namespace, c.Source.RecordKey)
		receiptID := content.StableID("receipt", org, "ingestion", c.Key)
		if _, repeated := receiptIndex[receiptID]; repeated || records[recordID] || !scope.Contains(c.Source.CorpusID) {
			return content.FirstRevisionBatch{}, nil
		}
		records[recordID], receiptIndex[receiptID] = true, i
		canonical, err := json.Marshal(c)
		if err != nil {
			return content.FirstRevisionBatch{}, err
		}
		digest := content.Digest(c)
		slot := "digest:" + digest
		if c.Revision != "" {
			slot = "revision:" + c.Revision
		}
		revisions = append(revisions, makeFirstRevision(org, c, canonical, sha256.Sum256(canonical), recordID, receiptID, slot, digest))
		receipts = append(receipts, pendingReceipt(receiptID, recordID, c.Source, true))
	}
	var options pgx.TxOptions
	if entryWait > 0 {
		// Cold pgx connections can take table locks while parsing a batch,
		// before any queued statement runs. Set the limit in BEGIN itself.
		// Leave stricter session settings intact and restore them on exit.
		options.BeginQuery = fmt.Sprintf(`BEGIN;
 WITH saved AS MATERIALIZED (
  SELECT set_config('quivr.first_lock_timeout',current_setting('lock_timeout'),true) AS original
 )
 SELECT set_config('lock_timeout','%[1]dms',true) FROM saved
 WHERE original::interval NOT BETWEEN interval '1 ms' AND interval '%[1]d ms'`,
			max(int64(1), entryWait.Milliseconds()))
	}
	var created bool
	var candidates []string
	err := retryJournalWriteWithLimit(ctx, "AcceptFirstRevisions", acceptJournalRetryMaxAttempts, func(ctx context.Context) error {
		tx, err := s.Pool.BeginTx(ctx, options)
		if err != nil {
			return err
		}
		defer rollbackTx(ctx, tx)
		created, candidates, err = s.acceptFirstRevisions(ctx, tx, org, revisions, entryWait)
		if err != nil || !created {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return tx.Commit(ctx)
	})
	if err != nil {
		return content.FirstRevisionBatch{}, err
	}
	if created {
		return content.FirstRevisionBatch{Receipts: receipts}, nil
	}
	var retry []bool
	if len(candidates) > 0 {
		retry = make([]bool, len(revisions))
		for _, id := range candidates {
			if i, ok := receiptIndex[id]; ok {
				retry[i] = true
			}
		}
	}
	return content.FirstRevisionBatch{Candidates: retry}, nil
}

// acceptFirstRevisions writes reservations, receipts, dispatch intents, journal
// facts and queue observations together. The journal fence follows canonical
// writes. The caller must roll back when any entry failed to create a receipt.
// Only a partial write returns the IDs, avoiding a second lookup to partition
// the group without transferring the IDs on the ordinary success path.
func (s SubmissionStore) acceptFirstRevisions(ctx context.Context, tx pgx.Tx, org string, revisions []firstRevision, entryWait time.Duration) (bool, []string, error) {
	traceContext := telemetry.Encode(ctx)
	batch := &pgx.Batch{}
	batch.Queue(`WITH mode AS MATERIALIZED (SELECT pg_advisory_xact_lock_shared($2))
 SELECT pg_advisory_xact_lock_shared($1) FROM mode`, projectionRoutingLock, journalModeLock)
	orgs, records, keys := make([]string, 0, len(revisions)), make([]string, 0, len(revisions)), make([]string, 0, len(revisions))
	commands := make([][]byte, len(revisions))
	for index, entry := range revisions {
		commands[index] = entry.canonical
		orgs, records, keys = append(orgs, org), append(records, entry.RecordID), append(keys, entry.Key)
	}
	queueFirstRevisionClaims(batch, org, "ingestion", keys)
	queueFirstRevisionClaims(batch, org, "record", records)
	var created int
	var candidates []string
	batch.Queue(firstRevisionBatchSQL, org, revisions, workqueue.Class(ctx), traceContext,
		len(revisions), commands, s.executionOmissions(), s.RetainImportAuditDetail).QueryRow(func(row pgx.Row) error {
		return row.Scan(&created, &candidates)
	})
	if entryWait > 0 {
		// A partial public reservation must roll back. Return its candidates
		// without waiting for the journal or updating queue counters.
		if err := tx.SendBatch(ctx, batch).Close(); err != nil {
			return false, nil, err
		}
		if created != len(revisions) {
			return false, candidates, nil
		}
		batch = &pgx.Batch{}
	}
	queueSharedLockTimeout(batch, entryWait)
	queueJournalHead(batch, org)
	queueEntryLockTimeout(batch, entryWait)
	queueFirstRevisionEvents(batch, org, revisions, traceContext)

	queueRecordStatements(batch, producerCanonicalSQL, orgs, records)
	queueSharedLockTimeout(batch, entryWait)
	queueRecordStatements(batch, queueBacklogLocksSQL, orgs, records)
	queueEntryLockTimeout(batch, entryWait)
	queueRecordStatements(batch, producerAggregateSQL, orgs, records)
	err := tx.SendBatch(ctx, batch).Close()
	return created == len(revisions), candidates, err
}

func queueFirstRevisionEvents(batch *pgx.Batch, org string, revisions []firstRevision, traceContext string) {
	receiptIDs, eventIDs := make([]string, 0, 2*len(revisions)), make([]string, 0, 2*len(revisions))
	corpora, kinds := make([]string, 0, 2*len(revisions)), make([]string, 0, 2*len(revisions))
	resources, resourceIDs := make([]string, 0, 2*len(revisions)), make([]string, 0, 2*len(revisions))
	for _, entry := range revisions {
		for _, event := range []eventInput{
			{Organization: org, CorpusID: entry.CorpusID, Kind: "receipt.pending", Resource: "receipt", ResourceID: entry.ReceiptID},
			{Organization: org, CorpusID: entry.CorpusID, Kind: "record.accepted", Resource: "record", ResourceID: entry.RecordID, MutationID: entry.ReceiptID},
		} {
			receiptIDs, eventIDs = append(receiptIDs, entry.ReceiptID), append(eventIDs, eventID(event))
			corpora, kinds = append(corpora, event.CorpusID), append(kinds, event.Kind)
			resources, resourceIDs = append(resources, event.Resource), append(resourceIDs, event.ResourceID)
		}
	}
	// Both journal guards are point lookups. Keep the event check correlated
	// too, or a fresh database can scan the journal on every append.
	batch.Queue(`WITH inputs AS MATERIALIZED (
 SELECT e.*,row_number() OVER (ORDER BY e.n) AS ordinal
 FROM unnest($2::text[],$3::text[],$4::text[],$5::text[],$6::text[],$7::text[])
 WITH ORDINALITY e(receipt_id,id,corpus_id,kind,resource,resource_id,n)
 WHERE (SELECT (organization,id)=($1,e.receipt_id) FROM ingestion_receipts
  WHERE (organization,id)>=($1,e.receipt_id) ORDER BY organization,id LIMIT 1)
 AND NOT EXISTS(SELECT FROM change_events WHERE event_id=e.id OFFSET 0)
), `+batchPositionsSQL("(SELECT count(*) FROM inputs)")+`
 INSERT INTO change_events(organization,sequence,event_id,corpus_id,event_type,resource_type,resource_id,record_version_id,trace_context,writer_xid)
 SELECT $1,CASE WHEN p.parallel THEN nextval('change_event_positions') ELSE p.base+e.ordinal END,
 e.id,e.corpus_id,e.kind,e.resource,e.resource_id,NULL::text,$8,p.xid
 FROM inputs e CROSS JOIN positions p ORDER BY e.ordinal`, org, receiptIDs, eventIDs, corpora, kinds, resources, resourceIDs, traceContext)
}

// All members acquire the same journal head and queue stripes. Giving up
// our place here queues every fallback separately behind the same writers.
// Restore the shorter entry limit before each individual write.
func queueSharedLockTimeout(batch *pgx.Batch, entryWait time.Duration) {
	if entryWait <= 0 {
		return
	}
	batch.Queue(`SELECT set_config('lock_timeout',
 CASE WHEN original::interval BETWEEN interval '1 ms' AND interval '2 seconds'
      THEN original ELSE '2s' END,true)
 FROM (SELECT current_setting('quivr.first_lock_timeout') AS original) saved
 WHERE NOT ` + parallelJournalSQL)
}

func queueEntryLockTimeout(batch *pgx.Batch, entryWait time.Duration) {
	if entryWait <= 0 {
		return
	}
	batch.Queue(`SELECT set_config('lock_timeout',$1,true)
 WHERE current_setting('lock_timeout')::interval > $1::text::interval`,
		fmt.Sprintf("%dms", max(int64(1), entryWait.Milliseconds())))
}

func queueFirstRevisionClaims(batch *pgx.Batch, org, family string, keys []string) {
	batch.Queue(`INSERT INTO journal_request_claims(organization,family,request_key)
 SELECT $1,$2,k FROM unnest($3::text[]) k WHERE `+parallelJournalSQL+`
 ORDER BY k ON CONFLICT(organization,family,request_key) DO NOTHING`, org, family, keys)
	batch.Queue(`SELECT request_key FROM journal_request_claims
 WHERE organization=$1 AND family=$2 AND request_key=ANY($3::text[]) AND `+parallelJournalSQL+`
 ORDER BY request_key FOR UPDATE`, org, family, keys)
}

// firstRevisionBatchSQL returns the number of receipts and, only on a
// miss, the IDs that can be retried in smaller batches. If the inputs
// or reservations fall short of the batch size ($5), skip detail writes.
//
// A replay or missing Corpus filters inputs. Only in that case do we
// look up existing Records to distinguish new writes from corrections.
// Otherwise the reservation itself detects corrections and races. A late
// conflict after reservation narrows the retry to actual receipts.
//
// Seek the complete index key, then check equality. Before ANALYZE the
// planner can otherwise scan every key in the Organization for each input.
// Both the next key and no row at all count as misses.
//
// Ordinality pairs the sorted metadata with binary commands ($6). The
// bytes travel once even when both receipt and revision keep full detail.
const firstRevisionBatchSQL = `WITH inputs AS MATERIALIZED (
 SELECT * FROM ROWS FROM (jsonb_to_recordset($2::jsonb) AS (
 record_id text,receipt_id text,corpus_id text,namespace text,record_key text,position text,version_id text,
 slot text,digest text,title text,media_type text,request_key text,request_hash text,
 connector_id text,acl text[])) WITH ORDINALITY AS i
 WHERE EXISTS(SELECT FROM corpora WHERE organization=$1 AND id=i.corpus_id)
 AND (SELECT (organization,route_family,request_key)=($1,'ingestion',i.request_key)
  FROM ingestion_receipts WHERE (organization,route_family,request_key)>=($1,'ingestion',i.request_key)
  ORDER BY organization,route_family,request_key LIMIT 1) IS NOT TRUE
), reserved AS (
 INSERT INTO records(organization,id,corpus_id,namespace,record_key,acceptance_order,desired_order,desired_position,desired_version_id,record_acl)
 SELECT $1,i.record_id,i.corpus_id,i.namespace,i.record_key,1,1,i.position,i.version_id,i.acl
 FROM inputs i
 WHERE (SELECT count(*) FROM inputs)=$5
 ORDER BY i.record_id COLLATE "C"
 ON CONFLICT DO NOTHING RETURNING id,organization,corpus_id,namespace,record_acl
), record AS (
 SELECT * FROM reserved WHERE (SELECT count(*) FROM reserved)=$5
)` + recordVisibilityAdmissionSQL + `, revision AS (
 INSERT INTO accepted_revisions(organization,record_id,slot,digest,version_id,acceptance_order,source_position,command,accepted_at,title,source_media_type,connector_instance_id)
 SELECT $1,r.id,i.slot,i.digest,i.version_id,1,i.position,
 convert_from(($6::bytea[])[i.ordinality],'UTF8')::jsonb - $7::text[],
 now(),nullif(i.title,''),coalesce(nullif(i.media_type,''),'text/plain'),coalesce(nullif(i.connector_id,''),'unknown')
 FROM record r JOIN inputs i ON i.record_id=r.id RETURNING record_id
), receipt AS (
 INSERT INTO ingestion_receipts(organization,id,request_key,canonical_request,command,corpus_id,record_id,acceptance_order,slot,digest,work_queue,request_digest)
 SELECT $1,i.receipt_id,i.request_key,
 CASE WHEN $8::boolean THEN ($6::bytea[])[i.ordinality] ELSE ''::bytea END,
 CASE WHEN $8::boolean THEN convert_from(($6::bytea[])[i.ordinality],'UTF8')::jsonb ELSE '{}'::jsonb END,
 i.corpus_id,r.record_id,1,i.slot,i.digest,$3,decode(i.request_hash,'base64')
 FROM revision r JOIN inputs i ON i.record_id=r.record_id
 ORDER BY i.request_key COLLATE "C" ON CONFLICT DO NOTHING RETURNING id
), outbox AS (
 INSERT INTO ingestion_outbox(organization,receipt_id,trace_context,work_queue)
 SELECT $1,id,$4,$3 FROM receipt WHERE $3<>'bulk' RETURNING receipt_id
), bulk_outbox AS (
 INSERT INTO bulk_ingestion_outbox(organization,receipt_id,trace_context,work_queue)
 SELECT $1,id,$4,$3 FROM receipt WHERE $3='bulk' RETURNING receipt_id
) SELECT count(*), CASE
 WHEN count(*)=$5 THEN NULL
 WHEN (SELECT count(*) FROM inputs)<$5 THEN ARRAY(
  SELECT i.receipt_id FROM inputs i
  WHERE (SELECT (organization,id)=($1,i.record_id) FROM records
   WHERE (organization,id)>=($1,i.record_id) ORDER BY organization,id LIMIT 1) IS NOT TRUE)
 WHEN EXISTS(SELECT FROM record) THEN ARRAY(SELECT id FROM receipt)
 ELSE ARRAY(SELECT i.receipt_id FROM reserved r JOIN inputs i ON i.record_id=r.id) END
 FROM receipt`
