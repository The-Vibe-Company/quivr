package routing

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// muxPerfLegacyRoute and muxPerfLegacyMux preserve the pre-optimization linear
// Mux implementation verbatim for differential parity tests and paired
// before/after benchmarks.
type muxPerfLegacyRoute struct {
	method, path string
	segments     []string
	handler      http.HandlerFunc
	specificity  int
}

type muxPerfLegacyMux struct {
	routes   []muxPerfLegacyRoute
	aliases  map[string]string
	fallback func(http.ResponseWriter, *http.Request, PathMatch)
	allow    func(string) bool
}

func muxPerfNewLegacyMux(fallback func(http.ResponseWriter, *http.Request, PathMatch), allow func(string) bool) *muxPerfLegacyMux {
	return &muxPerfLegacyMux{fallback: fallback, aliases: map[string]string{}, allow: allow}
}

func (m *muxPerfLegacyMux) HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request)) {
	method, path, ok := strings.Cut(pattern, " ")
	if !ok || method == "" || path == "" || handler == nil {
		panic("contract route requires method, path and handler")
	}
	if m.allow != nil && !m.allow(path) {
		return
	}
	for _, r := range m.routes {
		if r.method == method && r.path == path {
			panic("duplicate contract route: " + pattern)
		}
	}
	segments := strings.Split(path, "/")
	specificity := 0
	for _, seg := range segments {
		if !strings.HasPrefix(seg, "{") {
			specificity++
		}
	}
	m.routes = append(m.routes, muxPerfLegacyRoute{method, path, segments, handler, specificity})
}

func (m *muxPerfLegacyMux) HandleAlias(alias, target string) error {
	if m.allow != nil && !m.allow(target) {
		return nil
	}
	for _, r := range m.routes {
		if r.path == target {
			m.aliases[alias] = target
			return nil
		}
	}
	return fmt.Errorf("route alias %s has no contract target %s", alias, target)
}

func (m *muxPerfLegacyMux) Templates() []string {
	templates := make([]string, 0, len(m.routes))
	for _, r := range m.routes {
		templates = append(templates, r.path)
	}
	return templates
}

func (m *muxPerfLegacyMux) Pattern(req *http.Request) string {
	path := req.URL.Path
	if target, ok := m.aliases[path]; ok {
		path = target
	}
	parts := strings.Split(path, "/")
	chosen, anyMethod := -1, -1
	for i, r := range m.routes {
		if _, ok := muxPerfLegacyMatch(r.segments, parts); !ok {
			continue
		}
		if anyMethod < 0 || r.specificity > m.routes[anyMethod].specificity {
			anyMethod = i
		}
		if r.method == req.Method && (chosen < 0 || r.specificity > m.routes[chosen].specificity) {
			chosen = i
		}
	}
	if chosen >= 0 {
		return m.routes[chosen].path
	}
	if anyMethod >= 0 {
		return m.routes[anyMethod].path
	}
	return "unmatched"
}

func (m *muxPerfLegacyMux) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	path := req.URL.Path
	if target, ok := m.aliases[path]; ok {
		path = target
	}
	parts := strings.Split(path, "/")
	chosen, anyMethod := -1, -1
	var values, anyValues map[string]string
	for i, r := range m.routes {
		params, ok := muxPerfLegacyMatch(r.segments, parts)
		if !ok {
			continue
		}
		if anyMethod < 0 || r.specificity > m.routes[anyMethod].specificity {
			anyMethod, anyValues = i, params
		}
		if r.method == req.Method && (chosen < 0 || r.specificity > m.routes[chosen].specificity) {
			chosen, values = i, params
		}
	}
	if chosen >= 0 {
		for name, value := range values {
			req.SetPathValue(name, value)
		}
		m.routes[chosen].handler(w, req)
		return
	}
	var matched PathMatch
	if anyMethod >= 0 {
		for name, value := range anyValues {
			req.SetPathValue(name, value)
		}
		matched = PathMatch{m.routes[anyMethod].path, m.routes[anyMethod].handler}
	}
	if m.fallback != nil {
		m.fallback(w, req, matched)
	} else {
		http.NotFound(w, req)
	}
}

func muxPerfLegacyMatch(pattern, parts []string) (map[string]string, bool) {
	var values map[string]string
	for i, seg := range pattern {
		if i >= len(parts) {
			return nil, false
		}
		if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") {
			name := strings.TrimSuffix(strings.TrimPrefix(seg, "{"), "}")
			if values == nil {
				values = map[string]string{}
			}
			if name == "path" && i == len(pattern)-1 {
				values[name] = strings.Join(parts[i:], "/")
				return values, true
			}
			values[name] = parts[i]
		} else if seg != parts[i] {
			return nil, false
		}
	}
	return values, len(pattern) == len(parts)
}

type muxPerfRouteSpec struct {
	pattern string
	params  []string
	allow   string
}

