package weaviate

import (
	"context"
	"errors"
	"slices"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/The-Vibe-Company/quivr/internal/content"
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
)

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
