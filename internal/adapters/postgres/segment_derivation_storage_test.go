package postgres

import (
	"encoding/json"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

func TestCompactSegmentDerivationKeepsNestedZerosAndExplicitNullProvenance(t *testing.T) {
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