// muxPerfContractRoutes models a realistic full-size contract route table
// (~105 routes spanning static, multi-method static, 1-3 param, shared-prefix
// action, and trailing {path} wildcard templates).
func muxPerfContractRoutes() []muxPerfRouteSpec {
	return []muxPerfRouteSpec{
		{pattern: "GET /v0/version"},
		{pattern: "GET /v0/records"},
		{pattern: "POST /v0/records"},
		{pattern: "POST /v0/facets"},
		{pattern: "GET /v0/corpora/{corpus_id}/stats", params: []string{"corpus_id"}},
		{pattern: "GET /v0/records/count"},
		{pattern: "POST /v0/records/batch"},
		{pattern: "POST /v0/records/lookup"},
		{pattern: "POST /v0/records/withdrawals"},
		{pattern: "GET /v0/records/{record_id}", params: []string{"record_id"}},
		{pattern: "GET /v0/records/{record_id}/versions/{version_id}", params: []string{"record_id", "version_id"}},
		{pattern: "GET /v0/records/{record_id}/versions/{version_id}/parts/{part_key}/content", params: []string{"record_id", "version_id", "part_key"}},
		{pattern: "GET /v0/ingestion-receipts/{receipt_id}", params: []string{"receipt_id"}},
		{pattern: "POST /v0/uploads"},
		{pattern: "POST /v0/uploads/{upload_id}/confirm", params: []string{"upload_id"}},
		{pattern: "GET /v0/uploads/{upload_id}", params: []string{"upload_id"}},
		{pattern: "GET /v0/blobs/{blob_id}", params: []string{"blob_id"}},
		{pattern: "GET /v0/operations/{operation_id}", params: []string{"operation_id"}},
		{pattern: "POST /v0/search"},
		{pattern: "POST /v0/search/explain"},
		{pattern: "GET /v0/changes"},
		{pattern: "GET /v0/corpora"},
		{pattern: "POST /v0/corpora"},
		{pattern: "GET /v0/corpora/{corpus_id}", params: []string{"corpus_id"}},
		{pattern: "POST /v0/corpora/{corpus_id}/delete", params: []string{"corpus_id"}},
		{pattern: "GET /v0/corpora/{corpus_id}/vector-spaces", params: []string{"corpus_id"}},
		{pattern: "POST /v0/corpora/{corpus_id}/vector-spaces", params: []string{"corpus_id"}},
		{pattern: "GET /v0/corpora/{corpus_id}/vector-spaces/{space_id}", params: []string{"corpus_id", "space_id"}},
		{pattern: "POST /v0/corpora/{corpus_id}/vector-spaces/{space_id}/promote", params: []string{"corpus_id", "space_id"}},
		{pattern: "POST /v0/corpora/{corpus_id}/vector-spaces/{space_id}/retire", params: []string{"corpus_id", "space_id"}},
		{pattern: "GET /v0/corpora/{corpus_id}/backfills", params: []string{"corpus_id"}},
		{pattern: "POST /v0/corpora/{corpus_id}/backfills", params: []string{"corpus_id"}},
		{pattern: "GET /v0/corpora/{corpus_id}/backfills/{plan_id}", params: []string{"corpus_id", "plan_id"}},
		{pattern: "POST /v0/corpora/{corpus_id}/backfills/{plan_id}/cancel", params: []string{"corpus_id", "plan_id"}},
		{pattern: "GET /v0/saved-queries"},
		{pattern: "POST /v0/saved-queries"},
		{pattern: "GET /v0/saved-queries/{saved_query_id}", params: []string{"saved_query_id"}},
		{pattern: "GET /v0/saved-queries/{saved_query_id}/versions/{version_id}", params: []string{"saved_query_id", "version_id"}},
		{pattern: "POST /v0/saved-queries/{saved_query_id}/versions", params: []string{"saved_query_id"}},
		{pattern: "POST /v0/saved-queries/{saved_query_id}/delete", params: []string{"saved_query_id"}},
		{pattern: "POST /v0/saved-queries/{saved_query_id}/rename", params: []string{"saved_query_id"}},
		{pattern: "GET /v0/subscriptions"},
		{pattern: "POST /v0/subscriptions"},
		{pattern: "GET /v0/subscriptions/{subscription_id}", params: []string{"subscription_id"}},
		{pattern: "GET /v0/subscriptions/{subscription_id}/versions/{version_id}", params: []string{"subscription_id", "version_id"}},
		{pattern: "POST /v0/subscriptions/{subscription_id}/versions", params: []string{"subscription_id"}},
		{pattern: "POST /v0/subscriptions/{subscription_id}/delete", params: []string{"subscription_id"}},
		{pattern: "POST /v0/subscriptions/{subscription_id}/disable", params: []string{"subscription_id"}},
		{pattern: "POST /v0/subscriptions/{subscription_id}/enable", params: []string{"subscription_id"}},
		{pattern: "POST /v0/subscription-previews"},
		{pattern: "POST /v0/subscriptions/{subscription_id}/rename", params: []string{"subscription_id"}},
		{pattern: "GET /v0/matches"},
		{pattern: "GET /v0/matches/{match_id}", params: []string{"match_id"}},
		{pattern: "GET /v0/deliveries/{delivery_id}", params: []string{"delivery_id"}},
		{pattern: "GET /v0/deliveries/{delivery_id}/attempts", params: []string{"delivery_id"}},
		{pattern: "GET /v0/connectors"},
		{pattern: "POST /v0/connectors"},
		{pattern: "GET /v0/connectors/{connector_id}/tokens", params: []string{"connector_id"}},
		{pattern: "POST /v0/connectors/{connector_id}/tokens", params: []string{"connector_id"}},
		{pattern: "POST /v0/connectors/{connector_id}/tokens/{token_id}/rotate", params: []string{"connector_id", "token_id"}},
		{pattern: "DELETE /v0/connectors/{connector_id}/tokens/{token_id}", params: []string{"connector_id", "token_id"}},
		{pattern: "GET /v0/connectors/{connector_id}/api/{path}", params: []string{"connector_id", "path"}, allow: "GET, POST"},
		{pattern: "POST /v0/connectors/{connector_id}/api/{path}", params: []string{"connector_id", "path"}, allow: "GET, POST"},
		{pattern: "GET /v0/connector-webhooks/{connector_id}", params: []string{"connector_id"}, allow: "GET, POST"},
		{pattern: "POST /v0/connector-webhooks/{connector_id}", params: []string{"connector_id"}, allow: "GET, POST"},
		{pattern: "GET /v0/connectors/{connector_id}", params: []string{"connector_id"}},
		{pattern: "POST /v0/connectors/{connector_id}/disable", params: []string{"connector_id"}},
		{pattern: "POST /v0/connectors/{connector_id}/enable", params: []string{"connector_id"}},
		{pattern: "POST /v0/connectors/{connector_id}/sync", params: []string{"connector_id"}},
		{pattern: "POST /v0/connectors/{connector_id}/delete", params: []string{"connector_id"}},
		{pattern: "GET /v0/connector-kinds"},
		{pattern: "GET /v0/plugins"},
		{pattern: "POST /v0/plugins"},
		{pattern: "GET /v0/plugins/{plugin_id}", params: []string{"plugin_id"}},
		{pattern: "POST /v0/plugins/{plugin_id}/activate", params: []string{"plugin_id"}},
		{pattern: "POST /v0/plugins/{plugin_id}/rollback", params: []string{"plugin_id"}},
		{pattern: "POST /v0/plugins/{plugin_id}/disable", params: []string{"plugin_id"}},
		{pattern: "GET /v0/evaluations/sets"},
		{pattern: "POST /v0/evaluations/sets"},
		{pattern: "GET /v0/evaluations/sets/{set_id}", params: []string{"set_id"}},
		{pattern: "POST /v0/evaluations/sets/{set_id}/cases", params: []string{"set_id"}},
		{pattern: "GET /v0/evaluations/runs"},
		{pattern: "POST /v0/evaluations/runs"},
		{pattern: "GET /v0/evaluations/runs/{run_id}", params: []string{"run_id"}},
		{pattern: "POST /v0/evaluations/runs/{run_id}/cancel", params: []string{"run_id"}},
		{pattern: "GET /v0/evaluations/backlog"},
		{pattern: "POST /v0/evaluations/backlog"},
		{pattern: "GET /v0/evaluations/retirements"},
		{pattern: "POST /v0/evaluations/retirements"},
		{pattern: "GET /v0/evaluations/retirements/{retirement_id}", params: []string{"retirement_id"}},
		{pattern: "GET /v0/api-keys"},
		{pattern: "POST /v0/api-keys"},
		{pattern: "GET /v0/api-keys/{key_id}", params: []string{"key_id"}},
		{pattern: "POST /v0/api-keys/{key_id}/revoke", params: []string{"key_id"}},
		{pattern: "POST /v0/api-keys/{key_id}/rotate", params: []string{"key_id"}},
		{pattern: "GET /v0/audit-events"},
		{pattern: "GET /v0/audit-events/{event_id}", params: []string{"event_id"}},
		{pattern: "GET /v0/policies"},
		{pattern: "POST /v0/policies"},
		{pattern: "GET /v0/policies/{policy_id}", params: []string{"policy_id"}},
		{pattern: "POST /v0/policies/{policy_id}/delete", params: []string{"policy_id"}},
		{pattern: "GET /v0/jobs"},
		{pattern: "GET /v0/jobs/{job_id}", params: []string{"job_id"}},
		{pattern: "POST /v0/jobs/{job_id}/retry", params: []string{"job_id"}},
		{pattern: "GET /healthz"},
		{pattern: "GET /readyz"},
	}
}

