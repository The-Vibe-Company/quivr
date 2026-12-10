package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// Generation identity and projection flags remain on the original row. Only
// routing settings are overlaid by a single active epoch. Predicates on id and
// organization push down to the original indexes; no JSON row conversion or
// chain of historical epochs is involved.
const effectiveGenerationsSQL = `(SELECT g.id,
 g.collection,
 g.profile_version,
 g.active,
 COALESCE((SELECT o.space_id FROM routing_generation_settings o WHERE o.generation_id=g.id AND o.epoch=(SELECT epoch FROM routing_switch_state WHERE singleton)),g.space_id) AS space_id,
 g.organization,
 g.corpus_id,
 g.retrieval,
 g.retrieval_version,
 g.source_namespace_projected,
 COALESCE((SELECT o.spaces FROM routing_generation_settings o WHERE o.generation_id=g.id AND o.epoch=(SELECT epoch FROM routing_switch_state WHERE singleton)),g.spaces) AS spaces,
 g.spaces_projected,
 g.default_until,
 COALESCE((SELECT o.ingestion_routing FROM routing_generation_settings o WHERE o.generation_id=g.id AND o.epoch=(SELECT epoch FROM routing_switch_state WHERE singleton)),g.ingestion_routing) AS ingestion_routing,
 COALESCE((SELECT o.coverage_routed FROM routing_generation_settings o WHERE o.generation_id=g.id AND o.epoch=(SELECT epoch FROM routing_switch_state WHERE singleton)),g.coverage_routed) AS coverage_routed,
 g.metadata_projected,
 g.item_keywords_projected,
 g.modality_projected,
 g.persons_projected FROM projection_generations g)`

const markRoutingRecordsSQL = `INSERT INTO routing_dirty_records(epoch,organization,record_id)
 SELECT o.id,k.organization,k.record_id FROM routing_operations o
 CROSS JOIN (SELECT DISTINCT organization,record_id FROM unnest($1::text[],$2::text[]) k(organization,record_id)) k
 WHERE o.observing ORDER BY o.id,k.organization,k.record_id
 ON CONFLICT(epoch,organization,record_id) DO UPDATE SET revision=routing_dirty_records.revision+1`

// Canonical publication holds the shared routing fence. Routing's own dirty
// reconciliation also uses markRoutingRecordsSQL but does not publish content;
// keep that unfenced caller outside rebuild observation.
const markObservedRecordsSQL = `WITH rebuild_dirty AS (` + markRebuildRecordsSQL + `) ` + markRoutingRecordsSQL

func markRoutingVersion(ctx context.Context, tx pgx.Tx, org, id string) error {
	_, err := tx.Exec(ctx, `WITH rebuild_dirty AS (`+markRebuildVersionSQL+`) `+`INSERT INTO routing_dirty_records(epoch,organization,record_id)
 SELECT o.id,v.organization,v.record_id FROM routing_operations o,record_versions v
 WHERE o.observing AND v.organization=$1 AND v.id=$2
 ON CONFLICT(epoch,organization,record_id) DO UPDATE SET revision=routing_dirty_records.revision+1`, org, id)
	return err
}

// markRoutingVersionsExcludingRebuild marks observing routing operations and
// any other running rebuild Operations for a batch of Versions covered by
// excludeOpID. For excludeOpID itself, only pre-existing dirty ledger rows are
// returned to unchecked so validation can clear covered gaps without inserting
// fresh self-poisoning dirty rows for unscanned Records. All affected dirty
// rows across self and other Operations are processed in one consistent
// (organization, operation_id, record_id) order to prevent concurrent rebuild
// deadlocks.
func markRoutingVersionsExcludingRebuild(ctx context.Context, tx pgx.Tx, org string, versionIDs []string, excludeOpID string) error {
	if len(versionIDs) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `WITH target_records AS MATERIALIZED (
 SELECT DISTINCT v.organization,r.corpus_id,v.record_id,COALESCE(r.current_version_id,'') AS current_version_id
 FROM record_versions v
 JOIN records r ON (r.organization,r.id)=(v.organization,v.record_id)
 WHERE v.organization=$1 AND v.id=ANY($2::text[])
 ORDER BY v.record_id
),
rebuild_dirty AS (
 INSERT INTO projection_rebuild_dirty_records(organization,operation_id,record_id,version_id)
 SELECT t.organization,s.operation_id,t.record_id,t.current_version_id
 FROM target_records t
 JOIN projection_rebuild_validation s ON (s.organization,s.corpus_id)=(t.organization,t.corpus_id)
 JOIN operations o ON (o.organization,o.id)=(s.organization,s.operation_id) AND o.state='running'
 WHERE s.operation_id<>$3
    OR EXISTS(
     SELECT 1 FROM projection_rebuild_dirty_records existing
     WHERE existing.organization=t.organization
       AND existing.operation_id=s.operation_id
       AND existing.record_id=t.record_id
    )
 ORDER BY t.organization,s.operation_id,t.record_id
 ON CONFLICT(organization,operation_id,record_id) DO UPDATE SET
  version_id=EXCLUDED.version_id,
  revision=projection_rebuild_dirty_records.revision+1,
  checked=false
)
INSERT INTO routing_dirty_records(epoch,organization,record_id)
SELECT o.id,t.organization,t.record_id
FROM routing_operations o
CROSS JOIN target_records t
WHERE o.observing
ORDER BY o.id,t.organization,t.record_id
ON CONFLICT(epoch,organization,record_id) DO UPDATE SET revision=routing_dirty_records.revision+1`, org, versionIDs, excludeOpID)
	return err
}

