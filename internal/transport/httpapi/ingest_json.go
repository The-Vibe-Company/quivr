package httpapi

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"strings"
)

const maxJSONNestingDepth = 10000

var errMalformedJSON = errors.New("malformed_json")

// jsonScanner is a single-pass, zero-copy RFC 8259 JSON scanner over a UTF-8
// byte slice. Object keys are compared directly against raw slices on the
// unescaped fast path with zero heap allocations.
type jsonScanner struct {
	data  []byte
	pos   int
	depth int
}

func (s *jsonScanner) skipWS() {
	d := s.data
	i := s.pos
	for i < len(d) {
		switch d[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			s.pos = i
			return
		}
	}
	s.pos = i
}

const byteLanes uint64 = 0x0101010101010101

// hasZeroByte detects a zero byte in a word. Subtracting one sets its high
// bit. A borrow can affect a neighbour only if a zero was already present.
func hasZeroByte(w uint64) bool {
	return (w-byteLanes)&^w&(0x80*byteLanes) != 0
}

// plainStringPrefix skips bytes that need no JSON handling. UTF-8 was
// validated on admission. A control byte has its top three bits clear.
// XOR turns quotes and backslashes into zeroes for the same test.
func plainStringPrefix(b []byte) int {
	i := 0
	for len(b)-i >= 8 {
		w := binary.LittleEndian.Uint64(b[i:])
		if hasZeroByte(w&(0xe0*byteLanes)) || hasZeroByte(w^('"'*byteLanes)) || hasZeroByte(w^('\\'*byteLanes)) {
			break
		}
		i += 8
	}
	for i < len(b) && b[i] >= ' ' && b[i] != '"' && b[i] != '\\' {
		i++
	}
	return i
}

// Each non-Unicode JSON escape maps to one nonzero byte.
var simpleEscape = [256]byte{'"': '"', '\\': '\\', '/': '/', 'b': '\b', 'f': '\f', 'n': '\n', 'r': '\r', 't': '\t'}

