package content

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

// storedRecords is a RecordReader over Records keyed by ID.
type storedRecords map[string]Record

func (s storedRecords) Record(_ context.Context, _, id string) (Record, error) {
	r, ok := s[id]
	if !ok {
		return Record{}, corpus.ErrNotFound
	}
	return r, nil
}

// gatedRelations holds every resolution until released, counting those in
// flight.
type gatedRelations struct {
	release  chan struct{}
	inFlight atomic.Int32
}

func (g *gatedRelations) Resolve(ctx context.Context, _ corpus.Scope, relations []Relation) ([]ResolvedRelation, error) {
	g.inFlight.Add(1)
	defer g.inFlight.Add(-1)
	select {
	case <-g.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	out := make([]ResolvedRelation, len(relations))
	for i, r := range relations {
		out[i] = ResolvedRelation{Source: r, Status: "available"}
	}
	return out, nil
}

// putRelatedVersion publishes a Version whose Manifest carries a Relation.
func putRelatedVersion(t testing.TB, blobs Blobs, id string) StoredVersion {
	t.Helper()
	ctx := context.Background()
	m := Manifest{Kind: "manifest", Parts: []Part{{Key: "body", Role: "body", Content: Text{Kind: "text", Text: "text of " + id}}},
		Relations: []Relation{{Type: "cites", Target: Source{CorpusID: "corpus", Namespace: "feed", RecordKey: "target"}}}}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := blobs.Put(ctx, "org", raw)
	if err != nil {
		t.Fatal(err)
	}
	text, err := blobs.Put(ctx, "org", []byte(NormalizedText(m)))
	if err != nil {
		t.Fatal(err)
	}
	accepted := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	return StoredVersion{RecordID: "record-" + id, ID: id, CorpusID: "corpus", AcceptedAt: &accepted, ManifestBlob: manifest, TextBlob: text, Provenance: map[string]any{}}
}

// A lookup reads Version Blobs widely in parallel but resolves Relations,
// which query the database, at most lookupRelationConcurrency at a time, and
// Versions waiting to resolve never hold back other Versions' Blob reads.
func TestLookupBoundsRelationResolution(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		blobs := &countingBlobs{}
		versions := &storedVersions{byID: map[string]StoredVersion{}}
		records := storedRecords{}
		var entries []LookupEntry
		for i := range 100 {
			id := "v" + strconv.Itoa(i)
			v := putRelatedVersion(t, blobs, id)
			versions.byID[id] = v
			records[v.RecordID] = Record{ID: v.RecordID, CurrentVersionID: id, Source: Source{CorpusID: "corpus", Namespace: "feed", RecordKey: id}}
			entries = append(entries, LookupEntry{RecordID: v.RecordID, VersionID: id})
		}
		relations := &gatedRelations{release: make(chan struct{})}
		svc := Service{RecordStore: records, Versions: versions, Blobs: blobs, Relations: relations}
		done := make(chan []LookupResult, 1)
		go func() { done <- svc.Lookup(t.Context(), versionReadScope("org"), entries) }()
		synctest.Wait()
		if n := relations.inFlight.Load(); n != lookupRelationConcurrency {
			t.Fatalf("%d Relation resolutions in flight, want %d", n, lookupRelationConcurrency)
		}
		blobs.mu.Lock()
		reads := blobs.reads
		blobs.mu.Unlock()
		if reads != 2*len(entries) {
			t.Fatalf("%d Blob reads done while Relations wait, want all %d", reads, 2*len(entries))
		}
		close(relations.release)
		for i, r := range <-done {
			if r.Err != nil || r.Version == nil || len(r.Version.Relations) != 1 || r.Version.Relations[0].Status != "available" {
				t.Fatalf("entry %d: %+v", i, r)
			}
		}
	})
}

