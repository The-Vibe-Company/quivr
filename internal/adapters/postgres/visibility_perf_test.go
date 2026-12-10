package postgres

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

// referencePartitionSources matches the pre-optimization linear partition loop.
func referencePartitionSources(snapshot sourceSnapshot, principals []string) visibility.Sources {
	out := visibility.Sources{RecordOverride: snapshot.recordOverride, Revision: snapshot.revision}
	for _, source := range snapshot.sources {
		if source.grant.Allows(principals) {
			out.Allowed = append(out.Allowed, source.namespace)
		} else {
			out.Denied = append(out.Denied, source.namespace)
		}
	}
	return out
}

func makePerfSnapshot(publicCount, restrictedCount, deniedCount, principalsPerGrant int) sourceSnapshot {
	sources := make([]sourceGrant, 0, publicCount+restrictedCount+deniedCount)
	for i := range publicCount {
		sources = append(sources, sourceGrant{
			namespace: fmt.Sprintf("pub-%03d", i),
			grant:     visibility.Grant{Visibility: visibility.Public},
		})
	}
	for i := range restrictedCount {
		allowed := make([]string, principalsPerGrant)
		for j := range principalsPerGrant {
			allowed[j] = fmt.Sprintf("group:team-%03d-%03d", i, j)
		}
		if i%2 == 0 && principalsPerGrant > 0 {
			allowed[principalsPerGrant-1] = fmt.Sprintf("group:shared-%02d", i%16)
		}
		sources = append(sources, sourceGrant{
			namespace: fmt.Sprintf("res-%03d", i),
			grant: visibility.Grant{
				Visibility:        visibility.Restricted,
				AllowedPrincipals: allowed,
			},
		})
	}
	for i := range deniedCount {
		sources = append(sources, sourceGrant{
			namespace: fmt.Sprintf("den-%03d", i),
		})
	}
	return sourceSnapshot{
		revision:       7,
		sources:        sources,
		recordOverride: true,
	}
}

func makeCallerPrincipals(count int) []string {
	principals := make([]string, count)
	for i := range count {
		if i%2 == 0 {
			principals[i] = fmt.Sprintf("group:shared-%02d", i%16)
		} else {
			principals[i] = fmt.Sprintf("user:caller-%03d", i)
		}
	}
	return principals
}