// scanString scans a JSON string starting at s.pos (which must be '"').
// It returns raw content slice (excluding quotes), whether any escape sequence
// was present, and error.
func (s *jsonScanner) scanString() (raw []byte, escaped bool, err error) {
	d := s.data
	i := s.pos
	if i >= len(d) || d[i] != '"' {
		return nil, false, errMalformedJSON
	}
	i++
	start := i
	for {
		i += plainStringPrefix(d[i:])
		if i >= len(d) {
			return nil, false, errMalformedJSON
		}
		if d[i] == '"' {
			s.pos = i + 1
			return d[start:i], escaped, nil
		}
		if d[i] != '\\' || i+1 >= len(d) {
			return nil, false, errMalformedJSON
		}
		escaped = true
		i++
		switch {
		case simpleEscape[d[i]] != 0:
			i++
		case d[i] == 'u':
			if i+4 >= len(d) {
				return nil, false, errMalformedJSON
			}
			for k := 1; k <= 4; k++ {
				if !isHexDigit(d[i+k]) {
					return nil, false, errMalformedJSON
				}
			}
			i += 5
		default:
			return nil, false, errMalformedJSON
		}
	}
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// decodeString scans and decodes a JSON string into a Go string.
func (s *jsonScanner) decodeString() (string, error) {
	quoteStart := s.pos
	raw, escaped, err := s.scanString()
	if err != nil {
		return "", err
	}
	if !escaped {
		return string(raw), nil
	}
	return unescapeString(s.data[quoteStart:s.pos])
}

// unescapeString receives a quoted, syntax-checked string. Most document
// escapes are line breaks or quotes. Keep UTF-16 and surrogate handling in
// encoding/json and copy ordinary runs once into the final string.
func unescapeString(quoted []byte) (string, error) {
	raw := quoted[1 : len(quoted)-1]
	if bytes.Contains(raw, []byte(`\u`)) {
		var out string
		if err := json.Unmarshal(quoted, &out); err != nil {
			return "", errMalformedJSON
		}
		return out, nil
	}
	var out strings.Builder
	out.Grow(len(raw))
	for {
		i := bytes.IndexByte(raw, '\\')
		if i < 0 {
			out.Write(raw)
			return out.String(), nil
		}
		out.Write(raw[:i])
		out.WriteByte(simpleEscape[raw[i+1]])
		raw = raw[i+2:]
	}
}

// scanKey scans a JSON object key and returns a byte slice view on the
// unescaped fast path (zero allocs) or an unescaped byte slice on the slow path.
func (s *jsonScanner) scanKey() ([]byte, error) {
	quoteStart := s.pos
	raw, escaped, err := s.scanString()
	if err != nil {
		return nil, err
	}
	if !escaped {
		return raw, nil
	}
	out, err := unescapeString(s.data[quoteStart:s.pos])
	return []byte(out), err
}

func (s *jsonScanner) expectColon() error {
	s.skipWS()
	if s.pos >= len(s.data) || s.data[s.pos] != ':' {
		return errMalformedJSON
	}
	s.pos++
	s.skipWS()
	return nil
}

// skipValue strictly validates and skips one complete RFC 8259 JSON value
// starting at s.pos (caller must call skipWS first).
func (s *jsonScanner) skipValue() error {
	if s.pos >= len(s.data) {
		return errMalformedJSON
	}
	switch s.data[s.pos] {
	case '{':
		s.depth++
		if s.depth > maxJSONNestingDepth {
			return errMalformedJSON
		}
		s.pos++
		s.skipWS()
		if s.pos < len(s.data) && s.data[s.pos] == '}' {
			s.pos++
			s.depth--
			return nil
		}
		for {
			if _, _, err := s.scanString(); err != nil {
				return err
			}
			if err := s.expectColon(); err != nil {
				return err
			}
			if err := s.skipValue(); err != nil {
				return err
			}
			s.skipWS()
			if s.pos >= len(s.data) {
				return errMalformedJSON
			}
			if s.data[s.pos] == ',' {
				s.pos++
				s.skipWS()
				continue
			}
			if s.data[s.pos] == '}' {
				s.pos++
				s.depth--
				return nil
			}
			return errMalformedJSON
		}
	case '[':
		s.depth++
		if s.depth > maxJSONNestingDepth {
			return errMalformedJSON
		}
		s.pos++
		s.skipWS()
		if s.pos < len(s.data) && s.data[s.pos] == ']' {
			s.pos++
			s.depth--
			return nil
		}
		for {
			if err := s.skipValue(); err != nil {
				return err
			}
			s.skipWS()
			if s.pos >= len(s.data) {
				return errMalformedJSON
			}
			if s.data[s.pos] == ',' {
				s.pos++
				s.skipWS()
				continue
			}
			if s.data[s.pos] == ']' {
				s.pos++
				s.depth--
				return nil
			}
			return errMalformedJSON
		}
	case '"':
		_, _, err := s.scanString()
		return err
	case 't':
		if s.pos+4 <= len(s.data) && string(s.data[s.pos:s.pos+4]) == "true" {
			s.pos += 4
			return nil
		}
		return errMalformedJSON
	case 'f':
		if s.pos+5 <= len(s.data) && string(s.data[s.pos:s.pos+5]) == "false" {
			s.pos += 5
			return nil
		}
		return errMalformedJSON
	case 'n':
		if s.pos+4 <= len(s.data) && string(s.data[s.pos:s.pos+4]) == "null" {
			s.pos += 4
			return nil
		}
		return errMalformedJSON
	default:
		return s.skipNumber()
	}
}

func (s *jsonScanner) skipNumber() error {
	d := s.data
	i := s.pos
	if i < len(d) && d[i] == '-' {
		i++
	}
	if i >= len(d) {
		return errMalformedJSON
	}
	if d[i] == '0' {
		i++
	} else if d[i] >= '1' && d[i] <= '9' {
		i++
		for i < len(d) && d[i] >= '0' && d[i] <= '9' {
			i++
		}
	} else {
		return errMalformedJSON
	}
	if i < len(d) && d[i] == '.' {
		i++
		if i >= len(d) || d[i] < '0' || d[i] > '9' {
			return errMalformedJSON
		}
		for i < len(d) && d[i] >= '0' && d[i] <= '9' {
			i++
		}
	}
	if i < len(d) && (d[i] == 'e' || d[i] == 'E') {
		i++
		if i < len(d) && (d[i] == '+' || d[i] == '-') {
			i++
		}
		if i >= len(d) || d[i] < '0' || d[i] > '9' {
			return errMalformedJSON
		}
		for i < len(d) && d[i] >= '0' && d[i] <= '9' {
			i++
		}
	}
	s.pos = i
	return nil
}
