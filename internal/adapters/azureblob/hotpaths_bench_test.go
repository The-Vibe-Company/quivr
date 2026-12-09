package azureblob

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

const benchmarkDelegationXML = `<UserDelegationKey>
<SignedOid>00000000-0000-0000-0000-000000000001</SignedOid>
<SignedTid>00000000-0000-0000-0000-000000000002</SignedTid>
<SignedStart>2026-01-01T00:00:00Z</SignedStart>
<SignedExpiry>2099-01-01T00:00:00Z</SignedExpiry>
<SignedService>b</SignedService>
<SignedVersion>2025-11-05</SignedVersion>
<Value>AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=</Value>
</UserDelegationKey>`

// BenchmarkAdapterHotPaths isolates adapter and SDK costs from network latency.
func BenchmarkAdapterHotPaths(b *testing.B) {
	const key = "thumbnails/a photo+%#雪.webp"
	thumbnail := strings.Repeat("x", 64<<10)
	rangeData := thumbnail[:32<<10]
	transport := testRoundTripper(func(req *http.Request) (*http.Response, error) {
		data, status := thumbnail, http.StatusOK
		headers := http.Header{"Content-Length": {"65536"}}
		switch {
		case req.Method == http.MethodPost:
			data = benchmarkDelegationXML
			headers = http.Header{"Content-Type": {"application/xml"}}
		case headerValue(req.Header, "x-ms-range") != "":
			data, status = rangeData, http.StatusPartialContent
			headers = http.Header{"Content-Length": {"32768"}, "Content-Range": {"bytes 32768-65535/65536"}}
		}
		return &http.Response{StatusCode: status, Header: headers, Body: io.NopCloser(strings.NewReader(data)), Request: req}, nil
	})
	newBenchmarkStore := func(b *testing.B) *Store {
		store, err := newStore(Config{Endpoint: "https://account.blob.example", Container: "objects"}, emulatorCredential{}, transport)
		if err != nil {
			b.Fatal(err)
		}
		return store
	}
	store := newBenchmarkStore(b)
	ctx := b.Context()
	sign := func(store *Store) error {
		_, _, err := store.PresignGet(ctx, key, time.Minute)
		return err
	}
	if err := sign(store); err != nil {
		b.Fatal(err)
	}

	b.Run("PresignGetSerial", func(b *testing.B) {
		for b.Loop() {
			if err := sign(store); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("PresignGetParallel", func(b *testing.B) {
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if err := sign(store); err != nil {
					b.Error(err)
					return
				}
			}
		})
	})
	b.Run("PresignGetCold", func(b *testing.B) {
		for b.Loop() {
			if err := sign(newBenchmarkStore(b)); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("ReadThumbnail", func(b *testing.B) {
		for b.Loop() {
			data, err := store.ReadThumbnail(ctx, key, 128<<10)
			if err != nil || len(data) != len(thumbnail) {
				b.Fatalf("thumbnail len=%d err=%v", len(data), err)
			}
		}
	})
	b.Run("ReadRange", func(b *testing.B) {
		for b.Loop() {
			body, err := store.ReadRange(ctx, key, 32<<10, 32<<10)
			if err != nil {
				b.Fatal(err)
			}
			if err := body.Close(); err != nil {
				b.Fatal(err)
			}
		}
	})
}
