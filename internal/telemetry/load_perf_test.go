package telemetry_test

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/telemetry"
)

func TestHTTPMethodNormalization(t *testing.T) {
	wantMethods := []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS", "CONNECT", "TRACE"}
	gotMethods := telemetry.HTTPMethods()
	if !slices.Equal(gotMethods, wantMethods) {
		t.Fatalf("HTTPMethods() = %v, want %v", gotMethods, wantMethods)
	}
	// Mutating the returned slice must not affect future calls.
	gotMethods[0] = "MUTATED"
	if got := telemetry.HTTPMethods()[0]; got != "GET" {
		t.Fatalf("HTTPMethods()[0] after mutation = %q, want GET", got)
	}

	for _, m := range wantMethods {
		if got := telemetry.HTTPMethod(m); got != m {
			t.Fatalf("HTTPMethod(%q) = %q, want %q", m, got, m)
		}
	}
	for _, unknown := range []string{"", "OTHER", "get", "post", "PROPFIND", "PURGE", "CUSTOM"} {
		if got := telemetry.HTTPMethod(unknown); got != "OTHER" {
			t.Fatalf("HTTPMethod(%q) = %q, want OTHER", unknown, got)
		}
	}
}

func TestLoadMetricsStatusClassesUnmatchedAndNilSafe(t *testing.T) {
	var nilMetrics *telemetry.LoadMetrics
	nilMetrics.RegisterRoutes("/ignored")
	nilMetrics.Begin("/ignored", "GET")(200, time.Millisecond)
	nilMetrics.Write(&strings.Builder{})

	m := telemetry.NewLoadMetrics()
	m.RegisterRoutes("/v1/search", "/v1/documents/{id}")
	// Duplicate registration must be idempotent.
	m.RegisterRoutes("/v1/search")

	inFlight := m.Begin("/v1/search", "POST")
	mid := render(func(b *strings.Builder) { m.Write(b) })
	if !strings.Contains(mid, `quivr_http_requests_in_flight{route="/v1/search",method="POST"} 1`) {
		t.Fatalf("in-flight gauge missing active request:\n%s", mid)
	}
	inFlight(200, 15*time.Millisecond)

	cases := []struct {
		status int
		class  string
	}{
		{-1, "5xx"},
		{0, "5xx"},
		{99, "5xx"},
		{101, "1xx"},
		{204, "2xx"},
		{302, "3xx"},
		{404, "4xx"},
		{503, "5xx"},
		{600, "5xx"},
	}
	for _, tc := range cases {
		m.Begin("/v1/documents/{id}", "GET")(tc.status, 5*time.Millisecond)
	}
	// Negative duration is ignored by the histogram but still counts the request.
	m.Begin("/v1/documents/{id}", "GET")(200, -time.Second)

	// Unregistered route and unknown method must collapse to unmatched / OTHER.
	m.Begin("/secret/tenant-42/key", "PROPFIND")(404, 2*time.Millisecond)

	out := render(func(b *strings.Builder) { m.Write(b) })
	for _, want := range []string{
		`quivr_http_requests_total{route="/v1/search",method="POST",status_class="2xx"} 1`,
		`quivr_http_requests_total{route="/v1/documents/{id}",method="GET",status_class="1xx"} 1`,
		`quivr_http_requests_total{route="/v1/documents/{id}",method="GET",status_class="2xx"} 2`,
		`quivr_http_requests_total{route="/v1/documents/{id}",method="GET",status_class="3xx"} 1`,
		`quivr_http_requests_total{route="/v1/documents/{id}",method="GET",status_class="4xx"} 1`,
		`quivr_http_requests_total{route="/v1/documents/{id}",method="GET",status_class="5xx"} 5`,
		`quivr_http_request_duration_seconds_count{route="/v1/documents/{id}",method="GET"} 9`,
		`quivr_http_requests_total{route="unmatched",method="OTHER",status_class="4xx"} 1`,
		`quivr_http_requests_in_flight{route="/v1/documents/{id}",method="GET"} 0`,
		`quivr_http_requests_in_flight{route="/v1/search",method="POST"} 0`,
		`quivr_http_requests_in_flight{route="unmatched",method="OTHER"} 0`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "secret") || strings.Contains(out, "tenant-42") || strings.Contains(out, "PROPFIND") {
		t.Fatalf("unbounded label leaked into exposition:\n%s", out)
	}
	// Verify deterministic sorted order for in-flight gauges.
	idxDoc := strings.Index(out, `quivr_http_requests_in_flight{route="/v1/documents/{id}",method="GET"}`)
	idxSearch := strings.Index(out, `quivr_http_requests_in_flight{route="/v1/search",method="POST"}`)
	idxUnmatched := strings.Index(out, `quivr_http_requests_in_flight{route="unmatched",method="OTHER"}`)
	if !(idxDoc < idxSearch && idxSearch < idxUnmatched) {
		t.Fatalf("in-flight series not sorted (%d, %d, %d):\n%s", idxDoc, idxSearch, idxUnmatched, out)
	}
}