func TestVisibilitySourcesPartitionParity(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		snapshot   sourceSnapshot
		principals []string
	}{
		{
			name:       "empty",
			snapshot:   sourceSnapshot{revision: 3, recordOverride: true},
			principals: []string{"user:a"},
		},
		{
			name: "all_public",
			snapshot: sourceSnapshot{
				revision:       4,
				recordOverride: false,
				sources: []sourceGrant{
					{namespace: "a", grant: visibility.Grant{Visibility: visibility.Public}},
					{namespace: "b", grant: visibility.Grant{Visibility: visibility.Public, AllowedPrincipals: []string{"user:unused"}}},
				},
			},
			principals: nil,
		},
		{
			name: "all_denied_and_unknown",
			snapshot: sourceSnapshot{
				revision:       5,
				recordOverride: true,
				sources: []sourceGrant{
					{namespace: "unconfigured"},
					{namespace: "empty-restricted", grant: visibility.Grant{Visibility: visibility.Restricted}},
					{namespace: "unknown", grant: visibility.Grant{Visibility: "private", AllowedPrincipals: []string{"user:a"}}},
				},
			},
			principals: []string{"user:a"},
		},
		{
			name: "mixed_duplicates_and_empty_principals",
			snapshot: sourceSnapshot{
				revision:       9,
				recordOverride: true,
				sources: []sourceGrant{
					{namespace: "s0", grant: visibility.Grant{Visibility: visibility.Public}},
					{namespace: "s1", grant: visibility.Grant{Visibility: visibility.Restricted, AllowedPrincipals: []string{"group:a", "group:a", "group:b"}}},
					{namespace: "s2"},
					{namespace: "s3", grant: visibility.Grant{Visibility: visibility.Restricted, AllowedPrincipals: []string{"group:c"}}},
					{namespace: "s4", grant: visibility.Grant{Visibility: visibility.Restricted, AllowedPrincipals: []string{"group:b", "group:d"}}},
				},
			},
			principals: []string{"group:b", "group:b", "group:a"},
		},
		{
			name: "mixed_with_no_caller_principals",
			snapshot: sourceSnapshot{
				revision: 10,
				sources: []sourceGrant{
					{namespace: "s0", grant: visibility.Grant{Visibility: visibility.Public}},
					{namespace: "s1", grant: visibility.Grant{Visibility: visibility.Restricted, AllowedPrincipals: []string{"group:a"}}},
					{namespace: "s2"},
				},
			},
			principals: nil,
		},
		{
			name: "all_allowed_via_public_and_restricted",
			snapshot: sourceSnapshot{
				revision: 11,
				sources: []sourceGrant{
					{namespace: "s0", grant: visibility.Grant{Visibility: visibility.Public}},
					{namespace: "s1", grant: visibility.Grant{Visibility: visibility.Restricted, AllowedPrincipals: []string{"group:a"}}},
					{namespace: "s2", grant: visibility.Grant{Visibility: visibility.Restricted, AllowedPrincipals: []string{"group:b"}}},
				},
			},
			principals: []string{"group:a", "group:b", "group:extra"},
		},
		{
			name:       "over_256_sources_heap_bitset",
			snapshot:   makePerfSnapshot(40, 220, 40, 24),
			principals: makeCallerPrincipals(visibility.MaxPrincipals),
		},
		{
			name:       "many_restricted_no_match",
			snapshot:   makePerfSnapshot(12, 48, 8, 16),
			principals: []string{"user:no-match-1", "user:no-match-2"},
		},
		{
			name:       "only_restricted_partial_match",
			snapshot:   makePerfSnapshot(0, 32, 0, 16),
			principals: makeCallerPrincipals(8),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			want := referencePartitionSources(tc.snapshot, tc.principals)

			var store VisibilityStore
			key := visibilityCorpus{"org", tc.name}
			load := func(context.Context, visibilityCorpus) (sourceSnapshot, error) {
				return tc.snapshot, nil
			}
			got, err := store.sourcesUsing(t.Context(), key, tc.principals, load)
			if err != nil {
				t.Fatalf("sourcesUsing error: %v", err)
			}
			assertSourcesEqual(t, got, want)

			// Second call must hit the lock-free fast path and match identically.
			gotHit, err := store.sourcesUsing(t.Context(), key, tc.principals, load)
			if err != nil {
				t.Fatalf("sourcesUsing cache hit error: %v", err)
			}
			assertSourcesEqual(t, gotHit, want)

			// Defensive fallback on an unprepared snapshot must also match.
			unprepared := tc.snapshot
			assertSourcesEqual(t, partitionSources(&unprepared, tc.principals), want)

			// Mutating or appending to Allowed must never alias Denied or cached state.
			if len(gotHit.Allowed) > 0 {
				deniedCopy := slices.Clone(gotHit.Denied)
				gotHit.Allowed[0] = "mutated"
				_ = append(gotHit.Allowed, "appended")
				if !slices.Equal(gotHit.Denied, deniedCopy) {
					t.Fatalf("appending to Allowed mutated Denied: got %v, want %v", gotHit.Denied, deniedCopy)
				}
				gotAfter, err := store.sourcesUsing(t.Context(), key, tc.principals, load)
				if err != nil {
					t.Fatalf("sourcesUsing after mutation error: %v", err)
				}
				assertSourcesEqual(t, gotAfter, want)
			}
		})
	}
}

func assertSourcesEqual(t *testing.T, got, want visibility.Sources) {
	t.Helper()
	if got.Revision != want.Revision || got.RecordOverride != want.RecordOverride {
		t.Fatalf("metadata mismatch: got (rev=%d, override=%v), want (rev=%d, override=%v)",
			got.Revision, got.RecordOverride, want.Revision, want.RecordOverride)
	}
	if !slices.Equal(got.Allowed, want.Allowed) || (got.Allowed == nil) != (want.Allowed == nil) {
		t.Fatalf("Allowed mismatch: got %#v, want %#v", got.Allowed, want.Allowed)
	}
	if !slices.Equal(got.Denied, want.Denied) || (got.Denied == nil) != (want.Denied == nil) {
		t.Fatalf("Denied mismatch: got %#v, want %#v", got.Denied, want.Denied)
	}
}

func TestVisibilityCacheInvalidationClearsFastPathImmediately(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var s VisibilityStore
		key := visibilityCorpus{"org", "corpus-1"}
		load := &sourceLoad{}

		first, err := s.snapshotUsing(t.Context(), key, load.load)
		if err != nil || first.revision != 1 {
			t.Fatalf("first load = (%+v, %v), want revision 1", first, err)
		}
		hit, err := s.snapshotUsing(t.Context(), key, load.load)
		if err != nil || hit.revision != 1 || load.calls.Load() != 1 {
			t.Fatalf("cached hit = (%+v, %v, calls=%d), want revision 1 with 1 call", hit, err, load.calls.Load())
		}

		// Invalidating the only cached entry clears both s.cache and s.fast.
		s.invalidate(key)
		if s.fast.Load() != nil {
			t.Fatalf("expected nil fast map after invalidating sole cached entry")
		}

		second, err := s.snapshotUsing(t.Context(), key, load.load)
		if err != nil || second.revision != 2 || load.calls.Load() != 2 {
			t.Fatalf("after invalidate = (%+v, %v, calls=%d), want revision 2 with 2 calls", second, err, load.calls.Load())
		}
	})
}

