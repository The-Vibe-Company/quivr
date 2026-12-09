package plugin

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

const (
	legVisualDense       = "visual_dense"
	maxRequests          = 8
	maxQueryTextRunes    = 8192
	maxVisualPrefixRunes = 64
)

func isImageQuery(req *quivrplugin.SearchRequest) bool {
	return req != nil && req.Query.Modality == "image" && req.Query.BlobID != ""
}

func isImageOnlyScope(modalities []string) bool {
	return len(modalities) == 1 && modalities[0] == "image"
}

func scopeAllowsImage(modalities []string) bool {
	return len(modalities) == 0 || slices.Contains(modalities, "image")
}

func spaceIndexesImage(s quivrplugin.SearchSpace) bool {
	return slices.Contains(s.Indexes, "image")
}

func spaceQueriesText(s quivrplugin.SearchSpace) bool {
	return len(s.QueryModalities) == 0 || slices.Contains(s.QueryModalities, "text")
}

func spaceQueriesImage(s quivrplugin.SearchSpace) bool {
	return slices.Contains(s.QueryModalities, "image")
}

func isAudioOnlyScope(modalities []string) bool {
	return len(modalities) == 1 && modalities[0] == "audio"
}

func isTextOnlyScope(modalities []string) bool {
	return len(modalities) == 1 && modalities[0] == "text"
}

// servedQuerySpace prefers a served space that accepts text queries and
// indexes the requested modality. An unconstrained search prefers the
// text index, falling back to any served text-query space. Audio transcripts
// can use a text index when no served space advertises audio indexing.
func servedQuerySpace(req *quivrplugin.SearchRequest) *quivrplugin.SearchSpace {
	var fallback *quivrplugin.SearchSpace
	for i := range req.Spaces {
		s := &req.Spaces[i]
		if s.Role != "served" || !spaceQueriesText(*s) {
			continue
		}
		if len(req.Scope.Modalities) == 0 {
			if len(s.Indexes) == 0 || slices.Contains(s.Indexes, "text") {
				return s
			}
			if fallback == nil {
				fallback = s
			}
			continue
		}
		if len(s.Indexes) == 0 {
			return s
		}
		for _, modality := range req.Scope.Modalities {
			if slices.Contains(s.Indexes, modality) {
				return s
			}
		}
		if fallback == nil && isAudioOnlyScope(req.Scope.Modalities) && slices.Contains(s.Indexes, "text") {
			fallback = s
		}
	}
	return fallback
}

// imageQuerySpaces returns spaces accepting image queries (query_modalities
// includes "image"), preferring role == "served" spaces.
func imageQuerySpaces(req *quivrplugin.SearchRequest) []quivrplugin.SearchSpace {
	var served, fallback []quivrplugin.SearchSpace
	for _, s := range req.Spaces {
		if !spaceQueriesImage(s) {
			continue
		}
		if s.Role == "served" {
			served = append(served, s)
		} else {
			fallback = append(fallback, s)
		}
	}
	if len(served) > 0 {
		return served
	}
	return fallback
}

// servedImageIndexSpaces returns served spaces that index "image" segments and
// accept text queries.
func servedImageIndexSpaces(req *quivrplugin.SearchRequest) []quivrplugin.SearchSpace {
	var out []quivrplugin.SearchSpace
	for _, s := range req.Spaces {
		if s.Role == "served" && spaceIndexesImage(s) && spaceQueriesText(s) {
			out = append(out, s)
		}
	}
	return out
}

// cropRegionLabels are the localized crop regions image ingestion writes
// beside each whole image (visual_full) and its joint image+text segment.
var cropRegionLabels = []string{"visual_crop_tl", "visual_crop_tr", "visual_crop_bl", "visual_crop_br"}

// textToImageFilter keeps a Text->Image visual leg to whole-image segments.
// Without it, four crops per photo fill an ungrouped pool, so k=50 yields
// only about a quarter as many distinct photos. The engine applies the
// exclusion before ranking and keeps segments without a region label,
// including those projected before labels were. Image->Image legs keep the
// crops, which match localized query content.
func textToImageFilter() *quivrplugin.CandidateFilter {
	return &quivrplugin.CandidateFilter{Modalities: []string{"image"}, ExcludeRegionLabels: slices.Clone(cropRegionLabels)}
}

// textToImageSpaces resolves target vector spaces for Text->Image searches
// (scope.modalities == ["image"]), preferring served image-indexing spaces,
// falling back to non-served image-indexing spaces, and finally req.ServedSpace
// only when its Indexes are unspecified (unknown) rather than explicitly non-image.
func textToImageSpaces(req *quivrplugin.SearchRequest) []quivrplugin.SearchSpace {
	if served := servedImageIndexSpaces(req); len(served) > 0 {
		return served
	}
	var fallback []quivrplugin.SearchSpace
	for _, s := range req.Spaces {
		if spaceIndexesImage(s) && spaceQueriesText(s) {
			fallback = append(fallback, s)
		}
	}
	if len(fallback) > 0 {
		return fallback
	}
	if sp := req.ServedSpace(); sp != nil && len(sp.Indexes) == 0 && spaceQueriesText(*sp) {
		return []quivrplugin.SearchSpace{*sp}
	}
	return nil
}

