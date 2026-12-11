package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/publicerr"
	transport "github.com/The-Vibe-Company/quivr/internal/transport/generated"
)

const (
	maxFacetCorpora         = 16
	maxFacetFields          = 16
	maxFacetFieldLimit      = 100
	maxFacetFilterStrings   = 50
	maxFacetFilterStringLen = 200
	// Cap whole-payload string aliasing so large whitespace-padded payloads
	// never stay pinned by decoded strings.
	facetDecodeAliasMaxBytes = 4096
)

const maxConcurrentFacets = 8

// Wait briefly for an in-flight facet slot before rejecting a burst (for
// example, an explorer page issuing more than maxConcurrentFacets reads at once).
const facetAdmissionWait = 250 * time.Millisecond

// Exact aggregation has more work than one bounded catalog page. Keep response
// headroom within the server's 30-second write deadline.
const facetTimeout = 25 * time.Second

func (a *API) CountFacets(ctx context.Context, in transport.CountFacetsRequestObject) (transport.CountFacetsResponseObject, error) {
	return transport.CountFacetsResponseFunc(func(w http.ResponseWriter) { a.countFacets(w, in.HTTPRequest, requestScope(ctx)) }), nil
}

// facetQueryFromValidated projects the already validated OpenAPI document.
func facetQueryFromValidated(input map[string]any) (content.FacetQuery, error) {
	var q content.FacetQuery
	corpusIDs := input["corpus_ids"].([]any)
	q.Records.CorpusIDs = make([]string, len(corpusIDs))
	for i, id := range corpusIDs {
		q.Records.CorpusIDs[i] = id.(string)
	}
	q.Modality, _ = input["modality"].(string)
	q.Fast = input["accuracy"] == "fast"
	fields := input["fields"].([]any)
	q.Fields = make([]content.FacetField, len(fields))
	for i, item := range fields {
		field := item.(map[string]any)
		q.Fields[i].Field = field["field"].(string)
		q.Fields[i].Interval, _ = field["interval"].(string)
		if number, ok := field["limit"].(json.Number); ok {
			// Keep encoding/json's integer syntax and the schema's range.
			limit, err := number.Int64()
			if err != nil {
				return q, err
			}
			q.Fields[i].Limit = int(limit)
		}
	}
	filter, _ := input["filter"].(map[string]any)
	if sources, ok := filter["source_namespaces"].([]any); ok {
		q.SourceNamespaces = make([]string, len(sources))
		for i, source := range sources {
			q.SourceNamespaces[i] = source.(string)
		}
	}
	if metadata, ok := filter["metadata"].([]any); ok {
		q.Records.Metadata = make([]corpus.MetadataFilter, len(metadata))
		for i, item := range metadata {
			raw := item.(map[string]any)
			predicate := &q.Records.Metadata[i]
			predicate.Field = raw["field"].(string)
			predicate.Gte, _ = raw["gte"].(string)
			predicate.Lte, _ = raw["lte"].(string)
			predicate.AnyOf, _ = raw["any_of"].([]any)
			for j, value := range predicate.AnyOf {
				if number, ok := value.(json.Number); ok {
					// The previous wire decoder exposed numeric predicates as float64.
					decoded, err := number.Float64()
					if err != nil {
						return q, err
					}
					predicate.AnyOf[j] = decoded
				}
			}
		}
	}
	return q, nil
}

type decodedFacetRequest struct {
	query             content.FacetQuery
	acceptedAfter     string
	hasAcceptedAfter  bool
	acceptedBefore    string
	hasAcceptedBefore bool
}

// decodeFacetRequestHTTP decodes POST /v0/facets directly into content.FacetQuery
// in a single strict pass. Any malformed, unknown, duplicate-key, ambiguous, or
// out-of-range input falls back to decodeRequest + facetQueryFromValidated so
// 400/413/415/422 errors and edge-case semantics remain identical.
func (a *API) decodeFacetRequestHTTP(w http.ResponseWriter, r *http.Request) (decodedFacetRequest, bool) {
	payload, ok := readPayload(w, r, maxRequestBytes)
	if !ok {
		return decodedFacetRequest{}, false
	}
	if decoded, ok := decodeFacetPayload(payload); ok {
		return decoded, true
	}
	return a.decodeFacetRequestFallback(w, r, payload)
}

