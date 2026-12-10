package plugin

import (
	"encoding/json"
	"math"
	"math/rand/v2"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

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

// legacyPackTimestamps is the pre-optimization json.Marshal sizing implementation
// retained as an oracle for differential parity tests and paired benchmarks.
func legacyPackTimestamps(parts []bodyPart, timestamps []positionedTimestamp, groupWords, compact bool) ([]timestampSegment, bool) {
	segments := make([]timestampSegment, 0)
	var pending timestampSegment
	var pendingWord bool
	part, byteOffset, runeOffset, groupStart := 0, 0, 0, 0
	partKey := bodyKey(part)
	used := 1
	flush := func() bool {
		if pending.Text == "" {
			return true
		}
		encoded, _ := json.Marshal(pending)
		used += len(encoded) + 1
		if used > timestampJSONBudget || len(segments) == maxTimestampSegments {
			return false
		}
		segments = append(segments, pending)
		return true
	}

	for _, timestamp := range timestamps {
		previousPart := part
		for part < len(parts) && timestamp.byteStart >= parts[part].byteStart+len(parts[part].text) {
			part++
			byteOffset, runeOffset = 0, 0
		}
		if part == len(parts) {
			break
		}
		if part != previousPart {
			partKey = bodyKey(part)
		}
		body := parts[part].text
		offset := timestamp.byteStart - parts[part].byteStart
		endByte := offset + len(timestamp.Text)
		if offset < 0 || endByte > len(body) {
			continue
		}

		segment := timestamp.timestampSegment
		segment.PartKey = partKey
		gap := body[byteOffset:offset]
		segment.StartRune = runeOffset + utf8.RuneCountInString(gap)
		segment.EndRune = segment.StartRune + utf8.RuneCountInString(segment.Text)
		if groupWords && pendingWord && timestamp.word && canJoinWords(pending, segment, gap, compact) {
			pending.Text = body[groupStart:endByte]
			pending.EndRune = segment.EndRune
			pending.EndMS = max(pending.EndMS, segment.EndMS)
		} else {
			if !flush() {
				return segments, false
			}
			pending, pendingWord, groupStart = segment, timestamp.word, offset
		}
		byteOffset, runeOffset = endByte, segment.EndRune
	}

	fits := flush()
	return segments, fits
}

func legacySpeakerID(item timedText) string {
	var id string
	if len(item.Speaker) == 0 || json.Unmarshal(item.Speaker, &id) != nil ||
		strings.TrimSpace(id) == "" || utf8.RuneCountInString(id) > maxSpeakerRunes {
		return ""
	}
	return id
}

func legacyHasSpeaker(timing []timedText) bool {
	for _, item := range timing {
		if legacySpeakerID(item) != "" {
			return true
		}
	}
	return false
}

func legacyAlignSpeakerTiming(text string, timing []timedText, duration float64, words bool) []speakerSpan {
	spans := make([]speakerSpan, 0, min(len(timing), maxTimestampSegments))
	offset := 0
	for _, item := range timing {
		label := item.label()
		startMS, endMS, ok := item.timestampRange(duration, words)
		if label == "" || !ok {
			continue
		}
		searchEnd := min(len(text), offset+timestampLookahead+len(label))
		start := matchingOffset(text, offset, searchEnd, label)
		if start < 0 {
			continue
		}
		offset = start + len(label)
		spans = append(spans, speakerSpan{
			start: start, end: offset, startMS: startMS, endMS: endMS, speaker: legacySpeakerID(item), word: words,
		})
	}
	return spans
}

func TestJSONStringLenParity(t *testing.T) {
	// Every single byte 0x00..0xFF individually.
	for b := range 256 {
		s := string([]byte{byte(b)})
		encoded, err := json.Marshal(s)
		if err != nil {
			t.Fatalf("json.Marshal(0x%02x): %v", b, err)
		}
		if got := jsonStringLen(s); got != len(encoded) {
			t.Fatalf("byte 0x%02x: jsonStringLen = %d, len(json.Marshal) = %d (%s)", b, got, len(encoded), encoded)
		}
	}

	cases := []string{
		"",
		"plain ASCII text 1234567890",
		`"quoted" and \backslash\`,
		`<script>alert("x & y")</script>`,
		"control:\x00\x01\x07\b\t\n\x0b\f\r\x0e\x1f\x7f",
		"line\u2028sep and para\u2029sep",
		"\u2028\u2029\u2028\u2029",
		"café naïve 日本語 🌱 𝄞",
		"literal replacement \uFFFD rune",
		string([]byte{0x80, 0xbf, 0xc0, 0xaf, 0xe0, 0x80, 0x80, 0xed, 0xa0, 0x80, 0xed, 0xbf, 0xbf, 0xfe, 0xff}),
		"mix<" + string([]byte{0xff}) + ">&\u2028\"\\\n\t\b\f\r\x00café🌱\u2029",
		string([]byte{'a', 0xc3, 'b', 0xe2, 0x80, 'c', 0xf0, 0x9f, 0x92, 'd'}),
	}
	for _, s := range cases {
		encoded, err := json.Marshal(s)
		if err != nil {
			t.Fatalf("json.Marshal(%q): %v", s, err)
		}
		if got := jsonStringLen(s); got != len(encoded) {
			t.Fatalf("jsonStringLen(%q) = %d, want %d (%s)", s, got, len(encoded), encoded)
		}
	}
}

func TestJSONIntLenParity(t *testing.T) {
	values := []int{
		0, 1, -1, 9, -9, 10, -10, 99, -99, 100, -100,
		999, -999, 1_000, -1_000, 9_999, -9_999, 10_000, -10_000,
		99_999, -99_999, 100_000, -100_000,
		999_999, -999_999, 1_000_000, -1_000_000,
		9_999_999, -9_999_999, 10_000_000, -10_000_000,
		99_999_999, -99_999_999, 100_000_000, -100_000_000,
		999_999_999, -999_999_999, 1_000_000_000, -1_000_000_000,
		9_999_999_999, -9_999_999_999, 10_000_000_000, -10_000_000_000,
		math.MaxInt32, math.MinInt32, math.MaxInt, math.MinInt,
	}
	for p := 1; p > 0 && p <= math.MaxInt/10; p *= 10 {
		values = append(values, p-1, p, p+1, -(p - 1), -p, -(p + 1))
	}
	for _, v := range values {
		encoded, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("json.Marshal(%d): %v", v, err)
		}
		if got := jsonIntLen(v); got != len(encoded) {
			t.Fatalf("jsonIntLen(%d) = %d, want %d (%s)", v, got, len(encoded), encoded)
		}
	}
}

func TestTimestampSegmentJSONLenParity(t *testing.T) {
	edgeSegments := []timestampSegment{
		{},
		{PartKey: "body-1", StartRune: 0, EndRune: 5, StartMS: 0, EndMS: 500, Text: "Hello"},
		{PartKey: "body-2", StartRune: 100, EndRune: 250, StartMS: 123456, EndMS: 138456, Text: `<a & b> "quoted" \ \u2028` + "\u2028\u2029\x00\b\f\n\r\t", Speaker: `sp<"1">&` + "\u2028"},
		{PartKey: "", StartRune: math.MinInt, EndRune: math.MaxInt, StartMS: -1, EndMS: 1_000_000_000, Text: string([]byte{0xff, 0xfe, 'x'}), Speaker: "Élodie 🌱"},
		{PartKey: "body-4", StartRune: 999999999, EndRune: 1000000000, StartMS: millis(0.0004), EndMS: millis(1800.9999), Text: "café \uFFFD ok", Speaker: ""},
	}
	for i, seg := range edgeSegments {
		encoded, err := json.Marshal(seg)
		if err != nil {
			t.Fatalf("edge[%d]: %v", i, err)
		}
		if got := timestampSegmentJSONLen(seg); got != len(encoded) {
			t.Fatalf("edge[%d]: timestampSegmentJSONLen = %d, want %d (%s)", i, got, len(encoded), encoded)
		}
	}

	// Randomized differential property test covering ASCII, UTF-8, HTML escapes,
	// U+2028/U+2029, quotes, backslashes, control bytes, invalid UTF-8, and int edges.
	rng := rand.New(rand.NewPCG(42, 34655))
	alphabet := []string{
		"a", "Z", " ", ".", ",", `"`, `\`, "<", ">", "&",
		"\x00", "\x01", "\b", "\t", "\n", "\x0b", "\f", "\r", "\x1f", "\x7f",
		"\u2028", "\u2029", "\uFFFD", "é", "日", "🌱",
		string([]byte{0x80}), string([]byte{0xc3}), string([]byte{0xed, 0xa0, 0x80}), string([]byte{0xff}),
	}
	randString := func(maxParts int) string {
		n := rng.IntN(maxParts + 1)
		var b strings.Builder
		for range n {
			b.WriteString(alphabet[rng.IntN(len(alphabet))])
		}
		return b.String()
	}
	intEdges := []int{0, 1, -1, 9, 10, 99, 100, 999999999, 1000000000, math.MinInt32, math.MaxInt32, math.MinInt, math.MaxInt}
	randInt := func() int {
		if rng.IntN(4) == 0 {
			return intEdges[rng.IntN(len(intEdges))]
		}
		v := rng.IntN(2_000_000_000)
		if rng.IntN(5) == 0 {
			return -v
		}
		return v
	}

	for i := range 5000 {
		seg := timestampSegment{
			PartKey:   randString(8),
			StartRune: randInt(),
			EndRune:   randInt(),
			StartMS:   randInt(),
			EndMS:     randInt(),
			Text:      randString(24),
			Speaker:   randString(10),
		}
		if i%3 == 0 {
			seg.Speaker = ""
		}
		encoded, err := json.Marshal(seg)
		if err != nil {
			t.Fatalf("case %d: json.Marshal: %v", i, err)
		}
		if got := timestampSegmentJSONLen(seg); got != len(encoded) {
			t.Fatalf("case %d: timestampSegmentJSONLen(%+v) = %d, want %d (%s)", i, seg, got, len(encoded), encoded)
		}
	}

	allocSeg := timestampSegment{
		PartKey: "body-1", StartRune: 12, EndRune: 48, StartMS: 1200, EndMS: 4800,
		Text: `Café <tag> & "quote" \ line` + "\u2028ok", Speaker: "SPEAKER_01",
	}
	if allocs := testing.AllocsPerRun(100, func() {
		_ = timestampSegmentJSONLen(allocSeg)
	}); allocs != 0 {
		t.Fatalf("timestampSegmentJSONLen allocated %.1f allocs/run, want 0", allocs)
	}
}

func FuzzTimestampSegmentJSONLen(f *testing.F) {
	f.Add("body-1", 0, 10, 0, 1000, `hello <world> & "quotes" \`, "speaker_1")
	f.Add("", -1, math.MaxInt, math.MinInt, 0, "\x00\b\f\n\r\t\x1f\u2028\u2029\uFFFD🌱", "")
	f.Add("body-2", 999999999, 1000000000, 12345, 67890, string([]byte{0xff, 0x80, 0xed, 0xa0, 0x80}), `"<>&`)
	f.Fuzz(func(t *testing.T, partKey string, startRune, endRune, startMS, endMS int, text, speaker string) {
		seg := timestampSegment{
			PartKey: partKey, StartRune: startRune, EndRune: endRune,
			StartMS: startMS, EndMS: endMS, Text: text, Speaker: speaker,
		}
		encoded, err := json.Marshal(seg)
		if err != nil {
			t.Fatal(err)
		}
		if got := timestampSegmentJSONLen(seg); got != len(encoded) {
			t.Fatalf("timestampSegmentJSONLen = %d, want %d for %+v (%s)", got, len(encoded), seg, encoded)
		}
	})
}

func TestPackTimestampsExactParity(t *testing.T) {
	// Exercise tight budget boundaries with HTML-escaped, quoted, UTF-8, and U+2028/U+2029 text.
	phrases := []string{
		`Alpha <beta> & "gamma"`,
		`Café \ path`,
		"Line\u2028break & para\u2029sep",
		"🌱 emoji & <tag>",
		"Plain spoken phrase number",
	}
	speakers := []string{"", "SPEAKER_00", `sp<"1">&`, "Élodie"}

	var body strings.Builder
	var timestamps []positionedTimestamp
	for i := range 600 {
		if i > 0 {
			body.WriteByte(' ')
		}
		start := body.Len()
		txt := phrases[i%len(phrases)] + " " + strconv.Itoa(i)
		body.WriteString(txt)
		timestamps = append(timestamps, positionedTimestamp{
			byteStart: start,
			word:      i%2 == 0,
			timestampSegment: timestampSegment{
				StartMS: i * 500,
				EndMS:   (i + 1) * 500,
				Text:    txt,
				Speaker: speakers[i%len(speakers)],
			},
		})
	}
	parts := packBody(body.String())

	for _, tc := range []struct {
		name       string
		groupWords bool
		compact    bool
	}{
		{"ungrouped", false, false},
		{"grouped_regular", true, false},
		{"grouped_compact", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantSegs, wantFits := legacyPackTimestamps(parts, timestamps, tc.groupWords, tc.compact)
			gotSegs, gotFits := packTimestamps(parts, timestamps, tc.groupWords, tc.compact)
			if gotFits != wantFits || !reflect.DeepEqual(gotSegs, wantSegs) {
				t.Fatalf("packTimestamps mismatch: got (%d segs, fits=%v), want (%d segs, fits=%v)",
					len(gotSegs), gotFits, len(wantSegs), wantFits)
			}
			wire, err := json.Marshal(gotSegs)
			if err != nil {
				t.Fatal(err)
			}
			if len(wire) > timestampJSONBudget {
				t.Fatalf("marshaled segments = %d bytes, exceeds budget %d", len(wire), timestampJSONBudget)
			}
		})
	}
}

func TestSpeakerIDAndDiarizationParity(t *testing.T) {
	rawCases := []json.RawMessage{
		nil,
		json.RawMessage(``),
		json.RawMessage(`   `),
		json.RawMessage(`null`),
		json.RawMessage(`0`),
		json.RawMessage(`123`),
		json.RawMessage(`true`),
		json.RawMessage(`false`),
		json.RawMessage(`{}`),
		json.RawMessage(`[]`),
		json.RawMessage(`["a"]`),
		json.RawMessage(`""`),
		json.RawMessage(`"   "`),
		json.RawMessage(`"a"`),
		json.RawMessage(`"SPEAKER_00"`),
		json.RawMessage(" \t\r\n\"SPEAKER_01\"\n "),
		json.RawMessage("\v\"SPEAKER_01\""),
		json.RawMessage("\"SPEAKER_01\"\x00"),
		json.RawMessage(`"SPEAKER_01" trailing`),
		json.RawMessage(`"unterminated`),
		json.RawMessage(`"a""b"`),
		json.RawMessage(`"a","b"`),
		json.RawMessage(`"a\"b"`),
		json.RawMessage(`"a\\b"`),
		json.RawMessage(`"a\nb"`),
		json.RawMessage(`"a\u0020b"`),
		json.RawMessage(`"\u0020\t\n"`),
		json.RawMessage(`"\u2028"`),
		json.RawMessage(`"bad\escape"`),
		json.RawMessage("\"raw\nnewline\""),
		json.RawMessage("\"raw\x00nul\""),
		json.RawMessage("\"raw\x1fctl\""),
		json.RawMessage("\"del\x7fok\""),
		json.RawMessage(`"Élodie 🌱"`),
		json.RawMessage("\"\u00a0\u2003\""),
		json.RawMessage([]byte{'"', 0xff, '"'}),
		json.RawMessage([]byte{'"', 'a', 0x80, 'b', '"'}),
		json.RawMessage([]byte{'"', 0xed, 0xa0, 0x80, '"'}),
		json.RawMessage(`"` + strings.Repeat("a", maxSpeakerRunes) + `"`),
		json.RawMessage(`"` + strings.Repeat("a", maxSpeakerRunes+1) + `"`),
		json.RawMessage(`"` + strings.Repeat("é", maxSpeakerRunes) + `"`),
		json.RawMessage(`"` + strings.Repeat("é", maxSpeakerRunes+1) + `"`),
		json.RawMessage(`"` + strings.Repeat("🌱", maxSpeakerRunes) + `"`),
		json.RawMessage(`"` + strings.Repeat("🌱", maxSpeakerRunes+1) + `"`),
	}

	for i, raw := range rawCases {
		item := timedText{Speaker: raw}
		want := legacySpeakerID(item)
		if got := item.speakerID(); got != want {
			t.Fatalf("case %d (%q): speakerID() = %q, want %q", i, raw, got, want)
		}
		if gotHas := item.hasSpeakerID(); gotHas != (want != "") {
			t.Fatalf("case %d (%q): hasSpeakerID() = %v, want %v", i, raw, gotHas, want != "")
		}
	}

	// Randomized differential check on speakerID / hasSpeakerID.
	rng := rand.New(rand.NewPCG(7, 34655))
	pieces := []string{
		`"`, `\`, `\"`, `\\`, `\n`, `\u0041`, `\u0020`, " ", "\t", "\r", "\n", "\v",
		"\x00", "\x1f", "\x7f", "a", "SPEAKER_0", "é", "🌱", "\u00a0", "null", "123",
		string([]byte{0xff}), string([]byte{0x80}),
	}
	for i := range 2000 {
		var b []byte
		if rng.IntN(2) == 0 {
			b = append(b, '"')
			n := rng.IntN(8)
			for range n {
				b = append(b, pieces[rng.IntN(len(pieces))]...)
			}
			b = append(b, '"')
		} else {
			n := rng.IntN(6)
			for range n {
				b = append(b, pieces[rng.IntN(len(pieces))]...)
			}
		}
		item := timedText{Speaker: json.RawMessage(b)}
		want := legacySpeakerID(item)
		if got := item.speakerID(); got != want {
			t.Fatalf("rand %d (%q): speakerID() = %q, want %q", i, b, got, want)
		}
		if gotHas := item.hasSpeakerID(); gotHas != (want != "") {
			t.Fatalf("rand %d (%q): hasSpeakerID() = %v, want %v", i, b, gotHas, want != "")
		}
	}

	// Parity for hasSpeaker and alignSpeakerTiming across mixed plain/escaped/invalid labels.
	var transcript strings.Builder
	timing := make([]timedText, 0, len(rawCases)*2)
	for round := range 2 {
		for i, raw := range rawCases {
			idx := round*len(rawCases) + i
			word := "w" + strconv.Itoa(idx)
			if idx > 0 {
				transcript.WriteByte(' ')
			}
			transcript.WriteString(word)
			timing = append(timing, timedText{
				Word: word, Start: at(float64(idx) * 0.5), End: at(float64(idx+1) * 0.5), Speaker: raw,
			})
		}
	}
	duration := float64(len(timing)) * 0.5
	if got, want := hasSpeaker(timing), legacyHasSpeaker(timing); got != want {
		t.Fatalf("hasSpeaker = %v, want %v", got, want)
	}
	gotSpans := alignSpeakerTiming(transcript.String(), timing, duration, true)
	wantSpans := legacyAlignSpeakerTiming(transcript.String(), timing, duration, true)
	if !reflect.DeepEqual(gotSpans, wantSpans) {
		t.Fatalf("alignSpeakerTiming mismatch:\ngot  %+v\nwant %+v", gotSpans, wantSpans)
	}

	// Zero-allocation verification on the unescaped fast path.
	plainList := []timedText{
		{Speaker: json.RawMessage(`null`)},
		{Speaker: json.RawMessage(`""`)},
		{Speaker: json.RawMessage(`"   "`)},
		{Speaker: json.RawMessage(`"SPEAKER_00"`)},
	}
	if allocs := testing.AllocsPerRun(100, func() {
		if !hasSpeaker(plainList) {
			t.Fatal("expected speaker")
		}
	}); allocs != 0 {
		t.Fatalf("hasSpeaker allocated %.1f allocs/run, want 0", allocs)
	}
	utf8List := []timedText{
		{Speaker: json.RawMessage(`"Élodie"`)},
	}
	if allocs := testing.AllocsPerRun(100, func() {
		if !hasSpeaker(utf8List) {
			t.Fatal("expected speaker")
		}
	}); allocs != 0 {
		t.Fatalf("hasSpeaker(UTF-8) allocated %.1f allocs/run, want 0", allocs)
	}
}

func FuzzSpeakerIDParity(f *testing.F) {
	f.Add([]byte(`"SPEAKER_00"`))
	f.Add([]byte(`"Élodie"`))
	f.Add([]byte(`"a\"b"`))
	f.Add([]byte(`"a""b"`))
	f.Add([]byte(`null`))
	f.Add([]byte{'"', 0xff, '"'})
	f.Add([]byte(" \t\"x\"\n"))
	f.Fuzz(func(t *testing.T, raw []byte) {
		item := timedText{Speaker: json.RawMessage(raw)}
		want := legacySpeakerID(item)
		if got := item.speakerID(); got != want {
			t.Fatalf("speakerID(%q) = %q, want %q", raw, got, want)
		}
		if gotHas := item.hasSpeakerID(); gotHas != (want != "") {
			t.Fatalf("hasSpeakerID(%q) = %v, want %v", raw, gotHas, want != "")
		}
	})
}

func buildBenchWordTranscript(wordCount int, vocabulary []string, sentenceWords int, speakers []json.RawMessage) (string, []timedText, []bodyPart, []positionedTimestamp) {
	words := make([]timedText, 0, wordCount)
	var transcript strings.Builder
	for i := range wordCount {
		if i > 0 {
			transcript.WriteByte(' ')
		}
		word := vocabulary[i%len(vocabulary)]
		transcript.WriteString(word)
		if sentenceWords > 0 && (i+1)%sentenceWords == 0 {
			transcript.WriteByte('.')
		}
		start, end := float64(i*400)/1000, float64((i+1)*400)/1000
		var sp json.RawMessage
		if len(speakers) > 0 {
			sp = speakers[(i/40)%len(speakers)]
		}
		words = append(words, timedText{Word: word, Start: &start, End: &end, Speaker: sp})
	}
	text := transcript.String()
	parts := packBody(text)
	timestamps := alignTimestamps(parts, words, float64(wordCount*400)/1000, true)
	return text, words, parts, timestamps
}

func BenchmarkPackTimestamps(b *testing.B) {
	_, _, regularParts, regularTS := buildBenchWordTranscript(
		4500,
		[]string{"the", "café", "opened", "and", "people", "walked", "inside", "for", "tea"},
		25,
		nil,
	)
	_, _, compactParts, compactTS := buildBenchWordTranscript(
		4500,
		[]string{"café", "gathered", "inside", "around", "tables", "serving", "coffee", "during", "winter"},
		20,
		nil,
	)

	var segBody strings.Builder
	segTS := make([]positionedTimestamp, 0, 512)
	for i := range 512 {
		if i > 0 {
			segBody.WriteByte(' ')
		}
		start := segBody.Len()
		txt := `Segment ` + strconv.Itoa(i) + ` <café> & "quote"`
		segBody.WriteString(txt)
		segTS = append(segTS, positionedTimestamp{
			byteStart: start,
			timestampSegment: timestampSegment{
				StartMS: i * 1000, EndMS: (i + 1) * 1000, Text: txt, Speaker: "SPEAKER_0" + strconv.Itoa(i%4),
			},
		})
	}
	segParts := packBody(segBody.String())

	for _, tc := range []struct {
		name       string
		parts      []bodyPart
		timestamps []positionedTimestamp
		groupWords bool
		compact    bool
	}{
		{"CohereWords30Min", regularParts, regularTS, true, false},
		{"CohereWordsCompact", compactParts, compactTS, true, true},
		{"Segments512", segParts, segTS, false, false},
	} {
		b.Run(tc.name+"/Before", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				segs, _ := legacyPackTimestamps(tc.parts, tc.timestamps, tc.groupWords, tc.compact)
				if len(segs) == 0 {
					b.Fatal("empty")
				}
			}
		})
		b.Run(tc.name+"/After", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				segs, _ := packTimestamps(tc.parts, tc.timestamps, tc.groupWords, tc.compact)
				if len(segs) == 0 {
					b.Fatal("empty")
				}
			}
		})
	}
}