// applyVisualQueryPrefix prepends prefix to query on visual near_vector legs,
// skipping when prefix or query is empty or when query already starts with
// prefix (case-insensitively).
func applyVisualQueryPrefix(query, prefix string) string {
	qTrim := strings.TrimSpace(query)
	pTrim := strings.TrimSpace(prefix)
	if qTrim == "" || pTrim == "" {
		return query
	}
	qLower := strings.ToLower(qTrim)
	lastRune, _ := utf8.DecodeLastRuneInString(prefix)
	if unicode.IsSpace(lastRune) && strings.HasPrefix(qLower, strings.ToLower(prefix)) {
		return query
	}
	pTrimLower := strings.ToLower(pTrim)
	if strings.HasPrefix(qLower, pTrimLower) {
		rest := qLower[len(pTrimLower):]
		if rest == "" {
			return query
		}
		nextRune, _ := utf8.DecodeRuneInString(rest)
		if !unicode.IsLetter(nextRune) && !unicode.IsDigit(nextRune) {
			return query
		}
	}
	var out string
	if unicode.IsSpace(lastRune) {
		out = prefix + qTrim
	} else {
		out = prefix + " " + qTrim
	}
	if utf8.RuneCountInString(out) > maxQueryTextRunes {
		return query
	}
	return out
}

func filterModalitiesEqual(a, b *quivrplugin.CandidateFilter) bool {
	var af, bf quivrplugin.CandidateFilter
	if a != nil {
		af = *a
	}
	if b != nil {
		bf = *b
	}
	return slices.Equal(af.Modalities, bf.Modalities) &&
		slices.Equal(af.RegionLabels, bf.RegionLabels) &&
		slices.Equal(af.ExcludeRegionLabels, bf.ExcludeRegionLabels)
}

func requestMatchesSpec(a, b quivrplugin.CandidateRequest) bool {
	return a.Primitive == b.Primitive &&
		strings.TrimSpace(a.QueryText) == strings.TrimSpace(b.QueryText) &&
		a.QueryBlobID == b.QueryBlobID &&
		a.Space == b.Space &&
		filterModalitiesEqual(a.Filter, b.Filter)
}

func candidateModality(c quivrplugin.Candidate, fromVisual bool) string {
	if m := strings.TrimSpace(c.Modality); m != "" {
		return m
	}
	if fromVisual || c.Region != nil {
		return "image"
	}
	return "text"
}

func isJointImageCandidate(c quivrplugin.Candidate) bool {
	return c.Region != nil && strings.HasPrefix(c.Region.Label, "joint")
}

func isVisualCropCandidate(c quivrplugin.Candidate) bool {
	return c.Region != nil && strings.HasPrefix(c.Region.Label, "visual_crop_")
}

// filterNonCropVisualCandidates removes pure-I2I corner-crop segments from T2I
// scoring, falling back to the original list if every candidate is a crop so
// empty results never occur.
func filterNonCropVisualCandidates(cands []quivrplugin.Candidate) []quivrplugin.Candidate {
	if len(cands) == 0 {
		return cands
	}
	kept := make([]quivrplugin.Candidate, 0, len(cands))
	for _, c := range cands {
		if !isVisualCropCandidate(c) {
			kept = append(kept, c)
		}
	}
	if len(kept) == 0 {
		return cands
	}
	return kept
}

// fuseImageToImage deduplicates visual near_vector candidates by record,
// routing strictly to pure-visual segments (skipping joint image+text segments
// unless every candidate is joint) and keeping the highest-scoring segment per
// record with deterministic tie-breaks.
func fuseImageToImage(visualCands []quivrplugin.Candidate) []*recordBundle {
	if len(visualCands) == 0 {
		return nil
	}
	pureVisual := make([]quivrplugin.Candidate, 0, len(visualCands))
	for _, c := range visualCands {
		if !isJointImageCandidate(c) {
			pureVisual = append(pureVisual, c)
		}
	}
	if len(pureVisual) > 0 {
		visualCands = pureVisual
	}
	byRecord := make(map[string]*recordBundle, len(visualCands))
	for _, c := range visualCands {
		if c.Modality == "" {
			c.Modality = "image"
		}
		key := recordKey(c)
		b, ok := byRecord[key]
		if !ok {
			byRecord[key] = &recordBundle{
				RecordID:    key,
				Title:       strings.TrimSpace(c.Title),
				BestSeg:     c,
				HasBestSeg:  true,
				DenseScore:  c.Score,
				HasDense:    true,
				Modality:    candidateModality(c, true),
				Stage1Score: c.Score,
				FinalScore:  c.Score,
				LegsMatched: 1,
				Explanation: "newsroom(image,legs=1)",
			}
			continue
		}
		if c.Score > b.FinalScore || (c.Score == b.FinalScore && c.SegmentID < b.BestSeg.SegmentID) {
			b.BestSeg = c
			b.DenseScore = c.Score
			b.Stage1Score = c.Score
			b.FinalScore = c.Score
			b.Modality = candidateModality(c, true)
			if b.Title == "" {
				b.Title = strings.TrimSpace(c.Title)
			}
		}
	}
	bundles := make([]*recordBundle, 0, len(byRecord))
	for _, b := range byRecord {
		bundles = append(bundles, b)
	}
	sortBundlesDeterministic(bundles)
	return bundles
}
