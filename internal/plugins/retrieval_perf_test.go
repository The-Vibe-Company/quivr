package plugins

import (
	"fmt"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The legacy* functions below are the pre-optimization implementation of
// CheckSearchOutput, kept verbatim as the parity oracle: every Issue code,
// path and message the optimized path returns must match them byte for byte.

func legacyCheckSearchOutput(raw []byte, request SearchRequest, m *Manifest) []Issue {
	if limit := RetrievalMaxResponseBytes(m); len(raw) > limit {
		return []Issue{{Code: CodeResponseTooLarge, Message: fmt.Sprintf("the response is %d bytes; the limit is %d (declared max_response_bytes, capped by the engine at %d)", len(raw), limit, EngineRetrievalMaxResponseBytes)}}
	}
	if issues := ValidateDocument("retrieval-search-response.schema.json", raw); len(issues) > 0 {
		return issues
	}
	answer, err := DecodeSearch(raw)
	if err != nil {
		return []Issue{{Code: CodeSchema, Message: err.Error()}}
	}
	if answer.Ranking != nil {
		return legacyRankingIssues(answer.Ranking.Hits, request)
	}
	return legacyRequestIssues(answer.Requests, request, m)
}

func legacyRequestIssues(requests []CandidateRequest, request SearchRequest, m *Manifest) []Issue {
	var issues []Issue
	if rounds := RetrievalMaxRounds(m); request.Round >= rounds {
		issues = append(issues, Issue{Code: CodeTooManyRounds, Path: "/requests",
			Message: fmt.Sprintf("round %d of at most %d asks for more candidates; the last round must answer a ranking", request.Round, rounds)})
	}
	if limit := retrievalMaxRequests(m); len(requests) > limit {
		issues = append(issues, Issue{Code: CodeTooManyRequests, Path: "/requests",
			Message: fmt.Sprintf("%d candidate requests; the manifest declares at most %d per round (limits.max_requests)", len(requests), limit)})
	}
	spaces := map[string]SearchSpace{}
	ids := []string{}
	for _, s := range request.Spaces {
		spaces[s.ID] = s
		ids = append(ids, s.ID)
	}
	maxK := retrievalMaxCandidates(m)
	for i, c := range requests {
		path := fmt.Sprintf("/requests/%d", i)
		if c.Limit() > maxK {
			issues = append(issues, Issue{Code: CodeCandidateLimit, Path: path + "/k",
				Message: fmt.Sprintf("limit is %d; the manifest declares at most %d candidates per request (limits.max_candidates)", c.Limit(), maxK)})
		} else if c.K > LegacyMaxRetrievalCandidates {
			if !m.SupportsDeepCandidatePools() {
				issues = append(issues, Issue{Code: CodeCandidateLimit, Path: path + "/k",
					Message: fmt.Sprintf("k above %d requires a plugin_api range admitting only Plugin API %s or later", LegacyMaxRetrievalCandidates, FeatureSince(FeatureDeepCandidatePools))})
			}
		}
		if (c.QueryBlobID != "" || c.Filter != nil && len(c.Filter.Modalities) > 0) && !m.SupportsMultimodalRetrieval() {
			field := "query_blob_id"
			if c.QueryBlobID == "" {
				field = "filter/modalities"
			}
			issues = append(issues, Issue{Code: CodeIncompatiblePluginAPI, Path: path + "/" + field,
				Message: fmt.Sprintf("%s requires a plugin_api range admitting only Plugin API %s or later", field, FeatureSince(FeatureMultimodalRetrieval))})
		}
		if c.Filter != nil && (len(c.Filter.RegionLabels) > 0 || len(c.Filter.ExcludeRegionLabels) > 0) && !m.SupportsRegionFilters() {
			issues = append(issues, Issue{Code: CodeIncompatiblePluginAPI, Path: path + "/filter",
				Message: fmt.Sprintf("region_labels and exclude_region_labels require a plugin_api range admitting only Plugin API %s or later", FeatureSince(FeatureRegionFilters))})
		}
		if c.Filter != nil && slices.Contains(c.Filter.RegionLabels, "") && !m.strictlySpeaks(FeatureUnlabeledRegionFilter) {
			issues = append(issues, Issue{Code: CodeIncompatiblePluginAPI, Path: path + "/filter/region_labels",
				Message: fmt.Sprintf("an empty region label requires a plugin_api range admitting only Plugin API %s or later", FeatureSince(FeatureUnlabeledRegionFilter))})
		}
		if c.KeywordMatch != nil && !m.SupportsKeywordMatch() {
			issues = append(issues, Issue{Code: CodeIncompatiblePluginAPI, Path: path + "/keyword_match",
				Message: fmt.Sprintf("keyword_match requires a plugin_api range admitting only Plugin API %s or later", FeatureSince(FeatureKeywordMatch))})
		}
		if c.QueryBlobID != "" && (request.Query.Modality != QueryModalityImage || c.QueryBlobID != request.Query.BlobID) {
			issues = append(issues, Issue{Code: CodeUnknownQueryBlob, Path: path + "/query_blob_id",
				Message: fmt.Sprintf("query Blob %q is not the search's query Blob; a request may only rank by the Blob the caller searched with", c.QueryBlobID)})
		}
		if c.IncludeLead && !m.SupportsRichRetrievalCandidates() {
			issues = append(issues, Issue{Code: CodeIncompatiblePluginAPI, Path: path + "/include_lead",
				Message: fmt.Sprintf("include_lead requires a plugin_api range admitting only Plugin API %s or later", FeatureSince(FeatureRichRetrievalCandidates))})
		}
		if c.Thumbnails != 0 {
			switch {
			case !m.SupportsCandidateThumbnails():
				issues = append(issues, Issue{Code: CodeIncompatiblePluginAPI, Path: path + "/thumbnails",
					Message: fmt.Sprintf("thumbnails requires a plugin_api range admitting only Plugin API %s or later", FeatureSince(FeatureCandidateThumbnails))})
			case c.Thumbnails < 0 || c.Thumbnails > MaxCandidateThumbnails:
				issues = append(issues, Issue{Code: CodeCandidateLimit, Path: path + "/thumbnails",
					Message: fmt.Sprintf("thumbnails is %d; a request attaches 0 to %d thumbnails", c.Thumbnails, MaxCandidateThumbnails)})
			}
		}
		if c.Primitive == PrimitiveProfile {
			r, _ := ParseRange(m.Compatibility.PluginAPI)
			_, admitted := admitsFeature(r, FeatureProfileCandidates)
			if !admitted || c.Profile == nil || !m.RequiresProfile(c.Profile.Name) {
				issues = append(issues, Issue{Code: CodePluginDependency, Path: path + "/profile", Message: "profile candidates require the profile-candidates feature and a full profile name declared in requires"})
			}
			if c.Profile != nil && c.Profile.Mode != "" {
				if _, admitted := admitsFeature(r, FeatureProfileCandidateMode); !admitted {
					issues = append(issues, Issue{Code: CodePluginDependency, Path: path + "/profile/mode", Message: "profile mode requires the profile-candidate-mode feature"})
				}
			}
		}
		if c.Primitive != PrimitiveBM25 && c.Primitive != PrimitiveProfile {
			space, known := spaces[c.Space]
			switch {
			case !known:
				issues = append(issues, Issue{Code: CodeUnknownSpace, Path: path + "/space",
					Message: fmt.Sprintf("space %q is not one of the spaces this search offers (%v)", c.Space, ids)})
			case c.Vector != nil && len(c.Vector) != space.Dimensions:
				issues = append(issues, Issue{Code: CodeDimensionMismatch, Path: path + "/vector",
					Message: fmt.Sprintf("%d numbers; space %q has %d dimensions", len(c.Vector), c.Space, space.Dimensions)})
			case c.QueryBlobID != "" && !slices.Contains(space.QueryModalities, QueryModalityImage):
				issues = append(issues, Issue{Code: CodeUnknownSpace, Path: path + "/space",
					Message: fmt.Sprintf("space %q encodes no image query (query modalities %v)", c.Space, space.QueryModalities)})
			case c.Vector == nil && c.QueryBlobID == "" && !slices.Contains(space.QueryModalities, QueryModalityText):
				issues = append(issues, Issue{Code: CodeUnknownSpace, Path: path + "/space",
					Message: fmt.Sprintf("space %q encodes no text query (query modalities %v)", c.Space, space.QueryModalities)})
			}
			for j, x := range c.Vector {
				if math.IsInf(float64(float32(x)), 0) {
					issues = append(issues, Issue{Code: CodeInvalidVector, Path: fmt.Sprintf("%s/vector/%d", path, j), Message: fmt.Sprintf("%v does not fit a finite 32-bit float", x)})
					break
				}
			}
		}
		if c.Filter != nil && len(request.Scope.Modalities) > 0 {
			for j, modality := range c.Filter.Modalities {
				if !slices.Contains(request.Scope.Modalities, modality) {
					issues = append(issues, Issue{Code: CodeFilterOutsideScope, Path: fmt.Sprintf("%s/filter/modalities/%d", path, j),
						Message: fmt.Sprintf("modality %q is outside the search's scope %v; a filter narrows the scope, never widens it", modality, request.Scope.Modalities)})
				}
			}
		}
		if c.Filter != nil && len(request.Scope.SourceNamespaces) > 0 {
			for j, ns := range c.Filter.SourceNamespaces {
				if !slices.Contains(request.Scope.SourceNamespaces, ns) {
					issues = append(issues, Issue{Code: CodeFilterOutsideScope, Path: fmt.Sprintf("%s/filter/source_namespaces/%d", path, j),
						Message: fmt.Sprintf("Source Namespace %q is outside the search's scope %v; a filter narrows the scope, never widens it", ns, request.Scope.SourceNamespaces)})
				}
			}
		}
	}
	return issues
}

func legacyRankingIssues(hits []RankedHit, request SearchRequest) []Issue {
	var issues []Issue
	if len(hits) > request.Limit {
		issues = append(issues, Issue{Code: CodeTooManyHits, Path: "/ranking/hits",
			Message: fmt.Sprintf("%d hits; the search asks for at most %d (limit)", len(hits), request.Limit)})
	}
	served := map[string]bool{}
	for _, s := range request.Served {
		for _, c := range s.Candidates {
			served[c.SegmentID] = true
		}
	}
	seen := map[string]int{}
	for i, h := range hits {
		path := fmt.Sprintf("/ranking/hits/%d/segment_id", i)
		if first, dup := seen[h.SegmentID]; dup {
			issues = append(issues, Issue{Code: CodeDuplicateHit, Path: path,
				Message: fmt.Sprintf("segment %q repeats /ranking/hits/%d; rank each segment once", h.SegmentID, first)})
			continue
		}
		seen[h.SegmentID] = i
		if !served[h.SegmentID] {
			issues = append(issues, Issue{Code: CodeUnservedCandidate, Path: path,
				Message: fmt.Sprintf("segment %q was never served in this search; a ranking holds only candidates the core served, which it has authorized", h.SegmentID)})
		}
	}
	return issues
}

// legacyJudge is the pre-optimization RetrievalSession.Judge: check, then
// decode again.
func legacyJudge(raw []byte, request SearchRequest, m *Manifest) (SearchAnswer, []Issue) {
	if issues := legacyCheckSearchOutput(raw, request, m); len(issues) > 0 {
		return SearchAnswer{}, issues
	}
	answer, err := DecodeSearch(raw)
	if err != nil {
		return SearchAnswer{}, []Issue{{Code: CodeSchema, Message: err.Error()}}
	}
	return answer, nil
}

// legacyServed is the pre-optimization linear RetrievalSession.Served.
func legacyServed(served []ServedRequest, segmentID string) (Candidate, bool) {
	for _, r := range served {
		for _, c := range r.Candidates {
			if c.SegmentID == segmentID {
				return c, true
			}
		}
	}
	return Candidate{}, false
}

// additionalProperties matches the schema library's message listing the
// properties an object may not hold.
var additionalProperties = regexp.MustCompile(`^additional properties (.*) not allowed$`)

// sameRetrievalIssues compares issues byte for byte, in order. The one exception is a
// list made only of schema violations, which ValidateDocument reports: the
// schema library walks objects in map order, so the reference implementation
// itself returns those leaves (and the names inside an "additional
// properties" message) in a different order from one call to the next. Such
// lists are compared as sorted multisets of byte-identical issues instead.
func sameRetrievalIssues(got, want []Issue) bool {
	if reflect.DeepEqual(got, want) {
		return true
	}
	if len(got) != len(want) || !allSchemaViolations(got) || !allSchemaViolations(want) {
		return false
	}
	return reflect.DeepEqual(canonicalSchemaIssues(got), canonicalSchemaIssues(want))
}

func allSchemaViolations(issues []Issue) bool {
	for _, issue := range issues {
		if issue.Code != CodeSchema {
			return false
		}
	}
	return true
}

func canonicalSchemaIssues(issues []Issue) []Issue {
	out := slices.Clone(issues)
	for i, issue := range out {
		if m := additionalProperties.FindStringSubmatch(issue.Message); m != nil {
			names := strings.Split(m[1], ", ")
			slices.Sort(names)
			out[i].Message = "additional properties " + strings.Join(names, ", ") + " not allowed"
		}
	}
	slices.SortFunc(out, func(a, b Issue) int {
		return strings.Compare(a.Path+"\x00"+a.Message, b.Path+"\x00"+b.Message)
	})
	return out
}

func retrievalPerfManifest(apiRange string, maxCand, maxResponse int) *Manifest {
	return &Manifest{
		ID:            "example.retriever",
		Version:       "1.0.0",
		Compatibility: Compatibility{Engine: ">=0.1.0 <0.3.0", PluginAPI: apiRange},
		Requires:      []Requirement{{Plugin: "core.retrieve", Version: ">=0.1.0 <1.0.0", Profiles: []string{"default"}}},
		Contributions: Contributions{
			Retrieval: &Retrieval{
				Profiles: map[string]RetrievalProfile{"default": {MaxLatencyMS: 500, MaxCostCents: 1}},
				Limits:   RetrievalLimits{MaxRounds: 3, MaxRequests: 2, MaxCandidates: maxCand, MaxResponseBytes: maxResponse},
			},
		},
	}
}

func perfManifests() map[string]*Manifest {
	return map[string]*Manifest{
		"0.20":     retrievalPerfManifest(">=0.20.0 <0.21.0", 300, 1<<20),
		"0.21":     retrievalPerfManifest(">=0.21.0 <0.22.0", 300, 1<<20),
		"0.24":     retrievalPerfManifest(">=0.24.0 <0.25.0", 300, 1<<20),
		"0.26":     retrievalPerfManifest(">=0.26.0 <0.27.0", 50, 1<<20),
		"0.27":     retrievalPerfManifest(">=0.27.0 <0.28.0", 400, 1<<20),
		"wide":     retrievalPerfManifest(">=0.7.0 <0.28.0", 50, 1<<20),
		"tiny-max": retrievalPerfManifest(">=0.27.0 <0.28.0", 50, 256),
	}
}

// perfServed builds rounds x requests x perRequest served candidates; ids
// repeat across rounds so first-occurrence semantics are exercised.
func perfServed(rounds, requests, perRequest int) []ServedRequest {
	var served []ServedRequest
	for r := 1; r <= rounds; r++ {
		for q := range requests {
			cands := make([]Candidate, perRequest)
			for c := range cands {
				cands[c] = Candidate{SegmentID: fmt.Sprintf("seg-%d-%d", q, c), RecordID: fmt.Sprintf("rec-%d-%d-%d", r, q, c), Score: float64(c)}
			}
			served = append(served, ServedRequest{Round: r, RequestIndex: q, Request: CandidateRequest{Primitive: PrimitiveBM25, QueryText: "q", K: perRequest}, Candidates: cands})
		}
	}
	return served
}

func perfRequest(served []ServedRequest) SearchRequest {
	return SearchRequest{
		Round:   2,
		Limit:   10,
		Profile: "default",
		Query:   SearchQuery{Text: "harbour", Mode: "hybrid", Modality: QueryModalityImage, BlobID: "blob-1"},
		Scope:   SearchScope{CorpusIDs: []string{"c"}, SourceNamespaces: []string{"ns-a", "ns-b"}, Modalities: []string{"text", "image"}},
		Spaces: []SearchSpace{
			{ID: "text-space", Dimensions: 3, QueryModalities: []string{QueryModalityText}},
			{ID: "image-space", Dimensions: 3, QueryModalities: []string{QueryModalityImage}},
		},
		Served: served,
	}
}

func rankingBody(ids ...string) string {
	var b strings.Builder
	b.WriteString(`{"ranking":{"hits":[`)
	for i, id := range ids {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"segment_id":%q,"score":%d.5,"explanation":"rank %d"}`, id, len(ids)-i, i)
	}
	b.WriteString(`]},"usage":{"paid_calls":1,"cost_cents":0.25}}`)
	return b.String()
}

func manyIDs(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("seg-%d-%d", i%4, i%50)
	}
	return ids
}

// searchAnswerCorpus covers valid answers and every failure family: syntax,
// unknown fields, wrong types, bounds, duplicate keys, duplicate hits,
// unserved candidates, request rules and Plugin API feature gates.
func searchAnswerCorpus() []string {
	long := strings.Repeat("é", 1024)
	bodies := []string{
		// Valid and nearly valid rankings.
		`{"ranking":{"hits":[]}}`,
		` {"ranking" : { "hits" : [ ] } } ` + "\n",
		`{"ranking":{"hits":[{"segment_id":"seg-0-1","score":1}]}}`,
		`{"usage":{},"ranking":{"hits":[{"score":-1.5e-3,"segment_id":"seg-0-1"}]}}`,
		`{"ranking":{"hits":[{"segment_id":"seg-0-1","score":0,"explanation":"` + long + `"}]}}`,
		`{"ranking":{"hits":[{"segment_id":"seg-0-1","score":0,"explanation":"` + long + `e"}]}}`,
		`{"ranking":{"hits":[{"segment_id":"seg-0-1","score":0,"explanation":"caf\u00e9 \"q\" \\ \/ \n"}]}}`,
		`{"ranking":{"hits":[{"segment_id":"seg\u002d0-1","score":0}]}}`,
		`{"ranking":{"hits":[{"segment_id":"\ud800","score":0}]}}`,
		`{"ranking":{"hits":[{"segment_id":"seg-0-1","score":0,"explanation":"bad \x"}]}}`,
		"{\"ranking\":{\"hits\":[{\"segment_id\":\"\xff\xfe\",\"score\":0}]}}",
		"{\"ranking\":{\"hits\":[{\"segment_id\":\"tab\there\",\"score\":0}]}}",
		rankingBody("seg-0-1", "seg-1-2", "seg-2-3"),
		rankingBody(manyIDs(50)...),
		rankingBody(manyIDs(51)...),
		rankingBody("seg-0-1", "seg-0-1", "seg-1-1", "seg-0-1"),
		rankingBody("never-served", "seg-0-1", "never-served"),
		rankingBody("seg-0-1", "seg-0-2", "seg-0-3", "seg-0-4", "seg-0-5", "seg-0-6", "seg-0-7", "seg-0-8", "seg-0-9", "seg-0-10", "seg-0-11"),
		// Schema failures.
		``, `null`, `[]`, `{}`, `"x"`, `{"ranking":null}`, `{"ranking":{}}`, `{"ranking":{"hits":null}}`,
		`{"ranking":{"hits":[]}} x`, `{"ranking":{"hits":[]}}{}`, `{"ranking":{"hits":[],}}`, `{"ranking":{"hits":[1,]}}`,
		`{"ranking":{"hits":[{"segment_id":"","score":1}]}}`,
		`{"ranking":{"hits":[{"segment_id":"a"}]}}`,
		`{"ranking":{"hits":[{"score":1}]}}`,
		`{"ranking":{"hits":[{"segment_id":7,"score":1}]}}`,
		`{"ranking":{"hits":[{"segment_id":"a","score":"1"}]}}`,
		`{"ranking":{"hits":[{"segment_id":"a","score":1e400}]}}`,
		`{"ranking":{"hits":[{"segment_id":"a","score":-0}]}}`,
		`{"ranking":{"hits":[{"segment_id":"a","score":01}]}}`,
		`{"ranking":{"hits":[{"segment_id":"a","score":1.}]}}`,
		`{"ranking":{"hits":[{"segment_id":"a","score":NaN}]}}`,
		`{"ranking":{"hits":[{"segment_id":"a","score":1,"explanation":""}]}}`,
		`{"ranking":{"hits":[{"segment_id":"a","score":1,"explanation":null}]}}`,
		`{"ranking":{"hits":[{"segment_id":"a","score":1,"extra":true}]}}`,
		`{"ranking":{"hits":[{"Segment_ID":"a","score":1}]}}`,
		`{"ranking":{"hits":[],"extra":1}}`,
		`{"Ranking":{"hits":[]}}`,
		`{"ranking":{"hits":[]},"extra":1}`,
		`{"ranking":{"hits":[]},"requests":[{"primitive":"bm25","query_text":"q","k":1}]}`,
		`{"ranking":{"hits":[]},"ranking":{"hits":[{"segment_id":"never","score":1}]}}`,
		`{"ranking":{"hits":[{"segment_id":"a","score":1}]},"ranking":{"hits":[]}}`,
		`{"ranking":{"hits":[{"segment_id":"a","segment_id":"","score":1}]}}`,
		`{"ranking":{"hits":[{"segment_id":"seg-0-1","score":1,"score":"x"}]}}`,
		`{"ranking":{"hits":[],"hits":[]}}`,
		`{"ranking":{"hits":[]},"usage":{"paid_calls":-1}}`,
		`{"ranking":{"hits":[]},"usage":{"paid_calls":1.0}}`,
		`{"ranking":{"hits":[]},"usage":{"paid_calls":1e2}}`,
		`{"ranking":{"hits":[]},"usage":{"paid_calls":99999999999999999999}}`,
		`{"ranking":{"hits":[]},"usage":{"cost_cents":-0.5}}`,
		`{"ranking":{"hits":[]},"usage":{"cost_cents":-0}}`,
		`{"ranking":{"hits":[]},"usage":{"cost_cents":"1"}}`,
		`{"ranking":{"hits":[]},"usage":{"cost_cents":1,"cost_cents":2}}`,
		`{"ranking":{"hits":[]},"usage":{"tokens":2}}`,
		`{"ranking":{"hits":[]},"usage":null}`,
		"\ufeff{\"ranking\":{\"hits\":[]}}",
		// Requests and their rules.
		`{"requests":[]}`,
		`{"requests":[{"primitive":"bm25","query_text":"harbour","k":10}]}`,
		`{"requests":[{"primitive":"bm25","query_text":"harbour","k":10}],"usage":{"paid_calls":2,"cost_cents":5}}`,
		`{"requests":[{"primitive":"bm25","query_text":"harbour","k":10},{"primitive":"bm25","query_text":"b","k":10},{"primitive":"bm25","query_text":"c","k":10}]}`,
		`{"requests":[{"primitive":"bm25","query_text":"harbour","k":250}]}`,
		`{"requests":[{"primitive":"bm25","query_text":"harbour","k":150}]}`,
		`{"requests":[{"primitive":"bm25","query_text":"harbour","k":401}]}`,
		`{"requests":[{"primitive":"bm25","query_text":"harbour","k":10,"include_lead":true}]}`,
		`{"requests":[{"primitive":"bm25","query_text":"harbour","k":10,"thumbnails":5}]}`,
		`{"requests":[{"primitive":"bm25","query_text":"harbour","k":10,"keyword_match":{"operator":"and"}}]}`,
		`{"requests":[{"primitive":"bm25","query_text":"harbour","k":10,"filter":{"region_labels":["joint",""]}}]}`,
		`{"requests":[{"primitive":"bm25","query_text":"harbour","k":10,"filter":{"region_labels":["joint"],"exclude_region_labels":["crop"]}}]}`,
		`{"requests":[{"primitive":"bm25","query_text":"harbour","k":10,"filter":{"modalities":["text","audio"],"source_namespaces":["ns-a","ns-z","ns-y"]}}]}`,
		`{"requests":[{"primitive":"near_vector","space":"text-space","vector":[1,2],"k":10}]}`,
		`{"requests":[{"primitive":"near_vector","space":"text-space","vector":[1,2,1e300],"k":10}]}`,
		`{"requests":[{"primitive":"near_vector","space":"missing","query_text":"x","k":10}]}`,
		`{"requests":[{"primitive":"near_vector","space":"image-space","query_text":"x","k":10}]}`,
		`{"requests":[{"primitive":"near_vector","space":"text-space","query_blob_id":"blob-1","k":10}]}`,
		`{"requests":[{"primitive":"near_vector","space":"image-space","query_blob_id":"blob-2","k":10}]}`,
		`{"requests":[{"primitive":"hybrid","space":"text-space","query_text":"x","alpha":0.3,"fusion":"ranked","k":10}]}`,
		`{"requests":[{"primitive":"profile","profile":{"name":"core.retrieve/default","limit":10,"mode":"lexical"},"include_lead":true}]}`,
		`{"requests":[{"primitive":"profile","profile":{"name":"core.retrieve/other","limit":10}}]}`,
		`{"requests":[{"primitive":"bm25","query_text":"harbour","k":10,"unknown":1}]}`,
		`{"requests":[{"primitive":"bm25","query_text":"harbour","k":"10"}]}`,
		`{"requests":[{"primitive":"teleport","query_text":"harbour","k":10}]}`,
		`{"requests":[{"primitive":"bm25","query_text":"harbour","k":10}],"ranking":{"hits":[]}}`,
	}
	return bodies
}

func perfSessions(m *Manifest) []SearchRequest {
	served := perfServed(2, 4, 50)
	last := perfRequest(served)
	last.Round = 3
	noServe := perfRequest(nil)
	noServe.Round = 1
	plain := perfRequest(served)
	plain.Query = SearchQuery{Text: "harbour", Mode: "lexical"}
	plain.Scope = SearchScope{CorpusIDs: []string{"c"}}
	plain.Spaces = nil
	return []SearchRequest{perfRequest(served), last, noServe, plain}
}

// TestCheckSearchOutputParity: the optimized CheckSearchOutput and Judge
// return exactly what the reference implementation returns, issues and
// decoded answers alike, for every corpus body, manifest and round.
func TestCheckSearchOutputParity(t *testing.T) {
	fast := 0
	for name, m := range perfManifests() {
		for ri, request := range perfSessions(m) {
			for bi, body := range searchAnswerCorpus() {
				raw := []byte(body)
				want := legacyCheckSearchOutput(raw, request, m)
				got := CheckSearchOutput(raw, request, m)
				if !sameRetrievalIssues(got, want) {
					t.Fatalf("%s/request %d/body %d %q:\n got %#v\nwant %#v", name, ri, bi, body, got, want)
				}
				wantAnswer, wantIssues := legacyJudge(raw, request, m)
				session := &RetrievalSession{m: m, request: request}
				gotAnswer, gotIssues := session.Judge(raw)
				if !sameRetrievalIssues(gotIssues, wantIssues) || !reflect.DeepEqual(gotAnswer, wantAnswer) {
					t.Fatalf("%s/request %d/body %d %q Judge:\n got %#v %#v\nwant %#v %#v", name, ri, bi, body, gotAnswer, gotIssues, wantAnswer, wantIssues)
				}
				if _, ok := decodeStrictRanking(raw); ok {
					fast++
				}
			}
		}
	}
	if fast == 0 {
		t.Fatal("the strict decoder accepted no corpus body")
	}
}

// TestDecodeStrictRanking pins which bodies take the single-pass path: each
// accepted body is schema-valid and decodes exactly as DecodeSearch does.
func TestDecodeStrictRanking(t *testing.T) {
	accepted := map[string]bool{
		`{"ranking":{"hits":[]}}`:                         true,
		rankingBody("seg-0-1", "never-served", "seg-0-1"): true,
		rankingBody(manyIDs(50)...):                       true,
		`{"ranking":{"hits":[{"segment_id":"a","score":1,"explanation":"caf\u00e9"}]},"usage":{}}`: true,
		`{"ranking":{"hits":[{"segment_id":"a","score":1}]},"requests":[]}`:                        false,
		rankingBody(manyIDs(51)...):                                         false,
		`{"ranking":{"hits":[{"segment_id":"a","score":1,"score":2}]}}`:     false,
		`{"ranking":{"hits":[]},"usage":{"paid_calls":1.0}}`:                false,
		`{"requests":[{"primitive":"bm25","query_text":"harbour","k":10}]}`: false,
		"{\"ranking\":{\"hits\":[{\"segment_id\":\"\xff\",\"score\":0}]}}":  false,
	}
	for body, want := range accepted {
		answer, ok := decodeStrictRanking([]byte(body))
		if ok != want {
			t.Fatalf("%q: accepted %t, want %t", body, ok, want)
		}
		if ok {
			assertStrictMatchesReference(t, []byte(body), answer)
		}
	}
	for _, body := range searchAnswerCorpus() {
		if answer, ok := decodeStrictRanking([]byte(body)); ok {
			assertStrictMatchesReference(t, []byte(body), answer)
		}
	}
}

func assertStrictMatchesReference(t *testing.T, raw []byte, answer SearchAnswer) {
	t.Helper()
	if issues := ValidateDocument("retrieval-search-response.schema.json", raw); len(issues) > 0 {
		t.Fatalf("%q: strict decoder accepted a schema-invalid body: %+v", raw, issues)
	}
	want, err := DecodeSearch(raw)
	if err != nil {
		t.Fatalf("%q: strict decoder accepted a body json.Unmarshal refuses: %v", raw, err)
	}
	if !reflect.DeepEqual(answer, want) {
		t.Fatalf("%q: strict decode %#v, json.Unmarshal %#v", raw, answer, want)
	}
}

// FuzzDecodeStrictRanking: whatever the strict decoder accepts, the schema
// accepts and json.Unmarshal decodes identically; CheckSearchOutput keeps
// parity with the reference implementation on every input.
func FuzzDecodeStrictRanking(f *testing.F) {
	for _, body := range searchAnswerCorpus() {
		f.Add([]byte(body))
	}
	m := retrievalPerfManifest(">=0.27.0 <0.28.0", 400, 1<<20)
	request := perfRequest(perfServed(1, 2, 5))
	f.Fuzz(func(t *testing.T, raw []byte) {
		if answer, ok := decodeStrictRanking(raw); ok {
			assertStrictMatchesReference(t, raw, answer)
		}
		if got, want := CheckSearchOutput(raw, request, m), legacyCheckSearchOutput(raw, request, m); !sameRetrievalIssues(got, want) {
			t.Fatalf("%q:\n got %#v\nwant %#v", raw, got, want)
		}
	})
}

// TestRetrievalSessionServedIndex: the indexed Served returns the first
// served occurrence exactly as the linear scan did, before and after Serve,
// with pre-seeded served candidates, and stays consistent with ranking
// checks across rounds.
func TestRetrievalSessionServedIndex(t *testing.T) {
	m := retrievalPerfManifest(">=0.27.0 <0.28.0", 400, 1<<20)
	first := perfRequest(perfServed(2, 2, 3))
	s := NewRetrievalSession(m, first)
	probe := func(stage string) {
		t.Helper()
		ids := []string{"", "missing", "seg-9-9"}
		for _, r := range s.Request().Served {
			for _, c := range r.Candidates {
				ids = append(ids, c.SegmentID)
			}
		}
		for _, id := range ids {
			gotC, gotOK := s.Served(id)
			wantC, wantOK := legacyServed(s.Request().Served, id)
			if gotOK != wantOK || !reflect.DeepEqual(gotC, wantC) {
				t.Fatalf("%s: Served(%q) = %+v %t, want %+v %t", stage, id, gotC, gotOK, wantC, wantOK)
			}
		}
	}
	// Serve before the index exists, then build it, then extend it.
	s.Serve("inv-2", []CandidateRequest{{Primitive: PrimitiveBM25, QueryText: "x", K: 3}}, [][]Candidate{{{SegmentID: "seg-0-0", RecordID: "later"}, {SegmentID: "seg-9-9", RecordID: "new"}}})
	probe("lazy")
	s.Serve("inv-3", []CandidateRequest{{Primitive: PrimitiveBM25, QueryText: "x", K: 3}, {Primitive: PrimitiveBM25, QueryText: "y", K: 3}}, [][]Candidate{nil, {{SegmentID: "seg-9-9", RecordID: "dup"}, {SegmentID: "fresh", RecordID: "fresh"}}})
	probe("extended")
	if c, ok := s.Served("fresh"); !ok || c.RecordID != "fresh" {
		t.Fatalf("fresh candidate: %+v %t", c, ok)
	}
	if c, _ := s.Served("seg-9-9"); c.RecordID != "new" {
		t.Fatalf("seg-9-9 resolved to %q, want the first occurrence", c.RecordID)
	}
	raw := []byte(rankingBody("fresh", "seg-9-9", "nope"))
	_, got := s.Judge(raw)
	want := legacyCheckSearchOutput(raw, s.Request(), m)
	if !reflect.DeepEqual(got, want) || len(got) != 1 || got[0].Code != CodeUnservedCandidate {
		t.Fatalf("Judge after Serve: %+v, want %+v", got, want)
	}
	empty := NewRetrievalSession(m, SearchRequest{})
	if _, ok := empty.Served("x"); ok {
		t.Fatal("empty session served a candidate")
	}
}

// TestRetrievalSessionJudgeUsageAndBudget: usage accumulates and the budget
// issue is unchanged on the fast path.
func TestRetrievalSessionJudgeUsageAndBudget(t *testing.T) {
	m := retrievalPerfManifest(">=0.27.0 <0.28.0", 400, 1<<20)
	first := perfRequest(perfServed(1, 1, 3))
	first.Round = 1
	s := NewRetrievalSession(m, first)
	answer, issues := s.Judge([]byte(`{"ranking":{"hits":[{"segment_id":"seg-0-1","score":1}]},"usage":{"paid_calls":2,"cost_cents":0.75}}`))
	if len(issues) > 0 || answer.Ranking == nil || len(answer.Ranking.Hits) != 1 {
		t.Fatalf("answer %+v, issues %+v", answer, issues)
	}
	if _, issues = s.Judge([]byte(`{"ranking":{"hits":[]},"usage":{"paid_calls":1,"cost_cents":0.5}}`)); len(issues) > 0 {
		t.Fatal(issues)
	}
	if u := s.Usage(); u.PaidCalls != 3 || u.CostCents != 1.25 {
		t.Fatalf("usage %+v", u)
	}
	issue := s.Budget()
	if issue == nil || issue.Code != CodeOverBudget || issue.Path != "/usage/cost_cents" ||
		issue.Message != `the search reported 1.25 cents; profile "default" allows at most 1 (max_cost_cents)` {
		t.Fatalf("budget issue %+v", issue)
	}
	if _, issues = s.Judge([]byte(`{"ranking":{"hits":[]},"usage":{"cost_cents":-1}}`)); len(issues) == 0 || issues[0].Code != CodeSchema {
		t.Fatalf("negative cost: %+v", issues)
	}
	if u := s.Usage(); u.PaidCalls != 3 || u.CostCents != 1.25 {
		t.Fatalf("a refused answer changed usage: %+v", u)
	}
}

// TestRankingIssuesMessages pins exact duplicate and unserved messages.
func TestRankingIssuesMessages(t *testing.T) {
	request := perfRequest(perfServed(1, 1, 3))
	request.Limit = 2
	got := CheckSearchOutput([]byte(rankingBody("seg-0-1", "nope", "seg-0-1")), request, retrievalPerfManifest(">=0.27.0 <0.28.0", 400, 1<<20))
	want := []Issue{
		{Code: CodeTooManyHits, Path: "/ranking/hits", Message: "3 hits; the search asks for at most 2 (limit)"},
		{Code: CodeUnservedCandidate, Path: "/ranking/hits/1/segment_id", Message: `segment "nope" was never served in this search; a ranking holds only candidates the core served, which it has authorized`},
		{Code: CodeDuplicateHit, Path: "/ranking/hits/2/segment_id", Message: `segment "seg-0-1" repeats /ranking/hits/0; rank each segment once`},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v\nwant %#v", got, want)
	}
	// Over 50 hits (reachable only without schema validation) uses the map.
	hits := make([]RankedHit, 60)
	for i := range hits {
		hits[i] = RankedHit{SegmentID: fmt.Sprintf("seg-0-%d", i%55)}
	}
	request.Limit = 100
	if got, want := rankingIssues(hits, request, nil), legacyRankingIssues(hits, request); !reflect.DeepEqual(got, want) {
		t.Fatalf("large ranking:\n got %#v\nwant %#v", got, want)
	}
}

// Benchmarks pair the reference implementation (Legacy) with the optimized
// one on the same inputs: go test -run '^$' -bench 'Retrieval' -benchmem.

type perfBench struct {
	m       *Manifest
	request SearchRequest
	raw     []byte
}

func rankingBench() perfBench {
	request := perfRequest(perfServed(2, 4, 50))
	request.Limit = 50
	return perfBench{m: retrievalPerfManifest(">=0.27.0 <0.28.0", 400, 1<<20), request: request, raw: []byte(rankingBody(manyIDs(50)...))}
}

func BenchmarkRetrievalJudgeRanking(b *testing.B) {
	pb := rankingBench()
	b.Run("Legacy", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, issues := legacyJudge(pb.raw, pb.request, pb.m); len(issues) > 0 {
				b.Fatal(issues)
			}
		}
	})
	b.Run("Optimized", func(b *testing.B) {
		s := &RetrievalSession{m: pb.m, request: pb.request}
		b.ReportAllocs()
		for b.Loop() {
			if _, issues := s.Judge(pb.raw); len(issues) > 0 {
				b.Fatal(issues)
			}
		}
	})
}

func BenchmarkRetrievalCheckSearchOutputRanking(b *testing.B) {
	pb := rankingBench()
	b.Run("Legacy", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			legacyCheckSearchOutput(pb.raw, pb.request, pb.m)
		}
	})
	b.Run("Optimized", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			CheckSearchOutput(pb.raw, pb.request, pb.m)
		}
	})
}

func BenchmarkRetrievalJudgeRequests(b *testing.B) {
	pb := rankingBench()
	pb.request.Round = 1
	pb.raw = []byte(`{"requests":[{"primitive":"bm25","query_text":"harbour","k":50,"filter":{"source_namespaces":["ns-a"]}},{"primitive":"hybrid","space":"text-space","query_text":"harbour","alpha":0.4,"k":50}]}`)
	b.Run("Legacy", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, issues := legacyJudge(pb.raw, pb.request, pb.m); len(issues) > 0 {
				b.Fatal(issues)
			}
		}
	})
	b.Run("Optimized", func(b *testing.B) {
		s := &RetrievalSession{m: pb.m, request: pb.request}
		b.ReportAllocs()
		for b.Loop() {
			if _, issues := s.Judge(pb.raw); len(issues) > 0 {
				b.Fatal(issues)
			}
		}
	})
}

func BenchmarkRetrievalRequestIssues(b *testing.B) {
	pb := rankingBench()
	pb.request.Round = 1
	requests := make([]CandidateRequest, 8)
	for i := range requests {
		requests[i] = CandidateRequest{Primitive: PrimitiveBM25, QueryText: "harbour", K: 50, Filter: &CandidateFilter{SourceNamespaces: []string{"ns-a", "ns-b"}}}
	}
	b.Run("Legacy", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			legacyRequestIssues(requests, pb.request, pb.m)
		}
	})
	b.Run("Optimized", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			requestIssues(requests, pb.request, pb.m)
		}
	})
}

func BenchmarkRetrievalServed(b *testing.B) {
	served := perfServed(3, 4, 100)
	s := NewRetrievalSession(nil, SearchRequest{Served: served})
	ids := []string{"seg-3-99", "seg-0-0", "missing"}
	b.Run("Legacy", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			for _, id := range ids {
				legacyServed(served, id)
			}
		}
	})
	b.Run("Optimized", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			for _, id := range ids {
				s.Served(id)
			}
		}
	})
}

// The fallback path for an invalid body costs no more than before.
func BenchmarkRetrievalCheckSearchOutputInvalid(b *testing.B) {
	pb := rankingBench()
	pb.raw = []byte(`{"ranking":{"hits":[{"segment_id":"a","score":1,"extra":true}]}}`)
	b.Run("Legacy", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			legacyCheckSearchOutput(pb.raw, pb.request, pb.m)
		}
	})
	b.Run("Optimized", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			CheckSearchOutput(pb.raw, pb.request, pb.m)
		}
	})
}
