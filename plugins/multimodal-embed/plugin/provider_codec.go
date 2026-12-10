package plugin

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"io"
	"math"
	"strconv"
	"unicode/utf8"
	"unsafe"
)

const (
	maxResponseBodyBytes   = 16 << 20
	maxPooledResponseBytes = 2 << 20
	initialResponseBufCap  = 32 << 10
	maxJSONSkipDepth       = 32
)

// jsonHTMLSafe marks bytes that encoding/json writes verbatim inside a JSON
// string (matching encoding/json's default HTML-safe escaping). Indexed by all
// 256 byte values so the hot loop needs only one branch per byte.
var jsonHTMLSafe = [256]bool{
	' ': true, '!': true, '#': true, '$': true, '%': true, '\'': true,
	'(': true, ')': true, '*': true, '+': true, ',': true, '-': true,
	'.': true, '/': true, '0': true, '1': true, '2': true, '3': true,
	'4': true, '5': true, '6': true, '7': true, '8': true, '9': true,
	':': true, ';': true, '=': true, '?': true, '@': true, 'A': true,
	'B': true, 'C': true, 'D': true, 'E': true, 'F': true, 'G': true,
	'H': true, 'I': true, 'J': true, 'K': true, 'L': true, 'M': true,
	'N': true, 'O': true, 'P': true, 'Q': true, 'R': true, 'S': true,
	'T': true, 'U': true, 'V': true, 'W': true, 'X': true, 'Y': true,
	'Z': true, '[': true, ']': true, '^': true, '_': true, '`': true,
	'a': true, 'b': true, 'c': true, 'd': true, 'e': true, 'f': true,
	'g': true, 'h': true, 'i': true, 'j': true, 'k': true, 'l': true,
	'm': true, 'n': true, 'o': true, 'p': true, 'q': true, 'r': true,
	's': true, 't': true, 'u': true, 'v': true, 'w': true, 'x': true,
	'y': true, 'z': true, '{': true, '|': true, '}': true, '~': true,
	0x7f: true,
}

const hexDigits = "0123456789abcdef"

// jsonStringEncodedLen returns the exact byte length of appendJSONString(nil, s)
// (including enclosing quotes).
func jsonStringEncodedLen(s string) int {
	n := len(s) + 2
	for i := 0; i < len(s); {
		if b := s[i]; b < utf8.RuneSelf {
			if !jsonHTMLSafe[b] {
				switch b {
				case '\\', '"', '\b', '\f', '\n', '\r', '\t':
					n++ // 1 -> 2
				default:
					n += 5 // 1 -> 6 (\u00XX)
				}
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			n += 5 // 1 -> 6 (\ufffd)
		} else if r == '\u2028' || r == '\u2029' {
			n += 3 // 3 -> 6 (\u2028 / \u2029)
		}
		i += size
	}
	return n
}

// appendJSONString appends the JSON-quoted encoding of s to dst with byte-for-byte
// parity to encoding/json.Marshal (including HTML-safe escaping of <, >, &).
func appendJSONString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		if jsonHTMLSafe[s[i]] {
			i++
			continue
		}
		b := s[i]
		if b < utf8.RuneSelf {
			dst = append(dst, s[start:i]...)
			switch b {
			case '\\', '"':
				dst = append(dst, '\\', b)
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
				dst = append(dst, '\\', 'u', '0', '0', hexDigits[b>>4], hexDigits[b&0xf])
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			dst = append(dst, s[start:i]...)
			dst = append(dst, `\ufffd`...)
			i++
			start = i
			continue
		}
		if r == '\u2028' || r == '\u2029' {
			dst = append(dst, s[start:i]...)
			dst = append(dst, '\\', 'u', '2', '0', '2', hexDigits[r&0xf])
			i += size
			start = i
			continue
		}
		i += size
	}
	dst = append(dst, s[start:]...)
	dst = append(dst, '"')
	return dst
}

