package plugin

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func credentialFor(t testing.TB, id, secret string) quivrplugin.Credential {
	t.Helper()
	var cred quivrplugin.Credential
	raw, _ := json.Marshal(map[string]string{"access_key_id": id, "secret_access_key": secret})
	if err := json.Unmarshal(raw, &cred); err != nil {
		t.Fatal(err)
	}
	return cred
}

func TestClientPoolReuseEvictionAndClose(t *testing.T) {
	pool := newClientPool(2)
	cfg := archiveConfig{Region: "us-east-1", Endpoint: "http://a.invalid"}
	a := storageSecret{AccessKeyID: "reader-a", SecretAccessKey: "secret-a"}
	b := storageSecret{AccessKeyID: "reader-b", SecretAccessKey: "secret-a"}
	c1, _ := pool.get(cfg, a)
	if c2, _ := pool.get(cfg, a); c2 != c1 {
		t.Fatal("identical endpoint, region and credential did not reuse the client")
	}
	if cb, _ := pool.get(cfg, b); cb == c1 {
		t.Fatal("a different access key shared a client")
	}
	if cs, _ := pool.get(cfg, storageSecret{AccessKeyID: "reader-a", SecretAccessKey: "secret-a", SessionToken: "t"}); cs == c1 {
		t.Fatal("a different session token shared a client")
	}
	if pool.len() != 2 {
		t.Fatalf("pool exceeded bound: %d", pool.len())
	}
	// reader-a was least recently used when the token client arrived, so it
	// was evicted while the newer reader-b client survives.
	if cb2, _ := pool.get(cfg, b); cb2 == nil || pool.len() != 2 {
		t.Fatal("eviction did not hold the bound")
	}
	if ca, _ := pool.get(cfg, a); ca == c1 {
		t.Fatal("least recently used client was not evicted")
	}
	other := archiveConfig{Region: "eu-west-1", Endpoint: "http://a.invalid"}
	if cr, _ := pool.get(other, a); cr == c1 {
		t.Fatal("a different region shared a client")
	}
	// A shrunken bound is restored by the eviction loop, not one step at a time.
	pool.mu.Lock()
	pool.max = 1
	pool.mu.Unlock()
	pool.get(cfg, storageSecret{AccessKeyID: "reader-c", SecretAccessKey: "s"})
	if pool.len() != 1 {
		t.Fatalf("eviction loop left %d clients", pool.len())
	}
	// Keys are salted MACs: neither the raw secret nor its plain digest appears.
	k := pool.key(cfg, a)
	plain := sha256.Sum256([]byte(a.SecretAccessKey))
	if bytes.Contains(k[:], []byte(a.SecretAccessKey)) || k == plain || k == newClientPool(2).key(cfg, a) {
		t.Fatal("pool key is derivable from the credential alone")
	}
	pool.close()
	if pool.len() != 0 {
		t.Fatal("close retained clients")
	}
}

// Two credentials against one endpoint must each sign with their own key
// even though their clients are pooled on the same connector.
func TestPooledClientsKeepCredentialIsolation(t *testing.T) {
	srv := objectServer(t, syntheticTar(t, "folder/001.xml"))
	handler := srv.Config.Handler
	var mu sync.Mutex
	seen := map[string]int{}
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		_, rest, _ := strings.Cut(auth, "Credential=")
		id, _, _ := strings.Cut(rest, "/")
		mu.Lock()
		seen[id]++
		mu.Unlock()
		if strings.Contains(auth, "secret") {
			t.Error("secret material reached the request")
		}
		handler.ServeHTTP(w, r)
	})
	source := NewArchiveConnector()
	for _, id := range []string{"reader-a", "reader-b", "reader-a"} {
		req := fetchRequest(t, srv.URL, nil, "")
		req.Credential = credentialFor(t, id, "secret-"+id)
		if _, err := source.CheckCredential(context.Background(), &quivrplugin.CredentialRequest{Connector: req.Connector, Credential: req.Credential}); err != nil {
			t.Fatal(err)
		}
	}
	if got := source.clients.len(); got != 2 {
		t.Fatalf("want one pooled client per credential, got %d", got)
	}
	mu.Lock()
	if seen["reader-a"] != 2 || seen["reader-b"] != 1 || len(seen) != 2 {
		t.Fatalf("requests signed with the wrong credential: %v", seen)
	}
	mu.Unlock()
	source.Close()
	if source.clients.len() != 0 {
		t.Fatal("Close retained pooled clients")
	}
}

