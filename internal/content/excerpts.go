package content

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// excerpts reads each distinct blob of a batch once, serving verified immutable
// blobs from BlobCache when present and reading only misses concurrently from
// canonical storage, then cuts and checksum-verifies each candidate's excerpt.
// Concurrent batches missing the same cacheable blob share one read. The first
// failed read fails the batch at once and cancels its other reads. It also
// reports whether any uncached blob had to be read from canonical storage.
// A blob pre started reading during the lookup is taken from pre.
func (s Hydrator) excerpts(ctx context.Context, org string, located map[int]Located, pre *blobPrefetch) (_ map[int]string, _ bool, err error) {
	var cutTime *atomic.Int64
	if parent := trace.SpanFromContext(ctx); parent.IsRecording() {
		var span trace.Span
		ctx, span = parent.TracerProvider().Tracer("quivr").Start(ctx, "content.hydrate.excerpts")
		cutTime = new(atomic.Int64)
		defer func() {
			// Cuts can overlap one another and canonical reads.
			span.SetAttributes(attribute.Int64("quivr.excerpt.cut_ns", cutTime.Load()))
			telemetry.Fail(span, err)
			span.End()
		}()
	}
	// A request cuts one source excerpt of a candidate from its blob, into
	// pieces[at], or, with ranges, all of a candidate's excerpts from its
	// legacy Manifest blob, into pieces[at:at+len(ranges)].
	type request struct {
		group, at int
		source    SourceRange
		pack      PackRange
		ranges    []SourceRange
		metadata  bool
		digest    string
	}
	var regionOnly map[int]bool
	total := 0
	for i, l := range located {
		switch {
		case l.VerifiedText:
		case len(l.Sources) == 0 && l.Blob.Key == "" && l.ManifestBlob.Key == "" && (l.Segment.Derivation.Region != nil || l.Segment.Derivation.Temporal != nil) && l.Segment.Start == 0 && l.Segment.End == 0:
			if regionOnly == nil {
				regionOnly = map[int]bool{}
			}
			regionOnly[i] = true
		case len(l.Sources) == 0 && l.ManifestBlob.Key != "" && len(l.Segment.Derivation.SourceRanges) > 0:
			total += len(l.Segment.Derivation.SourceRanges)
		case len(l.Sources) > 0:
			total += len(l.Sources)
		default:
			total++
		}
	}
	// pieces holds every candidate's source excerpts; slices views each
	// candidate's own, capped so a caller appending cannot reach another's.
	pieces := make([]SourceExcerpt, total)
	slices := make(map[int][]SourceExcerpt, len(located)-len(regionOnly))
	requests := make([]request, 0, total)
	groups := make([]blobGroup, 0, total)
	// A blob read for its extensions metadata is grouped apart from any text
	// cut from the same object.
	type groupID struct {
		key      string
		metadata bool
	}
	groupOf := make(map[groupID]int, total)
	addRequest := func(blob Blob, r request) error {
		id := groupID{blob.Key, r.metadata}
		g, ok := groupOf[id]
		if !ok {
			g = len(groups)
			groupOf[id] = g
			groups = append(groups, blobGroup{key: blobCacheKey{organization: org, key: blob.Key, sha256: blob.SHA256, size: blob.Size, metadata: r.metadata}})
		} else if k := groups[g].key; k.sha256 != blob.SHA256 || k.size != blob.Size {
			return ErrArtifactCorrupt
		}
		r.group = g
		groups[g].end++
		requests = append(requests, r)
		return nil
	}
	at := 0
	var metadataAt []int
	for i, l := range located {
		if l.ExtensionsBlob.Key != "" {
			if err := addRequest(l.ExtensionsBlob, request{at: len(metadataAt), metadata: true}); err != nil {
				return nil, false, err
			}
			metadataAt = append(metadataAt, i)
		}
		if l.VerifiedText || regionOnly[i] {
			continue
		}
		var err error
		n := 1
		switch {
		case len(l.Sources) == 0 && l.ManifestBlob.Key != "" && len(l.Segment.Derivation.SourceRanges) > 0:
			n = len(l.Segment.Derivation.SourceRanges)
			err = addRequest(l.ManifestBlob, request{at: at, ranges: l.Segment.Derivation.SourceRanges})
		case len(l.Sources) > 0:
			n = len(l.Sources)
			for k, source := range l.Sources {
				if err = addRequest(source.Blob, request{at: at + k, source: source.Range, pack: source.Pack}); err != nil {
					break
				}
			}
		default:
			err = addRequest(l.Blob, request{at: at, source: SourceRange{PartKey: l.Segment.PartKey, Start: l.Segment.Start, End: l.Segment.End}, pack: l.Pack, digest: l.TextSHA256})
		}
		if err != nil {
			return nil, false, err
		}
		slices[i] = pieces[at : at+n : at+n]
		at += n
	}
	// Order requests by group: groups[g] owns order[groups[g].start:groups[g].end].
	next := 0
	for g := range groups {
		count := groups[g].end
		groups[g].start, groups[g].end = next, next
		next += count
	}
	order := make([]int, len(requests))
	for j, r := range requests {
		order[groups[r.group].end] = j
		groups[r.group].end++
	}
	metadata := make([]*extensionsMetadata, len(metadataAt))
	// cutBlob writes the excerpts of one group's requests into their pieces;
	// requests of distinct groups write distinct pieces.
	cutBlob := func(e *blobCacheEntry, g blobGroup) error {
		if cutTime != nil {
			start := time.Now()
			defer func() { cutTime.Add(int64(time.Since(start))) }()
		}
		blob := e.text
		var manifestParts map[string]string
		var manifestIndexes map[string]textIndex
		var whole textIndex
		indexed := false
		var parts map[[2]int64]textIndex
		for _, j := range order[g.start:g.end] {
			req := &requests[j]
			if req.metadata {
				// A metadata group's entry is always a parsed one.
				metadata[req.at] = e.metadata
				continue
			}
			if len(req.ranges) > 0 {
				if manifestParts == nil {
					var manifest Manifest
					if err := json.Unmarshal([]byte(blob), &manifest); err != nil {
						return ErrArtifactCorrupt
					}
					manifestParts = make(map[string]string, len(manifest.Parts))
					manifestIndexes = make(map[string]textIndex, len(manifest.Parts))
					for _, part := range manifest.Parts {
						if part.Content.Kind == "text" {
							manifestParts[part.Key] = part.Content.Text
						}
					}
				}
				for k, r := range req.ranges {
					ix, ok := manifestIndexes[r.PartKey]
					if !ok {
						partText, exists := manifestParts[r.PartKey]
						if !exists {
							return ErrArtifactCorrupt
						}
						if ix, ok = indexText(partText); !ok {
							return ErrArtifactCorrupt
						}
						manifestIndexes[r.PartKey] = ix
					}
					cut, valid := ix.cut(0, len(ix.text), r.Start, r.End)
					if !valid {
						return ErrArtifactCorrupt
					}
					pieces[req.at+k] = SourceExcerpt{SourceRange: r, Text: cut}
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
					whole, indexed = s.BlobCache.runeIndex(e), true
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
			pieces[req.at] = SourceExcerpt{SourceRange: r, Text: cut}
		}
		return nil
	}
	// packedSpan returns the byte window covering every request of g when all
	// of them cut a packed sub-range much smaller than the shared blob.
	packedSpan := func(g blobGroup) (start, length int64, ok bool) {
		if g.key.size <= packedRangeMinBlobBytes {
			return 0, 0, false
		}
		start, end := int64(math.MaxInt64), int64(0)
		for _, j := range order[g.start:g.end] {
			req := &requests[j]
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
	// readPackedRange fetches one byte window, coalescing concurrent reads of
	// the same window across hydrations when BlobCache is available.
	readPackedRange := func(ctx context.Context, key blobCacheKey, offset, count int64) (string, error) {
		reader, ok := s.Blobs.(RangeBlobReader)
		if !ok {
			return "", errors.New("canonical blob range reads unavailable")
		}
		read := func(ctx context.Context) (*blobCacheEntry, error) {
			body, err := reader.ReadRange(ctx, key.key, offset, count)
			if err != nil {
				return nil, err
			}
			if body == nil {
				return nil, errors.New("canonical blob range read returned no body")
			}
			data, err := io.ReadAll(io.LimitReader(body, count+1))
			body.Close()
			if err != nil {
				return nil, err
			}
			if int64(len(data)) != count {
				return nil, ErrArtifactCorrupt
			}
			return &blobCacheEntry{key: key, text: string(data)}, nil
		}
		if s.BlobCache == nil || !key.cacheable() {
			e, err := read(ctx)
			if err != nil {
				return "", err
			}
			return e.text, nil
		}
		rangeKey := key
		rangeKey.key = fmt.Sprintf("%s#bytes:%d:%d", key.key, offset, count)
		rangeKey.size = count
		e, err := s.BlobCache.ranges.do(ctx, rangeKey, read)
		if err != nil {
			return "", err
		}
		return e.text, nil
	}
	// cutPackedRange cuts requests of g from a fetched span and verifies every
	// resulting excerpt against its recorded digest before anything is kept.
	cutPackedRange := func(g blobGroup, text string, start int64) error {
		ix, ok := indexText(text)
		if !ok {
			return ErrArtifactCorrupt
		}
		for _, j := range order[g.start:g.end] {
			req := &requests[j]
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
			pieces[req.at] = SourceExcerpt{SourceRange: req.source, Text: cut}
		}
		return nil
	}
	s.BlobCache.getBatch(groups)
	var misses []int
	for g := range groups {
		if e := groups[g].entry; e != nil {
			if err := cutBlob(e, groups[g]); err != nil {
				return nil, false, err
			}
			continue
		}
		misses = append(misses, g)
	}
	readBlobs := len(misses) > 0
	if readBlobs {
		batch, cancel := context.WithCancel(ctx)
		defer cancel()
		var mu sync.Mutex
		var failure error
		fail := func(err error) {
			mu.Lock()
			if failure == nil {
				failure = err
			}
			mu.Unlock()
			cancel()
		}
		var wg sync.WaitGroup
		// Reads share pre's slots, so prefetched and late reads together stay
		// within blobReadParallelism; waiting on a prefetched read takes none.
		slots := pre.readSlots()
		if slots == nil {
			slots = make(chan struct{}, min(blobReadParallelism, len(misses)))
		}
		for _, g := range misses {
			prefetched := pre.flight(groups[g].key)
			if prefetched == nil {
				select {
				case slots <- struct{}{}:
				case <-batch.Done():
				}
			}
			if batch.Err() != nil {
				fail(ctx.Err())
				break
			}
			wg.Add(1)
			go func(g blobGroup) {
				defer wg.Done()
				if prefetched == nil {
					defer func() { <-slots }()
				}
				defer func() {
					if r := recover(); r != nil {
						fail(recoveredBlobPanic(r))
					}
				}()
				if prefetched != nil {
					e, err := prefetched.wait(batch)
					if err == nil {
						err = cutBlob(e, g)
					}
					if err != nil {
						fail(err)
					}
					return
				}
				if start, length, ok := packedSpan(g); ok {
					if text, rangeErr := readPackedRange(batch, g.key, start, length); rangeErr == nil {
						if cutPackedRange(g, text, start) == nil {
							return
						}
					}
					if batch.Err() != nil {
						fail(batch.Err())
						return
					}
				}
				// Verify the whole shared object once through Read before slicing Parts.
				e, err := s.readBlob(batch, g.key)
				if err == nil {
					err = cutBlob(e, g)
				}
				if err != nil {
					fail(err)
				}
			}(groups[g])
		}
		wg.Wait()
		if failure != nil {
			return nil, readBlobs, failure
		}
	}
	for at, i := range metadataAt {
		l := located[i]
		// The parsed metadata may be shared through BlobCache: each
		// hydration gets its own copy of the common metadata bytes.
		if m := metadata[at]; m.common != "" {
			l.CommonMetadata = json.RawMessage(m.common)
		} else {
			l.CommonMetadata = nil
		}
		l.applyTranscript(metadata[at].transcript)
		located[i] = l
	}
	out := make(map[int]string, len(located))
	for i, l := range located {
		if l.VerifiedText {
			out[i] = l.Segment.Text
		}
	}
	for i := range regionOnly {
		if !hashMatches("", located[i].TextSHA256) {
			return nil, readBlobs, fmt.Errorf("canonical excerpt mismatch: %w", ErrArtifactCorrupt)
		}
		out[i] = ""
	}
	for i, pieces := range slices {
		text := pieces[0].Text
		if len(pieces) > 1 {
			separator := located[i].Segment.Derivation.SourceSeparator
			n := len(separator) * (len(pieces) - 1)
			for _, p := range pieces {
				n += len(p.Text)
			}
			var b strings.Builder
			b.Grow(n)
			for k, p := range pieces {
				if k > 0 {
					b.WriteString(separator)
				}
				b.WriteString(p.Text)
			}
			text = b.String()
		}
		if !hashMatches(text, located[i].TextSHA256) {
			return nil, readBlobs, fmt.Errorf("canonical excerpt mismatch: %w", ErrArtifactCorrupt)
		}
		out[i] = text
		l := located[i]
		if len(l.Sources) > 0 || (l.ManifestBlob.Key != "" && len(l.Segment.Derivation.SourceRanges) > 0) {
			l.Segment.SourceExcerpts = pieces
			located[i] = l
		}
	}
	return out, readBlobs, nil
}
