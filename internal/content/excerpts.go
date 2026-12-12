package content

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"

	"golang.org/x/sync/errgroup"

	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// Each blob group has exclusive access to its output pieces. Metadata and
// text in the same object are separate groups, as they are in the cache.
type excerptBatch struct {
	groups   []blobGroup
	requests []excerptRequest
	order    []int
	pieces   []SourceExcerpt
	targets  []excerptTarget
	cutTime  *atomic.Int64
}

// A target joins one candidate's source ranges after all reads finish.
// An empty span is a region, a temporal anchor or already verified text.
type excerptTarget struct {
	index, first, end int
	lead              *Located // An inline lead has no separate candidate index.
	metadata          *extensionsMetadata
}

type excerptRequest struct {
	group, at int
	source    SourceRange
	pack      PackRange
	ranges    []SourceRange // A legacy manifest supplies all the ranges in one read.
	metadata  bool
	digest    string
}

// excerpts reads each distinct blob of a batch once, cutting cache hits
// synchronously and overlapping misses with reads started during lookup.
// The caller owns located and rechecks access after any canonical read.
func (s Hydrator) excerpts(ctx context.Context, org string, located map[int]Located, leads map[*Located]string, pre *blobPrefetch) (readBlobs bool, err error) {
	var batch excerptBatch
	if parent := trace.SpanFromContext(ctx); parent.IsRecording() {
		var span trace.Span
		ctx, span = parent.TracerProvider().Tracer("quivr").Start(ctx, "content.hydrate.excerpts")
		batch.cutTime = new(atomic.Int64)
		defer func() {
			// Cuts can overlap one another and canonical reads.
			span.SetAttributes(attribute.Int64("quivr.excerpt.cut_ns", batch.cutTime.Load()))
			telemetry.Fail(span, err)
			span.End()
		}()
	}
	if err := batch.plan(org, located, leads); err != nil {
		return false, err
	}
	hits := s.BlobCache.getBatch(batch.groups)
	for _, g := range batch.groups {
		if g.entry != nil {
			if err := batch.cutBlob(s.BlobCache, g.entry, g); err != nil {
				return false, err
			}
		}
	}
	if misses := len(batch.groups) - hits; misses > 0 {
		readBlobs = true
		if err := batch.readMisses(ctx, s, pre, misses); err != nil {
			return true, err
		}
	}
	return readBlobs, batch.assemble(located, leads)
}

// pieceCount counts only text that must be cut from canonical storage.
// A region or temporal anchor can have a digest of the empty string.
func (l *Located) pieceCount() int {
	switch {
	case l.VerifiedText:
		return 0
	case len(l.Sources) > 0:
		return len(l.Sources)
	case l.ManifestBlob.Key != "" && len(l.Segment.Derivation.SourceRanges) > 0:
		return len(l.Segment.Derivation.SourceRanges)
	case l.Blob.Key == "" && l.ManifestBlob.Key == "" && (l.Segment.Derivation.Region != nil || l.Segment.Derivation.Temporal != nil) && l.Segment.Start == 0 && l.Segment.End == 0:
		return 0
	default:
		return 1
	}
}

func (b *excerptBatch) plan(org string, located map[int]Located, leads map[*Located]string) error {
	var pieces, targets, metadata int
	count := func(l *Located) {
		if l.ExtensionsBlob.Key != "" {
			metadata++
		} else if l.VerifiedText {
			return
		}
		targets++
		pieces += l.pieceCount()
	}
	for _, l := range located {
		count(&l)
	}
	for lead := range leads {
		count(lead)
	}
	if targets == 0 {
		return nil
	}
	b.pieces = make([]SourceExcerpt, pieces)
	b.targets = make([]excerptTarget, 0, targets)
	b.requests = make([]excerptRequest, 0, pieces+metadata)
	b.groups = make([]blobGroup, 0, pieces+metadata)
	groupOf := make(map[excerptGroupID]int, pieces+metadata)
	add := func(blob Blob, request excerptRequest) error {
		return b.addRequest(org, groupOf, blob, request)
	}
	at := 0
	target := func(l *Located, t excerptTarget) error {
		if l.ExtensionsBlob.Key != "" {
			if err := add(l.ExtensionsBlob, excerptRequest{at: len(b.targets), metadata: true}); err != nil {
				return err
			}
		} else if l.VerifiedText {
			return nil
		}
		n := l.pieceCount()
		t.first, t.end = at, at+n
		b.targets = append(b.targets, t)
		switch {
		case n == 0:
			return nil
		case len(l.Sources) > 0:
			for k, source := range l.Sources {
				if err := add(source.Blob, excerptRequest{at: at + k, source: source.Range, pack: source.Pack}); err != nil {
					return err
				}
			}
		case l.ManifestBlob.Key != "" && len(l.Segment.Derivation.SourceRanges) > 0:
			if err := add(l.ManifestBlob, excerptRequest{at: at, ranges: l.Segment.Derivation.SourceRanges}); err != nil {
				return err
			}
		default:
			source := SourceRange{PartKey: l.Segment.PartKey, Start: l.Segment.Start, End: l.Segment.End}
			if err := add(l.Blob, excerptRequest{at: at, source: source, pack: l.Pack, digest: l.TextSHA256}); err != nil {
				return err
			}
		}
		at += n
		return nil
	}

	for i, l := range located {
		if err := target(&l, excerptTarget{index: i}); err != nil {
			return err
		}
	}
	for lead := range leads {
		if err := target(lead, excerptTarget{lead: lead}); err != nil {
			return err
		}
	}
	b.groupRequests()
	return nil
}

