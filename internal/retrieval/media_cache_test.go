package retrieval

import (
	"bytes"
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
)

type thumbnailRechecker struct{ content.BaselineRepository }

func (thumbnailRechecker) RecheckHydration(_ context.Context, _ corpus.Scope, candidates []content.Candidate) (map[int]bool, error) {
	allowed := make(map[int]bool)
	for i, candidate := range candidates {
		allowed[i] = candidate.SegmentID != "withdrawn"
	}
	return allowed, nil
}

type thumbnailSignFunc func(context.Context, string, time.Duration) (string, time.Time, error)

func (f thumbnailSignFunc) PresignGet(ctx context.Context, key string, ttl time.Duration) (string, time.Time, error) {
	return f(ctx, key, ttl)
}

func TestMintThumbnailsReusesSignatureForCurrentHits(t *testing.T) {
	const key = "images/thumbnail"
	const signed = "https://blob.example/images/thumbnail?sig=x%2By%3D"
	expires := time.Unix(1_800_000_000, 0)
	calls := 0
	s := Service{
		Hydrator: content.Hydrator{Baseline: thumbnailRechecker{}},
		Thumbnails: thumbnailSignFunc(func(_ context.Context, objectKey string, ttl time.Duration) (string, time.Time, error) {
			calls++
			if objectKey != key || ttl != 2*time.Minute {
				t.Fatalf("signer received key %q and TTL %v", objectKey, ttl)
			}
			return signed, expires, nil
		}),
	}
	shared := &content.HitMedia{ThumbnailObjectKey: key}
	first := Hit{Hydrated: content.Hydrated{Segment: content.Segment{ID: "first"}, Media: shared}}
	withdrawn := Hit{Hydrated: content.Hydrated{Segment: content.Segment{ID: "withdrawn"}, Media: shared}}
	second := Hit{Hydrated: content.Hydrated{Segment: content.Segment{ID: "second"}, Media: shared}}
	scope := corpus.Scope{Organization: "org", Actions: []string{"content:read", "search:query"}}
	res := Result{Hits: []Hit{first, withdrawn, second}}
	if err := s.mintThumbnails(t.Context(), scope, Request{}, &res, nil); err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) != 2 || res.Hits[0].Segment.ID != "first" || res.Hits[1].Segment.ID != "second" {
		t.Fatalf("expected the two current hits in order, got %+v", res.Hits)
	}
	if calls != 1 {
		t.Fatalf("PresignGet called %d times, want once for the shared key", calls)
	}
	for _, hit := range res.Hits {
		if hit.Media.ThumbnailURL != signed || hit.Media.ThumbnailExpiresAt != expires || hit.Media == shared {
			t.Fatalf("hit %s media = %+v, want a copy carrying the signer output", hit.Segment.ID, hit.Media)
		}
	}
}

// addressedThumbnails stores n distinct JPEG thumbnails under content-addressed
// keys, as Blobs.Put names them, and returns their image hits.
func addressedThumbnails(reader *fakeThumbnailReader, n int) []*content.Hydrated {
	hits := make([]*content.Hydrated, n)
	for i := range hits {
		data := append(bytes.Clone(testJPEG), byte(i))
		key := content.Hash([]byte("org")) + "/sha256/" + content.Hash(data)
		reader.objects[key] = data
		hits[i] = imageHit(key)
	}
	return hits
}

// A repeated search attaches the same thumbnails without reading any object
// again: thumbnails are cached through the hydration BlobCache.
func TestAttachThumbnailsReadsThroughBlobCache(t *testing.T) {
	reader := &fakeThumbnailReader{objects: map[string][]byte{}}
	hydrated := addressedThumbnails(reader, 12)
	s := Service{ThumbnailBytes: reader, Hydrator: content.Hydrator{BlobCache: content.NewHydrationBlobCache(content.DefaultHydrationBlobCacheBytes)}}
	var first []plugins.Candidate
	for i := range 3 {
		out := make([]plugins.Candidate, len(hydrated))
		s.attachThumbnails(context.Background(), out, hydrated, 10)
		for j, c := range out {
			if (c.Thumbnail != nil) != (j < 10) {
				t.Fatalf("search %d candidate %d thumbnail = %v", i, j, c.Thumbnail != nil)
			}
			if c.Thumbnail != nil && !bytes.Equal(c.Thumbnail.Data, reader.objects[hydrated[j].Media.ThumbnailObjectKey]) {
				t.Fatalf("search %d candidate %d has another thumbnail's bytes", i, j)
			}
		}
		if i == 0 {
			first = out
			continue
		}
		for j := range out {
			if (out[j].Thumbnail == nil) != (first[j].Thumbnail == nil) || out[j].Thumbnail != nil && (out[j].Thumbnail.MediaType != first[j].Thumbnail.MediaType || !bytes.Equal(out[j].Thumbnail.Data, first[j].Thumbnail.Data)) {
				t.Fatalf("search %d candidate %d differs from the cold search", i, j)
			}
		}
		// Each candidate owns its bytes: changing them leaves the cache intact.
		out[0].Thumbnail.Data[0] = 0
	}
	if n := reader.calls.Load(); n != 10 {
		t.Fatalf("%d object reads over three searches, want 10: one per thumbnail", n)
	}
}

