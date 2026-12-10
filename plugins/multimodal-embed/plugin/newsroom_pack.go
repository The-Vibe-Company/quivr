package plugin

import (
	"bytes"
	"context"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	// Generic wire dateline: uppercase city/date + agency parenthetical + dash, e.g. "PARIS (Agency) - ", "ČESKÝ KRUMLOV (Wire) — "
	// Kept compiled for callers outside newsroom_pack.go (e.g. image caption normalization).
	reWireDateline = regexp.MustCompile(`^[\p{Lu}0-9][\p{Lu}0-9\s,'-]{1,35}\s*\([^)]{2,25}\)\s*[-–—]\s*`)

	bytesCloseBracketParen = []byte("](")
	bytesSchemeSep         = []byte("://")
	bytesEmptyParens       = []byte("()")
	bytesTripleNewline     = []byte("\n\n\n")
)

// isRE2Space matches Go regexp's ASCII \s class: [\t\n\f\r ].
func isRE2Space(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f'
}

// normalizeWireText removes generic wire datelines, trailing desk signatures,
// and CMS/Markdown formatting noise from body text sent to the embedding model
// while leaving canonical stored source offsets untouched.
func normalizeWireText(raw string) string {
	return normalizeEditorialText(raw, true)
}

func normalizeEditorialText(raw string, stripDateline bool) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return raw
	}
	if stripDateline {
		s = stripWireDateline(s)
	}
	if !needsEditorialRewrite(s) {
		s = s[:trailingCreditCut(s)]
		s = strings.TrimSpace(s)
		if s == "" {
			return raw
		}
		return s
	}
	buf := []byte(s)
	buf = stripMarkdownLinksInPlace(buf)
	buf = stripBareURLsInPlace(buf)
	buf = stripMarkdownHeadingsInPlace(buf)
	buf = stripMarkdownBlockquotesInPlace(buf)
	buf = stripMarkdownEmphasisInPlace(buf)
	buf = buf[:trailingCreditCut(buf)]
	// Clean up stray empty parentheses left after bare URL removal (e.g. "()").
	buf = stripEmptyParensInPlace(buf)
	buf = collapseMultiSpacesInPlace(buf)
	buf = collapseMultiNewlinesInPlace(buf)
	buf = bytes.TrimSpace(buf)
	if len(buf) == 0 {
		return raw
	}
	return string(buf)
}

