package content

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
)

// blobReadParallelism bounds the concurrent canonical blob reads of one
// hydration batch, its prefetched reads included, matching the S3
// transport's idle connection pool so a search page's cold blobs, leads
// included, complete in a single round-trip wave.
const blobReadParallelism = 128

// packedRangeMinBlobBytes is the smallest blob worth reading a packed
// sub-range from instead of the whole object.
const packedRangeMinBlobBytes int64 = 64 << 10

// verifiedBlobReader returns bytes only after verifying the full object.
type verifiedBlobReader interface {
	ReadVerified(context.Context, Blob) ([]byte, error)
}

// RangeBlobReader optionally reads an exact byte window of an immutable
// object. Canonical hydration uses it to fetch only the spanned bytes of
// packed text Parts; every returned excerpt is still verified against its
// recorded digest, and any range failure falls back to a verified full read.
type RangeBlobReader interface {
	ReadRange(ctx context.Context, key string, offset, count int64) (io.ReadCloser, error)
}

// readBlob reads a missed blob, through one shared flight per cacheable key
// when BlobCache is set, and admits it to BlobCache only when its bytes match
// the size and SHA-256 that canonical storage recorded. A metadata key's
// entry holds only the extensionsMetadata parsed from the blob, never its
// raw JSON.
func (s Hydrator) readBlob(ctx context.Context, key blobCacheKey) (*blobCacheEntry, error) {
	read := func(ctx context.Context) (*blobCacheEntry, error) {
		// An earlier flight may have admitted the blob since this batch missed.
		if e := s.BlobCache.resident(key); e != nil {
			return e, nil
		}
		blob := Blob{Key: key.key, SHA256: key.sha256, Size: key.size}
		reader, verified := s.Blobs.(verifiedBlobReader)
		var data []byte
		var err error
		if verified {
			data, err = reader.ReadVerified(ctx, blob)
		} else {
			data, err = s.Blobs.Read(ctx, blob)
		}
		if err != nil {
			return nil, err
		}
		var e *blobCacheEntry
		if key.metadata {
			m, err := decodeExtensionsMetadata(data)
			if err != nil {
				return nil, err
			}
			e = &blobCacheEntry{key: key, metadata: m}
		} else {
			e = newBlobEntry(key, string(data))
		}
		if s.BlobCache != nil && key.cacheable() && int64(len(data)) == key.size && (verified || Hash(data) == key.sha256) {
			e = s.BlobCache.put(e)
		}
		return e, nil
	}
	if s.BlobCache == nil || !key.cacheable() {
		return read(ctx)
	}
	return s.BlobCache.flights.do(ctx, key, read)
}

// readPackedRange fetches one byte window, coalescing concurrent reads of
// the same window across hydrations when BlobCache is available.
func (s Hydrator) readPackedRange(ctx context.Context, key blobCacheKey, offset, count int64) (string, error) {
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
		defer body.Close()
		// Reserve only a bounded prefix. Probe one extra byte to reject
		// servers that ignored the requested range.
		var text strings.Builder
		text.Grow(int(min(count, packedRangeMinBlobBytes)))
		n, err := io.Copy(&text, io.LimitReader(body, count+1))
		if err != nil {
			return nil, err
		}
		if n != count {
			return nil, ErrArtifactCorrupt
		}
		return &blobCacheEntry{key: key, text: text.String()}, nil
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

// blobPrefetch reads the uncached blobs of a StreamingHydrator's completed
// lookup parts while its other parts are still looked up. Its reads share one
// set of blobReadParallelism slots with the excerpt pass. The first failed
// read cancels ctx, the lookup's context, with its error as cause. A nil
// *blobPrefetch prefetches nothing.
type blobPrefetch struct {
	s   Hydrator
	org string
	// ctx scopes the lookup and every prefetched read; cancel ends both.
	ctx    context.Context
	cancel context.CancelCauseFunc
	slots  chan struct{}
	wg     sync.WaitGroup
	mu     sync.Mutex
	reads  map[blobCacheKey]*prefetchedBlob
}

// prefetchedBlob is one prefetched read; done closes once entry or err is set.
type prefetchedBlob struct {
	done  chan struct{}
	entry *blobCacheEntry
	err   error
}

func (s Hydrator) newBlobPrefetch(ctx context.Context, org string) *blobPrefetch {
	p := &blobPrefetch{s: s, org: org, slots: make(chan struct{}, blobReadParallelism), reads: map[blobCacheKey]*prefetchedBlob{}}
	p.ctx, p.cancel = context.WithCancelCause(ctx)
	return p
}

// start begins reading the blobs of located that are neither resident in
// BlobCache nor already being read. It is the ready callback of
// StreamingHydrator.HydrateStreaming and returns without waiting for reads.
func (p *blobPrefetch) start(located map[int]Located) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, l := range located {
		p.startBlobs(l)
		if l.Lead != nil {
			p.startBlobs(*l.Lead)
		}
	}
}

