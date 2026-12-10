package weaviate

import (
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

var tenantShard500mNamePattern = regexp.MustCompile("^[a-z0-9]{64}$")

// tenantShard500mLegacyName is the pre-cache tenantName implementation. Every
// tenant already provisioned in Weaviate was named by it.
func tenantShard500mLegacyName(org, corpusID, generationID string) string {
	var tuple []byte
	for _, value := range []string{org, corpusID, generationID} {
		tuple = binary.AppendUvarint(tuple, uint64(len(value)))
		tuple = append(tuple, value...)
	}
	return content.Hash(tuple)
}

func tenantShard500mTuples() [][3]string {
	return [][3]string{
		{"org", "corpus", "generation"},
		{"", "", ""},
		{"North/West", "a_b", "c"},
		{strings.Repeat("世界/", 128), "a_b", "c"},
		{"org", strings.Repeat("c", 300), strings.Repeat("g", 300)},
		{strings.Repeat("o", 80), strings.Repeat("c", 80), strings.Repeat("g", 80)},
	}
}

func TestTenantShard500mTenantNameMatchesLegacyBytes(t *testing.T) {
	// Pinned so a change to the framing cannot slip through by also changing
	// the reference implementation above.
	const golden = "ab262aa4fd932f9f7f925eb66d61c00e30fdf00ec32c405d3c16b08a4ef424dd"
	if got := tenantName("org", "corpus", "generation"); got != golden {
		t.Fatalf("tenantName(org, corpus, generation) = %q, want %q", got, golden)
	}
	for _, tuple := range tenantShard500mTuples() {
		want := tenantShard500mLegacyName(tuple[0], tuple[1], tuple[2])
		for pass := range 2 { // miss, then cached hit
			if got := tenantName(tuple[0], tuple[1], tuple[2]); got != want {
				t.Fatalf("pass %d: tenantName(%.20q, %.20q, %.20q) = %q, legacy %q", pass, tuple[0], tuple[1], tuple[2], got, want)
			}
		}
	}
}

func TestTenantShard500mCacheHitDoesNotAllocate(t *testing.T) {
	tenantName("alloc-org", "alloc-corpus", "alloc-generation")
	shardTenantName("alloc-org", "alloc-corpus", "alloc-generation", 64, 63)
	if allocs := testing.AllocsPerRun(100, func() {
		tenantName("alloc-org", "alloc-corpus", "alloc-generation")
		shardTenantName("alloc-org", "alloc-corpus", "alloc-generation", 64, 63)
	}); allocs != 0 {
		t.Fatalf("cached tenant names allocated %.1f times per run, want 0", allocs)
	}
}

func TestTenantShard500mCacheStaysBounded(t *testing.T) {
	resets := tenantNames.resets.Load()
	for i := range 3 * tenantNameCacheCap {
		generation := fmt.Sprintf("bounded-%d", i)
		if got, want := tenantName("org", "corpus", generation), tenantShard500mLegacyName("org", "corpus", generation); got != want {
			t.Fatalf("tenantName(org, corpus, %s) = %q, legacy %q", generation, got, want)
		}
		tenantNames.mu.RLock()
		size := len(tenantNames.names)
		tenantNames.mu.RUnlock()
		if size > tenantNameCacheCap {
			t.Fatalf("cache holds %d entries after %d inserts, cap %d", size, i+1, tenantNameCacheCap)
		}
	}
	if tenantNames.resets.Load() == resets {
		t.Fatalf("cache never reset after %d distinct tuples (cap %d)", 3*tenantNameCacheCap, tenantNameCacheCap)
	}
	if entries := tenantNames.entries.Load(); entries < 1 || entries > tenantNameCacheCap {
		t.Fatalf("entry counter = %d, want within [1, %d]", entries, tenantNameCacheCap)
	}
}

func TestTenantShard500mShardTenantNames(t *testing.T) {
	const org, corpusID, generationID = "org", "corpus", "generation"
	legacy := tenantShard500mLegacyName(org, corpusID, generationID)
	for _, count := range []int{-3, 0, 1} {
		if got := shardTenantName(org, corpusID, generationID, count, 0); got != legacy {
			t.Fatalf("shardTenantName(count=%d) = %q, want legacy %q", count, got, legacy)
		}
		if got := allShardTenantNames(org, corpusID, generationID, count); len(got) != 1 || got[0] != legacy {
			t.Fatalf("allShardTenantNames(count=%d) = %q, want [%q]", count, got, legacy)
		}
	}

	seen := map[string]string{legacy: "legacy"}
	for _, count := range []int{2, 32, 64} {
		for _, generation := range []string{generationID, generationID + "-next"} {
			names := allShardTenantNames(org, corpusID, generation, count)
			if len(names) != count {
				t.Fatalf("allShardTenantNames(count=%d) returned %d names", count, len(names))
			}
			for index, name := range names {
				label := fmt.Sprintf("%s count=%d index=%d", generation, count, index)
				if !tenantShard500mNamePattern.MatchString(name) {
					t.Fatalf("%s: tenant %q breaks Weaviate naming", label, name)
				}
				if other, ok := seen[name]; ok {
					t.Fatalf("%s: tenant %q collides with %s", label, name, other)
				}
				seen[name] = label
				if again := shardTenantName(org, corpusID, generation, count, index); again != name {
					t.Fatalf("%s: tenant changed from %q to %q", label, name, again)
				}
			}
		}
	}

	// Sharded tuples must keep the legacy tuple boundaries.
	if shardTenantName("ab", "c", "d", 4, 1) == shardTenantName("a", "bc", "d", 4, 1) {
		t.Fatal("sharded tenant names merge tuple boundaries")
	}
}

func TestTenantShard500mShardTenantNameRejectsOutOfRangeIndex(t *testing.T) {
	for _, index := range []int{-1, 8, 9} {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatalf("shardTenantName(count=8, index=%d) did not panic", index)
				}
			}()
			shardTenantName("org", "corpus", "generation", 8, index)
		}()
	}
}

