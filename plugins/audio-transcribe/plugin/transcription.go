package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

const (
	transcriptionAttempts = 3
	maxTranscriptionBytes = 4 << 20
)

var transcriptionClient = func() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = 16
	return &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}()

type transcription struct {
	Text     string      `json:"text"`
	Language string      `json:"language"`
	Duration *float64    `json:"duration"`
	Words    []timedText `json:"words"`
	Segments []timedText `json:"segments"`
}

type timedText struct {
	Word  string   `json:"word"`
	Text  string   `json:"text"`
	Start *float64 `json:"start"`
	End   *float64 `json:"end"`
	// The provider may omit this field or return a value we cannot use.
	Speaker json.RawMessage `json:"speaker"`
}

type normalizer struct {
	mu sync.Mutex
	// The normalizer protocol cannot convey Retry-After to the engine.
	// Keep a provider's cooldown across invocations served by this process.
	retryAfter map[string]time.Time
}

func (n *normalizer) rememberRetryAfter(endpoint string, now time.Time, delay time.Duration) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.retryAfter == nil {
		n.retryAfter = make(map[string]time.Time)
	}
	for endpoint, until := range n.retryAfter {
		if !until.After(now) {
			delete(n.retryAfter, endpoint)
		}
	}
	if until := now.Add(delay); until.After(n.retryAfter[endpoint]) {
		n.retryAfter[endpoint] = until
	}
}

func (n *normalizer) cooldown(endpoint string) time.Duration {
	n.mu.Lock()
	defer n.mu.Unlock()
	return time.Until(n.retryAfter[endpoint])
}

func (n *normalizer) Normalize(ctx context.Context, req *quivrplugin.NormalizerRequest) (*quivrplugin.NormalizerResponse, error) {
	cfg, err := decodeConfig(req.Configuration)
	if err != nil {
		return nil, err
	}
	var key string
	if cfg.APIKeyEnv != "" {
		key = os.Getenv(cfg.APIKeyEnv)
		if key == "" {
			return nil, invalidConfig("configured API key environment variable is empty")
		}
	}
	if req.Input.SizeBytes > cfg.MaxInputBytes {
		return nil, tooLarge()
	}
	f, err := os.CreateTemp("", "quivr-audio-*")
	if err != nil {
		return nil, quivrplugin.RetryableError("input_unavailable", "cannot create temporary audio file")
	}
	defer os.Remove(f.Name())
	defer f.Close()
	format, err := spoolInput(ctx, f, req.Input, cfg.MaxInputBytes)
	if err != nil {
		return nil, err
	}
	result, err := n.transcribe(ctx, cfg, req.IdempotencyKey, key, format, f, req.Input.SizeBytes)
	if err != nil {
		return nil, err
	}
	return buildResponse(req, cfg, result)
}

