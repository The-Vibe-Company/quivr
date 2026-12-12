package content

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

// derivativeKey names data as Blobs.Put does.
func derivativeKey(org string, data []byte) string {
	return Hash([]byte(org)) + "/sha256/" + Hash(data)
}

// objectReader counts reads of one object and returns data or err.
type objectReader struct {
	data  []byte
	err   error
	reads atomic.Int32
}

func (r *objectReader) read(context.Context) ([]byte, error) {
	r.reads.Add(1)
	if r.err != nil {
		return nil, r.err
	}
	return bytes.Clone(r.data), nil
}

// A content-addressed derivative is read once, then served from the cache;
// each caller owns its bytes.
func TestReadDerivativeCachesVerifiedObjects(t *testing.T) {
	ctx := context.Background()
	c := NewHydrationBlobCache(DefaultHydrationBlobCacheBytes)
	r := &objectReader{data: []byte("\xff\xd8\xff thumbnail bytes")}
	key := derivativeKey("org", r.data)
	for range 3 {
		got, err := c.ReadDerivative(ctx, key, r.read)
		if err != nil || !bytes.Equal(got, r.data) {
			t.Fatalf("got %q, %v; want the object", got, err)
		}
		got[0] = 0 // a caller's change never reaches the cache
	}
	if n := r.reads.Load(); n != 1 {
		t.Fatalf("%d object reads, want 1", n)
	}
	if s := c.Stats(); s.Entries != 1 || s.Bytes < int64(len(r.data)) {
		t.Fatalf("cache stats %+v, want the one object charged", s)
	}
}

// Bytes that do not hash to their key's digest, keys that name no digest,
// failed reads and a nil cache are never cached: every call reads again.
func TestReadDerivativeNeverCachesUnverifiedObjects(t *testing.T) {
	ctx := context.Background()
	data := []byte("thumbnail")
	for _, tc := range []struct {
		name  string
		cache *HydrationBlobCache
		key   string
		r     *objectReader
	}{
		{"forged bytes", NewHydrationBlobCache(DefaultHydrationBlobCacheBytes), derivativeKey("org", []byte("other")), &objectReader{data: data}},
		{"not content addressed", NewHydrationBlobCache(DefaultHydrationBlobCacheBytes), "thumbnails/k1.jpg", &objectReader{data: data}},
		{"short digest", NewHydrationBlobCache(DefaultHydrationBlobCacheBytes), "org/sha256/abc", &objectReader{data: data}},
		{"upper-case digest", NewHydrationBlobCache(DefaultHydrationBlobCacheBytes), "org/sha256/" + string(bytes.ToUpper([]byte(Hash(data)))), &objectReader{data: data}},
		{"failed read", NewHydrationBlobCache(DefaultHydrationBlobCacheBytes), derivativeKey("org", data), &objectReader{err: errors.New("object store unavailable")}},
		{"nil cache", nil, derivativeKey("org", data), &objectReader{data: data}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for range 2 {
				got, err := tc.cache.ReadDerivative(ctx, tc.key, tc.r.read)
				if !errors.Is(err, tc.r.err) || (err == nil && !bytes.Equal(got, data)) {
					t.Fatalf("got %q, %v; want the reader's answer", got, err)
				}
			}
			if n := tc.r.reads.Load(); n != 2 {
				t.Fatalf("%d object reads, want 2: nothing may be cached", n)
			}
			if tc.cache.Stats().Entries != 0 {
				t.Fatalf("cache holds %d entries, want none", tc.cache.Stats().Entries)
			}
		})
	}
}

