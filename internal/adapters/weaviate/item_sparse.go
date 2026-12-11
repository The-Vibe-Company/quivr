package weaviate

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/keywords"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

// fieldAnalyzers lists the distinct analyzers fields name, in field order.
func fieldAnalyzers(fields []corpus.Field) []keywords.Analyzer {
	var out []keywords.Analyzer
	seen := map[string]bool{}
	for _, f := range fields {
		if a, ok := keywords.Lookup(f.Analyzer); ok && !seen[a.Name] {
			seen[a.Name] = true
			out = append(out, a)
		}
	}
	return out
}

func (s *Store) itemSparse(ctx context.Context, collection string, p *itemPartition, scope corpus.Scope, q retrieval.Request, limit int, grouped bool, sparse map[candidateID]content.Candidate, densePassages func() map[candidateID]content.Candidate, displayRows map[displayRowID]itemRow) error {
	where, matched, err := s.itemWhereMatched(ctx, p.routes, scope, q, "item")
	if err != nil || !matched {
		return err
	}
	requests := itemBM25(p, q.Query, q.KeywordMatch)
	query := itemPassageTerms(q.Query, p.analyzers)
	items := make(map[candidateID]content.Candidate, limit)
	stopTarget := limit
	if grouped {
		stopTarget = min(limit, max(passageSelectionLimit(q, limit), q.Limit))
	}
	// An ownerless item may not yet have passages from the selected
	// ingestion owner. Allow one refill at twice the candidate depth.
	for round, depth := 0, limit; round < 2; round, depth = round+1, min(maxItemPassages, depth*2) {
		results := make([][]itemRow, len(requests))
		copies, copyCtx := errgroup.WithContext(ctx)
		for i, branch := range requests {
			goRecover(copyCtx, copies, "item_bm25", func() error {
				rows, err := s.searchRows(copyCtx, collection, branch, where, searchOrder{}, depth, true, false)
				results[i] = rows
				return err
			})
		}
		if err := copies.Wait(); err != nil {
			return err
		}
		more := false
		for _, rows := range results {
			more = more || len(rows) == depth
			for _, row := range rows {
				keepBest(items, row.candidate(false), true)
			}
		}
		if len(items) == 0 {
			break
		}
		passageWhere, passageMatched, err := s.passageWhereMatched(ctx, p.routes, scope, q)
		if err != nil || !passageMatched {
			return err
		}
		ranked := ordered(items)
		if len(ranked) > depth {
			ranked = ranked[:depth]
		}
		var rows []itemRow
		var exhausted bool
		if !grouped {
			scanLimit := min(maxItemPassages, max(limit, topPassageScanLimit(len(ranked))))
			rows, err = s.searchPinnedPassages(ctx, collection, passageWhere, versionFilter(ranked), passageOrder, scanLimit, len(ranked), false)
			if err != nil {
				return err
			}
			exhausted = len(rows) == scanLimit
			if exhausted {
				present, _ := groupPassageRows(rows)
				bounded := ranked[:min(len(ranked), passageSelectionLimit(q, limit))]
				if missing := missingCandidates(bounded, present); len(missing) > 0 {
					recovered, err := s.recoverMissingPassages(ctx, collection, passageWhere, missing, passagesPerTopItem)
					if err != nil {
						return err
					}
					rows = append(rows, recovered...)
				}
			}
		} else {
			rows, exhausted, err = s.selectSparseGroupedPassages(ctx, collection, passageWhere, ranked, query, passageSelectionLimit(q, limit), stopTarget, densePassages, q, displayRows)
			if err != nil {
				return err
			}
		}
		chosen := make(map[candidateID]struct{}, len(rows))
		for _, row := range rows {
			if row.SegmentID == "" {
				continue
			}
			item, ok := items[rowCandidateKey(row, true)]
			if !ok {
				continue
			}
			c := row.candidate(false)
			c.Score = item.Score
			id := candidateKey(c, grouped)
			chosen[id] = struct{}{}
			// On equal scores keep the passage chosen before the refill.
			if prev, ok := sparse[id]; !ok || c.Score > prev.Score {
				sparse[id] = c
				row.rememberDisplay(displayRows)
			}
		}
		if len(chosen) >= stopTarget || !more || depth >= maxItemPassages || exhausted {
			break
		}
	}
	return nil
}

