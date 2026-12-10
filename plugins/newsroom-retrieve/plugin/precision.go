package plugin

import (
	"math"
	"slices"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// Precision and speed knobs. Every one is opt-in: the zero value (or the
// documented default) leaves requests and rankings exactly as before.

const (
	entityGateSingle = "single"
	entityGateMulti  = "multi"

	// nearDupMinTokens is the smallest title+lead token set that can be folded:
	// shorter texts share too few tokens for Jaccard to mean "same story".
	nearDupMinTokens = 4
)

func validatePrecision(cfg *configuration) error {
	if cfg.AbstentionLogitFloor != nil && !(*cfg.AbstentionLogitFloor >= -30 && *cfg.AbstentionLogitFloor <= 30) {
		return quivrplugin.TerminalSearchError("invalid_configuration", "abstention_logit_floor must be between -30 and 30")
	}
	if cfg.SoftAbstention && cfg.AbstentionLogitFloor == nil {
		return quivrplugin.TerminalSearchError("invalid_configuration", "soft_abstention requires abstention_logit_floor")
	}
	if !(cfg.BM25SoftAndRatio >= 0 && cfg.BM25SoftAndRatio <= 1) || cfg.BM25SoftAndMinAspects < 2 || cfg.BM25SoftAndMinAspects > 32 {
		return quivrplugin.TerminalSearchError("invalid_configuration", "bm25_soft_and_ratio must be between 0 and 1 and bm25_soft_and_min_aspects between 2 and 32")
	}
	if !(cfg.LexicalCoveragePower >= 0 && cfg.LexicalCoveragePower <= 4) {
		return quivrplugin.TerminalSearchError("invalid_configuration", "lexical_coverage_power must be between 0 and 4")
	}
	if cfg.EntityGateMode == "" {
		cfg.EntityGateMode = entityGateSingle
	}
	if cfg.EntityGateMode != entityGateSingle && cfg.EntityGateMode != entityGateMulti {
		return quivrplugin.TerminalSearchError("invalid_configuration", "entity_gate_mode must be \"single\" or \"multi\"")
	}
	if !(cfg.EntityGateProximity >= 0 && cfg.EntityGateProximity <= 2) {
		return quivrplugin.TerminalSearchError("invalid_configuration", "entity_gate_proximity must be between 0 and 2")
	}
	if !(cfg.NearDupJaccard >= 0 && cfg.NearDupJaccard <= 1) {
		return quivrplugin.TerminalSearchError("invalid_configuration", "near_dup_jaccard must be between 0 and 1")
	}
	return nil
}

// softAndMatch returns the Plugin API 0.24 soft-AND keyword operator for a
// BM25 leg: "or" with a minimum of ceil(bm25_soft_and_ratio * n) matching
// tokens, where n counts the distinct word tokens of query the engine will
// see. It returns nil (plain or) when the ratio is 0, the query has fewer than
// bm25_soft_and_min_aspects tokens, or the minimum would be 1.
func (c configuration) softAndMatch(query string) *quivrplugin.KeywordMatch {
	if !(c.BM25SoftAndRatio > 0) {
		return nil
	}
	seen := make(map[string]struct{}, wordCountHint(query))
	forEachWord(query, func(tok string) {
		if f := foldWord(tok); f != "" {
			seen[f] = struct{}{}
		}
	})
	n := len(seen)
	if n < c.BM25SoftAndMinAspects {
		return nil
	}
	minimum := min(n, int(math.Ceil(c.BM25SoftAndRatio*float64(n)-1e-9)))
	if minimum <= 1 {
		return nil
	}
	return &quivrplugin.KeywordMatch{Operator: "or", MinimumOrTokensMatch: minimum}
}

// foldNearDuplicates is the opt-in pre-rerank near-duplicate folding. Walking
// the Stage-1 order, a text Record whose title+lead token set has Jaccard
// similarity of at least tau with an earlier kept Record of the rerank window
// is folded: the window instead takes the next distinct Record, so the
// reranker budget is spent on distinct stories, and the folded Record moves to
// position horizon (at least window: the end of everything the reranker may
// score, such as the Recall Band). Folded Records keep their relative order
// and stay in the result, with their scores capped at their new predecessor's
// so the order stays score-monotone. Photos are never folded: a series of
// photos legitimately shares one caption. tau 0 disables folding.
func foldNearDuplicates(bundles []*recordBundle, window, horizon int, tau float64, leadChars int) []*recordBundle {
	if !(tau > 0) || window <= 0 || len(bundles) < 2 {
		return bundles
	}
	var kept, folded []*recordBundle
	// Only kept sets large enough to fold against are compared; the order of
	// comparisons does not matter since any match folds.
	var keptSets [][]int32
	dict := newTokenDict(min(window, len(bundles)))
	i := 0
	for ; i < len(bundles) && len(kept) < window; i++ {
		b := bundles[i]
		var set []int32
		if !isPhotoBundle(b) {
			title, lead := extractTitleAndLead(b, leadChars)
			set = dict.titleLeadSet(title, lead)
		}
		dup := false
		if len(set) >= nearDupMinTokens {
			for _, k := range keptSets {
				if jaccardAtLeast(set, k, tau) {
					dup = true
					break
				}
			}
		}
		if dup {
			folded = append(folded, b)
			continue
		}
		kept = append(kept, b)
		if len(set) >= nearDupMinTokens {
			keptSets = append(keptSets, set)
		}
	}
	if len(folded) == 0 {
		return bundles
	}
	rest := bundles[i:]
	split := min(len(rest), max(0, horizon-len(kept)))
	out := make([]*recordBundle, 0, len(bundles))
	out = append(out, kept...)
	out = append(out, rest[:split]...)
	ceiling := out[len(out)-1].FinalScore
	for _, b := range folded {
		b.FinalScore = math.Min(b.FinalScore, ceiling)
		b.NearDup = true
		appendExplanationTag(b, "near_dup")
		out = append(out, b)
	}
	return append(out, rest[split:]...)
}

// foldUnrerankedTextNearDuplicates folds near-duplicates on a text path that
// never runs applyTextRerank (fast mode or a cascade skip), parking them just
// past the returned page. Image-only scopes stay untouched, matching the
// reranked path, and a zero near_dup_jaccard leaves the bundles unchanged.
func foldUnrerankedTextNearDuplicates(req *quivrplugin.SearchRequest, cfg configuration, bundles []*recordBundle) []*recordBundle {
	if !(cfg.NearDupJaccard > 0) || req.Limit <= 0 || len(bundles) < 2 || isImageOnlyScope(req.Scope.Modalities) {
		return bundles
	}
	return foldNearDuplicates(bundles, req.Limit, req.Limit, cfg.NearDupJaccard, cfg.LeadChars)
}

// bandTailLen is the part of tail the Recall Band may reach: near-duplicates
// folded to the end of a pool shorter than the band are never band-scored.
func bandTailLen(tail []*recordBundle) int {
	n := len(tail)
	for n > 0 && tail[n-1].NearDup {
		n--
	}
	return n
}

func jaccard(a, b map[string]bool) float64 {
	if len(a) == 0 && len(b) == 0 {
		return 0
	}
	small, large := a, b
	if len(small) > len(large) {
		small, large = large, small
	}
	inter := 0
	for t := range small {
		if large[t] {
			inter++
		}
	}
	return float64(inter) / float64(len(a)+len(b)-inter)
}

// jaccardAtLeast reports jaccard(A, B) >= tau for two token sets given as
// strictly increasing token ids (see tokenDict), bit-for-bit: every shortcut
// below only skips work whose outcome is already decided under the exact float
// expression float64(inter)/float64(|A|+|B|-inter) that jaccard returns.
//
//   - Cardinality bound: inter <= small and the union >= large, and IEEE
//     division is monotone in both operands, so the computed ratio never
//     exceeds float64(small)/float64(large). When that bound is below tau the
//     pair cannot qualify. (The bound is taken as a quotient, not as
//     small < tau*large, so it is the same rounded quantity the final test
//     compares and cannot disagree with it at the boundary.)
//   - Early exit: the computed ratio is non-decreasing in inter for a fixed
//     |A|+|B|, so "ratio >= tau" holds exactly when inter reaches the smallest
//     qualifying count, needed. The sorted merge stops as soon as inter reaches
//     needed (yes) or inter plus the unvisited members of either side can no
//     longer reach it (no).
func jaccardAtLeast(a, b []int32, tau float64) bool {
	small, large := len(a), len(b)
	if small > large {
		small, large = large, small
	}
	if large == 0 {
		return 0 >= tau // jaccard of two empty sets is 0
	}
	if !(float64(small)/float64(large) >= tau) {
		return false
	}
	needed, ok := jaccardNeeded(small, len(a)+len(b), tau)
	if !ok {
		return false
	}
	inter, i, j := 0, 0, 0
	for inter < needed {
		if inter+min(len(a)-i, len(b)-j) < needed {
			return false
		}
		switch x, y := a[i], b[j]; {
		case x == y:
			inter++
			i++
			j++
		case x < y:
			i++
		default:
			j++
		}
	}
	return true
}

// jaccardNeeded returns the least inter in [0, small] whose computed ratio
// float64(inter)/float64(total-inter) is at least tau, or false when none is.
// The closed-form estimate solves inter/(total-inter) = tau; the two loops
// correct it against the exact float predicate, which is monotone in inter.
func jaccardNeeded(small, total int, tau float64) (int, bool) {
	reaches := func(inter int) bool { return float64(inter)/float64(total-inter) >= tau }
	needed := max(0, min(small, int(math.Ceil(tau*float64(total)/(1+tau)))))
	for needed > 0 && reaches(needed-1) {
		needed--
	}
	for needed <= small && !reaches(needed) {
		needed++
	}
	return needed, needed <= small
}

// tokenDict interns the content tokens of one folding pass so each title+lead
// token set becomes a sorted, duplicate-free []int32: interning is injective,
// so set sizes and intersections are exactly those of the string sets, while
// comparing two sets is a linear merge instead of per-token map lookups.
// contentToken is pure, so raw words are memoized too: a word seen earlier in
// the pass (common in a result list about one topic) skips folding and
// stemming. Keys are substrings of the pass's own titles and leads, and the
// dictionary does not outlive the pass.
type tokenDict struct {
	ids     map[string]int32 // content token -> id
	words   map[string]int32 // raw word -> id, or -1 for no content token
	scratch []int32
	arena   []int32 // backing store of the returned sets
}

func newTokenDict(docs int) *tokenDict {
	hint := min(8*docs, 1024)
	return &tokenDict{
		ids:     make(map[string]int32, hint),
		words:   make(map[string]int32, hint),
		scratch: make([]int32, 0, 64),
		arena:   make([]int32, 0, min(32*docs, 4096)),
	}
}

func (d *tokenDict) wordID(word string) int32 {
	if id, ok := d.words[word]; ok {
		return id
	}
	id := int32(-1)
	if t := contentToken(word); t != "" {
		var ok bool
		if id, ok = d.ids[t]; !ok {
			id = int32(len(d.ids))
			d.ids[t] = id
		}
	}
	d.words[word] = id
	return id
}

// titleLeadSet is the token set of title + " " + lead without building the
// joined string: the joining space is a token separator, so the content tokens
// of the concatenation are exactly those of title followed by those of lead.
func (d *tokenDict) titleLeadSet(title, lead string) []int32 {
	d.scratch = d.scratch[:0]
	add := func(word string) {
		if id := d.wordID(word); id >= 0 {
			d.scratch = append(d.scratch, id)
		}
	}
	forEachWord(title, add)
	forEachWord(lead, add)
	if len(d.scratch) == 0 {
		return nil
	}
	slices.Sort(d.scratch)
	set := slices.Compact(d.scratch)
	start := len(d.arena)
	d.arena = append(d.arena, set...)
	return d.arena[start:len(d.arena):len(d.arena)]
}

// forEachWord calls fn with every field of strings.FieldsFunc(s,
// contentSeparator), in order, without allocating the field slice.
func forEachWord(s string, fn func(string)) {
	start := -1
	for i, r := range s {
		if contentSeparator(r) {
			if start >= 0 {
				fn(s[start:i])
				start = -1
			}
		} else if start < 0 {
			start = i
		}
	}
	if start >= 0 {
		fn(s[start:])
	}
}

// wordCountHint is a cheap map size hint: about one word per six bytes of
// prose, capped so a huge input does not over-reserve.
func wordCountHint(s string) int {
	return min(len(s)/6+1, 256)
}

// shouldAbstain reports whether the cross-encoder scored at least one record
// and every scored record falls below the configured relevance floor.
func shouldAbstain(bundles []*recordBundle, cfg configuration) bool {
	if cfg.AbstentionLogitFloor == nil || len(bundles) == 0 {
		return false
	}
	floor := *cfg.AbstentionLogitFloor
	scored := 0
	for _, b := range bundles {
		if !b.HasRerankScore {
			continue
		}
		scored++
		if b.RerankScore >= floor {
			return false
		}
	}
	return scored > 0
}