// A Version Blob larger than 1/versionBlobShare of the cache is read every
// time and never cached, so large Versions cannot flush hydration's blobs.
func TestVersionLargeBlobsBypassBlobCache(t *testing.T) {
	ctx := context.Background()
	blobs := &keyedBlobs{fail: map[string]error{}}
	cache := NewHydrationBlobCache(16 << 10)
	stored := putVersion(t, blobs, "corpus", "large", strings.Repeat("large text ", 200))
	if stored.TextBlob.Size <= cache.maxBytes/versionBlobShare {
		t.Fatalf("fixture text of %d bytes fits the %d byte admission bound", stored.TextBlob.Size, cache.maxBytes/versionBlobShare)
	}
	small := putVersion(t, blobs, "corpus", "small", "s")
	svc := Service{Versions: &storedVersions{byID: map[string]StoredVersion{"large": stored, "small": small}}, Blobs: blobs, BlobCache: cache}
	for range 2 {
		for _, v := range []StoredVersion{stored, small} {
			if _, err := svc.Version(ctx, versionReadScope("org"), v.RecordID, v.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if n := blobs.readsOf(stored.TextBlob); n != 2 {
		t.Fatalf("large text read %d times, want 2: it must bypass the cache", n)
	}
	if blobs.readsOf(small.ManifestBlob) != 1 || blobs.readsOf(small.TextBlob) != 1 {
		t.Fatalf("small Version Blobs read %d and %d times, want once each", blobs.readsOf(small.ManifestBlob), blobs.readsOf(small.TextBlob))
	}
}

// A large Version Blob hydration already cached is served from memory, and
// concurrent cold reads of one share a single uncached read.
func TestVersionLargeBlobsShareResidentAndInFlightReads(t *testing.T) {
	ctx := context.Background()
	store := &keyedBlobs{fail: map[string]error{}}
	cache := NewHydrationBlobCache(16 << 10)
	stored := putVersion(t, store, "corpus", "large", strings.Repeat("large text ", 200))
	svc := Service{Versions: &storedVersions{byID: map[string]StoredVersion{"large": stored}}, Blobs: store, BlobCache: cache}
	textKey := blobCacheKey{organization: "org", key: stored.TextBlob.Key, sha256: stored.TextBlob.SHA256, size: stored.TextBlob.Size}
	if _, err := svc.Hydrator().readBlob(ctx, textKey); err != nil { // hydration admits it
		t.Fatal(err)
	}
	for range 2 {
		if _, err := svc.Version(ctx, versionReadScope("org"), stored.RecordID, "large"); err != nil {
			t.Fatal(err)
		}
	}
	if n := store.readsOf(stored.TextBlob); n != 1 {
		t.Fatalf("resident large text read %d times, want only hydration's read", n)
	}

	synctest.Test(t, func(t *testing.T) {
		store := &keyedBlobs{fail: map[string]error{}}
		stored := putVersion(t, store, "corpus", "large", strings.Repeat("large text ", 200))
		gated := &gatedBlobs{Blobs: store, release: make(chan struct{})}
		svc := Service{Versions: &storedVersions{byID: map[string]StoredVersion{"large": stored}}, Blobs: gated, BlobCache: NewHydrationBlobCache(16 << 10)}
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				if _, err := svc.Version(t.Context(), versionReadScope("org"), stored.RecordID, "large"); err != nil {
					t.Error(err)
				}
			})
		}
		synctest.Wait()
		if n := gated.inFlight.Load(); n != 2 {
			t.Fatalf("%d Blob reads in flight for 4 concurrent Version reads, want 2 shared ones", n)
		}
		close(gated.release)
		wg.Wait()
	})
}

func TestLookupOverlapsMetadataAndContentBlobs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		objects := &countingBlobs{}
		v := putVersion(t, objects, "corpus", "version", "canonical text")
		provenance, err := objects.Put(t.Context(), "org", []byte(`{"producer":"example"}`))
		if err != nil {
			t.Fatal(err)
		}
		extensions, err := objects.Put(t.Context(), "org", []byte(`{"example.payload":{"schema_version":"1","data":{"name":"source"}}}`))
		if err != nil {
			t.Fatal(err)
		}
		v.ProvenanceBlob, v.ExtensionsBlob = &provenance, &extensions
		blobs := &gatedBlobs{Blobs: objects, release: make(chan struct{})}
		svc := Service{Blobs: blobs, Versions: &storedVersions{byID: map[string]StoredVersion{v.ID: v}},
			RecordStore: storedRecords{v.RecordID: {ID: v.RecordID, Source: Source{CorpusID: "corpus"}}}}
		done := make(chan []LookupResult, 1)
		go func() {
			done <- svc.Lookup(t.Context(), versionReadScope("org"), []LookupEntry{{RecordID: v.RecordID, VersionID: v.ID}})
		}()
		synctest.Wait()
		inFlight := blobs.inFlight.Load()
		close(blobs.release)
		got := (<-done)[0]
		if inFlight != 4 || got.Err != nil || got.Version == nil || got.Version.Provenance["producer"] != "example" {
			t.Fatalf("got %d concurrent Blob reads and result %+v, want all 4 reads in one wave", inFlight, got)
		}
	})
}