func (a *API) decodeFacetRequestFallback(w http.ResponseWriter, r *http.Request, payload []byte) (decodedFacetRequest, bool) {
	fallback := *r
	fallback.Body = io.NopCloser(bytes.NewReader(payload))
	raw, ok := decodeRequest(w, &fallback, a.schemas["FacetRequest"])
	if !ok {
		return decodedFacetRequest{}, false
	}
	input := raw.(map[string]any)
	q, err := facetQueryFromValidated(input)
	if err != nil {
		writeError(w, publicerr.InvalidSchema, nil)
		return decodedFacetRequest{}, false
	}
	res := decodedFacetRequest{query: q}
	if value, exists := input["accepted_after"]; exists {
		res.acceptedAfter = value.(string)
		res.hasAcceptedAfter = true
	}
	if value, exists := input["accepted_before"]; exists {
		res.acceptedBefore = value.(string)
		res.hasAcceptedBefore = true
	}
	return res, true
}

type facetDecoder struct {
	jsonScanner
	// rawStr aliases data as one immutable string for bounded payloads so
	// unescaped decoded strings slice without per-string heap allocations.
	rawStr string
}

// decodeFacetPayload parses and validates a canonical FacetRequest payload in
// one pass without map[string]any or jsonschema reflection. It returns ok=false
// on any syntax error, unknown key, duplicate key, or schema violation so the
// caller can fall back to the authoritative schema validator.
func decodeFacetPayload(raw []byte) (decodedFacetRequest, bool) {
	d := facetDecoder{jsonScanner: jsonScanner{data: raw}}
	res, ok := d.parseFacetRequest()
	if !ok {
		return decodedFacetRequest{}, false
	}
	d.skipWS()
	if d.pos != len(raw) {
		return decodedFacetRequest{}, false
	}
	return res, true
}

func (d *facetDecoder) decodeOwnedString() (string, bool) {
	quoteStart := d.pos
	raw, escaped, err := d.scanString()
	if err != nil {
		return "", false
	}
	if !escaped {
		if d.rawStr == "" && len(d.data) <= facetDecodeAliasMaxBytes {
			d.rawStr = string(d.data)
		}
		if d.rawStr != "" {
			return d.rawStr[quoteStart+1 : d.pos-1], true
		}
		return string(raw), true
	}
	var out string
	if err := json.Unmarshal(d.data[quoteStart:d.pos], &out); err != nil {
		return "", false
	}
	return out, true
}

func (d *facetDecoder) decodeEnumToken() ([]byte, bool) {
	b, err := d.scanKey()
	if err != nil {
		return nil, false
	}
	return b, true
}

func (d *facetDecoder) decodeAnyString() (string, bool) {
	if d.pos >= len(d.data) || d.data[d.pos] != '"' {
		return "", false
	}
	return d.decodeOwnedString()
}

func (d *facetDecoder) decodeBoundedString(maxRunes int) (string, bool) {
	if d.pos >= len(d.data) || d.data[d.pos] != '"' {
		return "", false
	}
	v, ok := d.decodeOwnedString()
	if !ok || len(v) == 0 {
		return "", false
	}
	if maxRunes > 0 && len(v) > maxRunes && utf8.RuneCountInString(v) > maxRunes {
		return "", false
	}
	return v, true
}

