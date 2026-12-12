package content_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

// withdrawnDuringRead never finds the stale candidate and finds the others,
// then, on the recheck, no longer finds those listed in withdrawn, as when
// their Record is withdrawn while the blob is read.
type withdrawnDuringRead struct {
	content.BaselineRepository
	text      string
	withdrawn map[string]bool
	lookups   int
}

func (b *withdrawnDuringRead) Hydrate(_ context.Context, _ corpus.Scope, cs []content.Candidate) (map[int]content.Located, error) {
	b.lookups++
	out := map[int]content.Located{}
	for i, c := range cs {
		if c.SegmentID == "stale" || b.lookups > 1 && b.withdrawn[c.SegmentID] {
			continue
		}
		start := map[string]int{"a": 0, "b": 4, "c": 8}[c.SegmentID]
		h := content.Hydrated{Segment: content.Segment{ID: c.SegmentID, Start: start, End: start + 3}, TextSHA256: content.Hash([]byte(string([]rune(b.text)[start : start+3])))}
		out[i] = content.Located{Hydrated: h, Blob: content.Blob{Key: "part"}}
	}
	return out, nil
}

type countedBlob struct {
	content.Blobs
	text  string
	reads *atomic.Int64
}

func (b countedBlob) Read(context.Context, content.Blob) ([]byte, error) {
	b.reads.Add(1)
	return []byte(b.text), nil
}

type narrowRechecker struct {
	*withdrawnDuringRead
	checks int
}

func (b *narrowRechecker) RecheckHydration(_ context.Context, _ corpus.Scope, cs []content.Candidate) (map[int]bool, error) {
	b.checks++
	out := map[int]bool{}
	for i, c := range cs {
		if !b.withdrawn[c.SegmentID] {
			out[i] = true
		}
	}
	return out, nil
}

// A batch reads a blob its candidates share once, and a candidate withdrawn
// while the bytes were read is dropped at the recheck, the others kept at
// their positions.
func TestHydrationRechecksTheBatchAfterReadingIt(t *testing.T) {
	for _, narrow := range []bool{false, true} {
		const text = "één dos tri"
		baseline := &withdrawnDuringRead{text: text, withdrawn: map[string]bool{"b": true}}
		guard := &narrowRechecker{withdrawnDuringRead: baseline}
		var repository content.BaselineRepository = baseline
		wantLookups, wantChecks := 2, 0
		if narrow {
			repository = guard
			wantLookups, wantChecks = 1, 1
		}
		reads := &atomic.Int64{}
		s := content.Service{Baseline: repository, Blobs: countedBlob{text: text, reads: reads}}
		scope := corpus.Scope{Organization: "org", Actions: []string{"content:read", "search:query"}, Corpora: []string{"*"}}
		got, err := s.Hydrate(context.Background(), scope, []content.Candidate{{SegmentID: "stale"}, {SegmentID: "a"}, {SegmentID: "b"}, {SegmentID: "c"}})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || got[1].Segment.Text != "één" || got[3].Segment.Text != "tri" {
			t.Fatalf("narrow=%t: hydrated %v; want a:één at 1 and c:tri at 3, stale and b dropped", narrow, got)
		}
		if baseline.lookups != wantLookups || guard.checks != wantChecks || reads.Load() != 1 {
			t.Fatalf("narrow=%t: %d lookups, %d fences, %d blob reads; want %d lookups, %d fences and one shared blob read", narrow, baseline.lookups, guard.checks, reads.Load(), wantLookups, wantChecks)
		}
	}
}

// Packed passages retain independent Unicode source ranges and never pretend
// the joined excerpt belongs to only the first Part.
func TestPackedPassageUsesExactCanonicalRanges(t *testing.T) {
	v := content.Version{ID: "v", Manifest: content.Manifest{Parts: []content.Part{
		{Key: "a", Role: "body", Content: content.Text{Kind: "text", Text: "één 🌌"}},
		{Key: "b", Role: "body", Content: content.Text{Kind: "text", Text: "第二段"}},
	}}}
	input := content.SegmentInput{PartKey: "a", End: 5, SourceRanges: []content.SourceRange{{PartKey: "a", End: 5}, {PartKey: "b", End: 3}}, SourceSeparator: "\n\n"}
	seg, err := content.PluginSegmentation("org", v, "plugin:p@1", nil, []content.SegmentInput{input})
	if err != nil {
		t.Fatal(err)
	}
	if seg.Segments[0].Text != "één 🌌\n\n第二段" {
		t.Fatalf("packed text = %q", seg.Segments[0].Text)
	}
	changed := input
	changed.SourceSeparator = " "
	other, err := content.PluginSegmentation("org", v, "plugin:p@1", nil, []content.SegmentInput{changed})
	if err != nil || other.Segments[0].ID == seg.Segments[0].ID {
		t.Fatalf("separator must change immutable identity: %v", err)
	}
	input.SourceRanges[1].End = 4
	if _, err = content.PluginSegmentation("org", v, "plugin:p@1", nil, []content.SegmentInput{input}); err == nil {
		t.Fatal("accepted range beyond canonical Part")
	}
}

type fixtureBlobStore struct {
	content.Blobs
	mu    sync.RWMutex
	data  map[string][]byte
	reads atomic.Int64
}

func (s *fixtureBlobStore) Read(_ context.Context, b content.Blob) ([]byte, error) {
	s.reads.Add(1)
	s.mu.RLock()
	raw, ok := s.data[b.Key]
	s.mu.RUnlock()
	if !ok {
		return nil, content.ErrArtifactMissing
	}
	return append([]byte(nil), raw...), nil
}

// rangeFixtureBlobStore adds byte-range reads to a fixture blob store and
// counts both full and ranged reads so tests can tell which path ran.
type rangeFixtureBlobStore struct {
	*fixtureBlobStore
	rangeReads atomic.Int64
	rangeBytes atomic.Int64

	rangeMu sync.Mutex
	rangeFn func(key string, offset, count int64) ([]byte, error)
}

func (s *rangeFixtureBlobStore) ReadRange(_ context.Context, key string, offset, count int64) (io.ReadCloser, error) {
	s.rangeReads.Add(1)
	s.rangeBytes.Add(count)
	s.rangeMu.Lock()
	fn := s.rangeFn
	s.rangeMu.Unlock()
	if fn != nil {
		data, err := fn(key, offset, count)
		if err != nil {
			return nil, err
		}
		return io.NopCloser(bytes.NewReader(data)), nil
	}
	s.mu.RLock()
	raw, ok := s.data[key]
	s.mu.RUnlock()
	if !ok {
		return nil, content.ErrArtifactMissing
	}
	if offset < 0 || count <= 0 || offset > int64(len(raw)) || count > int64(len(raw))-offset {
		return nil, content.ErrArtifactCorrupt
	}
	return io.NopCloser(bytes.NewReader(raw[offset : offset+count])), nil
}

type fixtureHydrationRepo struct {
	content.BaselineRepository
	mu        sync.RWMutex
	located   map[string]content.Located
	withdrawn map[string]bool
	deniedOrg map[string]bool
	lookups   atomic.Int64
	rechecks  atomic.Int64
	nonAtomic atomic.Bool
}

func (r *fixtureHydrationRepo) HydrateIsAtomic(_ context.Context, _ int) bool {
	return !r.nonAtomic.Load()
}

func (r *fixtureHydrationRepo) Hydrate(_ context.Context, scope corpus.Scope, cs []content.Candidate) (map[int]content.Located, error) {
	r.lookups.Add(1)
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[int]content.Located, len(cs))
	if r.deniedOrg[scope.Organization] {
		return out, nil
	}
	for i, c := range cs {
		if r.withdrawn[c.SegmentID] {
			continue
		}
		if l, ok := r.located[c.SegmentID]; ok {
			out[i] = l
		}
	}
	return out, nil
}

func (r *fixtureHydrationRepo) RecheckHydration(_ context.Context, scope corpus.Scope, cs []content.Candidate) (map[int]bool, error) {
	r.rechecks.Add(1)
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := map[int]bool{}
	if r.deniedOrg[scope.Organization] {
		return out, nil
	}
	for i, c := range cs {
		if _, ok := r.located[c.SegmentID]; ok && !r.withdrawn[c.SegmentID] {
			out[i] = true
		}
	}
	return out, nil
}