func TestVisibilityCacheSecondChanceAndExpiryEviction(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var s VisibilityStore
		load := &sourceLoad{}
		key := func(i int) visibilityCorpus { return visibilityCorpus{"org", fmt.Sprintf("corpus-%03d", i)} }
		get := func(i int) {
			t.Helper()
			if _, err := s.snapshotUsing(t.Context(), key(i), load.load); err != nil {
				t.Fatal(err)
			}
		}

		// Fill to capacity; all entries start with referenced=false.
		for i := range sourceCacheEntries {
			get(i)
		}
		// Mark every entry referenced via the lock-free fast path.
		for i := range sourceCacheEntries {
			get(i)
		}
		if got := load.calls.Load(); got != sourceCacheEntries {
			t.Fatalf("expected %d loads, got %d", sourceCacheEntries, got)
		}

		// Inserting one more when all 256 entries are referenced must terminate
		// cleanly, keep the cache bounded at sourceCacheEntries, and evict corpus-000.
		get(sourceCacheEntries)
		s.mu.Lock()
		size := len(s.cache)
		s.mu.Unlock()
		if size != sourceCacheEntries {
			t.Fatalf("cache size = %d, want %d", size, sourceCacheEntries)
		}
		if m := s.fast.Load(); m == nil || len(*m) != sourceCacheEntries {
			t.Fatalf("fast map size = %v, want %d", m, sourceCacheEntries)
		}
		get(1) // Retained.
		if got := load.calls.Load(); got != sourceCacheEntries+1 {
			t.Fatalf("corpus-001 should remain cached: loads=%d, want %d", got, sourceCacheEntries+1)
		}
		get(0) // Was evicted, reloads.
		if got := load.calls.Load(); got != sourceCacheEntries+2 {
			t.Fatalf("corpus-000 should have been evicted: loads=%d, want %d", got, sourceCacheEntries+2)
		}

		// Expired cold entries are evicted before non-expired ones even if referenced.
		var expStore VisibilityStore
		expLoad := &sourceLoad{}
		for i := range 4 {
			if _, err := expStore.snapshotUsing(t.Context(), key(i), expLoad.load); err != nil {
				t.Fatal(err)
			}
			// Mark expired batch referenced while still fresh.
			if _, err := expStore.snapshotUsing(t.Context(), key(i), expLoad.load); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(sourceCacheTTL / 2)
		if _, err := expStore.snapshotUsing(t.Context(), key(100), expLoad.load); err != nil {
			t.Fatal(err)
		}
		time.Sleep(sourceCacheTTL / 2) // Keys 0..3 are now expired; key 100 is still fresh.
		if _, err := expStore.snapshotUsing(t.Context(), key(101), expLoad.load); err != nil {
			t.Fatal(err)
		}
		expStore.mu.Lock()
		remaining := len(expStore.cache)
		expStore.mu.Unlock()
		if remaining != 2 {
			t.Fatalf("expired cold entries were not purged on store: remaining=%d, want 2", remaining)
		}
	})
}

