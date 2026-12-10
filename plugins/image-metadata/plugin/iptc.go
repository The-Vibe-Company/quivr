package plugin

import (
	"bytes"
	"encoding/binary"
	"strings"
	"unicode/utf8"
)

const maxIPTCDatasets = 4096

// iptcData holds the IPTC IIM Application Record (record 2) datasets this
// plugin reads (IPTC IIM 4.2).
type iptcData struct {
	objectName  string   // 2:05
	keywords    []string // 2:25, repeatable
	dateCreated string   // 2:55, CCYYMMDD
	timeCreated string   // 2:60, HHMMSS±HHMM
	byline      []string // 2:80, repeatable
	city        string   // 2:90
	sublocation string   // 2:92
	state       string   // 2:95
	country     string   // 2:101
	headline    string   // 2:105
	credit      string   // 2:110
	source      string   // 2:115
	copyright   string   // 2:116
	caption     string   // 2:120
}

// parseIPTC reads standard-length IIM datasets. Extended-length datasets end
// the walk; none of the fields read here may use them.
func parseIPTC(b []byte) iptcData {
	var out iptcData
	utf8Declared := false
	pos := 0
	for n := 0; n < maxIPTCDatasets && pos+5 <= len(b); n++ {
		if b[pos] != 0x1c {
			return out
		}
		record, dataset := b[pos+1], b[pos+2]
		size := int(binary.BigEndian.Uint16(b[pos+3:]))
		if size&0x8000 != 0 || pos+5+size > len(b) {
			return out
		}
		raw := b[pos+5 : pos+5+size]
		pos += 5 + size
		if record == 1 && dataset == 90 {
			// Coded Character Set: ESC % G declares UTF-8.
			utf8Declared = len(raw) == 3 && raw[0] == 0x1b && raw[1] == '%' && raw[2] == 'G'
			continue
		}
		if record != 2 {
			continue
		}
		// Defer decoding and string allocation until the dataset is matched and
		// retained, so unread datasets, duplicate single-value fields, and
		// overflow list entries do no text decoding work.
		switch dataset {
		case 5:
			setOnce(&out.objectName, raw, utf8Declared)
		case 25:
			if len(out.keywords) < maxListValues {
				if out.keywords == nil {
					out.keywords = make([]string, 0, 4)
				}
				out.keywords = append(out.keywords, decodeIPTC(raw, utf8Declared))
			}
		case 55:
			setOnce(&out.dateCreated, raw, utf8Declared)
		case 60:
			setOnce(&out.timeCreated, raw, utf8Declared)
		case 80:
			if len(out.byline) < maxListValues {
				if out.byline == nil {
					out.byline = make([]string, 0, 2)
				}
				out.byline = append(out.byline, decodeIPTC(raw, utf8Declared))
			}
		case 90:
			setOnce(&out.city, raw, utf8Declared)
		case 92:
			setOnce(&out.sublocation, raw, utf8Declared)
		case 95:
			setOnce(&out.state, raw, utf8Declared)
		case 101:
			setOnce(&out.country, raw, utf8Declared)
		case 105:
			setOnce(&out.headline, raw, utf8Declared)
		case 110:
			setOnce(&out.credit, raw, utf8Declared)
		case 115:
			setOnce(&out.source, raw, utf8Declared)
		case 116:
			setOnce(&out.copyright, raw, utf8Declared)
		case 120:
			setOnce(&out.caption, raw, utf8Declared)
		}
	}
	return out
}

// setOnce keeps the first real value of a dataset: emptiness is judged
// after NULs and white space are trimmed, so a blank dataset never blocks a
// later one. Trimming runs on the raw bytes before allocating a string.
func setOnce(field *string, raw []byte, utf8Declared bool) {
	if *field != "" || len(raw) == 0 {
		return
	}
	if utf8Declared && utf8.Valid(raw) {
		raw = bytes.TrimSpace(trimEdgeNULs(raw))
		if len(raw) > 0 {
			*field = string(raw)
		}
		return
	}
	if i := bytes.IndexByte(raw, 0); i >= 0 {
		raw = raw[:i]
	}
	if len(raw) == 0 {
		return
	}
	if utf8.Valid(raw) {
		raw = bytes.TrimSpace(raw)
		if len(raw) > 0 {
			*field = string(raw)
		}
		return
	}
	raw = trimLatin1Space(raw)
	if len(raw) > 0 {
		*field = decodeLatin1(raw)
	}
}

func decodeIPTC(raw []byte, utf8Declared bool) string {
	if len(raw) == 0 {
		return ""
	}
	if utf8Declared && utf8.Valid(raw) {
		return string(raw)
	}
	if i := bytes.IndexByte(raw, 0); i >= 0 {
		raw = raw[:i]
	}
	if len(raw) == 0 {
		return ""
	}
	if utf8.Valid(raw) {
		return string(raw)
	}
	return decodeLatin1(raw)
}

func trimEdgeNULs(b []byte) []byte {
	start := 0
	for start < len(b) && b[start] == 0 {
		start++
	}
	end := len(b)
	for end > start && b[end-1] == 0 {
		end--
	}
	return b[start:end]
}

func isLatin1Space(c byte) bool {
	return c == ' ' || (c >= '\t' && c <= '\r') || c == 0x85 || c == 0xa0
}

func trimLatin1Space(b []byte) []byte {
	start := 0
	for start < len(b) && isLatin1Space(b[start]) {
		start++
	}
	end := len(b)
	for end > start && isLatin1Space(b[end-1]) {
		end--
	}
	return b[start:end]
}

// decodeLatin1 encodes ISO 8859-1 bytes as UTF-8 in a single allocation.
func decodeLatin1(b []byte) string {
	n := len(b)
	for _, c := range b {
		if c >= 0x80 {
			n++
		}
	}
	var sb strings.Builder
	sb.Grow(n)
	for _, c := range b {
		if c < 0x80 {
			sb.WriteByte(c)
		} else {
			sb.WriteByte(0xc0 | (c >> 6))
			sb.WriteByte(0x80 | (c & 0x3f))
		}
	}
	return sb.String()
}
