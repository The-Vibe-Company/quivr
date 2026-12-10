package httpapi

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/publicerr"
)

// legacyDecodeFacetQuery preserves the pre-optimization POST /v0/facets decode
// pipeline (decodeRequest + jsonschema reflection + map[string]any projection +
// url.Values timestamp map + seen map) for paired parity tests and benchmarks.
func (a *API) legacyDecodeFacetQuery(w http.ResponseWriter, r *http.Request) (content.FacetQuery, bool) {
	raw, ok := decodeRequest(w, r, a.schemas["FacetRequest"])
	if !ok {
		return content.FacetQuery{}, false
	}
	input := raw.(map[string]any)
	q, err := facetQueryFromValidated(input)
	if err != nil {
		writeError(w, publicerr.InvalidSchema, nil)
		return content.FacetQuery{}, false
	}
	values := url.Values{}
	for _, key := range []string{"accepted_after", "accepted_before"} {
		if value, exists := input[key]; exists {
			values.Set(key, value.(string))
		}
	}
	if q.Records.AcceptedAfter, ok = recordTime(w, values, "accepted_after"); !ok {
		return content.FacetQuery{}, false
	}
	if q.Records.AcceptedBefore, ok = recordTime(w, values, "accepted_before"); !ok {
		return content.FacetQuery{}, false
	}
	if q.Records.AcceptedAfter != nil && q.Records.AcceptedBefore != nil && q.Records.AcceptedAfter.After(*q.Records.AcceptedBefore) {
		writeError(w, publicerr.InvalidQuery, nil)
		return content.FacetQuery{}, false
	}
	seen := map[string]bool{}
	for i, f := range q.Fields {
		if seen[f.Field] {
			writeError(w, publicerr.InvalidQuery, nil)
			return content.FacetQuery{}, false
		}
		seen[f.Field] = true
		if f.Limit == 0 {
			q.Fields[i].Limit = 20
		}
	}
	return q, true
}

// optimizedDecodeFacetQuery mirrors countFacets' request decode and validation
// steps prior to admission and storage routing.
func (a *API) optimizedDecodeFacetQuery(w http.ResponseWriter, r *http.Request) (content.FacetQuery, bool) {
	decoded, ok := a.decodeFacetRequestHTTP(w, r)
	if !ok {
		return content.FacetQuery{}, false
	}
	q := decoded.query
	if q.Records.AcceptedAfter, ok = parseFacetRecordTime(w, decoded.acceptedAfter, decoded.hasAcceptedAfter); !ok {
		return content.FacetQuery{}, false
	}
	if q.Records.AcceptedBefore, ok = parseFacetRecordTime(w, decoded.acceptedBefore, decoded.hasAcceptedBefore); !ok {
		return content.FacetQuery{}, false
	}
	if q.Records.AcceptedAfter != nil && q.Records.AcceptedBefore != nil && q.Records.AcceptedAfter.After(*q.Records.AcceptedBefore) {
		writeError(w, publicerr.InvalidQuery, nil)
		return content.FacetQuery{}, false
	}
	for i := range q.Fields {
		field := q.Fields[i].Field
		for j := range i {
			if q.Fields[j].Field == field {
				writeError(w, publicerr.InvalidQuery, nil)
				return content.FacetQuery{}, false
			}
		}
		if q.Fields[i].Limit == 0 {
			q.Fields[i].Limit = 20
		}
	}
	return q, true
}

func newFacetDecodeTestAPI(tb testing.TB) *API {
	tb.Helper()
	contract, err := loadContract()
	if err != nil {
		tb.Fatal(err)
	}
	return &API{schemas: contract.schemas}
}

func makeListJSON(prefix string, count int) string {
	var b strings.Builder
	b.WriteByte('[')
	for i := range count {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"%s_%02d"`, prefix, i)
	}
	b.WriteByte(']')
	return b.String()
}

func makeFieldsJSON(count int) string {
	var b strings.Builder
	b.WriteByte('[')
	for i := range count {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"field":"field_%02d"}`, i)
	}
	b.WriteByte(']')
	return b.String()
}