// marshalTextRequestBody encodes a text embedding request directly into a fresh,
// right-sized slice (never pooled, because the caller hands it to http.Request.Body).
// Keys are written in alphabetical order to match encoding/json's map encoding.
func marshalTextRequestBody(c configuration, inputs []string, mode string) []byte {
	rawLen := 0
	for _, s := range inputs {
		rawLen += len(s) + 3
	}
	size := 96 + len(c.Model) + len(c.EncodingFormat) + rawLen + rawLen/32
	buf := make([]byte, 0, size)
	buf = append(buf, '{')
	if c.Format == "openai" {
		needComma := false
		if c.SendDimensions {
			buf = append(buf, `"dimensions":`...)
			buf = strconv.AppendInt(buf, int64(c.Dimensions), 10)
			needComma = true
		}
		if c.EncodingFormat != "" {
			if needComma {
				buf = append(buf, ',')
			}
			buf = append(buf, `"encoding_format":`...)
			buf = appendJSONString(buf, c.EncodingFormat)
			needComma = true
		}
		if needComma {
			buf = append(buf, ',')
		}
		buf = append(buf, `"input":`...)
		if inputs == nil {
			buf = append(buf, "null"...)
		} else {
			buf = append(buf, '[')
			for i, s := range inputs {
				if i > 0 {
					buf = append(buf, ',')
				}
				buf = appendJSONString(buf, s)
			}
			buf = append(buf, ']')
		}
		buf = append(buf, `,"model":`...)
		buf = appendJSONString(buf, c.Model)
	} else {
		buf = append(buf, `"embedding_types":["float"],"input_type":`...)
		if mode == "query" {
			buf = append(buf, `"search_query"`...)
		} else {
			buf = append(buf, `"search_document"`...)
		}
		buf = append(buf, `,"model":`...)
		buf = appendJSONString(buf, c.Model)
		if c.SendDimensions {
			buf = append(buf, `,"output_dimension":`...)
			buf = strconv.AppendInt(buf, int64(c.Dimensions), 10)
		}
		buf = append(buf, `,"texts":`...)
		if inputs == nil {
			buf = append(buf, "null"...)
		} else {
			buf = append(buf, '[')
			for i, s := range inputs {
				if i > 0 {
					buf = append(buf, ',')
				}
				buf = appendJSONString(buf, s)
			}
			buf = append(buf, ']')
		}
	}
	buf = append(buf, '}')
	return buf
}

// marshalImageRequestBody encodes an OpenAI image_base64 embedding request directly
// into one exact-capacity fresh slice (never pooled, safe for http.Request.Body),
// writing base64 straight into the output without intermediate copies or buffer doubling.
func marshalImageRequestBody(c configuration, images []imageInput) []byte {
	size := 80 + jsonStringEncodedLen(c.Model) + jsonStringEncodedLen(c.EncodingFormat)
	for _, img := range images {
		size += 76 + base64.StdEncoding.EncodedLen(len(img.data)) + jsonStringEncodedLen(img.mediaType)
		if img.text != "" {
			size += 8 + jsonStringEncodedLen(img.text)
		}
	}
	buf := make([]byte, 0, size)
	buf = append(buf, '{')
	needComma := false
	if c.SendDimensions {
		buf = append(buf, `"dimensions":`...)
		buf = strconv.AppendInt(buf, int64(c.Dimensions), 10)
		needComma = true
	}
	if c.EncodingFormat != "" {
		if needComma {
			buf = append(buf, ',')
		}
		buf = append(buf, `"encoding_format":`...)
		buf = appendJSONString(buf, c.EncodingFormat)
		needComma = true
	}
	if needComma {
		buf = append(buf, ',')
	}
	buf = append(buf, `"input":[`...)
	for i, img := range images {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = append(buf, `{"data":"`...)
		encLen := base64.StdEncoding.EncodedLen(len(img.data))
		start := len(buf)
		buf = buf[:start+encLen]
		base64.StdEncoding.Encode(buf[start:], img.data)
		buf = append(buf, `","max_edge":`...)
		buf = strconv.AppendInt(buf, int64(c.ImageMaxEdge), 10)
		buf = append(buf, `,"media_type":`...)
		buf = appendJSONString(buf, img.mediaType)
		if img.text != "" {
			buf = append(buf, `,"text":`...)
			buf = appendJSONString(buf, img.text)
		}
		buf = append(buf, `,"type":"image_base64"}`...)
	}
	buf = append(buf, `],"model":`...)
	buf = appendJSONString(buf, c.Model)
	buf = append(buf, '}')
	return buf
}