type muxPerfRegistrar interface {
	HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request))
	HandleAlias(alias, target string) error
}

func muxPerfMakeHandler(spec muxPerfRouteSpec) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if spec.allow != "" && r.Method != strings.SplitN(spec.pattern, " ", 2)[0] {
			w.Header().Set("Allow", spec.allow)
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
		var b strings.Builder
		b.WriteString(spec.pattern)
		for _, name := range spec.params {
			b.WriteByte('|')
			b.WriteString(name)
			b.WriteByte('=')
			b.WriteString(r.PathValue(name))
		}
		_, _ = w.Write([]byte(b.String()))
	}
}

func muxPerfMakeFallback(routes []muxPerfRouteSpec) func(http.ResponseWriter, *http.Request, PathMatch) {
	allowByPath := map[string]string{}
	for _, spec := range routes {
		method, path, _ := strings.Cut(spec.pattern, " ")
		if cur := allowByPath[path]; cur == "" {
			allowByPath[path] = method
		} else {
			allowByPath[path] = cur + ", " + method
		}
	}
	return func(w http.ResponseWriter, r *http.Request, match PathMatch) {
		if match.Handler == nil {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("404:" + match.Pattern))
			return
		}
		if strings.HasPrefix(r.URL.Path, "/v0/connector-webhooks/") || strings.Contains(r.URL.Path, "/api/") {
			// Mirrors plugin-owned dispatch in routeFallback where match.Handler
			// runs with the original method and sets Allow + 405.
			match.Handler(w, r)
			return
		}
		if allow := allowByPath[match.Pattern]; allow != "" {
			w.Header().Set("Allow", allow)
		}
		w.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = w.Write([]byte("405:" + match.Pattern))
	}
}

