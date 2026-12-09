package plugin

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func checkFailure(t *testing.T, err error, code string, retryable bool) {
	t.Helper()
	var failure *quivrplugin.ContributionError
	if !errors.As(err, &failure) || failure.Code != code || failure.Retryable != retryable {
		t.Fatalf("got %v, want %s (retryable: %v)", err, code, retryable)
	}
}

func TestConfiguration(t *testing.T) {
	cfg, err := decodeConfig(json.RawMessage(`{"endpoint_url":"https://example.test/proxy/v1/"}`))
	if err != nil || cfg.EndpointURL != "https://example.test/proxy/v1/audio/transcriptions" ||
		cfg.Model != "CohereLabs/cohere-transcribe-2.0-vllm" || cfg.Language != "auto" || cfg.Mode != "clean" ||
		cfg.Diarize || cfg.MaxInputBytes != 104857600 || cfg.MaxDuration != 1800 || cfg.requestTimeout() != 90*time.Second {
		t.Fatalf("default configuration: %+v, %v", cfg, err)
	}
	for _, raw := range []string{
		`{}`, `{"endpoint_url":"http://example.test/"}`,
		`{"endpoint_url":"https://user:password@example.test"}`,
		`{"endpoint_url":"https://example.test","api_key":"secret"}`,
		`{"endpoint_url":"https://example.test","request_timeout_ms":110000}`,
		`{"endpoint_url":"https://example.test","diarize":"true"}`,
	} {
		_, err := decodeConfig(json.RawMessage(raw))
		checkFailure(t, err, "invalid_configuration", false)
	}
}

func audioRequest(t *testing.T, data []byte) *quivrplugin.NormalizerRequest {
	t.Helper()
	file := filepath.Join(t.TempDir(), "tone.wav")
	if err := os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(data)
	req := &quivrplugin.NormalizerRequest{
		IdempotencyKey: "nk_audio",
		Input:          quivrplugin.NormalizerInput{SizeBytes: int64(len(data)), SHA256: hex.EncodeToString(digest[:]), BlobID: "blob-audio", MediaType: "audio/wav"},
	}
	req.Source.RecordKey = "recordings/tone.wav"
	req.Input.Reference.Kind = "file"
	req.Input.Reference.URL = (&url.URL{Scheme: "file", Path: file}).String()
	return req
}

func wavFixture(t *testing.T) []byte {
	t.Helper()
	wav, err := os.ReadFile("../fixtures/tone.wav")
	if err != nil {
		t.Fatal(err)
	}
	return wav
}

func TestRejectsInvalidSourceBeforeTranscription(t *testing.T) {
	wav := wavFixture(t)
	for _, tc := range []struct {
		name     string
		data     []byte
		size     int64
		maxBytes int
		code     string
	}{
		{"declared too large", wav, int64(len(wav)), 32, "audio_too_large"},
		{"underreported size", wav, 12, 32, "audio_too_large"},
		{"bad magic", []byte("not a waveform"), 14, 32, "invalid_audio"},
		{"wrong declared size", wav, 12, len(wav), "input_integrity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := audioRequest(t, tc.data)
			req.Input.SizeBytes = tc.size
			req.Configuration, _ = json.Marshal(map[string]any{
				"endpoint_url": "http://127.0.0.1:1", "max_input_bytes": tc.maxBytes,
			})
			_, err := (&normalizer{}).Normalize(t.Context(), req)
			checkFailure(t, err, tc.code, false)
		})
	}
}