// A derivative never answers a canonical text read of the same object, nor
// the reverse: their entries are keyed apart.
func TestReadDerivativeIsKeyedApartFromText(t *testing.T) {
	ctx := context.Background()
	c := NewHydrationBlobCache(DefaultHydrationBlobCacheBytes)
	blobs := &countingBlobs{}
	blob, err := blobs.Put(ctx, "org", []byte("shared bytes"))
	if err != nil {
		t.Fatal(err)
	}
	svc := Service{Blobs: blobs, BlobCache: c}
	if _, err := svc.Hydrator().readBlob(ctx, blobCacheKey{organization: "org", key: blob.Key, sha256: blob.SHA256, size: blob.Size}); err != nil {
		t.Fatal(err)
	}
	r := &objectReader{data: []byte("shared bytes")}
	if _, err := c.ReadDerivative(ctx, blob.Key, r.read); err != nil {
		t.Fatal(err)
	}
	if r.reads.Load() != 1 || c.Stats().Entries != 2 {
		t.Fatalf("derivative reads %d, entries %d; want a read and an entry of its own", r.reads.Load(), c.Stats().Entries)
	}
}

// Concurrent misses of one derivative share a single object read.
func TestReadDerivativeSharesConcurrentMisses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := NewHydrationBlobCache(DefaultHydrationBlobCacheBytes)
		data := []byte("thumbnail")
		release := make(chan struct{})
		var reads atomic.Int32
		read := func(ctx context.Context) ([]byte, error) {
			reads.Add(1)
			select {
			case <-release:
				return bytes.Clone(data), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				if got, err := c.ReadDerivative(t.Context(), derivativeKey("org", data), read); err != nil || !bytes.Equal(got, data) {
					t.Errorf("got %q, %v", got, err)
				}
			})
		}
		synctest.Wait()
		close(release)
		wg.Wait()
		if n := reads.Load(); n != 1 {
			t.Fatalf("%d object reads, want 1 shared read", n)
		}
	})
}

// Derivatives together hold at most 1/derivativeShare of the cache's budget:
// one admitted over it evicts the least recently used derivatives, never
// canonical text, so traffic that moves on to new derivatives caches them.
func TestReadDerivativeShareEvictsOldestDerivatives(t *testing.T) {
	ctx := context.Background()
	c := NewHydrationBlobCache(8 * 4096)
	svc := Service{Blobs: &countingBlobs{}, BlobCache: c}
	blob, err := svc.Blobs.Put(ctx, "org", bytes.Repeat([]byte{'x'}, 3000))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Hydrator().readBlob(ctx, blobCacheKey{organization: "org", key: blob.Key, sha256: blob.SHA256, size: blob.Size}); err != nil {
		t.Fatal(err)
	}
	var readers []*objectReader
	for i := range 3 {
		readers = append(readers, &objectReader{data: append(bytes.Repeat([]byte{'t'}, 1500), byte(i))})
	}
	read := func(i int) {
		t.Helper()
		if _, err := c.ReadDerivative(ctx, derivativeKey("org", readers[i].data), readers[i].read); err != nil {
			t.Fatal(err)
		}
	}
	// Two derivatives fill the share; the third evicts the least recently
	// used one, then stays cached.
	read(0)
	read(1)
	read(0)
	read(2)
	read(2)
	read(0)
	read(1)
	reads := []int32{readers[0].reads.Load(), readers[1].reads.Load(), readers[2].reads.Load()}
	if reads[0] != 1 || reads[1] != 2 || reads[2] != 1 {
		t.Fatalf("object reads %v, want [1 2 1]: the least recently used derivative is evicted", reads)
	}
	c.mu.Lock()
	derivatives, share := c.derivativeBytes, c.maxBytes/derivativeShare
	c.mu.Unlock()
	if derivatives > share {
		t.Fatalf("derivatives hold %d bytes, over their %d byte share", derivatives, share)
	}
	if c.resident(blobCacheKey{organization: "org", key: blob.Key, sha256: blob.SHA256, size: blob.Size}) == nil {
		t.Fatal("a derivative evicted canonical text")
	}
	// Evicting every entry releases the derivatives' share.
	c.mu.Lock()
	c.evictLocked(c.maxBytes)
	derivatives, head := c.derivativeBytes, c.dhead
	c.mu.Unlock()
	if derivatives != 0 || head != nil {
		t.Fatalf("derivatives hold %d bytes (list head %v) after eviction, want none", derivatives, head)
	}
}
