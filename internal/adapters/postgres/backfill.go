package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/backfill"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/operations"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// backfillEvaluationMatchSQL reports whether registration $8 holds an explicit
// evaluation assignment for the given source media type and owner plugin under
// pinned plan $9 (or the active plan when $9 is empty).
func backfillEvaluationMatchSQL() string {
	return `EXISTS(
     SELECT 1
     FROM pipeline_plan_roles er
     WHERE er.plan_id=COALESCE(NULLIF($9,''),(SELECT plan_id FROM active_pipeline_plan))
       AND er.registration_id=$8
       AND er.role='ingestion-evaluation:'||cv.source_media_type||':'||selected_pr.plugin_id
   )`
}

// backfillRouteWhereSQL filters a candidate row (with aliases cv, selected_pr,
// served_pc, owner_s in scope) to Versions whose target spaces and active or
// pinned plan assignments select registration $8.
func backfillRouteWhereSQL() string {
	return `NOT EXISTS(
     SELECT 1
     FROM vector_spaces target_vs
     WHERE target_vs.id=ANY($7::text[])
       AND target_vs.owner_plugin_id IS DISTINCT FROM selected_pr.plugin_id
   )
   AND (
     ` + backfillEvaluationMatchSQL() + `
     OR EXISTS(
       SELECT 1
     FROM pipeline_plan_roles rr
       WHERE rr.plan_id=COALESCE(NULLIF($9,''),(SELECT plan_id FROM active_pipeline_plan))
         AND rr.registration_id=$8
         AND rr.role='ingestion-route:'||cv.source_media_type
         AND served_pc.plugin_id=selected_pr.plugin_id
     )
     OR (
       NOT EXISTS(
         SELECT 1
         FROM pipeline_plan_roles rr
         WHERE rr.plan_id=COALESCE(NULLIF($9,''),(SELECT plan_id FROM active_pipeline_plan))
           AND rr.role='ingestion-route:'||cv.source_media_type
       )
       AND served_pc.plugin_id=selected_pr.plugin_id
       AND EXISTS(
         SELECT 1
         FROM pipeline_plan_roles mr
         WHERE mr.plan_id=COALESCE(NULLIF($9,''),(SELECT plan_id FROM active_pipeline_plan))
           AND mr.registration_id=$8
           AND mr.role='ingestion:'||selected_pr.plugin_id
       )
       AND owner_s.recipe LIKE 'plugin:'||selected_pr.plugin_id||'@%'
     )
     OR (
       NOT EXISTS(
         SELECT 1
         FROM pipeline_plan_roles rr
         WHERE rr.plan_id=COALESCE(NULLIF($9,''),(SELECT plan_id FROM active_pipeline_plan))
           AND rr.role='ingestion-route:'||cv.source_media_type
       )
       AND served_pc.plugin_id=selected_pr.plugin_id
       AND EXISTS(
         SELECT 1
         FROM pipeline_plan_roles dr
         WHERE dr.plan_id=COALESCE(NULLIF($9,''),(SELECT plan_id FROM active_pipeline_plan))
           AND dr.registration_id=$8
           AND (
             dr.role IN ('ingestion','ingestion-default')
             OR (
               dr.role LIKE 'ingestion:%'
               AND NOT EXISTS(
                 SELECT 1
                 FROM pipeline_plan_roles defaults
                 WHERE defaults.plan_id=dr.plan_id
                   AND defaults.role IN ('ingestion','ingestion-default')
               )
               AND (
                 NOT EXISTS(
                   SELECT 1
                   FROM pipeline_plan_roles members
                   WHERE members.plan_id=dr.plan_id
                     AND members.role LIKE 'ingestion:%'
                     AND members.registration_id<>$8
                 )
                 OR selected_pr.plugin_id='core.ingest'
               )
             )
           )
       )
     )
   )`
}

// backfillScopeSelectedCTE joins a materialized current_versions CTE to served
// and owner projection coverage and applies the active/pinned plan's routing
// and evaluation assignments. Parameters $1..$9 match backfillScopeSQL.
func backfillScopeSelectedCTE() string {
	return `, selected AS (
 SELECT cv.record_id,cv.namespace,cv.version_id,
   cv.source_media_type,
   selected_pr.plugin_id AS plugin_id,
   served_pc.segmentation_id AS served_segmentation_id,
   owner_pc.segmentation_id AS owner_segmentation_id,
   COALESCE(owner_s.recipe,'') AS owner_recipe,
   ` + backfillEvaluationMatchSQL() + ` AS evaluation_match
 FROM current_versions cv
 JOIN projection_coverage served_pc ON served_pc.organization=cv.organization AND served_pc.version_id=cv.version_id AND served_pc.generation_id=$3 AND ` + effectiveCoverageSQL("served_pc") + `
 JOIN plugin_registrations selected_pr ON selected_pr.id=$8
 LEFT JOIN projection_coverage owner_pc ON owner_pc.organization=cv.organization AND owner_pc.version_id=cv.version_id AND owner_pc.generation_id=$3 AND owner_pc.plugin_id=selected_pr.plugin_id
 LEFT JOIN segmentations owner_s ON owner_s.organization=owner_pc.organization AND owner_s.id=owner_pc.segmentation_id
 WHERE ` + backfillRouteWhereSQL() + `
)`
}

// backfillScopeCoverageWhereSQL selects rows of the selected CTE that miss a
// target space vector (or all selected rows when $10 is true).
func backfillScopeCoverageWhereSQL() string {
	return `$10::bool OR (
  (
    selected.owner_segmentation_id IS NULL
    OR selected.evaluation_match
    OR NOT EXISTS(
      SELECT 1
      FROM segments sg
      WHERE sg.organization=$1 AND sg.version_id=selected.version_id AND sg.segmentation_id=selected.owner_segmentation_id
        AND NOT EXISTS(
          SELECT 1
          FROM ` + embeddingCoverageForSegmentSQL("sg.organization", "sg.id") + ` ec
          JOIN vector_spaces vs ON vs.id=ec.space_id
          WHERE ec.organization=sg.organization AND ec.segment_id=sg.id AND ec.generation_id=$3
            AND vs.owner_plugin_id=selected.plugin_id
            AND (ec.space_id=$6 OR ec.space_id<>ALL($7::text[]))
        )
    )
  )
  AND (
    selected.owner_segmentation_id IS NULL
    OR EXISTS(
      SELECT 1
      FROM segments sg
      CROSS JOIN unnest($7::text[]) target(space)
      WHERE sg.organization=$1 AND sg.version_id=selected.version_id AND sg.segmentation_id=selected.owner_segmentation_id
        AND NOT EXISTS(
          SELECT 1
          FROM ` + embeddingCoverageForSegmentSQL("sg.organization", "sg.id") + ` ec
          WHERE ec.organization=sg.organization AND ec.segment_id=sg.id AND ec.generation_id=$3 AND ec.space_id=target.space
        )
    )
  )
)`
}

