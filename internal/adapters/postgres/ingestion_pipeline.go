package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/jackc/pgx/v5"
)

// Read committed takes the guard statement's snapshot after the separate
// journal fence statements have finished, including any preceding commit.
var ingestionPipelineGuardSQL = `SELECT i.n,r.id,r.corpus_id,coalesce(r.desired_version_id,''),` + recordGoneSQL + `,v.quarantined,v.baseline_ready,` + eligibleVersionSQL + `,
 i.generation_id=` + routedGenerationSQL("r.organization", "r.corpus_id") + `,
 (SELECT digest FROM segmentations WHERE organization=$1 AND id=i.segmentation_id AND version_id=i.version_id),
 (SELECT coalesce(nullif(ar.source_media_type,''),'text/plain') FROM accepted_revisions ar WHERE (ar.organization,ar.record_id,ar.slot)=(v.organization,v.record_id,v.slot)),
 g.ingestion_routing,g.space_id,g.spaces,
 EXISTS(SELECT 1 FROM change_events WHERE organization=$1 AND event_id=i.event_id),
 CASE WHEN i.is_vector THEN EXISTS(` + pipelineGuardLateral(ingestionEvaluationTargetsSQL, "i.plan_id", "i.owner") + `) ELSE false END
 FROM unnest($2::text[],$3::text[],$4::text[],$5::text[],$6::text[],$7::text[],$8::bool[])
 WITH ORDINALITY i(version_id,generation_id,segmentation_id,event_id,plan_id,owner,is_vector,n)
 JOIN record_versions v ON (v.organization,v.id)=($1,i.version_id)
 JOIN records r ON (r.organization,r.id)=(v.organization,v.record_id)
 LEFT JOIN ` + effectiveGenerationsSQL + ` g ON g.id=i.generation_id
 WHERE v.id=ANY($2::text[])
 ORDER BY i.n FOR UPDATE OF r,v`

var ingestionPipelineReceiptSQL = `SELECT i.n,rc.state,
 (SELECT digest FROM accepted_revisions WHERE organization=$1 AND record_id=i.record_id AND slot=i.slot),
 CASE WHEN i.pinned THEN (` + pipelineGuardLateral(pinnedOwnerServesSQL, "i.plan_id", "") + `) ELSE true END
 FROM unnest($2::bigint[],$3::text[],$4::text[],$5::text[],$6::text[],$7::text[],$8::bool[])
 i(n,receipt_id,record_id,slot,version_id,plan_id,pinned)
 JOIN ingestion_receipts rc ON (rc.organization,rc.id)=($1,i.receipt_id)
 ORDER BY i.n FOR UPDATE OF rc`

var ingestionPipelineRecipeSQL = `SELECT i.n,recipe.*
 FROM unnest($2::bigint[],$3::text[],$4::text[]) i(n,version_id,generation_id)
 CROSS JOIN LATERAL (` + pipelineGuardLateral(currentServingRecipeSQL, "i.generation_id", "") + `) recipe`

// Bind the same guard queries used by the single-member path to a member of
// the input relation. $1 remains the shared organization parameter.
func pipelineGuardLateral(query, third, fourth string) string {
	return strings.NewReplacer("$2", "i.version_id", "$3", third, "$4", fourth).Replace(query)
}

type pipelineRecipeRow struct {
	pgx.Rows
	ordinal *int
}

func (r pipelineRecipeRow) Scan(dest ...any) error {
	return r.Rows.Scan(append([]any{r.ordinal}, dest...)...)
}

type ingestionPipelineGuard struct {
	record, corpus, desired                             string
	gone, quarantined, ready, eligible, active, emitted bool
	digest, source                                      *string
	routing, spaces                                     []byte
	primary                                             string
	receipt                                             string
	reserved                                            *string
	serves                                              bool
	recipe                                              string
	evaluations                                         bool
}