// Repeated hydration on multi-paragraph packed segments hits the content-addressed
// LRU cache with zero additional blob reads, skips the redundant RecheckHydration
// round-trip when there are zero misses, enforces strict (organization, key, sha256)
// isolation, never caches mismatched digests, and never bypasses Postgres Hydrate
// authorization/tombstone fences or RecheckHydration when external blob reads occur.
func TestHydrationBlobCacheReusesImmutableBlobsWithoutBypassingFences(t *testing.T) {
	partA := "één 🌌 first paragraph"
	partB := "第二段 second paragraph"
	joined := "één 🌌\n\n第二段"
	blobA := content.Blob{Key: "shared/part-a", SHA256: content.Hash([]byte(partA)), Size: int64(len(partA))}
	blobB := content.Blob{Key: "shared/part-b", SHA256: content.Hash([]byte(partB)), Size: int64(len(partB))}
	// Same blob key in another org or with a different SHA-256 must not collide.
	partAlt := "different immutable bytes"
	blobAlt := content.Blob{Key: "shared/part-a", SHA256: content.Hash([]byte(partAlt)), Size: int64(len(partAlt))}
	// A mismatched digest must never poison the cache.
	blobCorrupt := content.Blob{Key: "corrupt/part", SHA256: content.Hash([]byte("expected")), Size: int64(len(partA))}

	blobs := &fixtureBlobStore{data: map[string][]byte{
		blobA.Key:       []byte(partA),
		blobB.Key:       []byte(partB),
		blobCorrupt.Key: []byte(partA),
	}}
	repo := &fixtureHydrationRepo{
		located: map[string]content.Located{
			"packed": {
				Hydrated: content.Hydrated{
					RecordID:   "r1",
					VersionID:  "v1",
					TextSHA256: content.Hash([]byte(joined)),
					Segment: content.Segment{
						ID:      "packed",
						PartKey: "a",
						Start:   0,
						End:     5,
						Derivation: content.SegmentDerivation{
							SourceRanges:    []content.SourceRange{{PartKey: "a", Start: 0, End: 5}, {PartKey: "b", Start: 0, End: 3}},
							SourceSeparator: "\n\n",
						},
					},
				},
				Blob: blobA,
				Sources: []content.LocatedSource{
					{Range: content.SourceRange{PartKey: "a", Start: 0, End: 5}, Blob: blobA},
					{Range: content.SourceRange{PartKey: "b", Start: 0, End: 3}, Blob: blobB},
				},
			},
			"alt-sha": {
				Hydrated: content.Hydrated{
					RecordID:   "r2",
					VersionID:  "v2",
					TextSHA256: content.Hash([]byte(partAlt)),
					Segment:    content.Segment{ID: "alt-sha", PartKey: "a", Start: 0, End: len([]rune(partAlt))},
				},
				Blob: blobAlt,
			},
			"corrupt": {
				Hydrated: content.Hydrated{
					RecordID:   "r3",
					VersionID:  "v3",
					TextSHA256: content.Hash([]byte(partA)),
					Segment:    content.Segment{ID: "corrupt", PartKey: "a", Start: 0, End: len([]rune(partA))},
				},
				Blob: blobCorrupt,
			},
		},
		withdrawn: map[string]bool{},
		deniedOrg: map[string]bool{},
	}

	cache := content.NewHydrationBlobCache(1 << 20)
	svc := content.Service{Baseline: repo, Blobs: blobs, BlobCache: cache}
	orgA := corpus.Scope{Organization: "org-a", Actions: []string{"content:read", "search:query"}, Corpora: []string{"*"}}
	orgB := corpus.Scope{Organization: "org-b", Actions: []string{"content:read", "search:query"}, Corpora: []string{"*"}}

	// Cold call: reads both distinct blobs once, runs lookup + recheck.
	got, err := svc.Hydrate(context.Background(), orgA, []content.Candidate{{SegmentID: "packed"}})
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Segment.Text != joined || len(got[0].Segment.SourceExcerpts) != 2 || got[0].Segment.SourceExcerpts[0].Text != "één 🌌" || got[0].Segment.SourceExcerpts[1].Text != "第二段" {
		t.Fatalf("cold packed hydration = %+v", got[0].Segment)
	}
	if blobs.reads.Load() != 2 || repo.lookups.Load() != 1 || repo.rechecks.Load() != 1 {
		t.Fatalf("cold counts: reads=%d lookups=%d rechecks=%d; want 2, 1, 1", blobs.reads.Load(), repo.lookups.Load(), repo.rechecks.Load())
	}

	// Warm repeat: zero blob misses, so canonical lookup still runs while the
	// redundant second RecheckHydration round-trip is skipped.
	got, err = svc.Hydrate(context.Background(), orgA, []content.Candidate{{SegmentID: "packed"}})
	if err != nil || got[0].Segment.Text != joined {
		t.Fatalf("warm packed hydration = %+v, %v", got, err)
	}
	if blobs.reads.Load() != 2 || repo.lookups.Load() != 2 || repo.rechecks.Load() != 1 {
		t.Fatalf("warm counts: reads=%d lookups=%d rechecks=%d; want 2, 2, 1", blobs.reads.Load(), repo.lookups.Load(), repo.rechecks.Load())
	}

	// Cross-organization isolation: org-b with the same blob keys & digests must miss
	// and trigger RecheckHydration because external blob reads occurred.
	got, err = svc.Hydrate(context.Background(), orgB, []content.Candidate{{SegmentID: "packed"}})
	if err != nil || got[0].Segment.Text != joined {
		t.Fatalf("org-b hydration = %+v, %v", got, err)
	}
	if blobs.reads.Load() != 4 || repo.rechecks.Load() != 2 {
		t.Fatalf("org-b counts: reads=%d rechecks=%d; want 4, 2", blobs.reads.Load(), repo.rechecks.Load())
	}

	// SHA-256 isolation: same org and blob key with a different digest must miss
	// and trigger RecheckHydration.
	blobs.mu.Lock()
	blobs.data[blobAlt.Key] = []byte(partAlt)
	blobs.mu.Unlock()
	got, err = svc.Hydrate(context.Background(), orgA, []content.Candidate{{SegmentID: "alt-sha"}})
	if err != nil || got[0].Segment.Text != partAlt {
		t.Fatalf("alt-sha hydration = %+v, %v", got, err)
	}
	if blobs.reads.Load() != 5 || repo.rechecks.Load() != 3 {
		t.Fatalf("different sha256 counts: reads=%d rechecks=%d; want 5, 3", blobs.reads.Load(), repo.rechecks.Load())
	}

	// Mixed batch (1 cached blob + 1 distinct uncached blob) has non-zero misses,
	// so RecheckHydration runs.
	partC := "third uncached paragraph"
	blobC := content.Blob{Key: "shared/part-c", SHA256: content.Hash([]byte(partC)), Size: int64(len(partC))}
	blobs.mu.Lock()
	blobs.data[blobC.Key] = []byte(partC)
	blobs.mu.Unlock()
	repo.mu.Lock()
	repo.located["part-c"] = content.Located{
		Hydrated: content.Hydrated{
			RecordID:   "r4",
			VersionID:  "v4",
			TextSHA256: content.Hash([]byte(partC)),
			Segment:    content.Segment{ID: "part-c", PartKey: "a", Start: 0, End: len([]rune(partC))},
		},
		Blob: blobC,
	}
	repo.mu.Unlock()
	got, err = svc.Hydrate(context.Background(), orgA, []content.Candidate{{SegmentID: "packed"}, {SegmentID: "part-c"}})
	if err != nil || got[0].Segment.Text != joined || got[1].Segment.Text != partC {
		t.Fatalf("mixed hydration = %+v, %v", got, err)
	}
	if blobs.reads.Load() != 6 || repo.rechecks.Load() != 4 {
		t.Fatalf("mixed batch counts: reads=%d rechecks=%d; want 6, 4", blobs.reads.Load(), repo.rechecks.Load())
	}

	// Non-atomic (sharded) lookup must still run RecheckHydration even when BlobCache serves 100% of blobs.
	repo.nonAtomic.Store(true)
	got, err = svc.Hydrate(context.Background(), orgA, []content.Candidate{{SegmentID: "packed"}})
	repo.nonAtomic.Store(false)
	if err != nil || got[0].Segment.Text != joined {
		t.Fatalf("sharded warm hydration = %+v, %v", got, err)
	}
	if blobs.reads.Load() != 6 || repo.rechecks.Load() != 5 {
		t.Fatalf("sharded warm batch counts: reads=%d rechecks=%d; want 6, 5", blobs.reads.Load(), repo.rechecks.Load())
	}

	// Digest mismatch against blob.SHA256 must never populate the cache.
	statsBefore := cache.Stats()
	if _, err = svc.Hydrate(context.Background(), orgA, []content.Candidate{{SegmentID: "corrupt"}}); err != nil {
		t.Fatal(err)
	}
	if cache.Stats().Entries != statsBefore.Entries {
		t.Fatalf("mismatched blob digest entered cache: entries %d -> %d", statsBefore.Entries, cache.Stats().Entries)
	}

	// Withdrawal/Tombstone after warm cache: candidate must vanish immediately.
	repo.mu.Lock()
	repo.withdrawn["packed"] = true
	repo.mu.Unlock()
	got, err = svc.Hydrate(context.Background(), orgA, []content.Candidate{{SegmentID: "packed"}})
	if err != nil || len(got) != 0 {
		t.Fatalf("withdrawn candidate leaked from warm cache: got=%+v err=%v", got, err)
	}

	// ACL denial after warm cache: candidate must vanish immediately.
	repo.mu.Lock()
	repo.withdrawn["packed"] = false
	repo.deniedOrg["org-a"] = true
	repo.mu.Unlock()
	got, err = svc.Hydrate(context.Background(), orgA, []content.Candidate{{SegmentID: "packed"}})
	if err != nil || len(got) != 0 {
		t.Fatalf("unauthorized org leaked from warm cache: got=%+v err=%v", got, err)
	}
}

