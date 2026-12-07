package httpapi_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/transport/httpapi"
	"github.com/The-Vibe-Company/quivr/internal/uploads"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

// lookupStore answers Record and Version reads like the PostgreSQL adapter:
// a Record with an ACL is visible only to a caller holding one of its
// principals, and is otherwise reported absent.
type lookupStore struct {
	records  map[string]content.Record
	acls     map[string][]string
	versions map[string]content.StoredVersion
	blobs    map[string][]byte
}

func (s *lookupStore) visible(ctx context.Context, recordID string) bool {
	acl := s.acls[recordID]
	if len(acl) == 0 {
		return true
	}
	principals, _ := visibility.Principals(ctx)
	return slices.ContainsFunc(acl, func(p string) bool { return slices.Contains(principals, p) })
}

func (s *lookupStore) Record(ctx context.Context, _, id string) (content.Record, error) {
	r, ok := s.records[id]
	if !ok || !s.visible(ctx, id) {
		return content.Record{}, corpus.ErrNotFound
	}
	return r, nil
}

func (s *lookupStore) Version(ctx context.Context, _, recordID, id string) (content.StoredVersion, error) {
	v, ok := s.versions[id]
	if !ok || v.RecordID != recordID || !s.visible(ctx, recordID) {
		return content.StoredVersion{}, corpus.ErrNotFound
	}
	return v, nil
}

func (s *lookupStore) Put(_ context.Context, _ string, data []byte) (content.Blob, error) {
	sum := sha256.Sum256(data)
	key := hex.EncodeToString(sum[:])
	s.blobs[key] = data
	return content.Blob{Key: key, SHA256: key, Size: int64(len(data))}, nil
}

func (s *lookupStore) Read(_ context.Context, b content.Blob) ([]byte, error) {
	data, ok := s.blobs[b.Key]
	if !ok {
		return nil, content.ErrArtifactMissing
	}
	return data, nil
}

func (s *lookupStore) add(t testing.TB, corpusID, recordID, versionID, text string, acl ...string) {
	t.Helper()
	ctx := context.Background()
	m := content.Manifest{Kind: "manifest", Parts: []content.Part{{Key: "body", Role: "body", Content: content.Text{Kind: "text", Text: text}}}}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	manifest, _ := s.Put(ctx, "org", raw)
	normalized, _ := s.Put(ctx, "org", []byte(content.NormalizedText(m)))
	accepted := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	s.records[recordID] = content.Record{ID: recordID, CurrentVersionID: versionID, Source: content.Source{CorpusID: corpusID, Namespace: "feed", RecordKey: recordID}}
	s.acls[recordID] = acl
	s.versions[versionID] = content.StoredVersion{RecordACL: acl, SourceMediaType: "text/plain", RecordID: recordID, ID: versionID, CorpusID: corpusID, AcceptedAt: &accepted,
		Steps: content.Steps{Accepted: &accepted, Materialized: &accepted}, ManifestBlob: manifest, TextBlob: normalized,
		Provenance: map[string]any{}, Availability: content.Availability{State: "retrieval_ready", Current: true, Searchable: true}, Processing: content.Processing{State: "idle"}}
}

func lookupHandler(t testing.TB) (http.Handler, *lookupStore) {
	t.Helper()
	store := &lookupStore{records: map[string]content.Record{}, acls: map[string][]string{}, versions: map[string]content.StoredVersion{}, blobs: map[string][]byte{}}
	store.add(t, "corpus", "rec-1", "ver-1", "first text")
	store.add(t, "corpus", "rec-2", "ver-2", "second text")
	store.add(t, "corpus", "rec-secret", "ver-secret", "restricted text", "group:a")
	store.add(t, "other", "rec-other", "ver-other", "another corpus")
	keys := map[string]corpus.Scope{
		"reader":    {Organization: "org", Actions: []string{"content:read"}, Corpora: []string{"corpus"}},
		"writer":    {Organization: "org", Actions: []string{"content:write"}, Corpora: []string{"corpus"}},
		"delegated": {Organization: "org", VisibilityMode: visibility.Enforce, Actions: []string{"content:read"}, Corpora: []string{"corpus"}},
	}
	handler, err := httpapi.New(nil, content.Service{RecordStore: store, Versions: store, Blobs: store}, retrieval.Service{}, uploads.Service{}, keys, catalogCursorKey)
	if err != nil {
		t.Fatal(err)
	}
	return handler, store
}

