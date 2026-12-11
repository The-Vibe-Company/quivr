package httpapi

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"strings"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/publicerr"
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

// parseBatchEnvelope validates the top-level BatchRequest envelope in a single
// zero-copy pass over payload, returning trimmed byte slices pointing directly
// into payload for each element of "items".
func parseBatchEnvelope(payload []byte, entries *[maxBatchEntries][]byte) ([][]byte, error) {
	s := jsonScanner{data: payload}
	s.skipWS()
	if s.pos >= len(payload) {
		return nil, publicerr.MalformedJson
	}
	if payload[s.pos] != '{' {
		// Valid non-object JSON (e.g. a bare array) violates BatchRequest's
		// object schema; malformed syntax remains malformed_json.
		if err := s.skipValue(); err != nil {
			return nil, publicerr.MalformedJson
		}
		s.skipWS()
		if s.pos != len(payload) {
			return nil, publicerr.MalformedJson
		}
		return nil, publicerr.InvalidSchema
	}
	s.pos++ // consume '{'
	s.depth = 1
	s.skipWS()

	var (
		count         int
		seenItems     bool
		itemsIsArray  bool
		extraKey      bool
		extraKeysSeen map[string]struct{}
	)
	if s.pos < len(payload) && payload[s.pos] == '}' {
		s.pos++
	} else {
		for {
			keyBytes, err := s.scanKey()
			if err != nil {
				return nil, publicerr.MalformedJson
			}
			isItems := string(keyBytes) == "items"
			if isItems {
				if seenItems {
					return nil, publicerr.MalformedJson
				}
				seenItems = true
			} else {
				extraKey = true
				if extraKeysSeen == nil {
					extraKeysSeen = make(map[string]struct{}, 4)
				}
				k := string(keyBytes)
				if _, dup := extraKeysSeen[k]; dup {
					return nil, publicerr.MalformedJson
				}
				extraKeysSeen[k] = struct{}{}
			}
			if err := s.expectColon(); err != nil {
				return nil, publicerr.MalformedJson
			}
			if isItems && s.pos < len(payload) && payload[s.pos] == '[' {
				itemsIsArray = true
				count, err = s.scanBatchItems(entries)
				if err != nil {
					return nil, publicerr.MalformedJson
				}
			} else {
				if err := s.skipValue(); err != nil {
					return nil, publicerr.MalformedJson
				}
			}
			s.skipWS()
			if s.pos >= len(payload) {
				return nil, publicerr.MalformedJson
			}
			if payload[s.pos] == ',' {
				s.pos++
				s.skipWS()
				continue
			}
			if payload[s.pos] == '}' {
				s.pos++
				break
			}
			return nil, publicerr.MalformedJson
		}
	}
	s.skipWS()
	if s.pos != len(payload) {
		return nil, publicerr.MalformedJson
	}
	if !seenItems || !itemsIsArray {
		return nil, publicerr.InvalidSchema
	}
	if count > maxBatchEntries {
		return nil, publicerr.BatchTooLarge
	}
	if extraKey || count == 0 {
		return nil, publicerr.InvalidSchema
	}
	return entries[:count], nil
}

// scanBatchItems keeps only the spans the handler could actually consume.
// Count the rest and validate their syntax too. Malformed JSON anywhere in
// the request takes priority over an oversized batch.
func (s *jsonScanner) scanBatchItems(entries *[maxBatchEntries][]byte) (int, error) {
	s.depth++
	s.pos++ // '['
	s.skipWS()
	if s.pos < len(s.data) && s.data[s.pos] == ']' {
		s.pos++
		s.depth--
		return 0, nil
	}
	for count := 0; ; count++ {
		start := s.pos
		if err := s.skipValue(); err != nil {
			return 0, err
		}
		if count < len(entries) {
			entries[count] = s.data[start:s.pos]
		}
		s.skipWS()
		if s.pos >= len(s.data) {
			return 0, errMalformedJSON
		}
		switch s.data[s.pos] {
		case ',':
			s.pos++
			s.skipWS()
		case ']':
			s.pos++
			s.depth--
			return count + 1, nil
		default:
			return 0, errMalformedJSON
		}
	}
}

