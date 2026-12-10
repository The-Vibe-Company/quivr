package plugin

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

type ingester struct {
	config     configuration
	spaceID    string
	provider   provider
	queries    *provider
	documents  *documentBatcher
	images     *imageBatcher
	mu         sync.Mutex
	cache      map[[32]byte]*cacheEntry
	cacheHead  *cacheEntry
	cacheTail  *cacheEntry
	bytes      int
	tokenizer  tokenCounter
	imagePlans imagePlanCache
}

type cacheEntry struct {
	key        [32]byte
	vector     []float32
	prev, next *cacheEntry
}

func newIngester(c configuration, key string, log *slog.Logger) *ingester {
	client := newProviderHTTPClient(time.Duration(c.RequestTimeoutMS)*time.Millisecond, c.MaxConcurrentRequests)
	spaceID := c.spaceID()
	i := &ingester{
		config:  c,
		spaceID: spaceID,
		provider: provider{
			config:   c,
			spaceID:  spaceID,
			key:      key,
			log:      log,
			gate:     newProviderGate(c.MaxConcurrentRequests),
			client:   client,
			respBufs: make(chan *[]byte, max(4, c.MaxConcurrentRequests)),
		},
		cache: map[[32]byte]*cacheEntry{},
	}
	i.tokenizer = byteCounter{}
	if c.Tokenizer != nil {
		i.tokenizer = newLocalTokenizer(*c.Tokenizer, c.TokenizerProcesses, log)
		i.provider.counter = i.tokenizer
	}
	i.documents = newDocumentBatcher(i.provider)
	i.images = newImageBatcher(&i.provider)
	return i
}

func (i *ingester) lruPushFrontLocked(e *cacheEntry) {
	e.prev = nil
	e.next = i.cacheHead
	if i.cacheHead != nil {
		i.cacheHead.prev = e
	} else {
		i.cacheTail = e
	}
	i.cacheHead = e
}

func (i *ingester) lruUnlinkLocked(e *cacheEntry) {
	if e.prev != nil {
		e.prev.next = e.next
	} else {
		i.cacheHead = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		i.cacheTail = e.prev
	}
	e.prev = nil
	e.next = nil
}

func (i *ingester) lruMoveToFrontLocked(e *cacheEntry) {
	if e == i.cacheHead {
		return
	}
	i.lruUnlinkLocked(e)
	i.lruPushFrontLocked(e)
}

func (i *ingester) get(key [32]byte) []float32 {
	i.mu.Lock()
	defer i.mu.Unlock()
	if e, ok := i.cache[key]; ok {
		i.lruMoveToFrontLocked(e)
		return append([]float32(nil), e.vector...)
	}
	return nil
}

