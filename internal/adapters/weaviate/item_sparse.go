package weaviate

import (
	"context"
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
	selectK := passageSelectionLimit(q, limit)
	stopTarget := limit
	if grouped {
		stopTarget = min(limit, max(selectK, q.Limit))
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
		reader := s.sparsePassages(collection, passageWhere, query, q, displayRows)
		var rows []itemRow
		var exhausted bool
		if grouped {
			rows, exhausted, err = reader.grouped(ctx, ranked, selectK, stopTarget, densePassages)
		} else {
			rows, exhausted, err = reader.ungrouped(ctx, ranked, selectK, limit)
		}
		if err != nil {
			return err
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