type muxPerfOutcome struct {
	pattern string
	status  int
	allow   string
	body    string
}

func muxPerfRunRequest(p func(*http.Request) string, s func(http.ResponseWriter, *http.Request), method, rawPath string) muxPerfOutcome {
	req1 := &http.Request{Method: method, URL: &url.URL{Path: rawPath}}
	pat := p(req1)

	req2 := &http.Request{Method: method, URL: &url.URL{Path: rawPath}}
	rec := httptest.NewRecorder()
	s(rec, req2)
	return muxPerfOutcome{
		pattern: pat,
		status:  rec.Code,
		allow:   rec.Header().Get("Allow"),
		body:    rec.Body.String(),
	}
}

func muxPerfRegisterAll(t testing.TB, r muxPerfRegistrar, specs []muxPerfRouteSpec, aliases map[string]string) {
	t.Helper()
	for _, spec := range specs {
		r.HandleFunc(spec.pattern, muxPerfMakeHandler(spec))
	}
	for alias, target := range aliases {
		if err := r.HandleAlias(alias, target); err != nil {
			t.Fatalf("HandleAlias(%q, %q): %v", alias, target, err)
		}
	}
}

type muxPerfNoopResponseWriter struct {
	header http.Header
	code   int
}

func (w *muxPerfNoopResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = http.Header{}
	}
	return w.header
}

func (w *muxPerfNoopResponseWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *muxPerfNoopResponseWriter) WriteHeader(code int)        { w.code = code }

func muxPerfNoopHandler(http.ResponseWriter, *http.Request) {}

func muxPerfNoopFallback(w http.ResponseWriter, _ *http.Request, match PathMatch) {
	if match.Handler == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func muxPerfBuildBenchMuxes(b *testing.B) (*muxPerfLegacyMux, *Mux) {
	b.Helper()
	specs := muxPerfContractRoutes()
	legacy := muxPerfNewLegacyMux(muxPerfNoopFallback, nil)
	opt := New(muxPerfNoopFallback)
	for _, spec := range specs {
		legacy.HandleFunc(spec.pattern, muxPerfNoopHandler)
		opt.HandleFunc(spec.pattern, muxPerfNoopHandler)
	}
	if err := legacy.HandleAlias("/legacy/version", "/v0/version"); err != nil {
		b.Fatal(err)
	}
	if err := opt.HandleAlias("/legacy/version", "/v0/version"); err != nil {
		b.Fatal(err)
	}
	return legacy, opt
}

func TestMuxPerfSplitPathParity(t *testing.T) {
	cases := []string{
		"",
		"/",
		"//",
		"///",
		"a",
		"/a",
		"a/",
		"/a/b",
		"/a/b/",
		"/v0/records/rec_1/versions/ver_2/parts/part_3/content",
		"/v0/connectors/conn_1/api/a/b/c/d/e/f/g/h/i/j/k/l/m/n/o",
	}
	// Cover exact segment counts 1..32, especially around the 16-segment stack boundary.
	for count := 1; count <= 32; count++ {
		parts := make([]string, count)
		for i := range parts {
			parts[i] = "s" + strconv.Itoa(i)
		}
		cases = append(cases, strings.Join(parts, "/"))
		cases = append(cases, "/"+strings.Join(parts[1:], "/"))
		cases = append(cases, strings.Join(parts[:count-1], "/")+"/")
	}

	for _, path := range cases {
		want := strings.Split(path, "/")
		var buf [16]string
		got := splitPath(path, &buf)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("splitPath(%q) = %#v, want %#v", path, got, want)
		}
	}

	// Verify stack fast path allocates 0 times up to 16 segments.
	sixteen := "0/1/2/3/4/5/6/7/8/9/10/11/12/13/14/15"
	if allocs := testing.AllocsPerRun(100, func() {
		var buf [16]string
		got := splitPath(sixteen, &buf)
		if len(got) != 16 {
			t.Fatalf("len(got) = %d, want 16", len(got))
		}
	}); allocs != 0 {
		t.Fatalf("splitPath(16 segments) allocs = %v, want 0", allocs)
	}
}

