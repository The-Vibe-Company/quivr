package plugin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The token-window segmentation that the engine ran before THE-777, moved here
// unchanged: body Parts are cut into windows of at most body_tokens tokens that
// prefer paragraph, line and sentence boundaries and overlap by overlap_tokens;
// each segment's model input is "passage: " followed by the title (capped at
// title_tokens) and the trimmed window. testdata/golden.json holds what the
// engine produced; parity_test.go holds this code to it.

// ProfileJSON matches ../profile.json; profile_test.go enforces byte-for-byte identity.
const ProfileJSON = `{
  "recipe": "quivr.normalized-text.token-windows.v1",
  "model_repository": "intfloat/multilingual-e5-small",
  "model_revision": "614241f622f53c4eeff9890bdc4f31cfecc418b3",
  "tokenizer_sha256": "0b44a9d7b51c3c62626640cda0e2c2f70fdacdc25bbbd68038369d14ebdf4c39",
  "implementation": "huggingface/tokenizers",
  "implementation_version": "0.23.2",
  "body_tokens": 384,
  "overlap_tokens": 48,
  "overlap_backtrack": 8,
  "minimum_boundary_tokens": 256,
  "title_tokens": 64,
  "query_tokens": 256,
  "model_tokens": 512,
  "source_policy": "exact UTF-8, no NUL; no source normalization or truncation",
  "document_template": "passage: {trim(title[:64 tokens])}\\n\\n{trim(body)}; omit absent title",
  "query_template": "query: {trim(CRLF/CR to LF(query))}",
  "max_source_bytes": 262144,
  "max_segments": 256,
  "max_excerpt_codepoints": 4096,
  "tokenizer_script_sha256": "fb9fcfe0ca643fc8c8d53073c5a3ccc7dc64255433cfcff20d29145ea2072a85",
  "max_model_batch_bytes": 2097152,
  "max_serialized_batch_bytes": 4194304,
  "max_parts": 64,
  "max_query_codepoints": 8192
}
`

var profile = []byte(ProfileJSON)

type profileParameters struct {
	BodyTokens              int `json:"body_tokens"`
	OverlapTokens           int `json:"overlap_tokens"`
	OverlapBacktrack        int `json:"overlap_backtrack"`
	MinimumBoundaryTokens   int `json:"minimum_boundary_tokens"`
	TitleTokens             int `json:"title_tokens"`
	QueryTokens             int `json:"query_tokens"`
	ModelTokens             int `json:"model_tokens"`
	MaxSourceBytes          int `json:"max_source_bytes"`
	MaxSegments             int `json:"max_segments"`
	MaxExcerptCodepoints    int `json:"max_excerpt_codepoints"`
	MaxModelBatchBytes      int `json:"max_model_batch_bytes"`
	MaxSerializedBatchBytes int `json:"max_serialized_batch_bytes"`
	MaxParts                int `json:"max_parts"`
	MaxQueryCodepoints      int `json:"max_query_codepoints"`
}

// Parameters are the pinned recipe values of profile.json.
var Parameters = func() profileParameters {
	var p profileParameters
	if err := json.Unmarshal(profile, &p); err != nil {
		panic(err)
	}
	return p
}()

// Refusal is content the recipe can never segment, with the code and plain
// message the plugin refuses the Version with, terminally: no title or body
// text to index (no_indexable_text), text that is not valid (invalid_text),
// or a limit of the recipe, which the message names (segmentation_limit).
type Refusal struct{ Code, Message string }

func (r *Refusal) Error() string { return r.Code + ": " + r.Message }

func limit(format string, args ...any) error {
	return &Refusal{Code: "segmentation_limit", Message: fmt.Sprintf(format, args...)}
}

var (
	errNoText      = &Refusal{Code: "no_indexable_text", Message: "the Version has no title or body text to index"}
	errInvalidText = &Refusal{Code: "invalid_text", Message: "a title or body Part is not valid UTF-8 or contains a NUL character"}
	errOffsets     = &Refusal{Code: "invalid_text", Message: "the tokenizer's offsets do not match a title or body Part"}
	errTwoTitles   = limit("the Version has more than one title Part; the recipe takes one")
	errCut         = limit("a body Part cannot be cut into overlapping windows of at most %d tokens", Parameters.BodyTokens)
)