// decodeIngestCommand parses and validates one IngestCommand directly into
// content.Command in a single pass, enforcing every constraint declared in
// contracts/http/v0/openapi.yaml#IngestCommand and
// contracts/shared/v0/manifest.schema.json.
//
// Duplicate keys within any command object follow a consistent last-value-wins
// policy (matching JSON Schema map decoding): an invalid value on a known key
// is skipped (still syntax-validated) and only fails validation if no later
// duplicate of that key supplies a valid value.
//
// When checkSyntaxOnError is true (single-record POST /v0/records), malformed
// JSON syntax takes precedence over schema violations (returning
// publicerr.MalformedJson vs publicerr.InvalidSchema). For batch entries whose
// envelope was already syntax-validated, checkSyntaxOnError is false.
func decodeIngestCommand(raw []byte, checkSyntaxOnError bool) (content.Command, error) {
	s := jsonScanner{data: raw}
	cmd, err := s.parseIngestCommand()
	if err != nil {
		if checkSyntaxOnError {
			if errors.Is(err, errMalformedJSON) || !json.Valid(raw) {
				return content.Command{}, publicerr.MalformedJson
			}
		}
		return content.Command{}, publicerr.InvalidSchema
	}
	s.skipWS()
	if s.pos != len(raw) {
		if checkSyntaxOnError {
			return content.Command{}, publicerr.MalformedJson
		}
		return content.Command{}, publicerr.InvalidSchema
	}
	return cmd, nil
}

func (s *jsonScanner) parseIngestCommand() (content.Command, error) {
	s.skipWS()
	if s.pos >= len(s.data) {
		return content.Command{}, errMalformedJSON
	}
	if s.data[s.pos] != '{' {
		return content.Command{}, publicerr.InvalidSchema
	}
	s.pos++
	s.skipWS()
	if s.pos >= len(s.data) {
		return content.Command{}, errMalformedJSON
	}
	if s.data[s.pos] == '}' {
		s.pos++
		return content.Command{}, publicerr.InvalidSchema
	}

	const (
		cmdKey uint16 = 1 << iota
		cmdSource
		cmdContent
		cmdACL
		cmdRevision
		cmdPosition
		cmdExtensions
		cmdProvenance
	)
	var (
		c       content.Command
		seen    uint16
		invalid uint16
	)

	for {
		key, err := s.scanKey()
		if err != nil {
			return content.Command{}, err
		}
		if err := s.expectColon(); err != nil {
			return content.Command{}, err
		}
		valStart := s.pos
		var bit uint16
		switch string(key) {
		case "idempotency_key":
			bit = cmdKey
			var v string
			v, err = s.decodeNonEmptyString()
			if err == nil {
				c.Key = v
			}
		case "source":
			bit = cmdSource
			var src content.Source
			src, err = s.parseSourceIdentity()
			if err == nil {
				c.Source = src
			}
		case "content":
			bit = cmdContent
			var text content.Text
			var manifest *content.Manifest
			text, manifest, err = s.parseCommandContent(true)
			if err == nil {
				c.Content = text
				c.Manifest = manifest
			}
		case "record_acl":
			bit = cmdACL
			var acl []string
			acl, err = s.parseRecordACL()
			if err == nil {
				c.ACL = acl
			}
		case "source_revision":
			bit = cmdRevision
			var v string
			v, err = s.decodeNonEmptyString()
			if err == nil {
				c.Revision = v
			}
		case "source_position":
			bit = cmdPosition
			var v string
			v, err = s.decodeNonEmptyString()
			if err == nil && !isDecimalDigits(v) {
				err = publicerr.InvalidSchema
			}
			if err == nil {
				c.Position = v
			}
		case "extensions":
			bit = cmdExtensions
			var ext content.Extensions
			ext, err = s.parseExtensions()
			if err == nil {
				c.Extensions = ext
			}
		case "provenance":
			bit = cmdProvenance
			var prov map[string]any
			prov, err = s.parseProvenance()
			if err == nil {
				c.Provenance = prov
			}
		default:
			return content.Command{}, publicerr.InvalidSchema
		}
		if err != nil {
			if !errors.Is(err, publicerr.InvalidSchema) {
				return content.Command{}, err
			}
			// Preserve legacy last-value-wins semantics on duplicate keys: skip
			// this syntactically valid value and mark the field invalid unless a
			// later duplicate key supplies a valid value.
			s.pos = valStart
			if skipErr := s.skipValue(); skipErr != nil {
				return content.Command{}, skipErr
			}
			seen |= bit
			invalid |= bit
		} else {
			seen |= bit
			invalid &^= bit
		}

		s.skipWS()
		if s.pos >= len(s.data) {
			return content.Command{}, errMalformedJSON
		}
		if s.data[s.pos] == ',' {
			s.pos++
			s.skipWS()
			continue
		}
		if s.data[s.pos] == '}' {
			s.pos++
			break
		}
		return content.Command{}, errMalformedJSON
	}

	const required = cmdKey | cmdSource | cmdContent
	if invalid != 0 || seen&required != required {
		return content.Command{}, publicerr.InvalidSchema
	}
	return c, nil
}

