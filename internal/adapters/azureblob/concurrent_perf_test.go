package azureblob

import (
	"crypto/md5"
	"encoding/base64"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

// TestConcurrentPutsShareCreateOnlyConditions runs many create-only writes
// through one store at once. The shared access conditions are read-only request
// input; -race fails if the SDK mutates them between concurrent writers.
func TestConcurrentPutsShareCreateOnlyConditions(t *testing.T) {
	data := []byte("<record/>")
	checksum := md5.Sum(data)
	store, err := newStore(Config{Endpoint: "https://account.blob.example", Container: "objects"}, emulatorCredential{},
		testRoundTripper(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusCreated,
				Header:     http.Header{"Content-Md5": {base64.StdEncoding.EncodeToString(checksum[:])}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	digest := content.Hash(data)
	blob := content.VerifiedBlob{MediaType: "application/xml", Blob: content.Blob{
		Key: "organization/attachments/" + digest, Size: int64(len(data)), SHA256: digest,
	}}
	const writers = 16
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := store.PutVerifiedAttachment(t.Context(), blob, data); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}
