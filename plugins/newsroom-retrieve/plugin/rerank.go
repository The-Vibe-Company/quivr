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
	"slices"
	"sync"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

const (
	maxRerankResponseBytes = 1 << 20
	// rerankSafetyMargin reserves headroom before an absolute context deadline
	// expires so fallback_on_error: true can serialize and return Stage-1 ranked
	// results cleanly instead of hitting the engine's hard HTTP 503 bound.
	rerankSafetyMargin = 300 * time.Millisecond
	// budgetTransportMargin adds extra conservative slack to relative
	// req.Budget.RemainingTimeMS snapshots, which the engine captures before
	// inbound HTTP transport and JSON request decoding (prior to started).
	budgetTransportMargin  = 200 * time.Millisecond
	rerankBudgetMargin     = rerankSafetyMargin + budgetTransportMargin
	defaultRerankTimeoutMS = 12000
)

var errRerankTimeout = errors.New("reranker request timed out")

// computeRerankDeadline bounds the reranker HTTP call to the earliest of:
//   - now + timeoutMS
//   - started + budget.RemainingTimeMS - (rerankSafetyMargin + budgetTransportMargin)
//   - ctx.Deadline() - rerankSafetyMargin
//
// Subtracting both inbound transport/decode slack and outbound serialization
// headroom from relative budget snapshots ensures fallback serialization fits
// before engine cancellation even when inbound HTTP latency is non-trivial.
// Returns (_, false) when no positive rerank window remains.
func computeRerankDeadline(
	ctx context.Context,
	budget *quivrplugin.SearchBudget,
	timeoutMS int,
	started, now time.Time,
) (time.Time, bool) {
	if timeoutMS <= 0 {
		timeoutMS = defaultRerankTimeoutMS
	}
	deadline := now.Add(time.Duration(timeoutMS) * time.Millisecond)
	if budget != nil {
		budgetDeadline := started.Add(time.Duration(budget.RemainingTimeMS)*time.Millisecond - rerankBudgetMargin)
		if budgetDeadline.Before(deadline) {
			deadline = budgetDeadline
		}
	}
	if parentDeadline, ok := ctx.Deadline(); ok {
		ctxDeadline := parentDeadline.Add(-rerankSafetyMargin)
		if ctxDeadline.Before(deadline) {
			deadline = ctxDeadline
		}
	}
	if !deadline.After(now) {
		return deadline, false
	}
	return deadline, true
}

type rerankResult struct {
	Index          *int     `json:"index"`
	Score          *float64 `json:"score"`
	RelevanceScore *float64 `json:"relevance_score"`
	RawScore       *float64 `json:"raw_score"`
}

// rerankScores carries calibrated probabilities (or raw scores) plus, when the
// endpoint exposes them, unsaturated raw relevance margins (e.g. logit(yes)-logit(no)).
type rerankScores struct {
	Prob []float64
	Raw  []float64 // may be nil; NaN marks a missing margin in a populated slice
}

func (s rerankScores) rawAt(i int) float64 {
	if s.Raw == nil {
		return math.NaN()
	}
	return s.Raw[i]
}

// logitSpace returns per-document unsaturated relevance margins: the endpoint's
// explicit raw_score when present, else log(p/(1-p)) with p clamped away from 0
// and 1. Endpoints returning raw logits directly in score (without raw_score)
// should set rerank_score_space: "prob" so values pass through untransformed.
func (s rerankScores) logitSpace() []float64 {
	// Use one scale across the entire batch, including partial cache hits.
	if s.Raw != nil && !slices.ContainsFunc(s.Raw, math.IsNaN) {
		return slices.Clone(s.Raw)
	}
	out := make([]float64, len(s.Prob))
	const eps = 1e-7
	for i, p := range s.Prob {
		p = math.Min(math.Max(p, eps), 1-eps)
		out[i] = math.Log(p / (1 - p))
	}
	return out
}

