package plugin

import (
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

const (
	legFastPhotoFull  = "fast_photo_full"
	legFastPhotoJoint = "fast_photo_joint"
	fastPhotoRRFK     = 10.0
)

func (c configuration) fastPhotoFusionActive(req *quivrplugin.SearchRequest) bool {
	return c.FastPhotoFullFrameRRF &&
		isImageOnlyScope(req.Scope.Modalities) && !isImageQuery(req) &&
		req.Query.Mode != "lexical"
}

// Reserve one grouped pool per region so joint hits cannot crowd full-frame
// hits out of the visual candidate window. Keep unlabeled legacy full frames.
func (c configuration) fastPhotoLegs(query, space string, k int) []namedRequest {
	if len(c.VisualRegions) > 0 && !slices.Contains(c.VisualRegions, "visual_full") {
		return nil
	}
	leg := func(name string, labels ...string) namedRequest {
		return namedRequest{Name: name, Req: quivrplugin.CandidateRequest{
			Primitive: quivrplugin.PrimitiveNearVector,
			QueryText: query,
			Space:     space,
			K:         k,
			GroupBy:   "record",
			Filter: &quivrplugin.CandidateFilter{
				Modalities:   []string{"image"},
				RegionLabels: labels,
			},
		}}
	}
	result := []namedRequest{leg(legFastPhotoFull, "visual_full", "")}
	if len(c.VisualRegions) == 0 || slices.Contains(c.VisualRegions, "joint") {
		result = append(result, leg(legFastPhotoJoint, "joint"))
	}
	return result
}

func fuseFastPhoto(prior []*recordBundle, full, joint, lexical []quivrplugin.Candidate) []*recordBundle {
	byRecord := make(map[string]*recordBundle, len(prior)+len(full)+len(joint))
	for _, bundle := range prior {
		bundle.FinalScore = 0
		byRecord[bundle.RecordID] = bundle
	}

	addLeg := func(candidates []quivrplugin.Candidate, weight float64, captionLeg bool) {
		for rank, candidate := range dedupByRecord(candidates) {
			key := recordKey(candidate)
			bundle := byRecord[key]
			if bundle == nil {
				bundle = &recordBundle{RecordID: key, BestSeg: candidate}
				byRecord[key] = bundle
			}
			contribution := weight / (fastPhotoRRFK + float64(rank+1))
			if captionLeg && utf8.RuneCountInString(strings.TrimSpace(candidateBodyText(candidate))) < weakCaptionMaxRunes {
				contribution *= 0.25
			}
			bundle.FinalScore += contribution
		}
	}
	addLeg(full, 1, false)
	addLeg(joint, 0.45, false)
	addLeg(lexical, 0.60, true)
	for rank, bundle := range prior {
		bundle.FinalScore += 0.75 / (fastPhotoRRFK + float64(rank+1))
	}

	ranked := make([]*recordBundle, 0, len(byRecord))
	for _, bundle := range byRecord {
		bundle.Explanation = "newsroom(fast_photo_full_frame_rrf)"
		ranked = append(ranked, bundle)
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].FinalScore != ranked[j].FinalScore {
			return ranked[i].FinalScore > ranked[j].FinalScore
		}
		return ranked[i].RecordID < ranked[j].RecordID
	})
	return ranked
}