type excerptGroupID struct {
	key      string
	metadata bool
}

func (b *excerptBatch) addRequest(org string, groupOf map[excerptGroupID]int, blob Blob, r excerptRequest) error {
	id := excerptGroupID{blob.Key, r.metadata}
	g, ok := groupOf[id]
	if !ok {
		g = len(b.groups)
		groupOf[id] = g
		b.groups = append(b.groups, blobGroup{key: blobCacheKey{organization: org, key: blob.Key, sha256: blob.SHA256, size: blob.Size, metadata: r.metadata}})
	} else if key := b.groups[g].key; key.sha256 != blob.SHA256 || key.size != blob.Size {
		return ErrArtifactCorrupt
	}
	r.group = g
	b.groups[g].end++
	b.requests = append(b.requests, r)
	return nil
}

// Group by counting, avoiding a sort or an allocation per blob.
func (b *excerptBatch) groupRequests() {
	next := 0
	for i := range b.groups {
		g := &b.groups[i]
		count := g.end
		g.start, g.end = next, next
		next += count
	}
	b.order = make([]int, len(b.requests))
	for j, r := range b.requests {
		g := &b.groups[r.group]
		b.order[g.end] = j
		g.end++
	}
}

// readMisses shares slots with prefetch. Waiting for an existing read needs
// no slot. Stop scheduling work on the first failure and join all readers.
func (b *excerptBatch) readMisses(ctx context.Context, s Hydrator, pre *blobPrefetch, misses int) error {
	slots := pre.readSlots()
	if slots == nil {
		slots = make(chan struct{}, min(blobReadParallelism, misses))
	}
	reads, batch := errgroup.WithContext(ctx)
	start := func(g blobGroup, prefetched *prefetchedBlob) {
		reads.Go(func() (err error) {
			if prefetched == nil {
				defer func() { <-slots }()
			}
			defer func() {
				if r := recover(); r != nil {
					err = recoveredBlobPanic(r)
				}
			}()
			if err := batch.Err(); err != nil {
				return err
			}
			return b.readGroup(batch, s, g, prefetched)
		})
	}
	// Observe every required prefetch before waiting for a slot. Otherwise a
	// page of stalled range reads could hide a failed prefetch behind them.
	pending := make([]int, 0, misses)
	for i, g := range b.groups {
		if g.entry != nil {
			continue
		}
		if flight := pre.flight(g.key); flight != nil {
			start(g, flight)
		} else {
			pending = append(pending, i)
		}
	}
schedule:
	for _, i := range pending {
		select {
		case slots <- struct{}{}:
			start(b.groups[i], nil)
		case <-batch.Done():
			break schedule
		}
	}
	if err := reads.Wait(); err != nil {
		return err
	}
	return ctx.Err()
}

func (b *excerptBatch) readGroup(ctx context.Context, s Hydrator, g blobGroup, prefetched *prefetchedBlob) error {
	var entry *blobCacheEntry
	var err error
	if prefetched != nil {
		entry, err = prefetched.wait(ctx)
	} else {
		if start, length, ok := b.packedSpan(g); ok {
			text, readErr := s.readPackedRange(ctx, g.key, start, length)
			if readErr == nil && b.cutPackedRange(g, text, start) == nil {
				return nil
			}
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		// Verify the whole shared object if a range was unavailable or corrupt.
		entry, err = s.readBlob(ctx, g.key)
	}
	if err != nil {
		return err
	}
	return b.cutBlob(s.BlobCache, entry, g)
}

// assemble runs only after every read has finished. Give each hydrated
// candidate its own metadata and a capacity-limited slice of source pieces.
func (b *excerptBatch) assemble(located map[int]Located, leads map[*Located]string) error {
	for _, t := range b.targets {
		var l Located
		if t.lead != nil {
			l = *t.lead
		} else {
			l = located[t.index]
		}
		if m := t.metadata; m != nil {
			if m.common != "" {
				l.CommonMetadata = json.RawMessage(m.common)
			} else {
				l.CommonMetadata = nil
			}
			l.applyTranscript(m.transcript)
		}
		if !l.VerifiedText {
			pieces := b.pieces[t.first:t.end:t.end]
			text := joinExcerpts(pieces, l.Segment.Derivation.SourceSeparator)
			if !hashMatches(text, l.TextSHA256) {
				return fmt.Errorf("canonical excerpt mismatch: %w", ErrArtifactCorrupt)
			}
			l.Segment.Text = text
			if len(l.Sources) > 0 || (l.ManifestBlob.Key != "" && len(l.Segment.Derivation.SourceRanges) > 0) {
				l.Segment.SourceExcerpts = pieces
			}
		}
		if t.lead != nil {
			leads[t.lead] = l.Segment.Text
		} else {
			located[t.index] = l
		}
	}
	return nil
}

func joinExcerpts(pieces []SourceExcerpt, separator string) string {
	switch len(pieces) {
	case 0:
		return ""
	case 1:
		return pieces[0].Text
	}
	n := len(separator) * (len(pieces) - 1)
	for _, p := range pieces {
		n += len(p.Text)
	}
	var b strings.Builder
	b.Grow(n)
	for i, p := range pieces {
		if i > 0 {
			b.WriteString(separator)
		}
		b.WriteString(p.Text)
	}
	return b.String()
}