func newRerankHTTPClient() *http.Client {
	rt := http.DefaultTransport
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		cloned := base.Clone()
		cloned.ForceAttemptHTTP2 = true
		cloned.MaxIdleConns = 64
		cloned.MaxIdleConnsPerHost = 32
		rt = cloned
	}
	return &http.Client{
		Transport: rt,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// callRerankerSharded splits docs into n interleaved shards scored by
// concurrent requests (so a multi-container endpoint scores them on separate
// GPUs) and merges the results back into document order. Any shard failure
// cancels sibling shards and returns the root error that triggered cancellation.
func (r retriever) callRerankerSharded(ctx context.Context, cfg configuration, query string, docs []string, n int) (rerankScores, error) {
	if len(docs) == 0 {
		return rerankScores{}, nil
	}
	if n <= 1 || len(docs) < 2*n {
		return r.callRerankerScores(ctx, cfg, query, docs)
	}
	shardCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make([]rerankScores, n)
	var firstErr error
	var errOnce sync.Once
	var wg sync.WaitGroup
	for s := range n {
		wg.Add(1)
		go func(s int) {
			defer wg.Done()
			part := make([]string, 1+(len(docs)-1-s)/n)
			for j := range part {
				part[j] = docs[s+j*n]
			}
			res, err := r.callRerankerScores(shardCtx, cfg, query, part)
			if err != nil {
				errOnce.Do(func() { firstErr = err })
				cancel()
				return
			}
			results[s] = res
		}(s)
	}
	wg.Wait()
	if firstErr != nil {
		return rerankScores{}, firstErr
	}
	hasRaw := false
	for s := range n {
		if results[s].Raw != nil {
			hasRaw = true
			break
		}
	}
	out := rerankScores{Prob: make([]float64, len(docs))}
	if hasRaw {
		out.Raw = make([]float64, len(docs))
	}
	for s := range n {
		for j := range results[s].Prob {
			idx := s + j*n
			out.Prob[idx] = results[s].Prob[j]
			if hasRaw {
				out.Raw[idx] = results[s].rawAt(j)
			}
		}
	}
	return out, nil
}

// shardedRequests is the number of HTTP requests callRerankerSharded issues
// for n documents.
func shardedRequests(parallel, n int) int {
	if n == 0 {
		return 0
	}
	if parallel > 1 && n >= 2*parallel {
		return parallel
	}
	return 1
}

var rerankResponseBuffers = sync.Pool{New: func() any { return new(bytes.Buffer) }}

// rerankRequestBody streams a request payload that the caller owns. The bytes
// are never returned to a pool: net/http may read the body asynchronously and
// replay it, so a pooled buffer could be reused before the transport is done.
// Implementing io.ReadCloser also avoids net/http wrapping the reader.
type rerankRequestBody struct {
	remaining []byte
}

func newRerankRequestBody(body []byte) *rerankRequestBody {
	return &rerankRequestBody{remaining: body}
}

func (b *rerankRequestBody) Read(p []byte) (int, error) {
	if len(b.remaining) == 0 {
		return 0, io.EOF
	}
	n := copy(p, b.remaining)
	b.remaining = b.remaining[n:]
	return n, nil
}

func (b *rerankRequestBody) Close() error { return nil }

func (r retriever) callRerankerScores(ctx context.Context, cfg configuration, query string, docs []string) (rerankScores, error) {
	body := marshalRerankRequest(cfg, query, docs)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.RerankEndpoint, newRerankRequestBody(body))
	if err != nil {
		return rerankScores{}, errors.New("could not construct reranker request")
	}
	// An owned body is not one of net/http's zero-copy types, so set the exact
	// length and a replay callback explicitly. A known length keeps the
	// keep-alive connection out of chunked transfer mode.
	req.ContentLength = int64(len(body))
	req.GetBody = func() (io.ReadCloser, error) { return newRerankRequestBody(body), nil }
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if r.apiKey != "" {
		if req.URL.Scheme != "https" {
			return rerankScores{}, errors.New("reranker authentication requires HTTPS")
		}
		req.Header.Set("Authorization", "Bearer "+r.apiKey)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return rerankScores{}, errRerankTimeout
		}
		return rerankScores{}, errors.New("reranker request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return rerankScores{}, fmt.Errorf("reranker returned HTTP %d", resp.StatusCode)
	}
	// The response buffer is local to this call and decoding retains no
	// references to its bytes. Keep oversized responses out of the pool.
	response := rerankResponseBuffers.Get().(*bytes.Buffer)
	defer func() {
		if response.Cap() <= 64<<10 {
			response.Reset()
			rerankResponseBuffers.Put(response)
		}
	}()
	// Reserve room for the usual index, probability and raw margin per hit.
	// The limit still applies to unusually large responses.
	const responseBytesPerDoc = 96
	response.Grow(min(len(docs), maxRerankResponseBytes/responseBytesPerDoc) * responseBytesPerDoc)
	if _, err := response.ReadFrom(io.LimitReader(resp.Body, maxRerankResponseBytes+1)); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return rerankScores{}, errRerankTimeout
		}
		return rerankScores{}, errors.New("reranker read failed")
	}
	if response.Len() > maxRerankResponseBytes {
		return rerankScores{}, errors.New("reranker response exceeds size limit")
	}
	return decodeRerankScoresFull(response.Bytes(), cfg.RerankProtocol, len(docs))
}