func (s *jsonScanner) decodeNonEmptyString() (string, error) {
	if s.pos >= len(s.data) {
		return "", errMalformedJSON
	}
	if s.data[s.pos] != '"' {
		return "", publicerr.InvalidSchema
	}
	v, err := s.decodeString()
	if err != nil {
		return "", err
	}
	if len(v) == 0 {
		return "", publicerr.InvalidSchema
	}
	return v, nil
}

func (s *jsonScanner) parseSourceIdentity() (content.Source, error) {
	if s.pos >= len(s.data) {
		return content.Source{}, errMalformedJSON
	}
	if s.data[s.pos] != '{' {
		return content.Source{}, publicerr.InvalidSchema
	}
	s.pos++
	s.skipWS()
	if s.pos >= len(s.data) {
		return content.Source{}, errMalformedJSON
	}
	if s.data[s.pos] == '}' {
		s.pos++
		return content.Source{}, publicerr.InvalidSchema
	}
	const (
		srcCorpus uint8 = 1 << iota
		srcNamespace
		srcRecordKey
	)
	var (
		out     content.Source
		seen    uint8
		invalid uint8
	)
	for {
		key, err := s.scanKey()
		if err != nil {
			return content.Source{}, err
		}
		if err := s.expectColon(); err != nil {
			return content.Source{}, err
		}
		valStart := s.pos
		var bit uint8
		switch string(key) {
		case "corpus_id":
			bit = srcCorpus
			var v string
			v, err = s.decodeNonEmptyString()
			if err == nil {
				out.CorpusID = v
			}
		case "namespace":
			bit = srcNamespace
			var v string
			v, err = s.decodeNonEmptyString()
			if err == nil {
				out.Namespace = v
			}
		case "record_key":
			bit = srcRecordKey
			var v string
			v, err = s.decodeNonEmptyString()
			if err == nil {
				out.RecordKey = v
			}
		default:
			return content.Source{}, publicerr.InvalidSchema
		}
		if err != nil {
			if !errors.Is(err, publicerr.InvalidSchema) {
				return content.Source{}, err
			}
			s.pos = valStart
			if skipErr := s.skipValue(); skipErr != nil {
				return content.Source{}, skipErr
			}
			seen |= bit
			invalid |= bit
		} else {
			seen |= bit
			invalid &^= bit
		}
		s.skipWS()
		if s.pos >= len(s.data) {
			return content.Source{}, errMalformedJSON
		}
		if s.data[s.pos] == ',' {
			s.pos++
			s.skipWS()
			continue
		}
		if s.data[s.pos] == '}' {
			s.pos++
			break
		}
		return content.Source{}, errMalformedJSON
	}
	if invalid != 0 || seen != (srcCorpus|srcNamespace|srcRecordKey) {
		return content.Source{}, publicerr.InvalidSchema
	}
	return out, nil
}

