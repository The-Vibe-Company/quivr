package telemetry

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

var httpMethods = [...]string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS", "CONNECT", "TRACE", "OTHER"}

var statusClasses = [6]string{
	1: "1xx",
	2: "2xx",
	3: "3xx",
	4: "4xx",
	5: "5xx",
}

func noopFinish(int, time.Duration) {}

type durationTarget struct {
	opts []metric.RecordOption
}

type requestSeries struct {
	parent        *LoadMetrics
	route, method string
	active        atomic.Int64
	opt           metric.MeasurementOption
	finishFn      func(int, time.Duration)
	reqSeries     [6]atomic.Pointer[metricSeries]
	durSeries     atomic.Pointer[durationTarget]
}

type routeEntry struct {
	route   string
	methods [len(httpMethods)]atomic.Pointer[requestSeries]
}

// SearchAdmissionStats is a point-in-time snapshot of process-local search
// admission state.
type SearchAdmissionStats struct {
	Limit     int
	InUse     int
	Available int
	Queued    int
}

// LoadMetrics records process-local HTTP load and search admission pressure.
// Register routes and bind admission before serving. Only those templates and
// fixed methods/status classes can become labels, even for refused requests.
type LoadMetrics struct {
	requests, durations *Family
	refusals            *Family
	degradations        *Family
	mu                  sync.Mutex
	routes              atomic.Pointer[map[string]*routeEntry]
	unmatched           *routeEntry
	sorted              atomic.Pointer[[]*requestSeries]
	searchStats         atomic.Pointer[func() SearchAdmissionStats]
}

func NewLoadMetrics() *LoadMetrics {
	unmatched := &routeEntry{route: "unmatched"}
	m := &LoadMetrics{
		requests:     newFamily("quivr_http_requests_total", "Completed HTTP requests by registered route, method and status class.", []string{"route", "method", "status_class"}, nil, 0, "{request}"),
		durations:    newFamily("quivr_http_request_duration_seconds", "HTTP request lifetime, including streaming responses.", []string{"route", "method"}, []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60}, 0, "s"),
		refusals:     newFamily("quivr_search_admission_refused_total", "Searches shed because search admission was saturated.", nil, nil, 1, "{request}"),
		degradations: newFamily("quivr_search_degradations_total", "Completed searches that returned degraded results, by fixed reason.", []string{"reason"}, nil, 8, "{request}"),
		unmatched:    unmatched,
	}
	initialRoutes := map[string]*routeEntry{"unmatched": unmatched}
	m.routes.Store(&initialRoutes)
	var empty []*requestSeries
	m.sorted.Store(&empty)
	m.updateLimits(len(initialRoutes))
	gauge, err := otel.Meter("quivr").Int64ObservableGauge("quivr_http_requests_in_flight", metric.WithDescription("HTTP requests still executing, including streams."), metric.WithUnit("{request}"))
	if err != nil {
		otel.Handle(err)
		return m
	}
	_, err = otel.Meter("quivr").RegisterCallback(func(_ context.Context, observer metric.Observer) error {
		for _, s := range m.snapshot() {
			observer.ObserveInt64(gauge, s.active.Load(), s.opt)
		}
		return nil
	}, gauge)
	if err != nil {
		otel.Handle(err)
	}
	return m
}

func (m *LoadMetrics) updateLimits(routeCount int) {
	// Include every fixed method/status combination, independent of the SDK's
	// default cardinality cap. Series are created only when actually observed.
	m.requests.mu.Lock()
	m.requests.limit = routeCount * len(httpMethods) * 5
	m.requests.mu.Unlock()
	m.durations.mu.Lock()
	m.durations.limit = routeCount * len(httpMethods)
	m.durations.mu.Unlock()
}

// RegisterRoutes permits templates from a router's startup registrations.
// Request paths, tenant identifiers and arbitrary plugin names never belong here.
func (m *LoadMetrics) RegisterRoutes(routes ...string) {
	if m == nil || len(routes) == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cur := *m.routes.Load()
	added := false
	for _, route := range routes {
		if _, ok := cur[route]; !ok {
			added = true
			break
		}
	}
	if !added {
		return
	}
	next := maps.Clone(cur)
	for _, route := range routes {
		if _, ok := next[route]; !ok {
			next[route] = &routeEntry{route: route}
		}
	}
	m.updateLimits(len(next))
	m.routes.Store(&next)
}

func (m *LoadMetrics) beginSlow(entry *routeEntry, methodIdx int) *requestSeries {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := entry.methods[methodIdx].Load(); s != nil {
		s.active.Add(1)
		return s
	}
	method := httpMethods[methodIdx]
	attrs := attribute.NewSet(attribute.String("route", entry.route), attribute.String("method", method))
	s := &requestSeries{
		parent: m,
		route:  entry.route,
		method: method,
		opt:    metric.WithAttributeSet(attrs),
	}
	s.finishFn = s.finish
	s.active.Store(1)

	cur := *m.sorted.Load()
	idx := sort.Search(len(cur), func(i int) bool {
		if cur[i].route != s.route {
			return cur[i].route > s.route
		}
		return cur[i].method >= s.method
	})
	next := make([]*requestSeries, len(cur)+1)
	copy(next, cur[:idx])
	next[idx] = s
	copy(next[idx+1:], cur[idx:])
	m.sorted.Store(&next)
	entry.methods[methodIdx].Store(s)
	return s
}

