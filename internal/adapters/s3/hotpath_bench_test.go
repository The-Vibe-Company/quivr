package s3_test

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"
)

func BenchmarkPresignGet(b *testing.B) {
	for _, mode := range []string{"serial", "parallel"} {
		b.Run(mode, func(b *testing.B) {
			fake := newFakeS3(b)
			store := fake.store()
			ctx := context.Background()
			sign := func() error {
				_, _, err := store.PresignGet(ctx, "objects/image with spaces.webp", time.Minute)
				return err
			}
			if err := sign(); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			if mode == "parallel" {
				b.RunParallel(func(pb *testing.PB) {
					for pb.Next() {
						if err := sign(); err != nil {
							b.Error(err)
							return
						}
					}
				})
			} else {
				for range b.N {
					if err := sign(); err != nil {
						b.Fatal(err)
					}
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(fake.requests.Load())/float64(b.N), "requests/op")
		})
	}
}

func BenchmarkReadThumbnail(b *testing.B) {
	fake := newFakeS3(b)
	store := fake.store()
	const key, size = "thumbnail.webp", 64 << 10
	fake.set(key, benchPayload(size))
	read := func() {
		got, err := store.ReadThumbnail(context.Background(), key, 256<<10)
		if err != nil || len(got) != size {
			b.Fatalf("thumbnail length = %d, error = %v", len(got), err)
		}
	}
	read()
	before := fake.requests.Load()
	b.SetBytes(size)
	b.ReportAllocs()
	for b.Loop() {
		read()
	}
	b.ReportMetric(float64(fake.requests.Load()-before)/float64(b.N), "requests/op")
}

func BenchmarkReadRange(b *testing.B) {
	fake := newFakeS3(b)
	store := fake.store()
	const key, offset, count = "audio.wav", 4096, 4096
	fake.set(key, benchPayload(16<<10))
	fake.onGet = func(w http.ResponseWriter, _ string, data []byte, _ bool) bool {
		w.Header().Set("Content-Length", "4096")
		w.Header().Set("Content-Range", "bytes 4096-8191/16384")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(data[offset : offset+count])
		return true
	}
	read := func() {
		body, err := store.ReadRange(context.Background(), key, offset, count)
		if err != nil {
			b.Fatal(err)
		}
		n, err := io.Copy(io.Discard, body)
		closeErr := body.Close()
		if err != nil || closeErr != nil || n != count {
			b.Fatalf("range length = %d, read error = %v, close error = %v", n, err, closeErr)
		}
	}
	read()
	before := fake.requests.Load()
	b.SetBytes(count)
	b.ReportAllocs()
	for b.Loop() {
		read()
	}
	b.ReportMetric(float64(fake.requests.Load()-before)/float64(b.N), "requests/op")
}
