package plugin

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

type provider struct {
	config   configuration
	spaceID  string
	key      string
	log      *slog.Logger
	gate     *providerGate
	client   *http.Client
	respBufs chan *[]byte
	local    bool
	counter  tokenCounter
}

func newProviderHTTPClient(timeout time.Duration, maxConcurrent int) *http.Client {
	return newHTTPClient(timeout, maxConcurrent, false)
}

// newLoopbackHTTPClient serves the local query encoder. Its JSON bodies are tiny
// and never leave the host, so compression only costs CPU; idle connections stay
// pooled so a burst of concurrent queries reuses them instead of reconnecting.
func newLoopbackHTTPClient(timeout time.Duration, maxConcurrent int) *http.Client {
	return newHTTPClient(timeout, maxConcurrent, true)
}

func newHTTPClient(timeout time.Duration, maxConcurrent int, loopback bool) *http.Client {
	transport := http.DefaultTransport
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		cloned := base.Clone()
		cloned.MaxIdleConns = max(128, maxConcurrent*2)
		cloned.MaxIdleConnsPerHost = max(32, maxConcurrent*2)
		cloned.IdleConnTimeout = 90 * time.Second
		cloned.WriteBufferSize = 64 << 10
		cloned.ReadBufferSize = 64 << 10
		cloned.DisableCompression = loopback
		if loopback {
			// Far above the provider gate, so it bounds stray sockets without ever queueing a query.
			cloned.MaxConnsPerHost = max(64, maxConcurrent*8)
		}
		transport = cloned
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// localQueries is process execution tuning, outside immutable pin configuration.
// Readiness binds the local runtime to the same model revision and dimensions;
// routing never changes document derivations or the declared vector space.
func (i *ingester) localQueries(ctx context.Context, endpoint string) error {
	if endpoint == "" {
		return nil
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || !net.ParseIP(u.Hostname()).IsLoopback() || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.TrimRight(u.EscapedPath(), "/") != "/v1" || i.config.Format != "openai" {
		return fmt.Errorf("QUIVR_HOSTED_QUERY_URL requires an OpenAI loopback HTTP /v1 base without credentials, query or fragment")
	}
	if !regexp.MustCompile(`^[0-9a-f]{16,32}$`).MatchString(i.config.Revision) {
		return fmt.Errorf("local query encoding requires model_revision to be a 16–32 character immutable hexadecimal source revision prefix")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	ready := *u
	ready.Path = "/health"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ready.String(), nil)
	if err != nil {
		return fmt.Errorf("invalid local encoder readiness URL")
	}
	client := &http.Client{Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("local encoder is not ready")
	}
	defer res.Body.Close()
	var metadata struct {
		Status     string `json:"status"`
		Model      string `json:"model"`
		Revision   string `json:"model_revision"`
		Source     string `json:"source_revision"`
		Dimensions int    `json:"dimensions"`
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 4097))
	if err != nil || len(data) > 4096 || res.StatusCode != 200 || json.Unmarshal(data, &metadata) != nil || metadata.Status != "ok" || metadata.Model != i.config.Model || metadata.Revision != i.config.Revision || metadata.Dimensions != i.config.Dimensions || !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(metadata.Source) || len(i.config.Revision) < 16 || !strings.HasPrefix(metadata.Source, i.config.Revision) {
		return fmt.Errorf("local encoder readiness does not match the configured model, immutable revision and dimensions")
	}
	c := i.config
	c.BaseURL, c.Auth = strings.TrimRight(endpoint, "/"), "none"
	c.RequestTimeoutMS, c.MaxRetries = 1000, 0
	// The loopback encoder answers base64 float32 when asked: a quarter of the
	// decimal JSON to format and parse. An encoder that predates it answers
	// floats, which decodeEmbedding reads all the same.
	c.EncodingFormat = "base64"
	counter := i.provider.counter
	if local, ok := counter.(*localTokenizer); ok {
		counter = local.queryCounter()
	}
	i.queries = &provider{
		config:   c,
		spaceID:  i.spaceID,
		log:      i.provider.log,
		local:    true,
		counter:  counter,
		gate:     newProviderGate(4),
		client:   newLoopbackHTTPClient(time.Duration(c.RequestTimeoutMS)*time.Millisecond, 4),
		respBufs: make(chan *[]byte, 4),
	}
	return nil
}

// priorityHeader names the scheduling lane of an OpenAI-format call: live for
// a search query and for document work of the engine's live queue, bulk for
// other document work. The engine names the same lane on segment_and_embed.
const priorityHeader = "X-Quivr-Priority"

func priorityFor(ctx context.Context, mode string) string {
	if mode == "query" {
		return laneLive
	}
	return documentLane(ctx)
}

// inputRefusal retains the failure class internally while preserving the
// public ingestion error. Authentication and endpoint failures affect the whole
// request; only input validation/size statuses can justify isolating members.
type inputRefusal struct {
	*quivrplugin.IngestError
}

func (e *inputRefusal) Unwrap() error { return e.IngestError }

// Keep fields in wire order so typed encoding retains the same JSON bytes
// as the original sorted maps.
type openaiTextBody struct {
	Dimensions     *int     `json:"dimensions,omitempty"`
	EncodingFormat string   `json:"encoding_format,omitempty"`
	Input          []string `json:"input"`
	Model          string   `json:"model"`
}

type cohereTextBody struct {
	EmbeddingTypes  []string `json:"embedding_types"`
	InputType       string   `json:"input_type"`
	Model           string   `json:"model"`
	OutputDimension *int     `json:"output_dimension,omitempty"`
	Texts           []string `json:"texts"`
}

var cohereFloatTypes = []string{"float"}

// requestWithCost sends one embedding request using a precomputed token cost
// when available, avoiding redundant tokenizer exchanges.
func (p provider) requestWithCost(ctx context.Context, inputs []string, mode string, invocations []string, admitted bool, knownCost *int) ([][]float32, error) {
	c := p.config
	if c.Auth != "none" && p.key == "" {
		if admitted {
			p.gate.release()
		}
		if mode == "document" {
			return nil, quivrplugin.RetryableIngestError("provider_credentials", "provider credentials unavailable")
		}
		return nil, quivrplugin.TerminalIngestError("provider_credentials", "EMBED_API_KEY is required")
	}
	var (
		body any
		path = "/embeddings"
	)
	if c.Format == "openai" {
		reqBody := openaiTextBody{
			EncodingFormat: c.EncodingFormat,
			Input:          inputs,
			Model:          c.Model,
		}
		if c.SendDimensions {
			dimensions := c.Dimensions
			reqBody.Dimensions = &dimensions
		}
		body = reqBody
	} else {
		path = "/embed"
		inputType := "search_document"
		if mode == "query" {
			inputType = "search_query"
		}
		reqBody := cohereTextBody{
			EmbeddingTypes: cohereFloatTypes,
			InputType:      inputType,
			Model:          c.Model,
			Texts:          inputs,
		}
		if c.SendDimensions {
			dimensions := c.Dimensions
			reqBody.OutputDimension = &dimensions
		}
		body = reqBody
	}
	estimate := 0
	if knownCost != nil {
		estimate = *knownCost
	} else {
		var err error
		estimate, err = p.inputCosts(ctx, inputs)
		if err != nil {
			if admitted {
				p.gate.release()
			}
			return nil, err
		}
	}
	return p.send(ctx, body, path, len(inputs), mode, invocations, admitted, estimate)
}

// imageInput is one image the model embeds, sent inline as base64 with an
// optional paired editorial text payload for joint image+text embeddings.
type imageInput struct {
	mediaType string
	data      []byte
	text      string
	paired    bool
}

// imageOutputWidth is two only for the pure/joint paired route. All inputs
// in a provider request share the same route.
func imageOutputWidth(images []imageInput) int {
	if len(images) > 0 && images[0].paired {
		return 2
	}
	return 1
}

// imageTokenEstimate is the usage logged for an image when the provider
// reports no token count.
const imageTokenEstimate = 256

// requestImages embeds images (at most maxImagesPerRequest) in one OpenAI
// /embeddings call with image_base64 inputs resized to image_max_edge.
// admitted means the caller already holds a gate slot.
func (p provider) requestImages(ctx context.Context, images []imageInput, mode string, invocations []string, admitted bool) ([][]float32, error) {
	c := p.config
	if c.Auth != "none" && p.key == "" {
		if admitted {
			p.gate.release()
		}
		if mode == "document" {
			return nil, quivrplugin.RetryableIngestError("provider_credentials", "provider credentials unavailable")
		}
		return nil, quivrplugin.TerminalIngestError("provider_credentials", "EMBED_API_KEY is required")
	}
	width := imageOutputWidth(images)
	path := "/embeddings"
	if width == 2 {
		path = "/embeddings-paired"
	}
	count := len(images) * width
	return p.send(ctx, imageRequestBody(c, images), path, count, mode, invocations, admitted, imageTokenEstimate*count)
}

// Keep fields in wire order so typed encoding retains the same JSON bytes
// as the original sorted maps.
type imageRequestItem struct {
	Data      []byte `json:"data"`
	MaxEdge   int    `json:"max_edge"`
	MediaType string `json:"media_type"`
	Text      string `json:"text,omitempty"`
	Type      string `json:"type"`
}

type imageEmbeddingBody struct {
	Dimensions     *int               `json:"dimensions,omitempty"`
	EncodingFormat string             `json:"encoding_format,omitempty"`
	Input          []imageRequestItem `json:"input"`
	Model          string             `json:"model"`
}

// imageRequestBody is the OpenAI /embeddings body for images.
func imageRequestBody(c configuration, images []imageInput) imageEmbeddingBody {
	body := imageEmbeddingBody{
		EncodingFormat: c.EncodingFormat,
		Input:          make([]imageRequestItem, len(images)),
		Model:          c.Model,
	}
	if c.SendDimensions {
		dimensions := c.Dimensions
		body.Dimensions = &dimensions
	}
	for n, image := range images {
		// encoding/json writes []byte as standard padded base64 directly
		// into the request, without an intermediate string.
		data := image.data
		if data == nil {
			data = []byte{}
		}
		body.Input[n] = imageRequestItem{
			Data:      data,
			MaxEdge:   c.ImageMaxEdge,
			MediaType: image.mediaType,
			Text:      image.text,
			Type:      "image_base64",
		}
	}
	return body
}

const (
	providerThrottledCode = "provider_throttled"
	providerTimeoutCode   = "provider_timeout"
	providerOutageCode    = "provider_outage"
)

// incompleteEmbedding keeps the provider's congestion classification when
// completed inputs can already be reused by the next attempt.
func incompleteEmbedding(e *quivrplugin.IngestError, message string) *quivrplugin.IngestError {
	switch e.Code {
	case providerThrottledCode, providerTimeoutCode, providerOutageCode:
		return e
	default:
		return quivrplugin.RetryableIngestError("embedding_incomplete", message)
	}
}

// send posts one embedding request with bounded retries and returns count
// validated vectors. admitted means the caller already holds a gate slot.
func (p provider) send(ctx context.Context, body any, path string, count int, mode string, invocations []string, admitted bool, estimate int) ([][]float32, error) {
	c := p.config
	encoded, _ := json.Marshal(body)
	client := p.client
	if client == nil {
		client = newProviderHTTPClient(time.Duration(c.RequestTimeoutMS)*time.Millisecond, c.MaxConcurrentRequests)
	}
	timing := embeddingTimingFrom(ctx)
	for attempt := 0; attempt <= c.MaxRetries; attempt++ {
		if !admitted {
			start := timing.start()
			err := p.gate.acquire(ctx, mode)
			if timing != nil {
				timing.add(embeddingSample{admission: time.Since(start)})
			}
			if err != nil {
				return nil, quivrplugin.RetryableIngestError("provider_unavailable", "provider admission cancelled")
			}
		}
		admitted = false
		req, err := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(c.BaseURL, "/")+path, bytes.NewReader(encoded))
		if err != nil {
			p.gate.release()
			if mode == "document" {
				return nil, quivrplugin.RetryableIngestError("provider_unavailable", "invalid provider URL")
			}
			return nil, quivrplugin.TerminalIngestError("invalid_configuration", "invalid provider URL")
		}
		req.Header.Set("Content-Type", "application/json")
		if c.Format == "openai" {
			// The lane travels as a header: the request body is the provider's
			// schema, and a service that schedules by size alone would treat
			// a small bulk call, such as one photo, as a live query.
			req.Header.Set(priorityHeader, priorityFor(ctx, mode))
			if c.MarkIngestionWorkload && mode == "document" {
				req.Header.Set("X-Quivr-Embedding-Workload", "ingestion")
			}
		}
		if p.local {
			remaining := time.Duration(c.RequestTimeoutMS) * time.Millisecond
			if deadline, ok := ctx.Deadline(); ok {
				remaining = min(remaining, time.Until(deadline))
			}
			req.Header.Set("X-Quivr-Timeout-Ms", strconv.FormatInt(max(1, remaining.Milliseconds()), 10))
		}
		if c.Auth == "bearer" {
			req.Header.Set("Authorization", "Bearer "+p.key)
		} else if c.Auth == "api-key" {
			req.Header.Set("api-key", p.key)
		}
		start := timing.start()
		res, err := client.Do(req)
		if err != nil {
			if timing != nil {
				timing.add(embeddingSample{httpTime: time.Since(start), batchSize: count})
			}
			timedOut := ctx.Err() == nil && isTimeoutError(err)
			if timedOut {
				p.gate.onBackoff()
			}
			p.gate.release()
			p.usage(invocations, count, mode, attempt, 0, estimate, true)
			// Bounded in-process retry on transient transport/timeout errors
			// prioritizes ingestion resilience over avoiding rare duplicate
			// billing when a timed-out request was already processed upstream.
			if attempt < c.MaxRetries && ctx.Err() == nil && isRetryableTransportError(err) {
				delay := jitteredBackoff(attempt)
				if deadline, ok := ctx.Deadline(); !ok || delay < time.Until(deadline) {
					timer := time.NewTimer(delay)
					select {
					case <-ctx.Done():
						timer.Stop()
						return nil, quivrplugin.RetryableIngestError("provider_unavailable", "provider retry cancelled")
					case <-timer.C:
						continue
					}
				}
			}
			if timedOut {
				return nil, quivrplugin.RetryableIngestError(providerTimeoutCode, "provider request timed out")
			}
			return nil, quivrplugin.RetryableIngestError("provider_unavailable", "provider request failed")
		}
		respBuf := acquireResponseBuf(p.respBufs, res.ContentLength, expectedResponseBytes(c, count))
		data, readErr := readResponseBody(res.Body, respBuf, maxResponseBodyBytes+1)
		_ = res.Body.Close()
		if timing != nil {
			timing.add(embeddingSample{httpTime: time.Since(start), batchSize: count})
		}
		delay := time.Duration(100*(1<<attempt)) * time.Millisecond
		retryDelay, hasRetryAfter := retryAfter(res.Header.Get("Retry-After"), time.Now())
		if hasRetryAfter {
			delay = retryDelay
		}
		if res.StatusCode == http.StatusTooManyRequests || res.StatusCode == http.StatusServiceUnavailable {
			p.gate.throttle(delay)
		}
		readTimedOut := res.StatusCode == http.StatusOK && ctx.Err() == nil && isTimeoutError(readErr)
		if res.StatusCode == http.StatusTooManyRequests || (res.StatusCode >= 500 && res.StatusCode <= 599) || readTimedOut {
			p.gate.onBackoff()
		}
		p.gate.release()
		if res.StatusCode == 200 && readErr == nil && len(data) <= maxResponseBodyBytes {
			vectors, tokens, known, err := decodeVectors(data, c, count)
			releaseResponseBuf(p.respBufs, respBuf)
			if err == nil {
				p.gate.onSuccess()
			}
			if !known {
				tokens = estimate
			}
			p.usage(invocations, count, mode, attempt, res.StatusCode, tokens, !known)
			return vectors, err
		}
		p.usage(invocations, count, mode, attempt, res.StatusCode, estimate, true)
		if res.StatusCode == 200 {
			releaseResponseBuf(p.respBufs, respBuf)
			if readErr != nil && attempt < c.MaxRetries && ctx.Err() == nil && isRetryableTransportError(readErr) {
				retryDelay := jitteredBackoff(attempt)
				if deadline, ok := ctx.Deadline(); !ok || retryDelay < time.Until(deadline) {
					timer := time.NewTimer(retryDelay)
					select {
					case <-ctx.Done():
						timer.Stop()
						return nil, quivrplugin.RetryableIngestError("provider_unavailable", "provider retry cancelled")
					case <-timer.C:
						continue
					}
				}
			}
			if readTimedOut {
				return nil, quivrplugin.RetryableIngestError(providerTimeoutCode, "provider response timed out")
			}
			return nil, quivrplugin.RetryableIngestError("invalid_provider_response", "provider response is unreadable or too large")
		}
		retry := res.StatusCode == 429 || (res.StatusCode >= 500 && res.StatusCode <= 599)
		if !retry {
			refusal := quivrplugin.TerminalIngestError("inference_refused", "provider refused the request (HTTP "+strconv.Itoa(res.StatusCode)+")")
			inputRefused := mode == "document" && isInputRefusal(res.StatusCode, data)
			releaseResponseBuf(p.respBufs, respBuf)
			if inputRefused {
				return nil, &inputRefusal{refusal}
			}
			if mode == "document" {
				return nil, quivrplugin.RetryableIngestError("provider_unavailable", "shared provider request failed (HTTP "+strconv.Itoa(res.StatusCode)+")")
			}
			return nil, refusal
		}
		releaseResponseBuf(p.respBufs, respBuf)
		// Never retry earlier than Retry-After. An excessive wait returns control
		// to the engine rather than holding its invocation indefinitely.
		deadline, limited := ctx.Deadline()
		if attempt == c.MaxRetries || limited && delay >= time.Until(deadline) {
			if res.StatusCode == http.StatusTooManyRequests || res.StatusCode == http.StatusServiceUnavailable && hasRetryAfter {
				return nil, quivrplugin.RetryableIngestError(providerThrottledCode, "provider throttling exhausted bounded retries")
			}
			return nil, quivrplugin.RetryableIngestError(providerOutageCode, "provider exhausted bounded retries")
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, quivrplugin.RetryableIngestError("provider_unavailable", "provider retry cancelled")
		case <-timer.C:
		}
	}
	return nil, quivrplugin.RetryableIngestError("provider_unavailable", "provider exhausted bounded retries")
}