// multipartEnvelope keeps form fields in memory and streams just the audio
// from disk. The fixed length also works with gateways that refuse chunking.
func multipartEnvelope(cfg config, format audioFormat) (prefix, suffix []byte, contentType string, err error) {
	var buf bytes.Buffer
	buf.Grow(1024 + len(cfg.Model))
	form := multipart.NewWriter(&buf)
	fields := [][2]string{
		{"model", cfg.Model}, {"temperature", "0"}, {"response_format", "verbose_json"},
		{"timestamp_granularities[]", "word"}, {"transcript_mode", cfg.Mode},
	}
	if cfg.Language != "auto" {
		fields = append(fields, [2]string{"language", cfg.Language})
	}
	if cfg.Diarize {
		fields = append(fields, [2]string{"diarize", "true"})
	}
	for _, field := range fields {
		if err = form.WriteField(field[0], field[1]); err != nil {
			return
		}
	}
	header := textproto.MIMEHeader{}
	header.Set("Content-Type", format.mediaType)
	header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="audio%s"`, format.extension))
	if _, err = form.CreatePart(header); err != nil {
		return
	}
	fileOffset := buf.Len()
	err = form.Close()
	envelope := buf.Bytes()
	return envelope[:fileOffset:fileOffset], envelope[fileOffset:], form.FormDataContentType(), err
}

func (n *normalizer) transcribe(ctx context.Context, cfg config, idempotencyKey, key string, format audioFormat, f *os.File, size int64) (transcription, error) {
	ctx, cancel := context.WithTimeout(ctx, cfg.requestTimeout())
	defer cancel()

	prefix, suffix, contentType, err := multipartEnvelope(cfg, format)
	if err != nil {
		return transcription{}, quivrplugin.RetryableError("transcription_unavailable", "cannot prepare transcription request")
	}
	for attempt := 0; ; attempt++ {
		for delay := n.cooldown(cfg.EndpointURL); delay > 0; delay = n.cooldown(cfg.EndpointURL) {
			if !waitForRetry(ctx, delay) {
				return transcription{}, quivrplugin.RetryableError("transcription_unavailable", "transcription endpoint requested a longer retry delay")
			}
		}
		// Each attempt starts at offset zero. Expose Read alone so net/http
		// uses its own copy buffer instead of MultiReader.WriteTo's buffer.
		body := struct{ io.Reader }{
			io.MultiReader(bytes.NewReader(prefix), io.NewSectionReader(f, 0, size), bytes.NewReader(suffix)),
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.EndpointURL, body)
		if err != nil {
			return transcription{}, invalidConfig("cannot build transcription request")
		}
		req.ContentLength = int64(len(prefix)+len(suffix)) + size
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Idempotency-Key", idempotencyKey)
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		resp, err := transcriptionClient.Do(req)
		if err != nil {
			return transcription{}, quivrplugin.RetryableError("transcription_unavailable", "cannot reach transcription endpoint")
		}
		status := resp.StatusCode
		if status >= 200 && status < 300 {
			return readTranscription(resp.Body)
		}
		resp.Body.Close()
		if status != http.StatusTooManyRequests && status < 500 {
			return transcription{}, quivrplugin.TerminalError("transcription_rejected", fmt.Sprintf("transcription endpoint returned HTTP %d", status))
		}
		failure := quivrplugin.RetryableError("transcription_unavailable", fmt.Sprintf("transcription endpoint returned HTTP %d", status))
		now := time.Now()
		delay, explicit := retryDelay(resp.Header.Get("Retry-After"), now, attempt)
		if explicit && delay > 0 {
			n.rememberRetryAfter(cfg.EndpointURL, now, delay)
		}
		if attempt+1 == transcriptionAttempts || !waitForRetry(ctx, delay) {
			return transcription{}, failure
		}
	}
}

func waitForRetry(ctx context.Context, delay time.Duration) bool {
	if deadline, ok := ctx.Deadline(); ok && delay >= time.Until(deadline) {
		return false
	}
	if delay <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func retryDelay(value string, now time.Time, attempt int) (time.Duration, bool) {
	if seconds, err := strconv.ParseUint(value, 10, 64); err == nil {
		return time.Duration(min(seconds, math.MaxInt64/uint64(time.Second))) * time.Second, true
	}
	if date, err := http.ParseTime(value); err == nil {
		return max(0, date.Sub(now)), true
	}
	return (200 * time.Millisecond) << attempt, false
}

func readTranscription(body io.ReadCloser) (transcription, error) {
	defer body.Close()
	raw, err := io.ReadAll(io.LimitReader(body, maxTranscriptionBytes+1))
	if err != nil {
		return transcription{}, quivrplugin.RetryableError("transcription_unavailable", "cannot read transcription response")
	}
	var result transcription
	if len(raw) > maxTranscriptionBytes || json.Unmarshal(raw, &result) != nil || result.Duration == nil || *result.Duration < 0 {
		return transcription{}, quivrplugin.TerminalError("invalid_transcription", "expected bounded verbose JSON with a nonnegative duration")
	}
	return result, nil
}
