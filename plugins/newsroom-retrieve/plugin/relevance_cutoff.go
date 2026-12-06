package plugin

import (
	"context"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// applyRelevanceCutoff removes low-scoring records and the unscored tail once
// the first result meets the confidence threshold and a scored hit is dropped.
func applyRelevanceCutoff(bundles []*recordBundle, cfg configuration) []*recordBundle {
	hasFloor := cfg.RelevanceFloor != nil
	hasGap := cfg.TailDropGap > 0
	if (!hasFloor && !hasGap) || len(bundles) == 0 || !bundles[0].HasRerankScore || bundles[0].RerankScore < cfg.RelevanceCutoffConf {
		return bundles
	}
	// rank1Score is the reranker score of the Record ranked first by the
	// blended final score, not the highest reranker score of the list: the gap
	// is measured from what the user sees first.
	rank1Score := bundles[0].RerankScore
	minKeep := max(0, cfg.RelevanceCutoffMinKeep)
	lastScored := -1
	for i, b := range bundles {
		if b.HasRerankScore {
			lastScored = i
		}
	}
	out := make([]*recordBundle, 0, len(bundles))
	dropped := false
	for i, b := range bundles {
		if i < minKeep {
			out = append(out, b)
			continue
		}
		if b.HasRerankScore {
			belowFloor := hasFloor && b.RerankScore < *cfg.RelevanceFloor
			beyondGap := hasGap && (rank1Score-b.RerankScore) > cfg.TailDropGap
			if belowFloor || beyondGap {
				dropped = true
				continue
			}
		} else if i > lastScored && dropped {
			continue
		}
		out = append(out, b)
	}
	return out
}

// softAbstentionMarker is a stable suffix on every hit of a soft-abstained page.
const softAbstentionMarker = " [newsroom:low_confidence=abstained]"

func finalizeTextResults(
	ctx context.Context,
	req *quivrplugin.SearchRequest,
	cfg configuration,
	bundles []*recordBundle,
	initialPage []*recordBundle,
	softPage *quivrplugin.SearchAnswer,
) *quivrplugin.SearchAnswer {
	if shouldAbstain(bundles, cfg) {
		if req.Logger() != nil {
			req.Logger().InfoContext(ctx, "newsroom zero-relevance abstention",
				"component", "newsroom.retrieve",
				"candidates", len(bundles),
				"abstention_logit_floor", *cfg.AbstentionLogitFloor,

				"soft_abstention", softPage != nil)
		}
		if softPage != nil {
			for i := range softPage.Ranking {
				softPage.Ranking[i].Explanation += softAbstentionMarker
			}
			return softPage
		}
		return quivrplugin.Rank()
	}
	eligible := applyRelevanceCutoff(bundles, cfg)
	return rankTopBundles(fillShortDeepResults(eligible, initialPage, req.Limit, cfg.RelevanceFillMinPrefix), req.Limit)
}

// fillShortDeepResults keeps the eligible deep prefix and fills from the
// initial page. Cutoff fill needs at least one surviving deep hit.
func fillShortDeepResults(eligible, initialPage []*recordBundle, limit, minPrefix int) []*recordBundle {
	if len(eligible) < max(1, minPrefix) || len(eligible) >= limit || len(initialPage) == 0 {
		return eligible
	}
	seen := make(map[*recordBundle]bool, len(eligible))
	for _, b := range eligible {
		seen[b] = true
	}
	// Reranker scores on the initial page may differ from its order.
	// Keep the appended scores at or below the previous hit's score.
	ceiling := eligible[len(eligible)-1].FinalScore
	for _, b := range initialPage {
		if seen[b] {
			continue
		}
		ceiling = min(b.FinalScore, ceiling)
		b.FinalScore = ceiling
		appendExplanationTag(b, "cutoff_fill")
		eligible = append(eligible, b)
		if len(eligible) == limit {
			break
		}
	}
	return eligible
}
