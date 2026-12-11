package content

import (
	"sort"
	"strings"
	"unicode/utf8"
)

// runeIndexStride is the code point spacing of a textIndex's byte offset
// marks: a lookup steps over at most runeIndexStride-1 code points, and the
// marks of non-ASCII text cost at most 1/16 of its bytes.
const runeIndexStride = 128

// textIndex locates code points in valid canonical text without decoding it
// to []rune. ASCII text addresses bytes directly; other text keeps the byte
// offset of every runeIndexStride-th code point and steps forward from the
// nearest one. Coordinates are those of []rune(text).
type textIndex struct {
	text  string
	runes int
	marks []int // nil for ASCII text
}

// newTextIndex indexes valid non-ASCII text.
func newTextIndex(text string) *textIndex {
	n := utf8.RuneCountInString(text)
	marks := make([]int, 0, (n+runeIndexStride-1)/runeIndexStride)
	for i, off := 0, 0; off < len(text); i++ {
		if i%runeIndexStride == 0 {
			marks = append(marks, off)
		}
		off += utf8Len(text[off])
	}
	return &textIndex{text: text, runes: n, marks: marks}
}

// indexText indexes one Part's text, or reports that it is not valid
// canonical text.
func indexText(text string) (textIndex, bool) {
	if !ValidText(text) {
		return textIndex{}, false
	}
	if utf8.RuneCountInString(text) == len(text) {
		return textIndex{text: text, runes: len(text)}, true
	}
	return *newTextIndex(text), true
}

func (x *textIndex) cost() int64 { return textIndexOverhead + int64(cap(x.marks))*8 }

// utf8Len is the byte length of the code point that lead byte b starts in
// valid UTF-8.
func utf8Len(b byte) int {
	switch {
	case b < 0x80:
		return 1
	case b < 0xE0:
		return 2
	case b < 0xF0:
		return 3
	}
	return 4
}

// step is the byte offset k code points after byte offset off.
func (x *textIndex) step(off, k int) int {
	if x.marks == nil {
		return off + k
	}
	for ; k > 0; k-- {
		off += utf8Len(x.text[off])
	}
	return off
}

// offset is the byte offset of code point n, for 0 <= n <= runes.
func (x *textIndex) offset(n int) int {
	if x.marks == nil {
		return n
	}
	if n == x.runes {
		return len(x.text)
	}
	return x.step(x.marks[n/runeIndexStride], n%runeIndexStride)
}

// runeAt is the number of code points before byte offset b, a code point
// boundary of text.
func (x *textIndex) runeAt(b int) int {
	if x.marks == nil {
		return b
	}
	i := sort.SearchInts(x.marks, b+1) - 1
	n, off := i*runeIndexStride, x.marks[i]
	for off < b {
		off += utf8Len(x.text[off])
		n++
	}
	return n
}

// cut is an independent copy of code points [start, end) of the Part at
// bytes [b0, b1) of text, whose ends are code point boundaries, so callers
// never pin a cache entry. It is string([]rune(text[b0:b1])[start:end]) when
// that slice is in bounds.
func (x *textIndex) cut(b0, b1, start, end int) (string, bool) {
	if start < 0 || end < start {
		return "", false
	}
	base := x.runeAt(b0)
	if end > x.runes-base {
		return "", false
	}
	from := x.offset(base + start)
	var to int
	if end-start < runeIndexStride {
		to = x.step(from, end-start)
	} else {
		to = x.offset(base + end)
	}
	if to > b1 {
		return "", false
	}
	return strings.Clone(x.text[from:to]), true
}

// runeBoundary reports whether byte offset i of s starts a code point or ends s.
func runeBoundary(s string, i int) bool { return i == len(s) || utf8.RuneStart(s[i]) }
