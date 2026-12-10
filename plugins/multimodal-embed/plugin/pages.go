package plugin

import (
	"context"
	"crypto/sha256"
	"errors"
	"maps"
	"time"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

type pagePassage struct {
	segment quivrplugin.Segment
	input   string
	cost    int // precomputed token cost; < 0 means unknown
	// startByte is the UTF-8 byte offset of segment.Start within the page
	// window when known (bisection children); < 0 means unknown.
	startByte int
	// key memoizes the organization-scoped cache key of input once hashed so a
	// cache miss is never hashed twice. input is immutable per passage.
	key   [32]byte
	keyed bool
}

// advanceRunes returns the byte offset reached by skipping n code points of s
// starting at byte offset from. ASCII windows map code points to bytes 1:1.
func advanceRunes(s string, ascii bool, from, n int) int {
	if ascii {
		return from + n
	}
	for ; n > 0 && from < len(s); n-- {
		if s[from] < utf8.RuneSelf {
			from++
			continue
		}
		_, size := utf8.DecodeRuneInString(s[from:])
		from += size
	}
	return from
}

func (i *ingester) SegmentAndEmbedPage(ctx context.Context, req *quivrplugin.IngestRequest) (quivrplugin.IngestPage, error) {
	if req.Page == nil || len(req.Parts) != 1 || req.Page.MaxSegments < 1 {
		return quivrplugin.IngestPage{}, quivrplugin.TerminalIngestError("invalid_page", "one source window and a page bound are required")
	}
	part := req.Parts[0]
	text := part.Text
	if !utf8.ValidString(text) {
		// Keep the historical []rune normalization: every invalid byte becomes
		// one U+FFFD code point, so offsets and model inputs stay identical.
		text = string([]rune(text))
	}
	// Code point offsets are the protocol coordinates; slice UTF-8 directly
	// instead of materializing the whole document as []rune on every page.
	totalRunes := utf8.RuneCountInString(text)
	ascii := totalRunes == len(text)
	if req.Page.Start < 0 || req.Page.Start >= totalRunes {
		return quivrplugin.IngestPage{}, quivrplugin.TerminalIngestError("invalid_page", "source start is outside the window")
	}
	c := i.config
	// Every text Part, including title/context text, receives its own passages.
	// Repeating a large title in every model input would recreate a size refusal,
	// and paged ingestion requires every code point in the window to be covered
	// exactly once without per-page lead/overlap distortions.
	c.TitleSource = "none"
	c.TitleContextParts = nil
	c.OverlapTokens = 0
	c.LeadMaxTokens = 0
	c.ContextualAnchor = ""
	c.IncludeTitleInLead = false
	c.DualLeadSegment = false
	window := part
	window.Role = "body"
	window.Text = text[advanceRunes(text, ascii, 0, req.Page.Start):]
	windowText := window.Text
	segments, inputs, costs, err := c.packedSegments(ctx, []quivrplugin.IngestPart{window}, i.tokenizer)
	if err != nil {
		var refusal *quivrplugin.IngestError
		if !errors.As(err, &refusal) || (refusal.Code != "segmentation_limit" && refusal.Code != "no_indexable_text") {
			return quivrplugin.IngestPage{}, err
		}
		// A conservative token estimate or a whitespace-only window cannot
		// refuse source text. Let the provider negotiate finer cuts instead.
		segments = []quivrplugin.Segment{{PartKey: part.Key, Start: 0, End: totalRunes - req.Page.Start, Vectors: map[string][]float32{}, Provenance: map[string]any{"budget_negotiated": true}}}
		inputs = []string{c.documentInput("", window.Text)}
		costs = []int{-1}
	}
	if len(req.Spaces) > 0 && (len(req.Spaces) != 1 || req.Spaces[0] != i.spaceID) {
		return quivrplugin.IngestPage{}, quivrplugin.TerminalIngestError("unknown_space", "request must name the configured space")
	}
	pending := make([]pagePassage, len(segments))
	for n, s := range segments {
		s.Start += req.Page.Start
		s.End += req.Page.Start
		for k := range s.SourceRanges {
			s.SourceRanges[k].Start += req.Page.Start
			s.SourceRanges[k].End += req.Page.Start
		}
		pending[n] = pagePassage{segment: s, input: inputs[n], cost: costs[n], startByte: -1}
		pending[n].segment.Provenance["context_mode"] = "separate_passages"
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(c.CallBudgetMS)*time.Millisecond)
	defer cancel()
	page := quivrplugin.IngestPage{Segments: []quivrplugin.Segment{}}
	limit := min(c.MaxChunks, req.Page.MaxSegments)

	embedBatch := func(batchInputs []string, batchTokens int) ([][]float32, error) {
		if c.BatchWaitMS == 0 {
			return i.provider.requestWithCost(ctx, batchInputs, "document", []string{req.InvocationID}, false, &batchTokens)
		}
		return i.documents.embed(ctx, req.OrganizationID, batchInputs, batchTokens, req.InvocationID)
	}

	// keyBuf is reused across every cache-key computation of this page so the
	// organization-scoped key input is never re-allocated per passage. The key
	// bytes are identical to sha256.Sum256([]byte(org + "\x00" + input)).
	var keyBuf []byte
	cacheKey := func(p *pagePassage) [32]byte {
		if !p.keyed {
			keyBuf = append(keyBuf[:0], req.OrganizationID...)
			keyBuf = append(keyBuf, 0)
			keyBuf = append(keyBuf, p.input...)
			p.key = sha256.Sum256(keyBuf)
			p.keyed = true
		}
		return p.key
	}

	// Window-relative (code point, byte) cursor of the last bisection end so
	// successive bisections over the window scan forward instead of
	// restarting at the window start.
	cursorRune, cursorByte := 0, 0
	bisectPassage := func(p pagePassage) ([]pagePassage, error) {
		// Keep both halves as independently embedded source passages.
		// Monotone Unicode bisection also handles an unknown provider bound.
		mid := p.segment.Start + (p.segment.End-p.segment.Start)/2
		bounds := [2][2]int{{p.segment.Start, mid}, {mid, p.segment.End}}
		relStart := p.segment.Start - req.Page.Start
		startByte := p.startByte
		if startByte < 0 {
			if relStart >= cursorRune {
				startByte = advanceRunes(windowText, ascii, cursorByte, relStart-cursorRune)
			} else {
				startByte = advanceRunes(windowText, ascii, 0, relStart)
			}
		}
		midByte := advanceRunes(windowText, ascii, startByte, mid-p.segment.Start)
		endByte := advanceRunes(windowText, ascii, midByte, p.segment.End-mid)
		cursorRune, cursorByte = p.segment.End-req.Page.Start, endByte
		byteBounds := [2]int{startByte, midByte}
		childInputs := [2]string{
			c.documentInput("", windowText[startByte:midByte]),
			c.documentInput("", windowText[midByte:endByte]),
		}
		encs, encErr := encodeBatch(ctx, i.tokenizer, []tokenInput{
			{Text: childInputs[0], Special: true},
			{Text: childInputs[1], Special: true},
		})
		if encErr != nil {
			return nil, encErr
		}
		children := make([]pagePassage, 2)
		for n := range 2 {
			s := p.segment
			s.Start = bounds[n][0]
			s.End = bounds[n][1]
			s.SourceRanges = []quivrplugin.SourceRange{{PartKey: part.Key, Start: s.Start, End: s.End}}
			s.SourceSeparator = sourceSeparator
			s.Vectors = map[string][]float32{}
			s.Provenance = maps.Clone(s.Provenance)
			s.Provenance["provider_split"] = true
			s.Provenance["input_tokens"] = encs[n].Tokens
			children[n] = pagePassage{segment: s, input: childInputs[n], cost: encs[n].Tokens, startByte: byteBounds[n]}
		}
		return children, nil
	}

	for len(pending) > 0 && len(page.Segments) < limit {
		if err := ctx.Err(); err != nil {
			return quivrplugin.IngestPage{}, quivrplugin.RetryableIngestError("embedding_incomplete", "page interrupted; committed pages are retained")
		}
		if len(req.Spaces) == 0 {
			page.Segments = append(page.Segments, pending[0].segment)
			pending = pending[1:]
			continue
		}
		// Commit any leading cached passages immediately without starting a batch.
		for len(pending) > 0 && len(page.Segments) < limit {
			vector := i.get(cacheKey(&pending[0]))
			if vector == nil {
				break
			}
			pending[0].segment.Vectors[i.spaceID] = vector
			page.Segments = append(page.Segments, pending[0].segment)
			pending = pending[1:]
		}
		if len(pending) == 0 || len(page.Segments) >= limit {
			break
		}
		// Ensure pending[0] has a known cost; bisect immediately if it exceeds BatchTokens.
		if pending[0].cost < 0 {
			cost, costErr := i.provider.inputCost(ctx, pending[0].input)
			if costErr != nil {
				return quivrplugin.IngestPage{}, pageEmbeddingError(costErr)
			}
			pending[0].cost = cost
		}
		if pending[0].cost > c.BatchTokens {
			if pending[0].segment.End-pending[0].segment.Start > 1 {
				codepoints := pending[0].segment.End - pending[0].segment.Start
				children, splitErr := bisectPassage(pending[0])
				if splitErr != nil {
					return quivrplugin.IngestPage{}, splitErr
				}
				pending = append(children, pending[1:]...)
				i.provider.log.Info("embedding_split", "event", "hosted_embedding_split", "invocation_id", req.InvocationID, "source_codepoints", codepoints)
				continue
			}
			return quivrplugin.IngestPage{}, pageEmbeddingError(&inputRefusal{quivrplugin.TerminalIngestError("input_size", "provider work group needs smaller passages")})
		}

		// Pack up to min(c.BatchSize, limit-len(page.Segments)) uncached passages
		// bounded by c.BatchTokens into a single provider/batcher call.
		maxWindow := min(len(pending), limit-len(page.Segments))
		maxUncached := min(c.BatchSize, limit-len(page.Segments))
		resolved := make([][]float32, maxWindow)
		dupOf := make(map[int]int) // window idx -> uncached idx
		seenKey := make(map[[32]byte]int)
		uncachedIdx := make([]int, 0, maxUncached)
		uncachedKeys := make([][32]byte, 0, maxUncached)
		batchInputs := make([]string, 0, maxUncached)
		batchCosts := make([]int, 0, maxUncached)
		batchTokens := 0
		take := 0
		for take < maxWindow {
			p := &pending[take]
			key := cacheKey(p)
			if vector := i.get(key); vector != nil {
				resolved[take] = vector
				take++
				continue
			}
			if uIdx, ok := seenKey[key]; ok {
				dupOf[take] = uIdx
				take++
				continue
			}
			if len(batchInputs) >= maxUncached {
				break
			}
			if p.cost < 0 {
				cost, costErr := i.provider.inputCost(ctx, p.input)
				if costErr != nil {
					return quivrplugin.IngestPage{}, pageEmbeddingError(costErr)
				}
				p.cost = cost
			}
			if p.cost > c.BatchTokens || batchTokens+p.cost > c.BatchTokens {
				break
			}
			uIdx := len(batchInputs)
			seenKey[key] = uIdx
			uncachedIdx = append(uncachedIdx, take)
			uncachedKeys = append(uncachedKeys, key)
			batchInputs = append(batchInputs, p.input)
			batchCosts = append(batchCosts, p.cost)
			batchTokens += p.cost
			take++
		}

		commitPrefix := func(count int) {
			for n := range count {
				vec := resolved[n]
				if vec == nil {
					if uIdx, ok := dupOf[n]; ok {
						vec = resolved[uncachedIdx[uIdx]]
					}
				}
				pending[n].segment.Vectors[i.spaceID] = vec
				page.Segments = append(page.Segments, pending[n].segment)
			}
			pending = pending[count:]
		}

		vectors, embedErr := embedBatch(batchInputs, batchTokens)
		if embedErr == nil {
			for uIdx, vec := range vectors {
				wIdx := uncachedIdx[uIdx]
				resolved[wIdx] = vec
				i.put(uncachedKeys[uIdx], vec)
			}
			commitPrefix(take)
			continue
		}

		var refusal *inputRefusal
		if !errors.As(embedErr, &refusal) {
			return quivrplugin.IngestPage{}, pageEmbeddingError(embedErr)
		}

		// Isolate the first offending passage in the batch via binary search,
		// caching every healthy prefix vector embedded along the way.
		lo, hi := 0, len(batchInputs)
		var singletonErr error
		if len(batchInputs) == 1 {
			singletonErr = embedErr
		}
		for hi-lo > 1 {
			mid := lo + (hi-lo)/2
			subTokens := 0
			for j := lo; j < mid; j++ {
				subTokens += batchCosts[j]
			}
			subVecs, subErr := embedBatch(batchInputs[lo:mid], subTokens)
			if subErr == nil {
				for j, vec := range subVecs {
					uIdx := lo + j
					resolved[uncachedIdx[uIdx]] = vec
					i.put(uncachedKeys[uIdx], vec)
				}
				lo = mid
				continue
			}
			var subRefusal *inputRefusal
			if !errors.As(subErr, &subRefusal) {
				return quivrplugin.IngestPage{}, pageEmbeddingError(subErr)
			}
			if mid-lo == 1 {
				singletonErr = subErr
			}
			hi = mid
		}
		if singletonErr == nil {
			// Verify the single remaining candidate; a provider can refuse a
			// combined batch size even when every individual passage is valid.
			subVecs, subErr := embedBatch(batchInputs[lo:lo+1], batchCosts[lo])
			if subErr == nil {
				resolved[uncachedIdx[lo]] = subVecs[0]
				i.put(uncachedKeys[lo], subVecs[0])
				commitPrefix(take)
				continue
			}
			var subRefusal *inputRefusal
			if !errors.As(subErr, &subRefusal) {
				return quivrplugin.IngestPage{}, pageEmbeddingError(subErr)
			}
			singletonErr = subErr
		}

		badIdx := uncachedIdx[lo]
		if pending[badIdx].segment.End-pending[badIdx].segment.Start <= 1 {
			return quivrplugin.IngestPage{}, pageEmbeddingError(singletonErr)
		}
		// Commit all healthy passages before the offending passage, then bisect
		// the offending passage identically to sequential Unicode bisection.
		commitPrefix(badIdx)
		codepoints := pending[0].segment.End - pending[0].segment.Start
		children, splitErr := bisectPassage(pending[0])
		if splitErr != nil {
			return quivrplugin.IngestPage{}, splitErr
		}
		pending = append(children, pending[1:]...)
		i.provider.log.Info("embedding_split", "event", "hosted_embedding_split", "invocation_id", req.InvocationID, "source_codepoints", codepoints)
	}
	end := page.Segments[len(page.Segments)-1].End
	if end < totalRunes {
		page.NextStart = &end
	}
	return page, nil
}

var _ quivrplugin.PagedIngester = (*ingester)(nil)

func pageEmbeddingError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return quivrplugin.RetryableIngestError("embedding_incomplete", "page interrupted; committed pages are retained")
	}
	return err
}
