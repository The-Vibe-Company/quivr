package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// simS3 serves a deterministic bucket with optional per-key latency, gated
// responses and injected failures, without holding its state lock across I/O.
type simS3 struct {
	mu       sync.Mutex
	objects  map[string]fakeObj
	listHits int
	getHits  map[string]int
	delay    func(string) time.Duration
	block    func(string) <-chan struct{}
	fail     map[string]int
}

func newSimS3(objs ...fakeObj) *simS3 {
	s := &simS3{objects: map[string]fakeObj{}, getHits: map[string]int{}}
	for _, obj := range objs {
		s.objects[obj.Key] = obj
	}
	return s
}

func (s *simS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("list-type") == "2" {
		s.mu.Lock()
		s.listHits++
		prefix, startAfter := q.Get("prefix"), q.Get("start-after")
		keys := make([]string, 0, len(s.objects))
		for k := range s.objects {
			if strings.HasPrefix(k, prefix) && (startAfter == "" || k > startAfter) {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		var b strings.Builder
		b.WriteString(`<ListBucketResult><IsTruncated>false</IsTruncated>`)
		for _, k := range keys {
			o := s.objects[k]
			fmt.Fprintf(&b, `<Contents><Key>%s</Key><LastModified>%s</LastModified><ETag>%s</ETag><Size>%d</Size></Contents>`,
				o.Key, o.LastModified.UTC().Format(time.RFC3339Nano), strings.ReplaceAll(o.ETag, `"`, `&quot;`), len(o.Body))
		}
		b.WriteString(`</ListBucketResult>`)
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, b.String())
		return
	}
	trimmed := strings.TrimPrefix(r.URL.Path, "/")
	_, key, ok := strings.Cut(trimmed, "/")
	if !ok {
		http.NotFound(w, r)
		return
	}
	if s.block != nil {
		gate := s.block(key)
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
	}
	if s.delay != nil {
		timer := time.NewTimer(s.delay(key))
		select {
		case <-timer.C:
		case <-r.Context().Done():
			timer.Stop()
			return
		}
	}
	s.mu.Lock()
	if status := s.fail[key]; status != 0 {
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `<Error><Code>InternalError</Code><Message>failed</Message></Error>`)
		return
	}
	o, exists := s.objects[key]
	if !exists {
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `<Error><Code>NoSuchKey</Code><Message>missing</Message></Error>`)
		return
	}
	if ifMatch := r.Header.Get("If-Match"); ifMatch != "" && ifMatch != o.ETag {
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusPreconditionFailed)
		_, _ = io.WriteString(w, `<Error><Code>PreconditionFailed</Code><Message>changed</Message></Error>`)
		return
	}
	s.getHits[key]++
	s.mu.Unlock()
	if o.ContentType != "" {
		w.Header().Set("Content-Type", o.ContentType)
	}
	w.Header().Set("ETag", o.ETag)
	_, _ = w.Write(o.Body)
}

func simObjects(prefix string, n int) []fakeObj {
	t0 := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	objs := make([]fakeObj, 0, n)
	for i := 0; i < n; i++ {
		key := fmt.Sprintf("%s%02d.txt", prefix, i)
		objs = append(objs, fakeObj{
			Key:          key,
			ETag:         fmt.Sprintf(`"e%d"`, i),
			LastModified: t0.Add(time.Duration(i) * time.Second),
			ContentType:  "text/plain",
			Body:         []byte(fmt.Sprintf("body-%02d", i)),
		})
	}
	return objs
}

func simRequest(tb testing.TB, endpoint string, concurrency int) *quivrplugin.FetchRequest {
	tb.Helper()
	cfg, err := json.Marshal(map[string]any{
		"bucket":      "demo",
		"prefix":      "feed/",
		"region":      "us-east-1",
		"endpoint":    endpoint,
		"batch_size":  100,
		"concurrency": concurrency,
	})
	if err != nil {
		tb.Fatal(err)
	}
	var cred quivrplugin.Credential
	if err := json.Unmarshal([]byte(`{"access_key_id":"test-key","secret_access_key":"test-secret"}`), &cred); err != nil {
		tb.Fatal(err)
	}
	req := &quivrplugin.FetchRequest{OrganizationID: "org-1", Credential: cred, Checkpoint: json.RawMessage("null")}
	req.Connector.ID, req.Connector.Kind, req.Connector.Config = "inst-parallel", Kind, cfg
	return req
}