func TestRetriesUnavailableTranscription(t *testing.T) {
	audio := wavFixture(t)
	for _, tc := range []struct {
		name       string
		status     int
		retryAfter string
		attempts   int32
		code       string
		retryable  bool
	}{
		{"upstream outage", 503, "0", 3, "transcription_unavailable", true},
		{"upstream retry window exceeds deadline", 429, "120", 1, "transcription_unavailable", true},
		{"upstream rejected input", 422, "", 1, "transcription_rejected", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			var first struct {
				sync.Mutex
				body        []byte
				contentType string
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				if r.ContentLength != int64(len(body)) || len(r.TransferEncoding) != 0 {
					t.Errorf("multipart upload framing: Content-Length=%d, streamed %d bytes, Transfer-Encoding=%v",
						r.ContentLength, len(body), r.TransferEncoding)
				}
				contentType := r.Header.Get("Content-Type")
				first.Lock()
				if first.body == nil {
					first.body, first.contentType = body, contentType
				} else if !bytes.Equal(first.body, body) || first.contentType != contentType {
					t.Error("retry changed the multipart body or its Content-Type")
				}
				first.Unlock()
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
			}))
			defer server.Close()
			req := audioRequest(t, audio)
			req.Configuration, _ = json.Marshal(map[string]any{"endpoint_url": server.URL})
			_, err := (&normalizer{}).Normalize(t.Context(), req)
			checkFailure(t, err, tc.code, tc.retryable)
			if got := calls.Load(); got != tc.attempts {
				t.Fatalf("got %d requests, want %d", got, tc.attempts)
			}
		})
	}
}

func TestRetryAfterAppliesToAnotherInvocation(t *testing.T) {
	audio := wavFixture(t)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()

	n := &normalizer{}
	req := audioRequest(t, audio)
	req.Configuration, _ = json.Marshal(map[string]any{"endpoint_url": server.URL})
	for _, invocationID := range []string{"first", "retry"} {
		req.InvocationID = invocationID
		_, err := n.Normalize(t.Context(), req)
		checkFailure(t, err, "transcription_unavailable", true)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("provider received %d calls within its cooldown, want 1", got)
	}
}

func TestParsesRetryAfterDate(t *testing.T) {
	now := time.Date(2030, time.May, 2, 14, 0, 0, 0, time.UTC)
	if delay, explicit := retryDelay(now.Add(3*time.Second).Format(http.TimeFormat), now, 0); !explicit || delay != 3*time.Second {
		t.Fatalf("HTTP date delay = %v, want 3s", delay)
	}
}

