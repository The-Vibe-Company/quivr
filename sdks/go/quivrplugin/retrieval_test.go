package quivrplugin

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// deadlineRecorder answers an empty ranking and records whether its context
// had a deadline.
type deadlineRecorder struct{ bounded, called bool }

func (d *deadlineRecorder) Search(ctx context.Context, _ *SearchRequest) (*SearchAnswer, error) {
	_, d.bounded = ctx.Deadline()
	d.called = true
	return &SearchAnswer{Ranking: []RankedHit{}}, nil
}

// A profile's max_latency_ms is its latency objective, not a deadline
// (THE-813): the SDK does not cut a round there. The engine ends the request,
// and so the round's context, at the profile's hard bound.
func TestSearchRoundsAreNotCutAtTheObjective(t *testing.T) {
	plugin, err := New("../examples/fusion-retriever/quivr-plugin.yaml")
	if err != nil {
		t.Fatal(err)
	}
	recorder := &deadlineRecorder{}
	if err = plugin.Retrieval(recorder); err != nil {
		t.Fatal(err)
	}
	handler, err := plugin.Handler()
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile("../../../contracts/plugins/v0/fixtures/requests/retrieval/search-round-1.json")
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v0/contributions/retrieval/search", bytes.NewReader(body)))
	if rec.Code != 200 || !recorder.called {
		t.Fatalf("search answered %d %s", rec.Code, rec.Body)
	}
	if recorder.bounded {
		t.Fatal("the SDK gave the round a deadline of its own; only the engine's request bounds it")
	}
}

type composingRetriever struct{ t *testing.T }

func (r composingRetriever) Search(_ context.Context, q *SearchRequest) (*SearchAnswer, error) {
	if q.Budget == nil || q.Budget.RemainingCostCents != 0.5 {
		r.t.Fatalf("budget %+v", q.Budget)
	}
	if q.Round == 1 {
		return Ask(CandidateRequest{Primitive: PrimitiveProfile, Profile: &ProfileCandidates{Name: "core.retrieve/default", Limit: 10}}), nil
	}
	c := q.Served[0].Candidates[0]
	if q.Served[0].Request.Profile.Name != "core.retrieve/default" || c.Explanation != "Inner ranking" {
		r.t.Fatalf("served %+v", q.Served)
	}
	return Rank(RankedHit{SegmentID: c.SegmentID, Score: c.Score, Explanation: c.Explanation}), nil
}

// The SDK's HTTP boundary owns serialization of a profile request and
// decoding of the engine-supplied explanation and remaining budget.
func TestSDKProfileCandidates(t *testing.T) {
	root := "../../../contracts/plugins/v0/fixtures/"
	manifest, err := os.ReadFile(root + "manifests/valid/profile-candidates.json")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "quivr-plugin.yaml")
	if err = os.WriteFile(path, manifest, 0600); err != nil {
		t.Fatal(err)
	}
	p, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Manifest().Requires) != 1 || p.Manifest().Requires[0].Plugin != "core.retrieve" {
		t.Fatalf("manifest %+v", p.Manifest())
	}
	if err = p.Retrieval(composingRetriever{t}); err != nil {
		t.Fatal(err)
	}
	handler, err := p.Handler()
	if err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []string{"search-profile-budget.json", "search-profile-served.json"} {
		body, err := os.ReadFile(root + "requests/retrieval/" + fixture)
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v0/contributions/retrieval/search", bytes.NewReader(body)))
		if rec.Code != 200 {
			t.Fatalf("%s: %d %s", fixture, rec.Code, rec.Body)
		}
		var got map[string]any
		if err = json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if fixture == "search-profile-budget.json" {
			requests := got["requests"].([]any)
			request := requests[0].(map[string]any)
			if request["primitive"] != "profile" || request["k"] != nil || request["profile"].(map[string]any)["limit"] != float64(10) {
				t.Fatalf("request %s", rec.Body)
			}
		} else if got["ranking"].(map[string]any)["hits"].([]any)[0].(map[string]any)["explanation"] != "Inner ranking" {
			t.Fatalf("ranking %s", rec.Body)
		}
	}
}