func (i *ingester) put(key [32]byte, v []float32) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if _, ok := i.cache[key]; ok {
		return
	}
	needBytes := len(v) * 4
	var entry *cacheEntry
	if (len(i.cache) >= 4096 || i.bytes+needBytes > 32<<20) && i.cacheTail != nil {
		// Reuse the evicted LRU node and its backing float32 buffer to avoid
		// steady-state GC churn across 100M+ cold ingestion vectors.
		entry = i.cacheTail
		delete(i.cache, entry.key)
		i.lruUnlinkLocked(entry)
		i.bytes -= len(entry.vector) * 4
		entry.key = key
		if cap(entry.vector) >= len(v) {
			entry.vector = entry.vector[:len(v)]
		} else {
			entry.vector = make([]float32, len(v))
		}
		copy(entry.vector, v)
	} else {
		entry = &cacheEntry{
			key:    key,
			vector: append([]float32(nil), v...),
		}
	}
	i.lruPushFrontLocked(entry)
	i.cache[key] = entry
	i.bytes += needBytes
	for len(i.cache) > 4096 || i.bytes > 32<<20 {
		evict := i.cacheTail
		if evict == nil {
			break
		}
		delete(i.cache, evict.key)
		i.lruUnlinkLocked(evict)
		i.bytes -= len(evict.vector) * 4
	}
}
func (i *ingester) planSegments(ctx context.Context, req *quivrplugin.IngestRequest, images []quivrplugin.IngestBlobPart) (segmentPlan, error) {
	c := i.config
	visualSpecs := c.imageSegmentSpecs(req.Parts, images)
	segments, inputs, costs, err := c.packedSegments(ctx, c.indexableParts(req.Parts), i.tokenizer)
	if err != nil {
		// An image with no text is still indexed by its pixels.
		var refusal *quivrplugin.IngestError
		if len(visualSpecs) == 0 || !errors.As(err, &refusal) || refusal.Code != "no_indexable_text" {
			return segmentPlan{}, err
		}
		segments, inputs, costs = nil, nil, nil
	}
	if c.EnableImages {
		// Refuse in both stages what the embedding call would refuse, so the
		// segments a segments-only call answers can always be embedded.
		if len(segments)+len(visualSpecs) > c.maxSegments() {
			return segmentPlan{}, quivrplugin.TerminalIngestError("segmentation_limit", fmt.Sprintf("%d text and %d image segments exceed max_segments %d", len(segments), len(visualSpecs), c.maxSegments()))
		}
		for _, cost := range costs {
			if cost > c.BatchTokens {
				return segmentPlan{}, quivrplugin.TerminalIngestError("segmentation_limit", "model input exceeds max_batch_tokens")
			}
		}
		for n := range segments {
			segments[n].Modality = "text"
		}
	}
	for _, spec := range visualSpecs {
		segments = append(segments, spec.segment)
	}
	return segmentPlan{segments: segments, inputs: inputs, costs: costs, visuals: visualSpecs}, nil
}