// acquireResponseBuf checks out a reusable http.Response.Body read buffer from
// pool (if provided) or allocates one sized to contentLength / hint.
// Buffers are decoded synchronously and returned before sendEncoded exits; they
// are NEVER handed to http.Request.Body or retained in decoded vectors.
func acquireResponseBuf(pool chan *[]byte, contentLength int64, hint int) *[]byte {
	var bp *[]byte
	if pool != nil {
		select {
		case bp = <-pool:
		default:
		}
	}
	want := hint
	if contentLength > 0 && contentLength <= maxResponseBodyBytes {
		want = int(contentLength) + 1
	}
	if want < initialResponseBufCap {
		want = initialResponseBufCap
	}
	if want > maxResponseBodyBytes+1 {
		want = maxResponseBodyBytes + 1
	}
	if bp == nil {
		b := make([]byte, 0, want)
		return &b
	}
	b := (*bp)[:0]
	if contentLength > 0 && contentLength <= maxResponseBodyBytes && cap(b) < want {
		b = make([]byte, 0, want)
	}
	*bp = b
	return bp
}

func releaseResponseBuf(pool chan *[]byte, bp *[]byte) {
	if pool == nil || bp == nil || cap(*bp) > maxPooledResponseBytes {
		return
	}
	*bp = (*bp)[:0]
	select {
	case pool <- bp:
	default:
	}
}

func expectedResponseBytes(c configuration, count int) int {
	if count <= 0 || c.Dimensions <= 0 {
		return initialResponseBufCap
	}
	perVec := c.Dimensions*13 + 48
	if c.EncodingFormat == "base64" {
		perVec = base64.StdEncoding.EncodedLen(4*c.Dimensions) + 48
	}
	return min(max(count*perVec+256, initialResponseBufCap), maxPooledResponseBytes)
}

// readResponseBody reads up to limit bytes from r into *bp, matching
// io.ReadAll(io.LimitReader(r, int64(limit))) semantics without repeated fresh
// buffer allocations.
func readResponseBody(r io.Reader, bp *[]byte, limit int) ([]byte, error) {
	b := (*bp)[:0]
	if cap(b) == 0 {
		b = make([]byte, 0, min(initialResponseBufCap, limit))
	}
	for len(b) < limit {
		if len(b) == cap(b) {
			nextCap := cap(b) * 2
			if nextCap < initialResponseBufCap {
				nextCap = initialResponseBufCap
			}
			if nextCap > limit {
				nextCap = limit
			}
			grown := make([]byte, len(b), nextCap)
			copy(grown, b)
			b = grown
		}
		end := min(cap(b), limit)
		n, err := r.Read(b[len(b):end])
		b = b[:len(b)+n]
		if err != nil {
			*bp = b
			if err == io.EOF {
				return b, nil
			}
			return b, err
		}
	}
	*bp = b
	return b, nil
}

// isJSONSpace reports whether b is an RFC 8259 JSON whitespace character.
func isJSONSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

func skipJSONSpace(raw []byte, pos int) int {
	for pos < len(raw) && isJSONSpace(raw[pos]) {
		pos++
	}
	return pos
}

// scanSimpleJSONString scans an unescaped pure-ASCII JSON string starting at
// raw[pos] == '"'. It returns the inner content bounds and the index past the
// closing '"', or ok=false if any escape, control byte, or non-ASCII byte is
// encountered (allowing the caller to fall back to encoding/json).
func scanSimpleJSONString(raw []byte, pos int) (start, end, next int, ok bool) {
	if pos >= len(raw) || raw[pos] != '"' {
		return 0, 0, 0, false
	}
	pos++
	start = pos
	for pos < len(raw) {
		b := raw[pos]
		if b == '"' {
			return start, pos, pos + 1, true
		}
		if b == '\\' || b < 0x20 || b >= utf8.RuneSelf {
			return 0, 0, 0, false
		}
		pos++
	}
	return 0, 0, 0, false
}