func TestMuxPerfLegacyParityContractSurface(t *testing.T) {
	specs := muxPerfContractRoutes()
	aliases := map[string]string{
		"/legacy/version": "/v0/version",
		"/legacy/records": "/v0/records",
		"/legacy/record":  "/v0/records/{record_id}",
	}
	fallback := muxPerfMakeFallback(specs)
	legacy := muxPerfNewLegacyMux(fallback, nil)
	opt := New(fallback)
	muxPerfRegisterAll(t, legacy, specs, aliases)
	muxPerfRegisterAll(t, opt, specs, aliases)

	if !reflect.DeepEqual(opt.Templates(), legacy.Templates()) {
		t.Fatalf("Templates() mismatch")
	}

	requests := [][2]string{
		// Exact static hits (single & multi-method)
		{"GET", "/v0/version"},
		{"GET", "/v0/records"},
		{"POST", "/v0/records"},
		{"POST", "/v0/records/batch"},
		{"GET", "/healthz"},
		{"GET", "/readyz"},
		// Aliases (matching method & wrong method 405)
		{"GET", "/legacy/version"},
		{"POST", "/legacy/version"},
		{"GET", "/legacy/records"},
		{"POST", "/legacy/records"},
		{"DELETE", "/legacy/records"},
		{"GET", "/legacy/record"},
		// Static path shadowed by parameterized route for another method
		{"GET", "/v0/records/batch"},
		{"DELETE", "/v0/records/batch"},
		{"GET", "/v0/records/count"},
		{"DELETE", "/v0/records/count"},
		// Parameterized hits (1, 2, 3 params, trailing empty param, failed prefix candidates)
		{"GET", "/v0/records/rec_123"},
		{"GET", "/v0/records/"},
		{"DELETE", "/v0/records/rec_123"},
		{"GET", "/v0/records/rec_1/versions/ver_2"},
		{"GET", "/v0/records/rec_1/versions/ver_2/parts/body/content"},
		{"POST", "/v0/records/rec_1/versions/ver_2/parts/body/content"},
		{"POST", "/v0/subscriptions/sub_1/versions"},
		{"POST", "/v0/subscriptions/sub_1/delete"},
		{"POST", "/v0/subscriptions/sub_1/disable"},
		{"POST", "/v0/subscriptions/sub_1/enable"},
		{"POST", "/v0/subscriptions/sub_1/rename"},
		{"GET", "/v0/subscriptions/sub_1/rename"},
		{"DELETE", "/v0/connectors/conn_1/tokens/tok_2"},
		{"POST", "/v0/connectors/conn_1/tokens/tok_2/rotate"},
		{"GET", "/v0/connectors/conn_1/tokens/tok_2/rotate"},
		// Wildcard {path} routes: empty tail, 1 seg, multi seg, trailing slash, double slash, too short, 405 with Allow
		{"GET", "/v0/connectors/conn_1/api/"},
		{"GET", "/v0/connectors/conn_1/api/ping"},
		{"POST", "/v0/connectors/conn_1/api/folder/sub/receive"},
		{"POST", "/v0/connectors/conn_1/api/folder/sub/"},
		{"POST", "/v0/connectors/conn_1/api//leading"},
		{"PUT", "/v0/connectors/conn_1/api/folder/sub"},
		{"GET", "/v0/connectors/conn_1/api"},
		{"POST", "/v0/connectors/conn_1/api"},
		// Deep >16 segments wildcard & unmatched
		{"POST", "/v0/connectors/conn_1/api/a/b/c/d/e/f/g/h/i/j/k/l/m/n/o/p/q"},
		{"GET", "/a/b/c/d/e/f/g/h/i/j/k/l/m/n/o/p/q/r/s"},
		// Webhook 405 with Allow header
		{"GET", "/v0/connector-webhooks/conn_1"},
		{"POST", "/v0/connector-webhooks/conn_1"},
		{"DELETE", "/v0/connector-webhooks/conn_1"},
		// Unmatched 404s, malformed slashes, empty path
		{"GET", ""},
		{"GET", "/"},
		{"GET", "/v0/unknown"},
		{"GET", "/v0//records/rec_1"},
		{"GET", "/v0/records/../rec_1"},
		{"GET", "/v0/records/rec_1/extra"},
		{"HEAD", "/v0/version"},
	}

	for _, rq := range requests {
		method, path := rq[0], rq[1]
		want := muxPerfRunRequest(legacy.Pattern, legacy.ServeHTTP, method, path)
		got := muxPerfRunRequest(opt.Pattern, opt.ServeHTTP, method, path)
		if got != want {
			t.Fatalf("%s %q:\n got  %+v\n want %+v", method, path, got, want)
		}
	}
}