// Memory cap is strictly enforced via LRU eviction, oversized blobs never evict
// live entries, concurrent hydration is race-free, and Prometheus metrics report
// exact hits, misses, evictions, bytes, cap, and entry count.
func TestHydrationBlobCacheEnforcesMemoryCapLRUAndMetrics(t *testing.T) {
	if disabled := content.NewHydrationBlobCache(0); disabled != nil {
		t.Fatalf("zero budget returned non-nil cache: %v", disabled)
	}

	// Each 100-byte payload + org("org"=3) + key("k1"=2) + sha256(64) + overhead(160) = 329 bytes.
	// A 700-byte cap holds exactly 2 entries (658 <= 700) and evicts on a 3rd.
	const maxBytes int64 = 700
	cache := content.NewHydrationBlobCache(maxBytes)

	makePayload := func(ch byte, n int) string { return strings.Repeat(string(ch), n) }
	texts := map[string]string{
		"k1": makePayload('a', 100),
		"k2": makePayload('b', 100),
		"k3": makePayload('c', 100),
		"k4": makePayload('d', 800), // exceeds maxBytes alone
	}
	blobs := &fixtureBlobStore{data: map[string][]byte{}}
	repo := &fixtureHydrationRepo{located: map[string]content.Located{}, withdrawn: map[string]bool{}, deniedOrg: map[string]bool{}}
	for k, txt := range texts {
		blobs.data[k] = []byte(txt)
		b := content.Blob{Key: k, SHA256: content.Hash([]byte(txt)), Size: int64(len(txt))}
		repo.located[k] = content.Located{
			Hydrated: content.Hydrated{
				RecordID:   "r-" + k,
				VersionID:  "v-" + k,
				TextSHA256: content.Hash([]byte(txt)),
				Segment:    content.Segment{ID: k, PartKey: "body", Start: 0, End: len(txt)},
			},
			Blob: b,
		}
	}
	svc := content.Service{Baseline: repo, Blobs: blobs, BlobCache: cache}
	scope := corpus.Scope{Organization: "org", Actions: []string{"content:read", "search:query"}, Corpora: []string{"*"}}

	hydrateKey := func(k string) {
		t.Helper()
		got, err := svc.Hydrate(context.Background(), scope, []content.Candidate{{SegmentID: k}})
		if err != nil || got[0].Segment.Text != texts[k] {
			t.Fatalf("hydrate %s: got=%+v err=%v", k, got, err)
		}
		if stats := cache.Stats(); stats.Bytes > stats.MaxBytes {
			t.Fatalf("memory cap exceeded after %s: %d > %d", k, stats.Bytes, stats.MaxBytes)
		}
	}

	// Insert k1, k2 (2 misses, 2 entries).
	hydrateKey("k1")
	hydrateKey("k2")
	// Touch k1 so k2 becomes the LRU victim (1 hit).
	hydrateKey("k1")
	if blobs.reads.Load() != 2 {
		t.Fatalf("k1 did not hit cache: reads=%d, want 2", blobs.reads.Load())
	}
	// Oversized k4 misses and must NOT evict k1 or k2.
	hydrateKey("k4")
	if stats := cache.Stats(); stats.Entries != 2 {
		t.Fatalf("oversized blob evicted live entries: entries=%d, want 2", stats.Entries)
	}
	// Insert k3: evicts k2 (LRU), keeps k1 and k3.
	hydrateKey("k3")
	if stats := cache.Stats(); stats.Entries != 2 || stats.Bytes > maxBytes {
		t.Fatalf("after k3: stats=%+v", stats)
	}
	// k1 is still cached (hit); k2 was evicted (miss).
	readsBefore := blobs.reads.Load()
	hydrateKey("k1")
	if blobs.reads.Load() != readsBefore {
		t.Fatalf("k1 should have remained MRU, but missed")
	}
	hydrateKey("k2")
	if blobs.reads.Load() != readsBefore+1 {
		t.Fatalf("k2 should have been evicted as LRU, but hit")
	}

	// Verify Prometheus metrics output.
	var prom strings.Builder
	cache.WriteMetrics(&prom)
	out := prom.String()
	for _, want := range []string{
		`quivr_hydration_blob_cache_lookups_total{result="hit"} 2`,
		`quivr_hydration_blob_cache_lookups_total{result="miss"} 5`,
		`quivr_hydration_blob_cache_evictions_total 2`,
		`quivr_hydration_blob_cache_max_bytes 700`,
		`quivr_hydration_blob_cache_entries 2`,
		`quivr_hydration_blob_cache_bytes 658`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in metrics:\n%s", want, out)
		}
	}

	// Concurrent hydration across goroutines must stay race-free and bounded.
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			keys := []string{"k1", "k2", "k3", "k4"}
			for i := range 32 {
				k := keys[(id+i)%len(keys)]
				got, err := svc.Hydrate(context.Background(), scope, []content.Candidate{{SegmentID: k}})
				if err != nil || got[0].Segment.Text != texts[k] {
					t.Errorf("concurrent hydrate %s failed: %v", k, err)
					return
				}
				if s := cache.Stats(); s.Bytes > maxBytes {
					t.Errorf("concurrent cap exceeded: %d > %d", s.Bytes, maxBytes)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

func BenchmarkHydratePackedSegments(b *testing.B) {
	const numSegments = 50
	const partsPerSegment = 5
	blobs := &fixtureBlobStore{data: map[string][]byte{}}
	repo := &fixtureHydrationRepo{located: map[string]content.Located{}, withdrawn: map[string]bool{}, deniedOrg: map[string]bool{}}
	candidates := make([]content.Candidate, numSegments)
	for s := range numSegments {
		segID := fmt.Sprintf("seg-%d", s)
		candidates[s] = content.Candidate{SegmentID: segID, GenerationID: "gen-1"}
		ranges := make([]content.SourceRange, partsPerSegment)
		sources := make([]content.LocatedSource, partsPerSegment)
		parts := make([]string, partsPerSegment)
		for p := range partsPerSegment {
			partKey := "p-" + strconv.Itoa(p)
			body := fmt.Sprintf("Segment %d paragraph %d: canonical immutable text content for hydration benchmark.", s, p)
			blobKey := fmt.Sprintf("org/sha256/%d-%d", s, p)
			blobs.data[blobKey] = []byte(body)
			blob := content.Blob{Key: blobKey, SHA256: content.Hash([]byte(body)), Size: int64(len(body))}
			r := content.SourceRange{PartKey: partKey, Start: 0, End: len([]rune(body))}
			ranges[p] = r
			sources[p] = content.LocatedSource{Range: r, Blob: blob}
			parts[p] = body
		}
		joined := strings.Join(parts, "\n\n")
		repo.located[segID] = content.Located{
			Hydrated: content.Hydrated{
				RecordID:   "rec-" + strconv.Itoa(s),
				VersionID:  "ver-" + strconv.Itoa(s),
				TextSHA256: content.Hash([]byte(joined)),
				Segment: content.Segment{
					ID:      segID,
					PartKey: ranges[0].PartKey,
					Start:   ranges[0].Start,
					End:     ranges[0].End,
					Derivation: content.SegmentDerivation{
						SourceRanges:    ranges,
						SourceSeparator: "\n\n",
					},
				},
			},
			Blob:    sources[0].Blob,
			Sources: sources,
		}
	}
	scope := corpus.Scope{Organization: "bench-org", Actions: []string{"content:read", "search:query"}, Corpora: []string{"*"}}
	ctx := context.Background()

	b.Run("uncached", func(b *testing.B) {
		svc := content.Service{Baseline: repo, Blobs: blobs}
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			got, err := svc.Hydrate(ctx, scope, candidates)
			if err != nil || len(got) != numSegments {
				b.Fatalf("hydrate failed: %d, %v", len(got), err)
			}
		}
	})

	b.Run("cached_warm", func(b *testing.B) {
		cache := content.NewHydrationBlobCache(content.DefaultHydrationBlobCacheBytes)
		svc := content.Service{Baseline: repo, Blobs: blobs, BlobCache: cache}
		if _, err := svc.Hydrate(ctx, scope, candidates); err != nil {
			b.Fatal(err)
		}
		readsAfterWarm := blobs.reads.Load()
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			got, err := svc.Hydrate(ctx, scope, candidates)
			if err != nil || len(got) != numSegments {
				b.Fatalf("hydrate failed: %d, %v", len(got), err)
			}
		}
		if blobs.reads.Load() != readsAfterWarm {
			b.Fatalf("warm benchmark triggered %d blob reads", blobs.reads.Load()-readsAfterWarm)
		}
	})
}

func TestHydrateCoalescesLegacyMultiPartManifestAndCancelsOnContext(t *testing.T) {
	manifest := content.Manifest{
		Kind: "manifest",
		Parts: []content.Part{
			{Key: "p1", Role: "body", Content: content.Text{Kind: "text", Text: "één 🌌"}},
			{Key: "p2", Role: "body", Content: content.Text{Kind: "text", Text: "second paragraph"}},
			{Key: "p3", Role: "body", Content: content.Text{Kind: "text", Text: "第二段"}},
		},
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	manifestBlob := content.Blob{
		Key:    "org/sha256/manifest-1",
		SHA256: content.Hash(manifestBytes),
		Size:   int64(len(manifestBytes)),
	}
	ranges := []content.SourceRange{
		{PartKey: "p1", Start: 0, End: len([]rune("één 🌌"))},
		{PartKey: "p2", Start: 0, End: len([]rune("second paragraph"))},
		{PartKey: "p3", Start: 0, End: len([]rune("第二段"))},
	}
	wantText := "één 🌌\n\nsecond paragraph\n\n第二段"
	located := func(segID string, blob content.Blob, srcRanges []content.SourceRange) content.Located {
		return content.Located{
			Hydrated: content.Hydrated{
				RecordID:   "rec-1",
				VersionID:  "ver-1",
				TextSHA256: content.Hash([]byte(wantText)),
				Segment: content.Segment{
					ID:      segID,
					PartKey: "p1",
					Start:   0,
					End:     len([]rune("één 🌌")),
					Derivation: content.SegmentDerivation{
						SourceRanges:    srcRanges,
						SourceSeparator: "\n\n",
					},
				},
			},
			ManifestBlob: blob,
		}
	}

	blobs := &fixtureBlobStore{data: map[string][]byte{manifestBlob.Key: manifestBytes}}
	repo := &fixtureHydrationRepo{
		located: map[string]content.Located{
			"seg-1": located("seg-1", manifestBlob, ranges),
			"seg-2": located("seg-2", manifestBlob, ranges),
		},
		withdrawn: map[string]bool{},
		deniedOrg: map[string]bool{},
	}
	scope := corpus.Scope{Organization: "org", Actions: []string{"content:read", "search:query"}, Corpora: []string{"*"}}
	svc := content.Service{Baseline: repo, Blobs: blobs, BlobCache: content.NewHydrationBlobCache(1 << 20)}

	got, err := svc.Hydrate(context.Background(), scope, []content.Candidate{
		{SegmentID: "seg-1", GenerationID: "g1"},
		{SegmentID: "seg-2", GenerationID: "g1"},
	})
	if err != nil || len(got) != 2 {
		t.Fatalf("manifest hydrate = %+v, %v", got, err)
	}
	if got[0].Segment.Text != wantText || len(got[0].Segment.SourceExcerpts) != 3 || got[0].Segment.SourceExcerpts[2].Text != "第二段" {
		t.Fatalf("hydrated segment = %+v; want %q with 3 source excerpts", got[0].Segment, wantText)
	}
	if blobs.reads.Load() != 1 {
		t.Fatalf("cold manifest hydration made %d blob reads across 2 segments, want 1", blobs.reads.Load())
	}
	if _, err := svc.Hydrate(context.Background(), scope, []content.Candidate{{SegmentID: "seg-1", GenerationID: "g1"}}); err != nil {
		t.Fatal(err)
	}
	if blobs.reads.Load() != 1 {
		t.Fatalf("warm manifest hydration made %d blob reads, want 1 (cached)", blobs.reads.Load())
	}

	for _, tc := range []struct {
		name   string
		raw    []byte
		range_ []content.SourceRange
	}{
		{name: "invalid json", raw: []byte("{not-json"), range_: ranges},
		{name: "missing part", raw: manifestBytes, range_: append(append([]content.SourceRange{}, ranges...), content.SourceRange{PartKey: "missing", Start: 0, End: 1})},
		{name: "out of bounds", raw: manifestBytes, range_: []content.SourceRange{{PartKey: "p1", Start: 0, End: 999}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			badBlob := content.Blob{Key: "org/sha256/" + tc.name, SHA256: content.Hash(tc.raw), Size: int64(len(tc.raw))}
			badBlobs := &fixtureBlobStore{data: map[string][]byte{badBlob.Key: tc.raw}}
			badRepo := &fixtureHydrationRepo{
				located:   map[string]content.Located{"seg-bad": located("seg-bad", badBlob, tc.range_)},
				withdrawn: map[string]bool{},
				deniedOrg: map[string]bool{},
			}
			badSvc := content.Service{Baseline: badRepo, Blobs: badBlobs}
			if _, err := badSvc.Hydrate(context.Background(), scope, []content.Candidate{{SegmentID: "seg-bad", GenerationID: "g1"}}); !errors.Is(err, content.ErrArtifactCorrupt) {
				t.Fatalf("%s: err = %v; want ErrArtifactCorrupt", tc.name, err)
			}
		})
	}

	t.Run("canceled context stops launching reads", func(t *testing.T) {
		// One more wave than blobReadParallelism (128) slots.
		const totalBlobs, parallelism = 130, 128
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var started atomic.Int64
		allSlotsFilled := make(chan struct{})
		blockingBlobs := blockingBlobReader{
			read: func(rctx context.Context, _ content.Blob) ([]byte, error) {
				if started.Add(1) == parallelism {
					close(allSlotsFilled)
				}
				<-rctx.Done()
				return nil, rctx.Err()
			},
		}
		manyRepo := &fixtureHydrationRepo{
			located:   make(map[string]content.Located, totalBlobs),
			withdrawn: map[string]bool{},
			deniedOrg: map[string]bool{},
		}
		candidates := make([]content.Candidate, totalBlobs)
		for i := range totalBlobs {
			segID := fmt.Sprintf("seg-cancel-%d", i)
			candidates[i] = content.Candidate{SegmentID: segID, GenerationID: "g1"}
			b := content.Blob{Key: fmt.Sprintf("org/sha256/cancel-%d", i), SHA256: fmt.Sprintf("sha-%d", i), Size: 4}
			manyRepo.located[segID] = content.Located{
				Hydrated: content.Hydrated{
					RecordID:   fmt.Sprintf("rec-%d", i),
					VersionID:  fmt.Sprintf("ver-%d", i),
					TextSHA256: content.Hash([]byte("text")),
					Segment:    content.Segment{ID: segID, PartKey: "p1", Start: 0, End: 4},
				},
				Blob: b,
			}
		}

		go func() {
			<-allSlotsFilled
			cancel()
		}()
		cancelSvc := content.Service{Baseline: manyRepo, Blobs: blockingBlobs}
		if _, err := cancelSvc.Hydrate(ctx, scope, candidates); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled hydrate err = %v; want context.Canceled", err)
		}
		if got := started.Load(); got != parallelism {
			t.Fatalf("canceled hydrate launched %d/%d blob reads, want %d (queued reads stopped)", got, totalBlobs, parallelism)
		}
	})
}

