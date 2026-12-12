package weaviate

import (
	"errors"
	"io"
	"sync"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"
)

// Streaming typed GraphQL response decoder backed by pooled read buffers.

const (
	itemStreamBufSize    = 32 << 10
	maxStreamScratchCap  = 64 << 10
	maxStreamNesting     = 1024
	errInvalidJSONSyntax = "invalid projection JSON response"
)

type jsonStream struct {
	r       io.Reader
	buf     []byte
	pos     int
	end     int
	eof     bool
	err     error
	scratch []byte
}

var itemStreamPool = sync.Pool{
	New: func() any {
		return &jsonStream{
			buf:     make([]byte, itemStreamBufSize),
			scratch: make([]byte, 0, 256),
		}
	},
}

func acquireJSONStream(r io.Reader) *jsonStream {
	s := itemStreamPool.Get().(*jsonStream)
	s.r = r
	s.pos = 0
	s.end = 0
	s.eof = false
	s.err = nil
	s.scratch = s.scratch[:0]
	return s
}

func releaseJSONStream(s *jsonStream) {
	s.r = nil
	s.err = nil
	s.pos = 0
	s.end = 0
	s.eof = false
	if cap(s.scratch) > maxStreamScratchCap {
		s.scratch = make([]byte, 0, 256)
	} else {
		s.scratch = s.scratch[:0]
	}
	itemStreamPool.Put(s)
}

func (s *jsonStream) fill() bool {
	if s.eof || s.err != nil {
		return false
	}
	s.pos = 0
	s.end = 0
	for {
		n, err := s.r.Read(s.buf)
		if n > 0 {
			s.end = n
			if err == io.EOF {
				s.eof = true
			} else if err != nil {
				s.err = err
			}
			return true
		}
		if err == io.EOF {
			s.eof = true
			return false
		}
		if err != nil {
			s.err = err
			return false
		}
	}
}

func (s *jsonStream) eofErr() error {
	if s.err != nil {
		return s.err
	}
	return io.ErrUnexpectedEOF
}

func (s *jsonStream) peek() (byte, error) {
	for {
		for s.pos < s.end {
			c := s.buf[s.pos]
			if c != ' ' && c != '\t' && c != '\r' && c != '\n' {
				return c, nil
			}
			s.pos++
		}
		if !s.fill() {
			return 0, s.eofErr()
		}
	}
}

func (s *jsonStream) nextByte() (byte, error) {
	if s.pos >= s.end {
		if !s.fill() {
			return 0, s.eofErr()
		}
	}
	b := s.buf[s.pos]
	s.pos++
	return b, nil
}

func (s *jsonStream) expectByte(want byte) error {
	c, err := s.peek()
	if err != nil {
		return err
	}
	if c != want {
		return errors.New(errInvalidJSONSyntax)
	}
	s.pos++
	return nil
}

func (s *jsonStream) expectLiteral(lit string) error {
	for i := 0; i < len(lit); i++ {
		b, err := s.nextByte()
		if err != nil {
			return err
		}
		if b != lit[i] {
			return errors.New(errInvalidJSONSyntax)
		}
	}
	return nil
}

func parseHex4(s *jsonStream) (rune, error) {
	var r rune
	for range 4 {
		b, err := s.nextByte()
		if err != nil {
			return 0, err
		}
		var d rune
		switch {
		case b >= '0' && b <= '9':
			d = rune(b - '0')
		case b >= 'a' && b <= 'f':
			d = rune(b-'a') + 10
		case b >= 'A' && b <= 'F':
			d = rune(b-'A') + 10
		default:
			return 0, errors.New(errInvalidJSONSyntax)
		}
		r = (r << 4) | d
	}
	return r, nil
}

func (s *jsonStream) readStringBytes() ([]byte, error) {
	if err := s.expectByte('"'); err != nil {
		return nil, err
	}
	// Fast path: unescaped string contained completely inside the current buffer.
	start := s.pos
	buf := s.buf[:s.end]
	for i := start; i < len(buf); i++ {
		c := buf[i]
		if c == '"' {
			s.pos = i + 1
			return buf[start:i], nil
		}
		if c == '\\' || c < 0x20 {
			s.scratch = append(s.scratch[:0], buf[start:i]...)
			s.pos = i
			return s.readStringSlow()
		}
	}
	s.scratch = append(s.scratch[:0], buf[start:]...)
	s.pos = s.end
	return s.readStringSlow()
}

