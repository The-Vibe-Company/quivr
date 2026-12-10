package signals

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// shingleSize is the word n-gram length behind the relay signal.
const shingleSize = 5

// FNV-1a, 64 bit, written inline so hashing allocates nothing. The hash is
// fixed by the algorithm, never seeded, so sets are comparable across runs.
const (
	fnvOffset64 = 14695981039346656037
	fnvPrime64  = 1099511628211
)

const asciiNonASCII = 0xFF

// asciiFold maps every byte to its folded ASCII word byte ('a'..'z', '0'..'9'),
// 0 for ASCII separators, or asciiNonASCII for non-ASCII bytes (>= utf8.RuneSelf).
var asciiFold = func() [256]byte {
	var t [256]byte
	for b := '0'; b <= '9'; b++ {
		t[b] = byte(b)
	}
	for b := 'a'; b <= 'z'; b++ {
		t[b] = byte(b)
	}
	for b := 'A'; b <= 'Z'; b++ {
		t[b] = byte(b + ('a' - 'A'))
	}
	for b := utf8.RuneSelf; b < 256; b++ {
		t[b] = asciiNonASCII
	}
	return t
}()

func isWordRune(r rune) bool {
	if uint32(r) < utf8.RuneSelf {
		return asciiFold[r] != 0
	}
	return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r)
}

func isSeparator(r rune) bool { return !isWordRune(r) }

func ligatureReplacement(b0, b1 byte) string {
	switch b0 {
	case 0xC3:
		switch b1 {
		case 0x86, 0xA6: // Æ, æ
			return "ae"
		case 0x9F: // ß
			return "ss"
		}
	case 0xC5:
		if b1 == 0x92 || b1 == 0x93 { // Œ, œ
			return "oe"
		}
	}
	return ""
}

// replaceLigatures replaces œ/Œ -> oe, æ/Æ -> ae, and ß -> ss starting from
// firstNonASCII. It returns s unchanged without allocating when no ligature
// bytes appear. Every matched 2-byte UTF-8 sequence maps to 2 ASCII bytes, so
// the output length is always len(s).
func replaceLigatures(s string, firstNonASCII int) string {
	for i := firstNonASCII; i+1 < len(s); i++ {
		if ligatureReplacement(s[i], s[i+1]) == "" {
			continue
		}
		var sb strings.Builder
		sb.Grow(len(s))
		sb.WriteString(s[:i])
		last := i
		for j := i; j+1 < len(s); {
			if repl := ligatureReplacement(s[j], s[j+1]); repl != "" {
				sb.WriteString(s[last:j])
				sb.WriteString(repl)
				j += 2
				last = j
				continue
			}
			j++
		}
		sb.WriteString(s[last:])
		return sb.String()
	}
	return s
}

func foldRune(r rune) rune {
	if uint32(r) < utf8.RuneSelf {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}
	if r == 'ـ' || unicode.Is(unicode.Mn, r) {
		return -1
	}
	return unicode.ToLower(r)
}

func foldTextUnicode(text string, firstNonASCII int) string {
	return strings.Map(foldRune, norm.NFKD.String(replaceLigatures(text, firstNonASCII)))
}

type asciiTokenSpan struct {
	start, end int
	hasUpper   bool
}