type blockingBlobReader struct {
	content.Blobs
	read func(context.Context, content.Blob) ([]byte, error)
}

func (b blockingBlobReader) Read(ctx context.Context, blob content.Blob) ([]byte, error) {
	return b.read(ctx, blob)
}

// One failing blob read fails its batch at once: the batch's other reads are
// cancelled instead of awaited, and none is left running after Hydrate
// returns, with or without a blob cache. A panicking reader fails the batch
// the same way instead of crashing the process, and its log never quotes the
// panic value, which may hold canonical text.
func TestHydrateFailFast(t *testing.T) {
	const blobCount, slow = 20, 300 * time.Millisecond
	const secret = "canonical text the panic quotes"
	errStore := errors.New("blob store unavailable")
	scope := corpus.Scope{Organization: "org", Actions: []string{"content:read", "search:query"}, Corpora: []string{"*"}}
	repo := &fixtureHydrationRepo{located: map[string]content.Located{}, withdrawn: map[string]bool{}, deniedOrg: map[string]bool{}}
	candidates := make([]content.Candidate, blobCount)
	for i := range blobCount {
		id := fmt.Sprintf("seg-%d", i)
		candidates[i] = content.Candidate{SegmentID: id, GenerationID: "g1"}
		repo.located[id] = content.Located{
			Hydrated: content.Hydrated{RecordID: "r", VersionID: "v", TextSHA256: content.Hash([]byte("text")), Segment: content.Segment{ID: id, PartKey: "body", End: 4}},
			Blob:     content.Blob{Key: fmt.Sprintf("org/sha256/%d", i), SHA256: content.Hash([]byte("text")), Size: 4},
		}
	}
	var logs bytes.Buffer
	defaultLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(defaultLogger) })
	for _, panics := range []bool{false, true} {
		for _, cached := range []bool{false, true} {
			t.Run(fmt.Sprintf("panics=%t/cached=%t", panics, cached), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					logs.Reset()
					var running atomic.Int64
					reader := blockingBlobReader{read: func(ctx context.Context, b content.Blob) ([]byte, error) {
						if b.Key == "org/sha256/0" {
							if panics {
								panic(errors.New(secret))
							}
							return nil, errStore
						}
						running.Add(1)
						defer running.Add(-1)
						select {
						case <-time.After(slow):
							return []byte("text"), nil
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					}}
					svc := content.Service{Baseline: repo, Blobs: reader}
					if cached {
						svc.BlobCache = content.NewHydrationBlobCache(1 << 20)
					}
					start := time.Now()
					_, err := svc.Hydrate(context.Background(), scope, candidates)
					elapsed := time.Since(start)
					synctest.Wait()
					failed := errors.Is(err, errStore)
					if panics {
						failed = err != nil && !errors.Is(err, context.Canceled)
					}
					if !failed || elapsed > 30*time.Millisecond {
						t.Fatalf("1 failing of %d blobs: err %v after %v; want its failure within 30ms", blobCount, err, elapsed)
					}
					if n := running.Load(); n != 0 {
						t.Fatalf("%d blob reads still running after Hydrate returned", n)
					}
					if panics && (!strings.Contains(logs.String(), "panic_type=*errors.errorString") || strings.Contains(logs.String(), secret)) {
						t.Fatalf("panic log must name the panic type and never quote its value:\n%s", logs.String())
					}
				})
			})
		}
	}
}

// Excerpts cut through the rune index equal string([]rune(part)[start:end])
// at every index stride boundary, for unpacked and packed Parts, warm or
// cold, and for a blob that is not valid text as a whole. Ranges past their
// Part and Parts cut inside a code point are refused as corrupt even when the
// recorded digest matches the text a cut ignoring those bounds would return.
func TestHydrateCutsCodePointsLikeRuneSlices(t *testing.T) {
	var b strings.Builder
	for i := 0; b.Len() < 4000; i++ {
		b.WriteString([]string{"a", "é", "第", "🌌", "word "}[i%5])
	}
	long := b.String()
	partA, partB := long, "第二段 naïve 🌌 tail"
	packed := partA + "\n" + partB
	broken := partA + "\x00" + partB // not valid text as a whole
	pack := func(offset, length int) content.PackRange {
		o, l := int64(offset), int64(length)
		return content.PackRange{Offset: &o, Length: &l}
	}
	whole := content.PackRange{}
	type cut struct {
		blob       string
		pack       content.PackRange
		part       string
		start, end int
		corrupt    bool
		// unchecked is the text of a corrupt cut that ignores the Part's
		// bounds; its digest is recorded so only the bounds can refuse it.
		unchecked string
	}
	runes := len([]rune(long))
	var cuts []cut
	for _, blob := range []string{long, packed, broken} {
		p := whole
		if blob != long {
			p = pack(0, len(partA))
		}
		for _, r := range [][2]int{{0, 0}, {0, 1}, {0, 127}, {1, 128}, {127, 129}, {128, 256}, {255, 513}, {130, 140}, {runes - 3, runes}, {0, runes}} {
			cuts = append(cuts, cut{blob: blob, pack: p, part: partA, start: r[0], end: r[1]})
		}
		cuts = append(cuts, cut{blob: blob, pack: p, part: partA, start: runes - 1, end: runes + 1, corrupt: true})
	}
	for _, blob := range []string{packed, broken} {
		p := pack(len(partA)+1, len(partB))
		n := len([]rune(partB))
		cuts = append(cuts,
			cut{blob: blob, pack: p, part: partB, start: 0, end: n},
			cut{blob: blob, pack: p, part: partB, start: 2, end: 9},
			cut{blob: blob, pack: p, part: partB, start: 0, end: n + 1, corrupt: true},
		)
	}
	inside := strings.Index(packed, "é") + 1
	cuts = append(cuts, cut{blob: packed, pack: pack(inside, 4), part: packed[inside : inside+4], start: 0, end: 1, corrupt: true, unchecked: "第"})
	for i, c := range cuts {
		if c.corrupt && c.unchecked == "" {
			offset := 0
			if c.pack.Offset != nil {
				offset = int(*c.pack.Offset)
			}
			beyond := []rune(c.blob[offset:])
			cuts[i].unchecked = string(beyond[min(c.start, len(beyond)):min(c.end, len(beyond))])
		}
	}

	scope := corpus.Scope{Organization: "org", Actions: []string{"content:read", "search:query"}, Corpora: []string{"*"}}
	for _, cached := range []bool{false, true} {
		for i, c := range cuts {
			blob := content.Blob{Key: fmt.Sprintf("org/sha256/%d", i), SHA256: content.Hash([]byte(c.blob)), Size: int64(len(c.blob))}
			want := c.unchecked
			if !c.corrupt {
				want = string([]rune(c.part)[c.start:c.end])
			}
			repo := &fixtureHydrationRepo{located: map[string]content.Located{"s": {
				Hydrated: content.Hydrated{RecordID: "r", VersionID: "v", TextSHA256: content.Hash([]byte(want)), Segment: content.Segment{ID: "s", PartKey: "body", Start: c.start, End: c.end}},
				Blob:     blob,
				Pack:     c.pack,
			}}, withdrawn: map[string]bool{}, deniedOrg: map[string]bool{}}
			svc := content.Service{Baseline: repo, Blobs: &fixtureBlobStore{data: map[string][]byte{blob.Key: []byte(c.blob)}}}
			if cached {
				svc.BlobCache = content.NewHydrationBlobCache(1 << 20)
			}
			for pass := range 2 { // a cached second pass cuts through the resident entry's index
				got, err := svc.Hydrate(context.Background(), scope, []content.Candidate{{SegmentID: "s"}})
				if c.corrupt {
					if !errors.Is(err, content.ErrArtifactCorrupt) {
						t.Fatalf("cached=%t pass %d cut %d [%d,%d): err %v; want ErrArtifactCorrupt", cached, pass, i, c.start, c.end, err)
					}
					continue
				}
				if err != nil || got[0].Segment.Text != want {
					t.Fatalf("cached=%t pass %d cut %d [%d,%d): got %q, %v; want %q", cached, pass, i, c.start, c.end, got[0].Segment.Text, err, want)
				}
			}
		}
	}
}

// A resident blob's rune index counts against the cache budget: when two
// non-ASCII blobs fit the budget only without their indexes, indexing them
// evicts one rather than exceeding the budget.
func TestHydrationBlobCacheChargesRuneIndex(t *testing.T) {
	text := strings.Repeat("é", 4096)
	scope := corpus.Scope{Organization: "org", Actions: []string{"content:read", "search:query"}, Corpora: []string{"*"}}
	blobs := &fixtureBlobStore{data: map[string][]byte{}}
	repo := &fixtureHydrationRepo{located: map[string]content.Located{}, withdrawn: map[string]bool{}, deniedOrg: map[string]bool{}}
	for _, k := range []string{"k1", "k2"} {
		body := k + text
		blobs.data[k] = []byte(body)
		repo.located[k] = content.Located{
			Hydrated: content.Hydrated{RecordID: "r", VersionID: "v", TextSHA256: content.Hash([]byte("k")), Segment: content.Segment{ID: k, PartKey: "body", End: 1}},
			Blob:     content.Blob{Key: k, SHA256: content.Hash([]byte(body)), Size: int64(len(body))},
		}
	}
	// Each entry without its index: text + org + key + sha256 + overhead,
	// as TestHydrationBlobCacheEnforcesMemoryCapLRUAndMetrics pins it.
	entry := int64(len("k1"+text)+len("org")+len("k1")+64) + 160
	cache := content.NewHydrationBlobCache(2*entry + 32)
	svc := content.Service{Baseline: repo, Blobs: blobs, BlobCache: cache}
	for _, k := range []string{"k1", "k2"} {
		if got, err := svc.Hydrate(context.Background(), scope, []content.Candidate{{SegmentID: k}}); err != nil || got[0].Segment.Text != "k" {
			t.Fatalf("hydrate %s = %+v, %v", k, got, err)
		}
	}
	if stats := cache.Stats(); stats.Entries != 1 || stats.Bytes <= entry || stats.Bytes > stats.MaxBytes {
		t.Fatalf("after indexing two blobs that fit only unindexed: %+v; want 1 entry charged for its index (> %d bytes) within budget", stats, entry)
	}
}

// leadRepo is a fixtureHydrationRepo that resolves leads inline, as a
// content.LeadHydrator: leads[segment] is the lead segment of its
// segmentation, shared by every candidate of it that asks for its lead.
type leadRepo struct {
	*fixtureHydrationRepo
	leads  map[string]string
	inline bool
}

func (r *leadRepo) HydratesLeads() bool { return r.inline }

