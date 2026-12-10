package content

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

// extMetaBaseline locates one verified text segment of an audio Version whose
// metadata lives in blob, with stale common metadata the blob must replace.
type extMetaBaseline struct {
	BaselineRepository
	blob Blob
}

func (b extMetaBaseline) Hydrate(context.Context, corpus.Scope, []Candidate) (map[int]Located, error) {
	h := Hydrated{
		RecordID: "r1", VersionID: "v1", CommonMetadata: json.RawMessage(`{"stale":true}`),
		Segment: Segment{ID: "s1", PartKey: "body", Start: 0, End: 5, Text: "hello"},
		Media:   &HitMedia{PartKey: "audio", Modality: ModalityAudio},
	}
	return map[int]Located{0: {Hydrated: h, VerifiedText: true, ExtensionsBlob: b.blob}}, nil
}

// extMetaBlobs serves one object and counts its reads.
type extMetaBlobs struct {
	Blobs
	data  []byte
	reads atomic.Int64
}

func (b *extMetaBlobs) Read(context.Context, Blob) ([]byte, error) {
	b.reads.Add(1)
	return []byte(string(b.data)), nil
}

// extMetaJSON is an extensions blob whose common metadata and transcript are
// a small part of its bytes, as in production.
func extMetaJSON(common string) []byte {
	return []byte(`{"example.editorial":{"schema_version":"1","data":{"body":"` + strings.Repeat("editorial body ", 800) + `"}},` +
		`"quivr.metadata":{"schema_version":"1","data":` + common + `},` +
		`"audio-transcribe.transcript":{"schema_version":"1","data":{"duration_ms":9000,"segments":[{"part_key":"body","start_rune":0,"end_rune":5,"start_ms":1000,"end_ms":2000}]}}}`)
}

func extMetaService(data []byte) (Service, *extMetaBlobs, Blob) {
	blobs := &extMetaBlobs{data: data}
	blob := Blob{Key: "org/sha256/" + Hash(data), SHA256: Hash(data), Size: int64(len(data))}
	return Service{Baseline: extMetaBaseline{blob: blob}, Blobs: blobs, BlobCache: NewHydrationBlobCache(DefaultHydrationBlobCacheBytes)}, blobs, blob
}

func extMetaHydrate(t testing.TB, svc Service, org string) Hydrated {
	t.Helper()
	scope := corpus.Scope{Organization: org, Actions: []string{"content:read", "search:query"}, Corpora: []string{"*"}}
	got, err := svc.Hydrate(context.Background(), scope, []Candidate{{SegmentID: "s1"}})
	if err != nil {
		t.Fatal(err)
	}
	return got[0]
}

// A warm hit serves the metadata parsed on the cold read, owned by each
// caller, per Organization, beside the raw blob Version reads cache.
func TestExtensionsMetadataCacheParityAndIsolation(t *testing.T) {
	const common = `{"language":"en","tags":["a","b"]}`
	data := extMetaJSON(common)
	svc, blobs, blob := extMetaService(data)

	cold := extMetaHydrate(t, svc, "org-a")
	if string(cold.CommonMetadata) != common || cold.Media.DurationMS == nil || *cold.Media.DurationMS != 9000 ||
		!reflect.DeepEqual(cold.Segment.Derivation.Temporal, &TemporalAnchor{Unit: TemporalUnit, StartMS: 1000, EndMS: 2000}) {
		t.Fatalf("cold hydration = %+v, media %+v", cold, cold.Media)
	}
	// Parity with a fresh parse of the raw blob.
	parsed, err := decodeExtensionsMetadata(data)
	if err != nil || parsed.common != common || !reflect.DeepEqual(parsed.transcript, decodeTranscript(json.RawMessage(`{"duration_ms":9000,"segments":[{"part_key":"body","start_rune":0,"end_rune":5,"start_ms":1000,"end_ms":2000}]}`))) {
		t.Fatalf("decodeExtensionsMetadata = %+v, %v", parsed, err)
	}
	cold.CommonMetadata[0] = 'X'
	*cold.Media.DurationMS = 1

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			warm := extMetaHydrate(t, svc, "org-a")
			if string(warm.CommonMetadata) != common || *warm.Media.DurationMS != 9000 || warm.Segment.Derivation.Temporal.StartMS != 1000 {
				t.Errorf("warm hydration = %+v, media %+v", warm, warm.Media)
			}
		})
	}
	wg.Wait()
	if n := blobs.reads.Load(); n != 1 {
		t.Fatalf("%d blob reads after warm hits, want 1", n)
	}

	// Another Organization never hits org-a's parsed metadata.
	extMetaHydrate(t, svc, "org-b")
	if n := blobs.reads.Load(); n != 2 {
		t.Fatalf("%d blob reads after org-b, want 2", n)
	}

	// Version reads get the exact raw JSON under the raw key; it neither
	// collides with nor evicts the parsed entry.
	raw := blobCacheKey{organization: "org-a", key: blob.Key, sha256: blob.SHA256, size: blob.Size}
	if svc.BlobCache.get(raw) != nil {
		t.Fatal("hydration cached the raw extensions blob")
	}
	e, err := svc.versionBlob(context.Background(), raw)
	if err != nil || e.text != string(data) || e.metadata != nil {
		t.Fatalf("version read = %v, %v; want the raw blob", e, err)
	}
	extMetaHydrate(t, svc, "org-a")
	if n, s := blobs.reads.Load(), svc.BlobCache.Stats(); n != 3 || s.Entries != 3 {
		t.Fatalf("reads=%d entries=%d, want 3 and 3 (org-a parsed, org-b parsed, org-a raw)", n, s.Entries)
	}
}

