package httpapi

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

// legacyDecodeCatalogMetadata is the previous catalog metadata parser. It is
// kept as the before reference for the paired benchmark and parity test.
func legacyDecodeCatalogMetadata(raw string, validate func(any) error) ([]corpus.MetadataFilter, error) {
	var filters []corpus.MetadataFilter
	decoder := json.NewDecoder(bytes.NewBufferString(raw))
	decoder.DisallowUnknownFields()
	if len(raw) > maxCatalogMetadataBytes || decoder.Decode(&filters) != nil || len(filters) == 0 || corpus.ValidateFilters(filters) != nil {
		return nil, corpus.ErrInvalidFilter
	}
	var predicates []any
	if json.Unmarshal([]byte(raw), &predicates) != nil {
		return nil, corpus.ErrInvalidFilter
	}
	for _, predicate := range predicates {
		if validate(predicate) != nil {
			return nil, corpus.ErrInvalidFilter
		}
	}
	var extra any
	if decoder.Decode(&extra) != io.EOF {
		return nil, corpus.ErrInvalidFilter
	}
	return filters, nil
}

func catalogMetadataValidator(tb testing.TB) func(any) error {
	tb.Helper()
	contract, err := loadContract()
	if err != nil {
		tb.Fatal(err)
	}
	return contract.schemas["MetadataFilter"].Validate
}

func TestCatalogMetadataFilterDecodeParity(t *testing.T) {
	validate := catalogMetadataValidator(t)
	valid := []string{
		`[{"field":"metadata.language","any_of":["en"]}]`,
		` [ { "field" : "metadata.tags" , "any_of" : [ "finance" , "risk" ] } ] `,
		`[{"field":"metadata.published_at","gte":"2025-01-01T00:00:00Z","lte":"2026-11-28T23:59:59.999Z"}]`,
		`[{"field":"priority_tier","any_of":[1,-2,3.5,1e2]},{"field":"is_verified","any_of":[true,false]}]`,
		`[{"field":"metadata.\u006canguage","any_of":["fr"]}]`,
		`[{"field":"metadata.tags","any_of":["sea \"weather\"","café"]}]`,
		`[{"field":"metadata.language","any_of":["de"],"any_of":["en"]}]`,
		`[{"field":"tag","any_of":["a"]},{"field":"other","gte":"2025-01-01T00:00:00.1+02:00"}]`,
	}
	invalid := []string{
		``,
		`[]`,
		`{}`,
		`null`,
		`"metadata"`,
		`[{}]`,
		`[{"any_of":["a"]}]`,
		`[{"field":"metadata.language"}]`,
		`[{"field":null,"any_of":["a"]}]`,
		`[{"field":123,"any_of":["a"]}]`,
		`[{"field":"Metadata.language","any_of":["en"]}]`,
		`[{"field":"1field","any_of":["en"]}]`,
		`[{"field":"` + strings.Repeat("a", 65) + `","any_of":["en"]}]`,
		`[{"field":"tag","any_of":["x"],"extra":1}]`,
		`[{"field":"tag","any_of":null}]`,
		`[{"field":"tag","any_of":null,"gte":"2025-01-01T00:00:00Z"}]`,
		`[{"field":"tag","any_of":[]}]`,
		`[{"field":"tag","any_of":[null]}]`,
		`[{"field":"tag","any_of":[{}]}]`,
		`[{"field":"tag","any_of":[[]]}]`,
		`[{"field":"tag","any_of":[""]}]`,
		`[{"field":"tag","any_of":["` + strings.Repeat("é", 201) + `"]}]`,
		`[{"field":"tag","any_of":[1e999]}]`,
		`[{"field":"tag","gte":null}]`,
		`[{"field":"tag","gte":12345}]`,
		`[{"field":"metadata.published_at","gte":"2025-01-01T00:00:00,5Z"}]`,
		`[{"field":"metadata.published_at","gte":"2025-01-01T00:00:00+24:00"}]`,
		`[{"field":"metadata.published_at","gte":"2025-01-01T00:00:00+02:60"}]`,
		`[{"field":"metadata.published_at","gte":"2025-01-01T00:00:00.0000000001Z"}]`,
		`[{"field":"metadata.published_at","gte":"2025-02-30T00:00:00Z"}]`,
		`[{"field":"metadata.published_at","lte":"2025-01-01T00:00:00z"}]`,
		`[{"field":"metadata.published_at","gte":"2025-01-01T0:00:00Z"}]`,
		`[{"field":"tag","any_of":["a"]},{"field":"tag","any_of":["b"]}]`,
		`[{"field":"tag","any_of":["a"],"gte":"2025-01-01T00:00:00Z","lte":"2024-01-01T00:00:00Z"}]`,
		`[{"field":"tag","any_of":["a"]}] {}`,
		`[{"field":"tag","any_of":["a"]},]`,
		`[{"field":"tag","any_of":["a"]}`,
		`[{"field":"tag","any_of":["a\u0000b"]}]`,
		`[{"field":"tag","any_of":["` + string([]byte{0xff}) + `"]}]`,
		`[{"field":"tag","any_of":["a"]},{"field":"tag2","any_of":["b"]},{"field":"tag3","any_of":["c"]},{"field":"tag4","any_of":["d"]},{"field":"tag5","any_of":["e"]},{"field":"tag6","any_of":["f"]},{"field":"tag7","any_of":["g"]},{"field":"tag8","any_of":["h"]},{"field":"tag9","any_of":["i"]},{"field":"tag10","any_of":["j"]},{"field":"tag11","any_of":["k"]},{"field":"tag12","any_of":["l"]},{"field":"tag13","any_of":["m"]},{"field":"tag14","any_of":["n"]},{"field":"tag15","any_of":["o"]},{"field":"tag16","any_of":["p"]},{"field":"tag17","any_of":["q"]}]`,
	}
	for _, raw := range append(valid, invalid...) {
		want, wantErr := legacyDecodeCatalogMetadata(raw, validate)
		got, gotErr := decodeCatalogMetadata(raw)
		if (wantErr == nil) != (gotErr == nil) {
			t.Errorf("decode %q: got err %v, want %v", raw, gotErr, wantErr)
			continue
		}
		if wantErr == nil && !reflect.DeepEqual(got, want) {
			t.Errorf("decode %q:\ngot:  %#v\nwant: %#v", raw, got, want)
		}
	}
}

func TestCatalogRecordQueryMetadataStatusCodes(t *testing.T) {
	a := &API{}
	validPath := "/v0/records?corpus_id=corpus_a&metadata=" + url.QueryEscape(`[{"field":"metadata.language","any_of":["en"]}]`)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, validPath, nil)
	if _, q, ok := a.recordQuery(rec, req, false); !ok || len(q.Metadata) != 1 || q.Metadata[0].Field != "metadata.language" {
		t.Fatalf("valid metadata: ok=%v query=%+v status=%d body=%s", ok, q, rec.Code, rec.Body)
	}

	for _, raw := range []string{
		`[{"field":"tag","any_of":null}]`,
		`[{"field":"tag","any_of":[null]}]`,
		`[{"field":"tag","gte":123}]`,
		`[{"field":"tag","any_of":["a"],"extra":true}]`,
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v0/records?corpus_id=corpus_a&metadata="+url.QueryEscape(raw), nil)
		if _, _, ok := a.recordQuery(rec, req, false); ok || rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("metadata %s: ok=%v status=%d, want 422", raw, ok, rec.Code)
		}
	}
}