func (r *leadRepo) Hydrate(ctx context.Context, scope corpus.Scope, cs []content.Candidate) (map[int]content.Located, error) {
	out, err := r.fixtureHydrationRepo.Hydrate(ctx, scope, cs)
	if err != nil {
		return nil, err
	}
	shared := map[string]*content.Located{}
	for i, c := range cs {
		l, ok := out[i]
		lead := r.leads[c.SegmentID]
		if !ok || !c.IncludeLead || lead == "" || l.Segment.Derivation.Ordinal == 0 {
			continue
		}
		if shared[lead] == nil {
			located := r.located[lead]
			shared[lead] = &located
		}
		l.Lead = shared[lead]
		out[i] = l
	}
	return out, nil
}

// Inline leads are cut with their candidates in one excerpt pass, from the
// same cached blob when they share it, and share their candidates' fences: a
// warm atomic batch needs no recheck, a lead read from canonical storage
// forces one, and a lead that fails verification fails the batch.
func TestInlineLeadsShareTheExcerptPassAndFences(t *testing.T) {
	ctx := context.Background()
	scope := corpus.Scope{Organization: "org", Actions: []string{"content:read", "search:query"}, Corpora: []string{"*"}}
	article := "Lead paragraph opens. Second paragraph. Third paragraph ends."
	other := "Another lead. Its later passage."
	articleBlob := content.Blob{Key: "article", SHA256: content.Hash([]byte(article)), Size: int64(len(article))}
	otherBlob := content.Blob{Key: "other", SHA256: content.Hash([]byte(other)), Size: int64(len(other))}
	blobs := &fixtureBlobStore{data: map[string][]byte{articleBlob.Key: []byte(article), otherBlob.Key: []byte(other)}}
	located := func(id, text string, start, ordinal int, blob content.Blob) content.Located {
		end := start + len([]rune(text))
		return content.Located{Hydrated: content.Hydrated{RecordID: "r-" + blob.Key, VersionID: "v-" + blob.Key, SegmentationID: "seg-" + blob.Key, TextSHA256: content.Hash([]byte(text)),
			Segment: content.Segment{ID: id, PartKey: "body", Start: start, End: end, Derivation: content.SegmentDerivation{Ordinal: ordinal}}}, Blob: blob}
	}
	repo := &fixtureHydrationRepo{withdrawn: map[string]bool{}, deniedOrg: map[string]bool{}, located: map[string]content.Located{
		"lead":       located("lead", "Lead paragraph opens.", 0, 0, articleBlob),
		"second":     located("second", "Second paragraph.", 22, 1, articleBlob),
		"third":      located("third", "Third paragraph ends.", 40, 2, articleBlob),
		"other-lead": located("other-lead", "Another lead.", 0, 0, otherBlob),
		"other-deep": located("other-deep", "Its later passage.", 14, 1, otherBlob),
		"self":       located("self", "Second paragraph.", 22, 3, articleBlob),
		// A later Part of a multi-Part Record, its lead in the first Part's blob.
		"part-two": located("part-two", "Its later passage.", 14, 4, otherBlob),
	}}
	leads := &leadRepo{fixtureHydrationRepo: repo, inline: true, leads: map[string]string{
		"lead": "lead", "second": "lead", "third": "lead", "other-deep": "other-lead", "self": "self", "part-two": "lead",
	}}
	cs := []content.Candidate{
		{SegmentID: "second", IncludeLead: true},
		{SegmentID: "third", IncludeLead: true},
		{SegmentID: "lead", IncludeLead: true},
		{SegmentID: "other-deep", IncludeLead: true},
		{SegmentID: "self", IncludeLead: true},
		{SegmentID: "third"},
	}
	want := map[int]*content.Lead{
		0: {SegmentID: "lead", Text: "Lead paragraph opens."},
		1: {SegmentID: "lead", Text: "Lead paragraph opens."},
		3: {SegmentID: "other-lead", Text: "Another lead."},
		4: {},
	}
	check := func(name string, got map[int]content.Hydrated) {
		t.Helper()
		if len(got) != len(cs) {
			t.Fatalf("%s: hydrated %d of %d", name, len(got), len(cs))
		}
		for i, c := range cs {
			if got[i].Segment.ID != c.SegmentID || got[i].Segment.Text != repoText(repo, article, other, c.SegmentID) {
				t.Fatalf("%s: candidate %d = %+v", name, i, got[i].Segment)
			}
			if w := want[i]; (w == nil) != (got[i].Lead == nil) || w != nil && *w != *got[i].Lead {
				t.Fatalf("%s: candidate %d lead = %+v, want %+v", name, i, got[i].Lead, w)
			}
		}
	}
	svc := content.Service{Baseline: leads, Blobs: blobs, BlobCache: content.NewHydrationBlobCache(1 << 20)}
	if !svc.Hydrator().HydratesLeads() {
		t.Fatal("a LeadHydrator's Service must report inline leads")
	}
	got, err := svc.Hydrate(ctx, scope, cs)
	if err != nil {
		t.Fatal(err)
	}
	check("cold", got)
	if reads, rechecks := blobs.reads.Load(), repo.rechecks.Load(); reads != 2 || rechecks != 1 {
		t.Fatalf("cold: %d blob reads, %d rechecks; want one read per distinct blob, leads included, and one recheck", reads, rechecks)
	}
	got, err = svc.Hydrate(ctx, scope, cs)
	if err != nil {
		t.Fatal(err)
	}
	check("warm", got)
	if reads, rechecks := blobs.reads.Load(), repo.rechecks.Load(); reads != 2 || rechecks != 1 {
		t.Fatalf("warm: %d blob reads, %d rechecks; want no read and no recheck", reads, rechecks)
	}

	// Only a lead's blob is cold: its read still forces the recheck, which
	// drops a candidate withdrawn meanwhile, lead and all.
	cold := content.Service{Baseline: leads, Blobs: blobs, BlobCache: content.NewHydrationBlobCache(1 << 20)}
	if _, err = cold.Hydrate(ctx, scope, []content.Candidate{{SegmentID: "part-two"}}); err != nil {
		t.Fatal(err)
	}
	reads, rechecks := blobs.reads.Load(), repo.rechecks.Load()
	cold.Blobs = withdrawOnArticleRead{fixtureBlobStore: blobs, repo: repo, segment: "part-two"}
	got, err = cold.Hydrate(ctx, scope, []content.Candidate{{SegmentID: "part-two", IncludeLead: true}})
	if err != nil {
		t.Fatal(err)
	}
	if blobs.reads.Load() != reads+1 || repo.rechecks.Load() != rechecks+1 || len(got) != 0 {
		t.Fatalf("lead-only miss: %d reads, %d rechecks, %+v; want the lead's blob read, one recheck and the withdrawn candidate dropped", blobs.reads.Load()-reads, repo.rechecks.Load()-rechecks, got)
	}

	// A repository that does not inline leads never yields one.
	plain := content.Service{Baseline: &leadRepo{fixtureHydrationRepo: repo, leads: leads.leads}, Blobs: blobs, BlobCache: content.NewHydrationBlobCache(1 << 20)}
	if plain.Hydrator().HydratesLeads() {
		t.Fatal("a repository without inline leads must not report them")
	}
	if got, err = plain.Hydrate(ctx, scope, cs); err != nil {
		t.Fatal(err)
	}
	for i, h := range got {
		if h.Lead != nil {
			t.Fatalf("candidate %d has an inline lead from a repository that does not inline them", i)
		}
	}

	// A lead that fails verification fails its batch like a candidate would.
	repo.mu.Lock()
	corrupt := repo.located["lead"]
	corrupt.TextSHA256 = content.Hash([]byte("tampered"))
	repo.located["lead"] = corrupt
	repo.mu.Unlock()
	if _, err = svc.Hydrate(ctx, scope, []content.Candidate{{SegmentID: "second", IncludeLead: true}}); !errors.Is(err, content.ErrArtifactCorrupt) {
		t.Fatalf("corrupt lead: %v; want ErrArtifactCorrupt", err)
	}
}

// repoText is the canonical text of a fixture segment of TestInlineLeadsShareTheExcerptPassAndFences.
func repoText(repo *fixtureHydrationRepo, article, other, id string) string {
	l := repo.located[id]
	text := article
	if l.Blob.Key == "other" {
		text = other
	}
	return string([]rune(text)[l.Segment.Start:l.Segment.End])
}

// withdrawOnArticleRead withdraws segment while the article blob is read.
type withdrawOnArticleRead struct {
	*fixtureBlobStore
	repo    *fixtureHydrationRepo
	segment string
}

func (b withdrawOnArticleRead) Read(ctx context.Context, blob content.Blob) ([]byte, error) {
	if blob.Key == "article" {
		b.repo.mu.Lock()
		b.repo.withdrawn[b.segment] = true
		b.repo.mu.Unlock()
	}
	return b.fixtureBlobStore.Read(ctx, blob)
}

// shardedLookup is a content.StreamingHydrator whose lookup completes in
// parts: part k holds the candidates at indexes k, k+parts, … and is reported
// once proceed(k) returns; the lookup returns once proceed(parts) does. Every candidate is located in its own blob,
// "blob-<segment>", holding the text "text".
type shardedLookup struct {
	content.BaselineRepository
	parts   int
	proceed func(ctx context.Context, part int) error
	// checks counts post-read rechecks.
	checks atomic.Int64
}

func (l *shardedLookup) located(cs []content.Candidate, part int) map[int]content.Located {
	out := map[int]content.Located{}
	for i := part; i < len(cs); i += l.parts {
		text := "text"
		out[i] = content.Located{
			Hydrated: content.Hydrated{RecordID: "rec-" + cs[i].SegmentID, TextSHA256: content.Hash([]byte(text)), Segment: content.Segment{ID: cs[i].SegmentID, PartKey: "body", End: len(text)}},
			Blob:     content.Blob{Key: "blob-" + cs[i].SegmentID, SHA256: content.Hash([]byte(text)), Size: int64(len(text))},
		}
	}
	return out
}

func (l *shardedLookup) HydrateStreaming(ctx context.Context, _ corpus.Scope, cs []content.Candidate, ready func(map[int]content.Located)) (map[int]content.Located, error) {
	out := map[int]content.Located{}
	for part := range l.parts {
		if err := l.proceed(ctx, part); err != nil {
			return nil, err
		}
		located := l.located(cs, part)
		if ready != nil {
			ready(located)
		}
		maps.Copy(out, located)
	}
	if err := l.proceed(ctx, l.parts); err != nil {
		return nil, err
	}
	return out, nil
}

func (l *shardedLookup) Hydrate(ctx context.Context, scope corpus.Scope, cs []content.Candidate) (map[int]content.Located, error) {
	return l.HydrateStreaming(ctx, scope, cs, nil)
}

func (l *shardedLookup) HydrateIsAtomic(context.Context, int) bool { return true }

func (l *shardedLookup) RecheckHydration(_ context.Context, _ corpus.Scope, cs []content.Candidate) (map[int]bool, error) {
	l.checks.Add(1)
	out := map[int]bool{}
	for i := range cs {
		out[i] = true
	}
	return out, nil
}

// lookupOnly is a shardedLookup that is no StreamingHydrator, so its blobs
// are read after its lookup.
type lookupOnly struct {
	content.BaselineRepository
	l *shardedLookup
}

