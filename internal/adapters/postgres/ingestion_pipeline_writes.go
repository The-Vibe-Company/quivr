package postgres

import (
	"slices"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	"github.com/jackc/pgx/v5"
)

type pipelineChanges struct {
	resolvedVersions, finishedVersions, unsummarizedSegments []string
	baselineVersions, baselineGenerations, baselineSegments  []string
	currentRecords, currentVersions                          []string
	vectorVersions, vectorGenerations                        []string
}

func (g *ingestionPipelineGuard) announces(kind content.IngestionCommitKind) bool {
	if kind == content.CommitVectors {
		return !g.emitted
	}
	return !g.ready
}

func (p *ingestionPipeline) collectChanges() pipelineChanges {
	group := p.group
	publications, vectors := len(p.receipts), p.vectorCount
	baselines := len(group.entries) - vectors
	c := pipelineChanges{
		resolvedVersions:     make([]string, 0, publications),
		finishedVersions:     make([]string, 0, publications),
		unsummarizedSegments: make([]string, 0, publications),
		baselineVersions:     make([]string, 0, baselines),
		baselineGenerations:  make([]string, 0, baselines),
		baselineSegments:     make([]string, 0, baselines),
		currentRecords:       make([]string, 0, baselines),
		currentVersions:      make([]string, 0, baselines),
		vectorVersions:       make([]string, 0, vectors),
		vectorGenerations:    make([]string, 0, vectors),
	}
	count := 2 * publications
	for i := range p.guards {
		if p.guards[i].announces(group.entries[i].Kind) {
			count++
		}
	}
	group.events = slices.Grow(group.events, count)
	for i := range group.entries {
		e, guard := &group.entries[i], &p.guards[i]
		seg, g := pipelineProjection(e)
		publish := guard.announces(e.Kind)
		var trace string
		if e.Kind == content.CommitPublication || publish {
			trace = telemetry.Encode(e.Context)
		}
		event := func(kind, mutation, version string) {
			group.addEvent(eventInput{Organization: group.organization, CorpusID: guard.corpus, Kind: kind, Resource: "record", ResourceID: guard.record, MutationID: mutation, VersionID: version}, trace)
		}
		if e.Kind == content.CommitPublication {
			w := &e.Publication.Work
			event("record.materialized", w.VersionID, "")
			c.resolvedVersions = append(c.resolvedVersions, w.VersionID)
			group.addEvent(eventInput{Organization: group.organization, CorpusID: guard.corpus, Kind: "receipt.resolved", Resource: "receipt", ResourceID: w.ReceiptID}, trace)
			if group.segmented[seg.VersionID] {
				c.finishedVersions = append(c.finishedVersions, seg.VersionID)
				if !group.modalitySummarized[seg.ID] {
					c.unsummarizedSegments = append(c.unsummarizedSegments, seg.ID)
				}
			}
		}
		if !publish {
			group.records[guard.record] = true
		}
		if e.Kind == content.CommitVectors {
			c.vectorVersions = append(c.vectorVersions, seg.VersionID)
			c.vectorGenerations = append(c.vectorGenerations, g.ID)
			if publish {
				event("record.enrichment_available", content.StableID("enrichment", seg.ID, g.ID), seg.VersionID)
			}
			continue
		}
		c.baselineVersions = append(c.baselineVersions, seg.VersionID)
		c.baselineGenerations = append(c.baselineGenerations, g.ID)
		c.baselineSegments = append(c.baselineSegments, seg.ID)
		if guard.desired == seg.VersionID {
			c.currentRecords = append(c.currentRecords, guard.record)
			c.currentVersions = append(c.currentVersions, seg.VersionID)
		}
		if publish {
			event("record.retrieval_ready", content.StableID("baseline", seg.VersionID, g.ID), seg.VersionID)
		}
	}
	return c
}