func segmentsLimit() error {
	return limit("the Version makes more than %d segments", Parameters.MaxSegments)
}

func excerptLimit(n int) error {
	return limit("a segment excerpt is %d code points; the recipe takes at most %d", n, Parameters.MaxExcerptCodepoints)
}

// errInvalidQuery is a query the model cannot take without truncation.
var errInvalidQuery = errors.New("invalid query")

func validText(s string) bool { return utf8.ValidString(s) && !strings.ContainsRune(s, 0) }

func hash(b []byte) string { sum := sha256.Sum256(b); return hex.EncodeToString(sum[:]) }

// Part is one text Part of a Record Version.
type Part struct {
	Key, Role, Text string
}

// Derivation records how one segment was made; it is the segment's provenance.
type Derivation struct {
	Ordinal          int    `json:"ordinal"`
	UTF8Start        int    `json:"utf8_start"`
	UTF8End          int    `json:"utf8_end"`
	TokenStart       int    `json:"token_start"`
	TokenEnd         int    `json:"token_end"`
	Overlap          int    `json:"overlap_tokens"`
	HardStart        bool   `json:"hard_start"`
	HardEnd          bool   `json:"hard_end"`
	NormalizedSHA256 string `json:"normalized_content_sha256"`
	TitleFullSHA256  string `json:"full_title_sha256,omitempty"`
	TitleUsedSHA256  string `json:"title_used_sha256,omitempty"`
	TitleTokens      int    `json:"title_tokens"`
	TitleTruncated   bool   `json:"title_truncated"`
	ModelInput       string `json:"-"`
	ModelInputSHA256 string `json:"model_input_sha256"`
	ModelTokens      int    `json:"model_tokens"`
}

// Window is one segment: code point offsets into its Part and its derivation.
type Window struct {
	PartKey    string
	Start, End int
	Derivation Derivation
}

type TokenInput struct {
	Text    string `json:"text"`
	Special bool   `json:"special"`
}
type Encoding struct {
	Tokens  int      `json:"tokens"`
	Offsets [][2]int `json:"offsets"`
}
type Tokenizer interface {
	Encode(context.Context, []TokenInput) ([]Encoding, error)
}
type TokenWindows struct{ Tokenizer Tokenizer }

func (p TokenWindows) NormalizeQuery(ctx context.Context, q string) (string, error) {
	if !validText(q) || utf8.RuneCountInString(q) > Parameters.MaxQueryCodepoints {
		return "", errInvalidQuery
	}
	q = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(q, "\r\n", "\n"), "\r", "\n"))
	if q == "" {
		return "", errInvalidQuery
	}
	e, err := p.Tokenizer.Encode(ctx, []TokenInput{{Text: q}, {Text: "query: " + q, Special: true}})
	if err != nil {
		return "", err
	}
	if e[0].Tokens > Parameters.QueryTokens || e[1].Tokens > Parameters.ModelTokens {
		return "", errInvalidQuery
	}
	return q, nil
}