func TestMuxPerfLegacyParityPrecedenceAndEdgeCases(t *testing.T) {
	specs := []muxPerfRouteSpec{
		// Tie-breaking among equal-specificity parameterized routes (registration order wins).
		{pattern: "GET /tie/{first}/end", params: []string{"first"}},
		{pattern: "GET /tie/{second}/end", params: []string{"second"}},
		// Higher specificity registered AFTER lower specificity must still win.
		{pattern: "GET /spec/{a}/{b}", params: []string{"a", "b"}},
		{pattern: "GET /spec/fixed/{b}", params: []string{"b"}},
		// Fixed vs wildcard: wildcard registered BEFORE equal-specificity fixed.
		{pattern: "GET /fw1/a/{id}/{path}", params: []string{"id", "path"}},
		{pattern: "GET /fw1/a/{id}/{leaf}", params: []string{"id", "leaf"}},
		// Fixed vs wildcard: fixed registered BEFORE equal-specificity wildcard.
		{pattern: "GET /fw2/a/{id}/{leaf}", params: []string{"id", "leaf"}},
		{pattern: "GET /fw2/a/{id}/{path}", params: []string{"id", "path"}},
		// Fixed vs wildcard: higher-specificity wildcard beats lower-specificity fixed.
		{pattern: "GET /fw3/{a}/{b}/{c}/{d}", params: []string{"a", "b", "c", "d"}},
		{pattern: "GET /fw3/x/y/{path}", params: []string{"path"}},
		// Multi-method wildcard with method mismatch on higher-specificity wildcard
		// falling through to method match on lower-specificity wildcard.
		{pattern: "POST /mw/a/b/{path}", params: []string{"path"}},
		{pattern: "GET /mw/{x}/{path}", params: []string{"x", "path"}},
		// Non-final {path} is a normal single-segment param, NOT a wildcard.
		{pattern: "GET /mid/{path}/tail", params: []string{"path"}},
		// Static route overlapping a wildcard route on a different method.
		{pattern: "POST /overlap/k/api/exact"},
		{pattern: "GET /overlap/{id}/api/{path}", params: []string{"id", "path"}},
		// Duplicate param name in a single route (later segment wins).
		{pattern: "GET /dup/{id}/sub/{id}", params: []string{"id"}},
		// Unclosed brace literal competing with param at equal specificity.
		{pattern: "GET /brace/{id}", params: []string{"id"}},
		{pattern: "GET /brace/{unclosed"},
		// Unclosed brace literal registered BEFORE param.
		{pattern: "GET /brace2/{unclosed"},
		{pattern: "GET /brace2/{id}", params: []string{"id"}},
		// Empty param name {}.
		{pattern: "GET /emptyparam/{}/end", params: []string{""}},
		// Deep >16 segment static & parameterized routes.
		{pattern: "GET /d1/d2/d3/d4/d5/d6/d7/d8/d9/d10/d11/d12/d13/d14/d15/d16/d17"},
		{pattern: "GET /p1/p2/p3/p4/p5/p6/p7/p8/p9/p10/p11/p12/p13/p14/p15/p16/{last}", params: []string{"last"}},
		// Root wildcard with i == 0 (no leading slash).
		{pattern: "POST {path}", params: []string{"path"}},
	}

	fallback := muxPerfMakeFallback(specs)
	legacy := muxPerfNewLegacyMux(fallback, nil)
	opt := New(fallback)
	muxPerfRegisterAll(t, legacy, specs, nil)
	muxPerfRegisterAll(t, opt, specs, nil)

	requests := [][2]string{
		{"GET", "/tie/val/end"},
		{"DELETE", "/tie/val/end"},
		{"GET", "/spec/fixed/val"},
		{"GET", "/spec/other/val"},
		{"PUT", "/spec/fixed/val"},
		{"GET", "/fw1/a/1/one"},
		{"GET", "/fw1/a/1/one/two"},
		{"DELETE", "/fw1/a/1/one"},
		{"GET", "/fw2/a/1/one"},
		{"GET", "/fw2/a/1/one/two"},
		{"DELETE", "/fw2/a/1/one"},
		{"GET", "/fw3/x/y/z/w"},
		{"GET", "/fw3/x/z/z/w"},
		{"DELETE", "/fw3/x/y/z/w"},
		{"GET", "/mw/a/b/c/d"},
		{"POST", "/mw/a/b/c/d"},
		{"DELETE", "/mw/a/b/c/d"},
		{"GET", "/mid/one/tail"},
		{"GET", "/mid/one/two/tail"},
		{"POST", "/overlap/k/api/exact"},
		{"GET", "/overlap/k/api/exact"},
		{"DELETE", "/overlap/k/api/exact"},
		{"GET", "/dup/first/sub/second"},
		{"GET", "/brace/{unclosed"},
		{"GET", "/brace/other"},
		{"GET", "/brace2/{unclosed"},
		{"GET", "/brace2/other"},
		{"GET", "/emptyparam/hello/end"},
		{"GET", "/d1/d2/d3/d4/d5/d6/d7/d8/d9/d10/d11/d12/d13/d14/d15/d16/d17"},
		{"PUT", "/d1/d2/d3/d4/d5/d6/d7/d8/d9/d10/d11/d12/d13/d14/d15/d16/d17"},
		{"GET", "/p1/p2/p3/p4/p5/p6/p7/p8/p9/p10/p11/p12/p13/p14/p15/p16/final"},
		{"POST", "bare"},
		{"POST", "bare/nested/path"},
		{"POST", "/leading/slash"},
		{"POST", ""},
	}

	for _, rq := range requests {
		method, path := rq[0], rq[1]
		want := muxPerfRunRequest(legacy.Pattern, legacy.ServeHTTP, method, path)
		got := muxPerfRunRequest(opt.Pattern, opt.ServeHTTP, method, path)
		if got != want {
			t.Fatalf("%s %q:\n got  %+v\n want %+v", method, path, got, want)
		}
	}
}