func (s *jsonScanner) parseCommandContent(allowManifest bool) (content.Text, *content.Manifest, error) {
	if s.pos >= len(s.data) {
		return content.Text{}, nil, errMalformedJSON
	}
	if s.data[s.pos] != '{' {
		return content.Text{}, nil, publicerr.InvalidSchema
	}
	s.pos++
	s.skipWS()
	if s.pos >= len(s.data) {
		return content.Text{}, nil, errMalformedJSON
	}
	if s.data[s.pos] == '}' {
		s.pos++
		return content.Text{}, nil, publicerr.InvalidSchema
	}
	const (
		fKind uint8 = 1 << iota
		fText
		fBlobID
		fMediaType
		fParts
		fRelations
	)
	var (
		seen      uint8
		invalid   uint8
		kind      string
		text      string
		blobID    string
		mediaType string
		parts     []content.Part
		relations []content.Relation
	)
	for {
		key, err := s.scanKey()
		if err != nil {
			return content.Text{}, nil, err
		}
		if err := s.expectColon(); err != nil {
			return content.Text{}, nil, err
		}
		valStart := s.pos
		var bit uint8
		switch string(key) {
		case "kind":
			bit = fKind
			var v string
			v, err = s.decodeNonEmptyString()
			if err == nil {
				kind = v
			}
		case "text":
			bit = fText
			var v string
			v, err = s.decodeNonEmptyString()
			if err == nil {
				text = v
			}
		case "blob_id":
			bit = fBlobID
			var v string
			v, err = s.decodeNonEmptyString()
			if err == nil {
				blobID = v
			}
		case "media_type":
			bit = fMediaType
			var v string
			v, err = s.decodeNonEmptyString()
			if err == nil {
				mediaType = v
			}
		case "parts":
			if !allowManifest {
				return content.Text{}, nil, publicerr.InvalidSchema
			}
			bit = fParts
			var p []content.Part
			p, err = s.parseParts()
			if err == nil {
				parts = p
			}
		case "relations":
			if !allowManifest {
				return content.Text{}, nil, publicerr.InvalidSchema
			}
			bit = fRelations
			var r []content.Relation
			r, err = s.parseRelations()
			if err == nil {
				relations = r
			}
		default:
			return content.Text{}, nil, publicerr.InvalidSchema
		}
		if err != nil {
			if !errors.Is(err, publicerr.InvalidSchema) {
				return content.Text{}, nil, err
			}
			s.pos = valStart
			if skipErr := s.skipValue(); skipErr != nil {
				return content.Text{}, nil, skipErr
			}
			seen |= bit
			invalid |= bit
		} else {
			seen |= bit
			invalid &^= bit
		}
		s.skipWS()
		if s.pos >= len(s.data) {
			return content.Text{}, nil, errMalformedJSON
		}
		if s.data[s.pos] == ',' {
			s.pos++
			s.skipWS()
			continue
		}
		if s.data[s.pos] == '}' {
			s.pos++
			break
		}
		return content.Text{}, nil, errMalformedJSON
	}

	if invalid != 0 {
		return content.Text{}, nil, publicerr.InvalidSchema
	}
	switch kind {
	case "text":
		if seen != (fKind | fText) {
			return content.Text{}, nil, publicerr.InvalidSchema
		}
		return content.Text{Kind: "text", Text: text}, nil, nil
	case "blob":
		if seen != (fKind | fBlobID | fMediaType) {
			return content.Text{}, nil, publicerr.InvalidSchema
		}
		return content.Text{Kind: "blob", BlobID: blobID, MediaType: mediaType}, nil, nil
	case "manifest":
		if !allowManifest || seen&^(fKind|fParts|fRelations) != 0 || seen&(fKind|fParts) != (fKind|fParts) || len(parts) == 0 {
			return content.Text{}, nil, publicerr.InvalidSchema
		}
		if relations == nil {
			relations = []content.Relation{}
		}
		return content.Text{Kind: "manifest"}, &content.Manifest{Kind: "manifest", Parts: parts, Relations: relations}, nil
	default:
		return content.Text{}, nil, publicerr.InvalidSchema
	}
}

