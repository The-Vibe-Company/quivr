package postgres

import (
	"context"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/jackc/pgx/v5"
)

// A publication stages coverage before taking the journal lock. Keep only
// the identities and decisions needed at the fence, not the segment and
// artifact slices for every member waiting to finish in a group.
type enrichmentPublication struct {
	tx                                           pgx.Tx
	org, versionID, segmentationID, generationID string
	plugin, space                                string
	pinned                                       *content.IngestionRouting
	routes                                       ingestionRouteDecoder

	guard                 enrichmentGuard
	stage                 pgx.Tx
	hasArtifacts          bool
	preparedForOtherOwner bool
	evaluationsQueued     bool
}

type enrichmentGuard struct {
	record, corpus string
	eligible       bool
	routing        []byte
	source         *string
}

const enrichmentGuardSQL = `SELECT r.id,r.corpus_id,` + eligibleVersionSQL + `,
 (SELECT ingestion_routing FROM ` + effectiveGenerationsSQL + ` WHERE id=$3),
 (SELECT coalesce(nullif(ar.source_media_type,''),'text/plain') FROM accepted_revisions ar WHERE (ar.organization,ar.record_id,ar.slot)=(v.organization,v.record_id,v.slot))
 FROM record_versions v JOIN records r ON (r.organization,r.id)=(v.organization,v.record_id)
 WHERE v.organization=$1 AND v.id=$2`

func (p *enrichmentPublication) read(ctx context.Context, fenced bool) error {
	// Scan into a fresh row. The route decoder may still need the old bytes.
	var g enrichmentGuard
	args := []any{p.org, p.versionID, p.generationID}
	dest := []any{&g.record, &g.corpus, &g.eligible, &g.routing, &g.source}
	var err error
	if fenced {
		err = readJournal(ctx, p.tx, p.org, enrichmentGuardSQL+" FOR UPDATE OF r,v", args, dest...)
	} else {
		err = p.tx.QueryRow(ctx, enrichmentGuardSQL, args...).Scan(dest...)
	}
	if err == nil {
		p.guard = g
	}
	return err
}