func TestLoadMetricsConcurrentColdSeriesCreation(t *testing.T) {
	m := telemetry.NewLoadMetrics()
	m.RegisterRoutes("/v1/search")

	const workers = 32
	const iters = 200
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for range iters {
				finish := m.Begin("/v1/search", "POST")
				finish(200, time.Millisecond)
			}
		}()
	}
	close(start)
	wg.Wait()

	out := render(func(b *strings.Builder) { m.Write(b) })
	wantReq := fmt.Sprintf(`quivr_http_requests_total{route="/v1/search",method="POST",status_class="2xx"} %d`, workers*iters)
	wantDur := fmt.Sprintf(`quivr_http_request_duration_seconds_count{route="/v1/search",method="POST"} %d`, workers*iters)
	wantInFlight := `quivr_http_requests_in_flight{route="/v1/search",method="POST"} 0`
	for _, want := range []string{wantReq, wantDur, wantInFlight} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
	if count := strings.Count(out, `quivr_http_requests_in_flight{route="/v1/search",method="POST"}`); count != 1 {
		t.Fatalf("duplicate in-flight series (%d):\n%s", count, out)
	}
}

func TestLoadMetricsConcurrentBeginRegisterAndWrite(t *testing.T) {
	m := telemetry.NewLoadMetrics()
	baseRoutes := []string{"/healthz", "/readyz", "/v1/search", "/v1/records"}
	m.RegisterRoutes(baseRoutes...)
	m.BindSearchAdmission(func() telemetry.SearchAdmissionStats {
		return telemetry.SearchAdmissionStats{Limit: 16, InUse: 2, Available: 14, Queued: 0}
	})

	const workers = 16
	const iters = 250
	methods := []string{"GET", "POST", "PUT", "DELETE", "CUSTOM"}
	statuses := []int{200, 201, 400, 404, 500}

	var wg sync.WaitGroup
	// Concurrent dynamic route registration.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 32 {
			m.RegisterRoutes(fmt.Sprintf("/v1/dynamic/%d", i))
		}
	}()
	// Concurrent Prometheus scrapes.
	stopScrape := make(chan struct{})
	var scrapeWG sync.WaitGroup
	scrapeWG.Add(1)
	go func() {
		defer scrapeWG.Done()
		for {
			select {
			case <-stopScrape:
				return
			default:
				var b strings.Builder
				m.Write(&b)
			}
		}
	}()
	// Concurrent HTTP request traffic on registered, dynamic, and unknown routes.
	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range iters {
				method := methods[(id+i)%len(methods)]
				status := statuses[(id+i)%len(statuses)]
				finishBase := m.Begin(baseRoutes[i%len(baseRoutes)], method)
				finishBase(status, time.Millisecond)

				finishDyn := m.Begin(fmt.Sprintf("/v1/dynamic/%d", i%32), "GET")
				finishDyn(200, time.Millisecond)

				finishUnknown := m.Begin(fmt.Sprintf("/unregistered/%d/%d", id, i), "GET")
				finishUnknown(404, time.Millisecond)
			}
		}(w)
	}
	wg.Wait()
	close(stopScrape)
	scrapeWG.Wait()

	out := render(func(b *strings.Builder) { m.Write(b) })
	if strings.Contains(out, "/unregistered/") {
		t.Fatalf("unregistered route leaked into exposition:\n%s", out)
	}
	var totalBase, totalDynAndUnmatched2xx, totalUnmatched4xx int
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "quivr_http_requests_in_flight{") && !strings.HasSuffix(line, "} 0") {
			t.Fatalf("non-zero in-flight gauge after all requests completed: %s", line)
		}
		if !strings.HasPrefix(line, "quivr_http_requests_total{") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			t.Fatalf("malformed counter line: %s", line)
		}
		var n int
		if _, err := fmt.Sscanf(fields[1], "%d", &n); err != nil {
			t.Fatalf("parse counter line %q: %v", line, err)
		}
		switch {
		case strings.Contains(line, `route="unmatched",method="GET",status_class="4xx"`):
			totalUnmatched4xx += n
		case strings.Contains(line, `route="/v1/dynamic/`) || strings.Contains(line, `route="unmatched",method="GET",status_class="2xx"`):
			totalDynAndUnmatched2xx += n
		default:
			totalBase += n
		}
	}
	wantPerGroup := workers * iters
	if totalBase != wantPerGroup || totalDynAndUnmatched2xx != wantPerGroup || totalUnmatched4xx != wantPerGroup {
		t.Fatalf("counts = (base=%d, dyn+unmatched2xx=%d, unmatched4xx=%d), want %d each\n%s",
			totalBase, totalDynAndUnmatched2xx, totalUnmatched4xx, wantPerGroup, out)
	}
}