func TestTimestampOffsetsAndOutputBudget(t *testing.T) {
	duration, start, end := 2.0, 0.1, 0.5
	// '<' occupies six bytes in Go's default JSON encoding. Exercise the
	// largest body encoding and check that the manifest remains bounded.
	text := strings.Repeat("<", 5*maxBodyRunes)
	req := audioRequest(t, wavFixture(t))
	cfg := config{Language: "auto", Model: "fixture-model", Mode: "verbatim", MaxDuration: 2}
	resp, err := buildResponse(req, cfg, transcription{
		Text: text, Language: "english", Duration: &duration,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Manifest.Parts) != 6 || resp.Language != "en" {
		t.Fatalf("part count %d, language %q", len(resp.Manifest.Parts), resp.Language)
	}
	wire, err := json.Marshal(resp)
	if err != nil || len(wire) >= 2<<20 {
		t.Fatalf("response size %d, marshal error %v", len(wire), err)
	}

	small, err := buildResponse(req, cfg, transcription{
		Text: "A 🌱 café café. hello he", Language: "english", Duration: &duration,
		Words: []timedText{
			{Word: "café", Start: &start, End: &end},
			{Word: "café", Start: &end, End: &end},
			{Word: "he", Start: &end, End: &duration},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	data := small.Extensions[transcriptNamespace].Data
	segments := data["segments"].([]timestampSegment)
	if len(segments) != 3 || segments[0] != (timestampSegment{"body-1", 4, 8, 100, 500, "café", ""}) ||
		segments[1] != (timestampSegment{"body-1", 9, 13, 500, 500, "café", ""}) ||
		segments[2] != (timestampSegment{"body-1", 21, 23, 500, 2000, "he", ""}) {
		t.Fatalf("timestamp segments = %+v", segments)
	}

	excessive := 2.01
	_, err = buildResponse(req, cfg, transcription{Text: "A café.", Duration: &excessive})
	checkFailure(t, err, "audio_too_long", false)
}

func TestDiarization(t *testing.T) {
	const legacy = `{"text":" 🌱 Café. Encore. Oui. Café. ","language":"english","duration":2,
		"words":[{"word":"Café","start":0,"end":0.5}]`
	const labeledSegments = legacy + `,"segments":[
		{"text":"🌱 Café.","start":0,"end":0.5,"speaker":"zed"},
		{"text":"Encore.","start":0.5,"end":1,"speaker":"zed"},
		{"text":"Oui.","start":1,"end":1.5,"speaker":"alpha"},
		{"text":"Café.","start":1.5,"end":2,"speaker":"zed"}]}`
	const legacyBody = "🌱 Café. Encore. Oui. Café."
	legacySegments := []timestampSegment{{PartKey: "body-1", StartRune: 2, EndRune: 6, StartMS: 0, EndMS: 500, Text: "Café"}}
	var legacyWire []byte
	for _, tc := range []struct {
		name, configField, provider, body string
		formValues                        []string
		speakers                          []string
		segments                          []timestampSegment
	}{
		{name: "omitted", provider: labeledSegments, body: legacyBody, segments: legacySegments},
		{name: "false", configField: `,"diarize":false`, provider: labeledSegments, body: legacyBody, segments: legacySegments},
		{
			name: "segments", configField: `,"diarize":true`, provider: labeledSegments, formValues: []string{"true"},
			body:     "Speaker 1: 🌱 Café. Encore.\n\nSpeaker 2: Oui.\n\nSpeaker 1: Café.",
			speakers: []string{"zed", "alpha"},
			segments: []timestampSegment{
				{"body-1", 11, 18, 0, 500, "🌱 Café.", "zed"},
				{"body-1", 19, 26, 500, 1000, "Encore.", "zed"},
				{"body-1", 39, 43, 1000, 1500, "Oui.", "alpha"},
				{"body-1", 56, 61, 1500, 2000, "Café.", "zed"},
			},
		},
		{
			name: "words", configField: `,"diarize":true`, formValues: []string{"true"},
			provider: `{"text":"Café ici. Oui là.","language":"english","duration":2,
				"segments":[{"text":"Café ici. Oui là.","start":0,"end":2}],
				"words":[{"word":"Café","start":0,"end":0.5,"speaker":"b"},
				         {"word":"ici","start":0.5,"end":1,"speaker":"b"},
				         {"word":"Oui","start":1,"end":1.5,"speaker":"a"},
				         {"word":"là","start":1.5,"end":2,"speaker":"a"}]}`,
			body: "Speaker 1: Café ici.\n\nSpeaker 2: Oui là.", speakers: []string{"b", "a"},
			segments: []timestampSegment{
				{"body-1", 11, 19, 0, 1000, "Café ici", "b"},
				{"body-1", 33, 39, 1000, 2000, "Oui là", "a"},
			},
		},
		{
			name: "segments with word fallback", configField: `,"diarize":true`, formValues: []string{"true"},
			provider: `{"text":"Café. Ici.","language":"english","duration":2,
				"segments":[{"text":"Café.","start":0,"end":1,"speaker":"b"},
				            {"text":"Ici.","start":1,"end":2}],
				"words":[{"word":"Café","start":0,"end":1,"speaker":"ignored"},
				         {"word":"Ici","start":1,"end":2,"speaker":"a"}]}`,
			body: "Speaker 1: Café.\n\nSpeaker 2: Ici.", speakers: []string{"b", "a"},
			segments: []timestampSegment{
				{"body-1", 11, 16, 0, 1000, "Café.", "b"},
				{"body-1", 29, 32, 1000, 2000, "Ici", "a"},
			},
		},
		{
			name: "provider omits speakers", configField: `,"diarize":true`, formValues: []string{"true"},
			provider: legacy + "}", body: legacyBody, segments: legacySegments,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || r.URL.Path != transcriptionPath {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				if err := r.ParseMultipartForm(1 << 20); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				defer r.MultipartForm.RemoveAll()
				if got := r.MultipartForm.Value["diarize"]; !reflect.DeepEqual(got, tc.formValues) {
					t.Errorf("diarize form values = %q, want %q", got, tc.formValues)
				}
				_, _ = io.WriteString(w, tc.provider)
			}))
			defer server.Close()

			req := audioRequest(t, wavFixture(t))
			req.Configuration = json.RawMessage(`{"endpoint_url":"` + server.URL + `"` + tc.configField + "}")
			resp, err := (&normalizer{}).Normalize(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			if got := resp.Manifest.Parts[2].Content.Text; got != tc.body {
				t.Errorf("body = %q, want %q", got, tc.body)
			}
			data := resp.Extensions[transcriptNamespace].Data
			speakers, hasSpeakers := data["speakers"]
			if hasSpeakers != (tc.speakers != nil) || hasSpeakers && !reflect.DeepEqual(speakers, tc.speakers) {
				t.Errorf("speakers = %v (present: %v), want %v", speakers, hasSpeakers, tc.speakers)
			}
			if got := data["segments"]; !reflect.DeepEqual(got, tc.segments) {
				t.Errorf("segments = %+v, want %+v", got, tc.segments)
			}
			if tc.speakers == nil {
				wire, err := json.Marshal(resp)
				if err != nil {
					t.Fatal(err)
				}
				if tc.name == "omitted" {
					legacyWire = wire
				} else if !bytes.Equal(wire, legacyWire) {
					t.Errorf("response differs from omitted-key response:\n got %s\nwant %s", wire, legacyWire)
				}
			}
		})
	}
}

func TestDiarizationOffsetsAfterPartSplit(t *testing.T) {
	longTurn := strings.Repeat("🌱", maxBodyRunes-19)
	start, middle, end := 0.0, 1.0, 2.0
	req := audioRequest(t, wavFixture(t))
	cfg := config{Language: "auto", Model: "fixture-model", Mode: "clean", MaxDuration: 2, Diarize: true}
	resp, err := buildResponse(req, cfg, transcription{
		Text: longTurn + " Café.", Language: "english", Duration: &end,
		Segments: []timedText{
			{Text: longTurn, Start: &start, End: &middle, Speaker: json.RawMessage(`"a"`)},
			{Text: "Café.", Start: &middle, End: &end, Speaker: json.RawMessage(`"b"`)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	parts := resp.Manifest.Parts
	if len(parts) != 4 || parts[2].Content.Text != "Speaker 1: "+longTurn || parts[3].Content.Text != "Speaker 2: Café." {
		t.Fatalf("expected two intact turns in separate body Parts (got %d Parts)", len(parts))
	}
	data := resp.Extensions[transcriptNamespace].Data
	want := []timestampSegment{{"body-2", 11, 16, 1000, 2000, "Café.", "b"}}
	if got := data["segments"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("segments = %+v, want %+v", got, want)
	}
}

func TestCoherePhrasesCoverThirtyMinutes(t *testing.T) {
	for _, tc := range []struct {
		name          string
		vocabulary    []string
		sentenceWords int
		maxPhraseMS   int
	}{
		{"regular phrases", []string{"the", "café", "opened", "and", "people", "walked", "inside", "for", "tea"}, 25, 15_000},
		{"compact phrases under budget pressure", []string{"café", "gathered", "inside", "around", "tables", "serving", "coffee", "during", "winter"}, 20, 30_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const wordCount = 4500
			providerWords := make([]timedText, 0, wordCount)
			var transcript strings.Builder
			for i := range wordCount {
				if i > 0 {
					transcript.WriteByte(' ')
				}
				word := tc.vocabulary[i%len(tc.vocabulary)]
				transcript.WriteString(word)
				if (i+1)%tc.sentenceWords == 0 {
					transcript.WriteByte('.')
				}
				start, end := float64(i*400)/1000, float64((i+1)*400)/1000
				providerWords = append(providerWords, timedText{Word: word, Start: &start, End: &end})
			}
			const bodyKey = "body-1"
			duration := 1800.0
			req := audioRequest(t, wavFixture(t))
			cfg := config{Language: "en", Model: "CohereLabs/cohere-transcribe-2.0-vllm", Mode: "clean", MaxDuration: 1800}
			resp, err := buildResponse(req, cfg, transcription{Text: transcript.String(), Duration: &duration, Words: providerWords})
			if err != nil {
				t.Fatal(err)
			}
			body := resp.Manifest.Parts[2].Content.Text
			data := resp.Extensions[transcriptNamespace].Data
			segments := data["segments"].([]timestampSegment)
			wire, err := json.Marshal(segments)
			if err != nil || len(wire) > 48<<10 || len(segments) > 512 {
				t.Fatalf("timestamp output has %d segments, %d bytes, marshal error %v", len(segments), len(wire), err)
			}

			bodyRunes := []rune(body)
			wordIndex, previousEnd, longestMS := 0, 0, 0
			for i, segment := range segments {
				if segment.PartKey != bodyKey || segment.StartRune < previousEnd ||
					segment.StartRune >= segment.EndRune || segment.EndRune > len(bodyRunes) {
					t.Fatalf("segment %d has invalid offsets: %+v", i, segment)
				}
				if gap := strings.Trim(string(bodyRunes[previousEnd:segment.StartRune]), " ."); gap != "" {
					t.Fatalf("segment %d skips transcript text %q", i, gap)
				}
				if slice := string(bodyRunes[segment.StartRune:segment.EndRune]); slice != segment.Text {
					t.Fatalf("segment %d text = %q, body slice = %q", i, segment.Text, slice)
				}
				count := len(strings.Fields(segment.Text))
				if segment.StartMS != wordIndex*400 || segment.EndMS != (wordIndex+count)*400 {
					t.Fatalf("segment %d timings = %d–%d ms for words %d–%d", i, segment.StartMS, segment.EndMS, wordIndex, wordIndex+count)
				}
				span := segment.EndMS - segment.StartMS
				longestMS = max(longestMS, span)
				if span > tc.maxPhraseMS || (span < 8_000 && i != len(segments)-1) {
					t.Fatalf("segment %d is outside the phrase duration target: %d ms", i, span)
				}
				wordIndex += count
				previousEnd = segment.EndRune
			}
			if tail := strings.Trim(string(bodyRunes[previousEnd:]), " ."); wordIndex != wordCount || tail != "" {
				t.Fatalf("timed %d of %d words, untimed tail: %q", wordIndex, wordCount, tail)
			}
			if tc.maxPhraseMS > 15_000 && longestMS <= tc.sentenceWords*400 {
				t.Fatalf("compact fixture did not combine across a full sentence (longest: %d ms)", longestMS)
			}
		})
	}
}

func TestClampsQuantizedFinalWord(t *testing.T) {
	duration, firstStart, firstEnd, quantizedEnd := 18.0, 0.0, 0.4, 18.08
	reversedStart, reversedEnd := 17.0, 16.0
	for _, tc := range []struct {
		name        string
		start       float64
		wantStartMS int
	}{
		{"end overshoots", 17.96, 17960},
		{"start and end overshoot", 18.04, 18000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := audioRequest(t, wavFixture(t))
			cfg := config{Language: "en", Model: "cohere-transcribe-2.0", Mode: "clean", MaxDuration: 18}
			resp, err := buildResponse(req, cfg, transcription{
				Text: "Opening. café", Duration: &duration,
				Words: []timedText{
					{Word: "Opening", Start: &firstStart, End: &firstEnd},
					{Word: "café", Start: &reversedStart, End: &reversedEnd},
					{Word: "café", Start: &tc.start, End: &quantizedEnd},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			got := resp.Extensions[transcriptNamespace].Data["segments"].([]timestampSegment)
			want := timestampSegment{"body-1", 10, 14, tc.wantStartMS, 18000, "café", ""}
			if len(got) != 2 || got[1] != want {
				t.Fatalf("segments = %+v, want final %+v", got, want)
			}
		})
	}
}

func TestCoherePhrasesUseWordTimesInsideLongSpeakerTurn(t *testing.T) {
	const wordCount = 90
	text := strings.TrimSpace(strings.Repeat("café ", wordCount))
	words := make([]timedText, 0, wordCount)
	for i := range wordCount {
		start, end := float64(i*400)/1000, float64((i+1)*400)/1000
		words = append(words, timedText{Word: "café", Start: &start, End: &end})
	}
	start, duration := 0.0, 36.0
	cfg := config{Language: "en", Model: "CohereLabs/cohere-transcribe-2.0-vllm", Mode: "clean", MaxDuration: 36, Diarize: true}
	req := audioRequest(t, wavFixture(t))
	resp, err := buildResponse(req, cfg, transcription{
		Text: text, Duration: &duration, Words: words,
		Segments: []timedText{{Text: text, Start: &start, End: &duration, Speaker: json.RawMessage(`"a"`)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	body := resp.Manifest.Parts[2].Content.Text
	data := resp.Extensions[transcriptNamespace].Data
	if body != "Speaker 1: "+text || !reflect.DeepEqual(data["speakers"], []string{"a"}) {
		t.Fatalf("wrong speaker turn or speaker IDs: %q, %v", body, data["speakers"])
	}
	got := data["segments"].([]timestampSegment)
	want := []timestampSegment{
		{"body-1", 11, 195, 0, 14800, strings.TrimSpace(strings.Repeat("café ", 37)), "a"},
		{"body-1", 196, 380, 14800, 29600, strings.TrimSpace(strings.Repeat("café ", 37)), "a"},
		{"body-1", 381, 460, 29600, 36000, strings.TrimSpace(strings.Repeat("café ", 16)), "a"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("segments = %+v, want %+v", got, want)
	}
}

func TestCoherePhrasesSplitLongTimingAndRetainUnlabeledWord(t *testing.T) {
	const wordCount = 30
	turn := strings.TrimSpace(strings.Repeat("café ", wordCount))
	words := make([]timedText, 0, wordCount+1)
	for i := range wordCount {
		start, end := float64(i*1200)/1000, float64((i+1)*1200)/1000
		words = append(words, timedText{Word: "café", Start: &start, End: &end})
	}
	start, endTurn, duration := 0.0, 36.0, 36.4
	words = append(words, timedText{Word: "ici", Start: &endTurn, End: &duration})
	cfg := config{Language: "en", Model: "CohereLabs/cohere-transcribe-2.0-vllm", Mode: "clean", MaxDuration: 37, Diarize: true}
	req := audioRequest(t, wavFixture(t))
	resp, err := buildResponse(req, cfg, transcription{
		Text: turn + " ici.", Duration: &duration, Words: words,
		Segments: []timedText{{Text: turn, Start: &start, End: &endTurn, Speaker: json.RawMessage(`"a"`)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := resp.Extensions[transcriptNamespace].Data["segments"].([]timestampSegment)
	want := []timestampSegment{
		{"body-1", 11, 70, 0, 14400, strings.TrimSpace(strings.Repeat("café ", 12)), "a"},
		{"body-1", 71, 130, 14400, 28800, strings.TrimSpace(strings.Repeat("café ", 12)), "a"},
		{"body-1", 131, 160, 28800, 36000, strings.TrimSpace(strings.Repeat("café ", 6)), "a"},
		{"body-1", 161, 164, 36000, 36400, "ici", ""},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("segments = %+v, want %+v", got, want)
	}
}
