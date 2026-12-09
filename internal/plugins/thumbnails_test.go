package plugins_test

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/plugins"
)

// Candidate thumbnails are a Plugin API 0.24 opt-in: older ranges are refused,
// the count is bounded by the schema, and an absent field stays absent.
func TestCheckSearchOutputCandidateThumbnailsGate(t *testing.T) {
	req := plugins.SearchRequest{Round: 1, Limit: 10}
	manifest := func(apiRange string) *plugins.Manifest {
		return &plugins.Manifest{
			ID:            "example.retriever",
			Version:       "1.0.0",
			Compatibility: plugins.Compatibility{Engine: ">=0.1.0 <0.3.0", PluginAPI: apiRange},
			Contributions: plugins.Contributions{
				Retrieval: &plugins.Retrieval{
					Profiles: map[string]plugins.RetrievalProfile{"default": {MaxLatencyMS: 500}},
					Limits:   plugins.RetrievalLimits{MaxRounds: 2, MaxRequests: 4, MaxCandidates: 100, MaxResponseBytes: 1 << 20},
				},
			},
		}
	}
	for _, tc := range []struct {
		name, apiRange, body, wantCode string
	}{
		{name: "0.24 accepts thumbnails", apiRange: ">=0.24.0 <0.25.0", body: `{"requests":[{"primitive":"bm25","query_text":"harbour","k":40,"thumbnails":30}]}`},
		{name: "0.23 without thumbnails is unchanged", apiRange: ">=0.23.0 <0.24.0", body: `{"requests":[{"primitive":"bm25","query_text":"harbour","k":40}]}`},
		{name: "0.23 rejects thumbnails", apiRange: ">=0.23.0 <0.24.0", body: `{"requests":[{"primitive":"bm25","query_text":"harbour","k":40,"thumbnails":5}]}`, wantCode: plugins.CodeIncompatiblePluginAPI},
		{name: "wide range rejects thumbnails", apiRange: ">=0.21.0 <0.25.0", body: `{"requests":[{"primitive":"bm25","query_text":"harbour","k":40,"thumbnails":5}]}`, wantCode: plugins.CodeIncompatiblePluginAPI},
		{name: "more than 30 fails schema", apiRange: ">=0.24.0 <0.25.0", body: `{"requests":[{"primitive":"bm25","query_text":"harbour","k":40,"thumbnails":31}]}`, wantCode: plugins.CodeSchema},
		{name: "negative fails schema", apiRange: ">=0.24.0 <0.25.0", body: `{"requests":[{"primitive":"bm25","query_text":"harbour","k":40,"thumbnails":-1}]}`, wantCode: plugins.CodeSchema},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issues := plugins.CheckSearchOutput([]byte(tc.body), req, manifest(tc.apiRange))
			if tc.wantCode == "" {
				if len(issues) > 0 {
					t.Fatalf("unexpected issues: %+v", issues)
				}
				return
			}
			if len(issues) == 0 || issues[0].Code != tc.wantCode {
				t.Fatalf("issues = %+v, want code %q", issues, tc.wantCode)
			}
		})
	}
}

// The hand-rolled served transcript encoder stays byte-identical to
// json.Marshal with and without a thumbnail, and omits the field when unset.
func TestServedRequestMediaEncodingMatchesJSONMarshal(t *testing.T) {
	jpeg := append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, bytes.Repeat([]byte{0x42, '<', '"'}, 100)...)
	served := plugins.ServedRequest{
		Round:   1,
		Request: plugins.CandidateRequest{Primitive: plugins.PrimitiveBM25, QueryText: "harbour", K: 2, Thumbnails: 1},
		Candidates: []plugins.Candidate{
			{SegmentID: "s1", RecordID: "r1", VersionID: "v1", PartKey: "image", Modality: "image", Score: 0.5,
				Thumbnail: &plugins.CandidateThumbnail{MediaType: "image/jpeg", Data: jpeg}},
			{SegmentID: "s3", RecordID: "r3", VersionID: "v3", PartKey: "source", Modality: "audio", Score: 0.4,
				Temporal: &plugins.CandidateTemporal{Unit: "milliseconds", StartMS: 0, EndMS: 4321}},
			{SegmentID: "s2", RecordID: "r2", VersionID: "v2", PartKey: "body", Text: "text", Score: 0.25},
		},
	}
	got, err := served.MarshalCachedJSON()
	if err != nil {
		t.Fatal(err)
	}
	want, err := json.Marshal(served)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("encoding differs:\n got %s\nwant %s", got, want)
	}
	var back plugins.ServedRequest
	if err := json.Unmarshal(got, &back); err != nil {
		t.Fatal(err)
	}
	if back.Candidates[0].Thumbnail == nil || !bytes.Equal(back.Candidates[0].Thumbnail.Data, jpeg) {
		t.Fatal("thumbnail bytes did not round-trip")
	}
	if back.Candidates[2].Thumbnail != nil || bytes.Contains(got[bytes.Index(got, []byte(`"s2"`)):], []byte("thumbnail")) {
		t.Fatal("a candidate without a thumbnail must not carry the field")
	}
	plain := plugins.ServedRequest{Round: 1, Request: plugins.CandidateRequest{Primitive: plugins.PrimitiveBM25, QueryText: "q", K: 1},
		Candidates: []plugins.Candidate{{SegmentID: "s", RecordID: "r", VersionID: "v", PartKey: "p", Score: 1}}}
	raw, _ := plain.MarshalCachedJSON()
	if bytes.Contains(raw, []byte("thumbnail")) || bytes.Contains(raw, []byte("temporal")) {
		t.Fatalf("an opted-out transcript changed: %s", raw)
	}
}
