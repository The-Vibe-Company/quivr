package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

type newsroomRerankPerfServer struct {
	srv      *httptest.Server
	mu       sync.Mutex
	batches  [][]string
	calls    atomic.Int64
	docsSent atomic.Int64
}

func newsroomRerankPerfNewServer(tb testing.TB, includeRaw bool, delay time.Duration) *newsroomRerankPerfServer {
	tb.Helper()
	s := &newsroomRerankPerfServer{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Texts []string `json:"texts"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		s.calls.Add(1)
		s.docsSent.Add(int64(len(body.Texts)))
		s.mu.Lock()
		s.batches = append(s.batches, slices.Clone(body.Texts))
		s.mu.Unlock()

		var out strings.Builder
		out.WriteByte('[')
		for i, text := range body.Texts {
			if i > 0 {
				out.WriteByte(',')
			}
			prob, raw := newsroomRerankPerfScoreText(text)
			if includeRaw {
				fmt.Fprintf(&out, `{"index":%d,"score":%.6f,"raw_score":%.6f}`, i, prob, raw)
			} else {
				fmt.Fprintf(&out, `{"index":%d,"score":%.6f}`, i, prob)
			}
		}
		out.WriteByte(']')
		_, _ = w.Write([]byte(out.String()))
	}))
	tb.Cleanup(s.srv.Close)
	return s
}

func newsroomRerankPerfScoreText(text string) (prob, raw float64) {
	var acc uint32 = 2166136261
	for i := 0; i < len(text); i++ {
		acc ^= uint32(text[i])
		acc *= 16777619
	}
	raw = float64(int(acc%1000)-500) / 100.0
	prob = 1.0 / (1.0 + math.Exp(-raw))
	return prob, raw
}

func (s *newsroomRerankPerfServer) lastBatch() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.batches) == 0 {
		return nil
	}
	return slices.Clone(s.batches[len(s.batches)-1])
}

func newsroomRerankPerfConfig(endpoint string, cacheScores bool) configuration {
	return configuration{
		RerankEndpoint:         endpoint,
		RerankProtocol:         "tei",
		RerankModel:            "cross-encoder-v1",
		RerankInstruction:      defaultRerankInstruction,
		RerankScoreSpace:       "logit",
		RerankTimeoutMS:        5000,
		RerankParallelRequests: 2,
		CacheScores:            cacheScores,
		CacheMaxEntries:        512,
		CacheTTLSeconds:        300,
	}
}

func newsroomRerankPerfSameFloatBits(a, b float64) bool {
	return math.Float64bits(a) == math.Float64bits(b)
}

func newsroomRerankPerfSameScores(a, b rerankScores) bool {
	return slices.EqualFunc(a.Prob, b.Prob, newsroomRerankPerfSameFloatBits) &&
		slices.EqualFunc(a.Raw, b.Raw, newsroomRerankPerfSameFloatBits)
}

func newsroomRerankPerfRound1Req(profile string, limit int, query string, cfgJSON string, modalities []string) *quivrplugin.SearchRequest {
	req := &quivrplugin.SearchRequest{
		Profile:       profile,
		Round:         1,
		Limit:         limit,
		Configuration: json.RawMessage(cfgJSON),
		Spaces: []quivrplugin.SearchSpace{
			{ID: "sp_text", Role: "served", Indexes: []string{"text"}, QueryModalities: []string{"text"}},
			{ID: "sp_image", Role: "served", Indexes: []string{"image"}, QueryModalities: []string{"text", "image"}},
		},
	}
	req.Query.Text = query
	req.Query.Mode = "hybrid"
	req.Scope.Modalities = modalities
	return req
}

func newsroomRerankPerfTotalK(reqs []quivrplugin.CandidateRequest) int {
	total := 0
	for _, r := range reqs {
		total += r.K
	}
	return total
}

func TestNewsroomRerankPerfWithinBatchMissDeduplicationAndOrderParity(t *testing.T) {
	srv := newsroomRerankPerfNewServer(t, true, 0)
	r := retriever{client: srv.srv.Client(), cache: &pairCache{}}
	cfg := newsroomRerankPerfConfig(srv.srv.URL, true)

	docA := "[TITLE]: Harbour Strike\n\n[LEAD]: Container cranes stopped along the east pier."
	docB := "[TITLE]: Coastal Rail\n\n[LEAD]: Electric locomotives entered service this morning."
	docC := "[TITLE]: Canal Lock\n\n[LEAD]: Maintenance crews reopened the southern lock."
	docD := "[TITLE]: Freight Tariff\n\n[LEAD]: Port operators updated quarterly handling fees."
	docE := "[TITLE]: Ferry Schedule\n\n[LEAD]: Winter crossings resumed after storm delays."

	// Cold batch containing duplicate surrogates must send only the 3 distinct
	// documents upstream and merge scores in exact original order.
	coldBatch := []string{docA, docB, docA, docC, docB, docA}
	baseline, err := r.callRerankerSharded(t.Context(), cfg, "harbour strike", coldBatch, 1)
	if err != nil {
		t.Fatal(err)
	}
	beforeCalls := srv.calls.Load()
	beforeDocs := srv.docsSent.Load()

	gotCold, sentCold, err := r.scoreDocuments(t.Context(), cfg, "org-alpha", "harbour strike", coldBatch, 1)
	if err != nil {
		t.Fatal(err)
	}
	if sentCold != 3 || srv.docsSent.Load()-beforeDocs != 3 || srv.calls.Load()-beforeCalls != 1 {
		t.Fatalf("cold dedup sent=%d upstreamDocs=%d upstreamCalls=%d; want 3, 3, 1",
			sentCold, srv.docsSent.Load()-beforeDocs, srv.calls.Load()-beforeCalls)
	}
	if wantSent := []string{docA, docB, docC}; !slices.Equal(srv.lastBatch(), wantSent) {
		t.Fatalf("upstream batch = %q; want %q", srv.lastBatch(), wantSent)
	}
	if !newsroomRerankPerfSameScores(gotCold, baseline) {
		t.Fatalf("cold deduplicated scores mismatch:\ngot  %+v\nwant %+v", gotCold, baseline)
	}
	r.cache.mu.Lock()
	tenantEntries := r.cache.tenants["org-alpha"].Len()
	r.cache.mu.Unlock()
	if tenantEntries != 3 {
		t.Fatalf("org-alpha cached entries = %d; want 3 distinct pairs", tenantEntries)
	}

	// Partial-hit batch with repeated misses must send only distinct uncached
	// documents [docD, docE] and preserve exact order for hits and misses alike.
	partialBatch := []string{docA, docD, docB, docD, docE, docD}
	wantPartial, err := r.callRerankerSharded(t.Context(), cfg, "harbour strike", partialBatch, 1)
	if err != nil {
		t.Fatal(err)
	}
	beforeCalls = srv.calls.Load()
	beforeDocs = srv.docsSent.Load()

	gotPartial, sentPartial, err := r.scoreDocuments(t.Context(), cfg, "org-alpha", "harbour strike", partialBatch, 1)
	if err != nil {
		t.Fatal(err)
	}
	if sentPartial != 2 || srv.docsSent.Load()-beforeDocs != 2 || srv.calls.Load()-beforeCalls != 1 {
		t.Fatalf("partial dedup sent=%d upstreamDocs=%d upstreamCalls=%d; want 2, 2, 1",
			sentPartial, srv.docsSent.Load()-beforeDocs, srv.calls.Load()-beforeCalls)
	}
	if wantSent := []string{docD, docE}; !slices.Equal(srv.lastBatch(), wantSent) {
		t.Fatalf("partial upstream batch = %q; want %q", srv.lastBatch(), wantSent)
	}
	if !newsroomRerankPerfSameScores(gotPartial, wantPartial) {
		t.Fatalf("partial deduplicated scores mismatch:\ngot  %+v\nwant %+v", gotPartial, wantPartial)
	}

	// Full warm hit performs zero upstream calls and returns bit-identical scores.
	beforeCalls = srv.calls.Load()
	gotWarm, sentWarm, err := r.scoreDocuments(t.Context(), cfg, "org-alpha", "harbour strike", partialBatch, 1)
	if err != nil {
		t.Fatal(err)
	}
	if sentWarm != 0 || srv.calls.Load() != beforeCalls {
		t.Fatalf("warm hit sent=%d calls=%d; want 0 and 0", sentWarm, srv.calls.Load()-beforeCalls)
	}
	if !newsroomRerankPerfSameScores(gotWarm, wantPartial) {
		t.Fatalf("warm hit scores mismatch:\ngot  %+v\nwant %+v", gotWarm, wantPartial)
	}

	// Probability-only sharded endpoint (no raw_score) leaves Raw == nil on
	// callRerankerSharded and preserves identical logitSpace() across cache hits.
	probSrv := newsroomRerankPerfNewServer(t, false, 0)
	probRet := retriever{client: probSrv.srv.Client(), cache: &pairCache{}}
	probCfg := newsroomRerankPerfConfig(probSrv.srv.URL, true)
	shardedDocs := []string{docA, docB, docC, docD}
	directProb, err := probRet.callRerankerSharded(t.Context(), probCfg, "harbour strike", shardedDocs, 2)
	if err != nil {
		t.Fatal(err)
	}
	if directProb.Raw != nil {
		t.Fatalf("callRerankerSharded allocated Raw for probability-only shards: %v", directProb.Raw)
	}
	dupProbDocs := []string{docA, docB, docA, docC, docD, docB}
	coldProb, sentProb, err := probRet.scoreDocuments(t.Context(), probCfg, "org-prob", "harbour strike", dupProbDocs, 2)
	if err != nil {
		t.Fatal(err)
	}
	if sentProb != 4 {
		t.Fatalf("probability-only dedup sent = %d; want 4", sentProb)
	}
	warmProb, sentWarmProb, err := probRet.scoreDocuments(t.Context(), probCfg, "org-prob", "harbour strike", dupProbDocs, 2)
	if err != nil || sentWarmProb != 0 {
		t.Fatalf("probability-only warm hit sent=%d err=%v", sentWarmProb, err)
	}
	if !slices.Equal(coldProb.logitSpace(), warmProb.logitSpace()) {
		t.Fatalf("probability-only logitSpace mismatch between cold and warm:\ncold=%v\nwarm=%v",
			coldProb.logitSpace(), warmProb.logitSpace())
	}
}

func TestNewsroomRerankPerfConcurrentDeduplicatedCoalescingAndTenantIsolation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	entered := make(chan []string, 4)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Texts []string `json:"texts"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		entered <- slices.Clone(body.Texts)
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		out := make([]map[string]any, len(body.Texts))
		for i, text := range body.Texts {
			p, raw := newsroomRerankPerfScoreText(text)
			out[i] = map[string]any{"index": i, "score": p, "raw_score": raw}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()

	r := retriever{client: srv.Client(), cache: &pairCache{}}
	cfg := newsroomRerankPerfConfig(srv.URL, true)

	type newsroomRerankPerfCallResult struct {
		scores rerankScores
		sent   int
		err    error
	}
	start := func(parent context.Context, org string, docs []string) (<-chan newsroomRerankPerfCallResult, <-chan struct{}) {
		watcher := &observedWait{Context: parent, waiting: make(chan struct{})}
		out := make(chan newsroomRerankPerfCallResult, 1)
		go func() {
			s, sent, err := r.scoreDocuments(watcher, cfg, org, "coastal rail", docs, 1)
			out <- newsroomRerankPerfCallResult{scores: s, sent: sent, err: err}
		}()
		return out, watcher.waiting
	}

	// Caller 1 has duplicates [alpha, alpha, beta]; Caller 2 in the same org
	// has [alpha, beta]. Both deduplicate to [alpha, beta] and coalesce onto
	// one upstream request. Caller 3 in another org must never share the flight.
	leader, _ := start(ctx, "org-one", []string{"alpha", "alpha", "beta"})
	select {
	case batch := <-entered:
		if !slices.Equal(batch, []string{"alpha", "beta"}) {
			t.Fatalf("leader sent %q; want deduplicated [alpha beta]", batch)
		}
	case <-ctx.Done():
		t.Fatal("leader did not reach upstream reranker")
	}

	coalesced, waiting := start(ctx, "org-one", []string{"alpha", "beta"})
	select {
	case <-waiting:
	case <-ctx.Done():
		t.Fatal("coalesced caller did not join active flight")
	}

	otherOrg, _ := start(ctx, "org-two", []string{"alpha", "beta"})
	select {
	case batch := <-entered:
		if !slices.Equal(batch, []string{"alpha", "beta"}) {
			t.Fatalf("other org sent %q; want [alpha beta]", batch)
		}
	case <-ctx.Done():
		t.Fatal("other org failed to start isolated upstream request")
	}

	unblock()
	resLeader := <-leader
	resCoalesced := <-coalesced
	resOther := <-otherOrg

	if resLeader.err != nil || resCoalesced.err != nil || resOther.err != nil {
		t.Fatalf("unexpected errors: leader=%v coalesced=%v other=%v", resLeader.err, resCoalesced.err, resOther.err)
	}
	if resLeader.sent != 2 || resCoalesced.sent != 0 || resOther.sent != 2 {
		t.Fatalf("sent counts leader=%d coalesced=%d other=%d; want 2, 0, 2",
			resLeader.sent, resCoalesced.sent, resOther.sent)
	}
	if len(resLeader.scores.Prob) != 3 ||
		!newsroomRerankPerfSameFloatBits(resLeader.scores.Prob[0], resLeader.scores.Prob[1]) ||
		!newsroomRerankPerfSameFloatBits(resLeader.scores.Prob[0], resCoalesced.scores.Prob[0]) ||
		!newsroomRerankPerfSameFloatBits(resLeader.scores.Prob[2], resCoalesced.scores.Prob[1]) {
		t.Fatalf("coalesced score mismatch: leader=%+v coalesced=%+v", resLeader.scores, resCoalesced.scores)
	}
	select {
	case extra := <-entered:
		t.Fatalf("unexpected extra upstream request: %q", extra)
	default:
	}

	// Multi-tenant race stress with duplicate surrogates and distinct cache keys.
	fastSrv := newsroomRerankPerfNewServer(t, true, 0)
	stressRet := retriever{client: fastSrv.srv.Client(), cache: &pairCache{}}
	stressCfg := newsroomRerankPerfConfig(fastSrv.srv.URL, true)
	stressCfg.CacheMaxEntries = 12
	orgs := []string{"tenant-a", "tenant-b", "tenant-c", "tenant-d"}
	var wg sync.WaitGroup
	errs := make(chan error, 32)
	for g := range 16 {
		wg.Go(func() {
			org := orgs[g%len(orgs)]
			localCfg := stressCfg
			if g%2 == 1 {
				localCfg.RerankInstruction = "alt-rubric"
			}
			docs := make([]string, 16)
			for i := range docs {
				docs[i] = fmt.Sprintf("%s-doc-%02d", org, i%6)
			}
			for iter := range 15 {
				query := fmt.Sprintf("query-%d", iter%3)
				got, _, err := stressRet.scoreDocuments(context.Background(), localCfg, org, query, docs, 1+g%2)
				if err != nil {
					errs <- err
					return
				}
				for i, doc := range docs {
					wantP, wantR := newsroomRerankPerfScoreText(doc)
					if math.Abs(got.Prob[i]-wantP) > 1e-5 || math.Abs(got.Raw[i]-wantR) > 1e-5 {
						errs <- fmt.Errorf("org %s doc %d mismatch: got (%v,%v) want (%v,%v)",
							org, i, got.Prob[i], got.Raw[i], wantP, wantR)
						return
					}
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	stressRet.cache.mu.Lock()
	defer stressRet.cache.mu.Unlock()
	for org, list := range stressRet.cache.tenants {
		if list.Len() > stressCfg.CacheMaxEntries {
			t.Fatalf("tenant %s exceeded CacheMaxEntries=%d with %d entries", org, stressCfg.CacheMaxEntries, list.Len())
		}
	}
}

func TestNewsroomRerankPerfDefaultProfileRound1KScaling(t *testing.T) {
	r := New()
	const shortQuery = "harbour cranes"
	const questionQuery = "Harbour strike\nWhat measures did port authorities announce?"

	cases := []struct {
		name           string
		profile        string
		limit          int
		query          string
		cfgJSON        string
		modalities     []string
		wantLegs       int
		wantDenseK     int
		wantLexK       int
		wantIncludeLed bool
	}{
		{
			name: "default_limit_5_short", profile: "default", limit: 5, query: shortQuery,
			wantLegs: 2, wantDenseK: 40, wantLexK: 30, wantIncludeLed: true,
		},
		{
			name: "default_limit_10_short", profile: "default", limit: 10, query: shortQuery,
			wantLegs: 2, wantDenseK: 40, wantLexK: 30, wantIncludeLed: true,
		},
		{
			name: "empty_profile_limit_10_question", profile: "", limit: 10, query: questionQuery,
			wantLegs: 4, wantDenseK: 40, wantLexK: 30, wantIncludeLed: true,
		},
		{
			name: "default_limit_15_question", profile: "default", limit: 15, query: questionQuery,
			wantLegs: 4, wantDenseK: 45, wantLexK: 30, wantIncludeLed: true,
		},
		{
			name: "default_limit_20_question", profile: "default", limit: 20, query: questionQuery,
			wantLegs: 4, wantDenseK: 60, wantLexK: 40, wantIncludeLed: true,
		},
		{
			name: "default_limit_25_short", profile: "default", limit: 25, query: shortQuery,
			wantLegs: 2, wantDenseK: 75, wantLexK: 50, wantIncludeLed: true,
		},
		{
			name: "default_limit_30_short", profile: "default", limit: 30, query: shortQuery,
			wantLegs: 2, wantDenseK: 90, wantLexK: 60, wantIncludeLed: true,
		},
		{
			name: "default_limit_35_full_default", profile: "default", limit: 35, query: shortQuery,
			wantLegs: 2, wantDenseK: 100, wantLexK: 60, wantIncludeLed: true,
		},
		{
			name: "default_limit_50_full_default", profile: "default", limit: 50, query: questionQuery,
			wantLegs: 4, wantDenseK: 100, wantLexK: 60, wantIncludeLed: true,
		},
		{
			name: "default_limit_120_never_starves", profile: "default", limit: 120, query: shortQuery,
			wantLegs: 2, wantDenseK: 120, wantLexK: 120, wantIncludeLed: true,
		},
		{
			name: "default_limit_0_unbounded_preserves_full", profile: "default", limit: 0, query: shortQuery,
			wantLegs: 2, wantDenseK: 100, wantLexK: 60, wantIncludeLed: true,
		},
		{
			name: "default_explicit_dense_and_lexical_overrides", profile: "default", limit: 10, query: shortQuery,
			cfgJSON:  `{"dense_k":100,"lexical_k":60}`,
			wantLegs: 2, wantDenseK: 100, wantLexK: 60, wantIncludeLed: true,
		},
		{
			name: "default_explicit_dense_only_scales_lexical", profile: "default", limit: 10, query: shortQuery,
			cfgJSON:  `{"dense_k":120}`,
			wantLegs: 2, wantDenseK: 120, wantLexK: 30, wantIncludeLed: true,
		},
		{
			name: "default_explicit_escaped_json_key", profile: "default", limit: 10, query: shortQuery,
			cfgJSON:  `{"\u0064ense_k":95}`,
			wantLegs: 2, wantDenseK: 95, wantLexK: 30, wantIncludeLed: true,
		},
		{
			name: "default_image_scope_limit_10", profile: "default", limit: 10, query: shortQuery,
			modalities: []string{"image"},
			wantLegs:   2, wantDenseK: 40, wantLexK: 30, wantIncludeLed: false,
		},
		{
			name: "deep_limit_10_preserves_full_pool", profile: "deep", limit: 10, query: questionQuery,
			cfgJSON:  `{"rerank_endpoint":"https://reranker.example.com/rerank"}`,
			wantLegs: 4, wantDenseK: 100, wantLexK: 60, wantIncludeLed: true,
		},
		{
			name: "deep_limit_10_no_endpoint_preserves_full_pool", profile: "deep", limit: 10, query: shortQuery,
			wantLegs: 2, wantDenseK: 100, wantLexK: 60, wantIncludeLed: true,
		},
		{
			name: "deep_image_scope_limit_10_caps_non_reranked_photo_depth", profile: "deep", limit: 10, query: shortQuery,
			cfgJSON:    `{"rerank_endpoint":"https://reranker.example.com/rerank"}`,
			modalities: []string{"image"},
			wantLegs:   2, wantDenseK: 30, wantLexK: 35, wantIncludeLed: false,
		},
		{
			name: "deep_image_scope_limit_10_fast_photo_fusion_4leg_caps_all_legs", profile: "deep", limit: 10, query: shortQuery,
			cfgJSON:    `{"rerank_endpoint":"https://reranker.example.com/rerank","fast_photo_full_frame_rrf":true}`,
			modalities: []string{"image"},
			wantLegs:   4, wantDenseK: 30, wantLexK: 35, wantIncludeLed: false,
		},
		{
			name: "deep_image_scope_limit_25_scales_lexical_lookahead", profile: "deep", limit: 25, query: shortQuery,
			modalities: []string{"image"},
			wantLegs:   2, wantDenseK: 30, wantLexK: 50, wantIncludeLed: false,
		},
		{
			name: "deep_image_scope_limit_50_never_starves", profile: "deep", limit: 50, query: shortQuery,
			modalities: []string{"image"},
			wantLegs:   2, wantDenseK: 50, wantLexK: 60, wantIncludeLed: false,
		},
		{
			name: "deep_image_scope_limit_120_never_starves", profile: "deep", limit: 120, query: shortQuery,
			modalities: []string{"image"},
			wantLegs:   2, wantDenseK: 120, wantLexK: 120, wantIncludeLed: false,
		},
		{
			name: "deep_image_scope_limit_0_unbounded_preserves_full", profile: "deep", limit: 0, query: shortQuery,
			modalities: []string{"image"},
			wantLegs:   2, wantDenseK: 100, wantLexK: 60, wantIncludeLed: false,
		},
		{
			name: "deep_image_scope_explicit_dense_override_respected", profile: "deep", limit: 10, query: shortQuery,
			cfgJSON:    `{"dense_k":80}`,
			modalities: []string{"image"},
			wantLegs:   2, wantDenseK: 80, wantLexK: 35, wantIncludeLed: false,
		},
		{
			name: "deep_image_scope_explicit_lexical_override_respected", profile: "deep", limit: 10, query: shortQuery,
			cfgJSON:    `{"lexical_k":55}`,
			modalities: []string{"image"},
			wantLegs:   2, wantDenseK: 30, wantLexK: 55, wantIncludeLed: false,
		},
		{
			name: "deep_text_scope_limit_10_preserves_full_pool", profile: "deep", limit: 10, query: questionQuery,
			cfgJSON:    `{"rerank_endpoint":"https://reranker.example.com/rerank"}`,
			modalities: []string{"text"},
			wantLegs:   4, wantDenseK: 100, wantLexK: 60, wantIncludeLed: true,
		},
		{
			name: "fast_limit_10_keeps_fast_caps", profile: "fast", limit: 10, query: questionQuery,
			wantLegs: 2, wantDenseK: 40, wantLexK: 30, wantIncludeLed: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := newsroomRerankPerfRound1Req(tc.profile, tc.limit, tc.query, tc.cfgJSON, tc.modalities)
			ans, err := r.Search(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			if len(ans.Requests) != tc.wantLegs {
				t.Fatalf("len(Requests) = %d, want %d: %+v", len(ans.Requests), tc.wantLegs, ans.Requests)
			}
			for i, cr := range ans.Requests {
				wantK := tc.wantDenseK
				if cr.Primitive == quivrplugin.PrimitiveBM25 {
					wantK = tc.wantLexK
				}
				if cr.K != wantK {
					t.Errorf("request[%d] (%s) K = %d, want %d", i, cr.Primitive, cr.K, wantK)
				}
				if cr.IncludeLead != tc.wantIncludeLed {
					t.Errorf("request[%d] (%s) IncludeLead = %t, want %t", i, cr.Primitive, cr.IncludeLead, tc.wantIncludeLed)
				}
			}
		})
	}
}

func TestNewsroomRerankPerfProgressiveBandAndProbeFallback(t *testing.T) {
	srv := newsroomRerankPerfNewServer(t, true, 0)
	r := retriever{client: srv.srv.Client(), cache: &pairCache{}}

	mkReq := func(limit int) *quivrplugin.SearchRequest {
		req := poolRequest(srv.srv.URL,
			`,"cache_scores":true,"rerank_depth_policy":"map_safe","rerank_band_start":30,"rerank_band_end":60`,
			strings.Repeat("T", 70), []string{"text"}, limit)
		req.OrganizationID = "org-progressive"
		return req
	}

	// Limit=60 activates Recall Band (45 head + 15 band = 60 docs); warm repeat sends 0 docs.
	cold60, err := r.Search(t.Context(), mkReq(60))
	if err != nil {
		t.Fatal(err)
	}
	if len(cold60.Ranking) != 60 {
		t.Fatalf("cold limit=60 returned %d hits, want 60", len(cold60.Ranking))
	}
	callsAfterCold := srv.calls.Load()
	warm60, err := r.Search(t.Context(), mkReq(60))
	if err != nil {
		t.Fatal(err)
	}
	if srv.calls.Load() != callsAfterCold {
		t.Fatalf("warm progressive+band hit made %d extra HTTP calls, want 0", srv.calls.Load()-callsAfterCold)
	}
	if !slices.Equal(warm60.Ranking, cold60.Ranking) {
		t.Fatalf("warm progressive+band ranking diverged from cold ranking")
	}

	// Limit=10 gates Recall Band (preRerank map skipped cleanly) and hits warm cache.
	warm10, err := r.Search(t.Context(), mkReq(10))
	if err != nil {
		t.Fatal(err)
	}
	if srv.calls.Load() != callsAfterCold {
		t.Fatalf("warm limit=10 progressive search made %d extra HTTP calls, want 0", srv.calls.Load()-callsAfterCold)
	}
	if !slices.Equal(warm10.Ranking, cold60.Ranking[:10]) {
		t.Fatalf("warm limit=10 top-10 diverged from limit=60 top-10")
	}
}

func BenchmarkNewsroomRerankPerfScoreDocumentsDeduplicated(b *testing.B) {
	srv := newsroomRerankPerfNewServer(b, true, 0)
	baseDocs := make([]string, 40)
	for i := range baseDocs {
		// 20 distinct surrogates repeated twice across a 40-doc shortlist.
		baseDocs[i] = fmt.Sprintf("[TITLE]: Dispatch %02d\n\n[LEAD]: %s", i%20, strings.Repeat("harbour cranes coastal rail ", 30))
	}

	b.Run("uncached_with_dups", func(b *testing.B) {
		r := retriever{client: srv.srv.Client(), cache: &pairCache{}}
		cfg := newsroomRerankPerfConfig(srv.srv.URL, false)
		beforeCalls, beforeDocs := srv.calls.Load(), srv.docsSent.Load()
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			if _, _, err := r.scoreDocuments(context.Background(), cfg, "org-bench", "harbour cranes", baseDocs, 1); err != nil {
				b.Fatal(err)
			}
		}
		b.StopTimer()
		b.ReportMetric(float64(srv.docsSent.Load()-beforeDocs)/float64(b.N), "docs-sent/op")
		b.ReportMetric(float64(srv.calls.Load()-beforeCalls)/float64(b.N), "http-calls/op")
	})

	b.Run("cached_cold_dedup", func(b *testing.B) {
		cfg := newsroomRerankPerfConfig(srv.srv.URL, true)
		beforeCalls, beforeDocs := srv.calls.Load(), srv.docsSent.Load()
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			r := retriever{client: srv.srv.Client(), cache: &pairCache{}}
			if _, _, err := r.scoreDocuments(context.Background(), cfg, "org-bench", "harbour cranes", baseDocs, 1); err != nil {
				b.Fatal(err)
			}
		}
		b.StopTimer()
		b.ReportMetric(float64(srv.docsSent.Load()-beforeDocs)/float64(b.N), "docs-sent/op")
		b.ReportMetric(float64(srv.calls.Load()-beforeCalls)/float64(b.N), "http-calls/op")
	})

	b.Run("cached_warm_hit", func(b *testing.B) {
		r := retriever{client: srv.srv.Client(), cache: &pairCache{}}
		cfg := newsroomRerankPerfConfig(srv.srv.URL, true)
		if _, _, err := r.scoreDocuments(context.Background(), cfg, "org-bench", "harbour cranes", baseDocs, 1); err != nil {
			b.Fatal(err)
		}
		beforeCalls, beforeDocs := srv.calls.Load(), srv.docsSent.Load()
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			if _, _, err := r.scoreDocuments(context.Background(), cfg, "org-bench", "harbour cranes", baseDocs, 1); err != nil {
				b.Fatal(err)
			}
		}
		b.StopTimer()
		b.ReportMetric(float64(srv.docsSent.Load()-beforeDocs)/float64(b.N), "docs-sent/op")
		b.ReportMetric(float64(srv.calls.Load()-beforeCalls)/float64(b.N), "http-calls/op")
	})
}

func BenchmarkNewsroomRerankPerfDeepSearchWarmVsCold(b *testing.B) {
	srv := newsroomRerankPerfNewServer(b, true, time.Millisecond)
	makeReq := func(cacheScores bool) *quivrplugin.SearchRequest {
		extra := `,"rerank_band_end":0`
		if cacheScores {
			extra += `,"cache_scores":true`
		}
		req := poolRequest(srv.srv.URL, extra, strings.Repeat("T", 50), []string{"text"}, 10)
		req.OrganizationID = "org-bench"
		return req
	}

	b.Run("cold_1ms_rtt", func(b *testing.B) {
		r := retriever{client: srv.srv.Client(), cache: &pairCache{}}
		req := makeReq(false)
		beforeCalls, beforeDocs := srv.calls.Load(), srv.docsSent.Load()
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			if _, err := r.Search(context.Background(), req); err != nil {
				b.Fatal(err)
			}
		}
		b.StopTimer()
		b.ReportMetric(float64(srv.docsSent.Load()-beforeDocs)/float64(b.N), "docs-sent/op")
		b.ReportMetric(float64(srv.calls.Load()-beforeCalls)/float64(b.N), "http-calls/op")
	})

	b.Run("warm_1ms_rtt", func(b *testing.B) {
		r := retriever{client: srv.srv.Client(), cache: &pairCache{}}
		req := makeReq(true)
		if _, err := r.Search(context.Background(), req); err != nil {
			b.Fatal(err)
		}
		beforeCalls, beforeDocs := srv.calls.Load(), srv.docsSent.Load()
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			if _, err := r.Search(context.Background(), req); err != nil {
				b.Fatal(err)
			}
		}
		b.StopTimer()
		b.ReportMetric(float64(srv.docsSent.Load()-beforeDocs)/float64(b.N), "docs-sent/op")
		b.ReportMetric(float64(srv.calls.Load()-beforeCalls)/float64(b.N), "http-calls/op")
	})
}

func BenchmarkNewsroomRerankPerfDefaultRound1FanOut(b *testing.B) {
	r := New()
	const shortQuery = "harbour cranes"
	const questionQuery = "Harbour strike\nWhat measures did port authorities announce?"

	cases := []struct {
		name    string
		profile string
		limit   int
		query   string
	}{
		{"default_limit10_2leg", "default", 10, shortQuery},
		{"default_limit10_4leg", "default", 10, questionQuery},
		{"default_limit20_4leg", "default", 20, questionQuery},
		{"default_limit50_4leg", "default", 50, questionQuery},
		{"deep_limit10_4leg", "deep", 10, questionQuery},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			req := newsroomRerankPerfRound1Req(tc.profile, tc.limit, tc.query, "", nil)
			var totalCands int64
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				ans, err := r.Search(context.Background(), req)
				if err != nil {
					b.Fatal(err)
				}
				totalCands += int64(newsroomRerankPerfTotalK(ans.Requests))
			}
			b.StopTimer()
			b.ReportMetric(float64(totalCands)/float64(b.N), "candidates/op")
		})
	}
}