func (s *Store) selectSparseGroupedPassages(ctx context.Context, collection string, passageWhere passageFilter, ranked []content.Candidate, query []passageTerms, selectK, minTotal int, densePassages func() map[candidateID]content.Candidate, q retrieval.Request, displayRows map[displayRowID]itemRow) ([]itemRow, bool, error) {
	topCount := min(len(ranked), selectK)
	top := ranked[:topCount]
	tail := ranked[topCount:]

	var denseMap map[candidateID]content.Candidate
	if densePassages != nil {
		// Waiting for the dense leg lets allDense skip the sparse top-passage
		// scan on compact indexes, reducing measured hybrid RPCs from 5.56 to
		// 4.00 and p95 latency by 34% to 40%.
		denseMap = densePassages()
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
	}
	// A dense representative can supply every top item without a passage
	// scan. For partial coverage, retain the full Version filter: removing
	// just some Versions could move the old shared scan's cutoff within a
	// high-passage Version, changing its representative.
	allDense := len(top) > 0
	for _, c := range top {
		if _, ok := denseMap[candidateKey(c, true)]; !ok {
			allDense = false
			break
		}
	}

	var topRows []itemRow
	var inline bool
	topLimit := topPassageScanLimit(len(top))
	if len(top) > 0 && !allDense {
		topPin := versionFilter(top)
		topRows, inline = s.smallSparsePassageWindow(ctx, collection, passageWhere, topPin, len(top), topLimit)
		if !inline && len(top) > maxInlineSparseVersions && s.grpc != nil && topLimit <= maxTopKPassageScan && slices.Equal(q.Modalities, []string{"image"}) &&
			!slices.Contains(s.cachedDisplayFields(collection), compactDisplayProperty) {
			topRows, inline = s.photoSparsePassageWindow(ctx, collection, and(passageWhere.exact, topPin), topLimit)
		}
		if !inline {
			var err error
			topRows, err = s.searchPinnedPassages(ctx, collection, passageWhere, topPin, passageOrder, topLimit, len(top), false)
			if err != nil {
				return nil, false, err
			}
		}
	}
	best, ambiguous := groupPassageRows(topRows)
	for _, c := range top {
		key := candidateKey(c, true)
		if d, ok := denseMap[key]; ok {
			delete(ambiguous, key)
			if _, present := best[key]; !present {
				best[key] = itemRow{SegmentID: d.SegmentID, GenerationID: d.GenerationID, VersionID: d.VersionID}
			}
		}
	}
	if inline {
		for key, group := range ambiguous {
			best[key] = pickBestPassage(group, query)
		}
		clear(ambiguous)
		if q.IncludeLead {
			for _, row := range topRows {
				row.rememberDisplay(displayRows)
			}
		}
	}

	// If a high-passage version filled the shared segmentId-ordered scan cap,
	// recover omitted top-ranked versions individually so none are starved.
	if topLimit > 0 && len(topRows) == topLimit {
		if missingTop := missingCandidates(top, best); len(missingTop) > 0 {
			recovered, err := s.recoverMissingPassages(ctx, collection, passageWhere, missingTop, passagesPerTopItem)
			if err != nil {
				return nil, false, err
			}
			addPassageRows(best, ambiguous, recovered)
			for key := range denseMap {
				delete(ambiguous, key)
			}
		}
	}

	topCovered := 0
	for _, c := range top {
		if _, ok := best[candidateKey(c, true)]; ok {
			topCovered++
		}
	}

	var tailNeed []content.Candidate
	for _, c := range tail {
		key := candidateKey(c, true)
		if denseMap != nil {
			if d, ok := denseMap[key]; ok {
				best[key] = itemRow{SegmentID: d.SegmentID, GenerationID: d.GenerationID, VersionID: d.VersionID}
				continue
			}
		}
		tailNeed = append(tailNeed, c)
	}

	var exhausted bool
	// Skip tail passage scans once topCovered already satisfies selectK and
	// the caller's requested candidate count (minTotal). Tail items that also
	// matched dense were already populated from denseMap above.
	needTail := len(tailNeed) > 0 && (topCovered < selectK || len(best) < minTotal)
	if needTail {
		tailLimit := tailPassageScanLimit(len(tailNeed))
		tailPin := versionFilter(tailNeed)
		fetchTail := func(tailCtx context.Context, perMissing int) (map[candidateID]itemRow, map[candidateID][]itemRow, error) {
			tailRows, err := s.searchPinnedPassages(tailCtx, collection, passageWhere, tailPin, passageOrder, tailLimit, len(tailNeed), false)
			if err != nil {
				return nil, nil, err
			}
			tailBest, tailAmbiguous := groupPassageRows(tailRows)
			if len(tailRows) == tailLimit {
				if missingTail := missingCandidates(tailNeed, tailBest); len(missingTail) > 0 {
					recovered, err := s.recoverMissingPassages(tailCtx, collection, passageWhere, missingTail, perMissing)
					if err != nil {
						return nil, nil, err
					}
					addPassageRows(tailBest, tailAmbiguous, recovered)
				}
			}
			return tailBest, tailAmbiguous, nil
		}
		if topCovered >= selectK {
			var tailBest map[candidateID]itemRow
			var textExhausted bool
			group, gctx := errgroup.WithContext(ctx)
			goRecover(gctx, group, "resolve_ambiguous_passages", func() error {
				var err error
				textExhausted, err = s.resolveAmbiguousPassages(gctx, collection, passageWhere, best, ambiguous, query)
				return err
			})
			goRecover(gctx, group, "fetch_tail_passages", func() error {
				var err error
				tailBest, _, err = fetchTail(gctx, 1)
				return err
			})
			if err := group.Wait(); err != nil {
				return nil, false, err
			}
			exhausted = textExhausted
			for key, row := range tailBest {
				if _, ok := best[key]; !ok {
					best[key] = row
				}
			}
		} else {
			tailBest, tailAmbiguous, err := fetchTail(ctx, passagesPerTopItem)
			if err != nil {
				return nil, false, err
			}
			for _, c := range tail {
				key := candidateKey(c, true)
				if _, already := best[key]; already {
					if topCovered < selectK {
						topCovered++
					}
					continue
				}
				row, ok := tailBest[key]
				if !ok {
					continue
				}
				best[key] = row
				if topCovered < selectK {
					if g := tailAmbiguous[key]; len(g) > 0 {
						ambiguous[key] = g
					}
					topCovered++
				}
			}
			textExhausted, err := s.resolveAmbiguousPassages(ctx, collection, passageWhere, best, ambiguous, query)
			if err != nil {
				return nil, false, err
			}
			exhausted = textExhausted
		}
	} else {
		textExhausted, err := s.resolveAmbiguousPassages(ctx, collection, passageWhere, best, ambiguous, query)
		if err != nil {
			return nil, false, err
		}
		exhausted = textExhausted
	}

	selected := make([]itemRow, 0, len(best))
	for _, row := range best {
		selected = append(selected, row)
	}
	return selected, exhausted, nil
}