func decodeRerankScoresFull(raw []byte, protocol string, count int) (rerankScores, error) {
	var results []rerankResult
	var err error
	if protocol == "cohere" {
		var envelope struct {
			Results []rerankResult `json:"results"`
		}
		err = json.Unmarshal(raw, &envelope)
		results = envelope.Results
	} else {
		err = json.Unmarshal(raw, &results)
	}
	invalid := errors.New("reranker response must contain one valid score per document")
	if err != nil || len(results) != count {
		return rerankScores{}, invalid
	}
	scores := make([]float64, count)
	rawScores := make([]float64, count)
	hasRaw := false
	seen := make([]bool, count)
	for _, entry := range results {
		score := entry.Score
		if protocol == "cohere" {
			score = entry.RelevanceScore
		}
		if entry.Index == nil || *entry.Index < 0 || *entry.Index >= count ||
			seen[*entry.Index] || score == nil || math.IsNaN(*score) || math.IsInf(*score, 0) {
			return rerankScores{}, invalid
		}
		scores[*entry.Index] = *score
		seen[*entry.Index] = true
		if entry.RawScore != nil && !math.IsNaN(*entry.RawScore) && !math.IsInf(*entry.RawScore, 0) {
			rawScores[*entry.Index] = *entry.RawScore
			hasRaw = true
		} else {
			rawScores[*entry.Index] = math.NaN()
		}
	}
	out := rerankScores{Prob: scores}
	if hasRaw {
		out.Raw = rawScores
	}
	return out, nil
}

// The map policies score a probe of up to 10 documents and at most one
// extension. joint_15_20 scores up to 15 text candidates in one batch by
// default, extending the full-tier prefix to cover the adaptive cascade's
// medium tier when enabled.
const (
	depthPolicyFixed     = "fixed"
	depthPolicyMapSafe   = "map_safe"
	depthPolicyMapFast   = "map_fast"
	depthPolicyJoint1520 = "joint_15_20"
	probeSize            = 10
)

func isPhotoBundle(b *recordBundle) bool { return b.effectiveModality() == "image" }

// progressiveResult is the scored head (the scored union, in Stage-1 order),
// the unscored tail (Stage-1 order) and the scores of the head followed by the
// Recall Band documents, ready for the shared blend.
type progressiveResult struct {
	head, tail            []*recordBundle
	scores                []float64
	bs, tailOffset, bandN int
	bandGated             bool
	docsSent, requests    int
	// partialReason is set when the extension request failed and only the
	// probe documents were scored (fallback_on_error: true).
	partialReason string
}

// scoreProgressive runs the probe and extension requests over window (the
// Stage-1 top rerank_top_k of bundles). A probe failure is returned as an
// error; an extension failure returns the probe-only result when
// fallback_on_error is set and the error otherwise.
func (r retriever) scoreProgressive(
	ctx context.Context,
	req *quivrplugin.SearchRequest,
	cfg configuration,
	opts surrogateOpts,
	bundles []*recordBundle,
	topK, maxDocChars int,
) (progressiveResult, error) {
	var probeN int
	depth := 15
	switch cfg.RerankDepthPolicy {
	case depthPolicyMapSafe:
		probeN, depth = min(topK, probeSize), 45
	case depthPolicyMapFast:
		probeN, depth = min(topK, probeSize), 50
	}
	// The full tier must cover at least the adaptive medium tier's prefix.
	if cfg.AdaptiveCascade {
		mediumK, _ := cfg.rerankParams(cascadeTierFast)
		depth = max(depth, mediumK)
	}
	depth = min(depth, topK)

	var res progressiveResult
	score := func(docs []string) ([]float64, error) {
		rs, sent, err := r.scoreDocuments(ctx, cfg, req.OrganizationID, req.Query.Text, docs, cfg.RerankParallelRequests)
		res.docsSent += sent
		res.requests += shardedRequests(cfg.RerankParallelRequests, sent)
		return cfg.scoresOf(rs), err
	}
	if probeN > 0 {
		probeDocs := make([]string, probeN)
		for i, b := range bundles[:probeN] {
			probeDocs[i] = opts.rerankDoc(b, maxDocChars, false)
		}
		var err error
		res.scores, err = score(probeDocs)
		if err != nil {
			return res, err
		}
	}

	res.head, res.tail = bundles[:depth], bundles[depth:]
	res.bs, res.tailOffset, res.bandN, res.bandGated = recallBandWindow(cascadeTierFull, cfg, req.Limit, depth, bandTailLen(res.tail))
	extHeadN := depth - probeN
	if extHeadN+res.bandN == 0 {
		return res, nil
	}
	extension := make([]string, 0, extHeadN+res.bandN)
	for _, b := range bundles[probeN:depth] {
		extension = append(extension, opts.rerankDoc(b, maxDocChars, false))
	}
	for _, b := range res.tail[res.tailOffset : res.tailOffset+res.bandN] {
		extension = append(extension, opts.rerankDoc(b, cfg.RerankBandMaxChars, true))
	}
	scores, err := score(extension)
	if err == nil {
		res.scores = append(res.scores, scores...)
		return res, nil
	}
	if probeN == 0 || !cfg.fallbackOnError() {
		return res, err
	}

	// Keep the scored probe prefix above the rest on extension failure.
	res.head, res.tail = bundles[:probeN], bundles[probeN:]
	res.bs, res.tailOffset, res.bandN, res.bandGated = 0, 0, 0, false
	res.partialReason = "extend_error"
	if errors.Is(err, errRerankTimeout) {
		res.partialReason = "extend_timeout"
	}
	return res, nil
}
