package plugin

import (
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// structuredSeparators are generic punctuation delimiters separating a headline
// or subject phrase from an elaborative question/clause in newsroom queries.
var structuredSeparators = []string{"\n", " — ", " – ", " | ", " -- "}

// genericQueryPrefixes are strictly domain-neutral French and English
// interrogative and meta-search framing prefixes stripped when constructing
// focused query views. Ordered longest-first so multi-word prefixes match
// before single-word prefixes.
var genericQueryPrefixes = []string{
	// French meta-search and interrogative prefixes
	"trouver les articles concernant ",
	"trouver les depeches concernant ",
	"rechercher les articles concernant ",
	"rechercher les depeches concernant ",
	"chercher les articles concernant ",
	"trouver des articles sur ",
	"trouver les articles sur ",
	"trouver les depeches sur ",
	"rechercher des articles sur ",
	"rechercher les articles sur ",
	"quels articles parlent de ",
	"quels articles parlent du ",
	"quels articles parlent des ",
	"quels articles portent sur ",
	"quels articles concernent ",
	"quelles depeches parlent de ",
	"quelles depeches parlent du ",
	"quelles depeches parlent des ",
	"quelles depeches portent sur ",
	"quelles depeches concernent ",
	"quels documents portent sur ",
	"quels documents concernent ",
	"articles concernant ",
	"depeches concernant ",
	"articles portant sur ",
	"depeches portant sur ",
	"articles sur ",
	"depeches sur ",
	"informations sur ",
	"quelles sont les ",
	"quels sont les ",
	"quelle est la ",
	"quelle est l'",
	"quel est le ",
	"quel est l'",
	"qu'est-ce que ",
	"qu'est-ce qui ",
	"qu'est ce que ",
	"qu'est ce qui ",
	"est-ce que ",
	"est-ce qu'",
	"y a-t-il ",
	"comment se ",
	"comment ",
	"pourquoi ",
	"combien ",
	"quand ",
	"quelles ",
	"quels ",
	"quelle ",
	"quel ",
	// English meta-search and interrogative prefixes
	"find articles about ",
	"search articles about ",
	"which articles discuss ",
	"which articles cover ",
	"which articles mention ",
	"which documents about ",
	"what are the ",
	"what is the ",
	"what were the ",
	"what was the ",
	"how does the ",
	"how did the ",
	"how have the ",
	"how has the ",
	"why did the ",
	"why does the ",
	"how does ",
	"how did ",
	"how have ",
	"how has ",
	"why did ",
	"why does ",
	"when did ",
	"where did ",
	"what ",
	"which ",
	"how ",
	"why ",
	"who ",
}

var leadingArticles = []string{"les ", "des ", "la ", "le ", "du ", "l'", "d'", "the "}

// splitQueryClauses splits a structured query into (subject, question, true)
// along standard headline/clause delimiters.
func splitQueryClauses(query string) (string, string, bool) {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return "", "", false
	}
	for _, sep := range structuredSeparators {
		if idx := strings.Index(trimmed, sep); idx > 0 {
			left := strings.TrimSpace(trimmed[:idx])
			right := strings.TrimSpace(trimmed[idx+len(sep):])
			if left != "" && right != "" {
				return left, right, true
			}
		}
	}
	return "", "", false
}