// Thumbnails whose bytes do not match their key's digest are still attached,
// as before, but never cached.
func TestAttachThumbnailsNeverCachesForgedBytes(t *testing.T) {
	reader := &fakeThumbnailReader{objects: map[string][]byte{}}
	key := content.Hash([]byte("org")) + "/sha256/" + content.Hash([]byte("other bytes"))
	reader.objects[key] = testJPEG
	s := Service{ThumbnailBytes: reader, Hydrator: content.Hydrator{BlobCache: content.NewHydrationBlobCache(content.DefaultHydrationBlobCacheBytes)}}
	for range 2 {
		out := make([]plugins.Candidate, 1)
		s.attachThumbnails(context.Background(), out, []*content.Hydrated{imageHit(key)}, 1)
		if out[0].Thumbnail == nil || !bytes.Equal(out[0].Thumbnail.Data, testJPEG) {
			t.Fatalf("thumbnail = %+v, want the bytes read", out[0].Thumbnail)
		}
	}
	if n := reader.calls.Load(); n != 2 {
		t.Fatalf("%d object reads, want 2: unverified bytes are never cached", n)
	}
}

// gatedThumbnailReader holds every read until released.
type gatedThumbnailReader struct {
	*fakeThumbnailReader
	release chan struct{}
	waiting *atomic.Int64
}

func (g gatedThumbnailReader) ReadThumbnail(ctx context.Context, key string, maxBytes int64) ([]byte, error) {
	g.waiting.Add(1)
	select {
	case <-g.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return g.fakeThumbnailReader.ReadThumbnail(ctx, key, maxBytes)
}

// A cold search reads every thumbnail it may attach in a single wave.
func TestAttachThumbnailsReadsOneWave(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader := &fakeThumbnailReader{objects: map[string][]byte{}}
		hydrated := addressedThumbnails(reader, plugins.MaxCandidateThumbnails+5)
		gated := gatedThumbnailReader{fakeThumbnailReader: reader, release: make(chan struct{}), waiting: &atomic.Int64{}}
		s := Service{ThumbnailBytes: gated, Hydrator: content.Hydrator{BlobCache: content.NewHydrationBlobCache(content.DefaultHydrationBlobCacheBytes)}}
		out := make([]plugins.Candidate, len(hydrated))
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.attachThumbnails(t.Context(), out, hydrated, plugins.MaxCandidateThumbnails)
		}()
		synctest.Wait()
		if n := gated.waiting.Load(); n != plugins.MaxCandidateThumbnails {
			t.Fatalf("%d reads in flight, want all %d at once", n, plugins.MaxCandidateThumbnails)
		}
		close(gated.release)
		<-done
		if n := reader.calls.Load(); n != plugins.MaxCandidateThumbnails {
			t.Fatalf("%d reads, want %d", n, plugins.MaxCandidateThumbnails)
		}
	})
}

// slowThumbnailReader adds one object store round trip to every read.
type slowThumbnailReader struct {
	*fakeThumbnailReader
	latency time.Duration
}

func (s slowThumbnailReader) ReadThumbnail(ctx context.Context, key string, maxBytes int64) ([]byte, error) {
	t := time.NewTimer(s.latency)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return s.fakeThumbnailReader.ReadThumbnail(ctx, key, maxBytes)
}

// BenchmarkAttachThumbnails30 attaches the maximum 30 candidate thumbnails
// with 25 ms per object store read, cold (no cache) and warm (cached).
func BenchmarkAttachThumbnails30(b *testing.B) {
	reader := &fakeThumbnailReader{objects: map[string][]byte{}}
	hydrated := addressedThumbnails(reader, plugins.MaxCandidateThumbnails)
	slow := slowThumbnailReader{fakeThumbnailReader: reader, latency: 25 * time.Millisecond}
	for _, warm := range []bool{false, true} {
		b.Run(fmt.Sprintf("warm=%v", warm), func(b *testing.B) {
			s := Service{ThumbnailBytes: slow}
			if warm {
				s.Hydrator.BlobCache = content.NewHydrationBlobCache(content.DefaultHydrationBlobCacheBytes)
				s.attachThumbnails(context.Background(), make([]plugins.Candidate, len(hydrated)), hydrated, len(hydrated))
			}
			for b.Loop() {
				out := make([]plugins.Candidate, len(hydrated))
				s.attachThumbnails(context.Background(), out, hydrated, len(hydrated))
				if out[len(out)-1].Thumbnail == nil {
					b.Fatal("thumbnail missing")
				}
			}
		})
	}
}
