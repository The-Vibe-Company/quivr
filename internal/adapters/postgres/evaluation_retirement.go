package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/monitoring"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	"github.com/jackc/pgx/v5"
)

func (s MonitoringStore) EvaluationBacklog(ctx context.Context, org string, corpora []string, after string, limit int) ([]monitoring.EvaluationCounts, error) {
	rows, err := database(ctx, s.Pool).Query(ctx, `SELECT v.evaluator->>'plugin_id',v.evaluator->>'version',
count(*) FILTER (WHERE i.state='pending'),
count(*) FILTER (WHERE i.state='pending' AND i.error_code<>''),
count(*) FILTER (WHERE i.state='pending' AND i.error_code='evaluator_unavailable'),
count(*) FILTER (WHERE i.state='done' AND i.outcome='evaluator_retired')
FROM evaluation_intents i JOIN subscription_versions v ON (v.organization,v.id)=(i.organization,i.subscription_version_id)
WHERE i.organization=$1 AND i.kind='evaluation' AND ($2::text[] IS NULL OR i.corpus_id=ANY($2))
AND (i.state='pending' OR i.outcome='evaluator_retired')
AND (v.evaluator->>'plugin_id')||'@'||(v.evaluator->>'version')>$3
GROUP BY v.evaluator->>'plugin_id',v.evaluator->>'version'
ORDER BY (v.evaluator->>'plugin_id')||'@'||(v.evaluator->>'version') LIMIT $4`, org, corpora, after, limit)
	if err != nil {
		return nil, err
	}
	items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (monitoring.EvaluationCounts, error) {
		var counts monitoring.EvaluationCounts
		err := row.Scan(&counts.PluginID, &counts.Version, &counts.Pending, &counts.Erroring, &counts.Unavailable, &counts.Retired)
		return counts, err
	})
	if items == nil {
		items = []monitoring.EvaluationCounts{}
	}
	return items, err
}

var unavailableEvaluationsSQL = `FROM evaluation_intents i
JOIN subscription_versions v ON (v.organization,v.id)=(i.organization,i.subscription_version_id)
WHERE i.organization=$1 AND ($2::text[] IS NULL OR i.corpus_id=ANY($2))
AND v.evaluator->>'plugin_id'=$3 AND v.evaluator->>'version'=$4
AND i.kind='evaluation' AND i.state='pending' AND i.error_code='evaluator_unavailable' AND (NOT ` + parallelJournalSQL + ` OR i.sequence<=` + journalHeadSQL("$1") + `)`

type retirementRequest struct {
	Input   monitoring.EvaluationRetirementInput `json:"input"`
	Corpora []string                             `json:"corpora"`
}

func (s MonitoringStore) RetireEvaluations(ctx context.Context, org string, corpora []string, in monitoring.EvaluationRetirementInput) (monitoring.EvaluationRetirement, error) {
	var result0 monitoring.EvaluationRetirement
	err := retryJournalWrite(ctx, "RetireEvaluations", func(ctx context.Context) error {
		var err error
		result0, err = s.retireEvaluationsAttempt(ctx, org, corpora, in)
		return err
	})
	return result0, err
}

