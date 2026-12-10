package azureblob

import (
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

// BenchmarkDigestValidation pairs validating a SHA-256 hex string by decoding
// it with decoding skipped altogether on the presign path.
func BenchmarkDigestValidation(b *testing.B) {
	const digest = "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"
	b.Run("hex_decode", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			sum, err := hex.DecodeString(digest)
			if err != nil || len(sum) != 32 {
				b.Fatal("digest rejected")
			}
		}
	})
	b.Run("valid_hex", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if !validSHA256Hex(digest) {
				b.Fatal("digest rejected")
			}
		}
	})
}

// BenchmarkPutVerifiedAttachment measures the create-only write path: digest
// validation, the shared access conditions and the checksum-acknowledged PUT.
func BenchmarkPutVerifiedAttachment(b *testing.B) {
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
		b.Fatal(err)
	}
	digest := content.Hash(data)
	blob := content.VerifiedBlob{MediaType: "application/xml", Blob: content.Blob{
		Key: "organization/attachments/" + digest, Size: int64(len(data)), SHA256: digest,
	}}
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		if err := store.PutVerifiedAttachment(ctx, blob, data); err != nil {
			b.Fatal(err)
		}
	}
}

// TestValidSHA256HexParity keeps the allocation-free validation equivalent to a
// 32-byte hex decode, including case handling and malformed inputs.
func TestValidSHA256HexParity(t *testing.T) {
	for _, tc := range []struct {
		digest string
		valid  bool
	}{
		{digest: "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08", valid: true},
		{digest: "9F86D081884C7D659A2FEAA0C55AD015A3BF4F1B2B0B822CD15D6C15B0F00A08", valid: true},
		{digest: "", valid: false},
		{digest: "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a0", valid: false},
		{digest: "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a080", valid: false},
		{digest: "zz86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08", valid: false},
		{digest: "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a0g", valid: false},
	} {
		sum, err := hex.DecodeString(tc.digest)
		want := err == nil && len(sum) == 32
		if got := validSHA256Hex(tc.digest); got != want || got != tc.valid {
			t.Fatalf("validSHA256Hex(%q) = %t, want %t (decode valid=%t)", tc.digest, got, tc.valid, want)
		}
	}
}