// Later objects complete before earlier ones, but items and checkpoint stay in
// listing order.
func TestParallelFetchPreservesListingOrderUnderJitter(t *testing.T) {
	const n = 24
	s3 := newSimS3(simObjects("feed/", n)...)
	s3.delay = func(key string) time.Duration {
		var i int
		_, _ = fmt.Sscanf(key, "feed/%02d.txt", &i)
		return time.Duration(n-i) * 300 * time.Microsecond
	}
	srv := httptest.NewServer(s3)
	defer srv.Close()

	conn := NewPrefixConnector()
	defer conn.Close()
	page, err := conn.Fetch(context.Background(), simRequest(t, srv.URL, 8))
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(page.Items) != n || page.More {
		t.Fatalf("items=%d more=%v, want %d false", len(page.Items), page.More, n)
	}
	for i, item := range page.Items {
		wantKey := fmt.Sprintf("%02d.txt", i)
		if item.RecordKey != wantKey || item.SourcePosition != strconv.Itoa(i+1) {
			t.Fatalf("item %d = key %q position %q, want %q %d", i, item.RecordKey, item.SourcePosition, wantKey, i+1)
		}
		if len(item.Attachments) != 1 || item.Attachments[0].SHA256 == "" || item.Attachments[0].SizeBytes == nil ||
			*item.Attachments[0].SizeBytes != int64(len(fmt.Sprintf("body-%02d", i))) {
			t.Fatalf("item %d attachments = %+v", i, item.Attachments)
		}
	}
	if cp, ok := page.Checkpoint.(checkpoint); !ok || cp.LastKey != fmt.Sprintf("feed/%02d.txt", n-1) || cp.ObjectsDone != n {
		t.Fatalf("checkpoint = %+v", page.Checkpoint)
	}
}

func TestParallelFetchCancellationStopsPrefetch(t *testing.T) {
	gate := make(chan struct{})
	started := make(chan string, 16)
	s3 := newSimS3(simObjects("feed/", 12)...)
	s3.block = func(key string) <-chan struct{} {
		started <- key
		return gate
	}
	srv := httptest.NewServer(s3)
	defer srv.Close()

	conn := NewPrefixConnector()
	defer conn.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := conn.Fetch(ctx, simRequest(t, srv.URL, 4))
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("no GetObject started")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "prefix_cancelled") {
			t.Fatalf("cancelled Fetch error = %v, want prefix_cancelled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Fetch did not return after cancellation")
	}
	close(gate)
}

func TestParallelFetchPropagatesObjectError(t *testing.T) {
	s3 := newSimS3(simObjects("feed/", 12)...)
	s3.fail = map[string]int{"feed/03.txt": http.StatusInternalServerError}
	srv := httptest.NewServer(s3)
	defer srv.Close()

	conn := NewPrefixConnector()
	defer conn.Close()
	page, err := conn.Fetch(context.Background(), simRequest(t, srv.URL, 6))
	if err == nil || !strings.Contains(err.Error(), "storage_unavailable") {
		t.Fatalf("Fetch = %+v, %v; want storage_unavailable", page, err)
	}
}

func benchmarkFetch(b *testing.B, concurrency int) {
	const n = 32
	s3 := newSimS3(simObjects("feed/", n)...)
	s3.delay = func(string) time.Duration { return 2 * time.Millisecond }
	srv := httptest.NewServer(s3)
	defer srv.Close()

	conn := NewPrefixConnector()
	defer conn.Close()
	req := simRequest(b, srv.URL, concurrency)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req.Checkpoint = json.RawMessage("null")
		page, err := conn.Fetch(context.Background(), req)
		if err != nil {
			b.Fatalf("Fetch: %v", err)
		}
		if len(page.Items) != n {
			b.Fatalf("items = %d, want %d", len(page.Items), n)
		}
	}
}

func BenchmarkFetchSequential(b *testing.B) { benchmarkFetch(b, 1) }
func BenchmarkFetchParallel(b *testing.B)   { benchmarkFetch(b, 16) }