// foldWithOffsets folds raw once into a lowercase, diacritic-free string (with
// curly apostrophes normalized to '\”) and returns byteEnd[i] = byte offset in
// raw immediately after the character that emitted folded byte i. NFD-safe.
func foldWithOffsets(raw string) (string, []int) {
	var b strings.Builder
	b.Grow(len(raw))
	byteEnd := make([]int, 0, len(raw))

	for pos := 0; pos < len(raw); {
		r, sz := utf8.DecodeRuneInString(raw[pos:])
		nextPos := pos + sz
		// Consume any trailing combining marks attached to this base rune (NFD input).
		for nextPos < len(raw) {
			nr, nsz := utf8.DecodeRuneInString(raw[nextPos:])
			if !unicode.Is(unicode.Mn, nr) {
				break
			}
			nextPos += nsz
		}
		if unicode.Is(unicode.Mn, r) {
			pos = nextPos
			continue
		}
		if r == '’' {
			r = '\''
		}
		if r < utf8.RuneSelf {
			if r >= 'A' && r <= 'Z' {
				r += 'a' - 'A'
			}
			b.WriteByte(byte(r))
			byteEnd = append(byteEnd, nextPos)
		} else if r < latinFoldLimit && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
			b.WriteString(latinFoldTable()[r-utf8.RuneSelf])
			for b.Len() > len(byteEnd) {
				byteEnd = append(byteEnd, nextPos)
			}
		} else if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteString(foldLetterRune(r))
			for b.Len() > len(byteEnd) {
				byteEnd = append(byteEnd, nextPos)
			}
		} else {
			b.WriteRune(r)
			for b.Len() > len(byteEnd) {
				byteEnd = append(byteEnd, nextPos)
			}
		}
		pos = nextPos
	}
	return b.String(), byteEnd
}

// foldLetterRune folds one letter/digit rune: lowercase, expand ligatures,
// NFD-decompose and drop combining marks.
func foldLetterRune(r rune) string {
	folded := ligatures.Replace(strings.ToLower(string(r)))
	var b strings.Builder
	for _, fr := range norm.NFD.String(folded) {
		if !unicode.Is(unicode.Mn, fr) {
			b.WriteRune(fr)
		}
	}
	return b.String()
}

// latinFoldLimit bounds the memoized fold table: Latin-1 Supplement and Latin
// Extended-A/B cover the accented letters of French and English newsroom text.
const latinFoldLimit = 0x250

// latinFoldTable memoizes foldLetterRune for letters/digits in
// [utf8.RuneSelf, latinFoldLimit); entries for other runes are unused.
var latinFoldTable = sync.OnceValue(func() *[latinFoldLimit - utf8.RuneSelf]string {
	var t [latinFoldLimit - utf8.RuneSelf]string
	for r := rune(utf8.RuneSelf); r < latinFoldLimit; r++ {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			t[r-utf8.RuneSelf] = foldLetterRune(r)
		}
	}
	return &t
})

// stripQueryBoilerplate removes generic French/English interrogative and
// meta-search framing prefixes and trailing question punctuation while
// preserving original casing of entities and topical terms.
//
// The text is folded once; every stripped prefix leaves a suffix starting on a
// fold-cluster boundary, so the suffix's fold is a window of the original fold
// (folding is per base rune + trailing combining marks, context-free). Only
// when TrimSpace stops on a combining mark (detached from its whitespace base)
// is the window refolded, matching the legacy per-pass refold exactly.
func stripQueryBoilerplate(text string) string {
	s := strings.TrimSpace(text)
	if s == "" {
		return ""
	}
	s = strings.TrimRight(s, " \t\r\n?!.")
	w := newFoldWindow(s)
	for pass := 0; pass < 2; pass++ {
		if !w.stripFirst(genericQueryPrefixes) {
			break
		}
	}
	w.stripFirst(leadingArticles)
	s = strings.Trim(w.text(), " \t\r\n?!.:;-–—")
	if s == "" {
		return strings.TrimSpace(text)
	}
	return s
}

// foldWindow tracks the current boilerplate-stripped view raw[start:end] and
// its fold folded[fStart:fEnd]; byteEnd holds absolute offsets into raw.
type foldWindow struct {
	raw          string
	folded       string
	byteEnd      []int
	start, end   int
	fStart, fEnd int
}

func newFoldWindow(raw string) *foldWindow {
	folded, byteEnd := foldWithOffsets(raw)
	return &foldWindow{raw: raw, folded: folded, byteEnd: byteEnd, end: len(raw), fEnd: len(folded)}
}

func (w *foldWindow) text() string { return w.raw[w.start:w.end] }