func (d *facetDecoder) parseFacetRequest() (decodedFacetRequest, bool) {
	d.skipWS()
	if d.pos >= len(d.data) || d.data[d.pos] != '{' {
		return decodedFacetRequest{}, false
	}
	d.pos++
	d.skipWS()
	if d.pos >= len(d.data) || d.data[d.pos] == '}' {
		return decodedFacetRequest{}, false
	}
	const (
		reqCorpusIDs uint8 = 1 << iota
		reqFields
		reqFilter
		reqModality
		reqAcceptedAfter
		reqAcceptedBefore
		reqAccuracy
	)
	var (
		res  decodedFacetRequest
		seen uint8
	)
	for {
		key, err := d.scanKey()
		if err != nil || d.expectColon() != nil {
			return decodedFacetRequest{}, false
		}
		var bit uint8
		switch string(key) {
		case "corpus_ids":
			bit = reqCorpusIDs
			if seen&bit != 0 {
				return decodedFacetRequest{}, false
			}
			ids, ok := d.parseCorpusIDs()
			if !ok {
				return decodedFacetRequest{}, false
			}
			res.query.Records.CorpusIDs = ids
		case "fields":
			bit = reqFields
			if seen&bit != 0 {
				return decodedFacetRequest{}, false
			}
			fields, ok := d.parseFacetFields()
			if !ok {
				return decodedFacetRequest{}, false
			}
			res.query.Fields = fields
		case "filter":
			bit = reqFilter
			if seen&bit != 0 {
				return decodedFacetRequest{}, false
			}
			sources, metadata, ok := d.parseFacetFilter()
			if !ok {
				return decodedFacetRequest{}, false
			}
			res.query.SourceNamespaces = sources
			res.query.Records.Metadata = metadata
		case "modality":
			bit = reqModality
			if seen&bit != 0 {
				return decodedFacetRequest{}, false
			}
			tok, ok := d.decodeEnumToken()
			if !ok {
				return decodedFacetRequest{}, false
			}
			switch string(tok) {
			case "text":
				res.query.Modality = "text"
			case "image":
				res.query.Modality = "image"
			case "audio":
				res.query.Modality = "audio"
			case "video":
				res.query.Modality = "video"
			default:
				return decodedFacetRequest{}, false
			}
		case "accepted_after":
			bit = reqAcceptedAfter
			if seen&bit != 0 {
				return decodedFacetRequest{}, false
			}
			v, ok := d.decodeAnyString()
			if !ok {
				return decodedFacetRequest{}, false
			}
			res.acceptedAfter = v
			res.hasAcceptedAfter = true
		case "accepted_before":
			bit = reqAcceptedBefore
			if seen&bit != 0 {
				return decodedFacetRequest{}, false
			}
			v, ok := d.decodeAnyString()
			if !ok {
				return decodedFacetRequest{}, false
			}
			res.acceptedBefore = v
			res.hasAcceptedBefore = true
		case "accuracy":
			bit = reqAccuracy
			if seen&bit != 0 {
				return decodedFacetRequest{}, false
			}
			tok, ok := d.decodeEnumToken()
			if !ok {
				return decodedFacetRequest{}, false
			}
			switch string(tok) {
			case "exact":
				res.query.Fast = false
			case "fast":
				res.query.Fast = true
			default:
				return decodedFacetRequest{}, false
			}
		default:
			return decodedFacetRequest{}, false
		}
		seen |= bit

		d.skipWS()
		if d.pos >= len(d.data) {
			return decodedFacetRequest{}, false
		}
		switch d.data[d.pos] {
		case ',':
			d.pos++
			d.skipWS()
		case '}':
			d.pos++
			if seen&(reqCorpusIDs|reqFields) != (reqCorpusIDs | reqFields) {
				return decodedFacetRequest{}, false
			}
			return res, true
		default:
			return decodedFacetRequest{}, false
		}
	}
}

func (d *facetDecoder) parseCorpusIDs() ([]string, bool) {
	if d.pos >= len(d.data) || d.data[d.pos] != '[' {
		return nil, false
	}
	d.pos++
	d.skipWS()
	if d.pos >= len(d.data) || d.data[d.pos] == ']' {
		return nil, false
	}
	var buf [maxFacetCorpora]string
	n := 0
	for {
		v, ok := d.decodeBoundedString(0)
		if !ok || n >= maxFacetCorpora {
			return nil, false
		}
		for i := range n {
			if buf[i] == v {
				return nil, false
			}
		}
		buf[n] = v
		n++

		d.skipWS()
		if d.pos >= len(d.data) {
			return nil, false
		}
		switch d.data[d.pos] {
		case ',':
			d.pos++
			d.skipWS()
		case ']':
			d.pos++
			out := make([]string, n)
			copy(out, buf[:n])
			return out, true
		default:
			return nil, false
		}
	}
}

