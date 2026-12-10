package weaviate

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"

	"golang.org/x/sync/errgroup"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

// lexicalPatchConcurrency is the strict upper bound on concurrent Weaviate
// requests (inventory reads, per-segment probes, and property-only PATCH
// calls) issued by one UpdateLexicalText call. lexicalWaveConcurrency bounds
// how many segment chunks are inventoried and patched concurrently; every
// wave draws its requests from the same lexicalPatchConcurrency budget.
const (
	lexicalPatchConcurrency  = 16
	lexicalWaveConcurrency   = 4
	lexicalProjectionBatch   = 25
	lexicalInventoryMaxBytes = 16 << 20
)

var errLexicalInventoryTruncated = errors.New("lexical projection inventory truncated")

// lexicalPatchBodyPool reuses the JSON buffers used to build property-only
// PATCH bodies. Only the lexicalText value varies per object, so a per-call
// map[string]any plus encoding/json reflection is unnecessary at scale.
var lexicalPatchBodyPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 512))
	},
}

const maxPooledLexicalPatchBody = 64 << 10

func releaseLexicalPatchBody(buf *bytes.Buffer) {
	if buf.Cap() > maxPooledLexicalPatchBody {
		return
	}
	buf.Reset()
	lexicalPatchBodyPool.Put(buf)
}

// appendLexicalPatchBody writes the exact same merge PATCH document that
// encoding/json previously produced from the map body. It touches only
// lexicalText, so Weaviate's RFC 7396 merge semantics leave every other
// property and all dense vectors unchanged.
func appendLexicalPatchBody(dst []byte, class, objectID, lexicalText, tenant string) []byte {
	dst = append(dst, `{"class":`...)
	dst = appendJSONString(dst, class)
	dst = append(dst, `,"id":`...)
	dst = appendJSONString(dst, objectID)
	dst = append(dst, `,"properties":{"`...)
	dst = append(dst, lexicalProperty...)
	dst = append(dst, `":`...)
	dst = appendJSONString(dst, lexicalText)
	dst = append(dst, '}')
	if tenant != "" {
		dst = append(dst, `,"tenant":`...)
		dst = appendJSONString(dst, tenant)
	}
	return append(dst, '}')
}

// lexicalBudget is a counting semaphore shared by every request of one
// UpdateLexicalText call. A slot is held only for the duration of a single
// Weaviate request, never while waiting on other work, so nested waves,
// probes, and PATCH calls cannot deadlock.
type lexicalBudget chan struct{}

func (b lexicalBudget) do(ctx context.Context, fn func() error) error {
	select {
	case b <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-b }()
	if err := ctx.Err(); err != nil {
		return err
	}
	return fn()
}

type lexicalPatch struct {
	objectID    string
	lexicalText string
}

// UpdateLexicalText updates only the searchable lexicalText property on each
// segment's projected Weaviate object(s) using merge PATCH. It never modifies
// dense vectors, never adds HNSW entries, and never alters source text
// properties. Already-converged objects are skipped so retries are idempotent.
func (s *Store) UpdateLexicalText(ctx context.Context, g content.Generation, org, corpusID string, updates []content.SegmentLexicalUpdate) error {
	if len(updates) == 0 {
		return nil
	}
	if !className.MatchString(g.Collection) {
		return errors.New("invalid lexical projection route")
	}
	ctx, err := tenantContext(ctx, g.Collection, org, corpusID, g.ID)
	if err != nil {
		return err
	}
	if err := s.ensureProperties(ctx, g.Collection, []map[string]any{searchable(lexicalProperty)}); err != nil {
		return err
	}
	target := make(map[string]string, len(updates))
	order := make([]string, 0, len(updates))
	for _, u := range updates {
		if u.SegmentID == "" || !content.ValidLexicalText(u.LexicalText, content.MaxLexicalTextRunes) {
			return content.ErrInvalid
		}
		if _, dup := target[u.SegmentID]; dup {
			return content.ErrInvalid
		}
		target[u.SegmentID] = u.LexicalText
		order = append(order, u.SegmentID)
	}
	budget := make(lexicalBudget, lexicalPatchConcurrency)
	if len(order) <= lexicalProjectionBatch {
		return s.updateLexicalBatch(ctx, budget, g, org, order, target)
	}
	group, gctx := errgroup.WithContext(ctx)
	group.SetLimit(lexicalWaveConcurrency)
	for segments := range slices.Chunk(order, lexicalProjectionBatch) {
		if gctx.Err() != nil {
			break
		}
		goRecover(gctx, group, "update_lexical_wave", func() error {
			return s.updateLexicalBatch(gctx, budget, g, org, segments, target)
		})
	}
	if err := group.Wait(); err != nil {
		return err
	}
	return ctx.Err()
}

