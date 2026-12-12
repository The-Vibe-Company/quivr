package httpapi

import (
	"encoding/json"
	"errors"
	"slices"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/publicerr"
)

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

// decodeObject handles objects whose keys are fixed by the command schema.
// Each known key has a bit. A duplicate replaces both the value and its
// validity, so a later valid occurrence can repair a schema error. Syntax
// errors and unknown keys (bit zero) cannot be repaired.
func (s *jsonScanner) decodeObject(required uint16, decode func(key []byte) (uint16, error)) (uint16, error) {
	var seen, invalid uint16
	err := s.decodeContainer('{', '}', func() error {
		key, keyErr := s.scanKey()
		if keyErr != nil {
			return keyErr
		}
		if err := s.expectColon(); err != nil {
			return err
		}
		start := s.pos
		bit, fieldErr := decode(key)
		if fieldErr != nil {
			if bit == 0 || !errors.Is(fieldErr, publicerr.InvalidSchema) {
				return fieldErr
			}
			// A decoder can reject a value before reaching its end.
			s.pos = start
			if err := s.skipValue(); err != nil {
				return err
			}
			invalid |= bit
		} else {
			invalid &^= bit
		}
		seen |= bit
		return nil
	})
	if err != nil {
		return 0, err
	}
	if invalid != 0 || seen&required != required {
		return 0, publicerr.InvalidSchema
	}
	return seen, nil
}

// Fixed schema containers count towards the same nesting limit as free-form
// values. Restore depth even when a rejected field is rescanned for duplicates.
func (s *jsonScanner) decodeContainer(open, close byte, read func() error) error {
	if s.pos >= len(s.data) {
		return errMalformedJSON
	}
	if s.data[s.pos] != open {
		return publicerr.InvalidSchema
	}
	if s.depth >= maxJSONNestingDepth {
		return errMalformedJSON
	}
	s.depth++
	defer func() { s.depth-- }()
	s.pos++
	s.skipWS()
	if s.pos < len(s.data) && s.data[s.pos] == close {
		s.pos++
		return nil
	}
	for {
		if s.pos >= len(s.data) {
			return errMalformedJSON
		}
		if err := read(); err != nil {
			return err
		}
		s.skipWS()
		if s.pos >= len(s.data) {
			return errMalformedJSON
		}
		switch s.data[s.pos] {
		case ',':
			s.pos++
			s.skipWS()
		case close:
			s.pos++
			return nil
		default:
			return errMalformedJSON
		}
	}
}

func decodeArray[T any](s *jsonScanner, read func() (T, error)) ([]T, error) {
	items := []T{}
	err := s.decodeContainer('[', ']', func() error {
		item, itemErr := read()
		if itemErr != nil {
			return itemErr
		}
		items = append(items, item)
		return nil
	})
	return items, err
}

func (s *jsonScanner) parseIngestCommand() (content.Command, error) {
	s.skipWS()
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
	var c content.Command
	_, err := s.decodeObject(cmdKey|cmdSource|cmdContent, func(key []byte) (uint16, error) {
		var err error
		switch string(key) {
		case "idempotency_key":
			c.Key, err = s.decodeNonEmptyString()
			return cmdKey, err
		case "source":
			c.Source, err = s.parseSourceIdentity()
			return cmdSource, err
		case "content":
			c.Content, c.Manifest, err = s.parseCommandContent(true)
			return cmdContent, err
		case "record_acl":
			c.ACL, err = s.parseRecordACL()
			return cmdACL, err
		case "source_revision":
			c.Revision, err = s.decodeNonEmptyString()
			return cmdRevision, err
		case "source_position":
			c.Position, err = s.decodeNonEmptyString()
			if err == nil && !isDecimalDigits(c.Position) {
				err = publicerr.InvalidSchema
			}
			return cmdPosition, err
		case "extensions":
			c.Extensions, err = s.parseExtensions()
			return cmdExtensions, err
		case "provenance":
			c.Provenance, err = s.parseProvenance()
			return cmdProvenance, err
		default:
			return 0, publicerr.InvalidSchema
		}
	})
	return c, err
}

func (s *jsonScanner) parseSourceIdentity() (content.Source, error) {
	const (
		srcCorpus uint16 = 1 << iota
		srcNamespace
		srcRecordKey
	)
	var out content.Source
	_, err := s.decodeObject(srcCorpus|srcNamespace|srcRecordKey, func(key []byte) (uint16, error) {
		var err error
		switch string(key) {
		case "corpus_id":
			out.CorpusID, err = s.decodeNonEmptyString()
			return srcCorpus, err
		case "namespace":
			out.Namespace, err = s.decodeNonEmptyString()
			return srcNamespace, err
		case "record_key":
			out.RecordKey, err = s.decodeNonEmptyString()
			return srcRecordKey, err
		default:
			return 0, publicerr.InvalidSchema
		}
	})
	return out, err
}

func (s *jsonScanner) parseRecordACL() ([]string, error) {
	const maxRecordACLItems = 64
	var acl []string
	err := s.decodeContainer('[', ']', func() error {
		if len(acl) >= maxRecordACLItems {
			return publicerr.InvalidSchema
		}
		principal, err := s.decodeNonEmptyString()
		if err != nil {
			return err
		}
		if !isVisibilityPrincipal(principal) || slices.Contains(acl, principal) {
			return publicerr.InvalidSchema
		}
		acl = append(acl, principal)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(acl) == 0 {
		return nil, publicerr.InvalidSchema
	}
	return acl, nil
}