// scanJSONNumber scans one strict RFC 8259 JSON number starting at raw[pos].
func scanJSONNumber(raw []byte, pos int) (next int, ok bool) {
	n := len(raw)
	if pos >= n {
		return 0, false
	}
	if raw[pos] == '-' {
		pos++
		if pos >= n {
			return 0, false
		}
	}
	if raw[pos] == '0' {
		pos++
	} else if raw[pos] >= '1' && raw[pos] <= '9' {
		pos++
		for pos < n && raw[pos] >= '0' && raw[pos] <= '9' {
			pos++
		}
	} else {
		return 0, false
	}
	if pos < n && raw[pos] == '.' {
		pos++
		if pos >= n || raw[pos] < '0' || raw[pos] > '9' {
			return 0, false
		}
		pos++
		for pos < n && raw[pos] >= '0' && raw[pos] <= '9' {
			pos++
		}
	}
	if pos < n && (raw[pos] == 'e' || raw[pos] == 'E') {
		pos++
		if pos < n && (raw[pos] == '+' || raw[pos] == '-') {
			pos++
		}
		if pos >= n || raw[pos] < '0' || raw[pos] > '9' {
			return 0, false
		}
		pos++
		for pos < n && raw[pos] >= '0' && raw[pos] <= '9' {
			pos++
		}
	}
	return pos, true
}

// parseJSONInt scans one strict JSON integer (no fractional/exponent part).
func parseJSONInt(raw []byte, pos int) (val int, next int, ok bool) {
	n := len(raw)
	if pos >= n {
		return 0, 0, false
	}
	neg := false
	if raw[pos] == '-' {
		neg = true
		pos++
		if pos >= n {
			return 0, 0, false
		}
	}
	var acc int64
	if raw[pos] == '0' {
		pos++
	} else if raw[pos] >= '1' && raw[pos] <= '9' {
		digits := 0
		for pos < n && raw[pos] >= '0' && raw[pos] <= '9' {
			digits++
			if digits > 18 {
				return 0, 0, false
			}
			acc = acc*10 + int64(raw[pos]-'0')
			pos++
		}
	} else {
		return 0, 0, false
	}
	if pos < n && (raw[pos] == '.' || raw[pos] == 'e' || raw[pos] == 'E') {
		return 0, 0, false
	}
	if neg {
		acc = -acc
	}
	return int(acc), pos, true
}

// skipJSONValue validates and skips one JSON value starting at raw[pos].
// Returns ok=false on any invalid syntax, escape, non-ASCII string, or deep nesting.
func skipJSONValue(raw []byte, pos, depth int) (int, bool) {
	if depth > maxJSONSkipDepth {
		return 0, false
	}
	pos = skipJSONSpace(raw, pos)
	if pos >= len(raw) {
		return 0, false
	}
	switch raw[pos] {
	case '"':
		_, _, next, ok := scanSimpleJSONString(raw, pos)
		return next, ok
	case 't':
		if pos+4 <= len(raw) && string(raw[pos:pos+4]) == "true" {
			return pos + 4, true
		}
		return 0, false
	case 'f':
		if pos+5 <= len(raw) && string(raw[pos:pos+5]) == "false" {
			return pos + 5, true
		}
		return 0, false
	case 'n':
		if pos+4 <= len(raw) && string(raw[pos:pos+4]) == "null" {
			return pos + 4, true
		}
		return 0, false
	case '[':
		pos = skipJSONSpace(raw, pos+1)
		if pos < len(raw) && raw[pos] == ']' {
			return pos + 1, true
		}
		for {
			var ok bool
			pos, ok = skipJSONValue(raw, pos, depth+1)
			if !ok {
				return 0, false
			}
			pos = skipJSONSpace(raw, pos)
			if pos >= len(raw) {
				return 0, false
			}
			if raw[pos] == ']' {
				return pos + 1, true
			}
			if raw[pos] != ',' {
				return 0, false
			}
			pos++
		}
	case '{':
		pos = skipJSONSpace(raw, pos+1)
		if pos < len(raw) && raw[pos] == '}' {
			return pos + 1, true
		}
		for {
			pos = skipJSONSpace(raw, pos)
			_, _, next, ok := scanSimpleJSONString(raw, pos)
			if !ok {
				return 0, false
			}
			pos = skipJSONSpace(raw, next)
			if pos >= len(raw) || raw[pos] != ':' {
				return 0, false
			}
			pos, ok = skipJSONValue(raw, pos+1, depth+1)
			if !ok {
				return 0, false
			}
			pos = skipJSONSpace(raw, pos)
			if pos >= len(raw) {
				return 0, false
			}
			if raw[pos] == '}' {
				return pos + 1, true
			}
			if raw[pos] != ',' {
				return 0, false
			}
			pos++
		}
	default:
		return scanJSONNumber(raw, pos)
	}
}