func (s *jsonScanner) parseParts() ([]content.Part, error) {
	if s.pos >= len(s.data) {
		return nil, errMalformedJSON
	}
	if s.data[s.pos] != '[' {
		return nil, publicerr.InvalidSchema
	}
	s.pos++
	s.skipWS()
	if s.pos >= len(s.data) {
		return nil, errMalformedJSON
	}
	if s.data[s.pos] == ']' {
		s.pos++
		return nil, publicerr.InvalidSchema // minItems: 1
	}
	parts := make([]content.Part, 0, 4)
	for {
		p, err := s.parsePart()
		if err != nil {
			return nil, err
		}
		parts = append(parts, p)
		s.skipWS()
		if s.pos >= len(s.data) {
			return nil, errMalformedJSON
		}
		if s.data[s.pos] == ',' {
			s.pos++
			s.skipWS()
			continue
		}
		if s.data[s.pos] == ']' {
			s.pos++
			break
		}
		return nil, errMalformedJSON
	}
	return parts, nil
}

func (s *jsonScanner) parsePart() (content.Part, error) {
	if s.pos >= len(s.data) {
		return content.Part{}, errMalformedJSON
	}
	if s.data[s.pos] != '{' {
		return content.Part{}, publicerr.InvalidSchema
	}
	s.pos++
	s.skipWS()
	if s.pos >= len(s.data) {
		return content.Part{}, errMalformedJSON
	}
	if s.data[s.pos] == '}' {
		s.pos++
		return content.Part{}, publicerr.InvalidSchema
	}
	const (
		pKey uint8 = 1 << iota
		pParentKey
		pRole
		pContent
		pExtensions
	)
	var (
		out     content.Part
		seen    uint8
		invalid uint8
	)
	for {
		key, err := s.scanKey()
		if err != nil {
			return content.Part{}, err
		}
		if err := s.expectColon(); err != nil {
			return content.Part{}, err
		}
		valStart := s.pos
		var bit uint8
		switch string(key) {
		case "key":
			bit = pKey
			var v string
			v, err = s.decodeNonEmptyString()
			if err == nil {
				out.Key = v
			}
		case "parent_key":
			bit = pParentKey
			var v string
			v, err = s.decodeNonEmptyString()
			if err == nil {
				out.ParentKey = v
			}
		case "role":
			bit = pRole
			var v string
			v, err = s.decodeNonEmptyString()
			if err == nil {
				out.Role = v
			}
		case "content":
			bit = pContent
			var text content.Text
			text, _, err = s.parseCommandContent(false)
			if err == nil {
				out.Content = text
			}
		case "extensions":
			bit = pExtensions
			var ext content.Extensions
			ext, err = s.parseExtensions()
			if err == nil {
				out.Extensions = ext
			}
		default:
			return content.Part{}, publicerr.InvalidSchema
		}
		if err != nil {
			if !errors.Is(err, publicerr.InvalidSchema) {
				return content.Part{}, err
			}
			s.pos = valStart
			if skipErr := s.skipValue(); skipErr != nil {
				return content.Part{}, skipErr
			}
			seen |= bit
			invalid |= bit
		} else {
			seen |= bit
			invalid &^= bit
		}
		s.skipWS()
		if s.pos >= len(s.data) {
			return content.Part{}, errMalformedJSON
		}
		if s.data[s.pos] == ',' {
			s.pos++
			s.skipWS()
			continue
		}
		if s.data[s.pos] == '}' {
			s.pos++
			break
		}
		return content.Part{}, errMalformedJSON
	}
	const required = pKey | pRole | pContent
	if invalid != 0 || seen&required != required {
		return content.Part{}, publicerr.InvalidSchema
	}
	return out, nil
}

func (s *jsonScanner) parseRelations() ([]content.Relation, error) {
	if s.pos >= len(s.data) {
		return nil, errMalformedJSON
	}
	if s.data[s.pos] != '[' {
		return nil, publicerr.InvalidSchema
	}
	s.pos++
	s.skipWS()
	if s.pos >= len(s.data) {
		return nil, errMalformedJSON
	}
	if s.data[s.pos] == ']' {
		s.pos++
		return []content.Relation{}, nil
	}
	relations := make([]content.Relation, 0, 4)
	for {
		r, err := s.parseRelation()
		if err != nil {
			return nil, err
		}
		relations = append(relations, r)
		s.skipWS()
		if s.pos >= len(s.data) {
			return nil, errMalformedJSON
		}
		if s.data[s.pos] == ',' {
			s.pos++
			s.skipWS()
			continue
		}
		if s.data[s.pos] == ']' {
			s.pos++
			break
		}
		return nil, errMalformedJSON
	}
	return relations, nil
}

