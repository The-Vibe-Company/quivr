package plugin

import (
	"encoding/json"
	"strconv"
	"unicode/utf8"
)

// marshalRerankRequest writes the two fixed request shapes directly into an
// owned slice. The HTTP transport can retain the body for asynchronous reads
// and retries, so the output bytes are never returned to a pool.
func marshalRerankRequest(cfg configuration, query string, docs []string) []byte {
	capacity := 64 + len(query)
	if cfg.RerankProtocol == "cohere" {
		capacity += len(cfg.RerankModel)
	} else {
		capacity += len(cfg.RerankInstruction)
	}
	for _, doc := range docs {
		// Allow for delimiters and a few escapes in each surrogate.
		capacity += len(doc) + 12
	}
	out := make([]byte, 0, capacity)
	if cfg.RerankProtocol == "cohere" {
		out = append(out, `{"model":`...)
		out = appendRerankJSONString(out, cfg.RerankModel)
		out = append(out, `,"query":`...)
		out = appendRerankJSONString(out, query)
		out = append(out, `,"documents":`...)
		out = appendRerankJSONDocs(out, docs)
		out = append(out, `,"top_n":`...)
		out = strconv.AppendInt(out, int64(len(docs)), 10)
	} else {
		out = append(out, `{"query":`...)
		out = appendRerankJSONString(out, query)
		out = append(out, `,"texts":`...)
		out = appendRerankJSONDocs(out, docs)
		out = append(out, `,"truncate":true`...)
		if cfg.RerankInstruction != "" {
			out = append(out, `,"instruction":`...)
			out = appendRerankJSONString(out, cfg.RerankInstruction)
		}
	}
	return append(out, '}')
}

func appendRerankJSONDocs(out []byte, docs []string) []byte {
	if docs == nil {
		return append(out, "null"...)
	}
	out = append(out, '[')
	for i, doc := range docs {
		if i > 0 {
			out = append(out, ',')
		}
		out = appendRerankJSONString(out, doc)
	}
	return append(out, ']')
}

var rerankJSONSafeASCII = func() (safe [256]bool) {
	for b := 0x20; b < utf8.RuneSelf; b++ {
		safe[b] = true
	}
	for _, b := range []byte{'"', '\\', '<', '>', '&'} {
		safe[b] = false
	}
	return safe
}()

func appendRerankJSONString(out []byte, text string) []byte {
	const hex = "0123456789abcdef"
	original := len(out)
	out = append(out, '"')
	start := 0
	for i := 0; i < len(text); {
		b := text[i]
		if rerankJSONSafeASCII[b] {
			i++
			continue
		}
		if b >= utf8.RuneSelf {
			// Most non-ASCII text is valid 2-byte Latin. Its rune is never
			// U+2028/U+2029 and never the malformed-byte replacement, so the
			// encoder can copy the width without the general decoder.
			if b >= 0xC2 && b < 0xE0 && i+1 < len(text) && text[i+1]&0xC0 == 0x80 {
				i += 2
				continue
			}
			r, width := utf8.DecodeRuneInString(text[i:])
			switch {
			case r == utf8.RuneError && width == 1:
				// Preserve the active encoding/json implementation's exact
				// replacement bytes for malformed UTF-8.
				quoted, _ := json.Marshal(text)
				return append(out[:original], quoted...)
			case r == '\u2028' || r == '\u2029':
				out = append(out, text[start:i]...)
				out = append(out, '\\', 'u', '2', '0', '2', hex[r&0xf])
				start = i + width
			}
			i += width
			continue
		}
		out = append(out, text[start:i]...)
		switch b {
		case '"', '\\':
			out = append(out, '\\', b)
		case '\n':
			out = append(out, '\\', 'n')
		case '\r':
			out = append(out, '\\', 'r')
		case '\t':
			out = append(out, '\\', 't')
		case '\b':
			out = append(out, '\\', 'b')
		case '\f':
			out = append(out, '\\', 'f')
		default:
			out = append(out, '\\', 'u', '0', '0', hex[b>>4], hex[b&0xf])
		}
		i++
		start = i
	}
	out = append(out, text[start:]...)
	return append(out, '"')
}