// backfillScopeSQL selects current eligible Versions for the requested
// registration and generation. Parameters are:
//
//	$1 organization, $2 corpus, $3 generation, $4 accepted-after,
//	$5 accepted-before, $6 served space, $7 target spaces,
//	$8 registration, $9 pinned plan (or empty for the active plan),
//	$10 authorize complete owner coverage instead of selecting gaps.
//
// The served projection remains the baseline that makes a Version eligible
// for backfill. The owner projection is optional: an absent owner projection
// is an independent-fill candidate. An explicit evaluation assignment can
// admit an existing owner cut without requiring served-space coverage, while
// that stored cut still uses the Fill/segmentation-differs policy. A source
// route assignment takes precedence over the default assignment; an
// evaluation assignment is considered independently of the served route.
//
// The source media type comes only from accepted_revisions. The empty value is
// normalized to text/plain, matching the value recorded at acceptance; no
// normalizer output is consulted.
// Materialize the scoped current Versions before projection joins: immediately
// after bulk acceptance, stale statistics can otherwise turn those joins into
// repeated full scans. Push the caller's fixed Version predicate into this CTE
// so batch and single-Version authorization retain their bounds.
func backfillScopeSQL(versionPredicate string) string {
	return `(
WITH current_versions AS MATERIALIZED (
 SELECT r.id AS record_id,r.namespace,v.id AS version_id,v.organization,
 COALESCE(NULLIF(ar.source_media_type,''),'text/plain') AS source_media_type
 FROM records r
 JOIN record_versions v ON (v.organization,v.id)=(r.organization,r.current_version_id)
 JOIN accepted_revisions ar ON (ar.organization,ar.record_id,ar.slot)=(v.organization,v.record_id,v.slot)
 LEFT JOIN ingestion_receipts rc ON rc.organization=v.organization AND rc.record_id=v.record_id AND rc.acceptance_order=v.acceptance_order
 WHERE r.organization=$1 AND r.corpus_id=$2 AND ` + eligibleVersionSQL + `
 AND ($4::timestamptz IS NULL OR rc.accepted_at>=$4)
 AND ($5::timestamptz IS NULL OR rc.accepted_at<$5)
 ` + versionPredicate + `
)` + backfillScopeSelectedCTE() + `
SELECT selected.record_id,selected.namespace,selected.version_id,selected.source_media_type,
  selected.owner_recipe,
  selected.plugin_id,
  (selected.owner_segmentation_id IS NULL) AS independent,
  COALESCE(selected.owner_segmentation_id,selected.served_segmentation_id) AS segmentation_id
FROM selected
WHERE ` + backfillScopeCoverageWhereSQL() + `
)`
}

const (
	backfillCandidateMaxWindows   = 2
	backfillCandidateMinWindow    = 2000
	backfillCandidateMaxWindow    = 10000
	backfillCandidateWindowFactor = 8
)

func backfillCandidateWindowSize(limit int) int {
	return min(max(limit*backfillCandidateWindowFactor, backfillCandidateMinWindow), backfillCandidateMaxWindow)
}

// backfillPointScopeCTEs applies the routing and eligibility rules using
// lookups keyed by the current record or Version. Keep the served projection
// lookup on the Version prefix before filtering by generation, since the
// serving owner is unknown and the generation/owner index would scan across
// Versions when the owner key is absent.
func backfillPointScopeCTEs() string {
	return `, current_versions AS (
 SELECT r.id AS record_id,r.namespace,r.current_version_id AS version_id,r.organization,
  COALESCE(NULLIF(ar.source_media_type,''),'text/plain') AS source_media_type
 FROM scope_records r
 JOIN LATERAL (
  SELECT v.organization,v.id,v.record_id,v.slot,v.acceptance_order,v.baseline_ready,v.quarantined
  FROM record_versions v
  WHERE v.organization=r.organization AND v.id=r.current_version_id
   AND v.baseline_ready AND NOT v.quarantined
  OFFSET 0
 ) v ON true
 JOIN LATERAL (
  SELECT ar.source_media_type
  FROM accepted_revisions ar
  WHERE ar.organization=v.organization AND ar.record_id=v.record_id AND ar.slot=v.slot
  OFFSET 0
 ) ar ON true
 LEFT JOIN LATERAL (
  SELECT rc.accepted_at
  FROM ingestion_receipts rc
  WHERE ($4::timestamptz IS NOT NULL OR $5::timestamptz IS NOT NULL)
   AND rc.organization=v.organization AND rc.record_id=v.record_id AND rc.acceptance_order=v.acceptance_order
  OFFSET 0
 ) rc ON true
 WHERE ` + eligibleVersionPointSQL + `
  AND ($4::timestamptz IS NULL OR rc.accepted_at>=$4)
  AND ($5::timestamptz IS NULL OR rc.accepted_at<$5)
), selected AS (
 SELECT cv.record_id,cv.namespace,cv.version_id,
  cv.source_media_type,
  selected_pr.plugin_id AS plugin_id,
  served_pc.segmentation_id AS served_segmentation_id,
  owner_pc.segmentation_id AS owner_segmentation_id,
  COALESCE(owner_s.recipe,'') AS owner_recipe,
  ` + backfillEvaluationMatchSQL() + ` AS evaluation_match
 FROM current_versions cv
 JOIN LATERAL (
  SELECT pr.plugin_id
  FROM plugin_registrations pr
  WHERE pr.id=$8
  OFFSET 0
 ) selected_pr ON true
 JOIN LATERAL (
  SELECT pc.plugin_id,pc.segmentation_id
  FROM (
   SELECT pc.organization,pc.version_id,pc.generation_id,pc.plugin_id,pc.segmentation_id,pc.role
   FROM projection_coverage pc
   WHERE pc.organization=cv.organization AND pc.version_id=cv.version_id
   OFFSET 0
  ) pc
  WHERE pc.generation_id=$3
   AND ` + effectiveCoverageSQL("pc") + `
  OFFSET 0
 ) served_pc ON true
 LEFT JOIN LATERAL (
  SELECT pc.organization,pc.segmentation_id
  FROM projection_coverage pc
  WHERE pc.organization=cv.organization AND pc.version_id=cv.version_id AND pc.generation_id=$3
   AND pc.plugin_id=selected_pr.plugin_id
  OFFSET 0
 ) owner_pc ON true
 LEFT JOIN LATERAL (
  SELECT s.recipe
  FROM segmentations s
  WHERE s.organization=owner_pc.organization AND s.id=owner_pc.segmentation_id
  OFFSET 0
 ) owner_s ON true
 WHERE ` + backfillRouteWhereSQL() + `
)`
}

// backfillScopeCountSQL counts the full scope in a single statement snapshot.
// It starts from the full corpus and uses the candidate scan's indexed probes
// for each current Version, without the candidate cursor or page limits.
func backfillScopeCountSQL() string {
	return `WITH scope_records AS (
 SELECT r.id,r.namespace,r.organization,r.current_version_id,r.withdrawn
 FROM records r
 WHERE r.organization=$1 AND r.corpus_id=$2
   AND r.current_version_id IS NOT NULL AND NOT r.withdrawn
)` + backfillPointScopeCTEs() + `
SELECT count(*) FROM selected WHERE ` + backfillScopeCoverageWhereSQL()
}

// backfillCandidatesWindowSQL bounds each candidate lookup to at most $12
// current Versions after cursor $11 via records_by_current_version so large
// corpora never materialize every remaining Version just to take a small page.
// LATERAL point lookups with OFFSET 0 keep every downstream table on primary-key
// or unique-key seeks even when table statistics are stale, and preserving
// current_version_id order lets LIMIT $13 stop probing once a page is full.
// It always returns the scanned window's count and highest current_version_id
// alongside up to $13 matching candidates so the caller can advance past
// windows whose rows are all covered or ineligible.
func backfillCandidatesWindowSQL() string {
	return `WITH record_window AS MATERIALIZED (
 SELECT r.id,r.namespace,r.organization,r.current_version_id,r.withdrawn
 FROM records r
 WHERE r.organization=$1 AND r.corpus_id=$2
  AND r.current_version_id IS NOT NULL
  AND r.current_version_id>$11
 ORDER BY r.current_version_id ASC
 LIMIT $12
), window_meta AS (
 SELECT count(*) AS window_count,COALESCE(max(current_version_id),'') AS last_version_id
 FROM record_window
), scope_records AS (
 SELECT r.id,r.namespace,r.organization,r.current_version_id,r.withdrawn
 FROM record_window r
 WHERE NOT r.withdrawn
 ORDER BY r.current_version_id ASC
)` + backfillPointScopeCTEs() + `, candidates AS (
 SELECT selected.record_id,selected.version_id,selected.namespace,selected.source_media_type,
  selected.owner_recipe,selected.plugin_id,(selected.owner_segmentation_id IS NULL) AS independent
 FROM selected
 WHERE ` + backfillScopeCoverageWhereSQL() + `
 ORDER BY selected.version_id ASC
 LIMIT $13
)
SELECT wm.window_count,wm.last_version_id,
 c.record_id,c.version_id,c.namespace,c.source_media_type,c.owner_recipe,c.plugin_id,c.independent
FROM window_meta wm
LEFT JOIN candidates c ON true
ORDER BY c.version_id ASC`
}