// Read text with the ordered image window when the version count exceeds
// smallSparsePassageWindow and the collection cannot use the compact display
// read. Image modality alone cannot prove that existing passages have identical
// text, so run the same scorer. A full window or duplicate segment IDs require
// the existing metadata scan and pinned text read.
func (s *Store) photoSparsePassageWindow(ctx context.Context, collection string, where filter, limit int) ([]itemRow, bool) {
	rows, err := s.searchRows(ctx, collection, searchBranch{}, where, passageOrder, limit, true, true)
	if err != nil || len(rows) >= limit {
		return nil, false
	}
	seen := make(map[candidateID]struct{}, len(rows))
	for _, row := range rows {
		key := rowCandidateKey(row, false)
		if _, dup := seen[key]; dup {
			return nil, false
		}
		seen[key] = struct{}{}
	}
	return rows, true
}

func itemBM25(p *itemPartition, query string, match *retrieval.KeywordMatch) []searchBranch {
	if strings.TrimSpace(query) == "" {
		return nil
	}
	analyzedQuery := make(map[string]string, len(p.analyzers))
	for _, a := range p.analyzers {
		if text := a.Analyze(query); strings.TrimSpace(text) != "" {
			analyzedQuery[a.Name] = text
		}
	}
	// Only include fields on the raw branch when they have no registered
	// analyzer or their analyzer dropped every query token (for example, an
	// all-stopword query), matching itemPassageTerms and preventing raw
	// stopword matches from masking analyzed stemming.
	var rawProps []string
	for _, f := range p.fields {
		if _, ok := keywords.Lookup(f.Analyzer); !ok || analyzedQuery[f.Analyzer] == "" {
			rawProps = append(rawProps, itemProperty(f)+"^"+strconv.Itoa(f.EffectiveBoost()))
		}
	}
	var branches []searchBranch
	if len(rawProps) > 0 {
		branches = append(branches, searchBranch{mode: "lexical", query: query, properties: rawProps, match: match})
	}
	for _, a := range p.analyzers {
		text := analyzedQuery[a.Name]
		if text == "" {
			continue
		}
		var props []string
		for _, f := range p.fields {
			if f.Analyzer != a.Name {
				continue
			}
			props = append(props, analyzedProperty(f, a)+"^"+strconv.Itoa(f.EffectiveBoost()))
		}
		if len(props) > 0 {
			branches = append(branches, searchBranch{mode: "lexical", query: text, properties: props, match: match})
		}
	}
	return branches
}
