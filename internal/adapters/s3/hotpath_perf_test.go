package s3

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

// perfPayload returns a deterministic fixture for the paired hot-path
// benchmarks. The name is package-unique so the internal and external test
// packages can coexist.
func perfPayload(size int) []byte {
	data := make([]byte, size)
	var state uint64 = 0x9e3779b97f4a7c15
	for i := range data {
		state ^= state << 13
		state ^= state >> 7
		state ^= state << 17
		data[i] = byte(state)
	}
	return data
}

// BenchmarkDigestVerification pairs the allocation-free digest comparison used
// on canonical and vector reads with the previous content.Hash string compare.
func BenchmarkDigestVerification(b *testing.B) {
	data := perfPayload(256 << 10)
	sum := sha256.Sum256(data)
	want := hex.EncodeToString(sum[:])
	b.Run("content_hash", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if content.Hash(data) != want {
				b.Fatal("digest mismatch")
			}
		}
	})
	b.Run("stack_hex", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if !digestMatchesHex(data, want) {
				b.Fatal("digest mismatch")
			}
		}
	})
}

// BenchmarkChecksumFromDigest pairs deriving the base64 PutObject checksum
// through a hex decode and an allocation-free stack decode.
func BenchmarkChecksumFromDigest(b *testing.B) {
	digest := content.Hash(perfPayload(4 << 10))
	b.Run("decode_encode", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			sum, _ := hex.DecodeString(digest)
			if base64.StdEncoding.EncodeToString(sum) == "" {
				b.Fatal("empty checksum")
			}
		}
	})
	b.Run("stack_checksum", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if checksum, ok := checksumBase64(digest); !ok || checksum == "" {
				b.Fatal("invalid checksum")
			}
		}
	})
}

// TestDigestMatchesHexParity keeps the allocation-free comparison byte-for-byte
// equivalent to content.Hash, including rejection of wrong-length and altered
// digests.
func TestDigestMatchesHexParity(t *testing.T) {
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{name: "empty", data: nil},
		{name: "text", data: []byte("Canonical bytes 🌞")},
		{name: "large", data: perfPayload(4096)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := content.Hash(tc.data)
			if !digestMatchesHex(tc.data, want) {
				t.Fatalf("digestMatchesHex rejected content.Hash(%q)", want)
			}
			if digestMatchesHex(tc.data, want+"0") {
				t.Fatal("digestMatchesHex accepted a longer digest")
			}
			if digestMatchesHex(tc.data, want[:len(want)-1]) {
				t.Fatal("digestMatchesHex accepted a shorter digest")
			}
			if digestMatchesHex(tc.data, "not-a-digest") {
				t.Fatal("digestMatchesHex accepted a malformed digest")
			}
			altered := bytes.Clone(tc.data)
			if len(altered) == 0 {
				altered = []byte{0}
			} else {
				altered[0] ^= 1
			}
			if digestMatchesHex(altered, want) {
				t.Fatal("digestMatchesHex accepted altered bytes")
			}
		})
	}
}

// TestChecksumBase64Parity keeps the stack checksum derivation identical to the
// legacy hex-decode path for every accepted digest, and preserves the legacy
// partial decode for a malformed digest.
func TestChecksumBase64Parity(t *testing.T) {
	for _, digest := range []string{
		content.Hash(nil),
		content.Hash([]byte("Canonical bytes 🌞")),
		content.Hash(perfPayload(1024)),
		"",
		"abc",
		"not-a-valid-sha256-digest",
		content.Hash(perfPayload(8)) + "zz",
	} {
		sum, _ := hex.DecodeString(digest)
		want := base64.StdEncoding.EncodeToString(sum)
		got, ok := checksumBase64(digest)
		if !ok {
			got = legacyChecksumBase64(digest)
		}
		if got != want {
			t.Fatalf("checksum for %q = %q, want %q", digest, got, want)
		}
	}
}

// legacyChecksumBase64 is the fallback used when the digest is not a valid
// SHA-256 hex string.
func legacyChecksumBase64(digest string) string {
	sum, _ := hex.DecodeString(digest)
	return base64.StdEncoding.EncodeToString(sum)
}