func lookupCall(t testing.TB, handler http.Handler, method, path, key string, body any, principals string) (int, map[string]any) {
	t.Helper()
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			t.Fatal(err)
		}
	}
	r := httptest.NewRequest(method, path, bytes.NewReader(payload))
	r.Header.Set("Authorization", "Bearer "+key)
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	if principals != "" {
		r.Header.Set("X-Quivr-Actor", "38e61a6d8a6f4849aca7b0f7dd7880d6")
		r.Header.Set("X-Quivr-Principals", principals)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("%s %s: %d %q", method, path, w.Code, w.Body)
	}
	return w.Code, out
}

// uncorrelated drops the per-request correlation IDs of an Error body.
func uncorrelated(e map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range e {
		if k != "request_id" && k != "trace_id" && k != "span_id" {
			out[k] = v
		}
	}
	return out
}

// Each lookup entry answers exactly what getRecord and getVersion answer for
// the same caller: the same Record and Version bodies, or the same Error for
// an absent, out-of-scope, ACL-restricted or mismatched entry, in request order.
func TestLookupRecordsMatchesSingleReads(t *testing.T) {
	handler, _ := lookupHandler(t)
	entries := []map[string]string{
		{"record_id": "rec-1", "version_id": "ver-1"},
		{"record_id": "rec-2"},
		{"record_id": "missing", "version_id": "ver-1"},
		{"record_id": "rec-other", "version_id": "ver-other"},
		{"record_id": "rec-secret", "version_id": "ver-secret"},
		{"record_id": "rec-1", "version_id": "ver-2"},
		{"record_id": "rec-2", "version_id": "ver-2"},
		{"record_id": "rec-1", "version_id": "ver-1"},
	}
	for _, tc := range []struct{ key, principals string }{{"reader", ""}, {"delegated", "group:a"}, {"delegated", "group:b"}} {
		t.Run(tc.key+" "+tc.principals, func(t *testing.T) {
			status, body := lookupCall(t, handler, "POST", "/v0/records/lookup", tc.key, map[string]any{"items": entries}, tc.principals)
			if status != http.StatusOK {
				t.Fatalf("lookup: %d %v", status, body)
			}
			items := body["items"].([]any)
			if len(items) != len(entries) {
				t.Fatalf("items=%d want %d", len(items), len(entries))
			}
			for i, entry := range entries {
				item := items[i].(map[string]any)
				if item["index"] != float64(i) {
					t.Fatalf("entry %d index %v", i, item["index"])
				}
				want := map[string]any{"index": float64(i)}
				recordStatus, record := lookupCall(t, handler, "GET", "/v0/records/"+entry["record_id"], tc.key, nil, tc.principals)
				if recordStatus != http.StatusOK {
					want["error"] = uncorrelated(record)
				} else {
					want["record"] = record
					if id, ok := entry["version_id"]; ok {
						versionStatus, version := lookupCall(t, handler, "GET", "/v0/records/"+entry["record_id"]+"/versions/"+id, tc.key, nil, tc.principals)
						if versionStatus != http.StatusOK {
							delete(want, "record")
							want["error"] = uncorrelated(version)
						} else {
							want["version"] = version
						}
					}
				}
				if e, ok := item["error"].(map[string]any); ok {
					item["error"] = uncorrelated(e)
				}
				if !reflect.DeepEqual(item, want) {
					t.Fatalf("entry %d (%v):\n got %v\nwant %v", i, entry, item, want)
				}
			}
			secret := items[4].(map[string]any)
			if _, visible := secret["version"]; visible != (tc.principals == "group:a") {
				t.Fatalf("restricted entry visible=%v for principals %q", visible, tc.principals)
			}
		})
	}
}

