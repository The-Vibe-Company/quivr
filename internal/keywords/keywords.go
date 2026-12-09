// Package keywords holds the keyword analyzers a Corpus field can name. An
// analyzer writes a separate copy of the field's text at ingestion and
// normalizes queries the same way; canonical text and vectors never change.
package keywords

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// Analyzer normalizes keyword text for one named field configuration.
type Analyzer struct {
	Name string
	// Property suffixes the index property holding the analyzed copy. It is
	// part of stored indexes: never reuse or change it.
	Property string
	analyze  func(string) string
}

// Analyze returns the space-separated terms the analyzer indexes for text.
func (a Analyzer) Analyze(text string) string { return a.analyze(text) }

// Folded is language-neutral: lowercase words with accents, ligatures and
// compatibility forms (ﬁ, full-width letters) folded, nothing removed or
// stemmed. Passage selection uses it for fields that name no analyzer.
var Folded = Analyzer{Name: "folded", Property: "folded", analyze: func(text string) string {
	if isASCII(text) {
		return foldASCII(text)
	}
	// Symbols separate words before compatibility decomposition, so ², ½ or ™
	// never join a neighbouring word; decomposed capitals such as 𝐀 lowercase.
	text = strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) {
			return r
		}
		return ' '
	}, text)
	return strings.ToLower(strings.Join(fold(text, norm.NFKD), " "))
}}

var analyzers = []Analyzer{
	Folded,
	{Name: "french_light", Property: "fr", analyze: frenchLight},
}

// Lookup returns the registered analyzer with this name.
func Lookup(name string) (Analyzer, bool) {
	for _, a := range analyzers {
		if a.Name == name {
			return a, true
		}
	}
	return Analyzer{}, false
}

var ligatures = strings.NewReplacer("œ", "oe", "æ", "ae")

// fold lowercases, expands ligatures, decomposes with form, strips combining
// marks and splits text into letter and digit words.
func fold(text string, form norm.Form) []string {
	text = ligatures.Replace(strings.ToLower(text))
	folded := strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) {
			return -1
		}
		return r
	}, form.String(text))
	return strings.FieldsFunc(folded, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

// foldASCII is fold joined by spaces for ASCII text, where lowercasing and
// splitting on non-alphanumerics is the whole job: ASCII has no ligatures,
// decompositions or combining marks.
func foldASCII(text string) string {
	var b strings.Builder
	b.Grow(len(text))
	for i := 0; i < len(text); {
		for i < len(text) && !isASCIIAlnum(text[i]) {
			i++
		}
		if i == len(text) {
			break
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		for ; i < len(text) && isASCIIAlnum(text[i]); i++ {
			b.WriteByte(toLowerASCII(text[i]))
		}
	}
	return b.String()
}

func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func isASCIIAlnum(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9'
}

func toLowerASCII(c byte) byte {
	if 'A' <= c && c <= 'Z' {
		return c + 'a' - 'A'
	}
	return c
}