func (s *Store) updateLexicalBatch(ctx context.Context, budget lexicalBudget, g content.Generation, org string, segments []string, target map[string]string) error {
	scope := generationFilter(ctx, org, g.ID)
	fields := []string{"segmentId", lexicalProperty}
	var rows []projectionRow
	if err := budget.do(ctx, func() (err error) {
		rows, err = s.projectionRowsLimit(ctx, g.Collection, and(scope, containsAny("segmentId", segments)),
			embeddingInventoryLimit, searchOrder{}, fields, false, lexicalInventoryMaxBytes)
		return err
	}); err != nil {
		return err
	}

	var patches []lexicalPatch
	if len(rows) >= embeddingInventoryLimit {
		// The shared inventory was truncated: probe every segment on its
		// own, concurrently, retaining only the pending patches per segment.
		rows = nil
		perSegment := make([][]lexicalPatch, len(segments))
		found := make([]bool, len(segments))
		truncated := make([]bool, len(segments))
		group, gctx := errgroup.WithContext(ctx)
		group.SetLimit(lexicalPatchConcurrency)
		for i, segmentID := range segments {
			goRecover(gctx, group, "update_lexical_probe", func() error {
				var segRows []projectionRow
				if err := budget.do(gctx, func() (err error) {
					segRows, err = s.projectionRowsLimit(gctx, g.Collection, and(scope, equal("segmentId", segmentID)),
						embeddingInventoryLimit, searchOrder{}, fields, false, lexicalInventoryMaxBytes)
					return err
				}); err != nil {
					return err
				}
				truncated[i] = len(segRows) >= embeddingInventoryLimit
				found[i] = len(segRows) > 0
				perSegment[i] = appendLexicalPatches(nil, segRows, target[segmentID])
				return nil
			})
		}
		if err := group.Wait(); err != nil {
			return err
		}
		// Report in segment order so errors stay deterministic.
		for i := range segments {
			if truncated[i] {
				return errLexicalInventoryTruncated
			}
			if !found[i] {
				return retrieval.ErrProjectionMissing
			}
			patches = append(patches, perSegment[i]...)
		}
	} else {
		rowsBySegment := make(map[string][]projectionRow, len(segments))
		for _, row := range rows {
			rowsBySegment[row.SegmentID] = append(rowsBySegment[row.SegmentID], row)
		}
		for _, segmentID := range segments {
			segRows := rowsBySegment[segmentID]
			if len(segRows) == 0 {
				return retrieval.ErrProjectionMissing
			}
			patches = appendLexicalPatches(patches, segRows, target[segmentID])
		}
	}
	if len(patches) == 0 {
		return nil
	}
	// A property-only merge PATCH is deliberate. Weaviate's BatchObjects is a
	// PUT-like replace: it clears every property and named vector that is not
	// in the request, so it cannot update lexicalText in place without first
	// reading and rewriting the whole object (and re-indexing its vectors).
	// PATCH changes only lexicalText, leaving dense vectors, references and
	// untouched properties byte-for-byte intact.
	group, gctx := errgroup.WithContext(ctx)
	group.SetLimit(lexicalPatchConcurrency)
	tenant := tenantFrom(ctx)
	prefix := "/v1/objects/" + g.Collection + "/"
	suffix := ""
	if tenant != "" {
		suffix = "?tenant=" + tenant
	}
	for _, spec := range patches {
		goRecover(gctx, group, "update_lexical_batch", func() error {
			buf := lexicalPatchBodyPool.Get().(*bytes.Buffer)
			defer releaseLexicalPatchBody(buf)
			buf.Grow(len(g.Collection) + len(spec.objectID) + len(spec.lexicalText) + len(tenant) + 96)
			body := appendLexicalPatchBody(buf.AvailableBuffer(), g.Collection, spec.objectID, spec.lexicalText, tenant)
			path := prefix + spec.objectID + suffix
			return budget.do(gctx, func() error {
				status, err := s.send(gctx, s.Client, http.MethodPatch, path, body, nil, 2<<20)
				if status == http.StatusNotFound {
					return retrieval.ErrProjectionMissing
				}
				return err
			})
		})
	}
	return group.Wait()
}

// appendLexicalPatches appends a PATCH for every row whose lexicalText has not
// yet converged to want.
func appendLexicalPatches(dst []lexicalPatch, rows []projectionRow, want string) []lexicalPatch {
	for _, row := range rows {
		if row.LexicalText == want {
			continue
		}
		dst = append(dst, lexicalPatch{objectID: row.Additional.ID, lexicalText: want})
	}
	return dst
}

var _ retrieval.LexicalProjection = (*Store)(nil)
