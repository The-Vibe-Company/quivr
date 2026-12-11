package weaviate

import (
	"context"
	"errors"
	"math"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"golang.org/x/sync/errgroup"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/keywords"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

const (
	// Bound text-based passage selection to the top items that can reach the
	// caller, plus modest headroom for candidates replacing entries rejected
	// during hydration. Tail items only need one valid segment for fusion and fallback.
	maxPassageSelectionItems    = retrieval.MaxLimit
	maxPassageSelectionHeadroom = 10
	minTopKPassageScan          = 256
	maxTopKPassageScan          = 512
	passagesPerTopItem          = 16
	maxTailPassageScan          = 512
	passagesPerTailItem         = 4
	missingPassageConcurrency   = 8

	// Minimum lexical information density for a substantive passage. Shorter
	// boilerplate fragments (headers, footers, page markers) rank below
	// substantive passages when both match (or neither matches) the query.
	minSubstantiveTerms = 8
	minSubstantiveRunes = 40

	// Within-item passage BM25 parameters. Flooring substantive passage length
	// keeps short notices from exploiting BM25 length normalization against
	// richer paragraphs.
	passageBM25K1       = 1.2
	passageBM25B        = 0.4
	passageBM25MinTerms = 24.0
)

// passageTerms compiles the distinct query terms once per analyzer. Passage
// selection scores each passage with minimum information density and within-item
// BM25 tie-breaking, taking the best score under any single analyzer.
type passageTerms struct {
	analyzer     keywords.Analyzer
	terms        map[string]struct{}
	orderedTerms []string
}

func itemPassageTerms(query string, analyzers []keywords.Analyzer) []passageTerms {
	compile := func(list []keywords.Analyzer) []passageTerms {
		var out []passageTerms
		for _, a := range list {
			terms := map[string]struct{}{}
			for word := range strings.FieldsSeq(a.Analyze(query)) {
				terms[word] = struct{}{}
			}
			if len(terms) > 0 {
				ordered := make([]string, 0, len(terms))
				for word := range terms {
					ordered = append(ordered, word)
				}
				sort.Strings(ordered)
				out = append(out, passageTerms{analyzer: a, terms: terms, orderedTerms: ordered})
			}
		}
		return out
	}
	if len(analyzers) == 0 {
		return compile([]keywords.Analyzer{keywords.Folded})
	}
	if out := compile(analyzers); len(out) > 0 {
		return out
	}
	// If configured analyzers drop every query token (for example, a query of
	// stopwords under a stemming analyzer), fall back to language-neutral folding
	// so passage selection still scores matches and information density.
	return compile([]keywords.Analyzer{keywords.Folded})
}

type passageScore struct {
	hasMatch    bool
	substantive bool
	coverage    int
	bm25        float64
	uniqueTerms int
	uniqueRunes int
}

func (s *passageScore) countUnique(word string, seen map[string]struct{}) {
	if _, ok := seen[word]; !ok {
		seen[word] = struct{}{}
		s.uniqueTerms++
		s.uniqueRunes += utf8.RuneCountInString(word)
	}
}

func (s *passageScore) finishDensity() {
	s.substantive = s.uniqueTerms >= minSubstantiveTerms && s.uniqueRunes >= minSubstantiveRunes
}

func betterPassage(a, b passageScore, segA, segB string) bool {
	if a.hasMatch != b.hasMatch {
		return a.hasMatch
	}
	if a.substantive != b.substantive {
		return a.substantive
	}
	if a.hasMatch {
		if a.coverage != b.coverage {
			return a.coverage > b.coverage
		}
		if a.bm25 != b.bm25 {
			return a.bm25 > b.bm25
		}
	} else {
		if a.uniqueTerms != b.uniqueTerms {
			return a.uniqueTerms > b.uniqueTerms
		}
		if a.uniqueRunes != b.uniqueRunes {
			return a.uniqueRunes > b.uniqueRunes
		}
	}
	return segA < segB
}

func pickBestPassage(group []itemRow, query []passageTerms) itemRow {
	n := len(group)
	scores := make([]passageScore, n)
	seen := map[string]struct{}{}
	folded := slices.IndexFunc(query, func(q passageTerms) bool { return q.analyzer.Name == keywords.Folded.Name })
	substantiveCount := 0
	if folded < 0 {
		for i, row := range group {
			clear(seen)
			for word := range strings.FieldsSeq(keywords.Folded.Analyze(row.Text)) {
				scores[i].countUnique(word, seen)
			}
			scores[i].finishDensity()
			if scores[i].substantive {
				substantiveCount++
			}
		}
	}

	tfs := make([]map[string]int, n)
	dls := make([]float64, n)
	df := map[string]int{}
	var idfs []float64
	adjust := func(q passageTerms, measureDensity bool) {
		clear(df)
		totalDL, substantiveDL := 0.0, 0.0
		for i, row := range group {
			count := 0
			terms := tfs[i]
			clear(terms)
			if measureDensity {
				clear(seen)
			}
			for word := range strings.FieldsSeq(q.analyzer.Analyze(row.Text)) {
				count++
				if measureDensity {
					scores[i].countUnique(word, seen)
				}
				if _, ok := q.terms[word]; ok {
					if terms == nil {
						terms = map[string]int{}
					}
					terms[word]++
				}
			}
			if measureDensity {
				scores[i].finishDensity()
				if scores[i].substantive {
					substantiveCount++
				}
			}
			for word := range terms {
				df[word]++
			}
			dl := float64(count)
			if scores[i].substantive {
				dl = max(dl, passageBM25MinTerms)
				substantiveDL += dl
			}
			tfs[i], dls[i] = terms, dl
			totalDL += dl
		}
		avgdl := max(totalDL/float64(n), 1.0)
		if substantiveCount > 0 {
			avgdl = max(substantiveDL/float64(substantiveCount), passageBM25MinTerms)
		}
		idfs = slices.Grow(idfs[:0], len(q.orderedTerms))
		for _, term := range q.orderedTerms {
			docs := float64(df[term])
			idfs = append(idfs, math.Log(1+(float64(n)-docs+0.5)/(docs+0.5)))
		}
		for i := range group {
			cov := len(tfs[i])
			if cov == 0 || cov < scores[i].coverage {
				continue
			}
			norm := 1 - passageBM25B + passageBM25B*(dls[i]/avgdl)
			bm25 := 0.0
			for j, term := range q.orderedTerms {
				freq := tfs[i][term]
				if freq == 0 {
					continue
				}
				tfNorm := (float64(freq) * (passageBM25K1 + 1)) / (float64(freq) + passageBM25K1*norm)
				bm25 += idfs[j] * tfNorm
			}
			if cov > scores[i].coverage || (cov == scores[i].coverage && bm25 > scores[i].bm25) {
				scores[i].hasMatch = true
				scores[i].coverage = cov
				scores[i].bm25 = bm25
			}
		}
	}
	if folded >= 0 {
		adjust(query[folded], true)
	}
	for i, q := range query {
		if i != folded {
			adjust(q, false)
		}
	}
	bestIdx := 0
	for i := 1; i < n; i++ {
		if betterPassage(scores[i], scores[bestIdx], group[i].SegmentID, group[bestIdx].SegmentID) {
			bestIdx = i
		}
	}
	return group[bestIdx]
}

var passageOrder = searchOrder{field: "segmentId"}

func passageSelectionLimit(q retrieval.Request, limit int) int {
	if q.Limit > 0 {
		// Keep modest headroom above q.Limit (including at retrieval.MaxLimit)
		// for candidates replacing entries filtered during hydration.
		headroom := min(q.Limit, maxPassageSelectionHeadroom)
		return min(limit, min(q.Limit, maxPassageSelectionItems)+headroom)
	}
	return min(limit, maxPassageSelectionItems)
}

func topPassageScanLimit(itemCount int) int {
	if itemCount <= 0 {
		return 0
	}
	ceiling := max(maxTopKPassageScan, min(maxItemPassages, itemCount*passagesPerTailItem))
	return min(ceiling, max(minTopKPassageScan, itemCount*passagesPerTopItem))
}

func tailPassageScanLimit(itemCount int) int {
	if itemCount <= 0 {
		return 0
	}
	ceiling := max(maxTailPassageScan, min(maxItemPassages, itemCount*2))
	return min(ceiling, max(itemCount, itemCount*passagesPerTailItem))
}

func versionFilter(items []content.Candidate) filter {
	seen := make(map[string]struct{}, len(items))
	ids := make([]string, 0, len(items))
	for _, c := range items {
		if _, ok := seen[c.VersionID]; ok {
			continue
		}
		seen[c.VersionID] = struct{}{}
		ids = append(ids, c.VersionID)
	}
	if len(ids) == 0 {
		return filter{}
	}
	return containsAny("versionId", ids)
}

// passageFilter is the passage filter of a search. exact is the full filter.
// pinned is the same filter without the object kind and modality clauses; it
// is valid only together with a versionId or segmentId pin, and
// searchPinnedPassages applies the dropped clauses in Go.
type passageFilter struct {
	exact      filter
	pinned     filter
	modalities []string
	pinnable   bool
}

// exactPassageFilter wraps a filter that must reach the server unchanged.
func exactPassageFilter(where filter) passageFilter {
	return passageFilter{exact: where}
}

// keepsPassage applies the clauses that pinned drops: the object is a passage
// or unified segment (not an item anchor, vector object or kindless legacy
// object) of a requested modality. The kind and modality properties use field
// tokenization, which matches the whole trimmed value, and an absent value
// never matches.
func (w passageFilter) keepsPassage(row itemRow) bool {
	switch strings.TrimSpace(row.Kind) {
	case "passage", segmentKind:
	default:
		return false
	}
	if len(w.modalities) == 0 {
		return true
	}
	modality := strings.TrimSpace(row.Modality)
	if modality == "" {
		return false
	}
	for _, m := range w.modalities {
		if strings.TrimSpace(m) == modality {
			return true
		}
	}
	return false
}

// pinnedPassageFields lists the properties keepsPassage reads. The modality
// property is requested only with a modality filter: modalityFilter has then
// reconciled it on every route, and an unknown property fails the query.
func (w passageFilter) pinnedPassageFields() []string {
	if len(w.modalities) > 0 {
		return []string{itemKind, modalityProperty}
	}
	return []string{itemKind}
}

// searchPinnedPassages returns the rows that searchRows would return for
// and(w.exact, pin) with the same order and limit, while sending only
// and(w.pinned, pin) to the server. pin must select by versionId or segmentId
// so the server touches small posting lists instead of corpus-sized kind and
// modality bitmaps. extraRows bounds the non-passage objects the window may
// hold, normally one item anchor per pinned Version.
//
// Parity: when the wider window is not full it holds every matching object,
// so filtering it in Go and cutting it at limit gives the exact window. When
// it is full, the filtered prefix is exact as long as it still reaches limit.
// Otherwise vector objects or other modalities crowded the window, and the
// exact query runs instead, so no passage can be lost to the extra rows.
func (s *Store) searchPinnedPassages(ctx context.Context, collection string, w passageFilter, pin filter, order searchOrder, limit, extraRows int, text bool, display ...string) ([]itemRow, error) {
	if !w.pinnable || pin.operator == 0 || limit <= 0 {
		return s.searchRows(ctx, collection, searchBranch{}, and(w.exact, pin), order, limit, true, text, display...)
	}
	window := limit + max(0, extraRows)
	if len(w.modalities) > 0 && !text {
		// Segments of other modalities share the Version posting lists. A
		// metadata row is small, so double the window rather than fall back.
		window += limit
	}
	rows, err := s.searchRowFields(ctx, collection, searchBranch{}, and(w.pinned, pin), order, window, true, text, w.pinnedPassageFields(), display)
	if err == nil {
		complete := len(rows) < window
		kept := slices.DeleteFunc(rows, func(row itemRow) bool { return !w.keepsPassage(row) })
		if complete || len(kept) >= limit {
			return kept[:min(len(kept), limit)], nil
		}
	} else if text || !errors.Is(err, errResponseLimit) || ctx.Err() != nil {
		// Item anchors carry no text, so a text window over its byte budget
		// would be over it exactly too; callers own that recovery.
		return nil, err
	}
	// The wider window crowded out passages or its extra metadata rows broke
	// the byte budget: run the exact query.
	return s.searchRows(ctx, collection, searchBranch{}, and(w.exact, pin), order, limit, true, text, display...)
}

func groupPassageRows(rows []itemRow) (map[candidateID]itemRow, map[candidateID][]itemRow) {
	best := make(map[candidateID]itemRow, len(rows))
	ambiguous := map[candidateID][]itemRow{}
	addPassageRows(best, ambiguous, rows)
	return best, ambiguous
}

func addPassageRows(best map[candidateID]itemRow, ambiguous map[candidateID][]itemRow, rows []itemRow) {
	seenSegments := make(map[candidateID]struct{}, len(rows)+len(best))
	for _, row := range best {
		seenSegments[rowCandidateKey(row, false)] = struct{}{}
	}
	for _, group := range ambiguous {
		for _, row := range group {
			seenSegments[rowCandidateKey(row, false)] = struct{}{}
		}
	}
	for _, row := range rows {
		if row.SegmentID == "" {
			continue
		}
		segment := rowCandidateKey(row, false)
		if _, dup := seenSegments[segment]; dup {
			continue
		}
		seenSegments[segment] = struct{}{}
		key := rowCandidateKey(row, true)
		first, seen := best[key]
		if !seen {
			best[key] = row
		} else {
			if len(ambiguous[key]) == 0 {
				ambiguous[key] = append(ambiguous[key], first)
			}
			ambiguous[key] = append(ambiguous[key], row)
		}
	}
}

func missingCandidates(items []content.Candidate, present map[candidateID]itemRow) []content.Candidate {
	var missing []content.Candidate
	for _, c := range items {
		if _, ok := present[candidateKey(c, true)]; !ok {
			missing = append(missing, c)
		}
	}
	return missing
}

// recoverMissingPassages guarantees that a high-passage item filling a shared
// segmentId-ordered scan window cannot starve other ranked versions.
func (s *Store) recoverMissingPassages(ctx context.Context, collection string, passageWhere passageFilter, missing []content.Candidate, perVersionLimit int) ([]itemRow, error) {
	seen := make(map[string]struct{}, len(missing))
	versions := make([]string, 0, len(missing))
	for _, c := range missing {
		if c.VersionID == "" {
			continue
		}
		if _, ok := seen[c.VersionID]; ok {
			continue
		}
		seen[c.VersionID] = struct{}{}
		versions = append(versions, c.VersionID)
	}
	if len(versions) == 0 {
		return nil, nil
	}
	results := make([][]itemRow, len(versions))
	group, gctx := errgroup.WithContext(ctx)
	group.SetLimit(missingPassageConcurrency)
	for i, ver := range versions {
		goRecover(gctx, group, "recover_missing_passages", func() error {
			// One item anchor shares the Version's posting list.
			rows, err := s.searchPinnedPassages(gctx, collection, passageWhere, equal("versionId", ver), passageOrder, perVersionLimit, 1, false)
			results[i] = rows
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	var out []itemRow
	for _, rows := range results {
		out = append(out, rows...)
	}
	return out, nil
}

// Choose a representative only where text affects the answer. Ungrouped
// candidates all keep their segment IDs. With relative-score fusion a dense
// match supplies the representative and the sparse score is independent of it.
func (s *Store) resolveAmbiguousPassages(ctx context.Context, collection string, where passageFilter, best map[candidateID]itemRow, ambiguous map[candidateID][]itemRow, query []passageTerms) (bool, error) {
	if len(ambiguous) == 0 {
		return false, nil
	}
	// Pin the text read to the canonical rows in the metadata window.
	// The same segment ID can appear in more than one generation.
	var rows []itemRow
	for _, group := range ambiguous {
		rows = append(rows, group...)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].GenerationID == rows[j].GenerationID {
			return rows[i].SegmentID < rows[j].SegmentID
		}
		return rows[i].GenerationID < rows[j].GenerationID
	})
	var idFilter filter
	if tenantFrom(ctx) != "" {
		segIDs := make([]string, 0, len(rows))
		seen := make(map[string]struct{}, len(rows))
		for _, row := range rows {
			if _, ok := seen[row.SegmentID]; !ok {
				seen[row.SegmentID] = struct{}{}
				segIDs = append(segIDs, row.SegmentID)
			}
		}
		idFilter = containsAny("segmentId", segIDs)
	} else {
		var clauses []filter
		for i := 0; i < len(rows); {
			genID := rows[i].GenerationID
			var segIDs []string
			for i < len(rows) && rows[i].GenerationID == genID {
				if len(segIDs) == 0 || segIDs[len(segIDs)-1] != rows[i].SegmentID {
					segIDs = append(segIDs, rows[i].SegmentID)
				}
				i++
			}
			clauses = append(clauses, and(equal("generationId", genID), containsAny("segmentId", segIDs)))
		}
		if len(clauses) == 1 {
			idFilter = clauses[0]
		} else {
			idFilter = or(clauses...)
		}
	}
	// Reserve room for the seed and replacement of a segment during a swap.
	// Item anchors carry no segmentId, so the pinned window needs no extra rows.
	textRows, err := s.searchPinnedPassageText(ctx, collection, where, idFilter, passageOrder, 2*len(rows), 0)
	if errors.Is(err, errResponseLimit) {
		// Retain the canonical first passage already captured per item in the
		// metadata window for byte-limit recovery.
		return true, nil
	}
	if err != nil {
		return false, err
	}
	byItem := make(map[candidateID][]itemRow, len(ambiguous))
	seenSegments := make(map[candidateID]struct{}, len(textRows))
	for _, row := range textRows {
		if row.SegmentID == "" {
			continue
		}
		segment := rowCandidateKey(row, false)
		if _, dup := seenSegments[segment]; dup {
			continue
		}
		seenSegments[segment] = struct{}{}
		key := rowCandidateKey(row, true)
		if len(ambiguous[key]) == 0 {
			continue
		}
		byItem[key] = append(byItem[key], row)
	}
	for key, group := range byItem {
		best[key] = pickBestPassage(group, query)
	}
	return false, nil
}
