package content

import (
	"encoding/json"
	"math"
	"time"
)

// cutBlob writes the excerpts of one group's requests into their pieces;
// requests of distinct groups write distinct pieces.
func (b *excerptBatch) cutBlob(cache *HydrationBlobCache, e *blobCacheEntry, g blobGroup) error {
	if b.cutTime != nil {
		start := time.Now()
		defer func() { b.cutTime.Add(int64(time.Since(start))) }()
	}
	blob := e.text
	var manifest manifestText
	var whole textIndex
	indexed := false
	var parts map[[2]int64]textIndex
	for _, j := range b.order[g.start:g.end] {
		req := &b.requests[j]
		if req.metadata {
			// A metadata group's entry is always a parsed one.
			b.targets[req.at].metadata = e.metadata
			continue
		}
		if len(req.ranges) > 0 {
			if err := manifest.cut(blob, req.ranges, b.pieces[req.at:req.at+len(req.ranges)]); err != nil {
				return err
			}
			continue
		}
		bounds, err := req.pack.bounds(int64(len(blob)))
		if err != nil {
			return err
		}
		b0, b1 := int(bounds[0]), int(bounds[1])
		var ix textIndex
		if e.valid {
			// Within valid text, a Part is valid exactly when it is cut at
			// code point boundaries, so the blob's index serves every Part.
			if !runeBoundary(blob, b0) || !runeBoundary(blob, b1) {
				return ErrArtifactCorrupt
			}
			if !indexed {
				whole, indexed = cache.runeIndex(e), true
			}
			ix = whole
		} else {
			var ok bool
			if ix, ok = parts[bounds]; !ok {
				if ix, ok = indexText(blob[b0:b1]); !ok {
					return ErrArtifactCorrupt
				}
				if parts == nil {
					parts = map[[2]int64]textIndex{}
				}
				parts[bounds] = ix
			}
			b0, b1 = 0, len(ix.text)
		}
		r := req.source
		cut, valid := ix.cut(b0, b1, r.Start, r.End)
		if !valid {
			return ErrArtifactCorrupt
		}
		b.pieces[req.at] = SourceExcerpt{SourceRange: r, Text: cut}
	}
	return nil
}

// A legacy manifest can satisfy several requests. Parse it once, indexing
// only the referenced text parts so work scales with the excerpts needed.
type manifestText struct {
	parts   map[string]string
	indexes map[string]textIndex
}

func (m *manifestText) cut(blob string, ranges []SourceRange, out []SourceExcerpt) error {
	if m.parts == nil {
		var manifest Manifest
		if err := json.Unmarshal([]byte(blob), &manifest); err != nil {
			return ErrArtifactCorrupt
		}
		m.parts = make(map[string]string, len(manifest.Parts))
		m.indexes = make(map[string]textIndex, len(ranges))
		for _, part := range manifest.Parts {
			if part.Content.Kind == "text" {
				m.parts[part.Key] = part.Content.Text
			}
		}
	}
	for i, r := range ranges {
		ix, ok := m.indexes[r.PartKey]
		if !ok {
			text, exists := m.parts[r.PartKey]
			if !exists {
				return ErrArtifactCorrupt
			}
			if ix, ok = indexText(text); !ok {
				return ErrArtifactCorrupt
			}
			m.indexes[r.PartKey] = ix
		}
		cut, valid := ix.cut(0, len(ix.text), r.Start, r.End)
		if !valid {
			return ErrArtifactCorrupt
		}
		out[i] = SourceExcerpt{SourceRange: r, Text: cut}
	}
	return nil
}

// packedSpan returns the byte window covering every request of g when all
// of them cut a packed sub-range much smaller than the shared blob.
func (b *excerptBatch) packedSpan(g blobGroup) (start, length int64, ok bool) {
	if g.key.size <= packedRangeMinBlobBytes {
		return 0, 0, false
	}
	start, end := int64(math.MaxInt64), int64(0)
	for _, j := range b.order[g.start:g.end] {
		req := &b.requests[j]
		if req.metadata || len(req.ranges) > 0 || req.digest == "" || req.pack.Offset == nil || req.pack.Length == nil {
			return 0, 0, false
		}
		bounds, err := req.pack.bounds(g.key.size)
		if err != nil {
			return 0, 0, false
		}
		if bounds[0] < start {
			start = bounds[0]
		}
		if bounds[1] > end {
			end = bounds[1]
		}
	}
	if end <= start || end-start > g.key.size/2 {
		return 0, 0, false
	}
	return start, end - start, true
}

// cutPackedRange cuts requests of g from a fetched span and verifies every
// resulting excerpt against its recorded digest before anything is kept.
func (b *excerptBatch) cutPackedRange(g blobGroup, text string, start int64) error {
	ix, ok := indexText(text)
	if !ok {
		return ErrArtifactCorrupt
	}
	for _, j := range b.order[g.start:g.end] {
		req := &b.requests[j]
		bounds, err := req.pack.bounds(g.key.size)
		if err != nil {
			return err
		}
		b0, b1 := bounds[0]-start, bounds[1]-start
		if b0 < 0 || b1 > int64(len(text)) {
			return ErrArtifactCorrupt
		}
		if !runeBoundary(text, int(b0)) || !runeBoundary(text, int(b1)) {
			return ErrArtifactCorrupt
		}
		cut, valid := ix.cut(int(b0), int(b1), req.source.Start, req.source.End)
		if !valid || !hashMatches(cut, req.digest) {
			return ErrArtifactCorrupt
		}
		b.pieces[req.at] = SourceExcerpt{SourceRange: req.source, Text: cut}
	}
	return nil
}
