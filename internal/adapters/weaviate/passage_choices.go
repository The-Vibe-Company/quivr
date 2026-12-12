package weaviate

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

// passageChoices owns one representative per (generation, Version). Keep
// rows in the result slice and index them by position so promoting a
// passage never needs a second row allocation or a final map copy.
type passageChoices struct {
	rows      []itemRow
	index     map[candidateID]int
	ambiguous map[candidateID][]itemRow
}

func groupPassageRows(rows []itemRow, expected int) *passageChoices {
	g := &passageChoices{
		rows:      make([]itemRow, 0, expected),
		index:     make(map[candidateID]int, expected),
		ambiguous: make(map[candidateID][]itemRow),
	}
	g.addRows(rows)
	return g
}

func (g *passageChoices) put(key candidateID, row itemRow) {
	if pos, ok := g.index[key]; ok {
		g.rows[pos] = row
		return
	}
	g.index[key] = len(g.rows)
	g.rows = append(g.rows, row)
}

// addRows may run again after an individual Version recovery. Discard
// duplicate segments across both windows before identifying alternatives.
func (g *passageChoices) addRows(rows []itemRow) {
	if len(rows) == 0 {
		return
	}
	seenSegments := make(map[candidateID]struct{}, len(rows)+len(g.rows))
	for _, row := range g.rows {
		seenSegments[rowCandidateKey(row, false)] = struct{}{}
	}
	for _, group := range g.ambiguous {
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
		first, ok := g.index[key]
		if !ok {
			g.put(key, row)
		} else if group := g.ambiguous[key]; len(group) > 0 {
			g.ambiguous[key] = append(group, row)
		} else {
			g.ambiguous[key] = []itemRow{g.rows[first], row}
		}
	}
}

func coveredVersions[V any](items []content.Candidate, seen map[candidateID]V) int {
	if len(seen) == 0 {
		return 0
	}
	n := 0
	for i := range items {
		if _, ok := seen[candidateKey(items[i], true)]; ok {
			n++
		}
	}
	return n
}

func (g *passageChoices) missing(items []content.Candidate) []content.Candidate {
	var missing []content.Candidate
	for i := range items {
		if _, ok := g.index[candidateKey(items[i], true)]; !ok {
			missing = append(missing, items[i])
		}
	}
	return missing
}

// Pin the text read to the metadata window. Only sort identities: passage
// text and display copies do not participate in building the filter.
func (g *passageChoices) textFilter(ctx context.Context) (filter, int) {
	count := 0
	for _, group := range g.ambiguous {
		count += len(group)
	}
	ids := make([]candidateID, 0, count)
	for _, group := range g.ambiguous {
		for _, row := range group {
			ids = append(ids, rowCandidateKey(row, false))
		}
	}
	slices.SortFunc(ids, func(a, b candidateID) int {
		if a.generationID != b.generationID {
			return strings.Compare(a.generationID, b.generationID)
		}
		return strings.Compare(a.id, b.id)
	})
	if tenantFrom(ctx) != "" {
		segments := make([]string, 0, len(ids))
		seen := make(map[string]struct{}, len(ids))
		for _, key := range ids {
			if _, ok := seen[key.id]; !ok {
				seen[key.id] = struct{}{}
				segments = append(segments, key.id)
			}
		}
		return containsAny("segmentId", segments), count
	}
	// A segment ID can occur in more than one generation.
	var clauses []filter
	for len(ids) > 0 {
		gen := ids[0].generationID
		var segments []string
		for len(ids) > 0 && ids[0].generationID == gen {
			if len(segments) == 0 || segments[len(segments)-1] != ids[0].id {
				segments = append(segments, ids[0].id)
			}
			ids = ids[1:]
		}
		clauses = append(clauses, and(equal("generationId", gen), containsAny("segmentId", segments)))
	}
	if len(clauses) == 1 {
		return clauses[0], count
	}
	return or(clauses...), count
}

// Only ambiguous representatives need text. An over-budget text window
// keeps the canonical first passage recorded by the metadata scan.
func (p *sparsePassages) resolve(ctx context.Context, g *passageChoices) (bool, error) {
	if len(g.ambiguous) == 0 {
		return false, nil
	}
	pin, n := g.textFilter(ctx)
	// Retain room for a seed and replacement during a swap.
	rows, err := p.store.searchPinnedPassageText(ctx, p.collection, p.where, pin, passageOrder, 2*n, 0)
	if errors.Is(err, errResponseLimit) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	byItem := make(map[candidateID][]itemRow, len(g.ambiguous))
	seen := make(map[candidateID]struct{}, len(rows))
	for _, row := range rows {
		if row.SegmentID == "" {
			continue
		}
		segment := rowCandidateKey(row, false)
		if _, dup := seen[segment]; dup {
			continue
		}
		seen[segment] = struct{}{}
		key := rowCandidateKey(row, true)
		if len(g.ambiguous[key]) > 0 {
			byItem[key] = append(byItem[key], row)
		}
	}
	for key, group := range byItem {
		g.put(key, pickBestPassage(group, p.query))
	}
	return false, nil
}
