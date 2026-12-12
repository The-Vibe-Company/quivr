package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"

	"github.com/The-Vibe-Company/quivr/internal/jsonscan"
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
		i += jsonscan.PlainPrefix(d[i:])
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
		case jsonscan.SimpleEscape(d[i]) != 0:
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
		out.WriteByte(jsonscan.SimpleEscape(raw[i+1]))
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
	n := jsonscan.NumberLen(s.data[s.pos:])
	if n == 0 {
		return errMalformedJSON
	}
	s.pos += n
	return nil
}