func TestTenantShard500mRecordShardIndexIsFNV1a(t *testing.T) {
	for _, count := range []int{-1, 0, 1} {
		if got := recordShardIndex("record", count); got != 0 {
			t.Fatalf("recordShardIndex(record, %d) = %d, want 0", count, got)
		}
	}
	for _, id := range []string{"", "a", "record-42", strings.Repeat("世界", 40)} {
		h := fnv.New64a()
		h.Write([]byte(id))
		sum := h.Sum64()
		for _, count := range []int{2, 7, 32, 64} {
			if got, want := recordShardIndex(id, count), int(sum%uint64(count)); got != want {
				t.Fatalf("recordShardIndex(%q, %d) = %d, FNV-1a gives %d", id, count, got, want)
			}
		}
	}
}

func TestTenantShard500mRecordShardIndexIsUniform(t *testing.T) {
	const records = 1 << 18
	for _, count := range []int{32, 64} {
		buckets := make([]int, count)
		for i := range records {
			buckets[recordShardIndex(fmt.Sprintf("seg_%016x", i*2654435761), count)]++
		}
		expected := float64(records) / float64(count)
		var chi2 float64
		for shard, n := range buckets {
			d := float64(n) - expected
			chi2 += d * d / expected
			if d > expected*0.05 || d < -expected*0.05 {
				t.Fatalf("count=%d: shard %d holds %d records, expected %.0f ±5%%", count, shard, n, expected)
			}
		}
		// The 99.9th percentile of chi-squared with 63 degrees of freedom is
		// about 104; the input set is fixed, so this is deterministic.
		if chi2 > 2*float64(count) {
			t.Fatalf("count=%d: chi-squared %.1f over %d buckets is not uniform", count, chi2, count)
		}
	}
}

func TestTenantShard500mPerShardLimit(t *testing.T) {
	for _, tc := range []struct{ global, shards, want int }{
		{0, 32, 0},
		{-5, 32, 0},
		{100, 0, 100},
		{100, 1, 100},
		{10, 32, 10},     // floor of 16 capped by the global limit
		{100, 32, 16},    // ceil(100/32)*3 = 12 -> floor 16
		{100, 2, 100},    // 150 capped at 100
		{1000, 32, 96},   // ceil(1000/32)=32 -> 96
		{1000, 64, 48},   // ceil(1000/64)=16 -> 48
		{1000, 3, 1000},  // 1002 capped
		{10000, 64, 471}, // ceil(10000/64)=157 -> 471
		{int(^uint(0) >> 1), 2, int(^uint(0) >> 1)},
	} {
		if got := perShardLimit(tc.global, tc.shards); got != tc.want {
			t.Fatalf("perShardLimit(%d, %d) = %d, want %d", tc.global, tc.shards, got, tc.want)
		}
	}
}

func TestTenantShard500mConcurrentCallersAgree(t *testing.T) {
	var wg sync.WaitGroup
	errs := make(chan string, 16)
	for worker := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range tenantNameCacheCap / 2 {
				generation := fmt.Sprintf("race-%d", (i*7+worker)%(tenantNameCacheCap/4))
				if got, want := tenantName("org", "corpus", generation), tenantShard500mLegacyName("org", "corpus", generation); got != want {
					errs <- fmt.Sprintf("tenantName(org, corpus, %s) = %q, legacy %q", generation, got, want)
					return
				}
				shard := recordShardIndex(generation, 64)
				if got := shardTenantName("org", "corpus", generation, 64, shard); !tenantShard500mNamePattern.MatchString(got) {
					errs <- fmt.Sprintf("shardTenantName(%s, 64, %d) = %q", generation, shard, got)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func BenchmarkTenantShard500mTenantName(b *testing.B) {
	const org, corpusID, generationID = "org_0123456789", "corpus_0123456789abcdef", "generation_0123456789abcdef"
	b.Run("legacy", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			tenantShard500mLegacyName(org, corpusID, generationID)
		}
	})
	b.Run("miss", func(b *testing.B) {
		key := tenantCacheKey{org: org, corpusID: corpusID, generationID: generationID}
		b.ReportAllocs()
		for b.Loop() {
			hashTenantTuple(key)
		}
	})
	b.Run("hit", func(b *testing.B) {
		tenantName(org, corpusID, generationID)
		b.ReportAllocs()
		for b.Loop() {
			tenantName(org, corpusID, generationID)
		}
	})
	b.Run("shard-hit-64", func(b *testing.B) {
		shardTenantName(org, corpusID, generationID, 64, 17)
		b.ReportAllocs()
		for b.Loop() {
			shardTenantName(org, corpusID, generationID, 64, 17)
		}
	})
	b.Run("hit-parallel", func(b *testing.B) {
		tenantName(org, corpusID, generationID)
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				tenantName(org, corpusID, generationID)
			}
		})
	})
}

func BenchmarkTenantShard500mRecordShardIndex(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		recordShardIndex("seg_0123456789abcdef0123456789abcdef", 64)
	}
}