func (s *requestSeries) finish(status int, duration time.Duration) {
	s.active.Add(-1)
	class := status / 100
	if class < 1 || class > 5 {
		class = 5
	}
	m := s.parent
	rs := s.reqSeries[class].Load()
	if rs == nil {
		rs = m.requests.getOrRegister([]string{s.route, s.method, statusClasses[class]})
		if rs != nil {
			s.reqSeries[class].Store(rs)
		}
	}
	if rs != nil {
		m.requests.add(rs, 1)
	}
	if duration >= 0 {
		dt := s.durSeries.Load()
		if dt == nil {
			if ds := m.durations.getOrRegister([]string{s.route, s.method}); ds != nil {
				dt = &durationTarget{opts: []metric.RecordOption{ds.opt}}
				s.durSeries.Store(dt)
			}
		}
		if dt != nil {
			ctx := context.Background()
			secs := duration.Seconds()
			m.durations.histogram.Record(ctx, secs, dt.opts...)
			m.durations.exportHistogram.Record(ctx, secs, dt.opts...)
		}
	}
}

// Begin returns a completion function that records the final response status
// and releases the active request, including on cancellation/panic unwind.
func (m *LoadMetrics) Begin(route, method string) func(int, time.Duration) {
	if m == nil {
		return noopFinish
	}
	methodIdx := httpMethodIndex(method)
	routes := *m.routes.Load()
	entry := routes[route]
	if entry == nil {
		entry = m.unmatched
	}
	s := entry.methods[methodIdx].Load()
	if s != nil {
		s.active.Add(1)
	} else {
		s = m.beginSlow(entry, methodIdx)
	}
	return s.finishFn
}

// HTTPMethods returns the standard methods that can have distinct labels.
// OTHER is reserved for normalization, rather than route matching.
func HTTPMethods() []string { return slices.Clone(httpMethods[:len(httpMethods)-1]) }

func httpMethodIndex(method string) int {
	switch method {
	case "GET":
		return 0
	case "HEAD":
		return 1
	case "POST":
		return 2
	case "PUT":
		return 3
	case "PATCH":
		return 4
	case "DELETE":
		return 5
	case "OPTIONS":
		return 6
	case "CONNECT":
		return 7
	case "TRACE":
		return 8
	default:
		return 9
	}
}

// HTTPMethod normalizes arbitrary request methods to the shared label set.
func HTTPMethod(method string) string {
	switch method {
	case "GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS", "CONNECT", "TRACE":
		return method
	default:
		return "OTHER"
	}
}

func (m *LoadMetrics) snapshot() []*requestSeries {
	if p := m.sorted.Load(); p != nil {
		return *p
	}
	return nil
}

// BindSearch observes a fixed-capacity admission channel directly so gauges
// cannot drift from it. Only the API binds it; worker processes omit these gauges.
func (m *LoadMetrics) BindSearch(slots <-chan struct{}) {
	if m == nil || slots == nil {
		return
	}
	m.BindSearchAdmission(func() SearchAdmissionStats {
		used, capacity := len(slots), cap(slots)
		return SearchAdmissionStats{Limit: capacity, InUse: used, Available: max(0, capacity-used)}
	})
}

// BindSearchAdmission observes the live adaptive search admission state.
// Only the API binds it; worker processes omit these gauges.
func (m *LoadMetrics) BindSearchAdmission(sample func() SearchAdmissionStats) {
	if m == nil || sample == nil {
		return
	}
	m.searchStats.Store(&sample)
	RegisterGauges(searchGauges, func(context.Context) ([]float64, error) { return m.searchValues(), nil })
}

var searchGauges = []GaugeDefinition{
	{Name: "quivr_search_admission_capacity", Help: "Current adaptive concurrency limit for simultaneous admitted searches in this API process.", Unit: "{request}"},
	{Name: "quivr_search_admission_in_use", Help: "Search admission slots currently occupied.", Unit: "{request}"},
	{Name: "quivr_search_admission_available", Help: "Search admission slots currently available.", Unit: "{request}"},
	{Name: "quivr_search_admission_queued", Help: "Searches currently waiting in the bounded admission queue.", Unit: "{request}"},
}

func (m *LoadMetrics) searchValues() []float64 {
	p := m.searchStats.Load()
	if p == nil {
		return []float64{0, 0, 0, 0}
	}
	s := (*p)()
	return []float64{float64(s.Limit), float64(s.InUse), float64(s.Available), float64(s.Queued)}
}

func (m *LoadMetrics) SearchRefused() {
	if m != nil {
		m.refusals.Add(1)
	}
}

// SearchDegraded counts one search degradation under a fixed, low-cardinality
// reason. Unknown values normalize to "other" so dynamic data never enters.
func (m *LoadMetrics) SearchDegraded(reason string) {
	if m == nil {
		return
	}
	switch reason {
	case "vectors_unavailable", "reranker_budget_exceeded", "reranker_unavailable":
	default:
		reason = "other"
	}
	m.degradations.Add(1, reason)
}

func (m *LoadMetrics) Write(w io.Writer) {
	if m == nil {
		return
	}
	m.requests.Write(w)
	m.durations.Write(w)
	fmt.Fprintln(w, "# HELP quivr_http_requests_in_flight HTTP requests still executing, including streams.\n# TYPE quivr_http_requests_in_flight gauge")
	for _, s := range m.snapshot() {
		fmt.Fprintf(w, "quivr_http_requests_in_flight{route=%q,method=%q} %d\n", s.route, s.method, s.active.Load())
	}
	if m.searchStats.Load() != nil {
		values := m.searchValues()
		for i, g := range searchGauges {
			Gauge(w, g.Name, g.Help, values[i])
		}
		m.refusals.Write(w)
		m.degradations.Write(w)
	}
}