type errAfter struct {
	r   io.Reader
	err error
}

func (e *errAfter) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err == io.EOF {
		return n, e.err
	}
	return n, err
}

func TestReadMemberExactSize(t *testing.T) {
	payload := bytes.Repeat([]byte("x"), 70000)
	got, err := readMember(bytes.NewReader(payload), int64(len(payload)))
	if err != nil || !bytes.Equal(got, payload) || cap(got) != len(payload) {
		t.Fatalf("exact read: len=%d cap=%d err=%v", len(got), cap(got), err)
	}
	for name, size := range map[string]int64{"short": int64(len(payload)) + 1, "long": int64(len(payload)) - 1} {
		_, err := readMember(bytes.NewReader(payload), size)
		var classified *quivrplugin.Error
		if !errors.As(err, &classified) || classified.Code != "member_size_mismatch" {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// Decoder failures keep their own classification.
	_, err = readMember(&errAfter{bytes.NewReader(payload[:10]), io.ErrUnexpectedEOF}, int64(len(payload)))
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated decoder: %v", err)
	}
	_, err = readMember(&errAfter{bytes.NewReader(payload), zip.ErrChecksum}, int64(len(payload)))
	if !errors.Is(err, zip.ErrChecksum) {
		t.Fatalf("checksum at EOF: %v", err)
	}
	if _, err = readMember(bytes.NewReader(nil), maxMemberBytes+1); err == nil {
		t.Fatal("oversized declaration allocated")
	}
}

// A ZIP member with a corrupted CRC must still fail: the one-byte probe is
// what drives archive/zip's EOF checksum verification.
func TestReadMemberVerifiesZipChecksum(t *testing.T) {
	data := syntheticZip(t, "item.xml")
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	zr.File[0].CRC32 ^= 1
	body, err := zr.File[0].Open()
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	if _, err = readMember(body, int64(zr.File[0].UncompressedSize64)); !errors.Is(err, zip.ErrChecksum) {
		t.Fatalf("corrupt CRC accepted: %v", err)
	}
}

// largeDirectoryZip has a central directory well beyond one 1 MiB window.
func largeDirectoryZip(t testing.TB, entries int) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	pad := strings.Repeat("d", 150)
	for i := range entries {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: fmt.Sprintf("%s/%06d.xml", pad, i), Method: zip.Store})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte("<i/>"))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func rangeCountingStore(t testing.TB, data []byte) (*storage, object, *atomic.Int64) {
	t.Helper()
	srv := httptest.NewServer(nil)
	t.Cleanup(srv.Close)
	var ranges atomic.Int64
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-Match") != `"immutable"` {
			w.WriteHeader(412)
			return
		}
		ranges.Add(1)
		var lo, hi int
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &lo, &hi); err != nil || hi >= len(data) || lo > hi {
			w.WriteHeader(416)
			return
		}
		w.Header().Set("ETag", `"immutable"`)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", lo, hi, len(data)))
		w.Header().Set("Content-Length", fmt.Sprint(hi-lo+1))
		w.WriteHeader(206)
		_, _ = w.Write(data[lo : hi+1])
	})
	cfg := archiveConfig{Bucket: "archive", Region: "us-east-1", Endpoint: srv.URL}
	pool := newClientPool(1)
	t.Cleanup(pool.close)
	store, err := newStorage(pool, cfg, credentialFor(t, "synthetic-reader", "synthetic-secret"))
	if err != nil {
		t.Fatal(err)
	}
	return store, object{Key: "inbox/large.zip", ETag: `"immutable"`, Size: int64(len(data))}, &ranges
}

func openZipRanges(t testing.TB, store *storage, obj object, budget int64) *zip.Reader {
	remote := &rangeReader{ctx: context.Background(), s: store, obj: obj, count: new(atomic.Int64), pinBudget: budget}
	zr, err := loadZipDirectory(remote, obj.Size)
	if err != nil {
		t.Fatal(err)
	}
	if remote.pinned != nil || remote.pinnedLen != 0 {
		t.Fatal("pinned directory bytes outlived the open")
	}
	return zr
}