func BenchmarkLoadMetricsBegin(b *testing.B) {
	routes := make([]string, 16)
	for i := range routes {
		routes[i] = fmt.Sprintf("/v1/resource/%d/{id}", i)
	}
	methods := []string{"GET", "POST", "PUT", "DELETE"}
	statuses := []int{200, 201, 400, 500}

	newWarmed := func() *telemetry.LoadMetrics {
		m := telemetry.NewLoadMetrics()
		m.RegisterRoutes(routes...)
		for _, r := range routes {
			for _, meth := range methods {
				for _, st := range statuses {
					m.Begin(r, meth)(st, 10*time.Millisecond)
				}
			}
		}
		m.Begin("/unregistered", "GET")(404, time.Millisecond)
		return m
	}

	b.Run("serial_begin_finish", func(b *testing.B) {
		m := newWarmed()
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			finish := m.Begin(routes[i&15], methods[i&3])
			finish(statuses[i&3], 10*time.Millisecond)
		}
	})

	b.Run("parallel_begin_finish_multi_route", func(b *testing.B) {
		m := newWarmed()
		var workerID atomic.Uint64
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			id := int(workerID.Add(1))
			route := routes[id&15]
			method := methods[id&3]
			status := statuses[id&3]
			for pb.Next() {
				finish := m.Begin(route, method)
				finish(status, 10*time.Millisecond)
			}
		})
	})

	b.Run("parallel_begin_only_multi_route", func(b *testing.B) {
		m := newWarmed()
		var workerID atomic.Uint64
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			id := int(workerID.Add(1))
			route := routes[id&15]
			method := methods[id&3]
			for pb.Next() {
				_ = m.Begin(route, method)
			}
		})
	})

	b.Run("parallel_begin_finish_unmatched", func(b *testing.B) {
		m := newWarmed()
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				finish := m.Begin("/unknown/path", "GET")
				finish(404, time.Millisecond)
			}
		})
	})
}

func BenchmarkHTTPMethod(b *testing.B) {
	inputs := []string{"GET", "POST", "DELETE", "OPTIONS", "TRACE", "PROPFIND"}
	b.ReportAllocs()
	var sink string
	for i := 0; i < b.N; i++ {
		sink = telemetry.HTTPMethod(inputs[i%len(inputs)])
	}
	_ = sink
}
