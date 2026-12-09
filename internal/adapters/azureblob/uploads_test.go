package azureblob

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/sas"
)

func TestPresignGetMatchesSDKURL(t *testing.T) {
	for _, endpoint := range []string{"https://account.blob.example/", "https://account.blob.example:8443/%2f"} {
		t.Run(endpoint, func(t *testing.T) {
			var requests atomic.Int32
			store, err := newStore(Config{Endpoint: endpoint, Container: "objects"}, emulatorCredential{},
				testRoundTripper(func(req *http.Request) (*http.Response, error) {
					requests.Add(1)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/xml"}},
						Body:       io.NopCloser(strings.NewReader(benchmarkDelegationXML)),
						Request:    req,
					}, nil
				}))
			if err != nil {
				t.Fatal(err)
			}

			t.Run("keys", func(t *testing.T) {
				for _, key := range []string{
					"dir/nested/file", "a photo.webp", "café/雪", "percent%2F", "a+b", "fragment#",
					"/leading//trailing/", ".", "..", "reserved?&=:@;,$[]", "thumbnails/a photo+%#雪.webp",
				} {
					t.Run(key, func(t *testing.T) {
						t.Parallel()
						got, expires, err := store.PresignGet(t.Context(), key, time.Minute)
						if err != nil {
							t.Fatal(err)
						}
						credential, err := store.signingCredential(t.Context(), expires)
						if err != nil {
							t.Fatal(err)
						}
						query, err := (sas.BlobSignatureValues{
							Protocol: sas.ProtocolHTTPS, ExpiryTime: expires, Permissions: "r",
							ContainerName: "objects", BlobName: key,
						}).SignWithUserDelegation(credential)
						if err != nil {
							t.Fatal(err)
						}
						want, err := url.Parse(store.container.NewBlobClient(key).URL())
						if err != nil {
							t.Fatal(err)
						}
						want.RawQuery = query.Encode()
						if got != want.String() {
							t.Fatalf("SAS URL = %q, want %q", got, want)
						}
					})
				}
			})
			if got := requests.Load(); got != 1 {
				t.Fatalf("concurrent signers fetched %d delegation keys, want 1", got)
			}
		})
	}
}