func BenchmarkTimestampSegmentJSONLen(b *testing.B) {
	seg := timestampSegment{
		PartKey: "body-1", StartRune: 1024, EndRune: 1180, StartMS: 120400, EndMS: 135200,
		Text: `The café opened early & "people" walked inside for <tea>.`, Speaker: "SPEAKER_01",
	}
	b.Run("Before_Marshal", func(b *testing.B) {
		b.ReportAllocs()
		var total int
		for b.Loop() {
			encoded, _ := json.Marshal(seg)
			total += len(encoded)
		}
		if total == 0 {
			b.Fatal("zero")
		}
	})
	b.Run("After_DirectLen", func(b *testing.B) {
		b.ReportAllocs()
		var total int
		for b.Loop() {
			total += timestampSegmentJSONLen(seg)
		}
		if total == 0 {
			b.Fatal("zero")
		}
	})
}

func BenchmarkSpeakerID(b *testing.B) {
	cases := []struct {
		name string
		raw  json.RawMessage
	}{
		{"PlainASCII", json.RawMessage(`"SPEAKER_00"`)},
		{"PlainUTF8", json.RawMessage(`"Élodie"`)},
		{"Null", json.RawMessage(`null`)},
		{"EscapedFallback", json.RawMessage(`"speaker \"A\""`)},
	}
	for _, tc := range cases {
		item := timedText{Speaker: tc.raw}
		b.Run(tc.name+"/Before", func(b *testing.B) {
			b.ReportAllocs()
			var n int
			for b.Loop() {
				n += len(legacySpeakerID(item))
			}
			_ = n
		})
		b.Run(tc.name+"/After", func(b *testing.B) {
			b.ReportAllocs()
			var n int
			for b.Loop() {
				n += len(item.speakerID())
			}
			_ = n
		})
	}
}