func (d *facetDecoder) parseFacetFields() ([]content.FacetField, bool) {
	if d.pos >= len(d.data) || d.data[d.pos] != '[' {
		return nil, false
	}
	d.pos++
	d.skipWS()
	if d.pos >= len(d.data) || d.data[d.pos] == ']' {
		return nil, false
	}
	var buf [maxFacetFields]content.FacetField
	n := 0
	for {
		f, ok := d.parseFacetField()
		if !ok || n >= maxFacetFields {
			return nil, false
		}
		buf[n] = f
		n++

		d.skipWS()
		if d.pos >= len(d.data) {
			return nil, false
		}
		switch d.data[d.pos] {
		case ',':
			d.pos++
			d.skipWS()
		case ']':
			d.pos++
			out := make([]content.FacetField, n)
			copy(out, buf[:n])
			return out, true
		default:
			return nil, false
		}
	}
}

func (d *facetDecoder) parseFacetField() (content.FacetField, bool) {
	if d.pos >= len(d.data) || d.data[d.pos] != '{' {
		return content.FacetField{}, false
	}
	d.pos++
	d.skipWS()
	if d.pos >= len(d.data) || d.data[d.pos] == '}' {
		return content.FacetField{}, false
	}
	const (
		ffField uint8 = 1 << iota
		ffLimit
		ffInterval
	)
	var (
		f    content.FacetField
		seen uint8
	)
	for {
		key, err := d.scanKey()
		if err != nil || d.expectColon() != nil {
			return content.FacetField{}, false
		}
		var bit uint8
		switch string(key) {
		case "field":
			bit = ffField
			if seen&bit != 0 {
				return content.FacetField{}, false
			}
			v, ok := d.decodeBoundedString(0)
			if !ok || !isValidMetadataFieldName(v) {
				return content.FacetField{}, false
			}
			f.Field = v
		case "limit":
			bit = ffLimit
			if seen&bit != 0 {
				return content.FacetField{}, false
			}
			lim, ok := d.parseFacetFieldLimit()
			if !ok {
				return content.FacetField{}, false
			}
			f.Limit = lim
		case "interval":
			bit = ffInterval
			if seen&bit != 0 {
				return content.FacetField{}, false
			}
			tok, ok := d.decodeEnumToken()
			if !ok {
				return content.FacetField{}, false
			}
			switch string(tok) {
			case "day":
				f.Interval = "day"
			case "month":
				f.Interval = "month"
			case "year":
				f.Interval = "year"
			default:
				return content.FacetField{}, false
			}
		default:
			return content.FacetField{}, false
		}
		seen |= bit

		d.skipWS()
		if d.pos >= len(d.data) {
			return content.FacetField{}, false
		}
		switch d.data[d.pos] {
		case ',':
			d.pos++
			d.skipWS()
		case '}':
			d.pos++
			if seen&ffField == 0 {
				return content.FacetField{}, false
			}
			return f, true
		default:
			return content.FacetField{}, false
		}
	}
}

func (d *facetDecoder) parseFacetFieldLimit() (int, bool) {
	if d.pos >= len(d.data) {
		return 0, false
	}
	start := d.pos
	if err := d.skipNumber(); err != nil {
		return 0, false
	}
	raw := d.data[start:d.pos]
	// OpenAPI requires integer 1..100 and legacy json.Number.Int64 rejects
	// fractional and scientific forms such as 10.0 or 1e1.
	switch len(raw) {
	case 1:
		if raw[0] < '1' || raw[0] > '9' {
			return 0, false
		}
		return int(raw[0] - '0'), true
	case 2:
		if raw[0] < '1' || raw[0] > '9' || !isASCIIDigit(raw[1]) {
			return 0, false
		}
		return int(raw[0]-'0')*10 + int(raw[1]-'0'), true
	case 3:
		if raw[0] == '1' && raw[1] == '0' && raw[2] == '0' {
			return maxFacetFieldLimit, true
		}
		return 0, false
	default:
		return 0, false
	}
}