// decodeBase64Into decodes an unescaped base64 byte slice directly into dst,
// validating exact dimension count, finite float32 values, and optional non-zero
// cosine norm in a single pass.
func decodeBase64Into(b64 []byte, dst []float32, checkCosineZero bool) bool {
	dims := len(dst)
	if len(b64) != base64.StdEncoding.EncodedLen(4*dims) {
		return false
	}
	var chunk [3 * 256]byte
	var nonZero uint32
	at := 0
	for len(b64) > 0 {
		n := min(len(b64), 4*256)
		got, err := base64.StdEncoding.Decode(chunk[:], b64[:n])
		if err != nil || got%4 != 0 || at+got/4 > dims {
			return false
		}
		for k := 0; k+4 <= got; k += 4 {
			bits := binary.LittleEndian.Uint32(chunk[k:])
			if bits&0x7f800000 == 0x7f800000 { // NaN or ±Inf
				return false
			}
			nonZero |= bits & 0x7fffffff
			dst[at] = math.Float32frombits(bits)
			at++
		}
		b64 = b64[n:]
	}
	if at != dims {
		return false
	}
	return !checkCosineZero || nonZero != 0
}

// decodeFloatArrayInto parses a JSON array of float32 numbers starting at
// raw[pos] == '[' directly into dst with bit-exact strconv.ParseFloat(..., 32)
// rounding and fused finite/cosine-zero validation.
func decodeFloatArrayInto(raw []byte, pos int, dst []float32, checkCosineZero bool) (next int, ok bool) {
	if pos >= len(raw) || raw[pos] != '[' {
		return 0, false
	}
	pos++
	dims := len(dst)
	var nonZero uint32
	for i := range dims {
		pos = skipJSONSpace(raw, pos)
		numStart := pos
		numEnd, valid := scanJSONNumber(raw, numStart)
		if !valid {
			return 0, false
		}
		// unsafe.String does not escape strconv.ParseFloat; raw stays alive.
		f64, err := strconv.ParseFloat(unsafe.String(&raw[numStart], numEnd-numStart), 32)
		if err != nil {
			return 0, false
		}
		f := float32(f64)
		bits := math.Float32bits(f)
		if bits&0x7f800000 == 0x7f800000 { // NaN or ±Inf
			return 0, false
		}
		nonZero |= bits & 0x7fffffff
		dst[i] = f
		pos = skipJSONSpace(raw, numEnd)
		if i+1 < dims {
			if pos >= len(raw) || raw[pos] != ',' {
				return 0, false
			}
			pos++
		}
	}
	if pos >= len(raw) || raw[pos] != ']' {
		return 0, false
	}
	if checkCosineZero && nonZero == 0 {
		return 0, false
	}
	return pos + 1, true
}

