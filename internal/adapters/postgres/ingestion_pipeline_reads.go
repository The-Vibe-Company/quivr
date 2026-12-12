package postgres

import (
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

// Version guards cover every member. The two optional lookups use
// one-based ordinals from the original group to join their subsets back.
func (p *ingestionPipeline) queueGuards(reads *pgx.Batch) {
	n, nr := len(p.guards), len(p.receipts)
	versions := make([]string, n)
	generations := make([]string, n)
	segmentations := make([]string, n)
	events := make([]string, n)
	plans := make([]string, n)
	owners := make([]string, n)
	vectors := make([]bool, n)
	receiptOrdinals := make([]int, 0, nr)
	records := make([]string, nr)
	slots := make([]string, nr)
	receiptVersions := make([]string, nr)
	receiptPlans := make([]string, nr)
	receiptPinned := make([]bool, nr)
	var recipeOrdinals []int
	org := p.group.organization
	for i := range p.group.entries {
		e := &p.group.entries[i]
		seg, g := pipelineProjection(e)
		versions[i], generations[i], segmentations[i] = seg.VersionID, g.ID, seg.ID
		owners[i] = content.PluginOfRecipe(seg.Recipe)
		vectors[i] = e.Kind == content.CommitVectors
		if vectors[i] {
			mutation := content.StableID("enrichment", seg.ID, g.ID)
			events[i] = eventID(eventInput{Organization: org, Kind: "record.enrichment_available", Resource: "record", MutationID: mutation})
		}
		w, pinned := plugins.WorkOf(e.Context)
		if pinned {
			plans[i] = w.Plan
		}
		checkRecipe := pinned && w.Kind == plugins.WorkIngestion && !vectors[i]
		if e.Kind == content.CommitPublication {
			work := &e.Publication.Work
			j := len(receiptOrdinals)
			receiptOrdinals = append(receiptOrdinals, i+1)
			p.receipts[j], records[j], slots[j] = work.ReceiptID, work.RecordID, work.Slot
			receiptVersions[j], receiptPlans[j], receiptPinned[j] = seg.VersionID, plans[i], checkRecipe
		}
		if checkRecipe {
			recipeOrdinals = append(recipeOrdinals, i+1)
		}
	}

	reads.Queue(ingestionPipelineGuardSQL, org, versions, generations, segmentations, events, plans, owners, vectors).Query(p.scanVersions)
	if nr > 0 {
		reads.Queue(ingestionPipelineReceiptSQL, org, receiptOrdinals, p.receipts, records, slots, receiptVersions, receiptPlans, receiptPinned).Query(p.scanReceipts)
	}
	if len(recipeOrdinals) > 0 {
		recipeVersions := make([]string, len(recipeOrdinals))
		recipeGenerations := make([]string, len(recipeOrdinals))
		for j, ordinal := range recipeOrdinals {
			recipeVersions[j], recipeGenerations[j] = versions[ordinal-1], generations[ordinal-1]
		}
		reads.Queue(ingestionPipelineRecipeSQL, org, recipeOrdinals, recipeVersions, recipeGenerations).Query(p.scanRecipes)
	}
}

func (p *ingestionPipeline) scanVersions(rows pgx.Rows) error {
	var found, ordinal int
	var guard ingestionPipelineGuard
	dest := []any{
		&ordinal, &guard.record, &guard.corpus, &guard.desired, &guard.gone, &guard.quarantined, &guard.ready, &guard.eligible,
		&guard.active, &guard.digest, &guard.source, &guard.routing, &guard.primary, &guard.spaces, &guard.emitted, &guard.evaluations,
	}
	for rows.Next() {
		// Reuse the column destinations, but give each guard its own
		// nullable values and JSON buffers.
		guard = ingestionPipelineGuard{}
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		p.guards[ordinal-1] = guard
		found++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if found != len(p.guards) {
		return pgx.ErrNoRows
	}
	return nil
}

func (p *ingestionPipeline) scanReceipts(rows pgx.Rows) error {
	var found, ordinal int
	var receipt string
	var reserved *string
	var serves *bool
	dest := []any{&ordinal, &receipt, &reserved, &serves}
	for rows.Next() {
		reserved, serves = nil, nil
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		if serves == nil {
			return pgx.ErrNoRows
		}
		guard := &p.guards[ordinal-1]
		guard.receipt, guard.reserved, guard.serves = receipt, reserved, *serves
		found++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if found != len(p.receipts) {
		return pgx.ErrNoRows
	}
	return nil
}

func (p *ingestionPipeline) scanRecipes(rows pgx.Rows) error {
	// This result sees a single active plan with one ingestion role
	// per plugin. Reuse its registration, never a generation decision.
	recipes := make(map[string]servingRecipe)
	var ordinal int
	var row servingRecipeRow
	dest := row.destinations(&ordinal)
	for rows.Next() {
		row = servingRecipeRow{}
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		_, g := pipelineProjection(&p.group.entries[ordinal-1])
		recipe, err := row.recipeFor(g, recipes)
		if err != nil {
			return err
		}
		p.guards[ordinal-1].recipe = recipe
	}
	return rows.Err()
}
