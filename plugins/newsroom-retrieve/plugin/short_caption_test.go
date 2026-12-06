package plugin

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func round1Req(scope []string, image bool) *quivrplugin.SearchRequest {
	spaces := []quivrplugin.SearchSpace{{ID: "text-space", Role: "served", QueryModalities: []string{"text"}, Indexes: []string{"text"}},
		{ID: "image-space", Role: "served", QueryModalities: []string{"text", "image"}, Indexes: []string{"image"}}}
	req := &quivrplugin.SearchRequest{Round: 1, Limit: 10, Spaces: spaces, Profile: "deep"}
	req.Query.Text, req.Query.Mode = "harbour storm", "hybrid"
	req.Scope.Modalities = scope
	if image {
		req.Query.Modality, req.Query.BlobID, req.Query.Text = "image", "blob_1", ""
	}
	return req
}

// visual_regions restricts the Text->Image visual legs to the listed regions
// and leaves every other leg,
// including Image->Image, byte-identical.
func TestVisualRegionsFilterT2ILegsOnlyAndLeavesI2IUntouched(t *testing.T) {
	off, _ := readConfig(json.RawMessage(`{}`))
	on, err := readConfig(json.RawMessage(`{"visual_regions":["full","joint"]}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		scope []string
		image bool
		t2i   int
	}{
		{"photo-only", []string{"image"}, false, 1},
		{"unconstrained", nil, false, 0},
		{"text-only", []string{"text"}, false, 0},
		{"image-to-image", nil, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before, err := buildRound1Requests(round1Req(tc.scope, tc.image), off)
			if err != nil {
				t.Fatal(err)
			}
			after, err := buildRound1Requests(round1Req(tc.scope, tc.image), on)
			if err != nil {
				t.Fatal(err)
			}
			if len(before) != len(after) {
				t.Fatalf("leg count changed: %d -> %d", len(before), len(after))
			}
			t2i := 0
			for i := range after {
				b, _ := json.Marshal(before[i])
				a, _ := json.Marshal(after[i])
				if after[i].QueryBlobID == "" && after[i].Filter != nil && len(after[i].Filter.ExcludeRegionLabels) == 0 && len(after[i].Filter.RegionLabels) > 0 {
					t2i++
					if !reflect.DeepEqual(after[i].Filter, &quivrplugin.CandidateFilter{Modalities: []string{"image"}, RegionLabels: []string{"joint", "visual_full", ""}}) {
						t.Fatalf("T2I leg filter = %+v", after[i].Filter)
					}
					if !reflect.DeepEqual(before[i].Filter, textToImageFilter()) {
						t.Fatalf("default T2I leg filter = %+v", before[i].Filter)
					}
					continue
				}
				if string(a) != string(b) {
					t.Fatalf("leg %d changed:\n%s\n%s", i, b, a)
				}
			}
			if t2i != tc.t2i {
				t.Fatalf("filtered %d T2I legs, want %d", t2i, tc.t2i)
			}
		})
	}
}