func (d *facetDecoder) parseFacetFilter() ([]string, []corpus.MetadataFilter, bool) {
	if d.pos >= len(d.data) || d.data[d.pos] != '{' {
		return nil, nil, false
	}
	d.pos++
	d.skipWS()
	if d.pos >= len(d.data) || d.data[d.pos] == '}' {
		return nil, nil, false
	}
	const (
		fltSources uint8 = 1 << iota
		fltMetadata
	)
	var (
		sources  []string
		metadata []corpus.MetadataFilter
		seen     uint8
	)
	for {
		key, err := d.scanKey()
		if err != nil || d.expectColon() != nil {
			return nil, nil, false
		}
		var bit uint8
		switch string(key) {
		case "source_namespaces":
			bit = fltSources
			if seen&bit != 0 {
				return nil, nil, false
			}
			ns, ok := d.parseSourceNamespaces()
			if !ok {
				return nil, nil, false
			}
			sources = ns
		case "metadata":
			bit = fltMetadata
			if seen&bit != 0 {
				return nil, nil, false
			}
			md, ok := d.parseFacetMetadataFilters()
			if !ok {
				return nil, nil, false
			}
			metadata = md
		default:
			return nil, nil, false
		}
		seen |= bit

		d.skipWS()
		if d.pos >= len(d.data) {
			return nil, nil, false
		}
		switch d.data[d.pos] {
		case ',':
			d.pos++
			d.skipWS()
		case '}':
			d.pos++
			if seen == 0 {
				return nil, nil, false
			}
			return sources, metadata, true
		default:
			return nil, nil, false
		}
	}
}

func (d *facetDecoder) parseSourceNamespaces() ([]string, bool) {
	if d.pos >= len(d.data) || d.data[d.pos] != '[' {
		return nil, false
	}
	d.pos++
	d.skipWS()
	if d.pos >= len(d.data) || d.data[d.pos] == ']' {
		return nil, false
	}
	var buf [maxFacetFilterStrings]string
	var seen map[string]struct{}
	n := 0
	for {
		v, ok := d.decodeBoundedString(maxFacetFilterStringLen)
		if !ok || n >= maxFacetFilterStrings {
			return nil, false
		}
		if seen != nil {
			if _, dup := seen[v]; dup {
				return nil, false
			}
			seen[v] = struct{}{}
		} else if n < 16 {
			for i := range n {
				if buf[i] == v {
					return nil, false
				}
			}
		} else {
			seen = make(map[string]struct{}, maxFacetFilterStrings)
			for i := range n {
				seen[buf[i]] = struct{}{}
			}
			if _, dup := seen[v]; dup {
				return nil, false
			}
			seen[v] = struct{}{}
		}
		buf[n] = v
		n++

		d.skipWS()
		if d.pos >= len(d.data) {
			return nil, false
		}
		switch d.data[d.pos] {
		case ',':
			d.pos++
			d.skipWS()
		case ']':
			d.pos++
			out := make([]string, n)
			copy(out, buf[:n])
			return out, true
		default:
			return nil, false
		}
	}
}

func (d *facetDecoder) parseFacetMetadataFilters() ([]corpus.MetadataFilter, bool) {
	if d.pos >= len(d.data) || d.data[d.pos] != '[' {
		return nil, false
	}
	d.pos++
	d.skipWS()
	if d.pos >= len(d.data) || d.data[d.pos] == ']' {
		return nil, false
	}
	var buf [corpus.MaxMetadataFilters]corpus.MetadataFilter
	n := 0
	for {
		f, ok := d.parseFacetMetadataFilter()
		if !ok || n >= corpus.MaxMetadataFilters {
			return nil, false
		}
		buf[n] = f
		n++

		d.skipWS()
		if d.pos >= len(d.data) {
			return nil, false
		}
		switch d.data[d.pos] {
		case ',':
			d.pos++
			d.skipWS()
		case ']':
			d.pos++
			out := make([]corpus.MetadataFilter, n)
			copy(out, buf[:n])
			return out, true
		default:
			return nil, false
		}
	}
}

