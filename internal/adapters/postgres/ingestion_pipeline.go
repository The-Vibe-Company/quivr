package postgres

import (
	"bytes"
	"context"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/jackc/pgx/v5"
)

type ingestionPipeline struct {
	group       *journalGroup
	guards      []ingestionPipelineGuard
	receipts    []string
	vectorCount int
}

// pipeline handles only the ordinary served case. Any exceptional member
// leaves the whole group to the existing finishes under the same fence,
// before allocating events or sending mutable writes. When preReads is non-nil,
// its statements (staged publication writes or compact coverage upserts) run
// ahead of the journal fence in the same pgx.Batch exchange.
func (group *journalGroup) pipeline(ctx context.Context, tx pgx.Tx, preReads *pgx.Batch, afterPreReads func()) (bool, error) {
	p := newIngestionPipeline(group)
	if p == nil {
		return false, lockJournal(ctx, tx, group.organization)
	}
	reads := preReads
	if reads == nil {
		reads = &pgx.Batch{}
	}
	// The first exchange already acquired the mode and routing fences.
	queueJournalHead(reads, group.organization)
	p.queueGuards(reads)
	if err := tx.SendBatch(ctx, reads).Close(); err != nil {
		return false, err
	}
	if afterPreReads != nil {
		afterPreReads()
	}
	if ok, err := p.canPublish(); err != nil || !ok {
		return false, err
	}

	group.locked = true
	writes := &pgx.Batch{}
	changes := p.collectChanges()
	changes.queue(writes, group.organization, p.receipts)
	group.queueAppend(writes)
	return true, tx.SendBatch(ctx, writes).Close()
}

func newIngestionPipeline(group *journalGroup) *ingestionPipeline {
	var publications, vectors int
	for i := range group.entries {
		switch group.entries[i].Kind {
		case content.CommitPublication:
			publications++
		case content.CommitVectors:
			vectors++
		case content.CommitBaseline: // No receipt or vector subset.
		default:
			return nil
		}
	}
	return &ingestionPipeline{
		group:       group,
		guards:      make([]ingestionPipelineGuard, len(group.entries)),
		receipts:    make([]string, publications),
		vectorCount: vectors,
	}
}

// Projections and artifacts stay owned by the group until the commit.
func pipelineProjection(e *content.IngestionCommit) (*content.Segmentation, *content.Generation) {
	if e.Kind == content.CommitPublication {
		return &e.Publication.Segmentation, &e.Publication.Generation
	}
	return &e.Segmentation, &e.Generation
}

// Any member can send the entire group to the individual finish path.
// Only immutable decoded values are shared between eligibility checks.
func (p *ingestionPipeline) canPublish() (bool, error) {
	var routes ingestionRouteDecoder
	var lastSpacesRaw []byte
	var lastSpaces []content.GenerationSpace
	for i := range p.group.entries {
		e, guard := &p.group.entries[i], &p.guards[i]
		seg, g := pipelineProjection(e)
		digest, cached := p.group.digests[seg.ID]
		if !cached {
			digest = content.SegmentationDigest(*seg)
		}
		if guard.record != e.RecordID || guard.gone || guard.quarantined || !guard.active || guard.digest == nil || *guard.digest != digest || guard.source == nil {
			return false, nil
		}
		route, err := routes.decode(guard.routing, g.IngestionRouting)
		if err != nil {
			return false, err
		}
		owner := content.PluginOfRecipe(seg.Recipe)
		if routedToAnotherPlugin(route, *guard.source, owner) {
			return false, nil
		}
		if guard.recipe != "" && content.PluginOfRecipe(guard.recipe) == owner && guard.recipe != seg.Recipe {
			return false, nil
		}
		switch e.Kind {
		case content.CommitPublication:
			if guard.receipt == "resolved" || guard.reserved == nil || *guard.reserved != e.Publication.Work.Digest || !guard.serves {
				return false, nil
			}
		case content.CommitVectors:
			if !bytes.Equal(guard.spaces, lastSpacesRaw) {
				lastSpaces, err = scanSpaces(guard.spaces)
				if err != nil {
					return false, err
				}
				lastSpacesRaw = guard.spaces
			}
			current := content.Generation{SpaceID: guard.primary, Spaces: lastSpaces}
			if !guard.eligible || !p.group.preparedVectors[seg.VersionID] || len(e.Artifacts) == 0 || guard.evaluations || current.ServedFor(owner) != g.ServedFor(owner) {
				return false, nil
			}
		}
	}
	return true, nil
}