// Each statement sees the preceding changes. The caller appends events
// and queue observations only after coverage and current pointers.
func (c *pipelineChanges) queue(writes *pgx.Batch, org string, receipts []string) {
	if len(receipts) > 0 {
		writes.Queue(`UPDATE ingestion_receipts rc SET state='resolved',outcome='created',version_id=i.version_id,processing='idle',error_code=''
 FROM unnest($2::text[],$3::text[]) i(receipt_id,version_id)
 WHERE rc.organization=$1 AND rc.id=i.receipt_id AND rc.id=ANY($2::text[])
 AND (rc.state,rc.outcome,rc.version_id,rc.processing,rc.error_code) IS DISTINCT FROM ('resolved','created',i.version_id,'idle','')`, org, receipts, c.resolvedVersions)
	}
	if len(c.unsummarizedSegments) > 0 {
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
 AND s.modality_mask IS DISTINCT FROM coalesce(m.mask,0)`, org, c.unsummarizedSegments)
	}
	if len(c.baselineVersions) > 0 {
		writes.Queue(`INSERT INTO projection_coverage(organization,version_id,generation_id,segmentation_id)
 SELECT $1,i.version_id,i.generation_id,i.segmentation_id
 FROM unnest($2::text[],$3::text[],$4::text[]) i(version_id,generation_id,segmentation_id)
 ON CONFLICT DO NOTHING`, org, c.baselineVersions, c.baselineGenerations, c.baselineSegments)
		writes.Queue(`WITH stamp AS (SELECT clock_timestamp() AS ts)
 UPDATE record_versions v SET
 segmented_at=CASE WHEN v.id=ANY($3::text[]) AND v.segmented_at IS NULL AND v.materialized_at IS NOT NULL THEN stamp.ts ELSE v.segmented_at END,
 baseline_ready=true,processing='idle',error_code='',
 retrieval_ready_at=CASE WHEN v.materialized_at IS NULL THEN NULL ELSE coalesce(v.retrieval_ready_at,stamp.ts) END
 FROM stamp
 WHERE v.organization=$1 AND v.id=ANY($2::text[])
 AND ((v.baseline_ready,v.processing,v.error_code) IS DISTINCT FROM (true,'idle','')
      OR ((v.retrieval_ready_at IS NULL) IS DISTINCT FROM (v.materialized_at IS NULL))
      OR (v.id=ANY($3::text[]) AND v.segmented_at IS NULL AND v.materialized_at IS NOT NULL))`, org, c.baselineVersions, c.finishedVersions)
	}
	if len(c.finishedVersions) > 0 {
		// The upsert must synchronize with a concurrent queue drain and follows
		// modality_mask and segmented_at completion.
		writes.Queue(`INSERT INTO projection_purge_candidates(organization,version_id)
 SELECT $1,i.id FROM unnest($2::text[]) i(id) ORDER BY i.id
 ON CONFLICT(organization,version_id) DO UPDATE SET version_id=EXCLUDED.version_id`, org, c.finishedVersions)
	}
	if len(c.vectorVersions) > 0 {
		// Evaluation snapshotting uses the fallback, so these shared locks
		// cannot precede a same-group snapshot update.
		writes.Queue(`SELECT id FROM `+effectiveGenerationsSQL+` WHERE id=ANY($1::text[]) ORDER BY id FOR SHARE`, c.vectorGenerations)
		writes.Queue(`UPDATE record_versions v SET enrichment_state='idle',enrichment_error='',enrichment_reason=NULL,enriched_at=`+firstStep("enriched_at")+`
 WHERE v.organization=$1 AND v.id=ANY($2::text[])
 AND ((v.enrichment_state,v.enrichment_error,v.enrichment_reason) IS DISTINCT FROM ('idle','',NULL)
      OR ((v.enriched_at IS NULL) IS DISTINCT FROM (v.materialized_at IS NULL)))`, org, c.vectorVersions)
	}
	if len(c.currentRecords) > 0 {
		writes.Queue(`UPDATE records r SET current_version_id=i.version_id
 FROM unnest($2::text[],$3::text[]) i(record_id,version_id)
 WHERE r.organization=$1 AND r.id=i.record_id AND r.id=ANY($2::text[])
 AND r.current_version_id IS DISTINCT FROM i.version_id`, org, c.currentRecords, c.currentVersions)
	}

}