func (p TokenWindows) Process(ctx context.Context, parts []Part) ([]Window, error) {
	var out []Window
	// Only explicit title/body text Parts contribute normalized text. Blob Parts
	// and other roles stay in the immutable Manifest without extraction.
	type source struct {
		part  Part
		input TokenInput
	}
	sources := []source{}
	total, bodies := 0, 0
	titleSlot := -1
	for _, part := range parts {
		if part.Role != "title" && part.Role != "body" {
			continue
		}
		if !validText(part.Text) {
			return out, errInvalidText
		}
		total += len(part.Text)
		if part.Role == "title" {
			if titleSlot >= 0 {
				return out, errTwoTitles
			}
			titleSlot = len(sources)
		}
		inputText := part.Text
		if part.Role == "title" {
			inputText = strings.TrimSpace(inputText)
		} else {
			bodies++
		}
		sources = append(sources, source{part: part, input: TokenInput{Text: inputText}})
	}
	switch {
	case len(sources) == 0:
		return out, errNoText
	case total > Parameters.MaxSourceBytes:
		return out, limit("the title and body text is %d bytes; the recipe takes at most %d", total, Parameters.MaxSourceBytes)
	case len(sources) > Parameters.MaxParts:
		return out, limit("the Version has %d title and body Parts; the recipe takes at most %d", len(sources), Parameters.MaxParts)
	}
	inputs := make([]TokenInput, len(sources))
	for i, s := range sources {
		inputs[i] = s.input
	}
	enc, err := p.Tokenizer.Encode(ctx, inputs)
	if err != nil {
		return out, err
	}
	for i, e := range enc {
		if !validOffsets(utf8.RuneCountInString(inputs[i].Text), e) {
			return out, errOffsets
		}
	}
	title, titleUsed := "", ""
	titleTokens := 0
	truncated := false
	titleFullSHA, titleUsedSHA := "", ""
	if titleSlot >= 0 {
		part := sources[titleSlot].part
		title = part.Text
		titleUsed = strings.TrimSpace(title)
		titleTokens = enc[titleSlot].Tokens
		if titleTokens > Parameters.TitleTokens {
			cut := Parameters.TitleTokens
			offsets := enc[titleSlot].Offsets
			for cut > 0 && offsets[cut-1][1] > offsets[cut][0] {
				cut--
			}
			if cut == 0 {
				return out, limit("the title cannot be cut at a token boundary within %d tokens", Parameters.TitleTokens)
			}
			titleUsed = strings.TrimSpace(string([]rune(titleUsed)[:offsets[cut-1][1]]))
			titleTokens = cut
			truncated = true
		}
		titleFullSHA = hash([]byte(title))
		titleUsedSHA = hash([]byte(titleUsed))
	}
	for i, s := range sources {
		if s.part.Role == "title" {
			continue
		}
		part := s.part
		runes := []rune(part.Text)
		tokens := enc[i]
		spans, err := windows(runes, tokens)
		if err != nil {
			return out, err
		}
		if len(spans) == 0 && title != "" {
			spans = []span{{}}
		}
		// The normalized digest and the rune-to-byte offsets depend only on the
		// Part, not on a window, so compute each once instead of per window.
		normalizedSHA := hash([]byte(part.Text))
		byteOffsets := runeByteOffsets(runes)
		for _, w := range spans {
			if n := w.end - w.start; n > Parameters.MaxExcerptCodepoints {
				return out, excerptLimit(n)
			}
			trimmed := strings.TrimSpace(string(runes[w.start:w.end]))
			modelInput := "passage: " + trimmed
			if titleUsed != "" {
				modelInput = "passage: " + titleUsed
				if trimmed != "" {
					modelInput += "\n\n" + trimmed
				}
			}
			d := Derivation{Ordinal: len(out), UTF8Start: byteOffsets[w.start], UTF8End: byteOffsets[w.end], TokenStart: w.first, TokenEnd: w.last, Overlap: w.overlap, HardStart: w.hardStart, HardEnd: w.hardEnd, NormalizedSHA256: normalizedSHA, ModelInput: modelInput, ModelInputSHA256: hash([]byte(modelInput)), TitleTokens: titleTokens, TitleTruncated: truncated}
			if title != "" {
				d.TitleFullSHA256 = titleFullSHA
				d.TitleUsedSHA256 = titleUsedSHA
			}
			out = append(out, Window{PartKey: part.Key, Start: w.start, End: w.end, Derivation: d})
			if len(out) > Parameters.MaxSegments {
				return out, segmentsLimit()
			}
		}
	}
	// A title with no body Part, such as a feed item without a description,
	// is its own segment: the whole title Part, embedded as the title alone.
	// The recipe refused it before (THE-815); every Version it accepted keeps
	// the same segments.
	if bodies == 0 && titleUsed != "" {
		part := sources[titleSlot].part
		runes := []rune(part.Text)
		if len(runes) > Parameters.MaxExcerptCodepoints {
			return out, excerptLimit(len(runes))
		}
		modelInput := "passage: " + titleUsed
		d := Derivation{UTF8End: len(part.Text), TokenEnd: enc[titleSlot].Tokens, NormalizedSHA256: hash([]byte(part.Text)), ModelInput: modelInput, ModelInputSHA256: hash([]byte(modelInput)),
			TitleFullSHA256: titleFullSHA, TitleUsedSHA256: titleUsedSHA, TitleTokens: titleTokens, TitleTruncated: truncated}
		out = append(out, Window{PartKey: part.Key, End: len(runes), Derivation: d})
	}
	if len(out) == 0 {
		return out, errNoText
	}
	modelInputs := make([]TokenInput, len(out))
	for i, s := range out {
		modelInputs[i] = TokenInput{Text: s.Derivation.ModelInput, Special: true}
	}
	if title != "" {
		modelInputs = append(modelInputs, TokenInput{Text: titleUsed})
	}
	batchBytes := 0
	for _, item := range modelInputs {
		batchBytes += len(item.Text)
	}
	if batchBytes > Parameters.MaxModelBatchBytes {
		return out, limit("the model inputs are %d bytes; the recipe takes at most %d", batchBytes, Parameters.MaxModelBatchBytes)
	}
	counts, err := p.Tokenizer.Encode(ctx, modelInputs)
	if err != nil {
		return out, err
	}
	if title != "" {
		titleTokens = counts[len(out)].Tokens
		if titleTokens > Parameters.TitleTokens {
			return out, limit("the title is %d tokens once cut; the recipe takes at most %d", titleTokens, Parameters.TitleTokens)
		}
	}
	for i, e := range counts[:len(out)] {
		out[i].Derivation.TitleTokens = titleTokens
		if e.Tokens > Parameters.ModelTokens {
			return out, limit("a segment's model input is %d tokens; the model takes at most %d", e.Tokens, Parameters.ModelTokens)
		}
		out[i].Derivation.ModelTokens = e.Tokens
	}
	return out, nil
}
func validOffsets(textLen int, e Encoding) bool {
	if e.Tokens != len(e.Offsets) {
		return false
	}
	previous := 0
	for _, o := range e.Offsets {
		if o[0] < previous || o[1] < o[0] || o[1] > textLen {
			return false
		}
		previous = o[0]
	}
	return true
}