// foldTokens splits text into words after NFKD folding: compatibility forms
// (ﬁ, full-width letters) expand, ligatures open, combining marks (accents,
// Arabic vowel signs) and tatweel drop, and letters lowercase.
func foldTokens(text string) []string {
	var stackSpans [64]asciiTokenSpan
	spans := stackSpans[:0]
	tokStart := -1
	tokUpper := false
	upperBytes := 0
	for i := 0; i < len(text); i++ {
		b := text[i]
		c := asciiFold[b]
		if c == asciiNonASCII {
			return strings.FieldsFunc(foldTextUnicode(text, i), isSeparator)
		}
		if c != 0 {
			if tokStart < 0 {
				tokStart = i
				tokUpper = false
			}
			if c != b {
				tokUpper = true
			}
		} else if tokStart >= 0 {
			spans = append(spans, asciiTokenSpan{start: tokStart, end: i, hasUpper: tokUpper})
			if tokUpper {
				upperBytes += i - tokStart
			}
			tokStart = -1
		}
	}
	if tokStart >= 0 {
		spans = append(spans, asciiTokenSpan{start: tokStart, end: len(text), hasUpper: tokUpper})
		if tokUpper {
			upperBytes += len(text) - tokStart
		}
	}
	if len(spans) == 0 {
		return []string{}
	}
	out := make([]string, len(spans))
	if upperBytes == 0 {
		for i, sp := range spans {
			out[i] = text[sp.start:sp.end]
		}
		return out
	}
	var sb strings.Builder
	sb.Grow(upperBytes)
	for _, sp := range spans {
		if !sp.hasUpper {
			continue
		}
		for j := sp.start; j < sp.end; j++ {
			sb.WriteByte(asciiFold[text[j]])
		}
	}
	lowered := sb.String()
	off := 0
	for i, sp := range spans {
		if !sp.hasUpper {
			out[i] = text[sp.start:sp.end]
			continue
		}
		n := sp.end - sp.start
		out[i] = lowered[off : off+n]
		off += n
	}
	return out
}

func foldText(text string) string {
	firstUpper := -1
	for i := 0; i < len(text); i++ {
		b := text[i]
		if b >= utf8.RuneSelf {
			return foldTextUnicode(text, i)
		}
		if b >= 'A' && b <= 'Z' {
			firstUpper = i
			for j := i + 1; j < len(text); j++ {
				if text[j] >= utf8.RuneSelf {
					return foldTextUnicode(text, j)
				}
			}
			break
		}
	}
	if firstUpper < 0 {
		return text
	}
	if len(text) <= 64 {
		var buf [64]byte
		copy(buf[:firstUpper], text[:firstUpper])
		for i := firstUpper; i < len(text); i++ {
			b := text[i]
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			buf[i] = b
		}
		return string(buf[:len(text)])
	}
	var sb strings.Builder
	sb.Grow(len(text))
	last := 0
	for i := firstUpper; i < len(text); i++ {
		b := text[i]
		if b >= 'A' && b <= 'Z' {
			sb.WriteString(text[last:i])
			sb.WriteByte(b + ('a' - 'A'))
			last = i + 1
		}
	}
	sb.WriteString(text[last:])
	return sb.String()
}

// shingler streams folded tokens from one or more texts into a sliding
// shingleSize-word window and collects their FNV-1a 64-bit hashes without
// concatenating inputs or materializing a token slice.
type shingler struct {
	win   [shingleSize]string
	count int
	out   []uint64
}

func (s *shingler) push(tok string, remBytes int) {
	if s.count < shingleSize {
		s.win[s.count] = tok
		s.count++
		if s.count < shingleSize {
			return
		}
		s.out = make([]uint64, 0, 1+remBytes/5)
	} else {
		copy(s.win[:], s.win[1:])
		s.win[shingleSize-1] = tok
	}
	s.out = append(s.out, hashShingle5(&s.win))
}

func (s *shingler) pushText(text string, tailBytes int) {
	tokStart := -1
	for i := 0; i < len(text); i++ {
		c := asciiFold[text[i]]
		if c == asciiNonASCII {
			resume := i
			if tokStart >= 0 {
				resume = tokStart
			}
			s.pushUnicode(text[resume:], i-resume, tailBytes)
			return
		}
		if c != 0 {
			if tokStart < 0 {
				tokStart = i
			}
		} else if tokStart >= 0 {
			s.push(text[tokStart:i], len(text)-i+tailBytes)
			tokStart = -1
		}
	}
	if tokStart >= 0 {
		s.push(text[tokStart:], tailBytes)
	}
}

func (s *shingler) pushUnicode(text string, firstNonASCII int, tailBytes int) {
	folded := foldTextUnicode(text, firstNonASCII)
	start := -1
	for i, r := range folded {
		if isWordRune(r) {
			if start < 0 {
				start = i
			}
		} else if start >= 0 {
			s.push(folded[start:i], len(folded)-i+tailBytes)
			start = -1
		}
	}
	if start >= 0 {
		s.push(folded[start:], tailBytes)
	}
}

func (s *shingler) finish() []uint64 {
	if s.count == 0 {
		return nil
	}
	if s.count < shingleSize {
		return []uint64{hashShingleSlice(s.win[:s.count])}
	}
	slices.Sort(s.out)
	return slices.Compact(s.out)
}

