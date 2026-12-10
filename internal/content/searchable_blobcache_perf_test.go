package content

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func blobCacheScalePerfKeys(n int) ([]blobCacheKey, []string) {
	keys := make([]blobCacheKey, n)
	texts := make([]string, n)
	for i := range n {
		text := strings.Repeat("canonical immutable hydration text ", 4) + strconv.Itoa(i)
		texts[i] = text
		keys[i] = blobCacheKey{
			organization: "org-" + strconv.Itoa(i%16),
			key:          "blob-" + strconv.Itoa(i),
			sha256:       Hash([]byte(text)),
			size:         int64(len(text)),
		}
	}
	return keys, texts
}

func blobCacheScalePerfFill(t testing.TB, c *HydrationBlobCache, keys []blobCacheKey, texts []string) {
	t.Helper()
	for i := range keys {
		c.put(newBlobEntry(keys[i], texts[i]))
	}
	if got := c.Stats().Entries; got != len(keys) {
		t.Fatalf("prefilled %d entries, want %d", got, len(keys))
	}
}

func TestHydrationBlobCacheShardingBudgetAndOrganizationIsolation(t *testing.T) {
	c := NewHydrationBlobCache(DefaultHydrationBlobCacheBytes)
	if got := len(c.shards); got != hydrationBlobCacheShardTarget || got&(got-1) != 0 {
		t.Fatalf("default cache has %d shards, want a power of two (%d)", got, hydrationBlobCacheShardTarget)
	}
	var budget int64
	for i, shard := range c.shards {
		if want := c.maxBytes / int64(len(c.shards)); shard.budget != want {
			t.Fatalf("shard %d budget = %d, want %d", i, shard.budget, want)
		}
		budget += shard.budget
	}
	if budget > c.maxBytes {
		t.Fatalf("shard budgets total %d, over the %d byte cap", budget, c.maxBytes)
	}

	text := strings.Repeat("shared bytes", 8)
	a := blobCacheKey{organization: "org-a", key: "same-key", sha256: Hash([]byte(text)), size: int64(len(text))}
	b := blobCacheKey{organization: "org-b", key: "same-key", sha256: Hash([]byte(text)), size: int64(len(text))}
	c.put(newBlobEntry(a, text))
	if c.get(b) != nil {
		t.Fatal("organization b hit organization a's entry")
	}
	if got := c.Stats().Entries; got != 1 {
		t.Fatalf("cache holds %d entries, want 1", got)
	}
}

func TestHydrationBlobCacheShardedConcurrentAccounting(t *testing.T) {
	c := NewHydrationBlobCache(4 << 20)
	var wg sync.WaitGroup
	for g := range 64 {
		wg.Go(func() {
			for i := range 256 {
				text := strconv.Itoa(g) + "-" + strconv.Itoa(i) + strings.Repeat("é", 64)
				key := blobCacheKey{
					organization: "org-" + strconv.Itoa(g%8),
					key:          "blob-" + strconv.Itoa(i),
					sha256:       Hash([]byte(text)),
					size:         int64(len(text)),
				}
				c.put(newBlobEntry(key, text))
				if got := c.get(key); got == nil {
					t.Errorf("goroutine %d lost its just-admitted blob", g)
					return
				}
			}
		})
	}
	wg.Wait()
	if stats := c.Stats(); stats.Bytes > stats.MaxBytes {
		t.Fatalf("cache holds %d bytes, over the %d byte cap", stats.Bytes, stats.MaxBytes)
	}
}

func TestHydrationBlobCacheConfiguredDerivativeShare(t *testing.T) {
	c := NewHydrationBlobCacheWithDerivativeShare(16<<20, 4)
	for i, shard := range c.shards {
		if shard.derivativeShare != 4 {
			t.Fatalf("shard %d derivative share = %d, want 4", i, shard.derivativeShare)
		}
		if got, want := shard.derivativeBudget(), shard.budget/4; got != want {
			t.Fatalf("shard %d derivative budget = %d, want %d", i, got, want)
		}
	}
	if got := NewHydrationBlobCacheWithDerivativeShare(16<<20, 0).shards[0].derivativeShare; got != DefaultHydrationBlobCacheDerivativeShare {
		t.Fatalf("zero share = %d, want the default %d", got, DefaultHydrationBlobCacheDerivativeShare)
	}
}

// BenchmarkHydrationBlobCacheShardedParallel pairs the former single-lock
// cache (shards=1) with the sharded cache over the same hit-heavy parallel
// workload, so the reported ns/op difference isolates shard lock contention
// rather than storage or hashing changes.
func BenchmarkHydrationBlobCacheShardedParallel(b *testing.B) {
	const keyCount = 8192
	keys, texts := blobCacheScalePerfKeys(keyCount)
	for _, shards := range []int{1, hydrationBlobCacheShardTarget} {
		b.Run(fmt.Sprintf("shards=%d", shards), func(b *testing.B) {
			c := newHydrationBlobCache(128<<20, DefaultHydrationBlobCacheDerivativeShare, shards)
			blobCacheScalePerfFill(b, c, keys, texts)
			b.ReportAllocs()
			b.ResetTimer()
			var next atomic.Uint64
			b.RunParallel(func(pb *testing.PB) {
				offset := int(next.Add(1)) * 131
				for i := 0; pb.Next(); i++ {
					key := keys[(offset+i*4099)&(keyCount-1)]
					if got := c.get(key); got == nil {
						b.Errorf("blob was evicted during the benchmark")
						return
					}
				}
			})
			b.StopTimer()
			if got := c.Stats().Entries; got != keyCount {
				b.Fatalf("cache holds %d entries after the run, want %d", got, keyCount)
			}
		})
	}
}