func (d *facetDecoder) parseFacetMetadataFilter() (corpus.MetadataFilter, bool) {
	if d.pos >= len(d.data) || d.data[d.pos] != '{' {
		return corpus.MetadataFilter{}, false
	}
	d.pos++
	d.skipWS()
	if d.pos >= len(d.data) || d.data[d.pos] == '}' {
		return corpus.MetadataFilter{}, false
	}
	const (
		mdField uint8 = 1 << iota
		mdAnyOf
		mdGte
		mdLte
	)
	var (
		out  corpus.MetadataFilter
		seen uint8
	)
	for {
		key, err := d.scanKey()
		if err != nil || d.expectColon() != nil {
			return corpus.MetadataFilter{}, false
		}
		var bit uint8
		switch string(key) {
		case "field":
			bit = mdField
			if seen&bit != 0 {
				return corpus.MetadataFilter{}, false
			}
			v, ok := d.decodeBoundedString(0)
			if !ok || !isValidMetadataFieldName(v) {
				return corpus.MetadataFilter{}, false
			}
			out.Field = v
		case "any_of":
			bit = mdAnyOf
			if seen&bit != 0 {
				return corpus.MetadataFilter{}, false
			}
			vals, ok := d.parseFacetMetadataAnyOf()
			if !ok {
				return corpus.MetadataFilter{}, false
			}
			out.AnyOf = vals
		case "gte":
			bit = mdGte
			if seen&bit != 0 {
				return corpus.MetadataFilter{}, false
			}
			v, ok := d.decodeAnyString()
			if !ok {
				return corpus.MetadataFilter{}, false
			}
			out.Gte = v
		case "lte":
			bit = mdLte
			if seen&bit != 0 {
				return corpus.MetadataFilter{}, false
			}
			v, ok := d.decodeAnyString()
			if !ok {
				return corpus.MetadataFilter{}, false
			}
			out.Lte = v
		default:
			return corpus.MetadataFilter{}, false
		}
		seen |= bit

		d.skipWS()
		if d.pos >= len(d.data) {
			return corpus.MetadataFilter{}, false
		}
		switch d.data[d.pos] {
		case ',':
			d.pos++
			d.skipWS()
		case '}':
			d.pos++
			const conditionBits = mdAnyOf | mdGte | mdLte
			if seen&mdField == 0 || seen&conditionBits == 0 {
				return corpus.MetadataFilter{}, false
			}
			return out, true
		default:
			return corpus.MetadataFilter{}, false
		}
	}
}

func (d *facetDecoder) parseFacetMetadataAnyOf() ([]any, bool) {
	if d.pos >= len(d.data) || d.data[d.pos] != '[' {
		return nil, false
	}
	d.pos++
	d.skipWS()
	if d.pos >= len(d.data) || d.data[d.pos] == ']' {
		return nil, false
	}
	var buf [corpus.MaxFilterValues]any
	n := 0
	for {
		if d.pos >= len(d.data) || n >= corpus.MaxFilterValues {
			return nil, false
		}
		var elem any
		switch d.data[d.pos] {
		case '"':
			v, ok := d.decodeBoundedString(maxFacetFilterStringLen)
			if !ok {
				return nil, false
			}
			elem = v
		case 't':
			if d.pos+4 > len(d.data) || string(d.data[d.pos:d.pos+4]) != "true" {
				return nil, false
			}
			d.pos += 4
			elem = true
		case 'f':
			if d.pos+5 > len(d.data) || string(d.data[d.pos:d.pos+5]) != "false" {
				return nil, false
			}
			d.pos += 5
			elem = false
		case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
			start := d.pos
			if err := d.skipNumber(); err != nil {
				return nil, false
			}
			var numStr string
			if d.rawStr != "" {
				numStr = d.rawStr[start:d.pos]
			} else {
				numStr = string(d.data[start:d.pos])
			}
			f, err := strconv.ParseFloat(numStr, 64)
			if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
				return nil, false
			}
			elem = f
		default:
			return nil, false
		}
		buf[n] = elem
		n++

		d.skipWS()
		if d.pos >= len(d.data) {
			return nil, false
		}
		switch d.data[d.pos] {
		case ',':
			d.pos++
			d.skipWS()
		case ']':
			d.pos++
			out := make([]any, n)
			copy(out, buf[:n])
			return out, true
		default:
			return nil, false
		}
	}
}

func isASCIIDigit(c byte) bool {
	return c >= '0' && c <= '9'
}

