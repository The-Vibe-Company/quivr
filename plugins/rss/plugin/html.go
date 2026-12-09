package plugin

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// htmlToText reduces feed HTML to plain text: scripts, styles and embedded
// objects are dropped, block elements become line breaks, entities are
// decoded and whitespace is collapsed. It reports whether the input carried
// markup, so the caller preserves the original only when it differs.
func htmlToText(s string) (string, bool) {
	z := html.NewTokenizer(strings.NewReader(s))
	var b strings.Builder
	markup := false
	skip := 0
	for {
		switch z.Next() {
		case html.ErrorToken:
			return collapse(b.String()), markup
		case html.TextToken:
			if skip == 0 {
				b.Write(z.Text())
			}
		case html.StartTagToken, html.EndTagToken, html.SelfClosingTagToken:
			markup = true
			tt := z.Token()
			switch tt.DataAtom {
			case atom.Script, atom.Style, atom.Iframe, atom.Noscript, atom.Template, atom.Object, atom.Svg, atom.Head:
				if tt.Type == html.StartTagToken {
					skip++
				} else if tt.Type == html.EndTagToken && skip > 0 {
					skip--
				}
			case atom.Br, atom.P, atom.Div, atom.Li, atom.Ul, atom.Ol, atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6,
				atom.Tr, atom.Table, atom.Blockquote, atom.Pre, atom.Section, atom.Article, atom.Hr, atom.Figure, atom.Figcaption, atom.Dd, atom.Dt:
				b.WriteByte('\n')
			}
		case html.CommentToken, html.DoctypeToken:
			markup = true
		}
	}
}

func isCollapsedASCII(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\v' || c == '\f' || c == 0
}

// collapse trims each line, collapses inner whitespace and drops empty lines
// and characters the ingestion path refuses.
func collapse(s string) string {
	var b strings.Builder
	hasOutput := false
	needNewline := false
	needSpace := false

	i := 0
	n := len(s)
	for i < n {
		c := s[i]
		if c == '\n' {
			if hasOutput {
				needNewline = true
			}
			needSpace = false
			i++
			continue
		}
		wordStart := i
		if c < utf8.RuneSelf {
			if isCollapsedASCII(c) {
				if hasOutput && !needNewline {
					needSpace = true
				}
				i++
				continue
			}
			i++
		} else {
			r, size := utf8.DecodeRuneInString(s[i:])
			if unicode.IsSpace(r) || r == unicode.ReplacementChar {
				if hasOutput && !needNewline {
					needSpace = true
				}
				i += size
				continue
			}
			i += size
		}

		for i < n {
			c = s[i]
			if c == '\n' {
				break
			}
			if c < utf8.RuneSelf {
				if isCollapsedASCII(c) {
					break
				}
				i++
			} else {
				r, size := utf8.DecodeRuneInString(s[i:])
				if unicode.IsSpace(r) || r == unicode.ReplacementChar {
					break
				}
				i += size
			}
		}

		if !hasOutput {
			if wordStart == 0 && i == n {
				return s
			}
			b.Grow(n - wordStart)
			hasOutput = true
		} else if needNewline {
			b.WriteByte('\n')
		} else if needSpace {
			b.WriteByte(' ')
		}
		b.WriteString(s[wordStart:i])
		needNewline = false
		needSpace = false
	}
	return b.String()
}