func (i *ingester) SegmentAndEmbed(ctx context.Context, req *quivrplugin.IngestRequest) ([]quivrplugin.Segment, error) {
	c := i.config
	images := c.imageParts(req.BlobParts)
	segmentsOnly := len(req.Spaces) == 0
	reusable := len(images) > 0 && req.Version.RecordVersionID != ""
	var key [32]byte
	var plan segmentPlan
	cachedPlan := false
	if reusable {
		key = imagePlanKey(req, images)
		if !segmentsOnly {
			plan = i.imagePlans.get(key)
			cachedPlan = plan.segments != nil
		}
	}
	if plan.segments == nil {
		var err error
		plan, err = i.planSegments(ctx, req, images)
		if err != nil {
			return nil, err
		}
	}
	// Segments only (Stage 1): no Blob read and no provider call.
	if segmentsOnly {
		if reusable {
			i.imagePlans.put(key, plan)
		}
		return plan.segments, nil
	}
	if len(req.Spaces) != 1 || req.Spaces[0] != i.spaceID {
		return nil, quivrplugin.TerminalIngestError("unknown_space", "request must name the configured space")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(c.CallBudgetMS)*time.Millisecond)
	defer cancel()
	inputs, costs := plan.inputs, plan.costs
	vectors := make([][]float32, len(inputs))
	keys := make([][32]byte, len(inputs))
	var missing []int
	var keyBuf []byte
	for n, input := range inputs {
		keyBuf = append(keyBuf[:0], req.OrganizationID...)
		keyBuf = append(keyBuf, 0)
		keyBuf = append(keyBuf, input...)
		keys[n] = sha256.Sum256(keyBuf)
		vectors[n] = i.get(keys[n])
		if vectors[n] == nil {
			missing = append(missing, n)
		}
	}

	type textCall struct {
		indexes []int
		inputs  []string
		tokens  int
		result  <-chan documentResult
		err     error
	}
	var calls []textCall
	for start := 0; start < len(missing); {
		end, tokens := start, 0
		var batch []string
		for end < len(missing) && end-start < c.BatchSize {
			idx := missing[end]
			cost := costs[idx]
			if tokens+cost > c.BatchTokens {
				break
			}
			tokens += cost
			batch = append(batch, inputs[idx])
			end++
		}
		if end == start {
			return nil, quivrplugin.TerminalIngestError("segmentation_limit", "model input exceeds max_batch_tokens")
		}
		calls = append(calls, textCall{indexes: missing[start:end], inputs: batch, tokens: tokens})
		start = end
	}

	workCtx, cancelWork := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer func() {
		// Stop sibling work on an early return and wait for any image cache
		// writes to finish before handing the request back to the caller.
		cancelWork()
		workers.Wait()
	}()

	var imageDone chan imageResult
	visualSpecs := plan.visuals
	if cachedPlan {
		visualSpecs = slices.Clone(visualSpecs)
	}
	if len(visualSpecs) > 0 {
		// Use the current invocation's credentials. A stored plan has no
		// signed URLs, and a Stage-1 URL may have expired before Stage 2.
		for n := range visualSpecs {
			bp := &visualSpecs[n].bp
			if bp.Reference == (quivrplugin.BlobReference{}) {
				for _, current := range images {
					if current.Key == bp.Key {
						bp.Reference = current.Reference
						break
					}
				}
			}
		}
		if len(calls) > 0 {
			imageDone = make(chan imageResult, 1)
			workers.Go(func() {
				visual, err := i.embedImageSpecs(workCtx, req, visualSpecs)
				imageDone <- imageResult{vectors: visual, err: err}
			})
		}
	}

	// Submit in order with a bounded window. Collect in the same order so the
	// first failed batch and the successfully cached prefix stay deterministic.
	window := min(c.MaxConcurrentRequests, len(calls))
	submitted := 0
	for n := range calls {
		for submitted < min(n+window, len(calls)) && (submitted == 0 || calls[submitted-1].err == nil) {
			call := &calls[submitted]
			if c.BatchWaitMS > 0 {
				// Wait for a queue slot only when there is no outstanding
				// result to consume. A full queue must not hide an earlier error.
				call.result, call.err = i.documents.submitWithAdmission(workCtx, req.OrganizationID, call.inputs, req.InvocationID, submitted == n, call.tokens)
				if call.result == nil && call.err == nil {
					break
				}
			} else {
				invocation := req.InvocationID
				result := make(chan documentResult, 1)
				call.result = result
				run := func() {
					vectors, err := i.provider.requestWithCost(workCtx, call.inputs, "document", []string{invocation}, false, &call.tokens)
					result <- documentResult{vectors: vectors, err: err}
				}
				if window == 1 {
					run()
				} else {
					workers.Go(run)
				}
			}
			submitted++
		}
		call := calls[n]
		out := documentResult{err: call.err}
		if out.err == nil {
			if c.BatchWaitMS > 0 {
				out.vectors, out.err = awaitDocumentResult(workCtx, call.result)
			} else {
				out = <-call.result
			}
		}
		if err := out.err; err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				err = quivrplugin.RetryableIngestError("provider_unavailable", "document embedding cancelled")
			}
			var e *quivrplugin.IngestError
			if errors.As(err, &e) {
				if e.Retryable {
					return nil, incompleteEmbedding(e, "document embedding is incomplete; completed batches are kept for retry")
				}
				return nil, e
			}
			return nil, err
		}
		for n, k := range call.indexes {
			vectors[k] = out.vectors[n]
			i.put(keys[k], out.vectors[n])
		}
	}
	if len(visualSpecs) > 0 {
		var out imageResult
		if imageDone == nil {
			out.vectors, out.err = i.embedImageSpecs(workCtx, req, visualSpecs)
		} else {
			out = <-imageDone
		}
		if out.err != nil {
			return nil, out.err
		}
		vectors = append(vectors, out.vectors...)
	}
	segments := slices.Clone(plan.segments)
	for n := range segments {
		segments[n].Vectors = map[string][]float32{i.spaceID: vectors[n]}
	}
	return segments, nil
}