// Empty common metadata clears the located one, and a malformed blob fails every
// hydration with ErrArtifactCorrupt without being cached.
func TestExtensionsMetadataCacheEmptyAndMalformed(t *testing.T) {
	svc, _, _ := extMetaService(extMetaJSON(`{}`))
	if got := extMetaHydrate(t, svc, "org-a"); got.CommonMetadata != nil || *got.Media.DurationMS != 9000 {
		t.Fatalf("empty common metadata hydration = %+v", got)
	}

	svc, blobs, _ := extMetaService([]byte(`{"quivr.metadata":`))
	scope := corpus.Scope{Organization: "org-a", Actions: []string{"content:read", "search:query"}, Corpora: []string{"*"}}
	for range 2 {
		if _, err := svc.Hydrate(context.Background(), scope, []Candidate{{SegmentID: "s1"}}); !errors.Is(err, ErrArtifactCorrupt) {
			t.Fatalf("malformed hydration error = %v, want ErrArtifactCorrupt", err)
		}
	}
	if n, s := blobs.reads.Load(), svc.BlobCache.Stats(); n != 2 || s.Entries != 0 || s.Bytes != 0 {
		t.Fatalf("reads=%d stats=%+v, want 2 reads and nothing cached", n, s)
	}
}

// A parsed entry is charged exactly its estimated cost, at least 10x less
// than the raw blob entry it replaces.
func TestExtensionsMetadataCacheFootprint(t *testing.T) {
	data := extMetaJSON(`{"language":"en","source_type":"report","tags":["weather","science"],"author":["Ada"],"published_at":"2026-10-01T14:30:00Z"}`)
	svc, _, blob := extMetaService(data)
	extMetaHydrate(t, svc, "org-a")
	key := blobCacheKey{organization: "org-a", key: blob.Key, sha256: blob.SHA256, size: blob.Size, metadata: true}
	e := svc.BlobCache.get(key)
	if e == nil || e.text != "" {
		t.Fatalf("parsed entry = %+v", e)
	}
	if want := blobEntryCost(key, "", nil) + e.metadata.cost(); e.bytes != want || svc.BlobCache.Stats().Bytes != want {
		t.Fatalf("entry bytes=%d stats=%d, want %d", e.bytes, svc.BlobCache.Stats().Bytes, want)
	}
	rawKey := key
	rawKey.metadata = false
	rawBytes := newBlobEntry(rawKey, string(data)).bytes
	if rawBytes < 10*e.bytes {
		t.Fatalf("parsed entry %d bytes vs raw %d bytes: under 10x smaller", e.bytes, rawBytes)
	}
}

var extMetaSink json.RawMessage

// BenchmarkExtensionsMetadataHit pairs the old per-hit reparse of a cached
// raw blob with the parsed entry's hit, reporting each one's cached bytes.
func BenchmarkExtensionsMetadataHit(b *testing.B) {
	data := extMetaJSON(`{"language":"en","tags":["weather","science"],"author":["Ada"]}`)
	key := blobCacheKey{organization: "org-a", key: "k", sha256: Hash(data), size: int64(len(data))}
	b.Run("raw-reparse", func(b *testing.B) {
		e := newBlobEntry(key, string(data))
		for b.Loop() {
			m, err := decodeExtensionsMetadata([]byte(e.text))
			if err != nil {
				b.Fatal(err)
			}
			extMetaSink = json.RawMessage(m.common)
		}
		b.ReportMetric(float64(e.bytes), "cached-B/entry")
	})
	b.Run("parsed", func(b *testing.B) {
		m, err := decodeExtensionsMetadata(data)
		if err != nil {
			b.Fatal(err)
		}
		key.metadata = true
		e := NewHydrationBlobCache(DefaultHydrationBlobCacheBytes).put(&blobCacheEntry{key: key, metadata: m})
		for b.Loop() {
			extMetaSink = json.RawMessage(e.metadata.common)
		}
		b.ReportMetric(float64(e.bytes), "cached-B/entry")
	})
}