func (o lookupOnly) Hydrate(ctx context.Context, scope corpus.Scope, cs []content.Candidate) (map[int]content.Located, error) {
	return o.l.Hydrate(ctx, scope, cs)
}

func (o lookupOnly) HydrateIsAtomic(ctx context.Context, n int) bool {
	return o.l.HydrateIsAtomic(ctx, n)
}

func (o lookupOnly) RecheckHydration(ctx context.Context, scope corpus.Scope, cs []content.Candidate) (map[int]bool, error) {
	return o.l.RecheckHydration(ctx, scope, cs)
}

type streamedBlobs struct {
	content.Blobs
	read func(ctx context.Context, b content.Blob) ([]byte, error)
}

func (b streamedBlobs) Read(ctx context.Context, blob content.Blob) ([]byte, error) {
	return b.read(ctx, blob)
}

type streamingLeadLookup struct{ *streamingLocatedLookup }

func (streamingLeadLookup) HydratesLeads() bool { return true }

type stalledRanges struct{ streamedBlobs }

func (stalledRanges) ReadRange(ctx context.Context, _ string, _, _ int64) (io.ReadCloser, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// A StreamingHydrator's completed part has its blobs read while the lookup's
// later parts are still running. Reads prefetched into BlobCache still count
// as canonical reads, so the batch is rechecked; a warm batch is not.
func TestHydrationReadsBlobsOfCompletedPartsDuringTheLookup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		scope := corpus.Scope{Organization: "org", Actions: []string{"content:read", "search:query"}, Corpora: []string{"*"}}
		cs := []content.Candidate{{SegmentID: "a"}, {SegmentID: "b"}, {SegmentID: "c"}, {SegmentID: "d"}}
		var reads atomic.Int64
		read := make(chan string, len(cs))
		lookup := &shardedLookup{parts: 2}
		// On the cold run, the second part completes only once the first
		// part's blobs are read, so they must be read during the lookup, and
		// the lookup returns only once every prefetched blob is in BlobCache,
		// so the excerpt pass itself misses none.
		var warmed atomic.Bool
		lookup.proceed = func(ctx context.Context, part int) error {
			switch {
			case part == 0 || warmed.Load():
			case part == lookup.parts:
				synctest.Wait()
			default:
				for range 2 {
					select {
					case key := <-read:
						if key != "blob-a" && key != "blob-c" {
							return fmt.Errorf("read %s of a part still looked up", key)
						}
					case <-ctx.Done():
						return ctx.Err()
					}
				}
			}
			return nil
		}
		cache := content.NewHydrationBlobCache(1 << 20)
		svc := content.Service{Baseline: lookup, BlobCache: cache, Blobs: streamedBlobs{read: func(_ context.Context, b content.Blob) ([]byte, error) {
			reads.Add(1)
			read <- b.Key
			return []byte("text"), nil
		}}}
		got, err := svc.Hydrate(context.Background(), scope, cs)
		if err != nil {
			t.Fatal(err)
		}
		for i, c := range cs {
			if got[i].Segment.ID != c.SegmentID || got[i].Segment.Text != "text" {
				t.Fatalf("candidate %d = %+v", i, got[i])
			}
		}
		if reads.Load() != 4 || cache.Stats().Entries != 4 || lookup.checks.Load() != 1 {
			t.Fatalf("cold: %d reads, %d cached, %d rechecks; want every blob read and cached once, and one recheck after the prefetched reads", reads.Load(), cache.Stats().Entries, lookup.checks.Load())
		}
		warmed.Store(true)
		warm, err := svc.Hydrate(context.Background(), scope, cs)
		if err != nil || len(warm) != len(cs) || reads.Load() != 4 || lookup.checks.Load() != 1 {
			t.Fatalf("warm: %d hits, %d reads, %d rechecks, %v; want every hit from BlobCache and no recheck", len(warm), reads.Load(), lookup.checks.Load(), err)
		}
	})
}

// A prefetched read that fails cancels the lookup still running and fails
// the hydration with its own error; a lookup that fails after reads started
// fails it with the lookup's error. Either way every read and the lookup have
// returned when Hydrate does.
func TestHydrationFailsWithTheFirstPrefetchOrLookupError(t *testing.T) {
	scope := corpus.Scope{Organization: "org", Actions: []string{"content:read", "search:query"}, Corpora: []string{"*"}}
	cs := []content.Candidate{{SegmentID: "a"}, {SegmentID: "b"}, {SegmentID: "c"}}
	errBlob, errLookup := errors.New("blob unavailable"), errors.New("lookup failed")
	t.Run("a failed lead cancels a page of stalled range reads", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// More distinct ranges than can be read concurrently. The lead
			// was prefetched during lookup and fails once the slots are full.
			_, repo, _, _, _ := packedRangeFixture(t, strings.Repeat("x", 128<<10), 0, 4)
			page := make([]content.Candidate, 150)
			rows := make(map[int]content.Located, len(page))
			for i := range page {
				row := repo.located["s"]
				row.Segment.ID = strconv.Itoa(i)
				row.Blob.Key += "/" + row.Segment.ID
				if i == 0 {
					row.Segment.Derivation.Ordinal = 1
					row.Lead = &content.Located{
						Hydrated: content.Hydrated{Segment: content.Segment{ID: "lead", End: 4}, TextSHA256: content.Hash([]byte("lead"))},
						Blob:     content.Blob{Key: "lead", Size: 4, SHA256: content.Hash([]byte("lead"))},
					}
				}
				page[i] = content.Candidate{SegmentID: row.Segment.ID, IncludeLead: true}
				rows[i] = row
			}
			failLead := make(chan struct{})
			h := content.Hydrator{
				Baseline: streamingLeadLookup{&streamingLocatedLookup{parts: []map[int]content.Located{rows}}},
				Blobs: stalledRanges{streamedBlobs{read: func(_ context.Context, b content.Blob) ([]byte, error) {
					if b.Key != "lead" {
						return nil, fmt.Errorf("unexpected full read of %q", b.Key)
					}
					<-failLead
					return nil, errBlob
				}}},
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			result := make(chan error, 1)
			go func() { _, err := h.Hydrate(ctx, scope, page); result <- err }()
			synctest.Wait()
			close(failLead)
			synctest.Wait()
			select {
			case err := <-result:
				if !errors.Is(err, errBlob) {
					t.Fatalf("got %v, want the lead read failure", err)
				}
			default:
				t.Fatal("hydration is still waiting on range reads after the lead failed")
			}
		})
	})
	for _, tc := range []struct {
		name string
		want error
		// lookupFails fails the lookup's second part once a read started;
		// otherwise it waits for cancellation.
		lookupFails bool
	}{{name: "prefetch fails", want: errBlob}, {name: "lookup fails", want: errLookup, lookupFails: true}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started := make(chan struct{})
				var once sync.Once
				var cancelled atomic.Bool
				lookup := &shardedLookup{parts: 3, proceed: func(ctx context.Context, part int) error {
					if part == 0 {
						return nil
					}
					<-started
					if tc.lookupFails {
						return errLookup
					}
					<-ctx.Done()
					cancelled.Store(true)
					return ctx.Err()
				}}
				svc := content.Service{Baseline: lookup, Blobs: streamedBlobs{read: func(ctx context.Context, b content.Blob) ([]byte, error) {
					once.Do(func() { close(started) })
					if tc.lookupFails {
						<-ctx.Done()
						return nil, ctx.Err()
					}
					return nil, errBlob
				}}}
				if _, err := svc.Hydrate(context.Background(), scope, cs); !errors.Is(err, tc.want) {
					t.Fatalf("err = %v, want %v", err, tc.want)
				}
				if !tc.lookupFails && !cancelled.Load() {
					t.Fatal("the failed read did not cancel the lookup")
				}
				if lookup.checks.Load() != 0 {
					t.Fatal("a failed hydration was rechecked")
				}
			})
		})
	}
}

// BenchmarkColdHydrationOverlap measures a cold search page whose lookup
// completes in twelve parts a millisecond apart, reading 24 blobs per part
// with 3ms of storage latency each: streaming starts each part's reads as it
// completes; after_lookup reads all 288 blobs in waves after the last part.
func BenchmarkColdHydrationOverlap(b *testing.B) {
	scope := corpus.Scope{Organization: "org", Actions: []string{"content:read", "search:query"}, Corpora: []string{"*"}}
	const parts, perPart = 12, 24
	cs := make([]content.Candidate, parts*perPart)
	for i := range cs {
		cs[i] = content.Candidate{SegmentID: strconv.Itoa(i)}
	}
	lookup := &shardedLookup{parts: parts, proceed: func(_ context.Context, part int) error {
		if part < parts {
			time.Sleep(time.Millisecond)
		}
		return nil
	}}
	blobs := streamedBlobs{read: func(context.Context, content.Blob) ([]byte, error) {
		time.Sleep(3 * time.Millisecond)
		return []byte("text"), nil
	}}
	for _, mode := range []struct {
		name     string
		baseline content.BaselineRepository
	}{{"streaming", lookup}, {"after_lookup", lookupOnly{l: lookup}}} {
		b.Run(mode.name, func(b *testing.B) {
			svc := content.Service{Baseline: mode.baseline, Blobs: blobs}
			for b.Loop() {
				if got, err := svc.Hydrate(context.Background(), scope, cs); err != nil || len(got) != len(cs) {
					b.Fatalf("hydrated %d of %d: %v", len(got), len(cs), err)
				}
			}
		})
	}
}

// packedRangeFixture locates one packed Part of a large shared blob whose
// excerpt occupies a small byte window, so hydration can read only that window.
func packedRangeFixture(t *testing.T, body string, startRune, endRune int) (*rangeFixtureBlobStore, *fixtureHydrationRepo, content.Blob, content.PackRange, string) {
	t.Helper()
	runes := []rune(body)
	offset := int64(len(string(runes[:startRune])))
	length := int64(len(string(runes[startRune:endRune])))
	pack := content.PackRange{Offset: &offset, Length: &length}
	blob := content.Blob{Key: "org/sha256/packed", SHA256: content.Hash([]byte(body)), Size: int64(len(body))}
	want := string(runes[startRune:endRune])
	store := &rangeFixtureBlobStore{fixtureBlobStore: &fixtureBlobStore{data: map[string][]byte{blob.Key: []byte(body)}}}
	repo := &fixtureHydrationRepo{
		located: map[string]content.Located{"s": {
			Hydrated: content.Hydrated{RecordID: "r", VersionID: "v", TextSHA256: content.Hash([]byte(want)),
				Segment: content.Segment{ID: "s", PartKey: "body", Start: 0, End: endRune - startRune}},
			Blob: blob,
			Pack: pack,
		}},
		withdrawn: map[string]bool{},
		deniedOrg: map[string]bool{},
	}
	return store, repo, blob, pack, want
}

func packedRangeScope() corpus.Scope {
	return corpus.Scope{Organization: "org", Actions: []string{"content:read", "search:query"}, Corpora: []string{"*"}}
}