// decodeOpenAIVectorsFast decodes a well-formed OpenAI /embeddings JSON response
// in a single pass directly into one contiguous float32 backing slab (2 heap
// allocations total for the entire batch) with fused finite/cosine-zero validation.
// On any syntax error, escaped key/string, duplicate key, or validation failure,
// it returns ok=false so decodeVectors falls back to decodeVectorsStandard,
// guaranteeing 100% identical semantics and error reporting.
func decodeOpenAIVectorsFast(raw []byte, dims int, metric string, count int) (vectors [][]float32, tokens int, known bool, ok bool) {
	if count <= 0 || dims <= 0 {
		return nil, 0, false, false
	}
	pos := skipJSONSpace(raw, 0)
	if pos >= len(raw) || raw[pos] != '{' {
		return nil, 0, false, false
	}
	pos = skipJSONSpace(raw, pos+1)
	if pos >= len(raw) || raw[pos] == '}' {
		return nil, 0, false, false
	}

	cosine := metric == "cosine"
	var (
		slab      []float32
		seenData  bool
		seenUsage bool
		gotCount  int
	)

	for {
		ks, ke, next, valid := scanSimpleJSONString(raw, pos)
		if !valid {
			return nil, 0, false, false
		}
		key := raw[ks:ke]
		pos = skipJSONSpace(raw, next)
		if pos >= len(raw) || raw[pos] != ':' {
			return nil, 0, false, false
		}
		pos = skipJSONSpace(raw, pos+1)

		switch {
		case bytes.Equal(key, []byte("data")):
			if seenData || pos >= len(raw) || raw[pos] != '[' {
				return nil, 0, false, false
			}
			seenData = true
			slab = make([]float32, count*dims)
			vectors = make([][]float32, count)
			pos = skipJSONSpace(raw, pos+1)
			if pos >= len(raw) || raw[pos] == ']' {
				return nil, 0, false, false
			}
			for {
				if pos >= len(raw) || raw[pos] != '{' {
					return nil, 0, false, false
				}
				pos = skipJSONSpace(raw, pos+1)
				if pos >= len(raw) || raw[pos] == '}' {
					return nil, 0, false, false
				}
				var (
					hasIndex    bool
					idx         int
					hasEmb      bool
					embDecoded  bool
					embRawStart int
					embRawEnd   int
					embIsB64    bool
				)
				for {
					fks, fke, fnext, fok := scanSimpleJSONString(raw, pos)
					if !fok {
						return nil, 0, false, false
					}
					fkey := raw[fks:fke]
					pos = skipJSONSpace(raw, fnext)
					if pos >= len(raw) || raw[pos] != ':' {
						return nil, 0, false, false
					}
					pos = skipJSONSpace(raw, pos+1)
					if pos >= len(raw) {
						return nil, 0, false, false
					}
					switch {
					case bytes.Equal(fkey, []byte("index")):
						if hasIndex {
							return nil, 0, false, false
						}
						v, inext, iok := parseJSONInt(raw, pos)
						if !iok || v < 0 || v >= count || vectors[v] != nil {
							return nil, 0, false, false
						}
						idx = v
						hasIndex = true
						pos = inext
					case bytes.Equal(fkey, []byte("embedding")):
						if hasEmb {
							return nil, 0, false, false
						}
						hasEmb = true
						if hasIndex {
							dst := slab[idx*dims : (idx+1)*dims : (idx+1)*dims]
							if raw[pos] == '"' {
								encLen := base64.StdEncoding.EncodedLen(4 * dims)
								if pos+1+encLen >= len(raw) || raw[pos+1+encLen] != '"' || !decodeBase64Into(raw[pos+1:pos+1+encLen], dst, cosine) {
									return nil, 0, false, false
								}
								pos += encLen + 2
							} else if raw[pos] == '[' {
								anext, aok := decodeFloatArrayInto(raw, pos, dst, cosine)
								if !aok {
									return nil, 0, false, false
								}
								pos = anext
							} else {
								return nil, 0, false, false
							}
							vectors[idx] = dst
							embDecoded = true
						} else {
							// "embedding" appeared before "index": locate bounds without copying,
							// then decode directly into slab once "index" is read.
							if raw[pos] == '"' {
								encLen := base64.StdEncoding.EncodedLen(4 * dims)
								if pos+1+encLen >= len(raw) || raw[pos+1+encLen] != '"' {
									return nil, 0, false, false
								}
								embRawStart, embRawEnd, embIsB64 = pos+1, pos+1+encLen, true
								pos += encLen + 2
							} else if raw[pos] == '[' {
								embRawStart = pos
								endPos, sok := skipJSONValue(raw, pos, 1)
								if !sok {
									return nil, 0, false, false
								}
								embRawEnd, embIsB64 = endPos, false
								pos = endPos
							} else {
								return nil, 0, false, false
							}
						}
					default:
						snext, sok := skipJSONValue(raw, pos, 1)
						if !sok {
							return nil, 0, false, false
						}
						pos = snext
					}
					pos = skipJSONSpace(raw, pos)
					if pos >= len(raw) {
						return nil, 0, false, false
					}
					if raw[pos] == '}' {
						pos++
						break
					}
					if raw[pos] != ',' {
						return nil, 0, false, false
					}
					pos = skipJSONSpace(raw, pos+1)
				}
				if !hasIndex || !hasEmb {
					return nil, 0, false, false
				}
				if !embDecoded {
					dst := slab[idx*dims : (idx+1)*dims : (idx+1)*dims]
					if embIsB64 {
						if !decodeBase64Into(raw[embRawStart:embRawEnd], dst, cosine) {
							return nil, 0, false, false
						}
					} else {
						endPos, aok := decodeFloatArrayInto(raw, embRawStart, dst, cosine)
						if !aok || endPos != embRawEnd {
							return nil, 0, false, false
						}
					}
					vectors[idx] = dst
				}
				gotCount++
				pos = skipJSONSpace(raw, pos)
				if pos >= len(raw) {
					return nil, 0, false, false
				}
				if raw[pos] == ']' {
					pos++
					break
				}
				if raw[pos] != ',' || gotCount >= count {
					return nil, 0, false, false
				}
				pos = skipJSONSpace(raw, pos+1)
			}
			if gotCount != count {
				return nil, 0, false, false
			}

		case bytes.Equal(key, []byte("usage")):
			if seenUsage {
				return nil, 0, false, false
			}
			seenUsage = true
			if pos+4 <= len(raw) && string(raw[pos:pos+4]) == "null" {
				pos += 4
				break
			}
			if pos >= len(raw) || raw[pos] != '{' {
				return nil, 0, false, false
			}
			pos = skipJSONSpace(raw, pos+1)
			if pos < len(raw) && raw[pos] == '}' {
				pos++
				break
			}
			seenPromptTokens := false
			for {
				uks, uke, unext, uok := scanSimpleJSONString(raw, pos)
				if !uok {
					return nil, 0, false, false
				}
				ukey := raw[uks:uke]
				pos = skipJSONSpace(raw, unext)
				if pos >= len(raw) || raw[pos] != ':' {
					return nil, 0, false, false
				}
				pos = skipJSONSpace(raw, pos+1)
				if bytes.Equal(ukey, []byte("prompt_tokens")) {
					if seenPromptTokens {
						return nil, 0, false, false
					}
					seenPromptTokens = true
					if pos+4 <= len(raw) && string(raw[pos:pos+4]) == "null" {
						pos += 4
					} else {
						v, tnext, tok := parseJSONInt(raw, pos)
						if !tok {
							return nil, 0, false, false
						}
						if v >= 0 {
							tokens = v
							known = true
						}
						pos = tnext
					}
				} else {
					snext, sok := skipJSONValue(raw, pos, 1)
					if !sok {
						return nil, 0, false, false
					}
					pos = snext
				}
				pos = skipJSONSpace(raw, pos)
				if pos >= len(raw) {
					return nil, 0, false, false
				}
				if raw[pos] == '}' {
					pos++
					break
				}
				if raw[pos] != ',' {
					return nil, 0, false, false
				}
				pos = skipJSONSpace(raw, pos+1)
			}

		default:
			snext, sok := skipJSONValue(raw, pos, 1)
			if !sok {
				return nil, 0, false, false
			}
			pos = snext
		}

		pos = skipJSONSpace(raw, pos)
		if pos >= len(raw) {
			return nil, 0, false, false
		}
		if raw[pos] == '}' {
			pos++
			break
		}
		if raw[pos] != ',' {
			return nil, 0, false, false
		}
		pos = skipJSONSpace(raw, pos+1)
	}

	pos = skipJSONSpace(raw, pos)
	if pos != len(raw) || !seenData || gotCount != count {
		return nil, 0, false, false
	}
	return vectors, tokens, known, true
}
