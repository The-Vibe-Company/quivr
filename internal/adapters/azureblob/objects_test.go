package azureblob

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestReadThumbnailSizeLimit(t *testing.T) {
	for _, tc := range []struct {
		name, length, body string
		wantErr            bool
	}{
		{name: "exact limit", length: "4", body: "abcd"},
		{name: "empty", length: "0"},
		{name: "unknown length", body: "abcd"},
		{name: "declared oversize", length: "5", body: "abcde", wantErr: true},
		{name: "unknown oversize", body: "abcde", wantErr: true},
		{name: "underreported within limit", length: "2", body: "abcd"},
		{name: "underreported oversize", length: "2", body: "abcde", wantErr: true},
		{name: "byte past the limit", length: "4", body: "abcde", wantErr: true},
		{name: "truncated response", length: "4", body: "abc", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := newStore(Config{Endpoint: "https://account.blob.example", Container: "objects"}, emulatorCredential{},
				testRoundTripper(func(req *http.Request) (*http.Response, error) {
					headers := http.Header{}
					if tc.length != "" {
						headers.Set("Content-Length", tc.length)
					}
					return &http.Response{
						StatusCode: http.StatusOK, Header: headers,
						Body: io.NopCloser(strings.NewReader(tc.body)), Request: req,
					}, nil
				}))
			if err != nil {
				t.Fatal(err)
			}
			data, err := store.ReadThumbnail(t.Context(), "thumbnail", 4)
			if tc.wantErr {
				if err == nil || data != nil {
					t.Fatalf("ReadThumbnail returned (%q, %v), want error and no bytes", data, err)
				}
			} else if err != nil || string(data) != tc.body {
				t.Fatalf("ReadThumbnail returned (%q, %v), want (%q, nil)", data, err, tc.body)
			}
		})
	}
}