// startBlobs starts the reads of the blobs the excerpt pass cuts l from.
// Single-source packed sub-ranges of large blobs with a recorded excerpt
// digest are left to the excerpt pass, which reads only their spanned bytes,
// when range reads are available. The caller holds p.mu.
func (p *blobPrefetch) startBlobs(l Located) {
	p.startRead(l.ExtensionsBlob, true)
	_, rangeReads := p.s.Blobs.(RangeBlobReader)
	switch {
	case len(l.Sources) == 0 && l.ManifestBlob.Key != "" && len(l.Segment.Derivation.SourceRanges) > 0:
		p.startRead(l.ManifestBlob, false)
	case len(l.Sources) > 0:
		for _, source := range l.Sources {
			p.startRead(source.Blob, false)
		}
	default:
		if rangeReads && l.TextSHA256 != "" && l.Pack.smallRange(l.Blob.Size) {
			return
		}
		p.startRead(l.Blob, false)
	}
}

// startRead reserves a slot before launching a prefetch, so a later range
// read cannot take it while the goroutine is waiting to run. When all slots
// are busy, leave the blob for the excerpt pass. The caller holds p.mu.
func (p *blobPrefetch) startRead(blob Blob, metadata bool) {
	key := blobCacheKey{organization: p.org, key: blob.Key, sha256: blob.SHA256, size: blob.Size, metadata: metadata}
	if key.key == "" || p.ctx.Err() != nil || p.reads[key] != nil || p.s.BlobCache.resident(key) != nil {
		return
	}
	select {
	case p.slots <- struct{}{}:
	default:
		return
	}
	f := &prefetchedBlob{done: make(chan struct{})}
	p.reads[key] = f
	p.wg.Go(func() {
		defer close(f.done)
		defer func() { <-p.slots }()
		defer func() {
			if r := recover(); r != nil {
				f.entry, f.err = nil, recoveredBlobPanic(r)
			}
			if f.err != nil {
				p.cancel(f.err)
			}
		}()
		if p.ctx.Err() != nil {
			f.err = context.Cause(p.ctx)
			return
		}
		if f.entry, f.err = p.s.readBlob(p.ctx, key); f.err != nil && p.ctx.Err() != nil {
			// Cancelled by a sibling's failure: report that failure.
			f.err = context.Cause(p.ctx)
		}
	})
}

// flight returns the prefetched read of key, or nil when none was started.
func (p *blobPrefetch) flight(key blobCacheKey) *prefetchedBlob {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reads[key]
}

// readSlots returns the read slots shared with the excerpt pass, or nil.
func (p *blobPrefetch) readSlots() chan struct{} {
	if p == nil {
		return nil
	}
	return p.slots
}

// readAny reports whether any blob read from canonical storage was started.
func (p *blobPrefetch) readAny() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.reads) > 0
}

// failure returns the error a failed lookup reports: the first failed
// prefetched read's when it cancelled the lookup, else the lookup's own.
func (p *blobPrefetch) failure(err error) error {
	if cause := context.Cause(p.ctx); cause != nil && !errors.Is(cause, context.Canceled) && !errors.Is(cause, context.DeadlineExceeded) {
		return cause
	}
	return err
}

// stop cancels the reads still in flight and waits for every one to return.
func (p *blobPrefetch) stop() {
	p.cancel(context.Canceled)
	p.wg.Wait()
}

// wait returns the prefetched read's result, or ctx's error once ctx ends.
func (f *prefetchedBlob) wait(ctx context.Context) (*blobCacheEntry, error) {
	select {
	case <-f.done:
		return f.entry, f.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// bounds returns a half-open byte interval. Check the length with subtraction
// first so corrupt BIGINT offsets cannot overflow during addition.
func (p PackRange) bounds(size int64) ([2]int64, error) {
	if p.Offset == nil && p.Length == nil {
		return [2]int64{0, size}, nil
	}
	if p.Offset == nil || p.Length == nil {
		return [2]int64{}, ErrArtifactCorrupt
	}
	offset, length := *p.Offset, *p.Length
	if offset < 0 || offset > size || length <= 0 || length > size-offset {
		return [2]int64{}, ErrArtifactCorrupt
	}
	return [2]int64{offset, offset + length}, nil
}

// smallRange reports whether p addresses at most half of a blob larger than
// the packed range read threshold.
func (p PackRange) smallRange(size int64) bool {
	if p.Offset == nil || p.Length == nil || size <= packedRangeMinBlobBytes {
		return false
	}
	bounds, err := p.bounds(size)
	if err != nil {
		return false
	}
	return bounds[1]-bounds[0] <= size/2
}
