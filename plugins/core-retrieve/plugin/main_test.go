package plugin

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// Configuration changes the real candidate request, including the two
// endpoints of the dense weight. The caller's result limit is independent.
func TestConfiguredCandidateRequests(t *testing.T) {
	for _, tc := range []struct {
		mode, config, query, space, want string
	}{
		{"lexical", `{}`, "grève du port", "core.ingest.e5-small@1", `{"primitive":"bm25","query_text":"grève du port","field":"source","k":7,"group_by":"record"}`},
		{"semantic", `{}`, "grève du port", "core.ingest.e5-small@1", `{"primitive":"near_vector","query_text":"grève du port","space":"core.ingest.e5-small@1","k":7,"group_by":"record"}`},
		{"hybrid", `{}`, "grève du port", "core.ingest.e5-small@1", `{"primitive":"hybrid","query_text":"grève du port","space":"core.ingest.e5-small@1","field":"source","alpha":0.5,"fusion":"relative_score","k":7,"group_by":"record"}`},
		{"lexical", `{"candidate_count":100}`, "harbour", "text@1", `{"primitive":"bm25","query_text":"harbour","field":"source","k":100,"group_by":"record"}`},
		{"semantic", `{"candidate_count":1}`, "harbour", "text@1", `{"primitive":"near_vector","query_text":"harbour","space":"text@1","k":1,"group_by":"record"}`},
		{"hybrid", `{"dense_weight":0}`, "harbour", "text@1", `{"primitive":"hybrid","query_text":"harbour","space":"text@1","field":"source","alpha":0,"fusion":"relative_score","k":7,"group_by":"record"}`},
		{"hybrid", `{"dense_weight":1,"candidate_count":100,"hybrid_fusion":"ranked"}`, "harbour", "text@1", `{"primitive":"hybrid","query_text":"harbour","space":"text@1","field":"source","alpha":1,"fusion":"ranked","k":100,"group_by":"record"}`},
		{"hybrid", `{"dense_weight":0.7,"candidate_count":30,"hybrid_fusion":"relative_score"}`, "harbour", "text@1", `{"primitive":"hybrid","query_text":"harbour","space":"text@1","field":"source","alpha":0.7,"fusion":"relative_score","k":30,"group_by":"record"}`},
	} {
		req := &quivrplugin.SearchRequest{Round: 1, Limit: 7, Configuration: json.RawMessage(tc.config), Spaces: []quivrplugin.SearchSpace{{ID: "other@1", Role: "evaluation"}, {ID: tc.space, Role: "served"}}}
		req.Query.Text, req.Query.Mode = tc.query, tc.mode
		answer, err := (retriever{}).Search(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := json.Marshal(answer.Requests)
		if string(got) != "["+tc.want+"]" {
			t.Errorf("%s with %s asks %s, want [%s]", tc.mode, tc.config, got, tc.want)
		}
	}
}

// The manifest owns installer validation, which the SDK also enforces on
// each HTTP invocation. These failures must be configuration refusals.
func TestConfigurationAtHTTPBoundary(t *testing.T) {
	sign := engineSigner(t)
	p, err := quivrplugin.New("../quivr-plugin.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Retrieval(retriever{}); err != nil {
		t.Fatal(err)
	}
	handler, err := p.Handler()
	if err != nil {
		t.Fatal(err)
	}
	fixture, err := os.ReadFile("../../../contracts/plugins/v0/fixtures/requests/retrieval/search-round-1.json")
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]json.RawMessage
	if err = json.Unmarshal(fixture, &body); err != nil {
		t.Fatal(err)
	}
	fixtureSpaces := body["spaces"]
	for _, tc := range []struct {
		config  string
		valid   bool
		unknown bool
	}{
		{`{}`, true, false},
		{`{}`, true, true},
		{`{"dense_weight":0,"candidate_count":1,"hybrid_fusion":"relative_score"}`, true, false},
		{`{"dense_weight":1,"candidate_count":100,"hybrid_fusion":"ranked"}`, true, false},
		{`{"dense_weight":-0.01}`, false, false}, {`{"dense_weight":1.01}`, false, false},
		{`{"dense_weight":"0.5"}`, false, false}, {`{"dense_weight":null}`, false, false},
		{`{"candidate_count":0}`, false, false}, {`{"candidate_count":101}`, false, false},
		{`{"candidate_count":1.5}`, false, false}, {`{"candidate_count":"30"}`, false, false},
		{`{"candidate_count":null}`, false, false}, {`{"hybrid_fusion":"rrf"}`, false, false},
		{`{"hybrid_fusion":null}`, false, false}, {`{"alpha":0.5}`, false, false},
	} {
		var spaces []quivrplugin.SearchSpace
		if err := json.Unmarshal(fixtureSpaces, &spaces); err != nil {
			t.Fatal(err)
		}
		spaces[0].Coverage.Unknown = tc.unknown
		if tc.unknown {
			spaces[0].Coverage.Segments, spaces[0].Coverage.Total = 0, 0
		}
		body["spaces"], _ = json.Marshal(spaces)
		body["configuration"] = json.RawMessage(tc.config)
		raw, _ := json.Marshal(body)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v0/contributions/retrieval/search", bytes.NewReader(raw))
		req.Header.Set("Authorization", sign(http.MethodPost, "/v0/contributions/retrieval/search", raw))
		handler.ServeHTTP(rec, req)
		want := http.StatusBadRequest
		if tc.valid {
			want = http.StatusOK
		}
		if rec.Code != want || (!tc.valid && !bytes.Contains(rec.Body.Bytes(), []byte(`"code":"invalid_configuration"`))) {
			t.Errorf("configuration %s: %d %s, want status %d and configuration validation", tc.config, rec.Code, rec.Body, want)
		}
		if tc.unknown && !bytes.Contains(rec.Body.Bytes(), []byte(`"primitive":"hybrid"`)) {
			t.Errorf("unknown coverage must still request candidates: %s", rec.Body.Bytes())
		}
	}
}