// Unknown validation errors remain request-wide: a bad model or dimension can
// use the same status as a bad input. Inspect only structured attribution and
// never retain or expose a provider's error text.
func isInputRefusal(status int, body []byte) bool {
	if status == http.StatusRequestEntityTooLarge {
		return true
	}
	if status != http.StatusBadRequest && status != http.StatusUnprocessableEntity {
		return false
	}
	var payload struct {
		Error   json.RawMessage `json:"error"`
		Detail  json.RawMessage `json:"detail"`
		Message string          `json:"message"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return false
	}
	var attribution struct {
		Param   string `json:"param"`
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if len(payload.Error) > 0 && json.Unmarshal(payload.Error, &attribution) != nil {
		if json.Unmarshal(payload.Error, &attribution.Message) != nil {
			return false
		}
	}
	param := attribution.Param
	if param != "" {
		return param == "input" || param == "texts" || strings.HasPrefix(param, "input[") || strings.HasPrefix(param, "texts[") || strings.HasPrefix(param, "input.") || strings.HasPrefix(param, "texts.")
	}
	switch attribution.Code {
	case "invalid_input", "invalid_text", "input_too_long", "text_too_long", "context_length_exceeded", "input_validation_error":
		return true
	}
	// Some compatible providers attribute length errors only in a message.
	// Inspect safe categories locally; never log or retain the provider body.
	message := strings.ToLower(attribution.Message + " " + providerDetailMessage(payload.Detail) + " " + payload.Message)
	for _, category := range []string{"maximum context length", "input is too long", "input too long", "too many tokens", "exceeds the token limit", "input length exceeds"} {
		if strings.Contains(message, category) {
			return true
		}
	}
	return false
}

// Compatible providers use either a string or validation-message objects.
// Read message fields only; source input echoed in other fields is irrelevant.
func providerDetailMessage(raw json.RawMessage) string {
	var message string
	if json.Unmarshal(raw, &message) == nil {
		return message
	}
	type detail struct {
		Message string `json:"message"`
		Msg     string `json:"msg"`
	}
	var object detail
	if json.Unmarshal(raw, &object) == nil {
		return object.Message + " " + object.Msg
	}
	var list []detail
	if json.Unmarshal(raw, &list) == nil {
		var messages []string
		for _, entry := range list {
			messages = append(messages, entry.Message, entry.Msg)
		}
		return strings.Join(messages, " ")
	}
	return ""
}

func (p provider) usage(invocations []string, items int, mode string, attempt, status, tokens int, estimated bool) {
	if p.log == nil || !p.log.Enabled(context.Background(), slog.LevelInfo) {
		return
	}
	space := p.spaceID
	if space == "" {
		space = p.config.spaceID()
	}
	var attrs [10]slog.Attr
	n := 0
	attrs[n] = slog.String("event", "hosted_embedding_usage")
	n++
	attrs[n] = slog.String("space", space)
	n++
	attrs[n] = slog.String("mode", mode)
	n++
	attrs[n] = slog.Int("attempt", attempt+1)
	n++
	attrs[n] = slog.Int("status", status)
	n++
	attrs[n] = slog.Int("input_tokens", tokens)
	n++
	attrs[n] = slog.Int("input_count", items)
	n++
	attrs[n] = slog.Bool("estimated", estimated)
	n++
	if p.local {
		attrs[n] = slog.String("backend", "local_cpu")
		n++
	}
	if len(invocations) == 1 {
		attrs[n] = slog.String("invocation_id", invocations[0])
	} else {
		attrs[n] = slog.Any("invocation_ids", invocations)
	}
	n++
	p.log.LogAttrs(context.Background(), slog.LevelInfo, "embedding_usage", attrs[:n]...)
}
func retryAfter(value string, now time.Time) (time.Duration, bool) {
	if seconds, err := strconv.ParseUint(strings.TrimSpace(value), 10, 32); err == nil {
		return time.Duration(seconds) * time.Second, true
	}
	if date, err := http.ParseTime(value); err == nil {
		return max(time.Duration(0), date.Sub(now)), true
	}
	return 0, false
}
func decodeVectors(raw []byte, c configuration, count int) ([][]float32, int, bool, error) {
	var response struct {
		Data []struct {
			Index     *int            `json:"index"`
			Embedding json.RawMessage `json:"embedding"`
		} `json:"data"`
		Embeddings struct {
			Float [][]float32 `json:"float"`
		} `json:"embeddings"`
		Usage struct {
			PromptTokens *int `json:"prompt_tokens"`
		} `json:"usage"`
		Meta struct {
			Billed struct {
				InputTokens *int `json:"input_tokens"`
			} `json:"billed_units"`
		} `json:"meta"`
	}
	bad := quivrplugin.RetryableIngestError("invalid_provider_response", "provider returned invalid embedding vectors")
	if json.Unmarshal(raw, &response) != nil {
		return nil, 0, false, bad
	}
	tokens := response.Usage.PromptTokens
	vectors := make([][]float32, count)
	if c.Format == "cohere" {
		vectors = response.Embeddings.Float
		tokens = response.Meta.Billed.InputTokens
	} else {
		if len(response.Data) != count {
			return nil, 0, false, bad
		}
		var slab []float32
		if count > 0 && c.Dimensions > 0 {
			slab = make([]float32, count*c.Dimensions)
		}
		for _, item := range response.Data {
			if item.Index == nil || *item.Index < 0 || *item.Index >= count || vectors[*item.Index] != nil {
				return nil, 0, false, bad
			}
			idx := *item.Index
			dst := slab[idx*c.Dimensions : (idx+1)*c.Dimensions : (idx+1)*c.Dimensions]
			if !decodeEmbeddingInto(item.Embedding, dst) {
				return nil, 0, false, bad
			}
			vectors[idx] = dst
		}
	}
	known := tokens != nil && *tokens >= 0
	n := 0
	if known {
		n = *tokens
	}
	if len(vectors) != count {
		return nil, n, known, bad
	}
	for _, v := range vectors {
		if len(v) != c.Dimensions {
			return nil, n, known, bad
		}
		zero := true
		for _, f := range v {
			if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
				return nil, n, known, bad
			}
			zero = zero && f == 0
		}
		if zero && c.Metric == "cosine" {
			return nil, n, known, bad
		}
	}
	return vectors, n, known, nil
}

// decodeEmbeddingInto reads one OpenAI embedding (JSON number array or base64
// little-endian float32 string) directly into dst. Either form is accepted
// whatever was requested, since compatible servers differ.
func decodeEmbeddingInto(raw json.RawMessage, dst []float32) bool {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '"' {
		v := dst[:0:len(dst)]
		return json.Unmarshal(raw, &v) == nil && v != nil && len(v) == len(dst)
	}
	// Base64 never needs JSON escapes, so an unescaped string is decoded in
	// place; only a string with escapes (such as "\/") is unquoted first.
	text := raw[1:]
	if len(text) == 0 || text[len(text)-1] != '"' || bytes.IndexByte(text[:len(text)-1], '\\') >= 0 {
		var unquoted string
		if json.Unmarshal(raw, &unquoted) != nil {
			return false
		}
		text = []byte(unquoted + `"`)
	}
	text = text[:len(text)-1]
	if len(text) != base64.StdEncoding.EncodedLen(4*len(dst)) {
		return false
	}
	// Decode aligned chunks through a fixed buffer straight into dst.
	var chunk [3 * 256]byte
	at := 0
	for len(text) > 0 {
		n := min(len(text), 4*256)
		got, err := base64.StdEncoding.Decode(chunk[:], text[:n])
		// A full chunk is 768 bytes, whole floats; padding anywhere but the
		// end leaves a partial float or too few of them.
		if err != nil || got%4 != 0 || at+got/4 > len(dst) {
			return false
		}
		for k := 0; k+4 <= got; k += 4 {
			dst[at] = math.Float32frombits(binary.LittleEndian.Uint32(chunk[k:]))
			at++
		}
		text = text[n:]
	}
	return at == len(dst)
}