// BackfillSize measures a backfill scope in the Corpus's routed generation.
func (s BackfillStore) BackfillSize(ctx context.Context, org string, spec operations.Backfill, corpusID string) (backfill.Size, error) {
	var size backfill.Size
	g, err := (ProjectionStore{Pool: s.Pool}).Generation(ctx, org, corpusID)
	if err != nil {
		return size, notFound(err)
	}
	if !g.SpacesProjected {
		return size, backfill.ErrRebuildRequired
	}
	err = database(ctx, s.Pool).QueryRow(ctx, `SELECT count(DISTINCT scope.version_id),count(*),COALESCE(sum(sg.end_offset-sg.start_offset),0)
FROM `+backfillScopeSQL("")+` scope
JOIN segments sg ON sg.organization=$1 AND sg.version_id=scope.version_id AND sg.segmentation_id=scope.segmentation_id`,
		org, corpusID, g.ID, spec.AcceptedAfter, spec.AcceptedBefore, g.SpaceID, spec.Spaces, spec.RegistrationID, spec.PlanID, false).Scan(&size.Versions, &size.Segments, &size.CodePoints)
	return size, err
}

// RecordEstimate keeps a dry run under its key.
func (s BackfillStore) RecordEstimate(ctx context.Context, org, corpusID, key string, canonical []byte, e operations.BackfillEstimate) error {
	raw, err := json.Marshal(e)
	if err != nil {
		return err
	}
	tag, err := database(ctx, s.Pool).Exec(ctx, `INSERT INTO backfill_estimates(organization,corpus_id,request_key,canonical_request,estimate) VALUES($1,$2,$3,$4,$5)
ON CONFLICT(organization,corpus_id,request_key) DO UPDATE SET estimate=EXCLUDED.estimate,created_at=now() WHERE backfill_estimates.canonical_request=EXCLUDED.canonical_request`, org, corpusID, key, canonical, raw)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return operations.ErrConflict
	}
	return nil
}

// BackfillEstimate returns the dry run recorded under a key.
func (s BackfillStore) BackfillEstimate(ctx context.Context, org, corpusID, key string) ([]byte, operations.BackfillEstimate, error) {
	var canonical, raw []byte
	var e operations.BackfillEstimate
	err := database(ctx, s.Pool).QueryRow(ctx, `SELECT canonical_request,estimate FROM backfill_estimates WHERE organization=$1 AND corpus_id=$2 AND request_key=$3`, org, corpusID, key).Scan(&canonical, &raw)
	if err != nil {
		return nil, e, notFound(err)
	}
	return canonical, e, json.Unmarshal(raw, &e)
}

// AcceptBackfill commits a queued backfill Operation with its spec, dispatch
// intent and journal event. Its target generation is the Corpus's routed
// one at acceptance; each step follows the route.
func (s BackfillStore) AcceptBackfill(ctx context.Context, org, corpusID, key string, canonical []byte, spec operations.Backfill) (operations.Operation, error) {
	var result0 operations.Operation
	err := retryJournalWrite(ctx, "AcceptBackfill", func(ctx context.Context) error {
		var err error
		result0, err = s.acceptBackfillAttempt(ctx, org, corpusID, key, canonical, spec)
		return err
	})
	return result0, err
}

func (s BackfillStore) acceptBackfillAttempt(ctx context.Context, org, corpusID, key string, canonical []byte, spec operations.Backfill) (operations.Operation, error) {
	tx, err := database(ctx, s.Pool).Begin(ctx)
	if err != nil {
		return operations.Operation{}, err
	}
	defer tx.Rollback(ctx)
	if err = lockJournal(ctx, tx, org); err != nil {
		return operations.Operation{}, err
	}
	if err = lockJournalRequest(ctx, tx, org, "operation", content.StableID("request", operations.KindBackfill, corpusID, key)); err != nil {
		return operations.Operation{}, err
	}
	var id string
	var previous []byte
	err = tx.QueryRow(ctx, `SELECT id,canonical_request FROM operations WHERE organization=$1 AND kind=$2 AND corpus_id=$3 AND request_key=$4 AND previous_operation_id IS NULL`, org, operations.KindBackfill, corpusID, key).Scan(&id, &previous)
	if err == nil {
		if !bytes.Equal(previous, canonical) {
			return operations.Operation{}, operations.ErrConflict
		}
		op, err := scanOperation(tx.QueryRow(ctx, `SELECT `+operationColumns+` FROM operations WHERE organization=$1 AND id=$2`, org, id))
		if err != nil {
			return op, err
		}
		return op, tx.Commit(ctx)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return operations.Operation{}, err
	}
	op, err := insertBackfill(ctx, tx, org, content.StableID("operation", org, operations.KindBackfill, corpusID, key), corpusID, key, canonical, "", spec)
	if err != nil {
		return op, err
	}
	return op, tx.Commit(ctx)
}

// insertBackfill commits a queued backfill Operation, optionally a rerun of
// previous.
func insertBackfill(ctx context.Context, tx pgx.Tx, org, id, corpusID, key string, canonical []byte, previous string, spec operations.Backfill) (operations.Operation, error) {
	// Two backfills of one Corpus would each rewrite its segments' vectors
	// from what they read; the caller holds the journal lock.
	var busy bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM operations WHERE organization=$1 AND corpus_id=$2 AND kind=$3 AND state NOT IN ('succeeded','failed','canceled'))`, org, corpusID, operations.KindBackfill).Scan(&busy); err != nil {
		return operations.Operation{}, err
	}
	if busy {
		return operations.Operation{}, backfill.ErrInProgress
	}
	// The backfill is pinned to the plan active when it is accepted, which
	// must still name its registration for ingestion: its first step then
	// runs on that plan even if a worker has not followed it yet.
	var plan string
	err := tx.QueryRow(ctx, `SELECT a.plan_id FROM active_pipeline_plan a JOIN pipeline_plan_roles r ON r.plan_id=a.plan_id
 AND r.registration_id=$1
 AND (r.role IN ('ingestion','ingestion-default') OR r.role LIKE 'ingestion:%' OR r.role LIKE 'ingestion-route:%' OR r.role LIKE 'ingestion-evaluation:%')`, spec.RegistrationID).Scan(&plan)
	if errors.Is(err, pgx.ErrNoRows) {
		return operations.Operation{}, backfill.ErrRegistrationNotActive
	}
	if err != nil {
		return operations.Operation{}, err
	}
	var generation string
	if err = tx.QueryRow(ctx, `SELECT `+routedGenerationSQL("$1", "$2")+` FROM corpora WHERE organization=$1 AND id=$2`, org, corpusID).Scan(&generation); err != nil {
		return operations.Operation{}, notFound(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO operations(organization,id,kind,corpus_id,request_key,canonical_request,target_generation_id,previous_operation_id) VALUES($1,$2,$3,$4,$5,$6,$7,nullif($8,''))`, org, id, operations.KindBackfill, corpusID, key, canonical, generation, previous); err != nil {
		return operations.Operation{}, err
	}
	estimate, err := json.Marshal(spec.Estimate)
	if err != nil {
		return operations.Operation{}, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO backfills(organization,operation_id,registration_id,spaces,accepted_after,accepted_before,estimate,plan_id) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, org, id, spec.RegistrationID, spec.Spaces, spec.AcceptedAfter, spec.AcceptedBefore, estimate, plan); err != nil {
		return operations.Operation{}, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO pipeline_plan_work(kind,organization,work_id,plan_id,ingestion_registration_id) VALUES('operation',$1,$2,$3,$4)`, org, id, plan, spec.RegistrationID); err != nil {
		return operations.Operation{}, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO operation_outbox(organization,operation_id,trace_context) VALUES($1,$2,$3)`, org, id, telemetry.Encode(ctx)); err != nil {
		return operations.Operation{}, err
	}
	if err = operationEvent(ctx, tx, org, corpusID, id, operations.StateQueued); err != nil {
		return operations.Operation{}, err
	}
	return scanOperation(tx.QueryRow(ctx, `SELECT `+operationColumns+` FROM operations WHERE organization=$1 AND id=$2`, org, id))
}

// BeginBackfill starts a backfill step: see backfill.RunStore.
func (s BackfillStore) BeginBackfill(ctx context.Context, org, id, plan string) (backfill.Target, error) {
	var result0 backfill.Target
	err := retryJournalWrite(ctx, "BeginBackfill", func(ctx context.Context) error {
		var err error
		result0, err = s.beginBackfillAttempt(ctx, org, id, plan)
		return err
	})
	return result0, err
}

