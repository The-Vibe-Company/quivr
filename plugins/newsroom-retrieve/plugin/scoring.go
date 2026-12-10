package plugin

import (
	"math"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// recordBundle aggregates all evidence retrieved for one Record across
// retrieval legs and ungrouped dense passages.
type recordBundle struct {
	RecordID             string
	Title                string
	CommonMetadata       *quivrplugin.CommonMetadata
	TotalPassages        int
	LeadPassage          string
	LeadPassageFromDense bool
	BestSeg              quivrplugin.Candidate
	HasBestSeg           bool
	LeadSeg              *quivrplugin.Candidate
	LeadFromDense        bool
	DeepBestSeg          *quivrplugin.Candidate
	DeepFromDense        bool
	SecondSeg            *quivrplugin.Candidate
	DenseScore           float64
	HasDense             bool
	DenseRank            int
	LexicalScore         float64
	HasLexical           bool
	LexicalRank          int
	LexSeg               *quivrplugin.Candidate
	FirstP               float64
	HasFirstP            bool
	MaxP                 float64
	HasUngrouped         bool
	PassageCount         int
	Extra                map[string]legHit
	Modality             string
	Stage1Score          float64
	FinalScore           float64
	// RerankScore is the cross-encoder score in the configured score space.
	RerankScore    float64
	HasRerankScore bool
	// NearDup marks a Record folded as a near-duplicate before reranking.
	NearDup     bool
	LegsMatched int
	Explanation string
}

func (b *recordBundle) effectiveModality() string {
	if b.Modality != "" {
		return b.Modality
	}
	if b.HasBestSeg {
		return candidateModality(b.BestSeg, false)
	}
	return "text"
}

func (b *recordBundle) isSinglePassage() bool {
	return b.TotalPassages == 1
}

type legHit struct {
	Score float64
	Rank  int
}

type legStats struct {
	mean float64
	std  float64
	min  float64
	max  float64
	n    int
	// asinh memoizes the leg-invariant asinh_rrf bounds so the per-candidate
	// fusion loop evaluates math.Asinh once per candidate instead of three
	// times. nil (zero-value legStats) disables memoization.
	asinh *atomic.Pointer[asinhBounds]
}

// asinhBounds holds asinh((min-mean)/std/scale) and asinh((max-mean)/std/scale)
// for one leg and one scale. Values are immutable once published.
type asinhBounds struct {
	scale  float64
	lo, hi float64
}

// asinhLoHi returns the leg's asinh bounds for scale, computing them with the
// exact same expression as the per-candidate term so results are bit-identical.
func (st legStats) asinhLoHi(scale float64) (lo, hi float64) {
	if st.asinh != nil {
		if c := st.asinh.Load(); c != nil && c.scale == scale {
			return c.lo, c.hi
		}
	}
	lo = math.Asinh((st.min - st.mean) / st.std / scale)
	hi = math.Asinh((st.max - st.mean) / st.std / scale)
	if st.asinh != nil {
		st.asinh.Store(&asinhBounds{scale: scale, lo: lo, hi: hi})
	}
	return lo, hi
}

func computeLegStats(cands []quivrplugin.Candidate) legStats {
	n := len(cands)
	if n == 0 {
		return legStats{}
	}
	minV, maxV := cands[0].Score, cands[0].Score
	sum := 0.0
	for _, c := range cands {
		sum += c.Score
		if c.Score < minV {
			minV = c.Score
		}
		if c.Score > maxV {
			maxV = c.Score
		}
	}
	mean := sum / float64(n)
	varSq := 0.0
	for _, c := range cands {
		d := c.Score - mean
		varSq += d * d
	}
	std := math.Sqrt(varSq / float64(n))
	st := legStats{mean: mean, std: std, min: minV, max: maxV, n: n}
	if n > 1 && std >= 1e-9 {
		st.asinh = new(atomic.Pointer[asinhBounds])
	}
	return st
}

// Stage-1 fusion modes accepted by the "fusion" setting.
const (
	fusionConvex   = "convex"
	fusionDBSF     = "dbsf"
	fusionRRF      = "rrf"
	fusionZScore   = "zscore"
	fusionAsinhRRF = "asinh_rrf"
)

// fusionSpec carries the per-leg normalization parameters. The asinh_rrf rank
// constant and score weight differ for photo legs (see configuration.fusionSpec).
type fusionSpec struct {
	Mode        string
	RRFK        float64
	AsinhScale  float64
	AsinhWeight float64
	AsinhK      float64
}

func normalizeLegScore(score float64, rank int, st legStats, spec fusionSpec) float64 {
	switch spec.Mode {
	case fusionRRF:
		rrfK := spec.RRFK
		if rrfK <= 0 {
			rrfK = 60
		}
		return 1.0 / (rrfK + float64(rank))
	case fusionConvex:
		if st.n <= 1 || st.max-st.min < 1e-12 {
			return 1.0
		}
		return clamp01((score - st.min) / (st.max - st.min))
	case fusionZScore:
		// Unclipped per-leg z-score: keeps the separation of strong outliers that
		// dbsf saturates at +-3 sigma. A flat or single-candidate leg is neutral.
		if st.n <= 1 || st.std < 1e-9 {
			return 0
		}
		return (score - st.mean) / st.std
	case fusionAsinhRRF:
		return asinhRRFScore(score, rank, st, spec)
	default: // dbsf: 0.5 + (s - mu) / (6 * sigma), clamped [0, 1]
		if st.n <= 1 || st.std < 1e-9 {
			return 0.5
		}
		return clamp01(0.5 + (score-st.mean)/(6.0*st.std))
	}
}

// asinhRRFScore blends a smooth score term with a reciprocal-rank term:
//
//	alpha*u + (1-alpha)*(k+1)/(k+rank)
//
// where u is asinh((s-mean)/std/scale) min-max normalized over the leg's
// candidates. asinh is strictly increasing, so the leg's min and max map to the
// extremes of u without a second pass; it compresses outliers smoothly instead
// of clipping them. A flat or single-candidate leg gets the neutral u = 0.5.
// A Record missing from the leg contributes nothing (0.0 floor). The leg
// bounds are invariant across candidates and memoized on st (see asinhLoHi).
func asinhRRFScore(score float64, rank int, st legStats, spec fusionSpec) float64 {
	scale := spec.AsinhScale
	if scale <= 0 {
		scale = 3.0
	}
	k := spec.AsinhK
	if k <= 0 {
		k = 60
	}
	alpha := clamp01(spec.AsinhWeight)
	u := 0.5
	if st.n > 1 && st.std >= 1e-9 {
		lo, hi := st.asinhLoHi(scale)
		if hi-lo > 1e-12 {
			u = clamp01((math.Asinh((score-st.mean)/st.std/scale) - lo) / (hi - lo))
		}
	}
	if rank < 1 {
		rank = 1
	}
	return alpha*u + (1-alpha)*(k+1)/(k+float64(rank))
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func candidateBodyText(c quivrplugin.Candidate) string {
	if c.PassageText != "" {
		return c.PassageText
	}
	return c.Text
}

// isLeadSegment reports whether c is the opening/lead segment of its Record.
// Prefers exact Plugin API 0.21 passage_ordinal/total_passages when populated,
// falling back gracefully to PartKey/SourceRanges/Start heuristics when nil/0.
func isLeadSegment(c quivrplugin.Candidate) bool {
	if c.PassageOrdinal != nil {
		return *c.PassageOrdinal == 0
	}
	if c.TotalPassages == 1 {
		return true
	}
	if c.PartKey == "title" {
		return true
	}
	if len(c.SourceRanges) > 0 {
		for _, r := range c.SourceRanges {
			if r.PartKey == "title" || r.Start == 0 {
				return true
			}
		}
		return false
	}
	return c.Start == 0
}

// passageDepthFactor returns normalized relative depth in (0, 1] for a deep
// passage when exact passage_ordinal (> 0) and total_passages (> 1) are known.
func passageDepthFactor(c quivrplugin.Candidate, totalPassages int) (float64, bool) {
	if c.PassageOrdinal == nil || *c.PassageOrdinal <= 0 {
		return 0, false
	}
	total := totalPassages
	if c.TotalPassages > total {
		total = c.TotalPassages
	}
	if total <= 1 {
		return 0, false
	}
	return clamp01(float64(*c.PassageOrdinal) / float64(total-1)), true
}

// stripLeadingTitle removes a duplicated headline line from the start of a
// packed lead passage when explicit Candidate.Title is already emitted in
// [TITLE], avoiding repeated headline text without altering inline prose.
func stripLeadingTitle(title, lead string) string {
	title = strings.TrimSpace(title)
	lead = strings.TrimSpace(lead)
	if title == "" || lead == "" || !strings.HasPrefix(lead, title) {
		return lead
	}
	rest := lead[len(title):]
	if rest == "" {
		return ""
	}
	if rest[0] == '\n' || rest[0] == '\r' {
		return strings.TrimSpace(rest)
	}
	return lead
}

// sliceSourceRanges extracts each SourceRange's exact rune span from PassageText
// using sr.End - sr.Start + separator rune length, so body text containing "\n\n"
// never breaks range splitting. Parts are zero-copy substrings of PassageText;
// invalid UTF-8 falls back to the []rune path, which rewrites bad bytes to
// U+FFFD, so the returned text is identical in every case.
func sliceSourceRanges(c quivrplugin.Candidate) ([]string, bool) {
	if len(c.SourceRanges) <= 1 || c.PassageText == "" {
		return nil, false
	}
	text := c.PassageText
	sepLen := utf8.RuneCountInString(c.SourceSeparator)
	expected := 0
	for i, sr := range c.SourceRanges {
		w := sr.End - sr.Start
		if w < 0 {
			return nil, false
		}
		expected += w
		if i > 0 {
			expected += sepLen
		}
	}
	if len(text) < expected {
		return nil, false // fewer bytes than runes needed
	}
	if isASCII(text) {
		// Rune offsets are byte offsets.
		if expected != len(text) {
			return nil, false
		}
		parts := make([]string, len(c.SourceRanges))
		pos := 0
		for i, sr := range c.SourceRanges {
			if i > 0 {
				pos += sepLen
			}
			w := sr.End - sr.Start
			parts[i] = text[pos : pos+w]
			pos += w
		}
		return parts, true
	}
	// One pass: decode runes, record the byte offset of every range boundary,
	// and detect invalid UTF-8 (which the []rune path rewrites to U+FFFD).
	parts := make([]string, len(c.SourceRanges))
	var boundsBuf [16]int
	bounds := boundsBuf[:0] // byte offsets: start_0, end_0, start_1, end_1, ...
	ri, wantRune, off, runes := 0, 0, 0, 0
	valid := true
	nextBound := func() {
		// Rune index of the next boundary (start or end of range ri/2).
		k := len(bounds)
		ri = k / 2
		if k%2 == 0 {
			if ri > 0 {
				wantRune += sepLen
			}
		} else {
			wantRune += c.SourceRanges[ri].End - c.SourceRanges[ri].Start
		}
	}
	nextBound()
	for {
		for len(bounds) < 2*len(c.SourceRanges) && runes == wantRune {
			bounds = append(bounds, off)
			if len(bounds) < 2*len(c.SourceRanges) {
				nextBound()
			}
		}
		if off >= len(text) {
			break
		}
		if text[off] < utf8.RuneSelf {
			off++
		} else {
			r, sz := utf8.DecodeRuneInString(text[off:])
			if r == utf8.RuneError && sz == 1 {
				valid = false
			}
			off += sz
		}
		runes++
	}
	if runes != expected {
		return nil, false
	}
	if !valid {
		runes := []rune(text)
		pos := 0
		for i, sr := range c.SourceRanges {
			if i > 0 {
				pos += sepLen
			}
			w := sr.End - sr.Start
			parts[i] = string(runes[pos : pos+w])
			pos += w
		}
		return parts, true
	}
	for i := range parts {
		parts[i] = text[bounds[2*i]:bounds[2*i+1]]
	}
	return parts, true
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// extractTitleAndLead returns the headline (preferring explicit Candidate.Title
// over PartKey=="title"/SourceRanges heuristics) and the opening lead excerpt
// (first leadChars runes of the opening passage or hydrated Candidate.LeadPassage).
func extractTitleAndLead(b *recordBundle, leadChars int) (title, lead string) {
	if leadChars <= 0 {
		leadChars = 250
	}
	title = strings.TrimSpace(b.Title)
	inspect := func(c quivrplugin.Candidate) {
		if title == "" {
			title = strings.TrimSpace(c.Title)
		}
		if parts, ok := sliceSourceRanges(c); ok {
			leadSeg := isLeadSegment(c)
			for i, sr := range c.SourceRanges {
				if sr.PartKey == "title" {
					if title == "" {
						title = strings.TrimSpace(parts[i])
					}
				} else if lead == "" && (sr.Start == 0 || leadSeg) {
					lead = truncateRunes(strings.TrimSpace(parts[i]), leadChars)
				}
			}
			return
		}
		txt := strings.TrimSpace(candidateBodyText(c))
		if txt == "" {
			return
		}
		if c.PartKey == "title" && len(c.SourceRanges) <= 1 {
			if title == "" {
				title = txt
			}
			return
		}
		if isLeadSegment(c) && lead == "" {
			lead = truncateRunes(stripLeadingTitle(title, txt), leadChars)
		}
	}
	if b.LeadSeg != nil {
		inspect(*b.LeadSeg)
	}
	if b.HasBestSeg && (b.LeadSeg == nil || b.BestSeg.SegmentID != b.LeadSeg.SegmentID) {
		inspect(b.BestSeg)
	}
	if lead == "" && b.LeadPassage != "" {
		if leadBody := stripLeadingTitle(title, b.LeadPassage); leadBody != "" {
			lead = truncateRunes(leadBody, leadChars)
		}
	}
	return title, lead
}

// extractOpeningParts separates a lead segment into (title, openingBody) cleanly
// whether the segment is a single body chunk, a title-only chunk, or a packed
// [title, body@0] segment. Prefers explicitTitle / Candidate.Title when present.
func extractOpeningParts(c quivrplugin.Candidate, explicitTitle string) (title, openingBody string) {
	title = strings.TrimSpace(explicitTitle)
	if title == "" {
		title = strings.TrimSpace(c.Title)
	}
	if parts, ok := sliceSourceRanges(c); ok {
		var bodyBuf strings.Builder
		for i, sr := range c.SourceRanges {
			seg := strings.TrimSpace(parts[i])
			if seg == "" {
				continue
			}
			if sr.PartKey == "title" {
				if title == "" {
					title = seg
				}
				continue
			}
			if bodyBuf.Len() > 0 {
				bodyBuf.WriteString("\n\n")
			}
			bodyBuf.WriteString(seg)
		}
		return title, bodyBuf.String()
	}
	txt := strings.TrimSpace(candidateBodyText(c))
	if c.PartKey == "title" && len(c.SourceRanges) <= 1 {
		if title == "" {
			title = txt
		}
		return title, ""
	}
	return title, stripLeadingTitle(title, txt)
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

// computePoolIDF computes smoothed BM25-style IDF weights for each query aspect
// across the candidate pool so rarer, higher-specificity aspects dominate.
func computePoolIDF(aspects []string, docSets []map[string]bool) []float64 {
	n := float64(len(docSets))
	idfs := make([]float64, len(aspects))
	for i, asp := range aspects {
		df := 0.0
		for _, set := range docSets {
			if set[asp] {
				df++
			}
		}
		idfs[i] = poolIDF(n, df)
	}
	return idfs
}

func poolIDF(n, df float64) float64 {
	return math.Log((n+1.0)/(df+0.5)) + 0.5
}

func scoreAspectCoverage(aspects []string, idfs []float64, docSet map[string]bool) float64 {
	if len(aspects) == 0 || len(docSet) == 0 {
		return 0
	}
	matched, total := 0.0, 0.0
	for i, asp := range aspects {
		total += idfs[i]
		if docSet[asp] {
			matched += idfs[i]
		}
	}
	if total == 0 {
		return 0
	}
	return matched / total
}

type stage1Confidence struct {
	Jaccard10   float64
	ScoreMargin float64
	DenseGap    float64
}

func distShapeQPP(cands []quivrplugin.Candidate) float64 {
	n := len(cands)
	if n < 6 {
		return 0
	}
	st := computeLegStats(cands)
	if st.std < 1e-9 {
		return 0
	}
	topMean := 0.0
	for i := 0; i < 5; i++ {
		topMean += cands[i].Score
	}
	topMean /= 5.0
	lo := min(24, n-1)
	hi := min(50, n)
	midMean := 0.0
	for i := lo; i < hi; i++ {
		midMean += cands[i].Score
	}
	midMean /= float64(max(1, hi-lo))
	return (topMean - midMean) / (st.std + 1e-9)
}

func computeStage1Confidence(dense, lexical []quivrplugin.Candidate, ranked []*recordBundle) stage1Confidence {
	conf := stage1Confidence{
		DenseGap: distShapeQPP(dense),
	}
	dTop := make(map[string]bool, 10)
	for _, c := range dense[:min(10, len(dense))] {
		dTop[recordKey(c)] = true
	}
	lTop := make(map[string]bool, 10)
	for _, c := range lexical[:min(10, len(lexical))] {
		lTop[recordKey(c)] = true
	}
	if len(dTop) > 0 && len(lTop) > 0 {
		inter := 0
		union := len(dTop)
		for k := range lTop {
			if dTop[k] {
				inter++
			} else {
				union++
			}
		}
		if union > 0 {
			conf.Jaccard10 = float64(inter) / float64(union)
		}
	}
	if len(ranked) >= 2 {
		top := ranked[0].FinalScore
		ref := ranked[min(9, len(ranked)-1)].FinalScore
		if top > 0 {
			conf.ScoreMargin = clamp01((top - ref) / top)
		}
	}
	return conf
}

type cascadeTier string

const (
	cascadeTierSkip cascadeTier = "skip"
	cascadeTierFast cascadeTier = "fast"
	cascadeTierFull cascadeTier = "full"
)

type cascadeThresholds struct {
	HighJaccard   float64
	HighMargin    float64
	HighDGap      float64
	MediumEnabled bool
	MediumJaccard float64
	MediumMargin  float64
	MediumDGap    float64
}

type cascadeDecision struct {
	Tier       cascadeTier
	Confidence stage1Confidence
}

// decideCascadeTier maps Stage-1 confidence signals to a 3-tier cascade action:
// high confidence skips reranking ("skip"), medium confidence runs a compact
// fast rerank ("fast") when enabled, and low confidence runs full reranking ("full").
func decideCascadeTier(conf stage1Confidence, th cascadeThresholds) cascadeTier {
	if conf.Jaccard10 >= th.HighJaccard &&
		conf.ScoreMargin >= th.HighMargin &&
		conf.DenseGap >= th.HighDGap {
		return cascadeTierSkip
	}
	if th.MediumEnabled &&
		conf.Jaccard10 >= th.MediumJaccard &&
		conf.ScoreMargin >= th.MediumMargin &&
		conf.DenseGap >= th.MediumDGap {
		return cascadeTierFast
	}
	return cascadeTierFull
}

func recordKey(c quivrplugin.Candidate) string {
	if c.RecordID != "" {
		return c.RecordID
	}
	return c.SegmentID
}

func joinUniqueTrimmed(lists ...[]string) string {
	seen := map[string]bool{}
	var out []string
	for _, list := range lists {
		for _, raw := range list {
			s := strings.TrimSpace(raw)
			if s == "" || seen[s] {
				continue
			}
			seen[s] = true
			out = append(out, s)
		}
	}
	return strings.Join(out, ", ")
}

func buildSurrogate(b *recordBundle, maxChars int) string {
	if !b.HasBestSeg || maxChars <= 0 {
		return ""
	}
	var parts [8]string
	out := parts[:0]
	explicitTitle := strings.TrimSpace(b.Title)
	if explicitTitle == "" {
		explicitTitle = strings.TrimSpace(b.BestSeg.Title)
	}
	bestIsLead := isLeadSegment(b.BestSeg)
	if bestIsLead {
		title, body := extractOpeningParts(b.BestSeg, explicitTitle)
		if title != "" {
			out = append(out, "[TITLE]: ", truncateRunes(title, min(300, maxChars)))
		}
		if body != "" {
			if len(out) > 0 {
				out = append(out, "\n\n")
			}
			out = append(out, "[LEAD]: ", body)
		}
		if b.SecondSeg != nil && b.SecondSeg.SegmentID != b.BestSeg.SegmentID {
			secondText := strings.TrimSpace(candidateBodyText(*b.SecondSeg))
			if secondText != "" {
				out = append(out, "\n\n[SUPPORTING PASSAGE]: ", truncateRunes(secondText, max(400, maxChars/3)))
			}
		}
	} else if b.LeadSeg != nil {
		title, leadBody := extractOpeningParts(*b.LeadSeg, explicitTitle)
		if title != "" {
			out = append(out, "[TITLE]: ", truncateRunes(title, min(300, maxChars/4)))
		}
		if leadBody != "" {
			if len(out) > 0 {
				out = append(out, "\n\n")
			}
			out = append(out, "[LEAD]: ", truncateRunes(leadBody, min(600, maxChars/2)))
		}
		bestText := strings.TrimSpace(candidateBodyText(b.BestSeg))
		if bestText != "" {
			if len(out) > 0 {
				out = append(out, "\n\n")
			}
			out = append(out, "[MATCHED DEEP PASSAGE]: ", bestText)
		}
	} else if leadText := strings.TrimSpace(b.LeadPassage); leadText != "" {
		title := explicitTitle
		leadBody := stripLeadingTitle(title, leadText)
		if title != "" {
			out = append(out, "[TITLE]: ", truncateRunes(title, min(300, maxChars/4)))
		}
		if leadBody != "" {
			if len(out) > 0 {
				out = append(out, "\n\n")
			}
			out = append(out, "[LEAD]: ", truncateRunes(leadBody, min(600, maxChars/2)))
		}
		bestText := strings.TrimSpace(candidateBodyText(b.BestSeg))
		if bestText != "" {
			if len(out) > 0 {
				out = append(out, "\n\n")
			}
			out = append(out, "[MATCHED DEEP PASSAGE]: ", bestText)
		}
	} else {
		if explicitTitle != "" {
			out = append(out, "[TITLE]: ", truncateRunes(explicitTitle, min(300, maxChars/4)))
			out = append(out, "\n\n")
		}
		bestText := strings.TrimSpace(candidateBodyText(b.BestSeg))
		out = append(out, "[DEEP BODY EXCERPT — NOT IN ARTICLE LEAD]: ", bestText)
	}
	return joinRerankParts(out, maxChars)
}

// buildRerankDoc builds the text surrogate for a head or recall-band hit.
func buildRerankDoc(b *recordBundle, maxChars int, lead bool) string {
	if lead {
		return buildLeadView(b, maxChars)
	}
	return buildSurrogate(b, maxChars)
}

// buildLeadView builds a compact title+lead view for the Recall Band, strictly
// bounded to maxChars runes.
func buildLeadView(b *recordBundle, maxChars int) string {
	if !b.HasBestSeg || maxChars <= 0 {
		return ""
	}
	explicitTitle := strings.TrimSpace(b.Title)
	if explicitTitle == "" {
		explicitTitle = strings.TrimSpace(b.BestSeg.Title)
	}
	var title, body string
	if b.LeadSeg != nil {
		title, body = extractOpeningParts(*b.LeadSeg, explicitTitle)
	} else if isLeadSegment(b.BestSeg) {
		title, body = extractOpeningParts(b.BestSeg, explicitTitle)
	} else if leadText := strings.TrimSpace(b.LeadPassage); leadText != "" {
		title = explicitTitle
		body = stripLeadingTitle(title, leadText)
	} else {
		return buildSurrogate(b, maxChars)
	}
	var parts [8]string
	out := parts[:0]
	if title != "" {
		out = append(out, "[TITLE]: ", truncateRunes(title, min(300, maxChars)))
	}
	if body != "" {
		if len(out) > 0 {
			out = append(out, "\n\n")
		}
		out = append(out, "[LEAD]: ", body)
	}
	return joinRerankParts(out, maxChars)
}

// joinRerankParts applies the document budget before copying any text.
// Keep even a partial label or separator if the legacy cut lands there.
func joinRerankParts(parts []string, remaining int) string {
	for i, part := range parts {
		for offset := range part {
			if remaining == 0 {
				parts[i] = part[:offset]
				return strings.Join(parts[:i+1], "")
			}
			remaining--
		}
	}
	return strings.Join(parts, "")
}

// zScores standardizes values per query: (v - mean) / std (0 when flat).
func zScores(vals []float64) []float64 {
	out := make([]float64, len(vals))
	if len(vals) == 0 {
		return out
	}
	mean := 0.0
	for _, v := range vals {
		mean += v
	}
	mean /= float64(len(vals))
	varSum := 0.0
	for _, v := range vals {
		d := v - mean
		varSum += d * d
	}
	std := math.Sqrt(varSum / float64(len(vals)))
	if std < 1e-9 {
		return out
	}
	for i, v := range vals {
		out[i] = (v - mean) / std
	}
	return out
}

// confidenceGateWeight scales the reranker blend weight w by the reranker's
// confidence: conf = max(rawLogits) mapped linearly from [lo, hi] onto [0, 1]
// and clamped. A low maximum margin means the cross-encoder found nothing it
// is sure about, so the Stage-1 signal keeps more weight. The gate is disabled
// (returns w) when hi <= lo or there are no logits.
func confidenceGateWeight(rawLogits []float64, w, lo, hi float64) float64 {
	if len(rawLogits) == 0 || !(hi > lo) {
		return w
	}
	conf := slices.Max(rawLogits)
	return w * math.Min(1, math.Max(0, (conf-lo)/(hi-lo)))
}

// gatedZBlend blends the z-scored pooled reranker logits with the z-scored
// Stage-1 scores using the confidence-gated weight wq (see
// confidenceGateWeight). Logits from every modality are pooled and standardized
// together; there is no per-modality transform. It returns the blended scores
// and the effective weight wq.
func gatedZBlend(rawLogits, base []float64, w, lo, hi float64) ([]float64, float64) {
	wq := confidenceGateWeight(rawLogits, w, lo, hi)
	zr, zb := zScores(rawLogits), zScores(base)
	out := make([]float64, len(rawLogits))
	for i := range out {
		out[i] = wq*zr[i] + (1-wq)*zb[i]
	}
	return out, wq
}

func minMaxNormalize(vals []float64) []float64 {
	out := make([]float64, len(vals))
	if len(vals) == 0 {
		return out
	}
	lo, hi := slices.Min(vals), slices.Max(vals)
	if hi-lo < 1e-12 {
		for i := range out {
			out[i] = 0.5
		}
		return out
	}
	for i, v := range vals {
		out[i] = (v - lo) / (hi - lo)
	}
	return out
}

func dedupByRecord(cands []quivrplugin.Candidate) []quivrplugin.Candidate {
	// Resolve the winning candidate per Record first so ties and duplicates
	// never move a whole Candidate around during the sort. winners maps a
	// Record key to its position in order, so no map range feeds the sort.
	winners := make(map[string]int, len(cands))
	order := make([]int, 0, len(cands))
	for i := range cands {
		key := recordKey(cands[i])
		if pos, ok := winners[key]; ok {
			if cands[i].Score > cands[order[pos]].Score {
				order[pos] = i
			}
			continue
		}
		winners[key] = len(order)
		order = append(order, i)
	}
	// Stand in for sort.SliceStable on the full candidate list: equal scores keep
	// the earliest original position, just like dedup after a stable sort. NaN
	// sorts after every finite score so the comparator is a strict order.
	slices.SortFunc(order, func(a, b int) int {
		sa, sb := cands[a].Score, cands[b].Score
		switch {
		case math.IsNaN(sa) && !math.IsNaN(sb):
			return 1
		case !math.IsNaN(sa) && math.IsNaN(sb):
			return -1
		case !math.IsNaN(sa) && !math.IsNaN(sb):
			switch {
			case sa > sb:
				return -1
			case sb > sa:
				return 1
			}
		}
		switch {
		case a < b:
			return -1
		case a > b:
			return 1
		default:
			return 0
		}
	})
	out := make([]quivrplugin.Candidate, len(order))
	for i, idx := range order {
		out[i] = cands[idx]
	}
	return out
}

func sortBundlesDeterministic(bundles []*recordBundle) {
	sort.SliceStable(bundles, func(i, j int) bool {
		if bundles[i].FinalScore != bundles[j].FinalScore {
			return bundles[i].FinalScore > bundles[j].FinalScore
		}
		return bundles[i].BestSeg.SegmentID < bundles[j].BestSeg.SegmentID
	})
}

// bimodalAlignSteepness is the logistic steepness, in logits, of both terms of
// the bimodal probability.
const bimodalAlignSteepness = 0.6

func meanSD(xs []float64) (float64, float64) {
	if len(xs) == 0 {
		return math.NaN(), 0
	}
	var sum float64
	for _, x := range xs {
		sum += x
	}
	mean := sum / float64(len(xs))
	var ss float64
	for _, x := range xs {
		ss += (x - mean) * (x - mean)
	}
	return mean, math.Sqrt(ss / float64(len(xs)))
}