type richSDKRetriever struct{ t *testing.T }

func (r richSDKRetriever) Search(_ context.Context, q *SearchRequest) (*SearchAnswer, error) {
	if q.Round == 1 {
		return Ask(CandidateRequest{
			Primitive:   PrimitiveHybrid,
			Space:       q.Spaces[0].ID,
			QueryText:   q.Query.Text,
			K:           250,
			GroupBy:     "record",
			IncludeLead: true,
		}), nil
	}
	c := q.Served[0].Candidates[0]
	if c.Title != "Harbour ferry crews begin stoppage" ||
		c.CommonMetadata == nil || c.CommonMetadata.Language != "en" || c.CommonMetadata.Source != "Harbour Wire" ||
		c.PassageOrdinal == nil || *c.PassageOrdinal != 2 ||
		c.TotalPassages != 5 ||
		c.LeadPassage != "Dockers stopped work at the northern harbour at dawn." {
		r.t.Fatalf("unexpected decoded 0.21 candidate: %+v", c)
	}
	return Rank(RankedHit{SegmentID: c.SegmentID, Score: c.Score}), nil
}

// Go SDK enforces Plugin API 0.21 gating for max_candidates > 100 and
// round-trips rich candidate metadata, passage ordinals, and include_lead.
func TestSDKRichRetrievalAndDeepCandidatePools(t *testing.T) {
	root := "../../../contracts/plugins/v0/fixtures/"
	if _, err := New(root + "manifests/invalid/retrieval-deep-pool-plugin-api-0.20.yaml"); err == nil {
		t.Fatal("expected Plugin API 0.20 manifest with max_candidates: 250 to be rejected")
	}
	p, err := New(root + "manifests/valid/retrieval-deep-pool.yaml")
	if err != nil {
		t.Fatalf("load 0.21 manifest: %v", err)
	}
	if err = p.Retrieval(richSDKRetriever{t}); err != nil {
		t.Fatal(err)
	}
	handler, err := p.Handler()
	if err != nil {
		t.Fatal(err)
	}
	secret := []byte("01234567890123456789012345678901")
	ring, err := json.Marshal(map[string]any{
		"active": "k1",
		"keys":   []map[string]any{{"id": "k1", "secret": base64.RawURLEncoding.EncodeToString(secret)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvSigningKeys, string(ring))
	sign := func(body []byte) string {
		now := time.Now().Unix()
		sum := sha256.Sum256(body)
		h, _ := json.Marshal(map[string]any{"alg": "HS256", "typ": "quivr-engine+jwt", "kid": "k1"})
		c, _ := json.Marshal(map[string]any{
			"aud": p.Manifest().ID, "plugin_id": p.Manifest().ID, "contribution": "retrieval",
			"method": http.MethodPost, "target": "/v0/contributions/retrieval/search",
			"iat": now, "exp": now + 30, "body_sha256": hex.EncodeToString(sum[:]),
		})
		enc := base64.RawURLEncoding.EncodeToString
		input := enc(h) + "." + enc(c)
		mac := hmac.New(sha256.New, secret)
		_, _ = mac.Write([]byte(input))
		return "Bearer " + input + "." + enc(mac.Sum(nil))
	}
	round1, err := os.ReadFile(root + "requests/retrieval/search-round-1.json")
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v0/contributions/retrieval/search", bytes.NewReader(round1))
	req.Header.Set("Authorization", sign(round1))
	handler.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("round 1: %d %s", rec.Code, rec.Body)
	}
	var ans map[string]any
	if err = json.Unmarshal(rec.Body.Bytes(), &ans); err != nil {
		t.Fatal(err)
	}
	req0 := ans["requests"].([]any)[0].(map[string]any)
	if req0["k"] != float64(250) || req0["include_lead"] != true {
		t.Fatalf("round 1 answer = %s; want k=250 and include_lead=true", rec.Body)
	}

	round2, err := os.ReadFile(root + "requests/retrieval/search-round-2-rich-candidates.json")
	if err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v0/contributions/retrieval/search", bytes.NewReader(round2))
	req.Header.Set("Authorization", sign(round2))
	handler.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("round 2: %d %s", rec.Code, rec.Body)
	}
}

// encodeSearchLegacy is the pre-optimization encoder, kept as the parity and
// benchmark reference: compatibility flags are resolved per request, maps are
// built unsized, and the response is assembled as map[string]any.
func (p *Plugin) encodeSearchLegacy(req *SearchRequest, a *SearchAnswer) ([]byte, string) {
	rc := p.m.Retrieval
	if a == nil {
		return nil, "Search returned no answer; return Rank() for an empty ranking"
	}
	doc := map[string]any{}
	if len(a.Requests) > 0 {
		if req.Round >= min(rc.Limits.MaxRounds, 3) {
			return nil, fmt.Sprintf("round %d is the last one; answer a ranking", req.Round)
		}
		if len(a.Requests) > rc.Limits.MaxRequests {
			return nil, fmt.Sprintf("%d requests exceed max_requests %d", len(a.Requests), rc.Limits.MaxRequests)
		}
		for i, c := range a.Requests {
			if c.Primitive == PrimitiveProfile {
				declared := false
				if c.Profile != nil {
					for _, r := range p.m.Requires {
						for _, profile := range r.Profiles {
							declared = declared || c.Profile.Name == r.Plugin+"/"+profile
						}
					}
				}
				if !resolveAPIFeatures(p.m.pluginAPI).speaks("profile_candidates") || !declared {
					return nil, fmt.Sprintf("request %d: profile must be declared in requires and supported by this Plugin API", i)
				}
			}
			limit := c.K
			if c.Profile != nil {
				limit = c.Profile.Limit
			}
			if limit < 1 || limit > rc.Limits.MaxCandidates {
				return nil, fmt.Sprintf("request %d: k %d is outside 1..max_candidates %d", i, c.K, rc.Limits.MaxCandidates)
			}
			if c.K > 100 && !strictlySpeaksRange(p.m.Compatibility.PluginAPI, "deep_candidate_pools") {
				return nil, fmt.Sprintf("request %d: k above 100 requires a plugin_api range admitting only Plugin API %s or later", i, FeatureSince["deep_candidate_pools"])
			}
			if c.IncludeLead && !strictlySpeaksRange(p.m.Compatibility.PluginAPI, "rich_retrieval_candidates") {
				return nil, fmt.Sprintf("request %d: include_lead requires a plugin_api range admitting only Plugin API %s or later", i, FeatureSince["rich_retrieval_candidates"])
			}
			if problem := multimodalRequestProblem(p.m.Compatibility.PluginAPI, req, c); problem != "" {
				return nil, fmt.Sprintf("request %d: %s", i, problem)
			}
		}
		doc["requests"] = a.Requests
	} else {
		served := map[string]bool{}
		for _, s := range req.Served {
			for _, c := range s.Candidates {
				served[c.SegmentID] = true
			}
		}
		if len(a.Ranking) > req.Limit {
			return nil, fmt.Sprintf("%d hits exceed the search's limit %d", len(a.Ranking), req.Limit)
		}
		seen := map[string]bool{}
		for i, h := range a.Ranking {
			if !served[h.SegmentID] || seen[h.SegmentID] {
				return nil, fmt.Sprintf("hit %d: segment %q was not served in this search, or is ranked twice", i, h.SegmentID)
			}
			seen[h.SegmentID] = true
		}
		hits := a.Ranking
		if hits == nil {
			hits = []RankedHit{}
		}
		doc["ranking"] = map[string]any{"hits": hits}
	}
	if a.Usage != nil {
		doc["usage"] = a.Usage
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		return nil, "the answer is not JSON-encodable: " + err.Error()
	}
	body := buf.Bytes()
	if len(body) > rc.Limits.MaxResponseBytes {
		return nil, fmt.Sprintf("the response is %d bytes; max_response_bytes is %d", len(body), rc.Limits.MaxResponseBytes)
	}
	if err := validate("plugins/v0/retrieval-search-response.schema.json", body); err != nil {
		return nil, "the answer does not match the response schema: " + err.Error()
	}
	return body, ""
}

func retrievalFixturePlugin(t testing.TB, name string) *Plugin {
	t.Helper()
	p, err := New("../../../contracts/plugins/v0/fixtures/manifests/valid/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func paritySearchRequest() *SearchRequest {
	req := &SearchRequest{Round: 1, Limit: 3}
	req.Served = []ServedRequest{{
		Round:        1,
		RequestIndex: 0,
		Candidates: []Candidate{
			{SegmentID: "seg_a", Score: 1.5},
			{SegmentID: "seg_b", Score: 1},
		},
	}}
	return req
}

func parityRequestAnswer() *SearchAnswer {
	return &SearchAnswer{
		Requests: []CandidateRequest{
			{Primitive: PrimitiveHybrid, QueryText: "harbour strike", Space: "example.words.small@1", K: 250, IncludeLead: true},
			{Primitive: PrimitiveBM25, QueryText: "dockers", Field: FieldLexical, K: 5},
		},
		Usage: &Usage{PaidCalls: 2, CostCents: 0.5},
	}
}

func parityRankingAnswer() *SearchAnswer {
	return &SearchAnswer{
		Ranking: []RankedHit{
			{SegmentID: "seg_a", Score: 1.5, Explanation: "best"},
			{SegmentID: "seg_b", Score: 1},
		},
		Usage: &Usage{PaidCalls: 1, CostCents: 0.25},
	}
}

func TestEncodeSearchMatchesLegacyResponseAndErrors(t *testing.T) {
	deepPool := retrievalFixturePlugin(t, "retrieval-deep-pool.yaml")
	older := retrievalFixturePlugin(t, "retrieval.yaml")
	profile := retrievalFixturePlugin(t, "profile-candidates.json")
	req := paritySearchRequest()
	lastRound := paritySearchRequest()
	lastRound.Round = 2
	tooManyHits := paritySearchRequest()
	tooManyHits.Limit = 1
	missingHit := paritySearchRequest()
	duplicateHit := paritySearchRequest()
	deep := parityRequestAnswer()
	olderDeepPlugin := retrievalFixturePlugin(t, "retrieval.yaml")
	olderDeepPlugin.m.Retrieval.Limits.MaxCandidates = 250
	olderDeep := &SearchAnswer{Requests: []CandidateRequest{{Primitive: PrimitiveHybrid, Space: "example.words.small@1", K: 250, IncludeLead: true}}}
	olderLead := &SearchAnswer{Requests: []CandidateRequest{{Primitive: PrimitiveHybrid, Space: "example.words.small@1", K: 5, IncludeLead: true}}}
	undeclaredProfile := &SearchAnswer{Requests: []CandidateRequest{{Primitive: PrimitiveProfile, Profile: &ProfileCandidates{Name: "other.retrieve/default", Limit: 5}}}}
	cases := []struct {
		name   string
		p      *Plugin
		req    *SearchRequest
		answer *SearchAnswer
	}{
		{name: "requests", p: deepPool, req: req, answer: deep},
		{name: "ranking", p: deepPool, req: req, answer: parityRankingAnswer()},
		{name: "empty ranking", p: deepPool, req: req, answer: Rank()},
		{name: "nil answer", p: deepPool, req: req, answer: nil},
		{name: "last round", p: deepPool, req: lastRound, answer: deep},
		{name: "too many hits", p: deepPool, req: tooManyHits, answer: parityRankingAnswer()},
		{name: "missing hit", p: deepPool, req: missingHit, answer: &SearchAnswer{Ranking: []RankedHit{{SegmentID: "seg_missing", Score: 1}}}},
		{name: "duplicate hit", p: deepPool, req: duplicateHit, answer: &SearchAnswer{Ranking: []RankedHit{{SegmentID: "seg_a", Score: 2}, {SegmentID: "seg_a", Score: 1}}}},
		{name: "deep pool refused", p: olderDeepPlugin, req: req, answer: olderDeep},
		{name: "include lead refused", p: older, req: req, answer: olderLead},
		{name: "profile", p: profile, req: req, answer: &SearchAnswer{Requests: []CandidateRequest{{Primitive: PrimitiveProfile, Profile: &ProfileCandidates{Name: "core.retrieve/default", Limit: 10}}}}},
		{name: "undeclared profile", p: profile, req: req, answer: undeclaredProfile},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wantBody, wantProblem := tc.p.encodeSearchLegacy(tc.req, tc.answer)
			gotBody, gotProblem := tc.p.encodeSearch(tc.req, tc.answer)
			if gotProblem != wantProblem {
				t.Fatalf("problem = %q; legacy %q", gotProblem, wantProblem)
			}
			if !bytes.Equal(gotBody, wantBody) {
				t.Fatalf("body = %s; legacy %s", gotBody, wantBody)
			}
		})
	}
}

