package plugin

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func TestFastPhotoFullFrameRRFSearch(t *testing.T) {
	for _, space := range []string{"logit", "prob"} {
		for _, profile := range []string{"default", "fast", "deep"} {
			t.Run(space+"/"+profile, func(t *testing.T) { testFastPhotoFullFrameRRFSearch(t, space, profile) })
		}
	}
}

func testFastPhotoFullFrameRRFSearch(t *testing.T, space, profile string) {
	t.Helper()
	retriever := New()
	req := quivrplugin.SearchRequest{
		Profile: profile, Round: 1, Limit: 10,
		Spaces: []quivrplugin.SearchSpace{{
			ID: "served", Role: "served", Indexes: []string{"text", "image"},
			QueryModalities: []string{"text", "image"},
		}},
	}
	req.Scope.Modalities = []string{"image"}
	req.Query.Text, req.Query.Mode = "flooded road", "hybrid"

	// Fill and soft abstention are enabled here as well as in the deep Search
	// tests. They must leave the fast photo ranker in charge of this page.
	config := fmt.Sprintf(`"rerank_score_space":%q,"relevance_cutoff_fill":true,"soft_abstention":true,"abstention_logit_floor":0.5`, space)
	run := func(t *testing.T, req quivrplugin.SearchRequest, extra string) *quivrplugin.SearchAnswer {
		t.Helper()
		req.Configuration = []byte("{" + config + extra + "}")
		answer, err := retriever.Search(t.Context(), &req)
		if err != nil {
			t.Fatal(err)
		}
		return answer
	}
	control := func(t *testing.T, req quivrplugin.SearchRequest) *quivrplugin.SearchAnswer { return run(t, req, "") }
	enabled := func(t *testing.T, req quivrplugin.SearchRequest) *quivrplugin.SearchAnswer {
		return run(t, req, `,"fast_photo_full_frame_rrf":true`)
	}

	baseline := control(t, req).Requests
	legs := enabled(t, req).Requests
	if len(baseline) != 2 || len(legs) != 4 ||
		!reflect.DeepEqual(baseline[0], legs[0]) || !reflect.DeepEqual(baseline[1], legs[3]) {
		t.Fatalf("enabled plan should retain both incumbent legs and add two region pools: %+v", legs)
	}
	if legs[1].Filter == nil || legs[2].Filter == nil ||
		legs[1].GroupBy != "record" || legs[2].GroupBy != "record" ||
		!reflect.DeepEqual(legs[1].Filter.RegionLabels, []string{"visual_full", ""}) ||
		!reflect.DeepEqual(legs[2].Filter.RegionLabels, []string{"joint"}) {
		t.Fatalf("expected grouped full-frame and joint requests: %+v", legs)
	}

	for name, modify := range map[string]func(*quivrplugin.SearchRequest){

		"text":    func(req *quivrplugin.SearchRequest) { req.Scope.Modalities = []string{"text"} },
		"mixed":   func(req *quivrplugin.SearchRequest) { req.Scope.Modalities = []string{"text", "image"} },
		"lexical": func(req *quivrplugin.SearchRequest) { req.Query.Mode = "lexical" },
		"blob": func(req *quivrplugin.SearchRequest) {
			req.Query.Modality, req.Query.BlobID = "image", "verified-blob"
		},
	} {
		t.Run(name, func(t *testing.T) {
			other := req
			modify(&other)
			if !reflect.DeepEqual(control(t, other).Requests, enabled(t, other).Requests) {
				t.Fatal("unexpected request plan change")
			}
		})
	}

	t.Run("multiple image spaces", func(t *testing.T) {
		multi := req
		second := multi.Spaces[0]
		second.ID = "second"
		multi.Spaces = append(slices.Clone(multi.Spaces), second)
		baseline := control(t, multi).Requests
		if len(baseline) != 3 || baseline[1].Space != second.ID {
			t.Fatalf("flag omitted should still search both spaces and request caption BM25, got %+v", baseline)
		}

		if got := enabled(t, multi).Requests; !reflect.DeepEqual(got, baseline) {
			t.Fatalf("multiple spaces should use the ordinary photo legs, got %+v", got)
		}
	})

	joint := quivrplugin.Candidate{
		RecordID: "a", SegmentID: "a:joint", Modality: "image", Score: 0.95,
		Region: &quivrplugin.ImageRegion{Label: "joint"},
	}
	full := quivrplugin.Candidate{RecordID: "b", SegmentID: "b:full", Modality: "image", Score: 0.70}
	caption := quivrplugin.Candidate{RecordID: "a", SegmentID: "a:full", Modality: "image", Score: 4, Text: "Brief caption."}
	req.Round = 2
	req.Served = []quivrplugin.ServedRequest{
		{Round: 1, RequestIndex: 0, Request: legs[0], Candidates: []quivrplugin.Candidate{joint, full}},
		{Round: 1, RequestIndex: 1, Request: legs[1], Candidates: []quivrplugin.Candidate{full}},
		{Round: 1, RequestIndex: 2, Request: legs[2], Candidates: []quivrplugin.Candidate{joint}},
		{Round: 1, RequestIndex: 3, Request: legs[3], Candidates: []quivrplugin.Candidate{caption}},
	}
	if ranked := enabled(t, req).Ranking; len(ranked) != 2 || ranked[0].SegmentID != full.SegmentID ||
		!strings.Contains(ranked[0].Explanation, "fast_photo_full_frame_rrf") {
		t.Fatalf("full frame should lead when competing caption is short: %+v", ranked)
	}
	req.Served[3].Candidates[0].Text = strings.Repeat("A longer editorial caption. ", 4)
	if ranked := enabled(t, req).Ranking; len(ranked) != 2 || !strings.HasPrefix(ranked[0].SegmentID, "a:") {
		t.Fatalf("long caption should retain the usual lexical weight: %+v", ranked)
	}

	req.Served = []quivrplugin.ServedRequest{
		{Round: 1, RequestIndex: 0, Request: legs[0], Candidates: []quivrplugin.Candidate{joint, full}},
		{Round: 1, RequestIndex: 1, Request: legs[1]},
		{Round: 1, RequestIndex: 2, Request: legs[2], Candidates: []quivrplugin.Candidate{joint}},
		{Round: 1, RequestIndex: 3, Request: legs[3], Candidates: []quivrplugin.Candidate{caption}},
	}
	withoutFull := enabled(t, req).Ranking
	req.Served = []quivrplugin.ServedRequest{req.Served[0], req.Served[3]}
	req.Served[1].RequestIndex = 1
	if !reflect.DeepEqual(withoutFull, control(t, req).Ranking) {
		t.Fatal("an empty full-frame pool should use the incumbent order")
	}
}