func (i *ingester) EmbedQuery(ctx context.Context, req *quivrplugin.QueryRequest) ([]float32, error) {
	c := i.config
	if req.Space != i.spaceID {
		return nil, quivrplugin.TerminalIngestError("unknown_space", "request must name the configured space")
	}
	if req.Query.Modality == "image" {
		return i.embedImageQuery(ctx, req)
	}
	input := c.queryInputFor(req.Query.Text, req.Query.TargetModalities)
	if req.Query.Modality != "text" || !utf8.ValidString(input) || strings.ContainsRune(input, 0) || strings.TrimSpace(req.Query.Text) == "" {
		return nil, quivrplugin.TerminalIngestError("invalid_query", "query must contain valid text")
	}
	encoder := &i.provider
	admitted := false
	if i.queries != nil {
		encoder = i.queries
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(encoder.config.RequestTimeoutMS)*time.Millisecond)
		defer cancel()
		if err := encoder.gate.acquire(ctx, "query"); err != nil {
			return nil, quivrplugin.RetryableIngestError("provider_unavailable", "query admission cancelled")
		}
		admitted = true
	}
	// A query whose token bound fits the limit is admitted without a
	// tokenizer exchange; only a longer one is counted exactly.
	cost := queryTokenBound(input)
	if cost > c.MaxTokens {
		var err error
		cost, err = encoder.queryInputCost(ctx, input)
		if err != nil {
			if admitted {
				encoder.gate.release()
				return nil, quivrplugin.RetryableIngestError("provider_unavailable", "query tokenization failed or timed out")
			}
			return nil, err
		}
	}
	if cost > c.MaxTokens {
		if admitted {
			encoder.gate.release()
		}
		return nil, quivrplugin.TerminalIngestError("query_limit", "query exceeds max_tokens_per_segment including its template and special token reserve")
	}
	vectors, err := encoder.requestWithCost(ctx, []string{input}, "query", []string{req.InvocationID}, admitted, &cost)
	if err != nil {
		return nil, err
	}
	return vectors[0], nil
}

// maxNormalizedExpansion is the most a Unicode normalization multiplies the
// UTF-8 bytes of non-ASCII text by: NFKC turns U+FDFA's 3 bytes into 33.
// NFC and NFKC leave ASCII text unchanged.
const maxNormalizedExpansion = 11

// queryTokenBound counts UTF-8 bytes as an upper bound on byte-fallback or
// subword pieces. ASCII counts once (the EmbeddingGemma space marker has its
// own token). Every Latin rune in U+00C0..U+024F occupies at most 3 UTF-8 bytes
// after NFC or NFKC; e.g. NFKC expands U+01C4 to DŽ. Other runes retain the
// general normalization bound. The reserve covers special tokens.
func queryTokenBound(input string) int {
	bound := specialTokens
	for _, r := range input {
		switch {
		case r < utf8.RuneSelf:
			bound++
		case r >= 0x00C0 && r <= 0x024F:
			bound += 3
		default:
			bound += utf8.RuneLen(r) * maxNormalizedExpansion
		}
	}
	return bound
}

func (c configuration) queryInput(query string) string {
	return c.queryInputFor(query, nil)
}

// queryInputFor renders a text query for the segment modalities it targets:
// query_template_visual, when set, for a query that targets only image
// segments; query_template otherwise, including for no targets.
func (c configuration) queryInputFor(query string, targets []string) string {
	template := c.QueryTemplate
	if c.QueryTemplateVisual != "" && len(targets) > 0 && !slices.ContainsFunc(targets, func(m string) bool { return m != "image" }) {
		template = c.QueryTemplateVisual
	}
	return strings.NewReplacer("{prefix}", c.QueryPrefix, "{query}", query).Replace(template)
}
