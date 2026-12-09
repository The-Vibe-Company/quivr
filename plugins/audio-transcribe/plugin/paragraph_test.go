package plugin

import (
	"reflect"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// assertTimedSegments checks that every timestamp segment points at exactly its
// text in the rendered body and that all parts were resolved.
func assertTimedSegments(t *testing.T, resp *quivrplugin.NormalizerResponse) []timestampSegment {
	t.Helper()
	bodies := map[string][]rune{}
	for _, part := range resp.Manifest.Parts {
		if part.Role == "body" {
			bodies[part.Key] = []rune(part.Content.Text)
		}
	}
	segments := resp.Extensions[transcriptNamespace].Data["segments"].([]timestampSegment)
	for i, segment := range segments {
		body, ok := bodies[segment.PartKey]
		if !ok {
			t.Fatalf("segment %d references missing part %q", i, segment.PartKey)
		}
		if segment.StartRune < 0 || segment.StartRune >= segment.EndRune || segment.EndRune > len(body) {
			t.Fatalf("segment %d has invalid rune offsets: %+v (body runes: %d)", i, segment, len(body))
		}
		if got := string(body[segment.StartRune:segment.EndRune]); got != segment.Text {
			t.Fatalf("segment %d text = %q, body slice = %q", i, segment.Text, got)
		}
		if segment.StartMS < 0 || segment.EndMS < segment.StartMS {
			t.Fatalf("segment %d has invalid timing: %+v", i, segment)
		}
	}
	return segments
}

func at(value float64) *float64 { return &value }

func TestPauseGapParagraphWithoutSpeakers(t *testing.T) {
	duration := 4.0
	for _, tc := range []struct {
		name       string
		nextStart  float64
		wantBody   string
		wantSecond timestampSegment
	}{
		{
			name: "exactly the threshold", nextStart: 2.5,
			wantBody:   "First.\n\nSecond.",
			wantSecond: timestampSegment{"body-1", 8, 15, 2500, 3500, "Second.", ""},
		},
		{
			name: "below the threshold", nextStart: 2.499,
			wantBody:   "First. Second.",
			wantSecond: timestampSegment{"body-1", 7, 14, 2499, 3500, "Second.", ""},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := audioRequest(t, wavFixture(t))
			cfg := config{Language: "en", Model: "fixture-model", Mode: "clean", MaxDuration: 4}
			resp, err := buildResponse(req, cfg, transcription{
				Text: "First. Second.", Language: "english", Duration: &duration,
				Segments: []timedText{
					{Text: "First.", Start: at(0), End: at(1)},
					{Text: "Second.", Start: at(tc.nextStart), End: at(3.5)},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := resp.Manifest.Parts[2].Content.Text; got != tc.wantBody {
				t.Fatalf("body = %q, want %q", got, tc.wantBody)
			}
			got := assertTimedSegments(t, resp)
			want := []timestampSegment{
				{"body-1", 0, 6, 0, 1000, "First.", ""},
				tc.wantSecond,
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("segments = %+v, want %+v", got, want)
			}
			if _, ok := resp.Extensions[transcriptNamespace].Data["speakers"]; ok {
				t.Fatal("unexpected speakers metadata")
			}
		})
	}
}

func TestSpeakerTurnsBecomeParagraphs(t *testing.T) {
	duration := 3.2
	req := audioRequest(t, wavFixture(t))
	cfg := config{Language: "en", Model: "fixture-model", Mode: "clean", MaxDuration: 4, Diarize: true}
	resp, err := buildResponse(req, cfg, transcription{
		Text: "First. Second. Third.", Language: "english", Duration: &duration,
		Segments: []timedText{
			{Text: "First.", Start: at(0), End: at(1), Speaker: []byte(`"a"`)},
			{Text: "Second.", Start: at(1.1), End: at(2.1), Speaker: []byte(`"b"`)},
			{Text: "Third.", Start: at(2.2), End: at(3.2), Speaker: []byte(`"a"`)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	const wantBody = "Speaker 1: First.\n\nSpeaker 2: Second.\n\nSpeaker 1: Third."
	if got := resp.Manifest.Parts[2].Content.Text; got != wantBody {
		t.Fatalf("body = %q, want %q", got, wantBody)
	}
	if strings.Count(wantBody, "\n\n") != 2 || strings.Contains(strings.ReplaceAll(wantBody, "\n\n", ""), "\n") {
		t.Fatal("speaker turns must be separated by exactly one blank line")
	}
	want := []timestampSegment{
		{"body-1", 11, 17, 0, 1000, "First.", "a"},
		{"body-1", 30, 37, 1100, 2100, "Second.", "b"},
		{"body-1", 50, 56, 2200, 3200, "Third.", "a"},
	}
	if got := assertTimedSegments(t, resp); !reflect.DeepEqual(got, want) {
		t.Fatalf("segments = %+v, want %+v", got, want)
	}
	data := resp.Extensions[transcriptNamespace].Data
	if speakers := data["speakers"]; !reflect.DeepEqual(speakers, []string{"a", "b"}) {
		t.Fatalf("speakers = %v", speakers)
	}
}

func TestContinuousSpeakerStaysInOneParagraph(t *testing.T) {
	duration := 3.0
	req := audioRequest(t, wavFixture(t))
	cfg := config{Language: "en", Model: "fixture-model", Mode: "clean", MaxDuration: 4, Diarize: true}
	resp, err := buildResponse(req, cfg, transcription{
		Text: "First. Second.", Language: "english", Duration: &duration,
		Segments: []timedText{
			{Text: "First.", Start: at(0), End: at(1), Speaker: []byte(`"a"`)},
			{Text: "Second.", Start: at(2), End: at(3), Speaker: []byte(`"a"`)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	const wantBody = "Speaker 1: First. Second."
	if got := resp.Manifest.Parts[2].Content.Text; got != wantBody {
		t.Fatalf("body = %q, want %q", got, wantBody)
	}
	if strings.Contains(wantBody, "\n\n") || strings.Count(wantBody, "Speaker ") != 1 {
		t.Fatal("a short pause within one turn must stay in the same paragraph")
	}
	want := []timestampSegment{
		{"body-1", 11, 17, 0, 1000, "First.", "a"},
		{"body-1", 18, 25, 2000, 3000, "Second.", "a"},
	}
	if got := assertTimedSegments(t, resp); !reflect.DeepEqual(got, want) {
		t.Fatalf("segments = %+v, want %+v", got, want)
	}
}

func TestLongPauseSplitsOneSpeakerTurn(t *testing.T) {
	duration := 4.0
	req := audioRequest(t, wavFixture(t))
	cfg := config{Language: "en", Model: "fixture-model", Mode: "clean", MaxDuration: 5, Diarize: true}
	resp, err := buildResponse(req, cfg, transcription{
		Text: "First. Second.", Language: "english", Duration: &duration,
		Segments: []timedText{
			{Text: "First.", Start: at(0), End: at(1), Speaker: []byte(`"a"`)},
			{Text: "Second.", Start: at(2.5), End: at(4), Speaker: []byte(`"a"`)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	const wantBody = "Speaker 1: First.\n\nSecond."
	if got := resp.Manifest.Parts[2].Content.Text; got != wantBody {
		t.Fatalf("body = %q, want %q", got, wantBody)
	}
	if strings.Count(wantBody, "Speaker ") != 1 {
		t.Fatal("a pause inside one turn must not repeat the speaker label")
	}
	want := []timestampSegment{
		{"body-1", 11, 17, 0, 1000, "First.", "a"},
		{"body-1", 19, 26, 2500, 4000, "Second.", "a"},
	}
	if got := assertTimedSegments(t, resp); !reflect.DeepEqual(got, want) {
		t.Fatalf("segments = %+v, want %+v", got, want)
	}
}

func TestMissingTimestampsAndSpeakersKeepPlainBody(t *testing.T) {
	duration := 2.0
	for _, diarize := range []bool{false, true} {
		req := audioRequest(t, wavFixture(t))
		cfg := config{Language: "en", Model: "fixture-model", Mode: "clean", MaxDuration: 2, Diarize: diarize}
		resp, err := buildResponse(req, cfg, transcription{
			Text: "  Plain   transcript. ", Language: "english", Duration: &duration,
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := resp.Manifest.Parts[2].Content.Text; got != "Plain transcript." {
			t.Fatalf("diarize=%v body = %q", diarize, got)
		}
		data := resp.Extensions[transcriptNamespace].Data
		if segments := data["segments"].([]timestampSegment); len(segments) != 0 {
			t.Fatalf("diarize=%v segments = %+v, want none", diarize, segments)
		}
		if _, ok := data["speakers"]; ok {
			t.Fatalf("diarize=%v unexpected speakers metadata", diarize)
		}
	}
}
