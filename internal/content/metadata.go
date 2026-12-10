package content

import (
	"context"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

// ProjectionMetadata extracts only declared, correctly typed filter values.
func ProjectionMetadata(v Version, fields []corpus.Field) map[string]any {
	r := sourceResolver{v: &v}
	out := map[string]any{}
	for _, f := range corpus.FilterFields(fields) {
		node, ok := fieldValue(&r, f)
		if !ok {
			continue
		}
		value, ok := corpus.FilterValue(node, f.Type, true)
		if ok {
			out[f.Name] = value
		}
	}
	return out
}

// CatalogMarkerKey names the entry of a Version's catalog metadata row that
// records which projection capabilities the writer had. It is not a filter
// field: its value is an object, which the filter value index ignores, and the
// name cannot be declared as a field.
const CatalogMarkerKey = "_projection"

// CatalogMetadata is what a publication stores in the catalog row of a Version:
// its filter values plus a marker that this writer projected metadata.persons.
// A previous binary does not know the field, so its publication of the same
// Version stores no marker, and the row then shows that its persons, if any,
// were not projected. The marker is stored with the values it vouches for, so
// whichever writer publishes last decides it, whatever the route or the
// generation flag said when the Corpus was created.
func CatalogMetadata(v Version, fields []corpus.Field) map[string]any {
	out := ProjectionMetadata(v, fields)
	out[CatalogMarkerKey] = map[string]any{"persons": true}
	return out
}

// PersonsMarkerJSON is the containment document that a catalog row carries
// when a persons-capable writer published it.
const PersonsMarkerJSON = `{"` + CatalogMarkerKey + `":{"persons":true}}`

// pointerValue walks RFC 6901 tokens from node and returns the addressed value
// exactly as the canonical JSON source view holds it. Containers already in
// their JSON-decoded form are walked in place; anything else (typed Go values,
// maps a key could alias after UTF-8 coercion) is decoded from its own JSON
// encoding first, so only the addressed subtree is ever re-encoded.
func pointerValue(node any, tokens []string) (any, bool) {
	for _, token := range tokens {
		var ok bool
		switch current := walkable(node, token).(type) {
		case map[string]any:
			node, ok = current[token]
		case []any:
			i, err := strconv.Atoi(token)
			ok = err == nil && i >= 0 && i < len(current) && strconv.Itoa(i) == token
			if ok {
				node = current[i]
			}
		}
		if !ok {
			return nil, false
		}
	}
	if decodedForm(node) {
		return node, true
	}
	return jsonView(node)
}

// walkable is node in its JSON-decoded shape for a lookup of token.
func walkable(node any, token string) any {
	switch current := node.(type) {
	case map[string]any:
		if exactKey(token) {
			return current
		}
	case []any, nil, bool, float64, string:
		return current
	}
	view, _ := jsonView(node)
	return view
}

// exactKey reports whether a direct map lookup of token matches the decoded
// view: encoding replaces invalid UTF-8 in keys with U+FFFD, so only a token
// that is valid and free of U+FFFD can never alias a coerced key.
func exactKey(token string) bool {
	return utf8.ValidString(token) && !strings.ContainsRune(token, utf8.RuneError)
}

// decodedForm reports whether node is already what json.Unmarshal into an any
// would produce from its encoding.
func decodedForm(node any) bool {
	switch value := node.(type) {
	case nil, bool:
		return true
	case float64:
		return !math.IsNaN(value) && !math.IsInf(value, 0)
	case string:
		return utf8.ValidString(value)
	case []any:
		if value == nil {
			return false
		}
		for _, item := range value {
			if !decodedForm(item) {
				return false
			}
		}
		return true
	case map[string]any:
		if value == nil {
			return false
		}
		for key, item := range value {
			if !utf8.ValidString(key) || !decodedForm(item) {
				return false
			}
		}
		return true
	}
	return false
}

// jsonView decodes value's JSON encoding into an any; it fails when value
// cannot be encoded.
func jsonView(value any) (any, bool) {
	b, err := json.Marshal(value)
	if err != nil {
		return nil, false
	}
	var view any
	if json.Unmarshal(b, &view) != nil {
		return nil, false
	}
	return view, true
}

// jsonString is s as it reads after a JSON round trip.
func jsonString(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	view, _ := jsonView(s)
	out, _ := view.(string)
	return out
}

// MetadataWriter stores the typed values a generation actually projected,
// before coverage/route activation makes them visible to catalog readers.
type MetadataWriter interface {
	SaveProjectionMetadata(ctx context.Context, org, versionID, generationID string, values map[string]any) error
}