// A cold packed sub-range is fetched as one byte window and every excerpt is
// verified against its recorded digest before it is served.
func TestHydrateReadsPackedRangeVerifiedByDigest(t *testing.T) {
	body := bigBlobText(1, 256<<10, true)
	store, repo, _, _, want := packedRangeFixture(t, body, 20000, 21000)
	svc := content.Service{Baseline: repo, Blobs: store}
	got, err := svc.Hydrate(context.Background(), packedRangeScope(), []content.Candidate{{SegmentID: "s"}})
	if err != nil || len(got) != 1 || got[0].Segment.Text != want {
		t.Fatalf("packed range hydration = %+v, %v; want %q", got, err, want)
	}
	if store.reads.Load() != 0 || store.rangeReads.Load() != 1 {
		t.Fatalf("reads: %d full, %d range; want no full read and one range read", store.reads.Load(), store.rangeReads.Load())
	}
	if store.rangeBytes.Load() == 0 || store.rangeBytes.Load() >= int64(len(body))/2 {
		t.Fatalf("range read %d bytes of a %d-byte blob, want only the spanned window", store.rangeBytes.Load(), len(body))
	}
	if repo.rechecks.Load() != 1 {
		t.Fatalf("%d rechecks after a canonical range read, want 1", repo.rechecks.Load())
	}
}

// A bad range response falls back to the verified full read; if the full
// bytes are bad too, hydration fails closed with ErrArtifactCorrupt.
func TestHydratePackedRangeFallsBackOnBadBytes(t *testing.T) {
	body := bigBlobText(2, 256<<10, true)
	t.Run("tampered range", func(t *testing.T) {
		store, repo, _, _, want := packedRangeFixture(t, body, 30000, 31000)
		store.rangeFn = func(_ string, _, count int64) ([]byte, error) {
			return bytes.Repeat([]byte("x"), int(count)), nil
		}
		svc := content.Service{Baseline: repo, Blobs: store}
		got, err := svc.Hydrate(context.Background(), packedRangeScope(), []content.Candidate{{SegmentID: "s"}})
		if err != nil || len(got) != 1 || got[0].Segment.Text != want {
			t.Fatalf("tampered range hydration = %+v, %v; want fallback to full read", got, err)
		}
		if store.rangeReads.Load() != 1 || store.reads.Load() != 1 {
			t.Fatalf("%d range reads, %d full reads; want one of each", store.rangeReads.Load(), store.reads.Load())
		}
	})
	t.Run("short range", func(t *testing.T) {
		store, repo, _, _, want := packedRangeFixture(t, body, 30000, 31000)
		store.rangeFn = func(_ string, _, count int64) ([]byte, error) {
			return bytes.Repeat([]byte("x"), int(count)-1), nil
		}
		svc := content.Service{Baseline: repo, Blobs: store}
		got, err := svc.Hydrate(context.Background(), packedRangeScope(), []content.Candidate{{SegmentID: "s"}})
		if err != nil || len(got) != 1 || got[0].Segment.Text != want {
			t.Fatalf("short range hydration = %+v, %v; want fallback to full read", got, err)
		}
		if store.rangeReads.Load() != 1 || store.reads.Load() != 1 {
			t.Fatalf("%d range reads, %d full reads; want one of each", store.rangeReads.Load(), store.reads.Load())
		}
	})
	t.Run("range error", func(t *testing.T) {
		store, repo, _, _, want := packedRangeFixture(t, body, 30000, 31000)
		store.rangeFn = func(string, int64, int64) ([]byte, error) { return nil, content.ErrArtifactMissing }
		svc := content.Service{Baseline: repo, Blobs: store}
		got, err := svc.Hydrate(context.Background(), packedRangeScope(), []content.Candidate{{SegmentID: "s"}})
		if err != nil || len(got) != 1 || got[0].Segment.Text != want {
			t.Fatalf("range error hydration = %+v, %v; want fallback to full read", got, err)
		}
		if store.rangeReads.Load() != 1 || store.reads.Load() != 1 {
			t.Fatalf("%d range reads, %d full reads; want one of each", store.rangeReads.Load(), store.reads.Load())
		}
	})
	t.Run("tampered range and full", func(t *testing.T) {
		store, repo, blob, _, _ := packedRangeFixture(t, body, 30000, 31000)
		store.rangeFn = func(_ string, _, count int64) ([]byte, error) {
			return bytes.Repeat([]byte("r"), int(count)), nil
		}
		store.mu.Lock()
		store.data[blob.Key] = bytes.Repeat([]byte("f"), len(body))
		store.mu.Unlock()
		svc := content.Service{Baseline: repo, Blobs: store}
		if _, err := svc.Hydrate(context.Background(), packedRangeScope(), []content.Candidate{{SegmentID: "s"}}); !errors.Is(err, content.ErrArtifactCorrupt) {
			t.Fatalf("corrupt range and full hydration err = %v; want ErrArtifactCorrupt", err)
		}
	})
}

// Concurrent hydrations of the same packed window share one range read.
func TestHydratePackedRangeCoalesces(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		body := bigBlobText(3, 256<<10, true)
		store, repo, _, _, want := packedRangeFixture(t, body, 40000, 41000)
		started := make(chan struct{}, 2)
		release := make(chan struct{})
		store.rangeFn = func(_ string, offset, count int64) ([]byte, error) {
			started <- struct{}{}
			<-release
			raw := []byte(body)
			return append([]byte(nil), raw[offset:offset+count]...), nil
		}
		svc := content.Service{Baseline: repo, Blobs: store, BlobCache: content.NewHydrationBlobCache(1 << 20)}
		begin := make(chan struct{})
		results := make([]map[int]content.Hydrated, 2)
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for k := range 2 {
			wg.Add(1)
			go func(k int) {
				defer wg.Done()
				<-begin
				results[k], errs[k] = svc.Hydrate(context.Background(), packedRangeScope(), []content.Candidate{{SegmentID: "s"}})
			}(k)
		}
		close(begin)
		<-started
		synctest.Wait()
		rangeReads := store.rangeReads.Load()
		close(release)
		wg.Wait()
		if rangeReads != 1 {
			t.Fatalf("%d concurrent range reads, want one coalesced read", rangeReads)
		}
		for k := range 2 {
			if errs[k] != nil || len(results[k]) != 1 || results[k][0].Segment.Text != want {
				t.Fatalf("hydrate %d = %+v, %v; want %q", k, results[k], errs[k], want)
			}
		}
		if store.reads.Load() != 0 {
			t.Fatalf("%d full reads, want range reads only", store.reads.Load())
		}
	})
}

type streamingLocatedLookup struct {
	content.BaselineRepository
	parts  []map[int]content.Located
	onPart func(ctx context.Context, part int) error
	checks atomic.Int64
}

func (l *streamingLocatedLookup) HydrateStreaming(ctx context.Context, _ corpus.Scope, _ []content.Candidate, ready func(map[int]content.Located)) (map[int]content.Located, error) {
	out := map[int]content.Located{}
	for part, located := range l.parts {
		if l.onPart != nil {
			if err := l.onPart(ctx, part); err != nil {
				return nil, err
			}
		}
		if ready != nil && len(located) > 0 {
			ready(located)
		}
		maps.Copy(out, located)
	}
	if l.onPart != nil {
		if err := l.onPart(ctx, len(l.parts)); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (l *streamingLocatedLookup) Hydrate(ctx context.Context, scope corpus.Scope, cs []content.Candidate) (map[int]content.Located, error) {
	return l.HydrateStreaming(ctx, scope, cs, nil)
}

func (l *streamingLocatedLookup) HydrateIsAtomic(context.Context, int) bool { return true }

func (l *streamingLocatedLookup) RecheckHydration(_ context.Context, _ corpus.Scope, cs []content.Candidate) (map[int]bool, error) {
	l.checks.Add(1)
	out := make(map[int]bool, len(cs))
	for i := range cs {
		out[i] = true
	}
	return out, nil
}

type observedRangeBlobStore struct {
	*rangeFixtureBlobStore
	onRead func(key string)
}

func (s *observedRangeBlobStore) Read(ctx context.Context, b content.Blob) ([]byte, error) {
	if s.onRead != nil {
		s.onRead(b.Key)
	}
	return s.rangeFixtureBlobStore.Read(ctx, b)
}

// Streaming prefetch starts full reads for multi-source packed blobs and for
// single-source packed blobs without a recorded digest (neither of which can
// use packed range reads), while still deferring single-source packed blobs
// that have a digest to the excerpt pass's range reader.
func TestHydratePrefetchesMultiSourcePackedBlobsDuringStreamingLookup(t *testing.T) {
	packWindow := func(body string, startRune, endRune int) (content.PackRange, string) {
		runes := []rune(body)
		offset := int64(len(string(runes[:startRune])))
		length := int64(len(string(runes[startRune:endRune])))
		return content.PackRange{Offset: &offset, Length: &length}, string(runes[startRune:endRune])
	}

	t.Run("multi-source prefetches while single-source with digest defers to range read", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			bodyA := bigBlobText(11, 128<<10, true)
			bodyB := bigBlobText(12, 128<<10, true)
			bodySS := bigBlobText(13, 128<<10, true)
			packA, wantA := packWindow(bodyA, 1000, 1100)
			packB, wantB := packWindow(bodyB, 2000, 2100)
			packSS, wantSS := packWindow(bodySS, 3000, 3100)

			blobA := content.Blob{Key: "org/sha256/ms-a", SHA256: content.Hash([]byte(bodyA)), Size: int64(len(bodyA))}
			blobB := content.Blob{Key: "org/sha256/ms-b", SHA256: content.Hash([]byte(bodyB)), Size: int64(len(bodyB))}
			blobSS := content.Blob{Key: "org/sha256/ss", SHA256: content.Hash([]byte(bodySS)), Size: int64(len(bodySS))}

			wantJoined := wantA + "\n\n" + wantB
			baseStore := &rangeFixtureBlobStore{fixtureBlobStore: &fixtureBlobStore{data: map[string][]byte{
				blobA.Key:  []byte(bodyA),
				blobB.Key:  []byte(bodyB),
				blobSS.Key: []byte(bodySS),
			}}}
			var mu sync.Mutex
			prefetched := map[string]bool{}
			store := &observedRangeBlobStore{
				rangeFixtureBlobStore: baseStore,
				onRead: func(key string) {
					mu.Lock()
					prefetched[key] = true
					mu.Unlock()
				},
			}

			part0 := map[int]content.Located{
				0: {
					Hydrated: content.Hydrated{
						RecordID:   "r-ms",
						VersionID:  "v-ms",
						TextSHA256: content.Hash([]byte(wantJoined)),
						Segment: content.Segment{
							ID:      "ms",
							PartKey: "p1",
							End:     100,
							Derivation: content.SegmentDerivation{
								SourceSeparator: "\n\n",
								SourceRanges: []content.SourceRange{
									{PartKey: "p1", Start: 0, End: 100},
									{PartKey: "p2", Start: 0, End: 100},
								},
							},
						},
					},
					Sources: []content.LocatedSource{
						{Range: content.SourceRange{PartKey: "p1", Start: 0, End: 100}, Blob: blobA, Pack: packA},
						{Range: content.SourceRange{PartKey: "p2", Start: 0, End: 100}, Blob: blobB, Pack: packB},
					},
				},
				1: {
					Hydrated: content.Hydrated{
						RecordID:   "r-ss",
						VersionID:  "v-ss",
						TextSHA256: content.Hash([]byte(wantSS)),
						Segment:    content.Segment{ID: "ss", PartKey: "body", Start: 0, End: 100},
					},
					Blob: blobSS,
					Pack: packSS,
				},
			}

			var sawDuringLookup map[string]bool
			var rangeReadsDuringLookup int64
			lookup := &streamingLocatedLookup{
				parts: []map[int]content.Located{part0, {}},
				onPart: func(_ context.Context, part int) error {
					if part == 1 {
						synctest.Wait()
						mu.Lock()
						sawDuringLookup = maps.Clone(prefetched)
						mu.Unlock()
						rangeReadsDuringLookup = baseStore.rangeReads.Load()
					}
					return nil
				},
			}

			svc := content.Service{Baseline: lookup, Blobs: store, BlobCache: content.NewHydrationBlobCache(1 << 20)}
			got, err := svc.Hydrate(context.Background(), packedRangeScope(), []content.Candidate{{SegmentID: "ms"}, {SegmentID: "ss"}})
			if err != nil {
				t.Fatalf("Hydrate failed: %v", err)
			}
			if !sawDuringLookup[blobA.Key] || !sawDuringLookup[blobB.Key] {
				t.Fatalf("multi-source packed blobs were not prefetched during lookup: saw %v", sawDuringLookup)
			}
			if sawDuringLookup[blobSS.Key] {
				t.Fatalf("single-source packed blob with digest was full-read during lookup: saw %v", sawDuringLookup)
			}
			if rangeReadsDuringLookup != 0 {
				t.Fatalf("range reads during lookup = %d, want 0", rangeReadsDuringLookup)
			}
			if got[0].Segment.Text != wantJoined || len(got[0].Segment.SourceExcerpts) != 2 {
				t.Fatalf("multi-source candidate = %+v; want joined text and 2 source excerpts", got[0])
			}
			if got[1].Segment.Text != wantSS {
				t.Fatalf("single-source candidate text = %q; want %q", got[1].Segment.Text, wantSS)
			}
			if baseStore.reads.Load() != 2 || baseStore.rangeReads.Load() != 1 {
				t.Fatalf("reads = %d full, %d range; want 2 full (multi-source) and 1 range (single-source)", baseStore.reads.Load(), baseStore.rangeReads.Load())
			}
		})
	})

	t.Run("single-source without digest prefetches instead of deferring", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			body := bigBlobText(14, 128<<10, true)
			pack, _ := packWindow(body, 1000, 1100)
			blob := content.Blob{Key: "org/sha256/nodigest", SHA256: content.Hash([]byte(body)), Size: int64(len(body))}

			baseStore := &rangeFixtureBlobStore{fixtureBlobStore: &fixtureBlobStore{data: map[string][]byte{blob.Key: []byte(body)}}}
			var prefetchedDuringLookup bool
			lookup := &streamingLocatedLookup{
				parts: []map[int]content.Located{{
					0: {
						Hydrated: content.Hydrated{
							RecordID:  "r-nd",
							VersionID: "v-nd",
							Segment:   content.Segment{ID: "nd", PartKey: "body", Start: 0, End: 100},
						},
						Blob: blob,
						Pack: pack,
					},
				}, {}},
				onPart: func(_ context.Context, part int) error {
					if part == 1 {
						synctest.Wait()
						prefetchedDuringLookup = baseStore.reads.Load() == 1
					}
					return nil
				},
			}

			svc := content.Service{Baseline: lookup, Blobs: baseStore, BlobCache: content.NewHydrationBlobCache(1 << 20)}
			_, err := svc.Hydrate(context.Background(), packedRangeScope(), []content.Candidate{{SegmentID: "nd"}})
			if !errors.Is(err, content.ErrArtifactCorrupt) {
				t.Fatalf("Hydrate err = %v; want ErrArtifactCorrupt for missing digest", err)
			}
			if !prefetchedDuringLookup {
				t.Fatal("single-source packed blob without digest was not prefetched during streaming lookup")
			}
			if baseStore.reads.Load() != 1 || baseStore.rangeReads.Load() != 0 {
				t.Fatalf("reads = %d full, %d range; want 1 full and 0 range", baseStore.reads.Load(), baseStore.rangeReads.Load())
			}
		})
	})
}