func (s *jsonStream) readStringSlow() ([]byte, error) {
	for {
		for s.pos < s.end {
			start := s.pos
			buf := s.buf[:s.end]
			i := start
			for i < len(buf) {
				c := buf[i]
				if c == '"' || c == '\\' || c < 0x20 {
					break
				}
				i++
			}
			if i > start {
				s.scratch = append(s.scratch, buf[start:i]...)
			}
			s.pos = i
			if i >= len(buf) {
				break
			}
			c := buf[i]
			if c == '"' {
				s.pos = i + 1
				return s.scratch, nil
			}
			if c < 0x20 {
				return nil, errors.New(errInvalidJSONSyntax)
			}
			// Handle escape sequence.
			s.pos = i + 1
			esc, err := s.nextByte()
			if err != nil {
				return nil, err
			}
			switch esc {
			case '"', '\\', '/':
				s.scratch = append(s.scratch, esc)
			case 'b':
				s.scratch = append(s.scratch, '\b')
			case 'f':
				s.scratch = append(s.scratch, '\f')
			case 'n':
				s.scratch = append(s.scratch, '\n')
			case 'r':
				s.scratch = append(s.scratch, '\r')
			case 't':
				s.scratch = append(s.scratch, '\t')
			case 'u':
				r1, err := parseHex4(s)
				if err != nil {
					return nil, err
				}
				for {
					if r1 < 0xD800 || r1 > 0xDFFF {
						s.scratch = utf8.AppendRune(s.scratch, r1)
						break
					}
					if r1 >= 0xDC00 {
						s.scratch = utf8.AppendRune(s.scratch, utf8.RuneError)
						break
					}
					b1, err := s.nextByte()
					if err != nil {
						return nil, err
					}
					if b1 != '\\' {
						s.scratch = utf8.AppendRune(s.scratch, utf8.RuneError)
						if b1 == '"' {
							return s.scratch, nil
						}
						if b1 < 0x20 {
							return nil, errors.New(errInvalidJSONSyntax)
						}
						s.scratch = append(s.scratch, b1)
						break
					}
					b2, err := s.nextByte()
					if err != nil {
						return nil, err
					}
					if b2 != 'u' {
						s.scratch = utf8.AppendRune(s.scratch, utf8.RuneError)
						if err := s.appendSimpleEscape(b2); err != nil {
							return nil, err
						}
						break
					}
					r2, err := parseHex4(s)
					if err != nil {
						return nil, err
					}
					if r2 >= 0xDC00 && r2 <= 0xDFFF {
						s.scratch = utf8.AppendRune(s.scratch, utf16.DecodeRune(r1, r2))
						break
					}
					// r1 was an unpaired high surrogate; emit U+FFFD and re-dispatch r2
					// so a subsequent high surrogate can still pair with a following low surrogate.
					s.scratch = utf8.AppendRune(s.scratch, utf8.RuneError)
					r1 = r2
				}
			default:
				return nil, errors.New(errInvalidJSONSyntax)
			}
		}
		if !s.fill() {
			return nil, s.eofErr()
		}
	}
}

func (s *jsonStream) appendSimpleEscape(esc byte) error {
	switch esc {
	case '"', '\\', '/':
		s.scratch = append(s.scratch, esc)
	case 'b':
		s.scratch = append(s.scratch, '\b')
	case 'f':
		s.scratch = append(s.scratch, '\f')
	case 'n':
		s.scratch = append(s.scratch, '\n')
	case 'r':
		s.scratch = append(s.scratch, '\r')
	case 't':
		s.scratch = append(s.scratch, '\t')
	default:
		return errors.New(errInvalidJSONSyntax)
	}
	return nil
}

func (s *jsonStream) skipString() error {
	if err := s.expectByte('"'); err != nil {
		return err
	}
	for {
		buf := s.buf[:s.end]
		for i := s.pos; i < len(buf); i++ {
			c := buf[i]
			if c == '"' {
				s.pos = i + 1
				return nil
			}
			if c < 0x20 {
				return errors.New(errInvalidJSONSyntax)
			}
			if c == '\\' {
				s.pos = i + 1
				esc, err := s.nextByte()
				if err != nil {
					return err
				}
				switch esc {
				case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				case 'u':
					if _, err := parseHex4(s); err != nil {
						return err
					}
				default:
					return errors.New(errInvalidJSONSyntax)
				}
				buf = s.buf[:s.end]
				i = s.pos - 1
			}
		}
		if !s.fill() {
			return s.eofErr()
		}
	}
}

func isNumberChar(c byte) bool {
	return (c >= '0' && c <= '9') || c == '-' || c == '+' || c == '.' || c == 'e' || c == 'E'
}

// validJSONNumber reports whether b conforms strictly to RFC 8259 Section 6:
// number = [ "-" ] ( "0" / ( [1-9] *[0-9] ) ) [ "." 1*[0-9] ] [ ( "e" / "E" ) [ "+" / "-" ] 1*[0-9] ]
func validJSONNumber(b []byte) bool {
	n := len(b)
	if n == 0 {
		return false
	}
	i := 0
	if b[i] == '-' {
		i++
		if i == n {
			return false
		}
	}
	if b[i] == '0' {
		i++
	} else if b[i] >= '1' && b[i] <= '9' {
		i++
		for i < n && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	} else {
		return false
	}
	if i < n && b[i] == '.' {
		i++
		if i == n || b[i] < '0' || b[i] > '9' {
			return false
		}
		for i < n && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	}
	if i < n && (b[i] == 'e' || b[i] == 'E') {
		i++
		if i < n && (b[i] == '+' || b[i] == '-') {
			i++
		}
		if i == n || b[i] < '0' || b[i] > '9' {
			return false
		}
		for i < n && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	}
	return i == n
}