func TestMuxPerfNilFallbackAndFilteredParity(t *testing.T) {
	allow := func(p string) bool { return strings.HasPrefix(p, "/v0/allowed") }
	legacy := muxPerfNewLegacyMux(nil, allow)
	opt := NewFiltered(nil, allow)

	for _, pat := range []string{
		"GET /v0/allowed/static",
		"GET /v0/allowed/{id}",
		"GET /v0/blocked/static",
	} {
		legacy.HandleFunc(pat, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(pat + ":" + r.PathValue("id")))
		})
		opt.HandleFunc(pat, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(pat + ":" + r.PathValue("id")))
		})
	}
	if err := legacy.HandleAlias("/alias-blocked", "/v0/blocked/static"); err != nil {
		t.Fatal(err)
	}
	if err := opt.HandleAlias("/alias-blocked", "/v0/blocked/static"); err != nil {
		t.Fatal(err)
	}
	if err := legacy.HandleAlias("/alias-ok", "/v0/allowed/static"); err != nil {
		t.Fatal(err)
	}
	if err := opt.HandleAlias("/alias-ok", "/v0/allowed/static"); err != nil {
		t.Fatal(err)
	}

	for _, rq := range [][2]string{
		{"GET", "/v0/allowed/static"},
		{"GET", "/alias-ok"},
		{"POST", "/v0/allowed/static"},
		{"GET", "/v0/allowed/abc"},
		{"POST", "/v0/allowed/abc"},
		{"GET", "/v0/blocked/static"},
		{"GET", "/alias-blocked"},
	} {
		reqL := &http.Request{Method: rq[0], URL: &url.URL{Path: rq[1]}}
		reqO := &http.Request{Method: rq[0], URL: &url.URL{Path: rq[1]}}
		recL, recO := httptest.NewRecorder(), httptest.NewRecorder()
		legacy.ServeHTTP(recL, reqL)
		opt.ServeHTTP(recO, reqO)
		if recL.Code != recO.Code || recL.Body.String() != recO.Body.String() || reqL.PathValue("id") != reqO.PathValue("id") {
			t.Fatalf("%s %q: got (%d, %q, id=%q), want (%d, %q, id=%q)",
				rq[0], rq[1], recO.Code, recO.Body.String(), reqO.PathValue("id"),
				recL.Code, recL.Body.String(), reqL.PathValue("id"))
		}
		if got, want := opt.Pattern(reqO), legacy.Pattern(reqL); got != want {
			t.Fatalf("Pattern(%s %q) = %q, want %q", rq[0], rq[1], got, want)
		}
	}
}

func TestMuxPerfHandleFuncPanics(t *testing.T) {
	mux := New(nil)
	mux.HandleFunc("GET /v0/ok", muxPerfNoopHandler)

	badCalls := []struct {
		name    string
		pattern string
		handler func(http.ResponseWriter, *http.Request)
	}{
		{"missing_space", "/v0/no-method", muxPerfNoopHandler},
		{"empty_method", " /v0/empty-method", muxPerfNoopHandler},
		{"empty_path", "GET ", muxPerfNoopHandler},
		{"nil_handler", "GET /v0/nil", nil},
		{"duplicate", "GET /v0/ok", muxPerfNoopHandler},
	}
	for _, tc := range badCalls {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatalf("expected panic for %s", tc.name)
				}
			}()
			mux.HandleFunc(tc.pattern, tc.handler)
		})
	}
}

func TestMuxPerfZeroAllocGuarantees(t *testing.T) {
	specs := muxPerfContractRoutes()
	opt := New(muxPerfNoopFallback)
	for _, spec := range specs {
		opt.HandleFunc(spec.pattern, muxPerfNoopHandler)
	}
	if err := opt.HandleAlias("/legacy/version", "/v0/version"); err != nil {
		t.Fatal(err)
	}

	patternCases := []struct {
		name   string
		method string
		path   string
		want   string
	}{
		{"static_hit", "GET", "/v0/version", "/v0/version"},
		{"alias_hit", "GET", "/legacy/version", "/v0/version"},
		{"static_405", "DELETE", "/v0/version", "/v0/version"},
		{"param_hit", "POST", "/v0/subscriptions/sub_123/rename", "/v0/subscriptions/{subscription_id}/rename"},
		{"param_3_hit", "GET", "/v0/records/r1/versions/v2/parts/p3/content", "/v0/records/{record_id}/versions/{version_id}/parts/{part_key}/content"},
		{"wildcard_hit", "POST", "/v0/connectors/conn_1/api/v1/folder/receive", "/v0/connectors/{connector_id}/api/{path}"},
		{"unmatched_404", "GET", "/v0/does/not/exist", "unmatched"},
	}

	for _, tc := range patternCases {
		req := &http.Request{Method: tc.method, URL: &url.URL{Path: tc.path}}
		allocs := testing.AllocsPerRun(200, func() {
			if got := opt.Pattern(req); got != tc.want {
				t.Fatalf("Pattern(%s %s) = %q, want %q", tc.method, tc.path, got, tc.want)
			}
		})
		if allocs != 0 {
			t.Fatalf("Pattern(%s) allocs = %v, want 0", tc.name, allocs)
		}
	}

	serveZeroAllocCases := []struct {
		name   string
		method string
		path   string
	}{
		{"static_hit", "GET", "/v0/version"},
		{"alias_hit", "GET", "/legacy/version"},
		{"static_405", "DELETE", "/v0/version"},
		{"unmatched_404", "GET", "/v0/does/not/exist"},
	}
	rw := &muxPerfNoopResponseWriter{}
	for _, tc := range serveZeroAllocCases {
		req := &http.Request{Method: tc.method, URL: &url.URL{Path: tc.path}}
		allocs := testing.AllocsPerRun(200, func() {
			opt.ServeHTTP(rw, req)
		})
		if allocs != 0 {
			t.Fatalf("ServeHTTP(%s) allocs = %v, want 0", tc.name, allocs)
		}
	}
}