func prepareEnrichment(ctx context.Context, tx pgx.Tx, org string, seg content.Segmentation, g content.Generation, artifacts []content.Embedding) (journalFinish, error) {
	group := journalGroupOf(ctx)
	if group == nil {
		if err := lockProjectionRouting(ctx, tx); err != nil {
			return nil, err
		}
		if err := lockJournalVersion(ctx, tx, org, seg.VersionID); err != nil {
			return nil, err
		}
	}
	plugin := content.PluginOfRecipe(seg.Recipe)
	p := &enrichmentPublication{
		tx: tx, org: org, versionID: seg.VersionID, segmentationID: seg.ID, generationID: g.ID,
		plugin: plugin, space: g.ServedFor(plugin), pinned: g.IngestionRouting, hasArtifacts: len(artifacts) > 0,
	}
	if err := p.read(ctx, false); err != nil {
		return nil, err
	}
	route, err := p.routes.decode(p.guard.routing, p.pinned)
	if err != nil {
		return nil, err
	}
	g.IngestionRouting = route
	p.preparedForOtherOwner = p.guard.source != nil && routedToAnotherPlugin(route, *p.guard.source, plugin)
	if p.guard.eligible && p.hasArtifacts {
		p.stage, err = prepareJournal(ctx, tx, func(stage pgx.Tx) error {
			if p.preparedForOtherOwner {
				return coverOwnerProjection(ctx, stage, org, g, seg, artifacts)
			}
			_, err := insertEmbeddingCoverage(ctx, stage, org, seg, g, artifacts)
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	if group != nil && p.stage != nil && !p.preparedForOtherOwner {
		group.preparedVectors[seg.VersionID] = true
		group.beforeFinishes = append(group.beforeFinishes, func() error { return p.prepareGroupEvaluations(ctx) })
	}
	return func() error { return p.finish(ctx) }, nil
}

// The first evaluation snapshot can update the generation. Queue every
// group's evaluations after its journal fence and before any member takes
// the generation's shared row lock.
func (p *enrichmentPublication) prepareGroupEvaluations(ctx context.Context) error {
	if err := p.read(ctx, true); err != nil {
		return err
	}
	if !p.guard.eligible {
		return ErrGenerationChanged
	}
	if err := p.queueEvaluations(ctx); err != nil {
		return err
	}
	p.evaluationsQueued = true
	return nil
}

func (p *enrichmentPublication) queueEvaluations(ctx context.Context) error {
	plan := ""
	if w, ok := plugins.WorkOf(ctx); ok {
		plan = w.Plan
	}
	return queueIngestionEvaluations(ctx, p.tx, p.org, p.guard.record, p.versionID, p.generationID, plan, p.plugin)
}

func (p *enrichmentPublication) finish(ctx context.Context) error {
	if !p.evaluationsQueued {
		if err := p.read(ctx, true); err != nil {
			return err
		}
	}
	if !p.guard.eligible {
		return p.settleWithdrawn(ctx)
	}
	route, err := p.routes.decode(p.guard.routing, p.pinned)
	if err != nil {
		return err
	}
	if p.guard.source == nil {
		return pgx.ErrNoRows
	}
	if routedToAnotherPlugin(route, *p.guard.source, p.plugin) {
		return p.checkOtherOwner(ctx)
	}
	if !p.evaluationsQueued {
		if err := p.queueEvaluations(ctx); err != nil {
			return err
		}
	}
	if err := p.checkServingGeneration(ctx); err != nil {
		return err
	}
	return p.publish(ctx)
}

func (p *enrichmentPublication) settleWithdrawn(ctx context.Context) error {
	if p.stage != nil {
		if journalGroupOf(ctx) != nil {
			return ErrGenerationChanged
		}
		// Rolling back the speculative writes releases the journal lock.
		if err := p.stage.Rollback(ctx); err != nil {
			return err
		}
		if err := p.read(ctx, true); err != nil {
			return err
		}
		if p.guard.eligible {
			return ErrGenerationChanged
		}
	}
	_, err := p.tx.Exec(ctx, settleWithdrawnEnrichmentSQL, p.org, p.versionID)
	return err
}

// Work from a former serving owner only contributes evaluation coverage.
func (p *enrichmentPublication) checkOtherOwner(ctx context.Context) error {
	var routed bool
	if err := p.tx.QueryRow(ctx, `SELECT `+routedGenerationSQL("$1", "$2")+`=$3`, p.org, p.guard.corpus, p.generationID).Scan(&routed); err != nil {
		return err
	}
	if !routed {
		return ErrGenerationChanged
	}
	if !p.hasArtifacts {
		return content.ErrInvalid
	}
	if !p.preparedForOtherOwner || p.stage == nil {
		return ErrGenerationChanged
	}
	return nil
}

func (p *enrichmentPublication) checkServingGeneration(ctx context.Context) error {
	var active bool
	var current content.Generation
	var spaces []byte
	err := p.tx.QueryRow(ctx, `SELECT id=`+routedGenerationSQL("$2", "$3")+`,space_id,spaces FROM `+effectiveGenerationsSQL+` WHERE id=$1 FOR SHARE`, p.generationID, p.org, p.guard.corpus).Scan(&active, &current.SpaceID, &spaces)
	if err != nil {
		return err
	}
	if current.Spaces, err = scanSpaces(spaces); err != nil {
		return err
	}
	if !active || current.ServedFor(p.plugin) != p.space {
		return ErrGenerationChanged
	}
	if !p.hasArtifacts {
		return content.ErrInvalid
	}
	if p.stage == nil {
		// Eligibility changed. Never insert hashes under the journal fence.
		if journalGroupOf(ctx) == nil {
			if err := p.tx.Rollback(ctx); err != nil {
				return err
			}
		}
		return ErrGenerationChanged
	}
	return nil
}

func (p *enrichmentPublication) publish(ctx context.Context) error {
	event := eventInput{Organization: p.org, CorpusID: p.guard.corpus, Kind: "record.enrichment_available",
		Resource: "record", ResourceID: p.guard.record, VersionID: p.versionID,
		MutationID: content.StableID("enrichment", p.segmentationID, p.generationID)}
	var emitted bool
	if err := p.tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM change_events WHERE organization=$1 AND event_id=$2)`, p.org, eventID(event)).Scan(&emitted); err != nil {
		return err
	}
	writes := &pgx.Batch{}
	writes.Queue(`UPDATE record_versions SET enrichment_state='idle',enrichment_error='',enrichment_reason=NULL,enriched_at=`+firstStep("enriched_at")+` WHERE organization=$1 AND id=$2`, p.org, p.versionID)
	if emitted {
		observeRecordInBatch(ctx, writes, p.org, p.guard.record)
	} else {
		queueEvent(ctx, writes, event)
	}
	return p.tx.SendBatch(ctx, writes).Close()
}
