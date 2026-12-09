package postgres

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

func TestCompactSegmentDerivationKeepsNestedZerosAndExplicitNullProvenance(t *testing.T) {
	t.Parallel()
	derivation := content.SegmentDerivation{
		SourceRanges: []content.SourceRange{{PartKey: "body", End: 4}},
		Temporal:     &content.TemporalAnchor{Unit: "ms", EndMS: 8},
		Modality:     "video",
		HardStart:    true,
		LexicalText:  "term",
		Provenance:   json.RawMessage("null"),
	}
	raw, err := compactSegmentDerivation(derivation)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"source_ranges": `[{"part_key":"body","start":0,"end":4}]`,
		"temporal":      `{"unit":"ms","start_ms":0,"end_ms":8}`,
		"modality":      `"video"`,
		"hard_start":    "true",
		"lexical_text":  `"term"`,
		"provenance":    "null",
	}
	if len(fields) != len(want) {
		t.Fatalf("stored derivation = %s, want %d fields", raw, len(want))
	}
	for key, value := range want {
		if string(fields[key]) != value {
			t.Errorf("stored %s = %s, want %s", key, fields[key], value)
		}
	}
}

// Stored JSON must decode through the same keys as older persisted derivations.
// Struct conversion alone does not check tags.
func TestCompactSegmentDerivationRoundTripsEveryField(t *testing.T) {
	t.Parallel()
	frame := int64(3)
	want := content.SegmentDerivation{
		SourceRanges:     []content.SourceRange{{PartKey: "body", Start: 2, End: 10}},
		SourceSeparator:  "\n",
		Region:           &content.ImageRegion{CoordinateSystem: "normalized_bbox", X: .1, Y: .2, Width: .3, Height: .4},
		Temporal:         &content.TemporalAnchor{Unit: "ms", StartMS: 1, EndMS: 8, FrameIndex: &frame},
		Modality:         "video",
		Ordinal:          1,
		UTF8Start:        2,
		UTF8End:          10,
		TokenStart:       3,
		TokenEnd:         9,
		Overlap:          1,
		HardStart:        true,
		HardEnd:          true,
		NormalizedSHA256: "normalized",
		TitleFullSHA256:  "full-title",
		TitleUsedSHA256:  "used-title",
		TitleTokens:      2,
		TitleTruncated:   true,
		ModelInput:       "model input",
		ModelInputSHA256: "model-input",
		ModelTokens:      7,
		LexicalText:      "lexical text",
		Provenance:       json.RawMessage(`{"source":"example"}`),
	}
	raw, err := compactSegmentDerivation(want)
	if err != nil {
		t.Fatal(err)
	}
	var got content.SegmentDerivation
	if err = json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("derivation = %+v after decoding %s, want %+v", got, raw, want)
	}
}
