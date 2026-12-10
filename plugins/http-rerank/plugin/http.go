package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
)

const maxResponseBytes = 1 << 20

const (
	timeoutPhaseNone          = "none"
	timeoutPhaseBudget        = "budget"
	timeoutPhaseHTTPRoundTrip = "http_roundtrip"
	timeoutPhaseResponseRead  = "response_read"
)

type result struct {
	Index          int     `json:"index"`
	Score          float64 `json:"score"`
	RelevanceScore float64 `json:"relevance_score"`
}

func payloadCapacity(model, query string, docs []string) int {
	size := len(model) + len(query) + 64
	for _, doc := range docs {
		size += len(doc) + 8
	}
	return size
}

func encodePayload(payload any, capacity int) ([]byte, error) {
	var buf bytes.Buffer
	buf.Grow(capacity)
	if err := json.NewEncoder(&buf).Encode(payload); err != nil {
		return nil, err
	}
	body := buf.Bytes()
	if n := len(body); n > 0 && body[n-1] == '\n' {
		body = body[:n-1]
	}
	return body, nil
}

func (r retriever) rerank(ctx context.Context, cfg configuration, query string, docs []string) ([]float64, string, error) {
	return r.rerankTracked(ctx, cfg, query, docs, nil)
}

// rerankTracked is rerank that also publishes the request's current phase to
// stage, so a coalesced waiter whose own deadline expires can report the same
// timeout phase the shared request had reached. stage may be nil.
func (r retriever) rerankTracked(ctx context.Context, cfg configuration, query string, docs []string, stage *phaseStage) ([]float64, string, error) {
	var payload any
	switch cfg.Protocol {
	case "tei":
		payload = struct {
			Query    string   `json:"query"`
			Texts    []string `json:"texts"`
			Truncate bool     `json:"truncate"`
		}{query, docs, true}
	case "cohere":
		payload = struct {
			Model     string   `json:"model"`
			Query     string   `json:"query"`
			Documents []string `json:"documents"`
			TopN      int      `json:"top_n"`
		}{cfg.Model, query, docs, len(docs)}
	}
	body, err := encodePayload(payload, payloadCapacity(cfg.Model, query, docs))
	if err != nil {
		return nil, timeoutPhaseNone, errors.New("could not encode reranker request")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.Endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, timeoutPhaseNone, errors.New("could not construct reranker request")
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	if r.apiKey != "" {
		if request.URL.Scheme != "https" {
			return nil, timeoutPhaseNone, errors.New("reranker authentication requires HTTPS")
		}
		request.Header.Set("Authorization", "Bearer "+r.apiKey)
	}
	stage.set(timeoutPhaseHTTPRoundTrip)
	response, err := r.client.Do(request)
	if err != nil {
		phase, failure := requestFailure(ctx, timeoutPhaseHTTPRoundTrip, err)
		return nil, phase, failure
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
		return nil, timeoutPhaseNone, fmt.Errorf("reranker returned HTTP %d", response.StatusCode)
	}
	stage.set(timeoutPhaseResponseRead)
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if err != nil {
		phase, failure := requestFailure(ctx, timeoutPhaseResponseRead, err)
		return nil, phase, failure
	}
	if len(raw) > maxResponseBytes {
		return nil, timeoutPhaseNone, errors.New("reranker response exceeds the size limit")
	}
	scores, err := decodeScores(raw, cfg.Protocol, len(docs))
	return scores, timeoutPhaseNone, err
}

// Use fixed messages because transport errors can contain the configured URL
// or request headers, and upstream responses can reflect arbitrary input.
func requestFailure(ctx context.Context, phase string, err error) (string, error) {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return phase, fmt.Errorf("reranker request timed out (%s)", phase)
	}
	if errors.Is(err, context.Canceled) {
		return timeoutPhaseNone, errors.New("reranker request was canceled")
	}
	return timeoutPhaseNone, errors.New("reranker request failed")
}

func decodeScores(raw []byte, protocol string, count int) ([]float64, error) {
	results := make([]result, count)
	for i := range results {
		results[i] = result{Index: -1, Score: math.NaN(), RelevanceScore: math.NaN()}
	}
	var err error
	if protocol == "tei" {
		err = json.Unmarshal(raw, &results)
	} else {
		response := struct {
			Results []result `json:"results"`
		}{Results: results}
		err = json.Unmarshal(raw, &response)
		results = response.Results
	}
	invalid := errors.New("reranker response must contain one valid score per document")
	if err != nil || len(results) != count {
		return nil, invalid
	}

	scores := make([]float64, count)
	var seenSmall [64]bool
	seen := seenSmall[:]
	if count > len(seen) {
		seen = make([]bool, count)
	}
	for _, entry := range results {
		score := entry.Score
		if protocol == "cohere" {
			score = entry.RelevanceScore
		}
		if entry.Index < 0 || entry.Index >= count || seen[entry.Index] ||
			math.IsNaN(score) || math.IsInf(score, 0) {
			return nil, invalid
		}
		scores[entry.Index] = score
		seen[entry.Index] = true
	}
	return scores, nil
}