func (s *jsonScanner) parseRelation() (content.Relation, error) {
	if s.pos >= len(s.data) {
		return content.Relation{}, errMalformedJSON
	}
	if s.data[s.pos] != '{' {
		return content.Relation{}, publicerr.InvalidSchema
	}
	s.pos++
	s.skipWS()
	if s.pos >= len(s.data) {
		return content.Relation{}, errMalformedJSON
	}
	if s.data[s.pos] == '}' {
		s.pos++
		return content.Relation{}, publicerr.InvalidSchema
	}
	const (
		rType uint8 = 1 << iota
		rTarget
		rRevision
	)
	var (
		out     content.Relation
		seen    uint8
		invalid uint8
	)
	for {
		key, err := s.scanKey()
		if err != nil {
			return content.Relation{}, err
		}
		if err := s.expectColon(); err != nil {
			return content.Relation{}, err
		}
		valStart := s.pos
		var bit uint8
		switch string(key) {
		case "type":
			bit = rType
			var v string
			v, err = s.decodeNonEmptyString()
			if err == nil {
				out.Type = v
			}
		case "target":
			bit = rTarget
			var src content.Source
			src, err = s.parseSourceIdentity()
			if err == nil {
				out.Target = src
			}
		case "source_target_revision":
			bit = rRevision
			var v string
			v, err = s.decodeNonEmptyString()
			if err == nil {
				out.SourceTargetRevision = v
			}
		default:
			return content.Relation{}, publicerr.InvalidSchema
		}
		if err != nil {
			if !errors.Is(err, publicerr.InvalidSchema) {
				return content.Relation{}, err
			}
			s.pos = valStart
			if skipErr := s.skipValue(); skipErr != nil {
				return content.Relation{}, skipErr
			}
			seen |= bit
			invalid |= bit
		} else {
			seen |= bit
			invalid &^= bit
		}
		s.skipWS()
		if s.pos >= len(s.data) {
			return content.Relation{}, errMalformedJSON
		}
		if s.data[s.pos] == ',' {
			s.pos++
			s.skipWS()
			continue
		}
		if s.data[s.pos] == '}' {
			s.pos++
			break
		}
		return content.Relation{}, errMalformedJSON
	}
	const required = rType | rTarget
	if invalid != 0 || seen&required != required {
		return content.Relation{}, publicerr.InvalidSchema
	}
	return out, nil
}

func (s *jsonScanner) parseExtensions() (content.Extensions, error) {
	if s.pos >= len(s.data) {
		return nil, errMalformedJSON
	}
	if s.data[s.pos] != '{' {
		return nil, publicerr.InvalidSchema
	}
	s.pos++
	s.skipWS()
	if s.pos >= len(s.data) {
		return nil, errMalformedJSON
	}
	out := make(content.Extensions)
	if s.data[s.pos] == '}' {
		s.pos++
		return out, nil
	}
	var invalidKeys map[string]struct{}
	for {
		ns, err := s.decodeString()
		if err != nil {
			return nil, err
		}
		if err := s.expectColon(); err != nil {
			return nil, err
		}
		valStart := s.pos
		ext, err := s.parseExtensionValue()
		if err != nil {
			if !errors.Is(err, publicerr.InvalidSchema) {
				return nil, err
			}
			s.pos = valStart
			if skipErr := s.skipValue(); skipErr != nil {
				return nil, skipErr
			}
			if invalidKeys == nil {
				invalidKeys = make(map[string]struct{}, 2)
			}
			invalidKeys[ns] = struct{}{}
		} else {
			out[ns] = ext
			if invalidKeys != nil {
				delete(invalidKeys, ns)
			}
		}
		s.skipWS()
		if s.pos >= len(s.data) {
			return nil, errMalformedJSON
		}
		if s.data[s.pos] == ',' {
			s.pos++
			s.skipWS()
			continue
		}
		if s.data[s.pos] == '}' {
			s.pos++
			break
		}
		return nil, errMalformedJSON
	}
	if len(invalidKeys) > 0 {
		return nil, publicerr.InvalidSchema
	}
	return out, nil
}