func makeMetadataJSON(count int) string {
	var b strings.Builder
	b.WriteByte('[')
	for i := range count {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"field":"f_%02d","any_of":["v"]}`, i)
	}
	b.WriteByte(']')
	return b.String()
}

func TestIsRecordTimestampParity(t *testing.T) {
	cases := []string{
		"",
		"2026-01-01T00:00:00Z",
		"2026-12-31T23:59:59Z",
		"2026-01-01T00:00:00.1Z",
		"2026-01-01T00:00:00.123456789Z",
		"2026-01-01T00:00:00.1234567890Z",
		"2026-01-01T00:00:00.Z",
		"2026-01-01T00:00:00,5Z",
		"2026-01-01T00:00:00+00:00",
		"2026-01-01T00:00:00-00:00",
		"2026-01-01T00:00:00+23:59",
		"2026-01-01T00:00:00-23:59",
		"2026-01-01T00:00:00+24:00",
		"2026-01-01T00:00:00+02:60",
		"2026-01-01T00:00:00+02:000",
		"2026-01-01T00:00:00.123456789+23:59",
		"2026-01-01t00:00:00Z",
		"2026-01-01T00:00:00z",
		"2026-01-01T0:00:00Z",
		"2026-01-01 00:00:00Z",
		"2026-01-01T00:00:00",
		"2026-01-01T00:00:00.123",
		"2026-01-01T00:00:00Z ",
		" 2026-01-01T00:00:00Z",
		"2026-02-30T00:00:00Z",
		"not-a-timestamp",
	}
	for _, s := range cases {
		got := isRecordTimestamp(s)
		want := recordTimestamp.MatchString(s)
		if got != want {
			t.Errorf("isRecordTimestamp(%q) = %v, want %v", s, got, want)
		}
	}
}

func TestFacetRequestDecodeParity(t *testing.T) {
	api := newFacetDecodeTestAPI(t)

	// Valid canonical requests: must match legacy AND stay on the fast path.
	fastPathValid := []struct {
		name string
		body string
	}{
		{"minimal", `{"corpus_ids":["corpus_a"],"fields":[{"field":"metadata.language"}]}`},
		{"whitespace_formatted", ` { "corpus_ids" : [ "corpus_a" , "corpus_b" ] , "fields" : [ { "field" : "metadata.language" , "limit" : 1 } , { "field" : "metadata.published_at" , "interval" : "day" , "limit" : 100 } ] } `},
		{"all_modalities_text", `{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"modality":"text","accuracy":"exact"}`},
		{"all_modalities_image", `{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"modality":"image","accuracy":"fast"}`},
		{"all_modalities_audio", `{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"modality":"audio"}`},
		{"all_modalities_video", `{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"modality":"video"}`},
		{"all_intervals", `{"corpus_ids":["c1"],"fields":[{"field":"a","interval":"day","limit":9},{"field":"b","interval":"month","limit":10},{"field":"c","interval":"year","limit":99}]}`},
		{"max_corpora_and_fields", `{"corpus_ids":` + makeListJSON("c", 16) + `,"fields":` + makeFieldsJSON(16) + `}`},
		{"max_source_namespaces_50", `{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"filter":{"source_namespaces":` + makeListJSON("ns", 50) + `}}`},
		{"max_metadata_16", `{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"filter":{"metadata":` + makeMetadataJSON(16) + `}}`},
		{"max_any_of_50", `{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"filter":{"metadata":[{"field":"tag","any_of":` + makeListJSON("v", 50) + `}]}}`},
		{"unicode_200_runes", `{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"filter":{"source_namespaces":["` + strings.Repeat("é", 200) + `"],"metadata":[{"field":"tag","any_of":["` + strings.Repeat("é", 200) + `"]}]}}`},
		{"max_field_name_64", `{"corpus_ids":["c1"],"fields":[{"field":"metadata.` + strings.Repeat("a", 64) + `"}]}`},
		{"metadata_field_literal", `{"corpus_ids":["c1"],"fields":[{"field":"metadata"}]}`},
		{"escaped_keys_and_values", `{"\u0063orpus_ids":["corpus_\"1\""],"fi\u0065lds":[{"\u0066ield":"metadata.\u006canguage","interval":"d\u0061y"}],"modality":"t\u0065xt","accuracy":"f\u0061st","filter":{"metadata":[{"field":"metadata.tags","any_of":["sea \"weather\"","café"]}]}}`},
		{"numeric_and_bool_any_of", `{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"filter":{"metadata":[{"field":"rating","any_of":[0,-0,1,-2,2.5,1e2,-3.14e-2,9007199254740993]},{"field":"verified","any_of":[true,false,true]}]}}`},
		{"gte_lte_and_combined", `{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"filter":{"metadata":[{"field":"metadata.published_at","gte":"2025-01-01T00:00:00Z","lte":"2026-11-28T23:59:59.999Z"},{"field":"other","any_of":["x"],"gte":"2025-01-01T00:00:00+02:00"}]}}`},
		{"raw_non_rfc3339_gte_preserved", `{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"filter":{"metadata":[{"field":"metadata.published_at","gte":"not-a-date","lte":""}]}}`},
		{"timestamps_utc_and_offset", `{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"accepted_after":"2026-01-01T00:00:00.123456789+02:00","accepted_before":"2026-06-01T12:30:45-05:30"}`},
		{"timestamps_equal", `{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"accepted_after":"2026-01-01T00:00:00Z","accepted_before":"2026-01-01T00:00:00Z"}`},
		{"timestamps_after_only", `{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"accepted_after":"2026-01-01T00:00:00Z"}`},
		{"timestamps_before_only", `{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"accepted_before":"2026-01-01T00:00:00Z"}`},
		{"large_padded_over_alias_cap", strings.Repeat(" ", facetDecodeAliasMaxBytes+64) + `{"corpus_ids":["corpus_a"],"fields":[{"field":"metadata.language","limit":5}],"filter":{"source_namespaces":["src"],"metadata":[{"field":"rating","any_of":[2.5,"hi",true]}]}}`},
	}

	for _, tc := range fastPathValid {
		t.Run("fast/"+tc.name, func(t *testing.T) {
			if _, ok := decodeFacetPayload([]byte(tc.body)); !ok {
				t.Fatalf("expected fast-path decode to accept canonical payload %s", tc.name)
			}
			assertFacetHTTPParity(t, api, "application/json", []byte(tc.body), true)
		})
	}

	// Valid exotic inputs that intentionally fall back to decodeRequest (duplicate
	// object keys with last-value-wins semantics).
	fallbackValid := []struct {
		name string
		body string
	}{
		{"dup_top_level_key", `{"corpus_ids":["c1"],"corpus_ids":["c2"],"fields":[{"field":"tag"}]}`},
		{"dup_invalid_then_valid_modality", `{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"modality":123,"modality":"image"}`},
		{"dup_field_key", `{"corpus_ids":["c1"],"fields":[{"field":"a","field":"b","limit":5,"limit":10}]}`},
		{"dup_filter_key", `{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"filter":{"source_namespaces":["a"],"source_namespaces":["b"]}}`},
		{"dup_metadata_key", `{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"filter":{"metadata":[{"field":"tag","any_of":["a"],"any_of":["b"]}]}}`},
		{"dup_accepted_after_key", `{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"accepted_after":"bad","accepted_after":"2026-01-01T00:00:00Z"}`},
	}

	for _, tc := range fallbackValid {
		t.Run("fallback_valid/"+tc.name, func(t *testing.T) {
			if _, ok := decodeFacetPayload([]byte(tc.body)); ok {
				t.Fatalf("expected duplicate-key payload %s to trigger strict fallback", tc.name)
			}
			assertFacetHTTPParity(t, api, "application/json", []byte(tc.body), true)
		})
	}

	// Invalid requests covering 400 malformed_json, 413 request_too_large,
	// 415 unsupported_media_type, 422 invalid_schema, and 422 invalid_query.
	invalid := []struct {
		name        string
		contentType string
		body        []byte
		wantStatus  int
	}{
		// 415
		{"wrong_content_type", "text/plain", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}]}`), http.StatusUnsupportedMediaType},
		{"missing_content_type", "", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}]}`), http.StatusUnsupportedMediaType},
		// 413
		{"request_too_large", "application/json", bytes.Repeat([]byte(" "), maxRequestBytes+1), http.StatusRequestEntityTooLarge},
		// 400 malformed_json
		{"empty_body", "application/json", []byte(``), http.StatusBadRequest},
		{"whitespace_only", "application/json", []byte(`   `), http.StatusBadRequest},
		{"truncated_json", "application/json", []byte(`{"corpus_ids":["c1"]`), http.StatusBadRequest},
		{"trailing_comma_obj", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],}`), http.StatusBadRequest},
		{"trailing_comma_arr", "application/json", []byte(`{"corpus_ids":["c1",],"fields":[{"field":"tag"}]}`), http.StatusBadRequest},
		{"trailing_garbage", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}]} {}`), http.StatusBadRequest},
		{"invalid_utf8", "application/json", []byte("{\"corpus_ids\":[\"\xff\"],\"fields\":[{\"field\":\"tag\"}]}"), http.StatusBadRequest},
		{"malformed_unknown_value_precedence", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"extra":notjson}`), http.StatusBadRequest},
		{"bad_bool_literal", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"filter":{"metadata":[{"field":"ok","any_of":[truex]}]}}`), http.StatusBadRequest},
		{"leading_zero_limit", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag","limit":01}]}`), http.StatusBadRequest},
		// 422 invalid_schema
		{"top_level_array", "application/json", []byte(`[]`), http.StatusUnprocessableEntity},
		{"top_level_null", "application/json", []byte(`null`), http.StatusUnprocessableEntity},
		{"empty_object", "application/json", []byte(`{}`), http.StatusUnprocessableEntity},
		{"missing_corpus_ids", "application/json", []byte(`{"fields":[{"field":"tag"}]}`), http.StatusUnprocessableEntity},
		{"missing_fields", "application/json", []byte(`{"corpus_ids":["c1"]}`), http.StatusUnprocessableEntity},
		{"unknown_top_field", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"query":"harbour"}`), http.StatusUnprocessableEntity},
		{"unknown_field_obj_prop", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag","extra":1}]}`), http.StatusUnprocessableEntity},
		{"unknown_filter_prop", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"filter":{"record_ids":["r1"]}}`), http.StatusUnprocessableEntity},
		{"unknown_metadata_prop", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"filter":{"metadata":[{"field":"tag","any_of":["a"],"extra":true}]}}`), http.StatusUnprocessableEntity},
		{"empty_corpus_ids", "application/json", []byte(`{"corpus_ids":[],"fields":[{"field":"tag"}]}`), http.StatusUnprocessableEntity},
		{"too_many_corpus_ids", "application/json", []byte(`{"corpus_ids":` + makeListJSON("c", 17) + `,"fields":[{"field":"tag"}]}`), http.StatusUnprocessableEntity},
		{"empty_corpus_id_string", "application/json", []byte(`{"corpus_ids":[""],"fields":[{"field":"tag"}]}`), http.StatusUnprocessableEntity},
		{"dup_corpus_id", "application/json", []byte(`{"corpus_ids":["c1","c1"],"fields":[{"field":"tag"}]}`), http.StatusUnprocessableEntity},
		{"dup_corpus_id_escaped", "application/json", []byte(`{"corpus_ids":["c1","c\u0031"],"fields":[{"field":"tag"}]}`), http.StatusUnprocessableEntity},
		{"non_string_corpus_id", "application/json", []byte(`{"corpus_ids":[123],"fields":[{"field":"tag"}]}`), http.StatusUnprocessableEntity},
		{"empty_fields", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[]}`), http.StatusUnprocessableEntity},
		{"too_many_fields", "application/json", []byte(`{"corpus_ids":["c1"],"fields":` + makeFieldsJSON(17) + `}`), http.StatusUnprocessableEntity},
		{"empty_field_obj", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{}]}`), http.StatusUnprocessableEntity},
		{"invalid_field_pattern_upper", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"Metadata.language"}]}`), http.StatusUnprocessableEntity},
		{"invalid_field_pattern_digit", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"1tag"}]}`), http.StatusUnprocessableEntity},
		{"invalid_field_pattern_prefix_only", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"metadata."}]}`), http.StatusUnprocessableEntity},
		{"invalid_field_pattern_double_prefix", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"metadata.metadata.a"}]}`), http.StatusUnprocessableEntity},
		{"invalid_field_pattern_65_chars", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"metadata.` + strings.Repeat("a", 65) + `"}]}`), http.StatusUnprocessableEntity},
		{"limit_zero", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag","limit":0}]}`), http.StatusUnprocessableEntity},
		{"limit_negative", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag","limit":-5}]}`), http.StatusUnprocessableEntity},
		{"limit_101", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag","limit":101}]}`), http.StatusUnprocessableEntity},
		{"limit_scientific", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag","limit":1e1}]}`), http.StatusUnprocessableEntity},
		{"limit_float_zero_frac", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag","limit":10.0}]}`), http.StatusUnprocessableEntity},
		{"limit_string", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag","limit":"10"}]}`), http.StatusUnprocessableEntity},
		{"interval_invalid", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag","interval":"hour"}]}`), http.StatusUnprocessableEntity},
		{"interval_null", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag","interval":null}]}`), http.StatusUnprocessableEntity},
		{"modality_invalid", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"modality":"unsupported"}`), http.StatusUnprocessableEntity},
		{"accuracy_invalid", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"accuracy":"approximate"}`), http.StatusUnprocessableEntity},
		{"accepted_after_non_string", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"accepted_after":123}`), http.StatusUnprocessableEntity},
		{"accepted_before_null", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"accepted_before":null}`), http.StatusUnprocessableEntity},
		{"empty_filter", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"filter":{}}`), http.StatusUnprocessableEntity},
		{"filter_null", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"filter":null}`), http.StatusUnprocessableEntity},
		{"source_ns_empty", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"filter":{"source_namespaces":[]}}`), http.StatusUnprocessableEntity},
		{"source_ns_51", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"filter":{"source_namespaces":` + makeListJSON("ns", 51) + `}}`), http.StatusUnprocessableEntity},
		{"source_ns_dup_small", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"filter":{"source_namespaces":["a","a"]}}`), http.StatusUnprocessableEntity},
		{"source_ns_dup_large", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"filter":{"source_namespaces":` + strings.TrimSuffix(makeListJSON("ns", 20), "]") + `,"ns_00"]}}`), http.StatusUnprocessableEntity},
		{"source_ns_201_runes", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"filter":{"source_namespaces":["` + strings.Repeat("é", 201) + `"]}}`), http.StatusUnprocessableEntity},
		{"metadata_empty", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"filter":{"metadata":[]}}`), http.StatusUnprocessableEntity},
		{"metadata_17", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"filter":{"metadata":` + makeMetadataJSON(17) + `}}`), http.StatusUnprocessableEntity},
		{"metadata_missing_condition", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"filter":{"metadata":[{"field":"tag"}]}}`), http.StatusUnprocessableEntity},
		{"metadata_missing_field", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"filter":{"metadata":[{"any_of":["a"]}]}}`), http.StatusUnprocessableEntity},
		{"any_of_empty", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"filter":{"metadata":[{"field":"tag","any_of":[]}]}}`), http.StatusUnprocessableEntity},
		{"any_of_51", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"filter":{"metadata":[{"field":"tag","any_of":` + makeListJSON("v", 51) + `}]}}`), http.StatusUnprocessableEntity},
		{"any_of_null_elem", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"filter":{"metadata":[{"field":"tag","any_of":[null]}]}}`), http.StatusUnprocessableEntity},
		{"any_of_obj_elem", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"filter":{"metadata":[{"field":"tag","any_of":[{}]}]}}`), http.StatusUnprocessableEntity},
		{"any_of_arr_elem", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"filter":{"metadata":[{"field":"tag","any_of":[[]]}]}}`), http.StatusUnprocessableEntity},
		{"any_of_empty_str", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"filter":{"metadata":[{"field":"tag","any_of":[""]}]}}`), http.StatusUnprocessableEntity},
		{"any_of_201_runes", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"filter":{"metadata":[{"field":"tag","any_of":["` + strings.Repeat("é", 201) + `"]}]}}`), http.StatusUnprocessableEntity},
		{"any_of_overflow_float", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"filter":{"metadata":[{"field":"rating","any_of":[1e999]}]}}`), http.StatusUnprocessableEntity},
		{"metadata_gte_null", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"filter":{"metadata":[{"field":"tag","gte":null}]}}`), http.StatusUnprocessableEntity},
		{"metadata_lte_number", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"filter":{"metadata":[{"field":"tag","lte":123}]}}`), http.StatusUnprocessableEntity},
		// 422 invalid_query
		{"dup_requested_facet_field", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"metadata.language"},{"field":"metadata.language"}]}`), http.StatusUnprocessableEntity},
		{"accepted_after_empty_string", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"accepted_after":""}`), http.StatusUnprocessableEntity},
		{"accepted_after_malformed", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"accepted_after":"2026-01-01T00:00:00,5Z"}`), http.StatusUnprocessableEntity},
		{"accepted_after_bad_offset", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"accepted_after":"2026-01-01T00:00:00+24:00"}`), http.StatusUnprocessableEntity},
		{"accepted_after_bad_calendar", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"accepted_after":"2025-02-30T00:00:00Z"}`), http.StatusUnprocessableEntity},
		{"accepted_before_lowercase_z", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"accepted_before":"2026-01-01T00:00:00z"}`), http.StatusUnprocessableEntity},
		{"accepted_bounds_reversed", "application/json", []byte(`{"corpus_ids":["c1"],"fields":[{"field":"tag"}],"accepted_after":"2026-10-02T00:00:00Z","accepted_before":"2026-10-01T00:00:00Z"}`), http.StatusUnprocessableEntity},
	}

	for _, tc := range invalid {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			status := assertFacetHTTPParity(t, api, tc.contentType, tc.body, false)
			if status != tc.wantStatus {
				t.Fatalf("status = %d, want %d", status, tc.wantStatus)
			}
		})
	}
}

func TestFacetNumericAnyOfFloat64Preservation(t *testing.T) {
	body := []byte(`{"corpus_ids":["c1"],"fields":[{"field":"metadata.language"}],"filter":{"metadata":[{"field":"rating","any_of":[0,-0,1,2.5,-42.125,1e2,9007199254740993]}]}}`)
	decoded, ok := decodeFacetPayload(body)
	if !ok {
		t.Fatal("decodeFacetPayload failed on numeric any_of fixture")
	}
	want := []float64{0, math.Copysign(0, -1), 1, 2.5, -42.125, 100, 9007199254740993}
	got := decoded.query.Records.Metadata[0].AnyOf
	if len(got) != len(want) {
		t.Fatalf("len(any_of) = %d, want %d", len(got), len(want))
	}
	for i, w := range want {
		f, ok := got[i].(float64)
		if !ok {
			t.Fatalf("any_of[%d] has type %T (%#v), want float64", i, got[i], got[i])
		}
		if math.Float64bits(f) != math.Float64bits(w) {
			t.Fatalf("any_of[%d] bits = %#x (%v), want %#x (%v)", i, math.Float64bits(f), f, math.Float64bits(w), w)
		}
	}
}

func assertFacetHTTPParity(t *testing.T, api *API, contentType string, body []byte, wantOK bool) int {
	t.Helper()
	run := func(fn func(http.ResponseWriter, *http.Request) (content.FacetQuery, bool)) (content.FacetQuery, bool, int, string) {
		req := httptest.NewRequest(http.MethodPost, "/v0/facets", bytes.NewReader(body))
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		rec := httptest.NewRecorder()
		q, ok := fn(rec, req)
		return q, ok, rec.Code, rec.Body.String()
	}

	wantQ, wantResOK, wantCode, wantBody := run(api.legacyDecodeFacetQuery)
	gotQ, gotResOK, gotCode, gotBody := run(api.optimizedDecodeFacetQuery)

	if gotResOK != wantResOK {
		t.Fatalf("ok mismatch: got %v (status=%d body=%s), want %v (status=%d body=%s)", gotResOK, gotCode, gotBody, wantResOK, wantCode, wantBody)
	}
	if gotResOK != wantOK {
		t.Fatalf("ok = %v, want %v (status=%d body=%s)", gotResOK, wantOK, gotCode, gotBody)
	}
	if !wantResOK {
		if gotCode != wantCode || gotBody != wantBody {
			t.Fatalf("error response mismatch:\ngot:  status=%d body=%s\nwant: status=%d body=%s", gotCode, gotBody, wantCode, wantBody)
		}
		return gotCode
	}
	if !reflect.DeepEqual(gotQ, wantQ) {
		t.Fatalf("decoded FacetQuery mismatch:\ngot:  %#v\nwant: %#v", gotQ, wantQ)
	}
	return http.StatusOK
}

var facetDecodeBenchSink content.FacetQuery

func buildFacetBenchFixtures() []struct {
	name string
	body []byte
} {
	typical := []byte(`{
		"corpus_ids": ["corpus_01", "corpus_02", "corpus_03", "corpus_04"],
		"fields": [
			{"field": "metadata.language", "limit": 20},
			{"field": "metadata.source_type", "limit": 10},
			{"field": "metadata.published_at", "interval": "month", "limit": 24}
		],
		"modality": "text",
		"accuracy": "fast",
		"accepted_after": "2025-01-01T00:00:00Z",
		"accepted_before": "2026-12-01T00:00:00Z",
		"filter": {
			"source_namespaces": ["docs", "reports", "wiki"],
			"metadata": [
				{"field": "metadata.language", "any_of": ["en", "fr", "de"]},
				{"field": "metadata.tags", "any_of": ["finance", "risk", "supply-chain"]},
				{"field": "metadata.published_at", "gte": "2025-01-01T00:00:00Z", "lte": "2026-11-28T23:59:59Z"},
				{"field": "priority_tier", "any_of": [1, 2, 3]}
			]
		}
	}`)
	full := []byte(`{
		"corpus_ids": ` + makeListJSON("corpus", 16) + `,
		"fields": [
			{"field": "metadata.language", "limit": 20},
			{"field": "metadata.source_type", "limit": 15},
			{"field": "metadata.country", "limit": 25},
			{"field": "metadata.tags", "limit": 50},
			{"field": "metadata.published_at", "interval": "day", "limit": 30},
			{"field": "priority_tier", "limit": 10}
		],
		"modality": "image",
		"accuracy": "fast",
		"accepted_after": "2025-01-01T00:00:00.123Z",
		"accepted_before": "2026-12-01T23:59:59.999Z",
		"filter": {
			"source_namespaces": ["docs", "reports", "wiki", "filings", "notes", "slides"],
			"metadata": [
				{"field": "metadata.language", "any_of": ["en", "fr", "de", "es"]},
				{"field": "metadata.tags", "any_of": ["finance", "risk", "supply-chain", "q4"]},
				{"field": "metadata.published_at", "gte": "2025-01-01T00:00:00Z", "lte": "2026-11-28T23:59:59Z"},
				{"field": "priority_tier", "any_of": [1, 2, 3, 4]},
				{"field": "is_verified", "any_of": [true]},
				{"field": "metadata.source_type", "any_of": ["pdf", "markdown", "html"]}
			]
		}
	}`)
	return []struct {
		name string
		body []byte
	}{
		{"small", []byte(`{"corpus_ids":["corpus_a"],"fields":[{"field":"metadata.language","limit":20}]}`)},
		{"typical", typical},
		{"full", full},
	}
}

// BenchmarkFacetRequestDecode pairs the legacy map[string]any + jsonschema +
// url.Values decode pipeline against the single-pass strict FacetRequest
// decoder over identical HTTP requests.
func BenchmarkFacetRequestDecode(b *testing.B) {
	api := newFacetDecodeTestAPI(b)

	for _, fixture := range buildFacetBenchFixtures() {
		b.Run(fixture.name, func(b *testing.B) {
			runVariant := func(b *testing.B, fn func(http.ResponseWriter, *http.Request) (content.FacetQuery, bool)) {
				b.SetBytes(int64(len(fixture.body)))
				reader := bytes.NewReader(fixture.body)
				req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "/v0/facets", io.NopCloser(reader))
				if err != nil {
					b.Fatal(err)
				}
				req.Header.Set("Content-Type", "application/json")
				w := &discardResponseWriter{header: make(http.Header, 4)}

				// Warmup + sanity check.
				q, ok := fn(w, req)
				if !ok || len(q.Fields) == 0 {
					b.Fatalf("fixture %s failed: ok=%v status=%d", fixture.name, ok, w.status)
				}

				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					reader.Reset(fixture.body)
					req.Body = io.NopCloser(reader)
					req.ContentLength = int64(len(fixture.body))
					w.status = 0
					q, ok := fn(w, req)
					if !ok {
						b.Fatalf("unexpected failure status=%d", w.status)
					}
					facetDecodeBenchSink = q
				}
			}

			b.Run("legacy", func(b *testing.B) {
				runVariant(b, api.legacyDecodeFacetQuery)
			})
			b.Run("optimized", func(b *testing.B) {
				runVariant(b, api.optimizedDecodeFacetQuery)
			})
		})
	}
}
