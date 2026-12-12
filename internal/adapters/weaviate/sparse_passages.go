package weaviate

import (
	"context"
	"slices"

	"golang.org/x/sync/errgroup"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

// sparsePassages reads representatives for one filtered set of item hits.
// Both the shared scans and the per-Version recovery use the same filter.
type sparsePassages struct {
	store       *Store
	collection  string
	where       passageFilter
	query       []passageTerms
	imageOnly   bool
	includeLead bool
	display     map[displayRowID]itemRow
}

func (s *Store) sparsePassages(collection string, where passageFilter, query []passageTerms, q retrieval.Request, display map[displayRowID]itemRow) sparsePassages {
	return sparsePassages{
		store: s, collection: collection, where: where, query: query, display: display,
		imageOnly: slices.Equal(q.Modalities, []string{"image"}), includeLead: q.IncludeLead,
	}
}

func (p *sparsePassages) scan(ctx context.Context, versions []content.Candidate, limit int) ([]itemRow, error) {
	return p.store.searchPinnedPassages(ctx, p.collection, p.where, versionFilter(versions), passageOrder, limit, len(versions), false)
}

func (p *sparsePassages) ungrouped(ctx context.Context, ranked []content.Candidate, selectK, limit int) ([]itemRow, bool, error) {
	scanLimit := min(maxItemPassages, max(limit, topPassageScanLimit(len(ranked))))
	rows, err := p.scan(ctx, ranked, scanLimit)
	if err != nil || len(rows) != scanLimit {
		return rows, false, err
	}
	// No representative selection here. We only need to know which
	// Versions survived the bounded scan.
	seen := make(passageSegments, len(rows))
	present := make(map[candidateID]struct{}, min(len(rows), len(ranked)))
	for _, row := range rows {
		if seen.add(row) {
			present[rowCandidateKey(row, true)] = struct{}{}
		}
	}
	bounded := ranked[:min(len(ranked), selectK)]
	if missing := missingVersions(bounded, present); len(missing) > 0 {
		recovered, err := p.store.recoverMissingPassages(ctx, p.collection, p.where, missing, passagesPerTopItem)
		if err != nil {
			return nil, false, err
		}
		rows = append(rows, recovered...)
	}
	return rows, true, nil
}

// grouped scores the first selectK available items. Extra candidates up
// to minTotal need a representative for fusion, but no text comparison.
func (p *sparsePassages) grouped(ctx context.Context, ranked []content.Candidate, selectK, minTotal int, densePassages func() map[candidateID]content.Candidate) ([]itemRow, bool, error) {
	var dense map[candidateID]content.Candidate
	if densePassages != nil {
		// Waiting for the dense leg lets a fully covered top window skip its scan.
		dense = densePassages()
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
	}
	split := min(len(ranked), selectK)
	top, tail := ranked[:split], ranked[split:]
	choices, err := p.readTop(ctx, top, dense, coveredVersions(tail, dense))
	if err != nil {
		return nil, false, err
	}
	covered := coveredVersions(top, choices.index)
	needed := choices.addDenseTail(tail, dense, covered < selectK, minTotal)
	var exhausted bool
	switch {
	case len(needed) == 0:
		exhausted, err = p.resolve(ctx, choices)
	case covered >= selectK:
		// Tail rows cannot change which top items need text. Overlap the reads.
		exhausted, err = p.resolveWithTail(ctx, choices, needed)
	default:
		// A missing top Version can promote a tail item into the scoring window.
		var more *passageChoices
		more, err = p.readTail(ctx, needed, passagesPerTopItem)
		if err == nil {
			choices.promote(tail, more, selectK-covered)
			exhausted, err = p.resolve(ctx, choices)
		}
	}
	if err != nil {
		return nil, false, err
	}
	return choices.rows, exhausted, nil
}

// A partially covered window must still scan every Version. Removing one
// could move the cutoff within another Version and change its representative.
func (p *sparsePassages) topWindow(ctx context.Context, top []content.Candidate, dense map[candidateID]content.Candidate, limit int) ([]itemRow, bool, error) {
	allDense := true
	for i := range top {
		if _, ok := dense[candidateKey(top[i], true)]; !ok {
			allDense = false
			break
		}
	}
	if allDense {
		return nil, false, nil
	}
	pin := versionFilter(top)
	rows, inline := p.store.smallSparsePassageWindow(ctx, p.collection, p.where, pin, len(top), limit)
	if !inline && len(top) > maxInlineSparseVersions && p.store.grpc != nil && limit <= maxTopKPassageScan && p.imageOnly &&
		!slices.Contains(p.store.cachedDisplayFields(p.collection), compactDisplayProperty) {
		rows, inline = p.store.photoSparsePassageWindow(ctx, p.collection, and(p.where.exact, pin), limit)
	}
	if inline {
		return rows, true, nil
	}
	rows, err := p.store.searchPinnedPassages(ctx, p.collection, p.where, pin, passageOrder, limit, len(top), false)
	return rows, false, err
}

func denseRow(c content.Candidate) itemRow {
	return itemRow{SegmentID: c.SegmentID, GenerationID: c.GenerationID, VersionID: c.VersionID}
}

func (p *sparsePassages) readTop(ctx context.Context, top []content.Candidate, dense map[candidateID]content.Candidate, tailMatches int) (*passageChoices, error) {
	limit := topPassageScanLimit(len(top))
	rows, inline, err := p.topWindow(ctx, top, dense, limit)
	if err != nil {
		return nil, err
	}
	g := groupPassageRows(rows, min(len(top), len(rows)+len(dense))+tailMatches)
	for i := range top {
		key := candidateKey(top[i], true)
		if d, ok := dense[key]; ok {
			delete(g.ambiguous, key)
			if _, present := g.index[key]; !present {
				g.appendRow(key, denseRow(d))
			}
		}
	}
	if inline {
		g.selectBest(p.query)
		if p.includeLead {
			for _, row := range rows {
				row.rememberDisplay(p.display)
			}
		}
	}
	if limit > 0 && len(rows) == limit {
		if err := p.recover(ctx, g, top, passagesPerTopItem, dense); err != nil {
			return nil, err
		}
	}
	return g, nil
}

// A full shared scan may contain only one high-passage Version. Recover
// omitted Versions individually, with the original per-Version limits.
func (p *sparsePassages) recover(ctx context.Context, g *passageChoices, items []content.Candidate, limit int, dense map[candidateID]content.Candidate) error {
	missing := missingVersions(items, g.index)
	if len(missing) == 0 {
		return nil
	}
	rows, err := p.store.recoverMissingPassages(ctx, p.collection, p.where, missing, limit)
	if err != nil {
		return err
	}
	g.addRows(rows)
	for key := range dense {
		delete(g.ambiguous, key)
	}
	return nil
}

func (g *passageChoices) setDenseFallback(key candidateID, d content.Candidate) {
	pos, present := g.index[key]
	if !present {
		g.appendRow(key, denseRow(d))
		return
	}
	// A top Version can also occur in a tail generation. The first
	// alternative may borrow the representative we're about to replace.
	// Keep the text request pinned to the original sparse window.
	if group := g.ambiguous[key]; len(group) > 0 && group[0] == &g.rows[pos] {
		first := *group[0]
		group[0] = &first
	}
	g.rows[pos] = denseRow(d)
}

// Always keep dense tail matches for fusion. Only build a filtered slice
// when a tail read is necessary and some of its Versions are already known.
func (g *passageChoices) addDenseTail(tail []content.Candidate, dense map[candidateID]content.Candidate, needTop bool, minTotal int) []content.Candidate {
	supplied := 0
	if len(dense) > 0 {
		for i := range tail {
			key := candidateKey(tail[i], true)
			if d, ok := dense[key]; ok {
				g.setDenseFallback(key, d)
				supplied++
			}
		}
	}
	if supplied == len(tail) || (!needTop && len(g.rows) >= minTotal) {
		return nil
	}
	if supplied == 0 {
		return tail
	}
	needed := make([]content.Candidate, 0, len(tail)-supplied)
	for i := range tail {
		if _, ok := dense[candidateKey(tail[i], true)]; !ok {
			needed = append(needed, tail[i])
		}
	}
	return needed
}

func (p *sparsePassages) readTail(ctx context.Context, needed []content.Candidate, perMissing int) (*passageChoices, error) {
	limit := tailPassageScanLimit(len(needed))
	rows, err := p.scan(ctx, needed, limit)
	if err != nil {
		return nil, err
	}
	g := groupPassageRows(rows, min(len(needed), len(rows)))
	if len(rows) == limit {
		err = p.recover(ctx, g, needed, perMissing, nil)
	}
	return g, err
}

func (g *passageChoices) promote(tail []content.Candidate, more *passageChoices, slots int) {
	for i := range tail {
		key := candidateKey(tail[i], true)
		if _, exists := g.index[key]; !exists {
			pos, found := more.index[key]
			if !found {
				continue
			}
			g.appendRow(key, more.rows[pos])
			if group := more.ambiguous[key]; slots > 0 && len(group) > 0 {
				g.ambiguous[key] = group
			}
		}
		if slots > 0 {
			slots--
		}
	}
}

func (p *sparsePassages) resolveWithTail(ctx context.Context, g *passageChoices, needed []content.Candidate) (bool, error) {
	var more *passageChoices
	var exhausted bool
	group, gctx := errgroup.WithContext(ctx)
	goRecover(gctx, group, "resolve_ambiguous_passages", func() error {
		var err error
		exhausted, err = p.resolve(gctx, g)
		return err
	})
	goRecover(gctx, group, "fetch_tail_passages", func() error {
		var err error
		more, err = p.readTail(gctx, needed, 1)
		return err
	})
	if err := group.Wait(); err != nil {
		return false, err
	}
	for key, pos := range more.index {
		if _, ok := g.index[key]; !ok {
			g.appendRow(key, more.rows[pos])
		}
	}
	return exhausted, nil
}