// isRecordTimestamp matches catalog.go's recordTimestamp RFC 3339 shape
// (^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d{1,9})?(Z|[+-]([01]\d|2[0-3]):[0-5]\d)$)
// without regex overhead.
func isRecordTimestamp(s string) bool {
	n := len(s)
	if n < 20 || n > 35 {
		return false
	}
	if !isASCIIDigit(s[0]) || !isASCIIDigit(s[1]) || !isASCIIDigit(s[2]) || !isASCIIDigit(s[3]) ||
		s[4] != '-' || !isASCIIDigit(s[5]) || !isASCIIDigit(s[6]) ||
		s[7] != '-' || !isASCIIDigit(s[8]) || !isASCIIDigit(s[9]) ||
		s[10] != 'T' || !isASCIIDigit(s[11]) || !isASCIIDigit(s[12]) ||
		s[13] != ':' || !isASCIIDigit(s[14]) || !isASCIIDigit(s[15]) ||
		s[16] != ':' || !isASCIIDigit(s[17]) || !isASCIIDigit(s[18]) {
		return false
	}
	i := 19
	if s[i] == '.' {
		i++
		fracStart := i
		for i < n && isASCIIDigit(s[i]) {
			i++
		}
		fracLen := i - fracStart
		if fracLen < 1 || fracLen > 9 {
			return false
		}
	}
	rem := n - i
	if rem == 1 {
		return s[i] == 'Z'
	}
	if rem != 6 {
		return false
	}
	if (s[i] != '+' && s[i] != '-') || s[i+3] != ':' {
		return false
	}
	h0, h1 := s[i+1], s[i+2]
	if !((h0 == '0' || h0 == '1') && isASCIIDigit(h1) || (h0 == '2' && h1 >= '0' && h1 <= '3')) {
		return false
	}
	m0, m1 := s[i+4], s[i+5]
	return m0 >= '0' && m0 <= '5' && isASCIIDigit(m1)
}

func parseFacetRecordTime(w http.ResponseWriter, value string, present bool) (*time.Time, bool) {
	if !present {
		return nil, true
	}
	if !isRecordTimestamp(value) {
		writeError(w, publicerr.InvalidQuery, nil)
		return nil, false
	}
	t, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		writeError(w, publicerr.InvalidQuery, nil)
		return nil, false
	}
	return &t, true
}

func (a *API) countFacets(w http.ResponseWriter, r *http.Request, scope corpus.Scope) {
	decoded, ok := a.decodeFacetRequestHTTP(w, r)
	if !ok {
		return
	}
	q := decoded.query
	if q.Records.AcceptedAfter, ok = parseFacetRecordTime(w, decoded.acceptedAfter, decoded.hasAcceptedAfter); !ok {
		return
	}
	if q.Records.AcceptedBefore, ok = parseFacetRecordTime(w, decoded.acceptedBefore, decoded.hasAcceptedBefore); !ok {
		return
	}
	if q.Records.AcceptedAfter != nil && q.Records.AcceptedBefore != nil && q.Records.AcceptedAfter.After(*q.Records.AcceptedBefore) {
		writeError(w, publicerr.InvalidQuery, nil)
		return
	}
	for i := range q.Fields {
		field := q.Fields[i].Field
		for j := range i {
			if q.Fields[j].Field == field {
				writeError(w, publicerr.InvalidQuery, nil)
				return
			}
		}
		if q.Fields[i].Limit == 0 {
			q.Fields[i].Limit = 20
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), facetTimeout)
	defer cancel()
	select {
	case a.facets <- struct{}{}:
		defer func() { <-a.facets }()
	default:
		wait := time.NewTimer(facetAdmissionWait)
		select {
		case a.facets <- struct{}{}:
			wait.Stop()
			defer func() { <-a.facets }()
		case <-wait.C:
			w.Header().Set("Retry-After", "1")
			writeError(w, publicerr.ContentUnavailable, nil)
			return
		case <-ctx.Done():
			wait.Stop()
			writeError(w, ctx.Err(), publicerr.ContentUnavailable)
			return
		}
	}
	var excluded []corpus.CorpusExclusion
	router, _ := a.Retrieval.Routing.(content.CatalogRouter)
	counts, err := a.Content.CountFacetsRouted(ctx, scope, q, router, func(routes map[string]content.CatalogCorpus) (content.FacetQuery, error) {
		var err error
		q, excluded, err = a.facetRoutes(ctx, scope, q, routes)
		return q, err
	})
	if err != nil {
		writeError(w, err, publicerr.ContentUnavailable)
		return
	}
	if counts.AsOf != nil {
		utc := counts.AsOf.UTC()
		counts.AsOf = &utc
	}
	// Exact counts carry neither marker, so their answer is unchanged.
	send(w, 200, struct {
		Items          []content.Facet              `json:"items"`
		Excluded       *[]transport.CorpusExclusion `json:"excluded_corpora,omitempty"`
		AsOf           *time.Time                   `json:"as_of,omitempty"`
		Approximate    bool                         `json:"approximate,omitempty"`
		SampleFraction float64                      `json:"sample_fraction,omitempty"`
	}{counts.Items, exclusionsToTransport(excluded), counts.AsOf, counts.Approximate || counts.SampleFraction > 0, counts.SampleFraction})
}