func TestVisibilityCacheConcurrentReadsInvalidationsAndEvictions(t *testing.T) {
	t.Parallel()
	var s VisibilityStore
	baseSnap := makePerfSnapshot(8, 24, 4, 16)
	principals := makeCallerPrincipals(16)
	want := referencePartitionSources(baseSnap, principals)

	var rev atomic.Int64
	load := func(_ context.Context, _ visibilityCorpus) (sourceSnapshot, error) {
		snap := baseSnap
		snap.revision = rev.Add(1)
		return snap, nil
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	// Pre-fill hot working set.
	for i := range 32 {
		if _, err := s.sourcesUsing(ctx, visibilityCorpus{"org", fmt.Sprintf("hot-%02d", i)}, principals, load); err != nil {
			t.Fatal(err)
		}
	}

	var wg sync.WaitGroup
	// Concurrent readers hammering the hot set via lock-free fast path.
	for g := range 8 {
		wg.Go(func() {
			for i := range 2000 {
				key := visibilityCorpus{"org", fmt.Sprintf("hot-%02d", (g+i)%32)}
				got, err := s.sourcesUsing(ctx, key, principals, load)
				if err != nil {
					t.Errorf("reader error: %v", err)
					return
				}
				if got.RecordOverride != want.RecordOverride || !slices.Equal(got.Allowed, want.Allowed) || !slices.Equal(got.Denied, want.Denied) {
					t.Errorf("reader got corrupted partition: %+v", got)
					return
				}
			}
		})
	}
	// Concurrent invalidator racing readers and in-flight loads.
	wg.Go(func() {
		for i := range 300 {
			s.invalidate(visibilityCorpus{"org", fmt.Sprintf("hot-%02d", i%32)})
		}
	})
	// Concurrent churn inserting beyond sourceCacheEntries to exercise eviction under load.
	wg.Go(func() {
		for i := range sourceCacheEntries + 128 {
			key := visibilityCorpus{"org", fmt.Sprintf("churn-%04d", i)}
			if _, err := s.sourcesUsing(ctx, key, principals, load); err != nil {
				t.Errorf("churn error: %v", err)
				return
			}
		}
	})
	wg.Wait()

	s.mu.Lock()
	cacheLen := len(s.cache)
	lruLen := s.lru.Len()
	s.mu.Unlock()
	if cacheLen > sourceCacheEntries || cacheLen != lruLen {
		t.Fatalf("cache invariant violated: len(cache)=%d, lru.Len()=%d, max=%d", cacheLen, lruLen, sourceCacheEntries)
	}
	if m := s.fast.Load(); m != nil && len(*m) != cacheLen {
		t.Fatalf("fast map diverged from cache: len(fast)=%d, len(cache)=%d", len(*m), cacheLen)
	}
}

func BenchmarkVisibilitySnapshotHitParallel(b *testing.B) {
	var s VisibilityStore
	snap := makePerfSnapshot(8, 8, 4, 8)
	load := func(context.Context, visibilityCorpus) (sourceSnapshot, error) { return snap, nil }
	key := visibilityCorpus{"org", "hot-corpus"}
	ctx := b.Context()
	if _, err := s.snapshotUsing(ctx, key, load); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			got, err := s.snapshotUsing(ctx, key, load)
			if err != nil || got.revision != 7 {
				b.Fatalf("unexpected snapshot: %+v, %v", got, err)
			}
		}
	})
}

func BenchmarkVisibilitySnapshotHitParallel_MultiCorpus(b *testing.B) {
	var s VisibilityStore
	snap := makePerfSnapshot(8, 8, 4, 8)
	load := func(context.Context, visibilityCorpus) (sourceSnapshot, error) { return snap, nil }
	const corpora = 64
	keys := make([]visibilityCorpus, corpora)
	ctx := b.Context()
	for i := range corpora {
		keys[i] = visibilityCorpus{"org", fmt.Sprintf("corpus-%02d", i)}
		if _, err := s.snapshotUsing(ctx, keys[i], load); err != nil {
			b.Fatal(err)
		}
	}
	var worker atomic.Uint64
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		idx := int(worker.Add(1))
		for pb.Next() {
			idx++
			got, err := s.snapshotUsing(ctx, keys[idx%corpora], load)
			if err != nil || got.revision != 7 {
				b.Fatalf("unexpected snapshot: %+v, %v", got, err)
			}
		}
	})
}

func BenchmarkVisibilitySourcesHitParallel_Small(b *testing.B) {
	var s VisibilityStore
	snap := makePerfSnapshot(4, 4, 2, 4)
	load := func(context.Context, visibilityCorpus) (sourceSnapshot, error) { return snap, nil }
	key := visibilityCorpus{"org", "small-corpus"}
	principals := makeCallerPrincipals(4)
	ctx := b.Context()
	if _, err := s.sourcesUsing(ctx, key, principals, load); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			got, err := s.sourcesUsing(ctx, key, principals, load)
			if err != nil || got.Revision != 7 {
				b.Fatalf("unexpected sources: %+v, %v", got, err)
			}
		}
	})
}

func BenchmarkVisibilitySourcesHitParallel_ManyRestricted(b *testing.B) {
	var s VisibilityStore
	snap := makePerfSnapshot(16, 48, 8, 32)
	load := func(context.Context, visibilityCorpus) (sourceSnapshot, error) { return snap, nil }
	key := visibilityCorpus{"org", "large-corpus"}
	principals := makeCallerPrincipals(32)
	ctx := b.Context()
	if _, err := s.sourcesUsing(ctx, key, principals, load); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			got, err := s.sourcesUsing(ctx, key, principals, load)
			if err != nil || got.Revision != 7 {
				b.Fatalf("unexpected sources: %+v, %v", got, err)
			}
		}
	})
}

func BenchmarkVisibilitySourcesPartition_ManyRestricted(b *testing.B) {
	snap := makePerfSnapshot(16, 48, 8, 32)
	principals := makeCallerPrincipals(32)

	b.Run("reference_linear", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			got := referencePartitionSources(snap, principals)
			if got.Revision != 7 {
				b.Fatal("unexpected revision")
			}
		}
	})

	prepared := snap
	prepared.prepare()
	b.Run("optimized_indexed", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			got := partitionSources(&prepared, principals)
			if got.Revision != 7 {
				b.Fatal("unexpected revision")
			}
		}
	})
}