// decodeEmbedding reads one OpenAI embedding into a newly allocated slice of
// length dimensions.
func decodeEmbedding(raw json.RawMessage, dimensions int) ([]float32, bool) {
	if dimensions <= 0 {
		return nil, false
	}
	vector := make([]float32, dimensions)
	if !decodeEmbeddingInto(raw, vector) {
		return nil, false
	}
	return vector, true
}

func (p provider) inputCost(ctx context.Context, input string) (int, error) {
	if p.counter == nil {
		return len(input) + specialTokens, nil
	}
	e, err := encodeOne(ctx, p.counter, input, true)
	return e.Tokens, err
}

// queryInputCost counts tokens for a live search query using the dedicated
// query tokenizer lane whenever a local tokenizer pool is configured, so bulk
// document ingestion or rebuilds never block query encoding.
func (p provider) queryInputCost(ctx context.Context, input string) (int, error) {
	if p.counter == nil {
		return len(input) + specialTokens, nil
	}
	counter := p.counter
	if local, ok := counter.(*localTokenizer); ok {
		counter = local.queryCounter()
	}
	e, err := encodeOne(ctx, counter, input, true)
	return e.Tokens, err
}

func (p provider) inputCosts(ctx context.Context, inputs []string) (int, error) {
	if len(inputs) == 0 {
		return 0, nil
	}
	if p.counter == nil {
		total := 0
		for _, s := range inputs {
			total += len(s) + specialTokens
		}
		return total, nil
	}
	rows := make([]tokenInput, len(inputs))
	for i, s := range inputs {
		rows[i] = tokenInput{Text: s, Special: true}
	}
	encs, err := encodeBatch(ctx, p.counter, rows)
	if err != nil {
		return 0, err
	}
	total := 0
	for _, e := range encs {
		total += e.Tokens
	}
	return total, nil
}

func isTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// isRetryableTransportError reports transient HTTP client transport failures
// (timeouts, EOFs, resets, net.Error) that are safe to retry when the caller
// context has not been cancelled or expired.
func isRetryableTransportError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	// http.Client.Do wraps every transport error in *url.Error, which itself
	// implements net.Error. Unwrap it so only genuine network/transport errors
	// match net.Error.
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		err = urlErr.Err
		if errors.Is(err, context.Canceled) {
			return false
		}
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return dnsErr.IsTimeout || dnsErr.IsTemporary
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return netErr.Timeout() || netErr.Temporary()
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "connection reset") || strings.Contains(msg, "broken pipe") || strings.Contains(msg, "unexpected eof")
}

// jitteredBackoff returns an equal-jitter exponential backoff duration in
// [base/2, base] for retry attempt 0, 1, 2, ...
func jitteredBackoff(attempt int) time.Duration {
	base := time.Duration(100*(1<<attempt)) * time.Millisecond
	half := base / 2
	if half <= 0 {
		return base
	}
	return half + time.Duration(rand.Int64N(int64(half)+1))
}
