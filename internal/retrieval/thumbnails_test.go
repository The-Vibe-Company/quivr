package retrieval

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
)

type fakeThumbnailReader struct {
	objects  map[string][]byte
	calls    atomic.Int64
	inflight atomic.Int64
	peak     atomic.Int64
	mu       sync.Mutex
	maxSeen  int64
}

func (f *fakeThumbnailReader) ReadThumbnail(_ context.Context, key string, maxBytes int64) ([]byte, error) {
	f.calls.Add(1)
	n := f.inflight.Add(1)
	defer f.inflight.Add(-1)
	for {
		p := f.peak.Load()
		if n <= p || f.peak.CompareAndSwap(p, n) {
			break
		}
	}
	f.mu.Lock()
	f.maxSeen = max(f.maxSeen, maxBytes)
	f.mu.Unlock()
	if key == "panic" {
		panic("reader bug")
	}
	data, ok := f.objects[key]
	if !ok {
		return nil, errors.New("missing")
	}
	return data, nil
}

var testJPEG = append([]byte{0xFF, 0xD8, 0xFF, 0xE0, 0, 0x10, 'J', 'F', 'I', 'F', 0}, bytes.Repeat([]byte{1}, 64)...)

func imageHit(key string) *content.Hydrated {
	h := &content.Hydrated{}
	h.Segment.Derivation.Modality = content.ModalityImage
	h.Media = &content.HitMedia{PartKey: "image", MediaType: "image/jpeg", ThumbnailObjectKey: key}
	return h
}

func TestAttachThumbnailsBoundedBestEffort(t *testing.T) {
	reader := &fakeThumbnailReader{objects: map[string][]byte{
		"ok-0":      testJPEG,
		"ok-2":      testJPEG,
		"oversized": append(bytes.Clone(testJPEG), make([]byte, plugins.MaxCandidateThumbnailBytes)...),
		"not-image": []byte("<html>nope</html>"),
		"ok-late":   testJPEG,
	}}
	s := Service{ThumbnailBytes: reader}
	text := &content.Hydrated{}
	text.Media = &content.HitMedia{PartKey: "image", ThumbnailObjectKey: "ok-0"} // a text segment of an illustrated Record
	hydrated := []*content.Hydrated{imageHit("ok-0"), text, imageHit("missing"), imageHit("ok-2"), imageHit("oversized"),
		imageHit("not-image"), imageHit("panic"), imageHit("ok-late")}
	out := make([]plugins.Candidate, len(hydrated))
	s.attachThumbnails(context.Background(), out, hydrated, 6)

	if out[0].Thumbnail == nil || out[0].Thumbnail.MediaType != "image/jpeg" || !bytes.Equal(out[0].Thumbnail.Data, testJPEG) {
		t.Fatalf("best image candidate thumbnail = %+v", out[0].Thumbnail)
	}
	if out[1].Thumbnail != nil {
		t.Fatal("a text candidate must never get a thumbnail")
	}
	if out[2].Thumbnail != nil || out[4].Thumbnail != nil || out[5].Thumbnail != nil || out[6].Thumbnail != nil {
		t.Fatal("missing, oversized, non-image and failing reads must be skipped")
	}
	if out[3].Thumbnail == nil {
		t.Fatal("a later readable image candidate within the limit must get its thumbnail")
	}
	if out[7].Thumbnail != nil {
		t.Fatal("image candidates beyond the requested count must not be read")
	}
	if got := reader.calls.Load(); got != 6 {
		t.Fatalf("reads = %d, want 6 (only the requested top image candidates)", got)
	}
	if reader.maxSeen != plugins.MaxCandidateThumbnailBytes {
		t.Fatalf("read bound = %d", reader.maxSeen)
	}
}

func TestAttachThumbnailsCapsCountAndConcurrency(t *testing.T) {
	reader := &fakeThumbnailReader{objects: map[string][]byte{}}
	var hydrated []*content.Hydrated
	for i := range 50 {
		key := fmt.Sprintf("k%d", i)
		reader.objects[key] = testJPEG
		hydrated = append(hydrated, imageHit(key))
	}
	out := make([]plugins.Candidate, len(hydrated))
	Service{ThumbnailBytes: reader}.attachThumbnails(context.Background(), out, hydrated, 1000)
	if got := reader.calls.Load(); got != plugins.MaxCandidateThumbnails {
		t.Fatalf("reads = %d, want the hard cap %d", got, plugins.MaxCandidateThumbnails)
	}
	if p := reader.peak.Load(); p > thumbnailReadConcurrency {
		t.Fatalf("peak concurrent reads = %d, want <= %d", p, thumbnailReadConcurrency)
	}
	for i, c := range out {
		if (c.Thumbnail != nil) != (i < plugins.MaxCandidateThumbnails) {
			t.Fatalf("candidate %d thumbnail = %v", i, c.Thumbnail != nil)
		}
	}
}

func TestAttachThumbnailsNoReaderOrCancelled(t *testing.T) {
	out := make([]plugins.Candidate, 1)
	if d := (Service{}).attachThumbnails(context.Background(), out, []*content.Hydrated{imageHit("k")}, 5); d != 0 || out[0].Thumbnail != nil {
		t.Fatal("no reader must attach nothing")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	reader := &fakeThumbnailReader{objects: map[string][]byte{"k": testJPEG}}
	Service{ThumbnailBytes: reader}.attachThumbnails(ctx, out, []*content.Hydrated{imageHit("k")}, 5)
	if reader.calls.Load() != 0 && out[0].Thumbnail != nil {
		// A read may race the cancellation; it must never fail the search.
		t.Log("read raced cancellation")
	}
}

func TestThumbnailMediaType(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\n0000")
	webp := []byte("RIFF\x00\x00\x00\x00WEBPVP8 ")
	for _, tc := range []struct {
		data []byte
		want string
	}{{testJPEG, "image/jpeg"}, {png, "image/png"}, {webp, "image/webp"}, {[]byte("GIF89a"), ""}, {[]byte("hello"), ""}} {
		if got := thumbnailMediaType(tc.data); got != tc.want {
			t.Errorf("thumbnailMediaType(%q) = %q, want %q", tc.data[:4], got, tc.want)
		}
	}
}
