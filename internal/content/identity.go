package content

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"strings"
	"unicode/utf8"
)

func Digest(c Command) string {
	b, _ := json.Marshal(struct {
		Manifest   Manifest   `json:"manifest"`
		Extensions Extensions `json:"extensions,omitempty"`
	}{Manifest: ManifestFor(c), Extensions: c.Extensions})
	return Hash(b)
}

func Hash(b []byte) string { sum := sha256.Sum256(b); return hex.EncodeToString(sum[:]) }

// StableID returns prefix + "_" + hex(SHA-256(json.Marshal(values))). The JSON
// array is encoded directly (byte-for-byte identical to encoding/json, which
// the parity tests pin) into a stack buffer and the identifier is formatted in
// a single allocation.
func StableID(prefix string, values ...string) string {
	var stack [512]byte
	sum := sha256.Sum256(appendStableJSON(stack[:0], values))
	var b strings.Builder
	b.Grow(len(prefix) + 1 + 2*sha256.Size)
	b.WriteString(prefix)
	b.WriteByte('_')
	var digest [2 * sha256.Size]byte
	hex.Encode(digest[:], sum[:])
	b.Write(digest[:])
	return b.String()
}

// appendStableJSON appends json.Marshal(values) for a []string: null for nil,
// otherwise an array of strings escaped exactly as encoding/json does with
// HTML escaping enabled.
func appendStableJSON(dst []byte, values []string) []byte {
	if values == nil {
		return append(dst, "null"...)
	}
	dst = append(dst, '[')
	for i, v := range values {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = appendJSONString(dst, v)
	}
	return append(dst, ']')
}

const lowerHex = "0123456789abcdef"

// jsonInvalidUTF8 is what encoding/json writes for each invalid UTF-8 byte: a
// raw U+FFFD under the jsonv2-backed encoder (the Go 1.27 default) or the
// escape \ufffd under the legacy v1 encoder. Probing once keeps StableID
// byte-identical to json.Marshal under either GOEXPERIMENT setting.
var jsonInvalidUTF8 = func() string {
	b, err := json.Marshal("\xff")
	if err != nil || len(b) < 2 {
		return "\ufffd"
	}
	return string(b[1 : len(b)-1])
}()

// appendJSONString mirrors encoding/json's string encoder (escapeHTML=true):
// ", \\ and \b \f \n \r \t use short escapes, other control bytes and <>&
// use \u00XX, invalid UTF-8 bytes become U+FFFD (see jsonInvalidUTF8), and
// U+2028/U+2029 are escaped.
func appendJSONString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		if c := s[i]; c < utf8.RuneSelf {
			if c >= 0x20 && c != '"' && c != '\\' && c != '<' && c != '>' && c != '&' {
				i++
				continue
			}
			dst = append(dst, s[start:i]...)
			switch c {
			case '\\', '"':
				dst = append(dst, '\\', c)
			case '\b':
				dst = append(dst, '\\', 'b')
			case '\f':
				dst = append(dst, '\\', 'f')
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				dst = append(dst, '\\', 'u', '0', '0', lowerHex[c>>4], lowerHex[c&0xF])
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			dst = append(dst, s[start:i]...)
			dst = append(dst, jsonInvalidUTF8...)
			i++
			start = i
			continue
		}
		if r == '\u2028' || r == '\u2029' {
			dst = append(dst, s[start:i]...)
			dst = append(dst, '\\', 'u', '2', '0', '2', lowerHex[r&0xF])
			i += size
			start = i
			continue
		}
		i += size
	}
	dst = append(dst, s[start:]...)
	return append(dst, '"')
}

// NewerPosition reports whether incoming >= existing as base-10 integers of
// arbitrary precision; an empty position always loses to nothing. Well-formed
// positions ([+-]?[0-9]+) are compared directly on their digits without
// allocating; anything else keeps the historical math/big behavior exactly.
func NewerPosition(incoming, existing string) bool {
	if incoming == "" || existing == "" {
		return true
	}
	aNeg, aMag, aOK := decimalPosition(incoming)
	bNeg, bMag, bOK := decimalPosition(existing)
	if !aOK || !bOK {
		return newerPositionBig(incoming, existing)
	}
	return compareDecimal(aNeg, aMag, bNeg, bMag) >= 0
}

func newerPositionBig(incoming, existing string) bool {
	a, _ := new(big.Int).SetString(incoming, 10)
	b, _ := new(big.Int).SetString(existing, 10)
	return a.Cmp(b) >= 0
}

// decimalPosition splits a signed base-10 integer into its sign and magnitude
// without leading zeros (zero has an empty magnitude and is never negative).
func decimalPosition(s string) (neg bool, mag string, ok bool) {
	switch s[0] {
	case '-':
		neg, s = true, s[1:]
	case '+':
		s = s[1:]
	}
	if s == "" {
		return false, "", false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false, "", false
		}
	}
	for len(s) > 0 && s[0] == '0' {
		s = s[1:]
	}
	return neg && s != "", s, true
}

// compareDecimal compares two sign/magnitude decimals like big.Int.Cmp.
func compareDecimal(aNeg bool, a string, bNeg bool, b string) int {
	if aNeg != bNeg {
		if aNeg {
			return -1
		}
		return 1
	}
	r := 0
	switch {
	case len(a) != len(b):
		r = 1
		if len(a) < len(b) {
			r = -1
		}
	default:
		r = strings.Compare(a, b)
	}
	if aNeg {
		r = -r
	}
	return r
}