// pipeline handles only the ordinary served case. Any exceptional member
// leaves the whole group to the existing finishes under the same fence,
// before allocating events or sending mutable writes. When preReads is non-nil,
// its statements (staged publication writes or compact coverage upserts) run
// ahead of the journal fence in the same pgx.Batch exchange.
func (group *journalGroup) pipeline(ctx context.Context, tx pgx.Tx, preReads *pgx.Batch, afterPreReads func()) (bool, error) {
	n := len(group.entries)
	versions := make([]string, 0, n)
	generations := make([]string, 0, n)
	segmentations := make([]string, 0, n)
	events := make([]string, 0, n)
	plans := make([]string, 0, n)
	owners := make([]string, 0, n)
	vectors := make([]bool, 0, n)
	var receiptOrdinals, recipeOrdinals []int
	var receipts, records, slots, receiptVersions, receiptPlans, recipeVersions, recipeGenerations []string
	var receiptPinned []bool
	for i, e := range group.entries {
		if e.Kind != content.CommitPublication && e.Kind != content.CommitBaseline && e.Kind != content.CommitVectors {
			return false, lockJournal(ctx, tx, group.organization)
		}
		seg, g := pipelineProjection(e)
		versions = append(versions, seg.VersionID)
		generations = append(generations, g.ID)
		segmentations = append(segmentations, seg.ID)
		owners = append(owners, content.PluginOfRecipe(seg.Recipe))
		isVector := e.Kind == content.CommitVectors
		vectors = append(vectors, isVector)
		emittedID := ""
		if isVector {
			mutation := content.StableID("enrichment", seg.ID, g.ID)
			emittedID = eventID(eventInput{Organization: group.organization, Kind: "record.enrichment_available", Resource: "record", MutationID: mutation})
		}
		events = append(events, emittedID)
		w, pinned := plugins.WorkOf(e.Context)
		plan := ""
		if pinned {
			plan = w.Plan
		}
		plans = append(plans, plan)
		checkRecipe := pinned && w.Kind == plugins.WorkIngestion && !isVector
		if e.Kind == content.CommitPublication {
			work := e.Publication.Work
			receiptOrdinals = append(receiptOrdinals, i+1)
			receipts = append(receipts, work.ReceiptID)
			records = append(records, work.RecordID)
			slots = append(slots, work.Slot)
			receiptVersions = append(receiptVersions, seg.VersionID)
			receiptPlans = append(receiptPlans, plan)
			receiptPinned = append(receiptPinned, checkRecipe)
		}
		if checkRecipe {
			recipeOrdinals = append(recipeOrdinals, i+1)
			recipeVersions = append(recipeVersions, seg.VersionID)
			recipeGenerations = append(recipeGenerations, g.ID)
		}
	}

	// commitJournalGroup already acquired lockProjectionRoutingSQL in Exchange 1,
	// so only the legacy organization_journals fence statements are needed here.
	reads := preReads
	if reads == nil {
		reads = &pgx.Batch{}
	}
	for _, q := range journalBatch(group.organization).QueuedQueries {
		if q.SQL == lockProjectionRoutingSQL {
			continue
		}
		reads.Queue(q.SQL, q.Arguments...)
	}
	guards := make([]ingestionPipelineGuard, n)
	reads.Queue(ingestionPipelineGuardSQL, group.organization, versions, generations, segmentations, events, plans, owners, vectors).Query(func(rows pgx.Rows) error {
		var found int
		for rows.Next() {
			var ordinal int
			var guard ingestionPipelineGuard
			if err := rows.Scan(&ordinal, &guard.record, &guard.corpus, &guard.desired, &guard.gone, &guard.quarantined, &guard.ready, &guard.eligible, &guard.active, &guard.digest, &guard.source, &guard.routing, &guard.primary, &guard.spaces, &guard.emitted, &guard.evaluations); err != nil {
				return err
			}
			guards[ordinal-1] = guard
			found++
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if found != len(guards) {
			return pgx.ErrNoRows
		}
		return nil
	})
	if len(receipts) > 0 {
		reads.Queue(ingestionPipelineReceiptSQL, group.organization, receiptOrdinals, receipts, records, slots, receiptVersions, receiptPlans, receiptPinned).Query(func(rows pgx.Rows) error {
			var found int
			for rows.Next() {
				var ordinal int
				var receipt string
				var reserved *string
				var serves *bool
				if err := rows.Scan(&ordinal, &receipt, &reserved, &serves); err != nil {
					return err
				}
				if serves == nil {
					return pgx.ErrNoRows
				}
				guard := &guards[ordinal-1]
				guard.receipt, guard.reserved, guard.serves = receipt, reserved, *serves
				found++
			}
			if err := rows.Err(); err != nil {
				return err
			}
			if found != len(receipts) {
				return pgx.ErrNoRows
			}
			return nil
		})
	}
	if len(recipeOrdinals) > 0 {
		reads.Queue(ingestionPipelineRecipeSQL, group.organization, recipeOrdinals, recipeVersions, recipeGenerations).Query(func(rows pgx.Rows) error {
			for rows.Next() {
				var ordinal int
				if err := rows.Scan(&ordinal, nil, nil, nil, nil, nil, nil, nil, nil, nil); err != nil {
					return err
				}
				_, g := pipelineProjection(group.entries[ordinal-1])
				recipe, err := scanServingRecipe(pipelineRecipeRow{rows, &ordinal}, g)
				if err != nil {
					return err
				}
				guards[ordinal-1].recipe = recipe
			}
			return rows.Err()
		})
	}
	if err := tx.SendBatch(ctx, reads).Close(); err != nil {
		return false, err
	}
	if afterPreReads != nil {
		afterPreReads()
	}
	var lastRoutingRaw []byte
	var lastRouting *content.IngestionRouting
	var hasLastRouting bool
	var lastSpacesRaw []byte
	var lastSpaces []content.GenerationSpace
	var hasLastSpaces bool
	for i, e := range group.entries {
		guard := guards[i]
		seg, g := pipelineProjection(e)
		digest, cached := group.digests[seg.ID]
		if !cached {
			digest = content.SegmentationDigest(seg)
		}
		if guard.record != e.RecordID || guard.gone || guard.quarantined || !guard.active || guard.digest == nil || *guard.digest != digest || guard.source == nil {
			return false, nil
		}
		if len(guard.routing) > 0 {
			if hasLastRouting && bytes.Equal(guard.routing, lastRoutingRaw) {
				g.IngestionRouting = lastRouting
			} else {
				var parsed *content.IngestionRouting
				if err := json.Unmarshal(guard.routing, &parsed); err != nil {
					return false, err
				}
				lastRoutingRaw = guard.routing
				lastRouting = parsed
				hasLastRouting = true
				g.IngestionRouting = parsed
			}
		}
		owner := content.PluginOfRecipe(seg.Recipe)
		if g.IngestionRouting != nil && g.IngestionRouting.For(*guard.source) != "" && g.IngestionRouting.For(*guard.source) != owner {
			return false, nil
		}
		if guard.recipe != "" && content.PluginOfRecipe(guard.recipe) == owner && guard.recipe != seg.Recipe {
			return false, nil
		}
		if e.Kind == content.CommitPublication && (guard.receipt == "resolved" || guard.reserved == nil || *guard.reserved != e.Publication.Work.Digest || !guard.serves) {
			return false, nil
		}
		if e.Kind == content.CommitVectors {
			current := content.Generation{SpaceID: guard.primary}
			if hasLastSpaces && bytes.Equal(guard.spaces, lastSpacesRaw) {
				current.Spaces = lastSpaces
			} else {
				var err error
				if current.Spaces, err = scanSpaces(guard.spaces); err != nil {
					return false, err
				}
				lastSpacesRaw = guard.spaces
				lastSpaces = current.Spaces
				hasLastSpaces = true
			}
			if !guard.eligible || !group.preparedVectors[seg.VersionID] || len(e.Artifacts) == 0 || guard.evaluations || current.ServedFor(owner) != g.ServedFor(owner) {
				return false, nil
			}
		}
	}
	group.locked = true
	writes := &pgx.Batch{}
	var resolvedVersions, finishedVersions, unsummarizedSegments []string
	var baselineVersions, baselineGenerations, baselineSegments []string
	var currentRecords, currentVersions, vectorVersions, vectorGenerations []string
	for i, e := range group.entries {
		guard := guards[i]
		seg, g := pipelineProjection(e)
		member := context.WithValue(ingestionMemberContext{ctx, e.Context}, journalGroupKey{}, group)
		event := func(kind, mutation, version string) {
			queueEvent(member, writes, eventInput{Organization: group.organization, CorpusID: guard.corpus, Kind: kind, Resource: "record", ResourceID: guard.record, MutationID: mutation, VersionID: version})
		}
		if e.Kind == content.CommitPublication {
			w := e.Publication.Work
			event("record.materialized", w.VersionID, "")
			resolvedVersions = append(resolvedVersions, w.VersionID)
			queueEvent(member, writes, eventInput{Organization: group.organization, CorpusID: guard.corpus, Kind: "receipt.resolved", Resource: "receipt", ResourceID: w.ReceiptID})
			if group.segmented[seg.VersionID] {
				finishedVersions = append(finishedVersions, seg.VersionID)
				if !group.modalitySummarized[seg.ID] {
					unsummarizedSegments = append(unsummarizedSegments, seg.ID)
				}
			}
		}
		if e.Kind == content.CommitVectors {
			vectorVersions = append(vectorVersions, seg.VersionID)
			vectorGenerations = append(vectorGenerations, g.ID)
			if !guard.emitted {
				event("record.enrichment_available", content.StableID("enrichment", seg.ID, g.ID), seg.VersionID)
			} else {
				group.records[guard.record] = true
			}
		} else {
			baselineVersions = append(baselineVersions, seg.VersionID)
			baselineGenerations = append(baselineGenerations, g.ID)
			baselineSegments = append(baselineSegments, seg.ID)
			if guard.desired == seg.VersionID {
				currentRecords = append(currentRecords, guard.record)
				currentVersions = append(currentVersions, seg.VersionID)
			}
			if !guard.ready {
				event("record.retrieval_ready", content.StableID("baseline", seg.VersionID, g.ID), seg.VersionID)
			} else {
				group.records[guard.record] = true
			}
		}
	}
	org := group.organization
	if len(receipts) > 0 {
		writes.Queue(`UPDATE ingestion_receipts rc SET state='resolved',outcome='created',version_id=i.version_id,processing='idle',error_code=''
 FROM unnest($2::text[],$3::text[]) i(receipt_id,version_id)
 WHERE rc.organization=$1 AND rc.id=i.receipt_id AND rc.id=ANY($2::text[])
 AND (rc.state,rc.outcome,rc.version_id,rc.processing,rc.error_code) IS DISTINCT FROM ('resolved','created',i.version_id,'idle','')`, org, receipts, resolvedVersions)
	}
	if len(unsummarizedSegments) > 0 {
		// Summarize persisted segments for single-member preparations that did
		// not compute modality_mask inline during segmentation insert, before
		// coverage and the current pointer become visible to the Record trigger.
		writes.Queue(`WITH masks AS (
 SELECT sg.segmentation_id,bit_or(`+segmentModalityBitSQL+`) AS mask
 FROM segments sg WHERE sg.organization=$1 AND sg.segmentation_id=ANY($2::text[])
 GROUP BY sg.segmentation_id
 )
 UPDATE segmentations s SET modality_mask=coalesce(m.mask,0)
 FROM unnest($2::text[]) i(id) LEFT JOIN masks m ON m.segmentation_id=i.id
 WHERE s.organization=$1 AND s.id=i.id AND s.id=ANY($2::text[])
 AND s.modality_mask IS DISTINCT FROM coalesce(m.mask,0)`, org, unsummarizedSegments)
	}
	if len(baselineVersions) > 0 {
		writes.Queue(`INSERT INTO projection_coverage(organization,version_id,generation_id,segmentation_id)
 SELECT $1,i.version_id,i.generation_id,i.segmentation_id
 FROM unnest($2::text[],$3::text[],$4::text[]) i(version_id,generation_id,segmentation_id)
 ON CONFLICT DO NOTHING`, org, baselineVersions, baselineGenerations, baselineSegments)
		finishedParam := finishedVersions
		if finishedParam == nil {
			finishedParam = []string{}
		}
		writes.Queue(`WITH stamp AS (SELECT clock_timestamp() AS ts)
 UPDATE record_versions v SET
 segmented_at=CASE WHEN v.id=ANY($3::text[]) AND v.segmented_at IS NULL AND v.materialized_at IS NOT NULL THEN stamp.ts ELSE v.segmented_at END,
 baseline_ready=true,processing='idle',error_code='',
 retrieval_ready_at=CASE WHEN v.materialized_at IS NULL THEN NULL ELSE coalesce(v.retrieval_ready_at,stamp.ts) END
 FROM stamp
 WHERE v.organization=$1 AND v.id=ANY($2::text[])
 AND ((v.baseline_ready,v.processing,v.error_code) IS DISTINCT FROM (true,'idle','')
      OR ((v.retrieval_ready_at IS NULL) IS DISTINCT FROM (v.materialized_at IS NULL))
      OR (v.id=ANY($3::text[]) AND v.segmented_at IS NULL AND v.materialized_at IS NOT NULL))`, org, baselineVersions, finishedParam)
	}
	if len(finishedVersions) > 0 {
		// The upsert must synchronize with a concurrent queue drain and follows
		// modality_mask and segmented_at completion.
		writes.Queue(`INSERT INTO projection_purge_candidates(organization,version_id)
 SELECT $1,i.id FROM unnest($2::text[]) i(id) ORDER BY i.id
 ON CONFLICT(organization,version_id) DO UPDATE SET version_id=EXCLUDED.version_id`, org, finishedVersions)
	}
	if len(vectorVersions) > 0 {
		// Evaluation snapshotting uses the fallback, so these shared locks
		// cannot precede a same-group snapshot update.
		writes.Queue(`SELECT id FROM `+effectiveGenerationsSQL+` WHERE id=ANY($1::text[]) ORDER BY id FOR SHARE`, vectorGenerations)
		writes.Queue(`UPDATE record_versions v SET enrichment_state='idle',enrichment_error='',enrichment_reason=NULL,enriched_at=`+firstStep("enriched_at")+`
 WHERE v.organization=$1 AND v.id=ANY($2::text[])
 AND ((v.enrichment_state,v.enrichment_error,v.enrichment_reason) IS DISTINCT FROM ('idle','',NULL)
      OR ((v.enriched_at IS NULL) IS DISTINCT FROM (v.materialized_at IS NULL)))`, org, vectorVersions)
	}
	if len(currentRecords) > 0 {
		writes.Queue(`UPDATE records r SET current_version_id=i.version_id
 FROM unnest($2::text[],$3::text[]) i(record_id,version_id)
 WHERE r.organization=$1 AND r.id=i.record_id AND r.id=ANY($2::text[])
 AND r.current_version_id IS DISTINCT FROM i.version_id`, org, currentRecords, currentVersions)
	}
	group.queueAppend(writes)
	return true, tx.SendBatch(ctx, writes).Close()
}

func pipelineProjection(e content.IngestionCommit) (content.Segmentation, content.Generation) {
	if e.Kind == content.CommitPublication {
		return e.Publication.Segmentation, e.Publication.Generation
	}
	return e.Segmentation, e.Generation
}
