package httpapi

import (
	"encoding/json"
	"errors"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/publicerr"
)

func (s *jsonScanner) parseCommandContent(allowManifest bool) (content.Text, *content.Manifest, error) {
	const (
		fKind uint16 = 1 << iota
		fText
		fBlobID
		fMediaType
		fParts
		fRelations
	)
	var text content.Text
	var parts []content.Part
	var relations []content.Relation
	seen, err := s.decodeObject(fKind, func(key []byte) (uint16, error) {
		var err error
		switch string(key) {
		case "kind":
			text.Kind, err = s.decodeNonEmptyString()
			return fKind, err
		case "text":
			text.Text, err = s.decodeNonEmptyString()
			return fText, err
		case "blob_id":
			text.BlobID, err = s.decodeNonEmptyString()
			return fBlobID, err
		case "media_type":
			text.MediaType, err = s.decodeNonEmptyString()
			return fMediaType, err
		case "parts":
			if !allowManifest {
				return 0, publicerr.InvalidSchema
			}
			parts, err = decodeArray(s, s.parsePart)
			return fParts, err
		case "relations":
			if !allowManifest {
				return 0, publicerr.InvalidSchema
			}
			relations, err = decodeArray(s, s.parseRelation)
			return fRelations, err
		default:
			return 0, publicerr.InvalidSchema
		}
	})
	if err != nil {
		return content.Text{}, nil, err
	}
	switch {
	case text.Kind == "text" && seen == fKind|fText:
		return text, nil, nil
	case text.Kind == "blob" && seen == fKind|fBlobID|fMediaType:
		return text, nil, nil
	case allowManifest && text.Kind == "manifest" && seen&^fRelations == fKind|fParts && len(parts) > 0:
		if relations == nil {
			relations = []content.Relation{}
		}
		return text, &content.Manifest{Kind: "manifest", Parts: parts, Relations: relations}, nil
	default:
		return content.Text{}, nil, publicerr.InvalidSchema
	}
}

func (s *jsonScanner) parsePart() (content.Part, error) {
	const (
		pKey uint16 = 1 << iota
		pParentKey
		pRole
		pContent
		pExtensions
	)
	var part content.Part
	_, err := s.decodeObject(pKey|pRole|pContent, func(key []byte) (uint16, error) {
		var err error
		switch string(key) {
		case "key":
			part.Key, err = s.decodeNonEmptyString()
			return pKey, err
		case "parent_key":
			part.ParentKey, err = s.decodeNonEmptyString()
			return pParentKey, err
		case "role":
			part.Role, err = s.decodeNonEmptyString()
			return pRole, err
		case "content":
			part.Content, _, err = s.parseCommandContent(false)
			return pContent, err
		case "extensions":
			part.Extensions, err = s.parseExtensions()
			return pExtensions, err
		default:
			return 0, publicerr.InvalidSchema
		}
	})
	return part, err
}

func (s *jsonScanner) parseRelation() (content.Relation, error) {
	const (
		rType uint16 = 1 << iota
		rTarget
		rRevision
	)
	var relation content.Relation
	_, err := s.decodeObject(rType|rTarget, func(key []byte) (uint16, error) {
		var err error
		switch string(key) {
		case "type":
			relation.Type, err = s.decodeNonEmptyString()
			return rType, err
		case "target":
			relation.Target, err = s.parseSourceIdentity()
			return rTarget, err
		case "source_target_revision":
			relation.SourceTargetRevision, err = s.decodeNonEmptyString()
			return rRevision, err
		default:
			return 0, publicerr.InvalidSchema
		}
	})
	return relation, err
}

// Extension namespaces are dynamic. Keep invalid keys by name here, with
// the same last-value-wins rule as the fixed fields in decodeObject.
func (s *jsonScanner) parseExtensions() (content.Extensions, error) {
	out := make(content.Extensions)
	var invalid map[string]bool
	err := s.decodeContainer('{', '}', func() error {
		ns, keyErr := s.decodeString()
		if keyErr != nil {
			return keyErr
		}
		if err := s.expectColon(); err != nil {
			return err
		}
		start := s.pos
		ext, fieldErr := s.parseExtensionValue()
		if fieldErr != nil {
			if !errors.Is(fieldErr, publicerr.InvalidSchema) {
				return fieldErr
			}
			s.pos = start
			if err := s.skipValue(); err != nil {
				return err
			}
			if invalid == nil {
				invalid = make(map[string]bool)
			}
			invalid[ns] = true
		} else {
			out[ns] = ext
			delete(invalid, ns)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(invalid) > 0 {
		return nil, publicerr.InvalidSchema
	}
	return out, nil
}

func (s *jsonScanner) parseExtensionValue() (content.Extension, error) {
	const (
		eVersion uint16 = 1 << iota
		eData
	)
	var ext content.Extension
	_, err := s.decodeObject(eVersion|eData, func(key []byte) (uint16, error) {
		switch string(key) {
		case "schema_version":
			var err error
			ext.SchemaVersion, err = s.decodeNonEmptyString()
			return eVersion, err
		case "data":
			if s.pos >= len(s.data) {
				return eData, errMalformedJSON
			}
			if s.data[s.pos] != '{' {
				return eData, publicerr.InvalidSchema
			}
			start := s.pos
			if err := s.skipValue(); err != nil {
				return eData, err
			}
			// A repeated data object replaces the entire previous object.
			var data map[string]any
			if err := json.Unmarshal(s.data[start:s.pos], &data); err != nil {
				// Syntax was checked above. A number can still exceed float64.
				return eData, publicerr.InvalidSchema
			}
			ext.Data = data
			return eData, nil
		default:
			return 0, publicerr.InvalidSchema
		}
	})
	return ext, err
}

func (s *jsonScanner) parseProvenance() (map[string]any, error) {
	const (
		provProducer uint16 = 1 << iota
		provVersion
		provBlobIDs
	)
	out := map[string]any{}
	_, err := s.decodeObject(0, func(key []byte) (uint16, error) {
		var err error
		switch string(key) {
		case "producer":
			out["producer"], err = s.decodeNonEmptyString()
			return provProducer, err
		case "producer_version":
			out["producer_version"], err = s.decodeNonEmptyString()
			return provVersion, err
		case "source_blob_ids":
			out["source_blob_ids"], err = decodeArray(s, func() (any, error) { return s.decodeNonEmptyString() })
			return provBlobIDs, err
		default:
			// This includes normalization provenance, which is engine-owned.
			return 0, publicerr.InvalidSchema
		}
	})
	return out, err
}