// A previous writer can still publish incomplete person metadata on a
// capable generation. Only include routes that survived field resolution.
func (a *API) requireCatalogPersons(ctx context.Context, org string, routes []content.CatalogFilterRoute) error {
	if len(routes) == 0 {
		return nil
	}
	generations := make([]string, len(routes))
	for i, route := range routes {
		generations[i] = route.GenerationID
	}
	complete, err := a.Retrieval.PersonsComplete(ctx, org, generations)
	if err != nil {
		return publicerr.ContentUnavailable
	}
	if !complete {
		return publicerr.MetadataFilterUnavailable
	}
	return nil
}

// facetFieldNames lists the fields a facet request counts or filters on.
func facetFieldNames(q content.FacetQuery) []string {
	names := corpus.FieldNames(q.Records.Metadata)
	for _, f := range q.Fields {
		names = append(names, f.Field)
	}
	return names
}

func (a *API) facetRoutes(ctx context.Context, scope corpus.Scope, q content.FacetQuery, routes map[string]content.CatalogCorpus) (content.FacetQuery, []corpus.CorpusExclusion, error) {
	if a.Retrieval.Routing == nil {
		return q, nil, publicerr.ContentUnavailable
	}
	var excluded []corpus.CorpusExclusion
	types := map[string]string{}
	fields := facetFieldNames(q)
	generations, errs := a.routedGenerations(ctx, scope.Organization, q.Records.CorpusIDs, routes)
	for i, id := range q.Records.CorpusIDs {
		g := generations[i]
		if errs[i] != nil {
			return q, nil, publicerr.ContentUnavailable
		}
		filters, missing, err := corpus.ResolveFilters(q.Records.Metadata, g.Fields)
		if err != nil {
			return q, nil, err
		}
		declared := map[string]corpus.Field{}
		var snapshot []content.FacetField
		for _, f := range corpus.FilterFields(g.Fields) {
			declared[f.Name] = f
			if q.Fast {
				snapshot = append(snapshot, content.FacetField{Field: f.Name, Type: f.Type})
			}
		}
		absent := map[string]bool{}
		for _, f := range missing {
			absent[f] = true
		}
		for _, f := range q.Fields {
			if _, ok := declared[f.Field]; !ok {
				absent[f.Field] = true
			}
		}
		if len(absent) > 0 {
			fields := []string{}
			for f := range absent {
				fields = append(fields, f)
			}
			sort.Strings(fields)
			excluded = append(excluded, corpus.CorpusExclusion{CorpusID: id, Fields: fields})
			continue
		}
		if !g.ProjectsFilter(fields...) {
			return q, nil, publicerr.MetadataFilterUnavailable
		}
		for i, f := range q.Fields {
			typ := declared[f.Field].Type
			if previous, ok := types[f.Field]; ok && previous != typ {
				return q, nil, publicerr.InvalidQuery
			}
			if (typ == "datetime") != (f.Interval != "") {
				return q, nil, publicerr.InvalidQuery
			}
			types[f.Field] = typ
			q.Fields[i].Type = typ
		}
		q.Records.FilterRoutes = append(q.Records.FilterRoutes, content.CatalogFilterRoute{CorpusID: id, GenerationID: g.ID, Filters: filters})
		if q.Fast {
			if q.Declared == nil {
				q.Declared = map[string][]content.FacetField{}
			}
			q.Declared[id] = snapshot
		}
	}
	if q.UsesPersons() {
		if err := a.requireCatalogPersons(ctx, scope.Organization, q.Records.FilterRoutes); err != nil {
			return q, nil, err
		}
	}
	return q, excluded, nil
}