// stripWireDateline matches ^[\p{Lu}0-9][\p{Lu}0-9\s,'-]{1,35}\s*\([^)]{2,25}\)\s*[-–—]\s*
// directly over UTF-8 bytes without invoking regexp.
func stripWireDateline(s string) string {
	n := len(s)
	if n < 7 {
		return s
	}
	var i int
	if b := s[0]; b < utf8.RuneSelf {
		if !((b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')) {
			return s
		}
		i = 1
	} else {
		r, sz := utf8.DecodeRuneInString(s)
		if !unicode.Is(unicode.Lu, r) {
			return s
		}
		i = sz
	}

	count := 0
	for i < n && count < 35 {
		if b := s[i]; b < utf8.RuneSelf {
			if !((b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') ||
				isRE2Space(b) || b == ',' || b == '\'' || b == '-') {
				break
			}
			i++
		} else {
			r, sz := utf8.DecodeRuneInString(s[i:])
			if !unicode.Is(unicode.Lu, r) {
				break
			}
			i += sz
		}
		count++
	}
	if count == 0 {
		return s
	}
	for i < n && isRE2Space(s[i]) {
		i++
	}
	if i >= n || s[i] != '(' {
		return s
	}
	i++
	parenRunes := 0
	for i < n && s[i] != ')' {
		if parenRunes >= 25 {
			return s
		}
		if s[i] < utf8.RuneSelf {
			i++
		} else {
			_, sz := utf8.DecodeRuneInString(s[i:])
			i += sz
		}
		parenRunes++
	}
	if i >= n || s[i] != ')' || parenRunes < 2 {
		return s
	}
	i++
	for i < n && isRE2Space(s[i]) {
		i++
	}
	if i >= n {
		return s
	}
	if s[i] == '-' {
		i++
	} else if i+3 <= n && s[i] == 0xe2 && s[i+1] == 0x80 && (s[i+2] == 0x93 || s[i+2] == 0x94) {
		// U+2013 EN DASH (–) or U+2014 EM DASH (—)
		i += 3
	} else {
		return s
	}
	for i < n && isRE2Space(s[i]) {
		i++
	}
	return s[i:]
}

func hasLineStartByte(s string, target byte) bool {
	if len(s) == 0 {
		return false
	}
	if s[0] == target {
		return true
	}
	i := 0
	for {
		nl := strings.IndexByte(s[i:], '\n')
		if nl < 0 {
			return false
		}
		next := i + nl + 1
		if next >= len(s) {
			return false
		}
		if s[next] == target {
			return true
		}
		i = next
	}
}

func hasMultiSpace(s string) bool {
	n := len(s)
	for i := 0; i+1 < n; {
		b1 := s[i+1]
		if b1 != ' ' && b1 != '\t' {
			i += 2
			continue
		}
		if s[i] == ' ' || s[i] == '\t' {
			return true
		}
		i++
	}
	return false
}

func needsEditorialRewrite(s string) bool {
	if strings.Index(s, "://") >= 0 {
		return true
	}
	if strings.IndexByte(s, '*') >= 0 {
		return true
	}
	if strings.IndexByte(s, '#') >= 0 && hasLineStartByte(s, '#') {
		return true
	}
	if strings.IndexByte(s, '>') >= 0 && hasLineStartByte(s, '>') {
		return true
	}
	if strings.Index(s, "()") >= 0 {
		return true
	}
	if strings.Index(s, "\n\n\n") >= 0 {
		return true
	}
	return hasMultiSpace(s)
}

func hasHTTPPrefix(b []byte) bool {
	if len(b) < 7 || b[0] != 'h' || b[1] != 't' || b[2] != 't' || b[3] != 'p' {
		return false
	}
	if b[4] == ':' {
		return b[5] == '/' && b[6] == '/'
	}
	return b[4] == 's' && len(b) >= 8 && b[5] == ':' && b[6] == '/' && b[7] == '/'
}

// stripMarkdownLinksInPlace replaces \[([^\]]+)\]\(https?://[^)\s]+\) with $1 in place.
func stripMarkdownLinksInPlace(buf []byte) []byte {
	if bytes.IndexByte(buf, '[') < 0 || bytes.Index(buf, bytesCloseBracketParen) < 0 {
		return buf
	}
	n := len(buf)
	w := 0
	lastCopied := 0
	i := 0
	for i < n {
		rel := bytes.IndexByte(buf[i:], '[')
		if rel < 0 {
			break
		}
		start := i + rel
		closeRel := bytes.IndexByte(buf[start+1:], ']')
		if closeRel < 0 {
			break
		}
		closeBracket := start + 1 + closeRel
		if closeRel == 0 || closeBracket+1 >= n || buf[closeBracket+1] != '(' {
			i = closeBracket + 1
			continue
		}
		urlStart := closeBracket + 2
		if !hasHTTPPrefix(buf[urlStart:]) {
			i = closeBracket + 1
			continue
		}
		if buf[urlStart+4] == 's' {
			urlStart += 8
		} else {
			urlStart += 7
		}
		urlEnd := urlStart
		for urlEnd < n && buf[urlEnd] != ')' && !isRE2Space(buf[urlEnd]) {
			urlEnd++
		}
		if urlEnd == urlStart || urlEnd >= n || buf[urlEnd] != ')' {
			i = closeBracket + 1
			continue
		}
		if w != lastCopied {
			copy(buf[w:], buf[lastCopied:start])
		}
		w += start - lastCopied
		copy(buf[w:], buf[start+1:closeBracket])
		w += closeBracket - (start + 1)
		lastCopied = urlEnd + 1
		i = urlEnd + 1
	}
	if lastCopied == 0 {
		return buf
	}
	if lastCopied < n {
		copy(buf[w:], buf[lastCopied:n])
		w += n - lastCopied
	}
	return buf[:w]
}

// stripBareURLsInPlace removes https?://\S+ in place.
func stripBareURLsInPlace(buf []byte) []byte {
	if bytes.Index(buf, bytesSchemeSep) < 0 {
		return buf
	}
	n := len(buf)
	w := 0
	lastCopied := 0
	i := 0
	for i < n {
		rel := bytes.Index(buf[i:], bytesSchemeSep)
		if rel < 0 {
			break
		}
		sep := i + rel
		start := -1
		if sep >= lastCopied+5 && buf[sep-5] == 'h' && buf[sep-4] == 't' && buf[sep-3] == 't' && buf[sep-2] == 'p' && buf[sep-1] == 's' {
			start = sep - 5
		} else if sep >= lastCopied+4 && buf[sep-4] == 'h' && buf[sep-3] == 't' && buf[sep-2] == 't' && buf[sep-1] == 'p' {
			start = sep - 4
		}
		after := sep + 3
		if start < 0 || after >= n || isRE2Space(buf[after]) {
			i = after
			continue
		}
		end := after + 1
		for end < n && !isRE2Space(buf[end]) {
			end++
		}
		if w != lastCopied {
			copy(buf[w:], buf[lastCopied:start])
		}
		w += start - lastCopied
		lastCopied = end
		i = end
	}
	if lastCopied == 0 {
		return buf
	}
	if lastCopied < n {
		copy(buf[w:], buf[lastCopied:n])
		w += n - lastCopied
	}
	return buf[:w]
}

// stripMarkdownHeadingsInPlace removes (?m)^#{1,6}\s+ in place.
func stripMarkdownHeadingsInPlace(buf []byte) []byte {
	if bytes.IndexByte(buf, '#') < 0 {
		return buf
	}
	n := len(buf)
	w := 0
	lastCopied := 0
	i := 0
	for i < n {
		if buf[i] == '#' {
			j := i + 1
			for j < n && buf[j] == '#' {
				j++
			}
			if j-i <= 6 && j < n && isRE2Space(buf[j]) {
				k := j + 1
				for k < n && isRE2Space(buf[k]) {
					k++
				}
				endedWithNewline := buf[k-1] == '\n'
				if w != lastCopied {
					copy(buf[w:], buf[lastCopied:i])
				}
				w += i - lastCopied
				lastCopied = k
				i = k
				if endedWithNewline {
					continue
				}
				if i >= n {
					break
				}
			}
		}
		nl := bytes.IndexByte(buf[i:], '\n')
		if nl < 0 {
			break
		}
		i += nl + 1
	}
	if lastCopied == 0 {
		return buf
	}
	if lastCopied < n {
		copy(buf[w:], buf[lastCopied:n])
		w += n - lastCopied
	}
	return buf[:w]
}

// stripMarkdownBlockquotesInPlace removes (?m)^>\s+ in place.
func stripMarkdownBlockquotesInPlace(buf []byte) []byte {
	if bytes.IndexByte(buf, '>') < 0 {
		return buf
	}
	n := len(buf)
	w := 0
	lastCopied := 0
	i := 0
	for i < n {
		if buf[i] == '>' && i+1 < n && isRE2Space(buf[i+1]) {
			k := i + 2
			for k < n && isRE2Space(buf[k]) {
				k++
			}
			endedWithNewline := buf[k-1] == '\n'
			if w != lastCopied {
				copy(buf[w:], buf[lastCopied:i])
			}
			w += i - lastCopied
			lastCopied = k
			i = k
			if endedWithNewline {
				continue
			}
			if i >= n {
				break
			}
		}
		nl := bytes.IndexByte(buf[i:], '\n')
		if nl < 0 {
			break
		}
		i += nl + 1
	}
	if lastCopied == 0 {
		return buf
	}
	if lastCopied < n {
		copy(buf[w:], buf[lastCopied:n])
		w += n - lastCopied
	}
	return buf[:w]
}

// stripMarkdownEmphasisInPlace replaces \*{1,3}([^*\n]+)\*{1,3} with $1 in place.
func stripMarkdownEmphasisInPlace(buf []byte) []byte {
	if bytes.IndexByte(buf, '*') < 0 {
		return buf
	}
	n := len(buf)
	w := 0
	lastCopied := 0
	i := 0
	for i < n {
		rel := bytes.IndexByte(buf[i:], '*')
		if rel < 0 {
			break
		}
		runStart := i + rel
		runEnd := runStart + 1
		for runEnd < n && buf[runEnd] == '*' {
			runEnd++
		}
		openStart := runStart
		if runEnd-runStart > 3 {
			openStart = runEnd - 3
		}
		contentEnd := runEnd
		for contentEnd < n && buf[contentEnd] != '*' && buf[contentEnd] != '\n' {
			contentEnd++
		}
		if contentEnd == runEnd || contentEnd >= n || buf[contentEnd] != '*' {
			i = contentEnd
			if i < n && buf[i] == '\n' {
				i++
			}
			continue
		}
		closeEnd := contentEnd + 1
		for closeEnd < n && closeEnd-contentEnd < 3 && buf[closeEnd] == '*' {
			closeEnd++
		}
		if w != lastCopied {
			copy(buf[w:], buf[lastCopied:openStart])
		}
		w += openStart - lastCopied
		copy(buf[w:], buf[runEnd:contentEnd])
		w += contentEnd - runEnd
		lastCopied = closeEnd
		i = closeEnd
	}
	if lastCopied == 0 {
		return buf
	}
	if lastCopied < n {
		copy(buf[w:], buf[lastCopied:n])
		w += n - lastCopied
	}
	return buf[:w]
}

// trailingCreditCut returns the length after stripping (?:\r?\n)[ \t]*[a-z]{2,4}/[a-z]{2,4}(?:/[a-z]{2,4})?[ \t]*$.
func trailingCreditCut[S ~string | ~[]byte](s S) int {
	n := len(s)
	i := n
	for i > 0 && (s[i-1] == ' ' || s[i-1] == '\t') {
		i--
	}
	end := i
	for i > 0 && s[i-1] >= 'a' && s[i-1] <= 'z' {
		i--
	}
	if l := end - i; l < 2 || l > 4 {
		return n
	}
	if i == 0 || s[i-1] != '/' {
		return n
	}
	i--
	end = i
	for i > 0 && s[i-1] >= 'a' && s[i-1] <= 'z' {
		i--
	}
	if l := end - i; l < 2 || l > 4 {
		return n
	}
	if i > 0 && s[i-1] == '/' {
		i--
		end = i
		for i > 0 && s[i-1] >= 'a' && s[i-1] <= 'z' {
			i--
		}
		if l := end - i; l < 2 || l > 4 {
			return n
		}
	}
	for i > 0 && (s[i-1] == ' ' || s[i-1] == '\t') {
		i--
	}
	if i == 0 || s[i-1] != '\n' {
		return n
	}
	i--
	if i > 0 && s[i-1] == '\r' {
		i--
	}
	return i
}

// stripEmptyParensInPlace removes all non-overlapping occurrences of "()" in place.
func stripEmptyParensInPlace(buf []byte) []byte {
	rel := bytes.Index(buf, bytesEmptyParens)
	if rel < 0 {
		return buf
	}
	n := len(buf)
	w := rel
	i := rel + 2
	for i < n {
		next := bytes.Index(buf[i:], bytesEmptyParens)
		if next < 0 {
			copy(buf[w:], buf[i:n])
			w += n - i
			break
		}
		if next > 0 {
			copy(buf[w:], buf[i:i+next])
			w += next
		}
		i += next + 2
	}
	return buf[:w]
}

// collapseMultiSpacesInPlace replaces [ \t]{2,} with a single ASCII space in place.
func collapseMultiSpacesInPlace(buf []byte) []byte {
	n := len(buf)
	i := 0
	for i+1 < n {
		b1 := buf[i+1]
		if b1 != ' ' && b1 != '\t' {
			i += 2
			continue
		}
		if buf[i] == ' ' || buf[i] == '\t' {
			break
		}
		i++
	}
	if i+1 >= n {
		return buf
	}
	w := i
	for i < n {
		b := buf[i]
		if (b == ' ' || b == '\t') && i+1 < n && (buf[i+1] == ' ' || buf[i+1] == '\t') {
			buf[w] = ' '
			w++
			i += 2
			for i < n && (buf[i] == ' ' || buf[i] == '\t') {
				i++
			}
			continue
		}
		buf[w] = b
		w++
		i++
	}
	return buf[:w]
}

// collapseMultiNewlinesInPlace replaces \n{3,} with "\n\n" in place.
func collapseMultiNewlinesInPlace(buf []byte) []byte {
	rel := bytes.Index(buf, bytesTripleNewline)
	if rel < 0 {
		return buf
	}
	n := len(buf)
	w := rel + 2
	i := rel + 3
	for i < n && buf[i] == '\n' {
		i++
	}
	for i < n {
		next := bytes.Index(buf[i:], bytesTripleNewline)
		if next < 0 {
			copy(buf[w:], buf[i:n])
			w += n - i
			break
		}
		copy(buf[w:], buf[i:i+next+2])
		w += next + 2
		i += next + 3
		for i < n && buf[i] == '\n' {
			i++
		}
	}
	return buf[:w]
}

func isSentenceTerminator(r rune) bool {
	if r < utf8.RuneSelf {
		return r == '.' || r == '!' || r == '?'
	}
	return r == '。' || r == '！' || r == '？'
}

func isSpaceRune(r rune) bool {
	if r < utf8.RuneSelf {
		return r == ' ' || (r >= '\t' && r <= '\r')
	}
	return unicode.IsSpace(r)
}

// extractLeadSentence returns the opening sentence (or first paragraph capped
// at ~280 runes) of a document body for zero-LLM contextual chunk anchoring.
func extractLeadSentence(body string) string {
	s := strings.TrimSpace(body)
	if s == "" {
		return ""
	}
	if idx := strings.Index(s, "\n\n"); idx > 0 {
		s = strings.TrimSpace(s[:idx])
	}
	const (
		minSentenceRunes = 40
		minSnapRunes     = 120
		maxRunes         = 280
	)
	n := len(s)
	bytePos := 0
	lastSpaceCut := 0
	for runeIdx := 0; runeIdx < maxRunes && bytePos < n; runeIdx++ {
		var r rune
		var sz int
		if b := s[bytePos]; b < utf8.RuneSelf {
			r = rune(b)
			sz = 1
		} else {
			r, sz = utf8.DecodeRuneInString(s[bytePos:])
		}
		nextPos := bytePos + sz
		if runeIdx >= minSentenceRunes && isSentenceTerminator(r) {
			if nextPos == n {
				return strings.TrimSpace(s[:nextPos])
			}
			var nextR rune
			if nb := s[nextPos]; nb < utf8.RuneSelf {
				nextR = rune(nb)
			} else {
				nextR, _ = utf8.DecodeRuneInString(s[nextPos:])
			}
			if isSpaceRune(nextR) {
				return strings.TrimSpace(s[:nextPos])
			}
		}
		if runeIdx >= minSnapRunes && isSpaceRune(r) {
			lastSpaceCut = nextPos
		}
		bytePos = nextPos
	}
	if bytePos == n {
		return s
	}
	// Snap back to last whitespace before maxRunes; fall back to maxRunes if
	// no whitespace appears in the tail window.
	if lastSpaceCut > 0 {
		return strings.TrimSpace(s[:lastSpaceCut])
	}
	return strings.TrimSpace(s[:bytePos])
}

// buildAnchoredInput formats the embedding model input for one passage,
// applying optional wire-text normalization and zero-LLM contextual anchoring.
func (c configuration) buildAnchoredInput(title, leadSentence, body string, isLeadChunk bool) string {
	t := title
	b := body
	lead := leadSentence
	if c.NormalizeWireText {
		if t != "" {
			t = normalizeEditorialText(t, false)
		}
		if b != "" {
			b = normalizeWireText(b)
		}
		if lead != "" {
			lead = normalizeWireText(lead)
		}
	}
	inlineTitle := c.TitleSource == "inline"
	switch c.ContextualAnchor {
	case "title_in_text":
		if !inlineTitle && t != "" && b != "" {
			b = t + sourceSeparator + b
		}
	case "title_lead_text":
		if !isLeadChunk && lead != "" && b != "" {
			if !inlineTitle && t != "" {
				b = t + " — " + lead + sourceSeparator + b
			} else {
				b = lead + sourceSeparator + b
			}
		} else if !inlineTitle && t != "" && b != "" {
			b = t + sourceSeparator + b
		}
	case "title_lead_slot":
		if !isLeadChunk && t != "" && lead != "" {
			t = t + " — " + lead
		} else if !isLeadChunk && t == "" && lead != "" {
			t = lead
		}
	}
	return c.documentInput(t, b)
}

// trailingOverlapUnits selects trailing paragraph units (or a snapped suffix of
// the final paragraph) from prevGroup totaling at most overlapTokens, preserving
// exact rune offsets in the source Part.
func trailingOverlapUnits(ctx context.Context, t tokenCounter, prevGroup []paragraph, overlapTokens int) ([]paragraph, error) {
	if overlapTokens <= 0 || len(prevGroup) == 0 {
		return nil, nil
	}
	lastRun := prevGroup[len(prevGroup)-1].run
	var selected []paragraph
	for i := len(prevGroup) - 1; i >= 0; i-- {
		u := prevGroup[i]
		if u.run != lastRun {
			break
		}
		candidate := append([]paragraph{u}, selected...)
		e, err := encodeOne(ctx, t, paragraphText(candidate), false)
		if err != nil {
			return nil, err
		}
		if e.Tokens <= overlapTokens {
			selected = candidate
			continue
		}
		// If nothing has been selected yet and the final paragraph alone exceeds
		// overlapTokens, extract a snapped trailing suffix of <= overlapTokens.
		if len(selected) == 0 {
			suffix := trailingParagraphSuffixFromEncoding(u, e, overlapTokens)
			if suffix != nil {
				selected = []paragraph{*suffix}
			}
		}
		break
	}
	return selected, nil
}

// trailingParagraphSuffixFromEncoding slices the last <= overlapTokens runes of p
// using an existing token encoding, snapping forward to a sentence or word boundary.
func trailingParagraphSuffixFromEncoding(p paragraph, e tokenEncoding, overlapTokens int) *paragraph {
	if e.Tokens <= overlapTokens {
		cp := p
		return &cp
	}
	if e.Tokens < 2 || len(e.Offsets) != e.Tokens {
		return nil
	}
	startTok := e.Tokens - overlapTokens
	if startTok <= 0 || startTok >= e.Tokens {
		return nil
	}
	runeStart := e.Offsets[startTok][0]
	runes := []rune(p.text)
	if runeStart <= 0 || runeStart >= len(runes) {
		return nil
	}
	// Snap forward up to half the suffix length to the first sentence boundary,
	// falling back to the first word boundary so overlap stays close to target.
	maxSnap := runeStart + (len(runes)-runeStart)/2
	snapped := runeStart
	firstWord := 0
	for k := runeStart; k < maxSnap; k++ {
		if k > 0 && unicode.IsSpace(runes[k-1]) && !unicode.IsSpace(runes[k]) {
			if firstWord == 0 {
				firstWord = k
			}
			if k >= 2 && strings.ContainsRune(".!?。！？", runes[k-2]) {
				snapped = k
				break
			}
		}
	}
	if snapped == runeStart && firstWord > 0 {
		snapped = firstWord
	}
	if snapped <= 0 || snapped >= len(runes) {
		return nil
	}
	tail := string(runes[snapped:])
	if strings.TrimSpace(tail) == "" || utf8.RuneCountInString(tail) == 0 {
		return nil
	}
	out := paragraph{
		key:   p.key,
		start: p.start + snapped,
		end:   p.end,
		text:  tail,
		run:   p.run,
	}
	return &out
}