func BenchmarkHasSpeaker(b *testing.B) {
	noSpeakers := make([]timedText, 4500)
	for i := range noSpeakers {
		noSpeakers[i].Speaker = json.RawMessage(`null`)
	}
	lateSpeaker := make([]timedText, 4500)
	for i := range lateSpeaker {
		lateSpeaker[i].Speaker = json.RawMessage(`""`)
	}
	lateSpeaker[4499].Speaker = json.RawMessage(`"SPEAKER_01"`)

	for _, tc := range []struct {
		name  string
		items []timedText
	}{
		{"AllNull4500", noSpeakers},
		{"LateSpeaker4500", lateSpeaker},
	} {
		b.Run(tc.name+"/Before", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = legacyHasSpeaker(tc.items)
			}
		})
		b.Run(tc.name+"/After", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = hasSpeaker(tc.items)
			}
		})
	}
}

func BenchmarkAlignSpeakerTiming(b *testing.B) {
	text, words, _, _ := buildBenchWordTranscript(
		4500,
		[]string{"the", "café", "opened", "and", "people", "walked", "inside", "for", "tea"},
		25,
		[]json.RawMessage{json.RawMessage(`"SPEAKER_00"`), json.RawMessage(`"SPEAKER_01"`)},
	)
	duration := float64(len(words)*400) / 1000

	b.Run("Words4500TwoSpeakers/Before", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			spans := legacyAlignSpeakerTiming(text, words, duration, true)
			if len(spans) == 0 {
				b.Fatal("empty")
			}
		}
	})
	b.Run("Words4500TwoSpeakers/After", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			spans := alignSpeakerTiming(text, words, duration, true)
			if len(spans) == 0 {
				b.Fatal("empty")
			}
		}
	})
}