func TestCachedCompatibilityFlagsMatchUncachedChecks(t *testing.T) {
	ranges := []string{">=0.21.0 <0.22.0", ">=0.7.0 <0.8.0", ">=0.21.0 <0.24.0", "", "garbage"}
	versions := []string{"0.20.0", "0.21.0", "0.23.0", "0.28.0"}
	for _, r := range ranges {
		for feature := range FeatureSince {
			if got, want := cachedStrictlySpeaksRange(r, feature), strictlySpeaksRange(r, feature); got != want {
				t.Fatalf("cachedStrictlySpeaksRange(%q, %q) = %v; want %v", r, feature, got, want)
			}
		}
	}
	for _, v := range versions {
		for feature := range FeatureSince {
			if got, want := cachedVersionSpeaks(v, feature), resolveAPIFeatures(v).speaks(feature); got != want {
				t.Fatalf("cachedVersionSpeaks(%q, %q) = %v; want %v", v, feature, got, want)
			}
		}
	}
}

func BenchmarkEncodeSearchRequests(b *testing.B) {
	p := retrievalFixturePlugin(b, "retrieval-deep-pool.yaml")
	req := paritySearchRequest()
	answer := &SearchAnswer{
		Requests: []CandidateRequest{
			{Primitive: PrimitiveHybrid, QueryText: "harbour strike", Space: "example.words.small@1", K: 250, IncludeLead: true},
			{Primitive: PrimitiveHybrid, QueryText: "harbour strike", Space: "example.words.small@1", K: 250, IncludeLead: true},
			{Primitive: PrimitiveHybrid, QueryText: "harbour strike", Space: "example.words.small@1", K: 250, IncludeLead: true},
			{Primitive: PrimitiveHybrid, QueryText: "harbour strike", Space: "example.words.small@1", K: 250, IncludeLead: true},
		},
		Usage: &Usage{PaidCalls: 2, CostCents: 0.5},
	}
	for _, legacy := range []bool{true, false} {
		name := "cached"
		if legacy {
			name = "legacy"
		}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				var body []byte
				var problem string
				if legacy {
					body, problem = p.encodeSearchLegacy(req, answer)
				} else {
					body, problem = p.encodeSearch(req, answer)
				}
				if problem != "" || len(body) == 0 {
					b.Fatalf("problem %q body %d", problem, len(body))
				}
			}
		})
	}
}

func BenchmarkEncodeSearchRanking(b *testing.B) {
	p := retrievalFixturePlugin(b, "retrieval-deep-pool.yaml")
	req := &SearchRequest{Round: 2, Limit: 50}
	served := make([]Candidate, 0, 50)
	hits := make([]RankedHit, 0, 50)
	for i := range 50 {
		id := fmt.Sprintf("seg_%02d", i)
		served = append(served, Candidate{SegmentID: id, Score: float64(50 - i)})
		hits = append(hits, RankedHit{SegmentID: id, Score: float64(50 - i), Explanation: "ranked by hybrid score"})
	}
	req.Served = []ServedRequest{{Round: 1, Candidates: served}}
	answer := &SearchAnswer{Ranking: hits, Usage: &Usage{PaidCalls: 1, CostCents: 0.25}}
	for _, legacy := range []bool{true, false} {
		name := "typed"
		if legacy {
			name = "legacy"
		}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				var body []byte
				var problem string
				if legacy {
					body, problem = p.encodeSearchLegacy(req, answer)
				} else {
					body, problem = p.encodeSearch(req, answer)
				}
				if problem != "" || len(body) == 0 {
					b.Fatalf("problem %q body %d", problem, len(body))
				}
			}
		})
	}
}