func (s *jsonStream) readNumberBytes() ([]byte, error) {
	c, err := s.peek()
	if err != nil {
		return nil, err
	}
	if (c < '0' || c > '9') && c != '-' {
		return nil, errors.New(errInvalidJSONSyntax)
	}
	start := s.pos
	buf := s.buf[:s.end]
	i := start
	for i < len(buf) && isNumberChar(buf[i]) {
		i++
	}
	if i < len(buf) {
		s.pos = i
		raw := buf[start:i]
		if !validJSONNumber(raw) {
			return nil, errors.New(errInvalidJSONSyntax)
		}
		return raw, nil
	}
	s.scratch = append(s.scratch[:0], buf[start:]...)
	s.pos = s.end
	for {
		if !s.fill() {
			if s.err != nil {
				return nil, s.err
			}
			if !validJSONNumber(s.scratch) {
				return nil, errors.New(errInvalidJSONSyntax)
			}
			return s.scratch, nil
		}
		buf = s.buf[:s.end]
		i = 0
		for i < len(buf) && isNumberChar(buf[i]) {
			i++
		}
		s.scratch = append(s.scratch, buf[:i]...)
		s.pos = i
		if i < len(buf) {
			if !validJSONNumber(s.scratch) {
				return nil, errors.New(errInvalidJSONSyntax)
			}
			return s.scratch, nil
		}
	}
}

func (s *jsonStream) skipValue(depth int) error {
	if depth > maxStreamNesting {
		return errors.New(errInvalidJSONSyntax)
	}
	c, err := s.peek()
	if err != nil {
		return err
	}
	switch c {
	case '"':
		return s.skipString()
	case '{':
		s.pos++
		next, err := s.peek()
		if err != nil {
			return err
		}
		if next == '}' {
			s.pos++
			return nil
		}
		for {
			if err := s.skipString(); err != nil {
				return err
			}
			if err := s.expectByte(':'); err != nil {
				return err
			}
			if err := s.skipValue(depth + 1); err != nil {
				return err
			}
			sep, err := s.peek()
			if err != nil {
				return err
			}
			s.pos++
			if sep == '}' {
				return nil
			}
			if sep != ',' {
				return errors.New(errInvalidJSONSyntax)
			}
		}
	case '[':
		s.pos++
		next, err := s.peek()
		if err != nil {
			return err
		}
		if next == ']' {
			s.pos++
			return nil
		}
		for {
			if err := s.skipValue(depth + 1); err != nil {
				return err
			}
			sep, err := s.peek()
			if err != nil {
				return err
			}
			s.pos++
			if sep == ']' {
				return nil
			}
			if sep != ',' {
				return errors.New(errInvalidJSONSyntax)
			}
		}
	case 't':
		return s.expectLiteral("true")
	case 'f':
		return s.expectLiteral("false")
	case 'n':
		return s.expectLiteral("null")
	default:
		if c == '-' || (c >= '0' && c <= '9') {
			_, err := s.readNumberBytes()
			return err
		}
		return errors.New(errInvalidJSONSyntax)
	}
}

// bytesAsString creates a non-escaping string view for immediate read-only use
// (such as strconv.ParseFloat). Callers must never retain the returned string.
func bytesAsString(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(&b[0], len(b))
}

// The returned key aliases the read buffer or scratch space. Inspect it
// before reading any of the value. Only a colon outside the fast path
// can cause a refill while the name is still needed.
func (s *jsonStream) readKey() ([]byte, error) {
	key, err := s.readStringBytes()
	if err != nil {
		return nil, err
	}
	if s.pos < s.end && s.buf[s.pos] == ':' {
		s.pos++
		return key, nil
	}
	s.scratch = append(s.scratch[:0], key...)
	return s.scratch, s.expectByte(':')
}

func (s *jsonStream) consumeNull() (bool, error) {
	c, err := s.peek()
	if err != nil || c != 'n' {
		return false, err
	}
	return true, s.expectLiteral("null")
}

// members reads a possibly empty sequence after its opening delimiter.
// The callback consumes exactly one member, excluding the comma.
func (s *jsonStream) members(end byte, read func() error) error {
	c, err := s.peek()
	if err != nil {
		return err
	}
	if c == end {
		s.pos++
		return nil
	}
	for {
		if err := read(); err != nil {
			return err
		}
		c, err := s.peek()
		if err != nil {
			return err
		}
		s.pos++
		if c == end {
			return nil
		}
		if c != ',' {
			return errors.New(errInvalidJSONSyntax)
		}
	}
}

// readObject lends each field name to read until its first stream read.
func (s *jsonStream) readObject(nullable bool, read func([]byte) error) error {
	if nullable {
		if null, err := s.consumeNull(); null || err != nil {
			return err
		}
	}
	if err := s.expectByte('{'); err != nil {
		return err
	}
	return s.members('}', func() error {
		key, err := s.readKey()
		if err != nil {
			return err
		}
		return read(key)
	})
}

func (s *jsonStream) readOptionalString(dst *string) error {
	if null, err := s.consumeNull(); null || err != nil {
		return err
	}
	raw, err := s.readStringBytes()
	if err != nil {
		return err
	}
	*dst = string(raw)
	return nil
}
