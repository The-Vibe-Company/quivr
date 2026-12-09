package content

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
)

func goldenSegments() (text, packed, region Segment) {
	text = Segment{PartKey: "body", Text: "Harbour lights at dusk", Start: 0, End: 22, Derivation: SegmentDerivation{Ordinal: 0, UTF8Start: 0, UTF8End: 22, NormalizedSHA256: Hash([]byte("Harbour lights at dusk")), ModelInputSHA256: Hash(nil)}}
	packed = text
	packed.Derivation.SourceRanges = []SourceRange{{PartKey: "body", Start: 0, End: 7}, {PartKey: "caption", Start: 0, End: 5}}
	packed.Derivation.SourceSeparator = "\n"
	region = Segment{PartKey: "image", Derivation: SegmentDerivation{Ordinal: 1, NormalizedSHA256: Hash([]byte("image bytes")), ModelInputSHA256: Hash(nil), Region: &ImageRegion{CoordinateSystem: "normalized_bbox", X: 0.25, Y: 0.5, Width: 0.5, Height: 0.25, ImageWidth: 640, ImageHeight: 480, Label: "boat"}}}
	return text, packed, region
}

// TestSegmentIDsOfLegacySegmentsNeverChange pins, byte for byte, the ids and
// Segmentation digest that text, packed and region segments had before the
// temporal anchor and modality existed (values captured from that code), and
// shows an explicit modality equal to the inferred one keeps them.
func TestSegmentIDsOfLegacySegmentsNeverChange(t *testing.T) {
	text, packed, region := goldenSegments()
	golden := []struct {
		segment Segment
		id      string
	}{
		{text, "segment_6e7649c799f7d9b6c2902a9644d2ef03471be7b77cb98836d8f319d3096a339c"},
		{packed, "packed-segment_9cce9e180baac3d564cf4c659153fd9a57e0dea62bbb2ed261638a8617975258"},
		{region, "region-segment_4a257d47096a656753963a6de6d00730d11c0712e5ccda41dba6448689a23487"},
	}
	for _, g := range golden {
		if got := SegmentID("org_golden", "segmentation_golden", g.segment); got != g.id {
			t.Fatalf("legacy id changed: %s, want %s", got, g.id)
		}
		explicit := g.segment
		explicit.Derivation.Modality = g.segment.Derivation.InferredModality()
		if got := SegmentID("org_golden", "segmentation_golden", explicit); got != g.id {
			t.Fatalf("explicit %s modality changed id: %s, want %s", explicit.Derivation.Modality, got, g.id)
		}
	}
	seg := Segmentation{ID: "segmentation_golden", VersionID: "version_golden", Recipe: "recipe", Segments: []Segment{text, packed, region}}
	if got := SegmentationDigest(seg); got != "d7fc576e71351e3a6848fbaa66d555c2d86299e8455da18ac21a42724144c4b3" {
		t.Fatalf("legacy Segmentation digest changed: %s", got)
	}

	// A temporal anchor, alone or composed with a region, hashes in its own
	// domain, distinct per instant and per modality.
	frame := int64(3)
	keyframe := region
	keyframe.Derivation.Modality = ModalityVideo
	keyframe.Derivation.Temporal = &TemporalAnchor{Unit: TemporalUnit, StartMS: 1500, EndMS: 1500, FrameIndex: &frame}
	later := keyframe
	later.Derivation.Temporal = &TemporalAnchor{Unit: TemporalUnit, StartMS: 1501, EndMS: 1501, FrameIndex: &frame}
	audio := keyframe
	audio.Derivation.Region, audio.Derivation.Modality = nil, ModalityAudio
	ids := map[string]bool{}
	for _, s := range []Segment{text, packed, region, keyframe, later, audio} {
		ids[SegmentID("org_golden", "segmentation_golden", s)] = true
	}
	if len(ids) != 6 {
		t.Fatalf("anchored segments collide: %v", ids)
	}
}