// runeByteOffsets maps every code point boundary of runes to its byte offset in
// the UTF-8 source, so a window's UTF-8 offsets are a lookup instead of a
// prefix-to-string conversion per window.
func runeByteOffsets(runes []rune) []int {
	offsets := make([]int, len(runes)+1)
	b := 0
	for i, r := range runes {
		offsets[i] = b
		b += utf8.RuneLen(r)
	}
	offsets[len(runes)] = b
	return offsets
}

// Provenance returns the Derivation's JSON object without a marshal/unmarshal
// round trip. It matches the struct's json names and omitempty rules exactly.
func (d Derivation) Provenance() map[string]any {
	p := map[string]any{
		"ordinal":                   d.Ordinal,
		"utf8_start":                d.UTF8Start,
		"utf8_end":                  d.UTF8End,
		"token_start":               d.TokenStart,
		"token_end":                 d.TokenEnd,
		"overlap_tokens":            d.Overlap,
		"hard_start":                d.HardStart,
		"hard_end":                  d.HardEnd,
		"normalized_content_sha256": d.NormalizedSHA256,
		"title_tokens":              d.TitleTokens,
		"title_truncated":           d.TitleTruncated,
		"model_input_sha256":        d.ModelInputSHA256,
		"model_tokens":              d.ModelTokens,
	}
	if d.TitleFullSHA256 != "" {
		p["full_title_sha256"] = d.TitleFullSHA256
	}
	if d.TitleUsedSHA256 != "" {
		p["title_used_sha256"] = d.TitleUsedSHA256
	}
	return p
}