func TestMuxPerfConcurrentReadSafety(t *testing.T) {
	specs := muxPerfContractRoutes()
	aliases := map[string]string{"/legacy/version": "/v0/version"}
	fallback := muxPerfMakeFallback(specs)
	opt := New(fallback)
	muxPerfRegisterAll(t, opt, specs, aliases)

	workload := []struct {
		method, path string
		wantPattern  string
		wantStatus   int
	}{
		{"GET", "/v0/version", "/v0/version", http.StatusOK},
		{"GET", "/legacy/version", "/v0/version", http.StatusOK},
		{"POST", "/v0/subscriptions/sub_42/rename", "/v0/subscriptions/{subscription_id}/rename", http.StatusOK},
		{"GET", "/v0/records/r1/versions/v2/parts/p3/content", "/v0/records/{record_id}/versions/{version_id}/parts/{part_key}/content", http.StatusOK},
		{"POST", "/v0/connectors/conn_9/api/a/b/c", "/v0/connectors/{connector_id}/api/{path}", http.StatusOK},
		{"POST", "/v0/connectors/conn_9/api/a/b/c/d/e/f/g/h/i/j/k/l/m/n/o", "/v0/connectors/{connector_id}/api/{path}", http.StatusOK},
		{"DELETE", "/v0/version", "/v0/version", http.StatusMethodNotAllowed},
		{"PUT", "/v0/connectors/conn_9/api/x/y", "/v0/connectors/{connector_id}/api/{path}", http.StatusMethodNotAllowed},
		{"GET", "/v0/no/such/route", "unmatched", http.StatusNotFound},
	}

	const workers = 12
	const iters = 200
	var wg sync.WaitGroup
	errCh := make(chan string, workers)
	for g := 0; g < workers; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				tc := workload[(id+i)%len(workload)]
				out := muxPerfRunRequest(opt.Pattern, opt.ServeHTTP, tc.method, tc.path)
				if out.pattern != tc.wantPattern || out.status != tc.wantStatus {
					select {
					case errCh <- fmt.Sprintf("%s %s: got (%q, %d), want (%q, %d)", tc.method, tc.path, out.pattern, out.status, tc.wantPattern, tc.wantStatus):
					default:
					}
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Fatal(msg)
	}
}

func BenchmarkMuxPerfPattern(b *testing.B) {
	legacy, opt := muxPerfBuildBenchMuxes(b)
	cases := []struct {
		name   string
		method string
		path   string
	}{
		{"Static", "GET", "/v0/version"},
		{"StaticAlias", "GET", "/legacy/version"},
		{"ParamPrefixCandidates", "POST", "/v0/subscriptions/sub_123/rename"},
		{"ParamThreeValues", "GET", "/v0/records/rec_1/versions/ver_2/parts/part_3/content"},
		{"Wildcard", "POST", "/v0/connectors/conn_123/api/v1/folder/receive"},
		{"Unmatched404", "GET", "/v0/unknown/resource/path"},
	}

	for _, tc := range cases {
		req := &http.Request{Method: tc.method, URL: &url.URL{Path: tc.path}}
		b.Run(tc.name+"/legacy", func(b *testing.B) {
			b.ReportAllocs()
			var sink string
			for b.Loop() {
				sink = legacy.Pattern(req)
			}
			_ = sink
		})
		b.Run(tc.name+"/optimized", func(b *testing.B) {
			b.ReportAllocs()
			var sink string
			for b.Loop() {
				sink = opt.Pattern(req)
			}
			_ = sink
		})
	}
}

func BenchmarkMuxPerfServeHTTP(b *testing.B) {
	legacy, opt := muxPerfBuildBenchMuxes(b)
	cases := []struct {
		name   string
		method string
		path   string
	}{
		{"Static", "GET", "/v0/version"},
		{"StaticAlias", "GET", "/legacy/version"},
		{"ParamPrefixCandidates", "POST", "/v0/subscriptions/sub_123/rename"},
		{"ParamThreeValues", "GET", "/v0/records/rec_1/versions/ver_2/parts/part_3/content"},
		{"Wildcard", "POST", "/v0/connectors/conn_123/api/v1/folder/receive"},
		{"Static405", "DELETE", "/v0/version"},
		{"Unmatched404", "GET", "/v0/unknown/resource/path"},
	}

	for _, tc := range cases {
		baseReq := http.Request{Method: tc.method, URL: &url.URL{Path: tc.path}}
		b.Run(tc.name+"/legacy", func(b *testing.B) {
			b.ReportAllocs()
			rw := &muxPerfNoopResponseWriter{}
			req := new(http.Request)
			for b.Loop() {
				*req = baseReq
				legacy.ServeHTTP(rw, req)
			}
		})
		b.Run(tc.name+"/optimized", func(b *testing.B) {
			b.ReportAllocs()
			rw := &muxPerfNoopResponseWriter{}
			req := new(http.Request)
			for b.Loop() {
				*req = baseReq
				opt.ServeHTTP(rw, req)
			}
		})
	}
}