func hashShingle5(win *[shingleSize]string) uint64 {
	h := uint64(fnvOffset64)
	for j := range shingleSize {
		if j > 0 {
			h = (h ^ ' ') * fnvPrime64
		}
		w := win[j]
		for k := 0; k < len(w); k++ {
			c := w[k]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			h = (h ^ uint64(c)) * fnvPrime64
		}
	}
	return h
}

func hashShingleSlice(words []string) uint64 {
	h := uint64(fnvOffset64)
	for j, w := range words {
		if j > 0 {
			h = (h ^ ' ') * fnvPrime64
		}
		for k := 0; k < len(w); k++ {
			c := w[k]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			h = (h ^ uint64(c)) * fnvPrime64
		}
	}
	return h
}

// shingles returns the sorted, de-duplicated hashes of the word 5-grams of
// title and lead. A text of fewer than five words yields one shingle covering
// all of it, so two identical short texts still match.
func shingles(title, lead string) []uint64 {
	var sh shingler
	sh.pushText(title, len(lead))
	sh.pushText(lead, 0)
	return sh.finish()
}

// quoteMarks lists the balanced quote styles stripped before relay shingling:
// straight double quotes, French guillemets, English curly quotes and the German
// low-high pair (which may close with either curly mark). Single quotes are not
// listed: they double as apostrophes, so they cannot be paired reliably.
var quoteMarks = [...]struct {
	open    rune
	closers string
}{
	{'"', `"`},
	{'«', "»"},
	{'“', "”"},
	{'„', "“”"},
}

const quoteOpeners = "\"«“„"

// stripQuotes replaces every balanced quoted span (see quoteSpans), marks
// included, with one space.
func stripQuotes(text string) string {
	spans := quoteSpans(text)
	if len(spans) == 0 {
		return text
	}
	var out strings.Builder
	out.Grow(len(text))
	last := 0
	for _, sp := range spans {
		out.WriteString(text[last:sp.Start])
		out.WriteByte(' ')
		last = sp.End
	}
	out.WriteString(text[last:])
	return out.String()
}

// quoteSpans returns the byte spans of the balanced quoted spans of text,
// marks included, in text order. An opening mark with no closing mark after it
// is plain text, so a stray quote character never swallows the rest of the
// article. The closer is the next matching mark (spans do not nest), and one
// failed search settles all later openers of the same style, so the scan is
// linear.
func quoteSpans(text string) []Span {
	if !strings.ContainsAny(text, quoteOpeners) {
		return nil
	}
	var spans []Span
	var unclosed [len(quoteMarks)]bool
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		for k := range quoteMarks {
			if r != quoteMarks[k].open || unclosed[k] {
				continue
			}
			rest := text[i+size:]
			j := strings.IndexAny(rest, quoteMarks[k].closers)
			if j < 0 {
				unclosed[k] = true
				break
			}
			_, closeSize := utf8.DecodeRuneInString(rest[j:])
			spans = append(spans, Span{i, i + size + j + closeSize})
			size += j + closeSize
			break
		}
		i += size
	}
	return spans
}

// relayShingles is the shingle set behind the relay signal. With strip set it
// leaves out quoted spans (c5q), so two outlets that quote the same statement
// in their own words do not read as a relay. A text made only of quotes keeps
// its quotes: with nothing else to compare, dropping them would hide a copy.
func relayShingles(title, lead string, strip bool) []uint64 {
	if strip {
		if set := shingles(stripQuotes(title), stripQuotes(lead)); set != nil {
			return set
		}
	}
	return shingles(title, lead)
}

// sentenceCoverage is the directional share of in's sentences whose best cosine
// against any sentence of old reaches tau (cov at tau). A sentence with an
// empty, zero or mismatched vector is never covered but still counts in the
// denominator. It is 0 when either side has no sentences. The result depends
// only on the two sets, not on the order of their sentences.
func sentenceCoverage(in, old [][]float32, tau float64) float64 {
	if len(in) == 0 || len(old) == 0 {
		return 0
	}
	oldNorms := make([]float64, len(old))
	for j, v := range old {
		oldNorms[j] = vecNorm(v)
	}
	covered := 0
	for _, s := range in {
		sNorm := vecNorm(s)
		if sNorm == 0 {
			continue
		}
		for j, o := range old {
			if oldNorms[j] != 0 && len(o) == len(s) && cosineNorms(s, sNorm, o, oldNorms[j]) >= tau {
				covered++
				break
			}
		}
	}
	return float64(covered) / float64(len(in))
}