// Hybrid retains its keyword half without a served space; explicit semantic
// search keeps its terminal refusal.
func TestSearchWithoutAServedSpace(t *testing.T) {
	for _, mode := range []string{"semantic", "hybrid"} {
		req := &quivrplugin.SearchRequest{Round: 1, Limit: 10, Spaces: []quivrplugin.SearchSpace{}}
		req.Query.Text, req.Query.Mode = "grève", mode
		var e *quivrplugin.SearchError
		answer, err := (retriever{}).Search(t.Context(), req)
		if mode == "semantic" {
			if !errors.As(err, &e) || e.Retryable {
				t.Errorf("semantic without a served space: %v, want a terminal refusal", err)
			}
		} else if err != nil || len(answer.Requests) != 1 || answer.Requests[0].Primitive != quivrplugin.PrimitiveBM25 {
			t.Fatalf("hybrid without a served space: %+v, %v; want keyword candidates", answer, err)
		}
	}
}

// The ranking is the served order, except that candidates of equal score,
// which the index returns in the order their objects were written, rank by
// segment id: the same search over the same Records ranks the same way.
func TestRanksTheServedOrderWithEqualScoresBySegment(t *testing.T) {
	req := &quivrplugin.SearchRequest{Round: 2, Limit: 4}
	served := quivrplugin.ServedRequest{Request: quivrplugin.CandidateRequest{Primitive: quivrplugin.PrimitiveBM25}}
	for _, c := range []struct {
		id    string
		score float64
	}{{"seg_d", 3}, {"seg_c", 1.5}, {"seg_a", 1.5}, {"seg_b", 0.5}, {"seg_e", 0.5}} {
		served.Candidates = append(served.Candidates, quivrplugin.Candidate{SegmentID: c.id, Score: c.score})
	}
	req.Served = []quivrplugin.ServedRequest{served}
	answer, err := retriever{}.Search(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, h := range answer.Ranking {
		got = append(got, h.SegmentID)
	}
	if fmt.Sprint(got) != "[seg_d seg_a seg_c seg_b]" {
		t.Fatalf("ranking %v, want [seg_d seg_a seg_c seg_b]: served order, equal scores by segment id, cut to the limit", got)
	}
}

// Several ingestion owners serve disjoint text segments in the same Corpus.
// Vector searches query every served space and merge repeated candidates.
func TestSearchesEveryServedSpaceAndDeduplicatesHits(t *testing.T) {
	req := &quivrplugin.SearchRequest{Round: 1, Limit: 10, Spaces: []quivrplugin.SearchSpace{{ID: "text@1", Role: "served"}, {ID: "pdf@1", Role: "served"}, {ID: "trial@1", Role: "evaluation"}}}
	req.Query.Text, req.Query.Mode = "harbour", "hybrid"
	req.Configuration = json.RawMessage(`{"dense_weight":0.7,"candidate_count":30,"hybrid_fusion":"ranked"}`)
	answer, err := (retriever{}).Search(t.Context(), req)
	if err != nil || len(answer.Requests) != 2 || answer.Requests[0].Space != "text@1" || answer.Requests[1].Space != "pdf@1" {
		t.Fatalf("candidate requests = %+v (%v), want text and PDF served spaces", answer, err)
	}
	for _, c := range answer.Requests {
		if c.GroupBy != "record" || c.K != 30 || c.Alpha == nil || *c.Alpha != .7 || c.Fusion != "ranked" {
			t.Fatalf("space %s request = %+v, want configured depth, weight and fusion", c.Space, c)
		}
	}
	req.Round = 2
	req.Served = []quivrplugin.ServedRequest{
		{Request: answer.Requests[0], Candidates: []quivrplugin.Candidate{{SegmentID: "text", RecordID: "a", Score: .9}, {SegmentID: "other-passage", RecordID: "a", Score: .1}}},
		{Request: answer.Requests[1], Candidates: []quivrplugin.Candidate{{SegmentID: "pdf", RecordID: "b", Score: .8}, {SegmentID: "another-pdf", RecordID: "b", Score: .2}, {SegmentID: "cross-space", RecordID: "a", Score: .95}}},
	}
	answer, err = (retriever{}).Search(t.Context(), req)
	if err != nil || len(answer.Ranking) != 2 || answer.Ranking[0].SegmentID != "cross-space" || answer.Ranking[0].Score != .95 || answer.Ranking[1].SegmentID != "pdf" || answer.Ranking[1].Score != .8 {
		t.Fatalf("ranking = %+v (%v), want each Record once with its best passage across spaces", answer, err)
	}
	if answer.Ranking[1].Explanation != "keywords and vectors in pdf@1, alpha 0.7, ranked fusion (RRF)" {
		t.Fatalf("explanation = %q, want configured weight and fusion", answer.Ranking[1].Explanation)
	}
	compact, err := json.Marshal(answer)
	if err != nil {
		t.Fatal(err)
	}
	for i := range req.Served {
		for j := range req.Served[i].Candidates {
			c := &req.Served[i].Candidates[j]
			c.VersionID, c.PartKey, c.Text, c.PassageText = "v1", "title", "Title", "Title\n\nPassage"
			c.CommonMetadata = &quivrplugin.CommonMetadata{Language: "en"}
		}
	}
	answer, err = (retriever{}).Search(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if full, err := json.Marshal(answer); err != nil || !bytes.Equal(compact, full) {
		t.Fatalf("full candidates yielded %s (%v), compact candidates yielded %s", full, err, compact)
	}
}

// The full search-protocol space boundary takes two candidate rounds and
// one ranking round, without dropping an owner or exceeding eight requests.
func TestSearchesTheFullSpaceBoundary(t *testing.T) {
	req := &quivrplugin.SearchRequest{Round: 1, Limit: 50}
	req.Query.Text, req.Query.Mode = "harbour", "semantic"
	for i := range 16 {
		req.Spaces = append(req.Spaces, quivrplugin.SearchSpace{ID: fmt.Sprintf("space%d@1", i), Role: "served"})
	}
	seen := map[string]bool{}
	for round := 1; round <= 2; round++ {
		req.Round = round
		answer, err := (retriever{}).Search(t.Context(), req)
		if err != nil || len(answer.Requests) != 8 {
			t.Fatalf("round %d: %+v (%v), want eight requests", round, answer, err)
		}
		for _, request := range answer.Requests {
			if seen[request.Space] {
				t.Fatalf("space %s requested twice", request.Space)
			}
			seen[request.Space] = true
			req.Served = append(req.Served, quivrplugin.ServedRequest{Request: request, Candidates: []quivrplugin.Candidate{{SegmentID: request.Space, Score: 1}}})
		}
	}
	req.Round = 3
	answer, err := (retriever{}).Search(t.Context(), req)
	if err != nil || len(answer.Requests) != 0 || len(answer.Ranking) != 16 || len(seen) != 16 {
		t.Fatalf("final ranking: %+v (%v), want all 16 owners", answer, err)
	}
	// Even with >16 served spaces leaving unrequested spaces at round 3, round 3 must rank rather than ask.
	req.Spaces = append(req.Spaces, quivrplugin.SearchSpace{ID: "space16@1", Role: "served"})
	answer, err = (retriever{}).Search(t.Context(), req)
	if err != nil || len(answer.Requests) != 0 || len(answer.Ranking) != 16 {
		t.Fatalf("round 3 with >16 spaces: %+v (%v), want ranking with zero requests", answer, err)
	}
}

// Hybrid search queries text and legacy hybrid spaces with hybrid fusion and
// pure image cross-modal spaces (indexes: ["image"]) with near_vector so
// natural-language queries reach image regions while text/legacy search stays untouched.
func TestCrossModalImageSpaceUsesNearVectorWhileTextKeepsHybrid(t *testing.T) {
	req := &quivrplugin.SearchRequest{
		Round: 1,
		Limit: 10,
		Spaces: []quivrplugin.SearchSpace{
			{ID: "core.ingest.e5-small@1", Role: "served", Indexes: []string{"text"}, QueryModalities: []string{"text"}},
			{ID: "legacy.hybrid@1", Role: "served", Indexes: []string{"hybrid"}, QueryModalities: []string{"text"}},
			{ID: "crossmodal.image.vision@1", Role: "served", Indexes: []string{"image"}, QueryModalities: []string{"text"}},
		},
	}
	req.Query.Text, req.Query.Mode = "red coastal lighthouse", "hybrid"
	answer, err := (retriever{}).Search(t.Context(), req)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(answer.Requests) != 3 {
		t.Fatalf("got %d requests, want 3", len(answer.Requests))
	}
	if answer.Requests[0].Space != "core.ingest.e5-small@1" || answer.Requests[0].Primitive != quivrplugin.PrimitiveHybrid {
		t.Fatalf("text space request = %+v, want hybrid", answer.Requests[0])
	}
	if answer.Requests[1].Space != "legacy.hybrid@1" || answer.Requests[1].Primitive != quivrplugin.PrimitiveHybrid {
		t.Fatalf("legacy hybrid space request = %+v, want hybrid", answer.Requests[1])
	}
	if answer.Requests[2].Space != "crossmodal.image.vision@1" || answer.Requests[2].Primitive != quivrplugin.PrimitiveNearVector || answer.Requests[2].Field != "" || answer.Requests[2].Alpha != nil {
		t.Fatalf("image space request = %+v, want pure near_vector", answer.Requests[2])
	}
}

// engineSigner installs a verification ring for core.retrieve and signs
// requests as the engine does since Plugin API 0.14, independently of the
// SDK's verifier.
func engineSigner(t *testing.T) func(method, target string, body []byte) string {
	t.Helper()
	secret := []byte("0123456789abcdef0123456789abcdef")
	t.Setenv(quivrplugin.EnvSigningKeys, fmt.Sprintf(`{"active":"k1","keys":[{"id":"k1","secret":%q,"not_before":0,"not_after":0}]}`, base64.RawURLEncoding.EncodeToString(secret)))
	return func(method, target string, body []byte) string {
		now := time.Now().Unix()
		sum := sha256.Sum256(body)
		header, _ := json.Marshal(map[string]string{"alg": "HS256", "typ": "quivr-engine+jwt", "kid": "k1"})
		claims, _ := json.Marshal(map[string]any{"aud": "core.retrieve", "plugin_id": "core.retrieve", "contribution": "retrieval",
			"method": method, "target": target, "iat": now, "exp": now + 30, "body_sha256": hex.EncodeToString(sum[:])})
		unsigned := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(claims)
		mac := hmac.New(sha256.New, secret)
		_, _ = mac.Write([]byte(unsigned))
		return "Bearer " + unsigned + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	}
}

// An image query ranks by near_vector with the query Blob in each served
// space whose owner encodes images, never by keywords, whatever the mode; a
// search without such a space is refused. Text queries are unchanged.
func TestImageQueryAsksNearVectorInImageSpaces(t *testing.T) {
	spaces := []quivrplugin.SearchSpace{
		{ID: "text@1", Role: "served", QueryModalities: []string{"text"}},
		{ID: "image@1", Role: "served", QueryModalities: []string{"text", "image"}},
		{ID: "image-eval@1", Role: "evaluation", QueryModalities: []string{"image"}},
	}
	for _, mode := range []string{"hybrid", "semantic"} {
		req := &quivrplugin.SearchRequest{Round: 1, Limit: 7, Configuration: json.RawMessage(`{"candidate_count":20}`), Spaces: spaces}
		req.Query.Mode, req.Query.Modality, req.Query.BlobID = mode, "image", "blob-query"
		answer, err := (retriever{}).Search(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := json.Marshal(answer.Requests)
		if want := `[{"primitive":"near_vector","query_blob_id":"blob-query","space":"image@1","k":20,"group_by":"record"}]`; string(got) != want {
			t.Errorf("%s image query asks %s, want %s", mode, got, want)
		}
		// Once every image space has served, the next round ranks.
		req.Round = 2
		req.Served = []quivrplugin.ServedRequest{{Request: answer.Requests[0], Candidates: []quivrplugin.Candidate{{SegmentID: "s1", RecordID: "r1", Score: 0.9}}}}
		if answer, err = (retriever{}).Search(t.Context(), req); err != nil || len(answer.Ranking) != 1 || answer.Ranking[0].SegmentID != "s1" {
			t.Errorf("%s image query ranking = %+v, %v", mode, answer, err)
		}
	}
	req := &quivrplugin.SearchRequest{Round: 1, Limit: 7, Spaces: spaces[:1]}
	req.Query.Mode, req.Query.Modality, req.Query.BlobID = "hybrid", "image", "blob-query"
	var refusal *quivrplugin.SearchError
	if _, err := (retriever{}).Search(t.Context(), req); !errors.As(err, &refusal) || refusal.Code != "no_image_space" || refusal.Retryable {
		t.Fatalf("an image query without an image space = %v, want the terminal no_image_space refusal", err)
	}
}