// stripFirst strips the first prefix in prefixes matching the folded window
// when at least two content tokens remain, reporting whether it stripped.
func (w *foldWindow) stripFirst(prefixes []string) bool {
	folded := w.folded[w.fStart:w.fEnd]
	n := w.fEnd - w.fStart
	for _, pref := range prefixes {
		if len(pref) > 0 && len(pref) <= n && strings.HasPrefix(folded, pref) {
			cut := w.byteEnd[w.fStart+len(pref)-1]
			// strings.TrimSpace(sub) == TrimRightFunc(TrimLeftFunc(sub, IsSpace), IsSpace).
			sub := w.raw[cut:w.end]
			lead := len(sub) - len(strings.TrimLeftFunc(sub, unicode.IsSpace))
			rest := strings.TrimRightFunc(sub[lead:], unicode.IsSpace)
			if len(tokenizeContent(rest)) >= 2 {
				w.reslice(cut+lead, cut+lead+len(rest))
				return true
			}
		}
	}
	return false
}

// reslice narrows the window to raw[newStart:newEnd], a whitespace-trimmed
// suffix of the window.
func (w *foldWindow) reslice(newStart, newEnd int) {
	if r, _ := utf8.DecodeRuneInString(w.raw[newStart:newEnd]); newStart < newEnd && unicode.Is(unicode.Mn, r) {
		// Detached combining mark: not a fold-cluster boundary, refold.
		rest := w.raw[newStart:newEnd]
		w.folded, w.byteEnd = foldWithOffsets(rest)
		w.raw, w.start, w.end = rest, 0, len(rest)
		w.fStart, w.fEnd = 0, len(w.folded)
		return
	}
	// Any rune after newEnd is whitespace (never Mn), so newEnd is a
	// fold-cluster boundary too.
	fStart := w.fStart
	for fStart < w.fEnd && w.byteEnd[fStart] <= newStart {
		fStart++
	}
	fEnd := w.fEnd
	for fEnd > fStart && w.byteEnd[fEnd-1] > newEnd {
		fEnd--
	}
	w.start, w.end, w.fStart, w.fEnd = newStart, newEnd, fStart, fEnd
}

// extractCoreQuery constructs a secondary query view stripped of interrogative
// framing, returning ("", false) when it does not meaningfully differ from full.
func extractCoreQuery(query, mode string) (string, bool) {
	full := strings.TrimSpace(query)
	if full == "" {
		return "", false
	}
	subj, quest, hasSplit := splitQueryClauses(full)
	var view string
	switch mode {
	case "subject":
		if hasSplit {
			view = stripQueryBoilerplate(subj)
		} else {
			view = stripQueryBoilerplate(full)
		}
	case "question":
		if hasSplit {
			view = stripQueryBoilerplate(quest)
		} else {
			view = stripQueryBoilerplate(full)
		}
	case "full_clean":
		if hasSplit {
			view = strings.TrimSpace(stripQueryBoilerplate(subj) + " — " + stripQueryBoilerplate(quest))
		} else {
			view = stripQueryBoilerplate(full)
		}
	default:
		return "", false
	}
	view = strings.TrimSpace(view)
	if view == "" || strings.EqualFold(view, full) {
		return "", false
	}
	if len(tokenizeContent(view)) < 2 {
		return "", false
	}
	return view, true
}

func denseViewQuery(query string, cfg configuration) (string, bool) {
	if cfg.DenseViewMode == "" || cfg.DenseViewMode == "none" || cfg.DenseViewWeight <= 0 {
		return "", false
	}
	return extractCoreQuery(query, cfg.DenseViewMode)
}

func lexicalViewQuery(query string, cfg configuration) (string, bool) {
	if cfg.LexicalViewMode == "" || cfg.LexicalViewMode == "none" || cfg.LexicalViewWeight <= 0 {
		return "", false
	}
	core, ok := extractCoreQuery(query, cfg.LexicalViewMode)
	if !ok {
		return "", false
	}
	view := strings.TrimSpace(cleanLexicalQuery(core))
	primary := strings.TrimSpace(query)
	if cfg.CleanLexicalQuery {
		primary = strings.TrimSpace(cleanLexicalQuery(query))
	}
	if view == "" || strings.EqualFold(view, primary) {
		return "", false
	}
	return view, true
}