func markRoutingCorpus(ctx context.Context, tx pgx.Tx, org, id string) error {
	_, err := tx.Exec(ctx, `INSERT INTO routing_dirty_corpora(epoch,organization,corpus_id)
 SELECT id,$1,$2 FROM routing_operations WHERE observing
 ON CONFLICT(epoch,organization,corpus_id) DO UPDATE SET cursor_record='',revision=routing_dirty_corpora.revision+1`, org, id)
	return err
}

func markRoutingGeneration(ctx context.Context, tx pgx.Tx, id string) error {
	_, err := tx.Exec(ctx, `INSERT INTO routing_dirty_generations(epoch,generation_id) SELECT id,$1 FROM routing_operations WHERE observing ON CONFLICT DO NOTHING`, id)
	return err
}

// Before changing one generation, fold its current overlay into its base row.
// This keeps ordinary carry/startup mutations from hiding a prior promotion.
func materializeRoutingGeneration(ctx context.Context, tx pgx.Tx, id string) error {
	_, err := tx.Exec(ctx, `UPDATE projection_generations g SET space_id=o.space_id,spaces=o.spaces,ingestion_routing=o.ingestion_routing,coverage_routed=o.coverage_routed
 FROM routing_generation_settings o,routing_switch_state st WHERE st.singleton AND o.epoch=st.epoch AND o.generation_id=g.id AND g.id=$1`, id)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `DELETE FROM routing_generation_settings o USING routing_switch_state st WHERE st.singleton AND o.epoch=st.epoch AND o.generation_id=$1`, id); err != nil {
		return err
	}
	return markRoutingGeneration(ctx, tx, id)
}

// effectiveServingSQL selects the preferred owner by accepted source format.
// A rollback gap keeps its exact outgoing owner until complete recovery removes
// the gap. Stored roles describe only generations without routing metadata.
func effectiveServingSQL(pc, generation string) string {
	record := `(SELECT record_id FROM record_versions WHERE organization=` + pc + `.organization AND id=` + pc + `.version_id)`
	source := `(SELECT COALESCE(` + generation + `.ingestion_routing->'routes'->>COALESCE(NULLIF(ar.source_media_type,''),'text/plain'),` + generation + `.ingestion_routing->>'default','')
 FROM record_versions rv JOIN accepted_revisions ar ON (ar.organization,ar.record_id,ar.slot)=(rv.organization,rv.record_id,rv.slot)
 WHERE rv.organization=` + pc + `.organization AND rv.id=` + pc + `.version_id)`
	gap := `(SELECT NULLIF(gap.fallback_owner,'') FROM routing_coverage_gaps gap JOIN routing_switch_state st ON st.singleton AND st.epoch=gap.epoch
 WHERE gap.organization=` + pc + `.organization AND gap.record_id=` + record + ` AND gap.version_id=` + pc + `.version_id)`
	return servingOwnerSQL(pc, generation, gap, source)
}

// servingOwnerSQL is the serving decision of effectiveServingSQL for a gap
// owner and accepted-source owner already resolved as SQL expressions.
func servingOwnerSQL(pc, generation, gapOwner, sourceOwner string) string {
	return `(` + generation + `.coverage_routed=false AND ` + pc + `.role='served' OR ` + generation + `.coverage_routed=true AND ` + pc + `.plugin_id=COALESCE(
 ` + gapOwner + `,
 ` + sourceOwner + `))`
}

