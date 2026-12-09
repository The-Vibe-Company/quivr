package plugin

import (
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
	"strings"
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
		cfg.Model != "cohere-transcribe-2.0" || cfg.Language != "auto" || cfg.Mode != "clean" ||
		cfg.MaxInputBytes != 104857600 || cfg.MaxDuration != 1800 || cfg.requestTimeout() != 90*time.Second {
		t.Fatalf("default configuration: %+v, %v", cfg, err)
	}
	for _, raw := range []string{
		`{}`, `{"endpoint_url":"http://example.test/"}`,
		`{"endpoint_url":"https://user:password@example.test"}`,
		`{"endpoint_url":"https://example.test","api_key":"secret"}`,
		`{"endpoint_url":"https://example.test","request_timeout_ms":110000}`,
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
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if _, err := io.Copy(io.Discard, r.Body); err != nil {
					t.Error(err)
				}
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
	if len(segments) != 3 || segments[0] != (timestampSegment{"body-1", 4, 8, 100, 500, "café"}) ||
		segments[1] != (timestampSegment{"body-1", 9, 13, 500, 500, "café"}) ||
		segments[2] != (timestampSegment{"body-1", 21, 23, 500, 2000, "he"}) {
		t.Fatalf("timestamp segments = %+v", segments)
	}

	excessive := 2.01
	_, err = buildResponse(req, cfg, transcription{Text: "A café.", Duration: &excessive})
	checkFailure(t, err, "audio_too_long", false)
}
