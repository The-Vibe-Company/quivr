package content_test

import (
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

func TestModalityMaskHelpers(t *testing.T) {
	if got := content.ModalityBit(content.ModalityText); got != content.ModalityMaskText {
		t.Fatalf("text bit = %d, want %d", got, content.ModalityMaskText)
	}
	if got := content.ModalityBit(content.ModalityImage); got != content.ModalityMaskImage {
		t.Fatalf("image bit = %d, want %d", got, content.ModalityMaskImage)
	}
	if got := content.ModalityBit(content.ModalityAudio); got != content.ModalityMaskAudio {
		t.Fatalf("audio bit = %d, want %d", got, content.ModalityMaskAudio)
	}
	if got := content.ModalityBit(content.ModalityVideo); got != content.ModalityMaskVideo {
		t.Fatalf("video bit = %d, want %d", got, content.ModalityMaskVideo)
	}
	if content.ModalityMaskText != 1 || content.ModalityMaskImage != 2 || content.ModalityMaskAudio != 4 || content.ModalityMaskVideo != 8 {
		t.Fatalf("unexpected mask constants: text=%d image=%d audio=%d video=%d",
			content.ModalityMaskText, content.ModalityMaskImage, content.ModalityMaskAudio, content.ModalityMaskVideo)
	}
	if got := content.ModalityBit(""); got != 0 {
		t.Fatalf("empty bit = %d, want 0", got)
	}
	if got := content.ModalityBit("hologram"); got != 0 {
		t.Fatalf("unknown bit = %d, want 0", got)
	}

	maskCases := []struct {
		name       string
		modalities []string
		wantMask   uint8
		wantOK     bool
	}{
		{"empty", nil, 0, false},
		{"text only", []string{"text"}, content.ModalityMaskText, true},
		{"text and image", []string{"text", "image"}, content.ModalityMaskText | content.ModalityMaskImage, true},
		{"all four", []string{"text", "image", "audio", "video"}, 0x0f, true},
		{"unknown entry", []string{"text", "hologram"}, 0, false},
		{"empty entry", []string{"text", ""}, 0, false},
	}
	for _, tc := range maskCases {
		got, ok := content.ModalityMaskFromStrings(tc.modalities)
		if got != tc.wantMask || ok != tc.wantOK {
			t.Errorf("%s: ModalityMaskFromStrings(%v) = (%d, %t), want (%d, %t)", tc.name, tc.modalities, got, ok, tc.wantMask, tc.wantOK)
		}
	}

	coverCases := []struct {
		name      string
		requested uint8
		corpus    uint8
		want      bool
	}{
		{"text covers text", content.ModalityMaskText, content.ModalityMaskText, true},
		{"text+image covers text", content.ModalityMaskText | content.ModalityMaskImage, content.ModalityMaskText, true},
		{"text+image covers text+image", content.ModalityMaskText | content.ModalityMaskImage, content.ModalityMaskText | content.ModalityMaskImage, true},
		{"text does not cover text+image", content.ModalityMaskText, content.ModalityMaskText | content.ModalityMaskImage, false},
		{"image does not cover text", content.ModalityMaskImage, content.ModalityMaskText, false},
		{"empty corpus never covered", content.ModalityMaskText, 0, false},
		{"empty request never covers text", 0, content.ModalityMaskText, false},
	}
	for _, tc := range coverCases {
		if got := content.ModalityMaskCovers(tc.requested, tc.corpus); got != tc.want {
			t.Errorf("%s: ModalityMaskCovers(%d, %d) = %t, want %t", tc.name, tc.requested, tc.corpus, got, tc.want)
		}
	}

	seg := content.Segmentation{
		Segments: []content.Segment{
			{ID: "s1", Derivation: content.SegmentDerivation{}},
			{ID: "s2", Derivation: content.SegmentDerivation{Region: &content.ImageRegion{CoordinateSystem: "normalized_bbox", Width: 1, Height: 1}}},
		},
	}
	if got := content.SegmentationModalityMask(seg, false); got != (content.ModalityMaskText | content.ModalityMaskImage) {
		t.Fatalf("SegmentationModalityMask without audio = %d, want %d", got, content.ModalityMaskText|content.ModalityMaskImage)
	}
	if got := content.SegmentationModalityMask(seg, true); got != (content.ModalityMaskText | content.ModalityMaskImage | content.ModalityMaskAudio) {
		t.Fatalf("SegmentationModalityMask with audio = %d, want %d", got, content.ModalityMaskText|content.ModalityMaskImage|content.ModalityMaskAudio)
	}
}