func TestZipOpenServesDirectoryFromPinnedRanges(t *testing.T) {
	data := largeDirectoryZip(t, 12000)
	store, obj, ranges := rangeCountingStore(t, data)
	openZipRanges(t, store, obj, 0)
	before := ranges.Swap(0)
	zr := openZipRanges(t, store, obj, maxPinnedZipBytes)
	after := ranges.Load()
	if len(zr.File) != 12000 {
		t.Fatalf("files: %d", len(zr.File))
	}
	if after != 2 || after*2 > before {
		t.Fatalf("ZIP open ranged GETs: uncached=%d pinned=%d", before, after)
	}
	// Strict Content-Range and ETag checks still apply to every fetch.
	stale := obj
	stale.ETag = `"other"`
	remote := &rangeReader{ctx: context.Background(), s: store, obj: stale, count: new(atomic.Int64), pinBudget: maxPinnedZipBytes}
	if _, err := loadZipDirectory(remote, obj.Size); err == nil {
		t.Fatal("ETag mismatch opened the archive")
	}
	wrongSize := obj
	wrongSize.Size--
	remote = &rangeReader{ctx: context.Background(), s: store, obj: wrongSize, count: new(atomic.Int64), pinBudget: maxPinnedZipBytes}
	var classified *quivrplugin.Error
	if _, err := loadZipDirectory(remote, wrongSize.Size); !errors.As(err, &classified) || classified.Code != "archive_range_unsupported" {
		t.Fatalf("Content-Range mismatch: %v", err)
	}
}

func TestRangePinBudgetIsBounded(t *testing.T) {
	r := &rangeReader{pinBudget: 10}
	r.pin(0, make([]byte, 6), false)
	r.pin(6, make([]byte, 6), true)
	if r.pinnedLen != 6 || len(r.pinned) != 1 {
		t.Fatalf("budget exceeded: %d bytes in %d spans", r.pinnedLen, len(r.pinned))
	}
	r.unpin()
	r.pin(0, make([]byte, 1), false)
	if r.pinned != nil {
		t.Fatal("pinning continued after release")
	}
}

// Paired benchmarks: each sub-benchmark pair runs the previous strategy
// beside the new one in the same binary on the same input.

func BenchmarkStorageClient(b *testing.B) {
	srv := objectServer(b, nil, "inbox/a.tar.gz")
	cfg := archiveConfig{Bucket: "archive", Region: "us-east-1", Endpoint: srv.URL}
	cred := credentialFor(b, "synthetic-reader", "synthetic-secret")
	run := func(b *testing.B, pool *clientPool) {
		b.ReportAllocs()
		for b.Loop() {
			store, err := newStorage(pool, cfg, cred)
			if err != nil {
				b.Fatal(err)
			}
			if _, err := store.head(context.Background(), "inbox/a.tar.gz", `"immutable"`); err != nil {
				b.Fatal(err)
			}
			store.close()
		}
	}
	b.Run("fresh", func(b *testing.B) { run(b, nil) })
	b.Run("pooled", func(b *testing.B) { pool := newClientPool(maxPooledClients); defer pool.close(); run(b, pool) })
}

func BenchmarkReadMember(b *testing.B) {
	payload := make([]byte, 8<<20)
	_, _ = rand.New(rand.NewSource(1)).Read(payload)
	size := int64(len(payload))
	b.Run("readall", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(size)
		for b.Loop() {
			data, err := io.ReadAll(io.LimitReader(bytes.NewReader(payload), maxMemberBytes+1))
			if err != nil || int64(len(data)) != size {
				b.Fatal(err)
			}
		}
	})
	b.Run("exact", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(size)
		for b.Loop() {
			if _, err := readMember(bytes.NewReader(payload), size); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkZipOpen(b *testing.B) {
	data := largeDirectoryZip(b, 12000)
	store, obj, ranges := rangeCountingStore(b, data)
	run := func(b *testing.B, budget int64) {
		ranges.Store(0)
		b.ReportAllocs()
		for b.Loop() {
			openZipRanges(b, store, obj, budget)
		}
		b.ReportMetric(float64(ranges.Load())/float64(b.N), "rangeGETs/op")
	}
	b.Run("uncached", func(b *testing.B) { run(b, 0) })
	b.Run("pinned", func(b *testing.B) { run(b, maxPinnedZipBytes) })
}