// resolvedRoutingSQL lists, for hydration row r (alias r of the joined
// Version v), the routing facts effectiveServingSQL and selectedVectorSpaceSQL
// would otherwise probe again per coverage row: the Record's rollback gap for
// this Version (gap_owner and gap_space, NULL without one) and its accepted
// revision (accepted, title and source_media_type). Hydration seeks the
// accepted revision once for both its title and the serving decision. The gap
// is one primary-key probe, made only when the batch's Organization has gaps
// in the current epoch (gaps.epoch from gapsSQL, NULL otherwise). A recheck
// without a response resolves them only for the served, coverage-routed rows
// that read them.
func resolvedRoutingSQL(response bool) (columns, joins string) {
	gate, acceptedAt := "", ",ar.accepted_at"
	if !response {
		gate = `g.coverage_routed AND c.evaluation_plugin='' AND `
		acceptedAt = ""
	}
	columns = `,gap.gap_owner,gap.gap_space,ar.record_id IS NOT NULL AS accepted,ar.title,ar.source_media_type` + acceptedAt
	joins = `
LEFT JOIN LATERAL (SELECT gap.fallback_owner AS gap_owner,gap.fallback_space AS gap_space FROM routing_coverage_gaps gap
 WHERE c.evaluation_plugin='' AND ` + gate + `(gap.epoch,gap.organization,gap.record_id)=(gaps.epoch,c.organization,v.record_id) AND gap.version_id=sg.version_id) gap ON true
LEFT JOIN LATERAL (SELECT ar.organization,ar.record_id,ar.slot,ar.title,ar.source_media_type` + acceptedAt + ` FROM accepted_revisions ar
 WHERE ` + gate + `(ar.organization,ar.record_id,ar.slot)>=(c.organization,v.record_id,v.slot)
 ORDER BY ar.organization,ar.record_id,ar.slot LIMIT 1) ar ON (ar.organization,ar.record_id,ar.slot)=(c.organization,v.record_id,v.slot)`
	return columns, joins
}

// gapsSQL is the current routing epoch when an Organization of the hydration
// candidates has a rollback gap in it, and no row otherwise, so batches
// without one skip every per-candidate gap probe.
const gapsSQL = `gaps AS MATERIALIZED (
 SELECT st.epoch FROM routing_switch_state st WHERE st.singleton AND EXISTS(SELECT FROM routing_coverage_gaps gap
 WHERE gap.epoch=st.epoch AND gap.organization IN (SELECT DISTINCT organization FROM candidates))
)`

// resolvedServingSQL is effectiveServingSQL for a row of resolvedRoutingSQL.
func resolvedServingSQL(pc, generation, row string) string {
	return servingOwnerSQL(pc, generation, `NULLIF(`+row+`.gap_owner,'')`,
		`CASE WHEN `+row+`.accepted THEN COALESCE(`+generation+`.ingestion_routing->'routes'->>COALESCE(NULLIF(`+row+`.source_media_type,''),'text/plain'),`+generation+`.ingestion_routing->>'default','') END`)
}

func effectiveCoverageSQL(pc string) string {
	return `EXISTS(SELECT FROM ` + effectiveGenerationsSQL + ` selected_generation WHERE selected_generation.id=` + pc + `.generation_id AND ` + effectiveServingSQL(pc, "selected_generation") + `)`
}

// A retained rollback projection is tied to its original named vector space,
// even when a later command changes that owner's preferred model.
func selectedVectorSpaceSQL(pc, generation string) string {
	record := `(SELECT record_id FROM record_versions WHERE organization=` + pc + `.organization AND id=` + pc + `.version_id)`
	return `COALESCE((SELECT NULLIF(gap.fallback_space,'') FROM routing_coverage_gaps gap JOIN routing_switch_state st ON st.singleton AND st.epoch=gap.epoch
 WHERE gap.organization=` + pc + `.organization AND gap.version_id=` + pc + `.version_id AND gap.record_id=` + record + ` AND gap.fallback_owner=` + pc + `.plugin_id),
 (SELECT sp->>'id' FROM jsonb_array_elements(` + generation + `.spaces) sp WHERE sp->>'owner_plugin_id'=` + pc + `.plugin_id AND sp->>'role'='served' LIMIT 1),` + generation + `.space_id)`
}

// servedSpacesSQL maps each owner plugin of generation g to the id of its
// first served space, the space selectedVectorSpaceSQL's array scan selects,
// so hydration resolves it once per generation rather than once per hit.
const servedSpacesSQL = `(SELECT jsonb_object_agg(first.owner,first.id) FROM (
 SELECT DISTINCT ON (sp.value->>'owner_plugin_id') sp.value->>'owner_plugin_id' AS owner,sp.value->'id' AS id
 FROM jsonb_array_elements(CASE WHEN jsonb_typeof(g.spaces)='array' THEN g.spaces END) WITH ORDINALITY sp
 WHERE sp.value->>'role'='served' AND sp.value->>'owner_plugin_id' IS NOT NULL
 ORDER BY sp.value->>'owner_plugin_id',sp.ordinality) first)`

// resolvedVectorSpaceSQL is selectedVectorSpaceSQL for a row of
// resolvedRoutingSQL and a generation carrying served_spaces (servedSpacesSQL).
func resolvedVectorSpaceSQL(pc, generation, row string) string {
	return `COALESCE(CASE WHEN ` + row + `.gap_owner=` + pc + `.plugin_id THEN NULLIF(` + row + `.gap_space,'') END,
 ` + generation + `.served_spaces->>` + pc + `.plugin_id,` + generation + `.space_id)`
}
