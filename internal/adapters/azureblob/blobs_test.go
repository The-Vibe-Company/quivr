package azureblob

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

var _ content.RangeBlobReader = (*Store)(nil)

type storedVersion struct{ content.StoredVersion }

func (s storedVersion) Version(context.Context, string, string, string) (content.StoredVersion, error) {
	return s.StoredVersion, nil
}

func TestVersionRejectsCorruptAzureBlobBeforeCacheAdmission(t *testing.T) {
	const text = "genuine"
	manifest, err := json.Marshal(content.Manifest{Kind: "manifest", Parts: []content.Part{{
		Key: "body", Role: "body", Content: content.Text{Kind: "text", Text: text},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	var textGets atomic.Int32
	store, err := newStore(Config{Endpoint: "https://example.test", Container: "objects"}, emulatorCredential{},
		testRoundTripper(func(req *http.Request) (*http.Response, error) {
			data := string(manifest)
			if req.URL.Path == "/objects/text" {
				if textGets.Add(1) <= 2 {
					data = "forged!"
				} else {
					data = text
				}
			}
			return &http.Response{StatusCode: http.StatusOK, Request: req,
				Header: http.Header{"Content-Length": {strconv.Itoa(len(data))}}, Body: io.NopCloser(strings.NewReader(data))}, nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	v := content.StoredVersion{RecordID: "record", ID: "version", CorpusID: "corpus",
		TextBlob:     content.Blob{Key: "text", SHA256: content.Hash([]byte(text)), Size: int64(len(text))},
		ManifestBlob: content.Blob{Key: "manifest", SHA256: content.Hash(manifest), Size: int64(len(manifest))}}
	svc := content.Service{Versions: storedVersion{v}, Blobs: store, BlobCache: content.NewHydrationBlobCache(content.DefaultHydrationBlobCacheBytes)}
	scope := corpus.Scope{Organization: "org", Actions: []string{"content:read"}, Corpora: []string{"corpus"}}
	for range 2 {
		if got, err := svc.Version(t.Context(), scope, "record", "version"); !errors.Is(err, content.ErrArtifactCorrupt) || got.ID != "" {
			t.Fatalf("corrupt Azure response returned Version %q and error %v", got.ID, err)
		}
		if n := svc.BlobCache.Stats().Entries; n != 1 {
			t.Fatalf("cache holds %d blobs, want only the valid manifest", n)
		}
	}
	for range 2 {
		if got, err := svc.Version(t.Context(), scope, "record", "version"); err != nil || content.NormalizedText(got.Manifest) != text {
			t.Fatalf("verified retry returned Version %+v and error %v", got, err)
		}
	}
	if n := textGets.Load(); n != 3 {
		t.Fatalf("made %d text GETs, want two corrupt reads and one verified cache fill", n)
	}
}

func TestReadRangeVerifiesExactByteWindow(t *testing.T) {
	const key, body = "packed/text", "0123456789"
	store, err := newStore(Config{Endpoint: "https://example.test", Container: "objects"}, emulatorCredential{},
		testRoundTripper(func(req *http.Request) (*http.Response, error) {
			headers := http.Header{}
			data, status := "", http.StatusOK
			switch headerValue(req.Header, "x-ms-range") {
			case "bytes=2-5":
				data, status = body[2:6], http.StatusPartialContent
				headers.Set("Content-Length", "4")
				headers.Set("Content-Range", "bytes 2-5/10")
			case "bytes=2-4":
				data, status = body[2:5], http.StatusPartialContent
				headers.Set("Content-Length", "3")
				headers.Set("Content-Range", "bytes 3-5/10")
			}
			return &http.Response{StatusCode: status, Header: headers, Body: io.NopCloser(strings.NewReader(data)), Request: req}, nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	stream, err := store.ReadRange(t.Context(), key, 2, 4)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(stream)
	stream.Close()
	if err != nil || string(data) != "2345" {
		t.Fatalf("ReadRange returned %q, %v; want %q", data, err, "2345")
	}
	if stream, err := store.ReadRange(t.Context(), key, 2, 3); err == nil {
		if stream != nil {
			stream.Close()
		}
		t.Fatal("ReadRange accepted a response for a different byte range")
	}
}