// TestPluginSegmentationAnchors owns which anchor combinations an ingestion
// segment may carry on text and Blob Parts, and their read-back round trip.
func TestPluginSegmentationAnchors(t *testing.T) {
	v := Version{ID: "version_media", Manifest: Manifest{Kind: "manifest", Parts: []Part{
		{Key: "caption", Role: "caption", Content: Text{Kind: "text", Text: "Harbour lights at dusk"}},
		{Key: "clip", Role: "video", Content: Text{Kind: "blob", BlobID: "blob_clip", MediaType: "video/mp4", BlobSHA256: Hash([]byte("clip"))}},
	}}}
	region := &ImageRegion{CoordinateSystem: "normalized_bbox", X: 0, Y: 0, Width: 1, Height: 1}
	instant := &TemporalAnchor{Unit: TemporalUnit, StartMS: 40, EndMS: 40}
	for _, tc := range []struct {
		name  string
		input SegmentInput
		ok    bool
	}{
		{"text", SegmentInput{PartKey: "caption", End: 7}, true},
		{"explicit text", SegmentInput{PartKey: "caption", End: 7, Modality: ModalityText}, true},
		{"image region", SegmentInput{PartKey: "clip", Region: region, Modality: ModalityImage}, true},
		{"video keyframe crop", SegmentInput{PartKey: "clip", Region: region, Temporal: instant, Modality: ModalityVideo}, true},
		{"audio window", SegmentInput{PartKey: "clip", Temporal: &TemporalAnchor{Unit: TemporalUnit, StartMS: 0, EndMS: 900}, Modality: ModalityAudio}, true},
		{"temporal text", SegmentInput{PartKey: "caption", End: 7, Temporal: instant}, true},
		{"audio transcript", SegmentInput{PartKey: "caption", End: 7, Temporal: instant, Modality: ModalityAudio}, true},
		{"audio transcript without a timestamp", SegmentInput{PartKey: "caption", End: 7, Modality: ModalityAudio}, false},
		{"image text", SegmentInput{PartKey: "caption", End: 7, Modality: ModalityImage}, false},
		{"unknown modality", SegmentInput{PartKey: "clip", Region: region, Modality: "smell"}, false},
		{"temporal without modality", SegmentInput{PartKey: "clip", Temporal: instant}, false},
		{"audio with region", SegmentInput{PartKey: "clip", Region: region, Temporal: instant, Modality: ModalityAudio}, false},
		{"reversed window", SegmentInput{PartKey: "clip", Temporal: &TemporalAnchor{Unit: TemporalUnit, StartMS: 9, EndMS: 8}, Modality: ModalityVideo}, false},
		{"seconds", SegmentInput{PartKey: "clip", Temporal: &TemporalAnchor{Unit: "seconds", StartMS: 1, EndMS: 1}, Modality: ModalityVideo}, false},
		{"no anchor", SegmentInput{PartKey: "clip"}, false},
	} {
		seg, err := PluginSegmentation("org_media", v, "recipe", nil, []SegmentInput{tc.input})
		if (err == nil) != tc.ok {
			t.Fatalf("%s: %v, want ok=%v", tc.name, err, tc.ok)
		}
		if tc.ok {
			d := seg.Segments[0].Derivation
			if d.Modality != tc.input.Modality || (d.Temporal == nil) != (tc.input.Temporal == nil) ||
				d.Temporal != nil && *d.Temporal != *tc.input.Temporal {
				t.Fatalf("%s: derivation %+v", tc.name, d)
			}
			// The save boundary accepts what construction accepts,
			// including a temporal-only window without a region.
			if err := (Service{Baseline: savedSegmentations{}}).SaveSegmentation(context.Background(), "org_media", v, seg); err != nil {
				t.Fatalf("%s: save refused: %v", tc.name, err)
			}
		}
	}
	// A stored text segment with an invalid temporal anchor is refused on save.
	seg, err := PluginSegmentation("org_media", v, "recipe", nil, []SegmentInput{{PartKey: "caption", End: 7}})
	if err != nil {
		t.Fatal(err)
	}
	seg.Segments[0].Derivation.Temporal = &TemporalAnchor{Unit: TemporalUnit, StartMS: 9, EndMS: 8}
	seg.Segments[0].ID = SegmentID("org_media", seg.ID, seg.Segments[0])
	if err := (Service{Baseline: savedSegmentations{}}).SaveSegmentation(context.Background(), "org_media", v, seg); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid temporal text segment saved: %v", err)
	}
}