// intersectCount counts the common elements of two sorted, de-duplicated sets.
func intersectCount(a, b []uint64) int {
	n := 0
	for i, j := 0, 0; i < len(a) && j < len(b); {
		switch {
		case a[i] < b[j]:
			i++
		case a[i] > b[j]:
			j++
		default:
			n++
			i++
			j++
		}
	}
	return n
}

// containment is the directional share |new ∩ old| / |new|: how much of the new
// record's text already exists in the old one. It is 0 for an empty new set.
func containment(newSet, oldSet []uint64) float64 {
	if len(newSet) == 0 {
		return 0
	}
	return float64(intersectCount(newSet, oldSet)) / float64(len(newSet))
}

// anchorSet holds the anchors of one record. base has the capitalized tokens
// (two letters or more, so "NATO" and "Paris" count, "A" does not) and the
// numbers (any token holding a digit); numbers keep their digits only in ASCII
// form, so Arabic-Indic and ASCII digits agree. arabic has the Arabic content
// words in their arabicKey form. Both are sorted and de-duplicated.
type anchorSet struct {
	base, arabic []uint64
}

// anchors collects the anchorSet of title and lead.
func anchors(title, lead string) anchorSet {
	var out anchorSet
	collect := func(text string) {
		for _, tok := range strings.FieldsFunc(text, isSeparator) {
			first, _ := utf8.DecodeRuneInString(tok)
			switch {
			case hasDigit(tok):
				out.base = append(out.base, hashString(asciiDigits(foldText(tok))))
			case unicode.IsUpper(first) && utf8.RuneCountInString(tok) >= 2:
				out.base = append(out.base, hashString(foldText(tok)))
			case isArabicRune(first):
				if key := arabicKey(tok); key != "" {
					out.arabic = append(out.arabic, hashString(key))
				}
			}
		}
	}
	collect(title)
	collect(lead)
	slices.Sort(out.base)
	slices.Sort(out.arabic)
	out.base, out.arabic = slices.Compact(out.base), slices.Compact(out.arabic)
	return out
}

// anchorOverlap is the Jaccard index of two anchor sets, and false when they
// cannot be compared. Arabic words take part only when both sides have some:
// an Arabic record against a Latin-script one is compared on numbers and
// capitalized tokens alone, exactly as if Arabic had no anchors, so its
// untranslated words never dilute the overlap.
func anchorOverlap(a, b anchorSet) (float64, bool) {
	if len(a.arabic) > 0 && len(b.arabic) > 0 {
		inter := intersectCount(a.base, b.base) + intersectCount(a.arabic, b.arabic)
		union := len(a.base) + len(b.base) + len(a.arabic) + len(b.arabic) - inter
		return float64(inter) / float64(union), true
	}
	if len(a.base) == 0 || len(b.base) == 0 {
		return 0, false
	}
	return jaccard(a.base, b.base), true
}

func hasDigit(s string) bool {
	return strings.ContainsFunc(s, unicode.IsDigit)
}

// asciiDigits maps Arabic-Indic (U+0660..) and Extended Arabic-Indic
// (U+06F0..) digits to ASCII. Other scripts' digits are left unchanged.
func asciiDigits(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= '٠' && r <= '٩':
			return '0' + (r - '٠')
		case r >= '۰' && r <= '۹':
			return '0' + (r - '۰')
		}
		return r
	}, s)
}

func hashString(s string) uint64 {
	h := uint64(fnvOffset64)
	for i := 0; i < len(s); i++ {
		h = (h ^ uint64(s[i])) * fnvPrime64
	}
	return h
}

// jaccard is |a ∩ b| / |a ∪ b| over sorted, de-duplicated sets; 0 when both
// are empty.
func jaccard(a, b []uint64) float64 {
	inter := intersectCount(a, b)
	union := len(a) + len(b) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}