// Misaligned mid-rune packed byte offsets in a fetched range window are
// rejected before slicing and fall back to a verified full-blob read.
func TestHydratePackedRangeRejectsMidRuneOffsets(t *testing.T) {
	prefix := strings.Repeat("a", 32<<10)
	suffix := strings.Repeat("z", 64<<10)
	baseOffset := int64(len(prefix))
	packOf := func(offset, length int64) content.PackRange {
		return content.PackRange{Offset: &offset, Length: &length}
	}

	t.Run("mid-rune start falls back and fails closed", func(t *testing.T) {
		middle := "€abcd" // '€' occupies bytes [0,3); offset+1 is mid-rune.
		body := prefix + middle + suffix
		blob := content.Blob{Key: "org/sha256/mid-start", SHA256: content.Hash([]byte(body)), Size: int64(len(body))}
		store := &rangeFixtureBlobStore{fixtureBlobStore: &fixtureBlobStore{data: map[string][]byte{blob.Key: []byte(body)}}}
		repo := &fixtureHydrationRepo{
			located: map[string]content.Located{
				"s1": {
					Hydrated: content.Hydrated{RecordID: "r", VersionID: "v", TextSHA256: content.Hash([]byte("€abcd")),
						Segment: content.Segment{ID: "s1", PartKey: "body", Start: 0, End: 5}},
					Blob: blob,
					Pack: packOf(baseOffset, int64(len(middle))),
				},
				"s2": {
					Hydrated: content.Hydrated{RecordID: "r", VersionID: "v", TextSHA256: content.Hash([]byte("abcd")),
						Segment: content.Segment{ID: "s2", PartKey: "body", Start: 0, End: 4}},
					Blob: blob,
					Pack: packOf(baseOffset+1, int64(len(middle)-1)),
				},
			},
			withdrawn: map[string]bool{},
			deniedOrg: map[string]bool{},
		}
		svc := content.Service{Baseline: repo, Blobs: store}
		if _, err := svc.Hydrate(context.Background(), packedRangeScope(), []content.Candidate{{SegmentID: "s1"}, {SegmentID: "s2"}}); !errors.Is(err, content.ErrArtifactCorrupt) {
			t.Fatalf("mid-rune start err = %v; want ErrArtifactCorrupt", err)
		}
		if store.rangeReads.Load() != 1 || store.reads.Load() != 1 {
			t.Fatalf("reads = %d range, %d full; want 1 range followed by 1 full fallback", store.rangeReads.Load(), store.reads.Load())
		}
	})

	t.Run("mid-rune end falls back and fails closed", func(t *testing.T) {
		middle := "abcd€" // '€' occupies bytes [4,7); length 5 ends mid-rune.
		body := prefix + middle + suffix
		blob := content.Blob{Key: "org/sha256/mid-end", SHA256: content.Hash([]byte(body)), Size: int64(len(body))}
		store := &rangeFixtureBlobStore{fixtureBlobStore: &fixtureBlobStore{data: map[string][]byte{blob.Key: []byte(body)}}}
		repo := &fixtureHydrationRepo{
			located: map[string]content.Located{
				"s1": {
					Hydrated: content.Hydrated{RecordID: "r", VersionID: "v", TextSHA256: content.Hash([]byte("abcd€")),
						Segment: content.Segment{ID: "s1", PartKey: "body", Start: 0, End: 5}},
					Blob: blob,
					Pack: packOf(baseOffset, int64(len(middle))),
				},
				"s2": {
					Hydrated: content.Hydrated{RecordID: "r", VersionID: "v", TextSHA256: content.Hash([]byte("abcd")),
						Segment: content.Segment{ID: "s2", PartKey: "body", Start: 0, End: 4}},
					Blob: blob,
					Pack: packOf(baseOffset, 5),
				},
			},
			withdrawn: map[string]bool{},
			deniedOrg: map[string]bool{},
		}
		svc := content.Service{Baseline: repo, Blobs: store}
		if _, err := svc.Hydrate(context.Background(), packedRangeScope(), []content.Candidate{{SegmentID: "s1"}, {SegmentID: "s2"}}); !errors.Is(err, content.ErrArtifactCorrupt) {
			t.Fatalf("mid-rune end err = %v; want ErrArtifactCorrupt", err)
		}
		if store.rangeReads.Load() != 1 || store.reads.Load() != 1 {
			t.Fatalf("reads = %d range, %d full; want 1 range followed by 1 full fallback", store.rangeReads.Load(), store.reads.Load())
		}
	})

	t.Run("tampered range mid-rune boundary falls back to verified full read", func(t *testing.T) {
		middle := "abcdXYZ" // All ASCII in the verified full blob: offset+5 is a valid rune boundary.
		body := prefix + middle + suffix
		blob := content.Blob{Key: "org/sha256/tampered-mid", SHA256: content.Hash([]byte(body)), Size: int64(len(body))}
		store := &rangeFixtureBlobStore{fixtureBlobStore: &fixtureBlobStore{data: map[string][]byte{blob.Key: []byte(body)}}}
		store.rangeFn = func(_ string, _, _ int64) ([]byte, error) {
			// Same 7-byte length and valid UTF-8, but byte 5 falls inside '€'.
			return []byte("abcd€"), nil
		}
		repo := &fixtureHydrationRepo{
			located: map[string]content.Located{
				"s1": {
					Hydrated: content.Hydrated{RecordID: "r", VersionID: "v", TextSHA256: content.Hash([]byte("abcd")),
						Segment: content.Segment{ID: "s1", PartKey: "body", Start: 0, End: 4}},
					Blob: blob,
					Pack: packOf(baseOffset, int64(len(middle))),
				},
				"s2": {
					Hydrated: content.Hydrated{RecordID: "r", VersionID: "v", TextSHA256: content.Hash([]byte("abcd")),
						Segment: content.Segment{ID: "s2", PartKey: "body", Start: 0, End: 4}},
					Blob: blob,
					Pack: packOf(baseOffset, 5),
				},
			},
			withdrawn: map[string]bool{},
			deniedOrg: map[string]bool{},
		}
		svc := content.Service{Baseline: repo, Blobs: store}
		got, err := svc.Hydrate(context.Background(), packedRangeScope(), []content.Candidate{{SegmentID: "s1"}, {SegmentID: "s2"}})
		if err != nil || len(got) != 2 || got[0].Segment.Text != "abcd" || got[1].Segment.Text != "abcd" {
			t.Fatalf("tampered mid-rune hydration = %+v, %v; want both excerpts via verified full fallback", got, err)
		}
		if store.rangeReads.Load() != 1 || store.reads.Load() != 1 {
			t.Fatalf("reads = %d range, %d full; want 1 range followed by 1 full fallback", store.rangeReads.Load(), store.reads.Load())
		}
	})
}
