package weaviate

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

// legacySegmentDisplay is the per-passage encoder the precomputed payloads
// replaced. It stays here as the byte-for-byte reference.
type legacySegmentDisplay struct {
	metadata json.RawMessage
	lead     content.Segment
}

func newLegacySegmentDisplay(v content.Version, seg content.Segmentation) legacySegmentDisplay {
	var d legacySegmentDisplay
	if data := v.Extensions[content.CommonMetadataNamespace].Data; len(data) > 0 {
		d.metadata, _ = json.Marshal(data)
	}
	for _, p := range seg.Segments {
		if p.Text == "" || p.Derivation.Region != nil {
			continue
		}
		if d.lead.ID == "" || p.Derivation.Ordinal < d.lead.Derivation.Ordinal ||
			(p.Derivation.Ordinal == d.lead.Derivation.Ordinal && p.ID < d.lead.ID) {
			d.lead = p
		}
	}
	return d
}

func (d legacySegmentDisplay) add(object *projectionObject, p content.Segment) {
	payload := compactDisplayPayload{CommonMetadata: d.metadata}
	if p.Derivation.Ordinal > 0 && p.ID != d.lead.ID {
		payload.LeadSegmentID = d.lead.ID
	}
	if len(payload.CommonMetadata) == 0 && payload.LeadSegmentID == "" {
		return
	}
	if raw, err := json.Marshal(payload); err == nil {
		object.Properties[compactDisplayProperty] = string(raw)
	}
}

func displaySegment(id, text string, ordinal int, region bool) content.Segment {
	s := content.Segment{ID: id, Text: text, Derivation: content.SegmentDerivation{Ordinal: ordinal}}
	if region {
		s.Derivation.Region = &content.ImageRegion{}
	}
	return s
}

func displayVersion(metadata map[string]any) content.Version {
	if metadata == nil {
		return content.Version{}
	}
	return content.Version{Extensions: content.Extensions{content.CommonMetadataNamespace: {Data: metadata}}}
}

// Every passage gets the same compact copy, byte for byte, as the
// per-passage encoder, including absent copies and lead edge cases.
func TestCompactDisplayMatchesPerPassageEncoding(t *testing.T) {
	escaped := map[string]any{"title": "<a & b>", "language": "é ", "n": 3, "nested": map[string]any{"z": 1, "a": []any{"x", nil}}}
	ordered := []content.Segment{displaySegment("s0", "opening", 0, false), displaySegment("s1", "next", 1, false), displaySegment("s2", "last", 2, false)}
	for name, tc := range map[string]struct {
		metadata map[string]any
		segments []content.Segment
	}{
		"empty document":           {},
		"metadata only":            {metadata: map[string]any{"language": "en"}, segments: []content.Segment{displaySegment("s0", "x", 0, false)}},
		"empty metadata":           {metadata: map[string]any{}, segments: ordered},
		"lead without metadata":    {segments: ordered},
		"lead and metadata":        {metadata: escaped, segments: ordered},
		"lead is not first":        {metadata: escaped, segments: []content.Segment{displaySegment("s2", "c", 2, false), displaySegment("s1", "b", 1, false), displaySegment("s0", "a", 1, false)}},
		"ordinal tie by id":        {segments: []content.Segment{displaySegment("b", "x", 3, false), displaySegment("a", "y", 3, false), displaySegment("c", "z", 4, false)}},
		"empty text never leads":   {segments: []content.Segment{displaySegment("s0", "", 0, false), displaySegment("s1", "b", 1, false), displaySegment("s2", "c", 2, false)}},
		"region never leads":       {metadata: map[string]any{"k": "v"}, segments: []content.Segment{displaySegment("img", "caption", 0, true), displaySegment("s1", "b", 1, false), displaySegment("s2", "c", 2, false)}},
		"no eligible lead":         {metadata: map[string]any{"k": "v"}, segments: []content.Segment{displaySegment("img", "caption", 1, true), displaySegment("s1", "", 2, false)}},
		"no lead or metadata":      {segments: []content.Segment{displaySegment("img", "caption", 1, true), displaySegment("s1", "", 2, false)}},
		"empty lead id":            {segments: []content.Segment{displaySegment("", "x", 0, false), displaySegment("s1", "b", 1, false), displaySegment("s2", "c", 2, false)}},
		"escaped lead id":          {metadata: escaped, segments: []content.Segment{displaySegment("<lead&\"é\">", "x", 0, false), displaySegment("s1", "b", 1, false)}},
		"duplicate lead id":        {segments: []content.Segment{displaySegment("s0", "x", 0, false), displaySegment("s0", "y", 2, false), displaySegment("s1", "z", 1, false)}},
		"negative ordinal":         {segments: []content.Segment{displaySegment("s0", "x", -1, false), displaySegment("s1", "y", 1, false)}},
		"unencodable metadata":     {metadata: map[string]any{"bad": func() {}}, segments: ordered},
		"unencodable with no lead": {metadata: map[string]any{"bad": make(chan int)}, segments: []content.Segment{displaySegment("s0", "x", 1, false)}},
	} {
		t.Run(name, func(t *testing.T) {
			v := displayVersion(tc.metadata)
			seg := content.Segmentation{Segments: tc.segments}
			legacy, display := newLegacySegmentDisplay(v, seg), newSegmentDisplay(v, seg)
			// Probe the declared passages and others outside the segmentation.
			probes := slices.Concat(tc.segments, []content.Segment{displaySegment("outside", "x", 5, false), displaySegment(legacy.lead.ID, "x", 7, false), displaySegment("outside", "", 0, false)})
			for i, p := range probes {
				want := projectionObject{Properties: map[string]any{}}
				got := projectionObject{Properties: map[string]any{}}
				legacy.add(&want, p)
				display.add(&got, p)
				w, wok := want.Properties[compactDisplayProperty]
				g, gok := got.Properties[compactDisplayProperty]
				if wok != gok || w != g {
					t.Fatalf("passage %d (%q): got %v (%t), want %v (%t)", i, p.ID, g, gok, w, wok)
				}
				if gok {
					if _, ok := g.(string); !ok {
						t.Fatalf("passage %d: stored %T, want string", i, g)
					}
				}
			}
		})
	}
}

// BenchmarkCompactDisplay encodes the compact copies of one document with
// metadata across its passages, per passage before and once per document now.
func BenchmarkCompactDisplay(b *testing.B) {
	metadata := map[string]any{"language": "en", "title": "Harbour inspection <report>", "authors": []any{"a", "b"}, "year": 2026}
	for _, passages := range []int{8, 64} {
		segments := make([]content.Segment, passages)
		for i := range segments {
			segments[i] = displaySegment(fmt.Sprintf("segment-%04d", i), "passage text", i, false)
		}
		v, seg := displayVersion(metadata), content.Segmentation{Segments: segments}
		objects := make([]projectionObject, passages)
		for i := range objects {
			objects[i].Properties = make(map[string]any, 1)
		}
		b.Run(fmt.Sprintf("passages=%d/per-passage", passages), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				d := newLegacySegmentDisplay(v, seg)
				for i := range segments {
					d.add(&objects[i], segments[i])
				}
			}
		})
		b.Run(fmt.Sprintf("passages=%d/per-document", passages), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				d := newSegmentDisplay(v, seg)
				for i := range segments {
					d.add(&objects[i], segments[i])
				}
			}
		})
	}
}