type span struct {
	start, end, first, last, overlap int
	hardStart, hardEnd               bool
}

func boundary(text []rune, e Encoding, token int) int {
	if token == e.Tokens {
		return len(text)
	}
	end := e.Offsets[token][0]
	for end < len(text) && unicode.IsSpace(text[end]) {
		end++
	}
	return end
}
func category(text []rune, end int) int {
	i := end
	for i > 0 && unicode.IsSpace(text[i-1]) {
		i--
	}
	// Count newlines in the whitespace gap as if CRLF and CR were normalized to
	// LF, without building the gap string.
	newlines := 0
	for j := i; j < end; j++ {
		switch text[j] {
		case '\r':
			newlines++
			if j+1 < end && text[j+1] == '\n' {
				j++
			}
		case '\n':
			newlines++
		}
	}
	if newlines >= 2 {
		return 0
	}
	if newlines == 1 {
		return 1
	}
	last := i - 1
	for last >= 0 && strings.ContainsRune("\"'”’»)]}", text[last]) {
		last--
	}
	if last >= 0 && strings.ContainsRune(".!?…", text[last]) {
		return 2
	}
	if i < end {
		return 3
	}
	return 4
}
func safeStart(text []rune, pos int) bool {
	return pos == 0 || unicode.IsSpace(text[pos-1]) || strings.ContainsRune("([{\"'“‘«", text[pos-1])
}

// boundaryAt caches boundary() per token: one part is searched many times while
// its windows overlap, and each token boundary depends only on the part.
func boundaryAt(text []rune, e Encoding, cache []int, token int) int {
	if cache[token] < 0 {
		cache[token] = boundary(text, e, token)
	}
	return cache[token]
}

func windows(text []rune, e Encoding) ([]span, error) {
	// A body with no token, such as blank text, has nothing to cut: like an
	// empty body, it gives no window of its own.
	if len(text) == 0 || e.Tokens == 0 {
		return nil, nil
	}
	boundaries := make([]int, e.Tokens+1)
	for i := range boundaries {
		boundaries[i] = -1
	}
	spans := []span{}
	first := 0
	overlap := 0
	hardStart := false
	for first < e.Tokens {
		last := e.Tokens
		hardEnd := false
		firstBoundary := boundaryAt(text, e, boundaries, first)
		if e.Tokens-first > Parameters.BodyTokens {
			best := -1
			bestCategory := 5
			for cut := first + Parameters.MinimumBoundaryTokens; cut <= first+Parameters.BodyTokens; cut++ {
				end := boundaryAt(text, e, boundaries, cut)
				if end < e.Offsets[cut-1][1] || end <= firstBoundary {
					continue
				}
				rank := category(text, end)
				if rank <= bestCategory {
					bestCategory = rank
					best = cut
				}
			}
			if best < 0 {
				return nil, errCut
			}
			last = best
			hardEnd = bestCategory == 4
		}
		start := firstBoundary
		if first == 0 {
			start = 0
		}
		end := boundaryAt(text, e, boundaries, last)
		if end <= start || len(spans) > 0 && end <= spans[len(spans)-1].end {
			return nil, errCut
		}
		spans = append(spans, span{start: start, end: end, first: first, last: last, overlap: overlap, hardStart: hardStart, hardEnd: hardEnd})
		if len(spans) > Parameters.MaxSegments {
			return nil, segmentsLimit()
		}
		if last == e.Tokens {
			break
		}
		next := last - Parameters.OverlapTokens
		minimum := next - Parameters.OverlapBacktrack
		for next > minimum && !safeStart(text, boundaryAt(text, e, boundaries, next)) {
			next--
		}
		if next-first < Parameters.MinimumBoundaryTokens-Parameters.OverlapTokens-Parameters.OverlapBacktrack {
			return nil, errCut
		}
		hardStart = !safeStart(text, boundaryAt(text, e, boundaries, next))
		overlap = last - next
		first = next
	}
	return spans, nil
}