// savedSegmentations accepts every Segmentation the engine boundary forwards.
type savedSegmentations struct{ BaselineRepository }

func (savedSegmentations) SaveSegmentation(context.Context, string, Segmentation) error { return nil }

// TestVerifiedReaderWithholdsCorruptEnds owns the streaming integrity rule:
// the exact bytes end in io.EOF; a short, long or altered object ends in
// ErrArtifactCorrupt, and an altered one never yields its final bytes.
func TestVerifiedReaderWithholdsCorruptEnds(t *testing.T) {
	data := bytes.Repeat([]byte("harbour "), 1000)
	b := Blob{SHA256: Hash(data), Size: int64(len(data))}
	altered := bytes.Clone(data)
	altered[len(altered)-1] ^= 1
	for _, tc := range []struct {
		name string
		body []byte
		ok   bool
	}{{"exact", data, true}, {"short", data[:len(data)-1], false}, {"long", append(bytes.Clone(data), '!'), false}, {"altered", altered, false}} {
		got, err := io.ReadAll(VerifiedReader(io.NopCloser(bytes.NewReader(tc.body)), b))
		if tc.ok != (err == nil) || !tc.ok && !errors.Is(err, ErrArtifactCorrupt) {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if tc.ok && !bytes.Equal(got, data) || tc.name == "altered" && len(got) >= len(data) {
			t.Fatalf("%s: read %d bytes", tc.name, len(got))
		}
	}
	// A transport failure while proving the end is kept and still withholds
	// the final bytes, even though the checksum already matches.
	reset := errors.New("connection reset")
	got, err := io.ReadAll(VerifiedReader(io.NopCloser(io.MultiReader(bytes.NewReader(data), failingReader{reset})), b))
	if !errors.Is(err, reset) || len(got) >= len(data) {
		t.Fatalf("failed end probe: %d bytes, %v", len(got), err)
	}
}

type failingReader struct{ err error }

func (f failingReader) Read([]byte) (int, error) { return 0, f.err }

func TestAudioPlaybackAcrossLastTimedWord(t *testing.T) {
	transcript := decodeTranscript([]byte(`{
		"duration_ms": 6200,
		"segments": [
			{"part_key":"body-1","start_rune":0,"end_rune":4,"start_ms":100,"end_ms":200},
			{"part_key":"body-1","start_rune":5,"end_rune":9,"start_ms":200,"end_ms":300}
		]
	}`))
	for _, tc := range []struct {
		name           string
		start, end     int
		startMS, endMS int64
	}{
		{"timed excerpt", 0, 4, 100, 200},
		{"crosses timing cutoff", 5, 20, 200, 6200},
		{"after timing cutoff", 10, 20, 300, 6200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			passage := Segment{PartKey: "body-1", Start: tc.start, End: tc.end}
			want := TemporalAnchor{Unit: TemporalUnit, StartMS: tc.startMS, EndMS: tc.endMS}
			if got := transcript.audioAnchor(passage, true); got == nil || *got != want {
				t.Fatalf("playback window for [%d,%d): got %+v, want %+v", tc.start, tc.end, got, want)
			}
		})
	}
	packed := Segment{PartKey: "title", Start: 0, End: 4, Derivation: SegmentDerivation{
		SourceRanges: []SourceRange{{PartKey: "title", Start: 0, End: 4}, {PartKey: "body-1", Start: 5, End: 20}},
	}}
	want := TemporalAnchor{Unit: TemporalUnit, StartMS: 200, EndMS: 6200}
	if got := transcript.audioAnchor(packed, true); got == nil || *got != want {
		t.Fatalf("playback window for packed title and transcript: got %+v, want %+v", got, want)
	}
}