// The request is refused whole when a single read would refuse the caller,
// and its envelope is bounded by the contract.
func TestLookupRecordsRefusals(t *testing.T) {
	handler, _ := lookupHandler(t)
	one := map[string]any{"items": []any{map[string]string{"record_id": "rec-1", "version_id": "ver-1"}}}
	tooMany := make([]any, 101)
	for i := range tooMany {
		tooMany[i] = map[string]string{"record_id": fmt.Sprint("rec-", i)}
	}
	for _, tc := range []struct {
		name, key, principals string
		body                  any
		status                int
		code                  string
	}{
		{"no content:read", "writer", "", one, http.StatusForbidden, "forbidden"},
		{"delegated without principals", "delegated", "", one, http.StatusForbidden, "forbidden"},
		{"empty", "reader", "", map[string]any{"items": []any{}}, http.StatusUnprocessableEntity, "invalid_schema"},
		{"over 100", "reader", "", map[string]any{"items": tooMany}, http.StatusUnprocessableEntity, "invalid_schema"},
		{"empty record_id", "reader", "", map[string]any{"items": []any{map[string]string{"record_id": ""}}}, http.StatusUnprocessableEntity, "invalid_schema"},
		{"unknown member", "reader", "", map[string]any{"items": []any{map[string]string{"record_id": "rec-1", "corpus_id": "other"}}}, http.StatusUnprocessableEntity, "invalid_schema"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, body := lookupCall(t, handler, "POST", "/v0/records/lookup", tc.key, tc.body, tc.principals)
			if status != tc.status || body["code"] != tc.code {
				t.Fatalf("got %d %v, want %d %s", status, body, tc.status, tc.code)
			}
		})
	}
	// Validate and serve the same last value when a JSON member is repeated.
	payload := json.RawMessage(`{"items":[{"record_id":false,"record_id":"rec-1"}]}`)
	status, body := lookupCall(t, handler, "POST", "/v0/records/lookup", "reader", payload, "")
	if status != http.StatusOK {
		t.Fatalf("lookup with a repeated member: %d %v", status, body)
	}
	item := body["items"].([]any)[0].(map[string]any)
	if record, ok := item["record"].(map[string]any); !ok || record["record_id"] != "rec-1" {
		t.Fatalf("lookup selected the wrong member: %v", item)
	}

}

// panickingLookupStore panics on reads of the named Records and Versions, as a
// store bug would.
type panickingLookupStore struct {
	*lookupStore
	panics map[string]bool
}

func (s panickingLookupStore) Record(ctx context.Context, scope, id string) (content.Record, error) {
	if s.panics[id] {
		panic("record store bug")
	}
	return s.lookupStore.Record(ctx, scope, id)
}

func (s panickingLookupStore) Version(ctx context.Context, scope, recordID, id string) (content.StoredVersion, error) {
	if s.panics[id] {
		panic("version store bug")
	}
	return s.lookupStore.Version(ctx, scope, recordID, id)
}

// A read that panics on a lookup worker answers that entry
// content_unavailable instead of crashing the process; sibling entries,
// including those after more panics than there are workers, still answer.
func TestLookupRecordsRecoversEntryPanic(t *testing.T) {
	_, store := lookupHandler(t)
	panicking := panickingLookupStore{lookupStore: store, panics: map[string]bool{"rec-panic": true, "ver-2": true}}
	keys := map[string]corpus.Scope{"reader": {Organization: "org", Actions: []string{"content:read"}, Corpora: []string{"corpus"}}}
	handler, err := httpapi.New(nil, content.Service{RecordStore: panicking, Versions: panicking, Blobs: store}, retrieval.Service{}, uploads.Service{}, keys, catalogCursorKey)
	if err != nil {
		t.Fatal(err)
	}
	reference, _ := lookupHandler(t)
	entries := []map[string]string{{"record_id": "rec-1", "version_id": "ver-1"}}
	for range 2 * 8 {
		entries = append(entries, map[string]string{"record_id": "rec-panic"}, map[string]string{"record_id": "rec-2", "version_id": "ver-2"})
	}
	entries = append(entries, map[string]string{"record_id": "rec-2"}, map[string]string{"record_id": "rec-1", "version_id": "ver-1"})
	status, body := lookupCall(t, handler, "POST", "/v0/records/lookup", "reader", map[string]any{"items": entries}, "")
	if status != http.StatusOK {
		t.Fatalf("lookup: %d %v", status, body)
	}
	items := body["items"].([]any)
	if len(items) != len(entries) {
		t.Fatalf("items=%d want %d", len(items), len(entries))
	}
	unavailable := map[string]any{"code": "content_unavailable", "message": "content unavailable", "retryable": true}
	for i, entry := range entries {
		item := items[i].(map[string]any)
		want := map[string]any{"index": float64(i)}
		if entry["record_id"] == "rec-panic" || entry["version_id"] == "ver-2" {
			want["error"] = unavailable
		} else {
			_, record := lookupCall(t, reference, "GET", "/v0/records/"+entry["record_id"], "reader", nil, "")
			want["record"] = record
			if id, ok := entry["version_id"]; ok {
				_, version := lookupCall(t, reference, "GET", "/v0/records/"+entry["record_id"]+"/versions/"+id, "reader", nil, "")
				want["version"] = version
			}
		}
		if e, ok := item["error"].(map[string]any); ok {
			item["error"] = uncorrelated(e)
		}
		if !reflect.DeepEqual(item, want) {
			t.Fatalf("entry %d (%v):\n got %v\nwant %v", i, entry, item, want)
		}
	}
}