func (s MonitoringStore) retireEvaluationsAttempt(ctx context.Context, org string, corpora []string, in monitoring.EvaluationRetirementInput) (monitoring.EvaluationRetirement, error) {
	out := monitoring.EvaluationRetirement{EvaluationRetirementInput: in, ID: content.StableID("evaluation_retirement", org, in.Key), Outcome: monitoring.OutcomeEvaluatorRetired, Items: []monitoring.RetiredEvaluation{}}
	canonical, err := json.Marshal(retirementRequest{Input: in, Corpora: corpora})
	if err != nil {
		return out, err
	}
	tx, err := database(ctx, s.Pool).Begin(ctx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback(ctx)
	if err = lockJournal(ctx, tx, org); err == nil && !in.DryRun {
		err = lockJournalRequest(ctx, tx, org, "evaluation_retirement", in.Key)
	}
	if err != nil {
		return out, err
	}
	if !in.DryRun {
		var previous, result []byte
		err = tx.QueryRow(ctx, `SELECT canonical_request,result FROM evaluation_retirements WHERE organization=$1 AND request_key=$2`, org, in.Key).Scan(&previous, &result)
		if err == nil {
			if !bytes.Equal(previous, canonical) {
				return out, monitoring.ErrConflict
			}
			err = json.Unmarshal(result, &out)
			return out, err
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return out, err
		}
	}
	rows, err := tx.Query(ctx, `SELECT i.subscription_id,i.subscription_version_id,i.sequence,i.corpus_id,i.record_id,i.record_version_id `+unavailableEvaluationsSQL+`
AND i.lease_until<now() ORDER BY i.sequence,i.subscription_version_id LIMIT $5 FOR UPDATE OF i SKIP LOCKED`, org, corpora, in.PluginID, in.Version, in.Limit)
	if err != nil {
		return out, err
	}
	items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (monitoring.RetiredEvaluation, error) {
		var item monitoring.RetiredEvaluation
		err := row.Scan(&item.SubscriptionID, &item.SubscriptionVersionID, &item.Sequence, &item.CorpusID, &item.RecordID, &item.RecordVersionID)
		return item, err
	})
	if err != nil {
		return out, err
	}
	out.Items = append(out.Items, items...)
	if !in.DryRun && len(out.Items) > 0 {
		if err = retireIntents(ctx, tx, org, out.ID, out.Items); err != nil {
			return out, err
		}
	}
	if err = tx.QueryRow(ctx, `SELECT count(*),count(*) FILTER (WHERE i.lease_until>=now()) `+unavailableEvaluationsSQL, org, corpora, in.PluginID, in.Version).Scan(&out.Remaining, &out.Leased); err != nil {
		return out, err
	}
	if in.DryRun {
		out.Remaining -= len(out.Items)
		return out, nil
	}
	if err = tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&out.CreatedAt); err != nil {
		return out, err
	}
	created := out.CreatedAt.UTC()
	out.CreatedAt = &created
	result, err := json.Marshal(out)
	if err != nil {
		return out, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO evaluation_retirements(organization,id,request_key,canonical_request,result) VALUES($1,$2,$3,$4,$5)`, org, out.ID, in.Key, canonical, result); err != nil {
		return out, err
	}
	versions := make([]string, len(out.Items))
	sequences := make([]int64, len(out.Items))
	for i, it := range out.Items {
		versions[i] = it.SubscriptionVersionID
		sequences[i] = it.Sequence
	}
	if err = observeQueueIntents(ctx, tx, org, versions, sequences); err != nil {
		return out, err
	}
	return out, tx.Commit(ctx)
}

// retireIntents closes the selected intents and appends one audit event per
// item, in item order, in a single round trip. Each event keeps the identity
// that appendEvent would give it, so replayed results name the same events.
func retireIntents(ctx context.Context, tx pgx.Tx, org, id string, items []monitoring.RetiredEvaluation) error {
	n := len(items)
	versions, sequences := make([]string, n), make([]int64, n)
	ids, corpora, records := make([]string, n), make([]string, n), make([]string, n)
	for index := range items {
		item := &items[index]
		event := eventInput{Organization: org, CorpusID: item.CorpusID, Kind: "evaluation.retired", Resource: "evaluation_retirement", ResourceID: id, MutationID: fmt.Sprintf("%s/%s/%d", id, item.SubscriptionVersionID, item.Sequence), VersionID: item.RecordVersionID}
		item.EventID = eventID(event)
		versions[index], sequences[index] = item.SubscriptionVersionID, item.Sequence
		ids[index], corpora[index], records[index] = item.EventID, item.CorpusID, item.RecordVersionID
	}
	batch := &pgx.Batch{}
	batch.Queue(`UPDATE evaluation_intents i SET state='done',outcome='evaluator_retired',error_code='',lease_until='-infinity'
 FROM unnest($2::text[],$3::bigint[]) k(id,sequence) WHERE i.organization=$1 AND i.subscription_version_id=k.id AND i.sequence=k.sequence`, org, versions, sequences)
	batch.Queue(`WITH inputs AS MATERIALIZED (
 SELECT * FROM unnest($3::text[],$4::text[],$5::text[]) WITH ORDINALITY e(id,corpus,version,n) ORDER BY e.n),
 `+batchPositionsSQL("$2")+`
 INSERT INTO change_events(organization,sequence,event_id,corpus_id,event_type,resource_type,resource_id,record_version_id,trace_context,writer_xid)
 SELECT $1,CASE WHEN p.parallel THEN nextval('change_event_positions') ELSE p.base+e.n END,
 e.id,e.corpus,'evaluation.retired','evaluation_retirement',$6,NULLIF(e.version,''),$7,p.xid
 FROM inputs e CROSS JOIN positions p ORDER BY e.n`, org, n, ids, corpora, records, id, telemetry.Encode(ctx))
	return tx.SendBatch(ctx, batch).Close()
}

func (s MonitoringStore) EvaluationRetirement(ctx context.Context, org string, corpora []string, id string) (monitoring.EvaluationRetirement, error) {
	var out monitoring.EvaluationRetirement
	var canonical, result []byte
	err := database(ctx, s.Pool).QueryRow(ctx, `SELECT canonical_request,result FROM evaluation_retirements WHERE organization=$1 AND id=$2`, org, id).Scan(&canonical, &result)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, monitoring.ErrNotFound
	}
	if err != nil {
		return out, err
	}
	var request retirementRequest
	if err = json.Unmarshal(canonical, &request); err != nil {
		return out, err
	}
	if corpora != nil {
		if request.Corpora == nil {
			return out, monitoring.ErrNotFound
		}
		for _, corpusID := range request.Corpora {
			if !slices.Contains(corpora, corpusID) {
				return out, monitoring.ErrNotFound
			}
		}
	}
	err = json.Unmarshal(result, &out)
	return out, err
}
