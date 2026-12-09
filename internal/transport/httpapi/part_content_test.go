package httpapi_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/transport/httpapi"
	"github.com/The-Vibe-Company/quivr/internal/uploads"
)

// partObjects serves one Blob Part with a thumbnail in corpus "photos", and
// records which variant was asked and whether storage was opened.
type partObjects struct {
	objects map[string]content.PartObject
	data    map[string][]byte
	asked   []string
	opened  int
}

func (p *partObjects) PartObject(_ context.Context, _, recordID, versionID, partKey, variant string) (string, content.PartObject, error) {
	p.asked = append(p.asked, variant)
	o, ok := p.objects[partKey+"/"+variant]
	if !ok || recordID != "record_1" || versionID != "version_1" {
		return "", content.PartObject{}, corpus.ErrNotFound
	}
	return "photos", o, nil
}

func (p *partObjects) OpenVerified(_ context.Context, b content.Blob) (io.ReadCloser, error) {
	p.opened++
	return content.VerifiedReader(io.NopCloser(bytes.NewReader(p.data[b.Key])), b), nil
}

// TestPartContentServesProtectedBytes owns the HTTP shape of the
// Record-scoped content route: the verified bytes with their recorded type,
// length and strong ETag; headers that forbid shared caching, sniffing and
// active content; inline for allowlisted media; 304 without touching
// storage; and the content read's refusals.
func TestPartContentServesProtectedBytes(t *testing.T) {
	audio := []byte("ID3samples")
	longAudio := bytes.Repeat([]byte("audio samples "), 16384)
	thumb := []byte("\xff\xd8\xff thumbnail bytes")
	svg := []byte("<svg xmlns='http://www.w3.org/2000/svg'/>")
	corrupt := []byte("these are not the verified bytes")
	objects := &partObjects{
		objects: map[string]content.PartObject{
			"image/thumbnail":        {MediaType: "image/jpeg", Blob: content.Blob{Key: "thumb", SHA256: content.Hash(thumb), Size: int64(len(thumb))}, Width: 16, Height: 12},
			"drawing/original":       {MediaType: "image/svg+xml", Blob: content.Blob{Key: "svg", SHA256: content.Hash(svg), Size: int64(len(svg))}},
			"audio/original":         {MediaType: "audio/mpeg", Blob: content.Blob{Key: "audio", SHA256: content.Hash(audio), Size: int64(len(audio))}},
			"long-audio/original":    {MediaType: "audio/mpeg", Blob: content.Blob{Key: "long", SHA256: content.Hash(longAudio), Size: int64(len(longAudio))}},
			"corrupt-audio/original": {MediaType: "audio/mpeg", Blob: content.Blob{Key: "long", SHA256: content.Hash(nil), Size: int64(len(longAudio))}},
			"broken/original":        {MediaType: "image/png", Blob: content.Blob{Key: "broken", SHA256: content.Hash([]byte("original")), Size: int64(len(corrupt))}},
		},
		data: map[string][]byte{"thumb": thumb, "svg": svg, "broken": corrupt, "audio": audio, "long": longAudio},
	}
	keys := map[string]corpus.Scope{
		"reader": {Organization: "example", Actions: []string{"content:read"}, Corpora: []string{"photos"}},
		"other":  {Organization: "example", Actions: []string{"content:read"}, Corpora: []string{"elsewhere"}},
		"writer": {Organization: "example", Actions: []string{"content:write"}, Corpora: []string{"photos"}},
	}
	handler, err := httpapi.New(nil, content.Service{Parts: objects, Streams: objects}, retrieval.Service{}, uploads.Service{}, keys, catalogCursorKey)
	if err != nil {
		t.Fatal(err)
	}
	get := func(key, path string, header ...string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("Authorization", "Bearer "+key)
		for i := 0; i+1 < len(header); i += 2 {
			r.Header.Add(header[i], header[i+1])
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	const base = "/v0/records/record_1/versions/version_1/parts/"

	w := get("reader", base+"image/content?variant=thumbnail")
	etag := `"` + content.Hash(thumb) + `"`
	h := w.Header()
	if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), thumb) || h.Get("Content-Type") != "image/jpeg" || h.Get("Content-Length") != strconv.Itoa(len(thumb)) ||
		h.Get("ETag") != etag || h.Get("Cache-Control") != "private, no-store" || h.Get("X-Content-Type-Options") != "nosniff" ||
		h.Get("Content-Disposition") != "inline" || h.Get("Content-Security-Policy") != "sandbox; default-src 'none'" {
		t.Fatalf("thumbnail: %d %v %q", w.Code, h, w.Body.Bytes())
	}
	if w := get("reader", base+"drawing/content"); w.Code != http.StatusOK || w.Header().Get("Content-Disposition") != "attachment" || w.Header().Get("Content-Type") != "image/svg+xml" {
		t.Fatalf("svg original: %d %v", w.Code, w.Header())
	}
	if objects.asked[len(objects.asked)-1] != "original" {
		t.Fatalf("default variant %q", objects.asked)
	}

	opened := objects.opened
	for name, lines := range map[string][]string{"one list": {`W/"other", ` + etag}, "repeated lines": {`"other"`, `W/` + etag}} {
		header := []string{}
		for _, line := range lines {
			header = append(header, "If-None-Match", line)
		}
		if w := get("reader", base+"image/content?variant=thumbnail", header...); w.Code != http.StatusNotModified || w.Body.Len() != 0 || w.Header().Get("ETag") != etag || objects.opened != opened {
			t.Fatalf("conditional %s: %d %v opened %d", name, w.Code, w.Header(), objects.opened-opened)
		}
	}
	if w := get("reader", base+"image/content?variant=thumbnail", "If-None-Match", `"other"`); w.Code != http.StatusOK || objects.opened != opened+1 {
		t.Fatalf("non-matching conditional: %d", w.Code)
	}

	// A corrupt object never completes: the body stops short of its length.
	if w := get("reader", base+"broken/content"); w.Body.Len() >= len(corrupt) {
		t.Fatalf("corrupt object served %d of %d bytes", w.Body.Len(), len(corrupt))
	}

	audioETag := `"` + content.Hash(audio) + `"`
	for _, tc := range []struct {
		name, request, ifRange, contentRange, body string
		status                                     int
	}{
		{"closed", "bytes=2-4", "", "bytes 2-4/10", "3sa", http.StatusPartialContent},
		{"suffix", "bytes=-3", audioETag, "bytes 7-9/10", "les", http.StatusPartialContent},
		{"open-ended", "bytes=7-", "", "bytes 7-9/10", "les", http.StatusPartialContent},
		{"clamped", "bytes=7-24", "", "bytes 7-9/10", "les", http.StatusPartialContent},
		{"out of bounds", "bytes=10-", "", "bytes */10", "", http.StatusRequestedRangeNotSatisfiable},
		{"inverted", "bytes=7-5", "", "bytes */10", "", http.StatusRequestedRangeNotSatisfiable},
		{"malformed", "bytes=+2-4", "", "bytes */10", "", http.StatusRequestedRangeNotSatisfiable},
		{"stale validator", "bytes=2-4", `"stale"`, "", string(audio), http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers := []string{"Range", tc.request}
			if tc.ifRange != "" {
				headers = append(headers, "If-Range", tc.ifRange)
			}
			opened := objects.opened
			w := get("reader", base+"audio/content", headers...)
			h := w.Header()
			if w.Code != tc.status || h.Get("Accept-Ranges") != "bytes" ||
				h.Get("Content-Range") != tc.contentRange || w.Body.String() != tc.body || h.Get("ETag") != audioETag {
				t.Fatalf("audio response for %q: %d %v %q", tc.request, w.Code, h, w.Body)
			}
			if tc.status == http.StatusRequestedRangeNotSatisfiable {
				if objects.opened != opened {
					t.Fatal("invalid range opened storage")
				}
			} else if h.Get("Content-Type") != "audio/mpeg" || h.Get("Content-Disposition") != "inline" ||
				h.Get("Content-Length") != strconv.Itoa(len(tc.body)) {
				t.Fatalf("audio response headers: %v", h)
			}
		})
	}
	if w := get("reader", base+"broken/content", "Range", "bytes=0-2"); w.Code == http.StatusPartialContent || w.Header().Get("Content-Range") != "" {
		t.Fatalf("corrupt range served before whole-object verification: %d %v", w.Code, w.Header())
	}

	// A larger range streams with a bounded verified tail. Corruption
	// outside the requested bytes still prevents a complete response.
	const rangeLength = 131072
	for _, tc := range []struct {
		part         string
		wantComplete bool
	}{
		{"long-audio", true},
		{"corrupt-audio", false},
	} {
		res := get("reader", base+tc.part+"/content", "Range", "bytes=32-131103")
		got := res.Body.Bytes()
		if res.Code != http.StatusPartialContent || res.Header().Get("Content-Length") != strconv.Itoa(rangeLength) ||
			(len(got) == rangeLength) != tc.wantComplete || len(got) == 0 ||
			!bytes.Equal(got, longAudio[32:32+min(len(got), rangeLength)]) {
			t.Fatalf("%s range: HTTP %d, headers %v, got %d bytes, want complete=%v", tc.part, res.Code, res.Header(), len(got), tc.wantComplete)
		}
	}

	opened = objects.opened

	for _, tc := range []struct {
		key, path string
		status    int
	}{
		{"reader", base + "image/content?variant=preview", http.StatusNotFound},
		{"reader", base + "image/content?variant=poster", http.StatusNotFound},
		{"reader", base + "missing/content", http.StatusNotFound},
		{"reader", "/v0/records/record_2/versions/version_1/parts/image/content", http.StatusNotFound},
		{"other", base + "image/content?variant=thumbnail", http.StatusNotFound},
		{"writer", base + "image/content?variant=thumbnail", http.StatusForbidden},
	} {
		w := get(tc.key, tc.path, "Range", "bytes=0-0")
		if w.Code != tc.status || w.Header().Get("Content-Type") != "application/json" || w.Header().Get("ETag") != "" ||
			w.Header().Get("Content-Range") != "" || objects.opened != opened {
			t.Fatalf("%s %s: %d %v %s", tc.key, tc.path, w.Code, w.Header(), w.Body)
		}
	}
}