func (s *jsonScanner) parseExtensionValue() (content.Extension, error) {
	if s.pos >= len(s.data) {
		return content.Extension{}, errMalformedJSON
	}
	if s.data[s.pos] != '{' {
		return content.Extension{}, publicerr.InvalidSchema
	}
	s.pos++
	s.skipWS()
	if s.pos >= len(s.data) {
		return content.Extension{}, errMalformedJSON
	}
	if s.data[s.pos] == '}' {
		s.pos++
		return content.Extension{}, publicerr.InvalidSchema
	}
	const (
		eVersion uint8 = 1 << iota
		eData
	)
	var (
		out     content.Extension
		seen    uint8
		invalid uint8
	)
	for {
		key, err := s.scanKey()
		if err != nil {
			return content.Extension{}, err
		}
		if err := s.expectColon(); err != nil {
			return content.Extension{}, err
		}
		valStart := s.pos
		var bit uint8
		switch string(key) {
		case "schema_version":
			bit = eVersion
			var v string
			v, err = s.decodeNonEmptyString()
			if err == nil {
				out.SchemaVersion = v
			}
		case "data":
			bit = eData
			if s.pos >= len(s.data) {
				err = errMalformedJSON
			} else if s.data[s.pos] != '{' {
				err = publicerr.InvalidSchema
			} else {
				start := s.pos
				if err = s.skipValue(); err == nil {
					var data map[string]any
					if uErr := json.Unmarshal(s.data[start:s.pos], &data); uErr != nil {
						err = errMalformedJSON
					} else {
						out.Data = data
					}
				}
			}
		default:
			return content.Extension{}, publicerr.InvalidSchema
		}
		if err != nil {
			if !errors.Is(err, publicerr.InvalidSchema) {
				return content.Extension{}, err
			}
			s.pos = valStart
			if skipErr := s.skipValue(); skipErr != nil {
				return content.Extension{}, skipErr
			}
			seen |= bit
			invalid |= bit
		} else {
			seen |= bit
			invalid &^= bit
		}
		s.skipWS()
		if s.pos >= len(s.data) {
			return content.Extension{}, errMalformedJSON
		}
		if s.data[s.pos] == ',' {
			s.pos++
			s.skipWS()
			continue
		}
		if s.data[s.pos] == '}' {
			s.pos++
			break
		}
		return content.Extension{}, errMalformedJSON
	}
	if invalid != 0 || seen != (eVersion|eData) {
		return content.Extension{}, publicerr.InvalidSchema
	}
	return out, nil
}

func (s *jsonScanner) parseProvenance() (map[string]any, error) {
	if s.pos >= len(s.data) {
		return nil, errMalformedJSON
	}
	if s.data[s.pos] != '{' {
		return nil, publicerr.InvalidSchema
	}
	s.pos++
	s.skipWS()
	if s.pos >= len(s.data) {
		return nil, errMalformedJSON
	}
	out := map[string]any{}
	if s.data[s.pos] == '}' {
		s.pos++
		return out, nil
	}
	const (
		provProducer uint8 = 1 << iota
		provVersion
		provBlobIDs
		provNormalization
	)
	var invalid uint8
	for {
		key, err := s.scanKey()
		if err != nil {
			return nil, err
		}
		if err := s.expectColon(); err != nil {
			return nil, err
		}
		valStart := s.pos
		var bit uint8
		switch string(key) {
		case "producer":
			bit = provProducer
			var v string
			v, err = s.decodeNonEmptyString()
			if err == nil {
				out["producer"] = v
			}
		case "producer_version":
			bit = provVersion
			var v string
			v, err = s.decodeNonEmptyString()
			if err == nil {
				out["producer_version"] = v
			}
		case "source_blob_ids":
			bit = provBlobIDs
			var ids []any
			ids, err = s.parseSourceBlobIDs()
			if err == nil {
				out["source_blob_ids"] = ids
			}
		case "normalization":
			// Engine-owned: rejected on input (same InvalidSchema outcome as
			// commandFromTransport rejecting in.Provenance.Normalization != nil).
			bit = provNormalization
			err = publicerr.InvalidSchema
		default:
			return nil, publicerr.InvalidSchema
		}
		if err != nil {
			if !errors.Is(err, publicerr.InvalidSchema) {
				return nil, err
			}
			s.pos = valStart
			if skipErr := s.skipValue(); skipErr != nil {
				return nil, skipErr
			}
			invalid |= bit
		} else {
			invalid &^= bit
		}
		s.skipWS()
		if s.pos >= len(s.data) {
			return nil, errMalformedJSON
		}
		if s.data[s.pos] == ',' {
			s.pos++
			s.skipWS()
			continue
		}
		if s.data[s.pos] == '}' {
			s.pos++
			break
		}
		return nil, errMalformedJSON
	}
	if invalid != 0 {
		return nil, publicerr.InvalidSchema
	}
	return out, nil
}