func (s BackfillStore) beginBackfillAttempt(ctx context.Context, org, id, plan string) (backfill.Target, error) {
	var out backfill.Target
	tx, err := database(ctx, s.Pool).Begin(ctx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback(ctx)
	if err = lockJournal(ctx, tx, org); err != nil {
		return out, err
	}
	op, err := lockOperation(ctx, tx, org, id)
	if err != nil {
		return out, err
	}
	if op.Kind != operations.KindBackfill || op.Backfill == nil {
		return out, operations.ErrUnsupportedKind
	}
	if op.State == operations.StateQueued {
		if err = transition(ctx, tx, op, operations.StateRunning); err != nil {
			return out, err
		}
		op.State = operations.StateRunning
	}
	out.Operation = op
	if op.State != operations.StateRunning {
		return out, tx.Commit(ctx)
	}
	if out.Generation, err = routedGeneration(ctx, tx, org, op.CorpusID); err != nil {
		return out, err
	}
	if op.Backfill.PlanID == "" && plan != "" {
		if _, err = tx.Exec(ctx, `UPDATE backfills SET plan_id=$3 WHERE organization=$1 AND operation_id=$2`, org, id, plan); err != nil {
			return out, err
		}
		out.Operation.Backfill.PlanID = plan
	}
	return out, tx.Commit(ctx)
}

// CarryBackfillSpaces adds the target spaces to the Corpus's routed
// generation, so live enrichment fills them for every Version it enriches
// afterwards (a generation routed later, by a rebuild, gets them too), and
// counts the scope the first time.
func (s BackfillStore) CarryBackfillSpaces(ctx context.Context, org, id string) (content.Generation, error) {
	tx, err := database(ctx, s.Pool).Begin(ctx)
	if err != nil {
		return content.Generation{}, err
	}
	defer tx.Rollback(ctx)
	if err = lockProjectionRouting(ctx, tx); err != nil {
		return content.Generation{}, err
	}
	op, err := runningBackfill(ctx, tx, org, id)
	if err != nil {
		return content.Generation{}, err
	}
	g, err := routedGeneration(ctx, tx, org, op.CorpusID)
	if err != nil || !g.SpacesProjected {
		return g, err
	}
	if g, err = carrySpaces(ctx, tx, g, op.Backfill.Spaces); err != nil {
		return g, err
	}
	if err = tx.Commit(ctx); err != nil {
		return g, err
	}
	if _, counted := op.Counters["versions_in_scope"]; counted {
		return g, nil
	}
	// Counting is observational and can be slow. The carry is already durable;
	// neither the routing fence nor the Operation row lock spans this query.
	var size int64
	if err = database(ctx, s.Pool).QueryRow(ctx, backfillScopeCountSQL(), org, op.CorpusID, g.ID, op.Backfill.AcceptedAfter, op.Backfill.AcceptedBefore, g.SpaceID, op.Backfill.Spaces, op.Backfill.RegistrationID, op.Backfill.PlanID, false).Scan(&size); err != nil {
		return g, err
	}
	countTx, err := database(ctx, s.Pool).Begin(ctx)
	if err != nil {
		return g, err
	}
	defer countTx.Rollback(ctx)
	if err = lockJournal(ctx, countTx, org); err != nil {
		return g, err
	}
	latest, err := lockOperation(ctx, countTx, org, id)
	if err != nil {
		return g, err
	}
	if latest.State != operations.StateRunning {
		return g, operations.ErrNotRunning
	}
	if _, counted := latest.Counters["versions_in_scope"]; !counted {
		if err = addCounters(ctx, countTx, org, id, map[string]int64{"versions_in_scope": size}); err != nil {
			return g, err
		}
	}
	return g, countTx.Commit(ctx)
}

// BackfillByKey returns the backfill accepted under a key, or
// corpus.ErrNotFound.
func (s BackfillStore) BackfillByKey(ctx context.Context, org, corpusID, key string) (operations.Operation, error) {
	return scanOperation(database(ctx, s.Pool).QueryRow(ctx, `SELECT `+operationColumns+` FROM operations WHERE organization=$1 AND kind=$2 AND corpus_id=$3 AND request_key=$4 AND previous_operation_id IS NULL`, org, operations.KindBackfill, corpusID, key))
}

// routedGeneration reads the generation a Corpus is routed to inside tx.
func routedGeneration(ctx context.Context, tx pgx.Tx, org, corpusID string) (content.Generation, error) {
	var g content.Generation
	var spaces, cfg []byte
	err := tx.QueryRow(ctx, `SELECT g.id,g.collection,g.profile_version,g.space_id,g.source_namespace_projected,g.spaces,g.spaces_projected,g.metadata_projected,g.item_keywords_projected,g.modality_projected,g.persons_projected,COALESCE(g.retrieval,c.retrieval) FROM `+effectiveGenerationsSQL+` g,corpora c WHERE c.organization=$1 AND c.id=$2 AND g.id=`+routedGenerationSQL("$1", "$2"), org, corpusID).
		Scan(&g.ID, &g.Collection, &g.ProfileVersion, &g.SpaceID, &g.SourceNamespaceProjected, &spaces, &g.SpacesProjected, &g.MetadataProjected, &g.ItemKeywordsProjected, &g.ModalityProjected, &g.PersonsProjected, &cfg)
	if err != nil {
		return g, notFound(err)
	}
	g.Spaces, err = scanSpaces(spaces)
	if err == nil {
		g.Fields, err = retrievalFields(cfg)
	}
	return g, err
}

// carrySpaces adds to a generation the spaces it does not carry yet, with
// the registry's metric, after its existing ones.
func carrySpaces(ctx context.Context, tx pgx.Tx, g content.Generation, spaces []string) (content.Generation, error) {
	var missing []string
	for _, id := range spaces {
		if !g.Carries(id) {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return g, nil
	}
	// Backfills of other Organizations may extend the same shared generation:
	// read its spaces again under its row lock before adding any.
	var raw []byte
	if err := tx.QueryRow(ctx, `SELECT spaces FROM `+effectiveGenerationsSQL+` WHERE id=$1 FOR UPDATE`, g.ID).Scan(&raw); err != nil {
		return g, err
	}
	current, err := scanSpaces(raw)
	if err != nil {
		return g, err
	}
	g.Spaces, missing = current, missing[:0]
	for _, id := range spaces {
		if !g.Carries(id) {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return g, nil
	}
	if err = materializeRoutingGeneration(ctx, tx, g.ID); err != nil {
		return g, err
	}
	// A generation keeps the shard count it was built with: carried entries
	// record it in place of the registry's current one.
	err = tx.QueryRow(ctx, `UPDATE projection_generations SET spaces=spaces||`+carriedSpacesSQL+`
WHERE id=$1 RETURNING spaces`, g.ID, missing, g.ShardCount()).Scan(&raw)
	if err != nil {
		return g, err
	}
	g.Spaces, err = scanSpaces(raw)
	return g, err
}

// addCounters adds to an Operation's counters.
func addCounters(ctx context.Context, tx pgx.Tx, org, id string, add map[string]int64) error {
	raw, err := json.Marshal(add)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE operations SET counters=(SELECT jsonb_object_agg(k,COALESCE((counters->>k)::bigint,0)+COALESCE((($3::jsonb)->>k)::bigint,0))
 FROM (SELECT jsonb_object_keys(counters) k UNION SELECT jsonb_object_keys($3::jsonb)) keys),updated_at=now() WHERE organization=$1 AND id=$2`, org, id, raw)
	return err
}

// BackfillCandidates scans up to two keyset windows after the checkpoint.
func (s BackfillStore) BackfillCandidates(ctx context.Context, org, id string, g content.Generation, limit int) ([]backfill.Candidate, string, error) {
	op, err := (OperationStore{Pool: s.Pool}).Operation(ctx, org, id)
	if err != nil {
		return nil, "", err
	}
	if op.Backfill == nil {
		return nil, "", operations.ErrUnsupportedKind
	}
	out := []backfill.Candidate{}
	if limit <= 0 {
		return out, "", nil
	}
	query := backfillCandidatesWindowSQL()
	windowSize := backfillCandidateWindowSize(limit)
	cursor := op.Backfill.Checkpoint
	for range backfillCandidateMaxWindows {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		batch, windowCount, lastVersionID, err := s.backfillCandidatesWindow(ctx, query, org, op, g, cursor, windowSize, limit-len(out))
		if err != nil {
			return nil, "", err
		}
		out = append(out, batch...)
		if len(out) == limit {
			// SQL may have stopped probing candidates inside this window.
			return out, out[len(out)-1].VersionID, nil
		}
		if windowCount > 0 {
			cursor = lastVersionID
		}
		if windowCount < windowSize {
			if len(out) == 0 {
				return out, "", nil
			}
			break
		}
	}
	return out, cursor, nil
}

func (s BackfillStore) backfillCandidatesWindow(ctx context.Context, query, org string, op operations.Operation, g content.Generation, cursor string, windowSize, remaining int) ([]backfill.Candidate, int, string, error) {
	rows, err := database(ctx, s.Pool).Query(ctx, query,
		org, op.CorpusID, g.ID, op.Backfill.AcceptedAfter, op.Backfill.AcceptedBefore, g.SpaceID, op.Backfill.Spaces, op.Backfill.RegistrationID, op.Backfill.PlanID, false, cursor, windowSize, remaining)
	if err != nil {
		return nil, 0, "", err
	}
	defer rows.Close()
	var (
		out           []backfill.Candidate
		windowCount   int
		lastVersionID string
	)
	for rows.Next() {
		var (
			recordID, versionID, namespace, sourceMediaType, ownerRecipe, pluginID *string
			independent                                                            *bool
		)
		if err = rows.Scan(&windowCount, &lastVersionID, &recordID, &versionID, &namespace, &sourceMediaType, &ownerRecipe, &pluginID, &independent); err != nil {
			return nil, 0, "", err
		}
		if versionID == nil {
			continue
		}
		out = append(out, backfill.Candidate{
			RecordID:        *recordID,
			VersionID:       *versionID,
			Namespace:       *namespace,
			SourceMediaType: *sourceMediaType,
			Recipe:          *ownerRecipe,
			OwnerPluginID:   *pluginID,
			Independent:     *independent,
		})
	}
	if err = rows.Err(); err != nil {
		return nil, 0, "", err
	}
	return out, windowCount, lastVersionID, nil
}

// CoveredEmbeddings lists the artifacts a generation holds for the segments
// of seg.
func (s BackfillStore) CoveredEmbeddings(ctx context.Context, org, generationID string, seg content.Segmentation) ([]content.Embedding, error) {
	ids := make([]string, len(seg.Segments))
	for i, p := range seg.Segments {
		ids[i] = p.ID
	}
	rows, err := database(ctx, s.Pool).Query(ctx, `SELECT a.metadata FROM (SELECT DISTINCT unnest($3::text[]) AS segment_id) requested CROSS JOIN LATERAL `+embeddingCoverageForSegmentSQL("$1", "requested.segment_id")+` ec JOIN `+embeddingArtifactsRelation+` a ON (a.organization,a.segment_id,a.space_id,a.id)=(ec.organization,ec.segment_id,ec.space_id,ec.artifact_id)
WHERE ec.organization=$1 AND ec.generation_id=$2 AND ec.segment_id=ANY($3) ORDER BY ec.segment_id,ec.space_id`, org, generationID, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []content.Embedding{}
	for rows.Next() {
		var raw []byte
		var e content.Embedding
		if err = rows.Scan(&raw); err != nil {
			return nil, err
		}
		if e, err = decodeEmbedding(raw); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// coveredEmbeddingsBatchSQL reads, in one statement, the covered artifacts of
// every requested segment. It scans compact_embeddings once per segment and
// builds the artifact metadata from the same row: (organization, segment,
// space) is that table's key, so the separate artifact relation
// CoveredEmbeddings joins back to names exactly this row.
const coveredEmbeddingsBatchSQL = `SELECT k.segment_id,jsonb_build_object(
 'embedding_artifact_id',encode(e.artifact_sha256,'hex'),
 'organization_id',o.organization,'corpus_id',f.corpus_id,'version_id',f.version_id,'segment_id',k.segment_id,
 'part_key',sg.part_key,'segmentation_id',f.segmentation_id,'segmentation_recipe',f.recipe,
 'normalized_content_sha256',sg.derivation->>'normalized_content_sha256','slice_sha256',sg.text_sha256,
 'input_sha256',sg.derivation->>'model_input_sha256','input_bytes',octet_length(coalesce(sg.derivation->>'model_input','')),
 'vector_space_id',sp.space_id,'producer',f.producer,
 'payload',jsonb_build_object('key',encode(sha256(convert_to(o.organization,'UTF8')),'hex')||'/sha256/'||encode(e.vector_sha256,'hex'),'sha256',encode(e.vector_sha256,'hex'),'size',f.dimensions*4),
 'vector_ordinal',e.ordinal,
 'vector_file',jsonb_build_object('id',f.id,'organization',o.organization,'corpus',f.corpus_id,'version',f.version_id,'segmentation',f.segmentation_id,'recipe',f.recipe,'space',sp.space_id,'producer',f.producer,'dimensions',f.dimensions,'rows',f.row_count,'presence',encode(f.presence,'base64'),'blob',jsonb_build_object('key',f.object_key,'sha256',encode(f.sha256,'hex'),'size',f.byte_length))
 ) AS metadata
FROM storage_organizations o
CROSS JOIN LATERAL (SELECT DISTINCT unnest($3::text[]) AS segment_id) requested
CROSS JOIN LATERAL (SELECT k.organization_id,k.id,k.segment_id FROM storage_segments k
 WHERE k.organization_id=o.id AND k.segment_id=requested.segment_id OFFSET 0) k
CROSS JOIN LATERAL (SELECT e.* FROM compact_embeddings e
 WHERE (e.organization_id,e.segment_id)=(k.organization_id,k.id) OFFSET 0) e
JOIN compact_embedding_coverage cc ON (cc.organization_id,cc.file_id,cc.generation_id)=(e.organization_id,e.file_id,$2)
JOIN storage_spaces sp ON sp.id=e.space_id
JOIN embedding_files f ON f.id=e.file_id
JOIN segments sg ON (sg.organization,sg.id)=(o.organization,k.segment_id)
WHERE o.organization=$1 AND get_bit(cc.covered,e.ordinal)=1
ORDER BY k.segment_id,sp.space_id`

// CoveredEmbeddingsBatch is CoveredEmbeddings for several segmentations in
// one round trip: out[i] lists, in the same order CoveredEmbeddings would,
// the artifacts the generation holds for the segments of segs[i].
func (s BackfillStore) CoveredEmbeddingsBatch(ctx context.Context, org, generationID string, segs []content.Segmentation) ([][]content.Embedding, error) {
	out := make([][]content.Embedding, len(segs))
	for i := range out {
		out[i] = []content.Embedding{}
	}
	// owners maps a segment to the segmentations requesting it, once each.
	owners := map[string][]int{}
	var ids []string
	for i, seg := range segs {
		for _, p := range seg.Segments {
			list, known := owners[p.ID]
			if !known {
				ids = append(ids, p.ID)
			}
			if len(list) == 0 || list[len(list)-1] != i {
				owners[p.ID] = append(list, i)
			}
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := database(ctx, s.Pool).Query(ctx, coveredEmbeddingsBatchSQL, org, generationID, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	// Rows arrive ordered by segment then space, the order CoveredEmbeddings
	// returns for each segmentation.
	for rows.Next() {
		var segmentID string
		var raw []byte
		if err = rows.Scan(&segmentID, &raw); err != nil {
			return nil, err
		}
		e, err := decodeEmbedding(raw)
		if err != nil {
			return nil, err
		}
		for _, i := range owners[segmentID] {
			out[i] = append(out[i], e)
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// runningBackfill locks a backfill Operation for an effect: shared, so a
// pause or a cancellation, which lock it exclusively, waits for the effect
// and every later effect sees it. It is operations.ErrNotRunning otherwise.
func runningBackfill(ctx context.Context, tx pgx.Tx, org, id string) (operations.Operation, error) {
	op, err := scanOperation(tx.QueryRow(ctx, `SELECT `+operationColumns+` FROM operations WHERE organization=$1 AND id=$2 FOR SHARE`, org, id))
	if err != nil {
		return op, err
	}
	if op.State != operations.StateRunning || op.Backfill == nil {
		return op, operations.ErrNotRunning
	}
	return op, nil
}

// runningBackfillForUpdate locks a backfill Operation exclusively so a batch
// commit fences against concurrent pause/cancel and updates progress counters
// without a FOR SHARE -> UPDATE lock upgrade.
func runningBackfillForUpdate(ctx context.Context, tx pgx.Tx, org, id string) (operations.Operation, error) {
	op, err := scanOperation(tx.QueryRow(ctx, `SELECT `+operationColumns+` FROM operations WHERE organization=$1 AND id=$2 FOR UPDATE`, org, id))
	if err != nil {
		return op, err
	}
	if op.State != operations.StateRunning || op.Backfill == nil {
		return op, operations.ErrNotRunning
	}
	return op, nil
}

const markRoutingVersionsSQL = `WITH rebuild_dirty AS (
 INSERT INTO projection_rebuild_dirty_records(organization,operation_id,record_id,version_id)
 SELECT DISTINCT v.organization,s.operation_id,v.record_id,COALESCE(r.current_version_id,'')
 FROM record_versions v JOIN records r ON (r.organization,r.id)=(v.organization,v.record_id)
 JOIN projection_rebuild_validation s ON (s.organization,s.corpus_id)=(r.organization,r.corpus_id)
 JOIN operations o ON (o.organization,o.id)=(s.organization,s.operation_id) AND o.state='running'
 WHERE v.organization=$1 AND v.id=ANY($2::text[])
 ORDER BY v.organization,s.operation_id,v.record_id
 ON CONFLICT(organization,operation_id,record_id) DO UPDATE SET version_id=EXCLUDED.version_id,revision=projection_rebuild_dirty_records.revision+1,checked=false
)
INSERT INTO routing_dirty_records(epoch,organization,record_id)
SELECT DISTINCT o.id,v.organization,v.record_id FROM routing_operations o,record_versions v
WHERE o.observing AND v.organization=$1 AND v.id=ANY($2::text[])
ORDER BY o.id,v.organization,v.record_id
ON CONFLICT(epoch,organization,record_id) DO UPDATE SET revision=routing_dirty_records.revision+1`

// CoverBackfillBatch records the target vectors, independent owner
// projections, skips, checkpoint advancement and progress counters for a batch
// of Versions in one transaction: ONE operations FOR UPDATE check, ONE unnest
// bulk upsert into projection_coverage (when independent items are present),
// ONE batched compact_embedding_coverage merge, and ONE progress counter
// increment per batch. resumeAfter covers any scanned suffix after the last
// candidate and is committed with the candidate outcomes.
func (s BackfillStore) CoverBackfillBatch(ctx context.Context, org, id string, g content.Generation, items []backfill.BatchCoverItem, resumeAfter string) error {
	if len(items) == 0 && resumeAfter == "" {
		return nil
	}
	tx, err := database(ctx, s.Pool).Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	checkSet := make(map[string]struct{}, len(items))
	var checkIDs []string
	for _, item := range items {
		if item.SkipCode != "" {
			continue
		}
		if _, seen := checkSet[item.VersionID]; !seen {
			checkSet[item.VersionID] = struct{}{}
			checkIDs = append(checkIDs, item.VersionID)
		}
	}
	if len(checkIDs) > 0 || resumeAfter != "" {
		if err = lockProjectionRouting(ctx, tx); err != nil {
			return err
		}
	}
	op, err := runningBackfillForUpdate(ctx, tx, org, id)
	if err != nil {
		return err
	}

	if len(checkIDs) == 0 && resumeAfter != "" {
		var routed bool
		if err = tx.QueryRow(ctx, `SELECT COALESCE(`+routedGenerationSQL("$1", "$2")+`=$3,false)`, org, op.CorpusID, g.ID).Scan(&routed); err != nil {
			return err
		}
		if !routed {
			return ErrGenerationChanged
		}
	}

	eligibleByVersion := make(map[string]bool, len(checkIDs))
	if len(checkIDs) > 0 {
		slices.Sort(checkIDs)
		rows, err := tx.Query(ctx, `SELECT v.id,`+eligibleVersionSQL+` AND r.corpus_id=$3 AND r.current_version_id=v.id,`+routedGenerationSQL("r.organization", "r.corpus_id")+`=$4
FROM unnest($2::text[]) AS req(version_id)
JOIN record_versions v ON v.organization=$1 AND v.id=req.version_id
JOIN records r ON (r.organization,r.id)=(v.organization,v.record_id)
ORDER BY v.id
FOR SHARE OF r,v`, org, checkIDs, op.CorpusID, g.ID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var vid string
			var eligible, routed bool
			if err = rows.Scan(&vid, &eligible, &routed); err != nil {
				rows.Close()
				return err
			}
			if !routed {
				rows.Close()
				return ErrGenerationChanged
			}
			eligibleByVersion[vid] = eligible
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		if len(eligibleByVersion) != len(checkIDs) {
			return notFound(pgx.ErrNoRows)
		}
	}

	targets := make(map[string]bool, len(op.Backfill.Spaces))
	for _, space := range op.Backfill.Spaces {
		targets[space] = true
	}

	var evalItems []backfill.BatchCoverItem
	evalSeen := make(map[string]struct{}, len(checkIDs))
	var allArtifacts []content.Embedding
	touchedVersionSet := make(map[string]struct{}, len(checkIDs))
	var touchedVersions []string

	for _, item := range items {
		if item.SkipCode != "" || !eligibleByVersion[item.VersionID] {
			continue
		}
		if item.Independent {
			if _, dup := evalSeen[item.VersionID]; dup {
				return content.ErrInvalid
			}
			evalSeen[item.VersionID] = struct{}{}
			if item.Segmentation.VersionID != item.VersionID || len(item.Artifacts) == 0 || len(op.Backfill.Spaces) == 0 || len(item.Segmentation.Segments) == 0 {
				return content.ErrInvalid
			}
			if content.PluginOfRecipe(item.Segmentation.Recipe) == "" {
				return content.ErrInvalid
			}
			segmentTargets := make(map[string]map[string]bool, len(item.Segmentation.Segments))
			for _, p := range item.Segmentation.Segments {
				segmentTargets[p.ID] = map[string]bool{}
			}
			for _, e := range item.Artifacts {
				covered, ok := segmentTargets[e.SegmentID]
				if e.Organization != org || e.VersionID != item.VersionID || e.SegmentationID != item.Segmentation.ID || !targets[e.SpaceID] || !g.Carries(e.SpaceID) || !ok {
					return content.ErrInvalid
				}
				covered[e.SpaceID] = true
			}
			for _, covered := range segmentTargets {
				for target := range targets {
					if !covered[target] {
						return content.ErrInvalid
					}
				}
			}
			evalItems = append(evalItems, item)
		} else {
			for _, e := range item.Artifacts {
				if e.Organization != org || e.VersionID != item.VersionID || !g.Carries(e.SpaceID) {
					return content.ErrInvalid
				}
			}
		}
		if len(item.Artifacts) > 0 {
			allArtifacts = append(allArtifacts, item.Artifacts...)
			if _, seen := touchedVersionSet[item.VersionID]; !seen {
				touchedVersionSet[item.VersionID] = struct{}{}
				touchedVersions = append(touchedVersions, item.VersionID)
			}
		}
	}

	if len(evalItems) > 0 {
		if err = coverBackfillEvaluationsBatch(ctx, tx, org, op, g, evalItems); err != nil {
			return err
		}
	}

	if len(allArtifacts) > 0 {
		if _, err = insertCompactCoverageBatch(ctx, tx, org, g, allArtifacts); err != nil {
			return err
		}
		slices.Sort(touchedVersions)
		if _, err = tx.Exec(ctx, markRoutingVersionsSQL, org, touchedVersions); err != nil {
			return err
		}
	}

	counters := map[string]int64{}
	maxVersionID := max(op.Backfill.Checkpoint, resumeAfter)
	countedVersions := make(map[string]struct{}, len(items))
	for _, item := range items {
		if item.VersionID <= op.Backfill.Checkpoint {
			continue
		}
		if _, seen := countedVersions[item.VersionID]; seen {
			continue
		}
		countedVersions[item.VersionID] = struct{}{}
		if item.VersionID > maxVersionID {
			maxVersionID = item.VersionID
		}
		switch {
		case item.SkipCode != "":
			counters["versions_skipped"]++
			counters["skipped_"+item.SkipCode]++
		case !eligibleByVersion[item.VersionID]:
			counters["versions_skipped"]++
			counters["skipped_"+backfill.SkipUnavailable]++
		default:
			counters["versions_done"]++
			if item.Independent {
				counters["segments"] += int64(len(item.Segmentation.Segments))
			} else {
				segs := make(map[string]struct{}, len(item.Artifacts))
				for _, e := range item.Artifacts {
					segs[e.SegmentID] = struct{}{}
				}
				counters["segments"] += int64(len(segs))
			}
		}
	}
	if maxVersionID > op.Backfill.Checkpoint {
		if err = advance(ctx, tx, org, id, maxVersionID, counters); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func coverBackfillEvaluationsBatch(ctx context.Context, tx pgx.Tx, org string, op operations.Operation, g content.Generation, evalItems []backfill.BatchCoverItem) error {
	evalVersionIDs := make([]string, len(evalItems))
	evalSegIDs := make([]string, len(evalItems))
	for i, item := range evalItems {
		evalVersionIDs[i] = item.VersionID
		evalSegIDs[i] = item.Segmentation.ID
	}

	// Validate scope ownership for every independent Version in one query.
	scopeRows, err := tx.Query(ctx, `SELECT scope.version_id,scope.plugin_id
FROM `+backfillScopeSQL("AND v.id=ANY($11::text[])")+` scope
WHERE scope.version_id=ANY($11::text[])`,
		org, op.CorpusID, g.ID, op.Backfill.AcceptedAfter, op.Backfill.AcceptedBefore, g.SpaceID, op.Backfill.Spaces, op.Backfill.RegistrationID, op.Backfill.PlanID, true, evalVersionIDs)
	if err != nil {
		return err
	}
	ownerByVersion := make(map[string]string, len(evalItems))
	for scopeRows.Next() {
		var vid, owner string
		if err = scopeRows.Scan(&vid, &owner); err != nil {
			scopeRows.Close()
			return err
		}
		ownerByVersion[vid] = owner
	}
	if err = scopeRows.Err(); err != nil {
		scopeRows.Close()
		return err
	}
	scopeRows.Close()
	for _, item := range evalItems {
		owner := ownerByVersion[item.VersionID]
		if owner == "" || owner != content.PluginOfRecipe(item.Segmentation.Recipe) {
			return backfill.ErrInvalid
		}
	}

	// Verify stored segmentation digests in one query.
	digestRows, err := tx.Query(ctx, `SELECT s.id,s.version_id,s.digest
FROM unnest($2::text[],$3::text[]) AS req(id,version_id)
JOIN segmentations s ON s.organization=$1 AND s.id=req.id AND s.version_id=req.version_id`, org, evalSegIDs, evalVersionIDs)
	if err != nil {
		return err
	}
	type segKey struct{ id, versionID string }
	digests := make(map[segKey]string, len(evalItems))
	for digestRows.Next() {
		var sid, vid, digest string
		if err = digestRows.Scan(&sid, &vid, &digest); err != nil {
			digestRows.Close()
			return err
		}
		digests[segKey{sid, vid}] = digest
	}
	if err = digestRows.Err(); err != nil {
		digestRows.Close()
		return err
	}
	digestRows.Close()
	type spaceOwner struct{ space, owner string }
	spaceOwnerSeen := map[spaceOwner]struct{}{}
	var spaceIDs, ownerIDs []string
	for _, item := range evalItems {
		digest, ok := digests[segKey{item.Segmentation.ID, item.VersionID}]
		if !ok {
			return pgx.ErrNoRows
		}
		if digest != content.SegmentationDigest(item.Segmentation) {
			return content.ErrConflict
		}
		owner := content.PluginOfRecipe(item.Segmentation.Recipe)
		for _, e := range item.Artifacts {
			pair := spaceOwner{e.SpaceID, owner}
			if _, seen := spaceOwnerSeen[pair]; !seen {
				spaceOwnerSeen[pair] = struct{}{}
				spaceIDs = append(spaceIDs, e.SpaceID)
				ownerIDs = append(ownerIDs, owner)
			}
		}
	}

	// Verify vector_spaces ownership in one query.
	var ownedCount int
	if err = tx.QueryRow(ctx, `SELECT count(*) FROM unnest($1::text[],$2::text[]) AS req(space_id,owner_plugin_id)
JOIN vector_spaces vs ON vs.id=req.space_id AND vs.owner_plugin_id=req.owner_plugin_id`, spaceIDs, ownerIDs).Scan(&ownedCount); err != nil {
		return err
	}
	if ownedCount != len(spaceIDs) {
		return content.ErrConflict
	}

	// ONE unnest bulk upsert into projection_coverage for all independent items.
	tag, err := tx.Exec(ctx, `INSERT INTO projection_coverage(organization,version_id,generation_id,segmentation_id,role)
SELECT $1,req.version_id,$2,req.segmentation_id,'evaluation'
FROM unnest($3::text[],$4::text[]) AS req(version_id,segmentation_id)
ORDER BY req.version_id
ON CONFLICT(organization,version_id,generation_id,plugin_id) DO UPDATE
SET segmentation_id=EXCLUDED.segmentation_id
WHERE NOT `+effectiveCoverageSQL("projection_coverage")+` OR projection_coverage.segmentation_id=EXCLUDED.segmentation_id`,
		org, g.ID, evalVersionIDs, evalSegIDs)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != int64(len(evalItems)) {
		return content.ErrConflict
	}
	return nil
}

// CoverBackfill records the target vectors of one Version, with no journal
// event, and moves the checkpoint past it.
func (s BackfillStore) CoverBackfill(ctx context.Context, org, id string, g content.Generation, versionID string, artifacts []content.Embedding) error {
	tx, err := database(ctx, s.Pool).Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockProjectionRouting(ctx, tx); err != nil {
		return err
	}
	op, err := runningBackfill(ctx, tx, org, id)
	if err != nil {
		return err
	}
	var eligible, routed bool
	err = tx.QueryRow(ctx, `SELECT `+eligibleVersionSQL+` AND r.corpus_id=$3 AND r.current_version_id=v.id,`+routedGenerationSQL("r.organization", "r.corpus_id")+`=$4
FROM record_versions v JOIN records r ON (r.organization,r.id)=(v.organization,v.record_id) WHERE v.organization=$1 AND v.id=$2 FOR SHARE OF r,v`, org, versionID, op.CorpusID, g.ID).Scan(&eligible, &routed)
	if err != nil {
		return notFound(err)
	}
	if !routed {
		// A rebuild routed another generation meanwhile: the next step fills
		// that one.
		return ErrGenerationChanged
	}
	segments := map[string]bool{}
	if eligible {
		groups := map[string][]content.Embedding{}
		for _, e := range artifacts {
			if e.Organization != org || e.VersionID != versionID || !g.Carries(e.SpaceID) {
				return content.ErrInvalid
			}
			groups[e.SegmentationID] = append(groups[e.SegmentationID], e)
			segments[e.SegmentID] = true
		}
		for segmentationID, group := range groups {
			seg := content.Segmentation{ID: segmentationID, VersionID: versionID}
			for _, e := range group {
				seg.Segments = append(seg.Segments, content.Segment{ID: e.SegmentID})
			}
			if _, err = insertEmbeddingCoverage(ctx, tx, org, seg, g, group); err != nil {
				return err
			}
		}
	}
	counters := map[string]int64{"versions_done": 1, "segments": int64(len(segments))}
	if !eligible {
		// Withdrawn or superseded meanwhile; search no longer serves it.
		counters = map[string]int64{"versions_skipped": 1, "skipped_" + backfill.SkipUnavailable: 1}
	}
	if err = advance(ctx, tx, org, id, versionID, counters); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// CoverBackfillEvaluation records one independent owner's projection and
// target vectors, then advances the backfill checkpoint in the same
// transaction. The external projection writes happen before this database
// fence and are idempotent on retry.
func (s BackfillStore) CoverBackfillEvaluation(ctx context.Context, org, id string, g content.Generation, versionID string, seg content.Segmentation, artifacts []content.Embedding) error {
	tx, err := database(ctx, s.Pool).Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockProjectionRouting(ctx, tx); err != nil {
		return err
	}
	op, err := runningBackfill(ctx, tx, org, id)
	if err != nil {
		return err
	}
	var eligible, routed bool
	err = tx.QueryRow(ctx, `SELECT `+eligibleVersionSQL+` AND r.corpus_id=$3 AND r.current_version_id=v.id,`+routedGenerationSQL("r.organization", "r.corpus_id")+`=$4
FROM record_versions v JOIN records r ON (r.organization,r.id)=(v.organization,v.record_id) WHERE v.organization=$1 AND v.id=$2 FOR SHARE OF r,v`, org, versionID, op.CorpusID, g.ID).Scan(&eligible, &routed)
	if err != nil {
		return notFound(err)
	}
	if !routed {
		return ErrGenerationChanged
	}
	if eligible {
		if seg.VersionID != versionID {
			return content.ErrInvalid
		}
		var owner string
		err = tx.QueryRow(ctx, `SELECT scope.plugin_id
FROM `+backfillScopeSQL("AND v.id=$11")+` scope
WHERE scope.version_id=$11`, org, op.CorpusID, g.ID, op.Backfill.AcceptedAfter, op.Backfill.AcceptedBefore, g.SpaceID, op.Backfill.Spaces, op.Backfill.RegistrationID, op.Backfill.PlanID, true, versionID).Scan(&owner)
		if errors.Is(err, pgx.ErrNoRows) {
			return backfill.ErrInvalid
		}
		if err != nil {
			return err
		}
		if owner == "" || owner != content.PluginOfRecipe(seg.Recipe) {
			return backfill.ErrInvalid
		}
		if len(artifacts) == 0 {
			return content.ErrInvalid
		}
		if len(op.Backfill.Spaces) == 0 || len(seg.Segments) == 0 {
			return content.ErrInvalid
		}
		targets := make(map[string]bool, len(op.Backfill.Spaces))
		for _, space := range op.Backfill.Spaces {
			targets[space] = true
		}
		segmentTargets := make(map[string]map[string]bool, len(seg.Segments))
		for _, p := range seg.Segments {
			segmentTargets[p.ID] = map[string]bool{}
		}
		for _, e := range artifacts {
			covered, ok := segmentTargets[e.SegmentID]
			if e.Organization != org || e.VersionID != versionID || e.SegmentationID != seg.ID || !targets[e.SpaceID] || !ok {
				return content.ErrInvalid
			}
			covered[e.SpaceID] = true
		}
		for _, covered := range segmentTargets {
			for target := range targets {
				if !covered[target] {
					return content.ErrInvalid
				}
			}
		}
		if err = coverOwnerProjection(ctx, tx, org, g, seg, artifacts); err != nil {
			return err
		}
	}
	counters := map[string]int64{"versions_done": 1, "segments": int64(len(seg.Segments))}
	if !eligible {
		counters = map[string]int64{"versions_skipped": 1, "skipped_" + backfill.SkipUnavailable: 1}
	}
	if err = advance(ctx, tx, org, id, versionID, counters); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// advance moves a backfill's checkpoint and adds to its counters.
func advance(ctx context.Context, tx pgx.Tx, org, id, versionID string, counters map[string]int64) error {
	tag, err := tx.Exec(ctx, `UPDATE backfills SET checkpoint=$3 WHERE organization=$1 AND operation_id=$2 AND checkpoint<$3`, org, id, versionID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 || len(counters) == 0 {
		return nil
	}
	return addCounters(ctx, tx, org, id, counters)
}

// AdvanceBackfillCheckpoint commits a scanned range with no candidate outcomes.
func (s BackfillStore) AdvanceBackfillCheckpoint(ctx context.Context, org, id string, g content.Generation, resumeAfter string) error {
	return s.CoverBackfillBatch(ctx, org, id, g, nil, resumeAfter)
}

// SkipBackfill moves the checkpoint past a Version the backfill cannot fill.
func (s BackfillStore) SkipBackfill(ctx context.Context, org, id, versionID, code string) error {
	tx, err := database(ctx, s.Pool).Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err = runningBackfill(ctx, tx, org, id); err != nil {
		return err
	}
	if err = advance(ctx, tx, org, id, versionID, map[string]int64{"versions_skipped": 1, "skipped_" + code: 1}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// CompleteBackfill records a backfill's success; its result names the
// generation it filled.
func (s BackfillStore) CompleteBackfill(ctx context.Context, org, id, generationID string) error {
	err := retryJournalWrite(ctx, "CompleteBackfill", func(ctx context.Context) error {
		return s.completeBackfillAttempt(ctx, org, id, generationID)
	})
	return err
}

func (s BackfillStore) completeBackfillAttempt(ctx context.Context, org, id, generationID string) error {
	tx, err := database(ctx, s.Pool).Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockJournal(ctx, tx, org); err != nil {
		return err
	}
	op, err := lockOperation(ctx, tx, org, id)
	if err != nil {
		return err
	}
	if op.State == operations.StatePaused || op.State == operations.StateCancelRequested {
		return operations.ErrNotRunning
	}
	if op.State != operations.StateRunning {
		return tx.Commit(ctx)
	}
	result, _ := json.Marshal(map[string]string{"projection_generation_id": generationID})
	if err = succeed(ctx, tx, op, result); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// FailBackfill records a terminal failure of a queued or running backfill.
func (s BackfillStore) FailBackfill(ctx context.Context, org, id string, failure operations.Error) error {
	err := retryJournalWrite(ctx, "FailBackfill", func(ctx context.Context) error {
		return s.failBackfillAttempt(ctx, org, id, failure)
	})
	return err
}

func (s BackfillStore) failBackfillAttempt(ctx context.Context, org, id string, failure operations.Error) error {
	tx, err := database(ctx, s.Pool).Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockJournal(ctx, tx, org); err != nil {
		return err
	}
	op, err := lockOperation(ctx, tx, org, id)
	if err != nil {
		return err
	}
	// Keep the existing workflow and pin alive when an operator won the
	// lifecycle race. A later step waits for resume or confirms cancellation.
	if op.State == operations.StatePaused || op.State == operations.StateCancelRequested {
		return operations.ErrNotRunning
	}
	if op.State != operations.StateQueued && op.State != operations.StateRunning {
		return tx.Commit(ctx)
	}
	if err = failOperation(ctx, tx, op, failure); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// backfillOf decodes the backfill columns of an Operation row.
func backfillOf(raw []byte) (*operations.Backfill, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var row struct {
		Registration   string                      `json:"registration_id"`
		Spaces         []string                    `json:"spaces"`
		AcceptedAfter  *time.Time                  `json:"accepted_after"`
		AcceptedBefore *time.Time                  `json:"accepted_before"`
		Plan           *string                     `json:"plan_id"`
		Checkpoint     string                      `json:"checkpoint"`
		Estimate       operations.BackfillEstimate `json:"estimate"`
	}
	if err := json.Unmarshal(raw, &row); err != nil {
		return nil, err
	}
	b := &operations.Backfill{RegistrationID: row.Registration, Spaces: row.Spaces, AcceptedAfter: row.AcceptedAfter, AcceptedBefore: row.AcceptedBefore, Checkpoint: row.Checkpoint, Estimate: row.Estimate}
	if row.Plan != nil {
		b.PlanID = *row.Plan
	}
	return b, nil
}

var (
	_ backfill.Store         = BackfillStore{}
	_ backfill.RunStore      = BackfillStore{}
	_ backfill.BatchRunStore = BackfillStore{}
)

// BackfillStore persists backfill checkpoints, coverage and space promotion.
type BackfillStore struct{ Pool *pgxpool.Pool }
