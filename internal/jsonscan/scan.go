// Package jsonscan provides byte-level JSON operations shared by the
// in-memory and streaming readers. Callers own buffering, limits and errors.
package jsonscan

import (
	"encoding/binary"
	"math/bits"
)

const byteLanes uint64 = 0x0101010101010101

// Subtracting a threshold marks smaller ASCII bytes in their high bit.
// XOR makes quotes and backslashes zero without changing that bit. A
// borrow can only affect bytes after a match in little-endian order,
// so the lowest marked byte always identifies a real match.
func specialBytes(w uint64) uint64 {
	controls := w - 0x20*byteLanes
	quotes := (w ^ '"'*byteLanes) - byteLanes
	backslashes := (w ^ '\\'*byteLanes) - byteLanes
	return (controls | quotes | backslashes) &^ w & (0x80 * byteLanes)
}

// PlainPrefix returns the number of bytes before the first quote, backslash
// or control byte, or len(b) if none occurs. It does not validate UTF-8.
func PlainPrefix(b []byte) int {
	// Consecutive escapes frequently have no plain text between them.
	if len(b) == 0 || b[0] == '\\' {
		return 0
	}
	return scanPlain(b)
}

func scanPlain(b []byte) int {
	i := 0
	for len(b) >= 8 {
		mask := specialBytes(binary.LittleEndian.Uint64(b))
		if mask != 0 {
			return i + bits.TrailingZeros64(mask)/8
		}
		i += 8
		b = b[8:]
	}
	for j, c := range b {
		if c < ' ' || c == '"' || c == '\\' {
			return i + j
		}
	}
	return i + len(b)
}

var decodedEscape = [256]byte{
	'"': '"', '\\': '\\', '/': '/', 'b': '\b',
	'f': '\f', 'n': '\n', 'r': '\r', 't': '\t',
}

// SimpleEscape decodes the byte after a backslash. Zero means the escape
// needs Unicode handling ('u') or is invalid.
func SimpleEscape(c byte) byte { return decodedEscape[c] }

// ValidNumber checks a complete number literal, without surrounding whitespace.
func ValidNumber(b []byte) bool {
	return len(b) > 0 && NumberLen(b) == len(b)
}

// NumberLen returns the length of the initial RFC 8259 number, or zero if
// it is malformed. The caller checks any following delimiter.
func NumberLen(b []byte) int {
	i := 0
	if i < len(b) && b[i] == '-' {
		i++
	}
	if i == len(b) || !digit(b[i]) {
		return 0
	}
	if b[i] == '0' {
		i++
	} else {
		i = skipDigits(b, i)
	}
	if i < len(b) && b[i] == '.' {
		i++
		if i == len(b) || !digit(b[i]) {
			return 0
		}
		i = skipDigits(b, i)
	}
	if i < len(b) && (b[i] == 'e' || b[i] == 'E') {
		i++
		if i < len(b) && (b[i] == '+' || b[i] == '-') {
			i++
		}
		if i == len(b) || !digit(b[i]) {
			return 0
		}
		i = skipDigits(b, i)
	}
	return i
}

func digit(c byte) bool { return c >= '0' && c <= '9' }

func skipDigits(b []byte, i int) int {
	for i < len(b) && digit(b[i]) {
		i++
	}
	return i
}