func (s *jsonScanner) parseSourceBlobIDs() ([]any, error) {
	if s.pos >= len(s.data) {
		return nil, errMalformedJSON
	}
	if s.data[s.pos] != '[' {
		return nil, publicerr.InvalidSchema
	}
	s.pos++
	s.skipWS()
	if s.pos >= len(s.data) {
		return nil, errMalformedJSON
	}
	ids := []any{}
	if s.data[s.pos] == ']' {
		s.pos++
		return ids, nil
	}
	for {
		v, err := s.decodeNonEmptyString()
		if err != nil {
			return nil, err
		}
		ids = append(ids, v)
		s.skipWS()
		if s.pos >= len(s.data) {
			return nil, errMalformedJSON
		}
		if s.data[s.pos] == ',' {
			s.pos++
			s.skipWS()
			continue
		}
		if s.data[s.pos] == ']' {
			s.pos++
			break
		}
		return nil, errMalformedJSON
	}
	return ids, nil
}

func (s *jsonScanner) parseRecordACL() ([]string, error) {
	if s.pos >= len(s.data) {
		return nil, errMalformedJSON
	}
	if s.data[s.pos] != '[' {
		return nil, publicerr.InvalidSchema
	}
	s.pos++
	s.skipWS()
	if s.pos >= len(s.data) {
		return nil, errMalformedJSON
	}
	if s.data[s.pos] == ']' {
		s.pos++
		return nil, publicerr.InvalidSchema // minItems: 1
	}
	const maxRecordACLItems = 64
	acl := make([]string, 0, 4)
	for {
		v, err := s.decodeNonEmptyString()
		if err != nil {
			return nil, err
		}
		if !isVisibilityPrincipal(v) {
			return nil, publicerr.InvalidSchema
		}
		if len(acl) >= maxRecordACLItems {
			return nil, publicerr.InvalidSchema
		}
		for _, prev := range acl {
			if prev == v {
				return nil, publicerr.InvalidSchema // uniqueItems: true
			}
		}
		acl = append(acl, v)
		s.skipWS()
		if s.pos >= len(s.data) {
			return nil, errMalformedJSON
		}
		if s.data[s.pos] == ',' {
			s.pos++
			s.skipWS()
			continue
		}
		if s.data[s.pos] == ']' {
			s.pos++
			break
		}
		return nil, errMalformedJSON
	}
	return acl, nil
}

func isDecimalDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// isVisibilityPrincipal matches ^[A-Za-z0-9_.-]{1,32}:[A-Za-z0-9_.-]{1,128}$.
func isVisibilityPrincipal(s string) bool {
	colon := -1
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ':' {
			if colon >= 0 {
				return false
			}
			colon = i
			continue
		}
		if !isPrincipalChar(c) {
			return false
		}
	}
	if colon < 1 || colon > 32 {
		return false
	}
	rightLen := len(s) - colon - 1
	return rightLen >= 1 && rightLen <= 128
}

func isPrincipalChar(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '.' || c == '-'
}
