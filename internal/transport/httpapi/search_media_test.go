package httpapi_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/transport/httpapi"
	"github.com/The-Vibe-Company/quivr/internal/uploads"
)

// imageSearch is every search dependency of an image query over one Corpus
// whose image space encodes image queries, and one hit with a thumbnail.
type imageSearch struct {
	query retrieval.Request
	text  bool
}

func (*imageSearch) Authorize(context.Context, corpus.Scope, []string) error { return nil }
func (*imageSearch) Generation(context.Context, string, string) (content.Generation, error) {
	return content.Generation{ID: "generation", Collection: "Search", ProfileVersion: retrieval.ProfileVersion, SpaceID: "image@1",
		SpacesProjected: true, ModalityProjected: true,
		Spaces: []content.GenerationSpace{{ID: "image@1", Role: content.SpaceServed, OwnerPluginID: "example.image"}}}, nil
}
func (*imageSearch) VectorSpaces(context.Context, string, string) (content.Generation, []content.SpaceCoverage, int64, error) {
	served := int64(1)
	space := content.SpaceCoverage{GenerationRole: content.SpaceServed, OwnerPluginID: "example.image", Segments: 1, ServingSegments: &served}
	space.ID, space.Metric, space.Indexes, space.QueryModalities = "image@1", "cosine", []string{"image"}, []string{"text", "image"}
	space.Dimensions = 2
	return content.Generation{}, []content.SpaceCoverage{space}, 1, nil
}
func (*imageSearch) Manifest() *plugins.Manifest {
	return &plugins.Manifest{ID: "example.image.retrieve", Version: "1.0.0",
		Compatibility: plugins.Compatibility{Engine: ">=0.1.0 <0.3.0", PluginAPI: ">=0.23.0 <0.24.0"},
		Contributions: plugins.Contributions{Retrieval: &plugins.Retrieval{Profiles: map[string]plugins.RetrievalProfile{"default": {MaxLatencyMS: 2000}}}}}
}
func (*imageSearch) Configuration() json.RawMessage { return json.RawMessage(`{}`) }
func (s *imageSearch) Round(_ context.Context, q plugins.SearchRequest) ([]byte, error) {
	if q.Round == 1 {
		request := map[string]any{"primitive": "near_vector", "space": "image@1", "k": 5}
		if q.Query.Modality == plugins.QueryModalityImage {
			request["query_blob_id"] = q.Query.BlobID
		} else {
			request["query_text"] = q.Query.Text
		}
		return json.Marshal(map[string]any{"requests": []any{request}})
	}
	var hits []map[string]any
	for _, served := range q.Served {
		for _, c := range served.Candidates {
			hits = append(hits, map[string]any{"segment_id": c.SegmentID, "score": c.Score})
		}
	}
	return json.Marshal(map[string]any{"ranking": map[string]any{"hits": hits}})
}
func (*imageSearch) Owns(space string) bool { return space == "image@1" }
func (*imageSearch) EncodeQuery(context.Context, string, string, string) ([]float32, error) {
	return []float32{0, 1}, nil
}
func (*imageSearch) EncodeImageQuery(context.Context, string, string, string) ([]float32, error) {
	return []float32{1, 0}, nil
}
func (*imageSearch) Publish(context.Context, content.Generation, string, string, string, content.Version, content.Segmentation) error {
	return nil
}
func (*imageSearch) PublishEmbeddings(context.Context, content.Generation, string, []content.EmbeddingData) error {
	return nil
}
func (s *imageSearch) Search(_ context.Context, _ []retrieval.Route, _ corpus.Scope, q retrieval.Request) ([]content.Candidate, error) {
	s.query = q
	return []content.Candidate{{SegmentID: "segment-image", GenerationID: "generation", Score: 0.9}}, nil
}

type imageSearchBaseline struct {
	content.BaselineRepository
	display content.Hydrated
}

func (b *imageSearchBaseline) Hydrate(_ context.Context, _ corpus.Scope, cs []content.Candidate) (map[int]content.Located, error) {
	out := map[int]content.Located{}
	for i, c := range cs {
		out[i] = content.Located{Hydrated: content.Hydrated{
			RecordID: "record-image", VersionID: "version-image", SegmentationID: "segmentation-image", GenerationID: c.GenerationID,
			CorpusID: b.display.CorpusID, Namespace: b.display.Namespace, RecordKey: b.display.RecordKey,
			AcceptedAt: b.display.AcceptedAt, Title: b.display.Title, CommonMetadata: b.display.CommonMetadata,
			EmbeddingID: "embedding-image", SpaceID: "image@1", TextSHA256: content.Hash(nil),
			Availability: content.Availability{State: "retrieval_ready", Current: true, Searchable: true},
			Media:        &content.HitMedia{PartKey: "photo", MediaType: "image/png", BlobID: "blob-photo", Width: 640, Height: 480, ThumbnailObjectKey: "derivatives/thumb-photo"},
			Segment: content.Segment{ID: c.SegmentID, PartKey: "photo", Derivation: content.SegmentDerivation{
				Modality: content.ModalityImage, Region: &content.ImageRegion{CoordinateSystem: "normalized_bbox", Width: 1, Height: 1}}},
		}}
		if b.display.Media != nil {
			located := out[i]
			located.Media = b.display.Media
			located.Segment = b.display.Segment
			located.Segment.ID = c.SegmentID
			located.VerifiedText = true
			out[i] = located
		}
	}
	return out, nil
}
func (imageSearchBaseline) RecheckHydration(_ context.Context, _ corpus.Scope, cs []content.Candidate) (map[int]bool, error) {
	out := map[int]bool{}
	for i := range cs {
		out[i] = true
	}
	return out, nil
}

type imageSearchBlobs struct{}

func (imageSearchBlobs) VerifiedBlob(_ context.Context, _, id string) (content.VerifiedBlob, error) {
	if id != "blob-query" {
		return content.VerifiedBlob{}, content.ErrUnverifiedBlob
	}
	return content.VerifiedBlob{ID: id, MediaType: "image/jpeg", Blob: content.Blob{Key: "uploads/blob-query", Size: 3, SHA256: "ab"}}, nil
}

type imageSearchSigner struct{}

func (imageSearchSigner) PresignGet(_ context.Context, key string, ttl time.Duration) (string, time.Time, error) {
	return "https://storage.example/" + key + "?signature=s", time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC).Add(ttl), nil
}

// Transport owns the literal keys of an image search: query_blob_id in place
// of query, include_media, filter.modalities, and each hit's modality and
// media, whose storage locator never leaves the engine.
func TestSearchImageQueryWireContract(t *testing.T) {
	s := &imageSearch{}
	baseline := &imageSearchBaseline{display: content.Hydrated{
		CorpusID: "corpus_a", Namespace: "gallery", RecordKey: "harbour",
		AcceptedAt: time.Date(2026, 10, 2, 3, 4, 5, 0, time.UTC),
		Title:      "Harbour at dawn", CommonMetadata: json.RawMessage(`{"tags":["landscape"],"featured":true}`),
	}}
	handler, err := httpapi.New(knownCorpora{}, content.Service{}, retrieval.Service{Ranker: s, Routing: s, Projection: s, Registry: s, Spaces: s, Thumbnails: imageSearchSigner{},
		Hydrator: content.Hydrator{Baseline: baseline}, QueryBlobs: imageSearchBlobs{}}, uploads.Service{},
		map[string]corpus.Scope{observer: {Organization: "org_a", Actions: []string{"content:read", "search:query"}, Corpora: []string{"*"}}}, catalogCursorKey)
	if err != nil {
		t.Fatal(err)
	}
	post := func(body string) (int, map[string]any) {
		r := httptest.NewRequest(http.MethodPost, "/v0/search", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+observer)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		checkedAPI(t, handler).ServeHTTP(w, r)
		if !strings.Contains(body, `"include_media":true`) && strings.Contains(w.Body.String(), "derivatives/") {
			t.Fatalf("the thumbnail's storage locator leaked without include_media: %s", w.Body)
		}
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return w.Code, out
	}

	status, body := post(`{"query_blob_id":"blob-query","corpus_ids":["corpus_a"],"include_media":true,"filter":{"modalities":["image"]}}`)
	if status != 200 {
		t.Fatalf("image search: %d %v", status, body)
	}
	if got := s.query.Modalities; len(got) != 1 || got[0] != "image" {
		t.Fatalf("filter.modalities reached the projection as %v", got)
	}
	hit := body["items"].([]any)[0].(map[string]any)
	for key, want := range map[string]any{
		"source":          map[string]any{"corpus_id": "corpus_a", "namespace": "gallery", "record_key": "harbour"},
		"accepted_at":     "2026-10-02T03:04:05Z",
		"title":           "Harbour at dawn",
		"common_metadata": map[string]any{"tags": []any{"landscape"}, "featured": true},
	} {
		if got := hit[key]; !reflect.DeepEqual(got, want) {
			t.Errorf("hit.%s = %v, want %v", key, got, want)
		}
	}
	media, _ := hit["media"].(map[string]any)
	if hit["modality"] != "image" || media == nil || media["part_key"] != "photo" || media["media_type"] != "image/png" || media["blob_id"] != "blob-photo" ||
		media["width"] != float64(640) || media["height"] != float64(480) ||
		media["thumbnail_url"] != "https://storage.example/derivatives/thumb-photo?signature=s" || media["thumbnail_expires_at"] != "2030-01-02T03:06:05Z" {
		t.Fatalf("hit = %v", hit)
	}
	if _, leaked := media["thumbnail_object_key"]; leaked {
		t.Fatalf("media carries its storage locator: %v", media)
	}

	// A hit without display metadata omits it. Media has no URL without opt-in.
	baseline.display = content.Hydrated{}
	status, body = post(`{"query_blob_id":"blob-query","corpus_ids":["corpus_a"]}`)
	if status != 200 {
		t.Fatalf("image search without include_media: %d %v", status, body)
	}
	hit = body["items"].([]any)[0].(map[string]any)
	for _, key := range []string{"source", "accepted_at", "title", "common_metadata"} {
		if value, present := hit[key]; present {
			t.Errorf("hit.%s = %v, want omitted", key, value)
		}
	}
	media = hit["media"].(map[string]any)
	if _, signed := media["thumbnail_url"]; signed || media["blob_id"] != "blob-photo" {
		t.Fatalf("media without include_media = %v", media)
	}

	// A text query can find a timestamped transcript. The media handle
	// addresses the audio Part, independently of the transcript's Part key.
	duration := int64(9000)
	baseline.display = content.Hydrated{
		Media: &content.HitMedia{PartKey: "audio take", MediaType: "audio/mpeg", BlobID: "blob-audio", Modality: "audio", DurationMS: &duration},
		Segment: content.Segment{PartKey: "body", Derivation: content.SegmentDerivation{
			Temporal: &content.TemporalAnchor{Unit: "milliseconds", StartMS: 0, EndMS: 450}}},
	}
	status, body = post(`{"query":"harbour","corpus_ids":["corpus_a"],"filter":{"modalities":["audio"]}}`)
	if status != 200 || !reflect.DeepEqual(s.query.Modalities, []string{"audio"}) {
		t.Fatalf("audio search: HTTP %d, filter %v, response %v", status, s.query.Modalities, body)
	}
	hit = body["items"].([]any)[0].(map[string]any)
	if got, want := hit["temporal"], (map[string]any{"unit": "milliseconds", "start_ms": float64(0), "end_ms": float64(450)}); !reflect.DeepEqual(got, want) {
		t.Fatalf("audio temporal = %v, want %v", got, want)
	}
	if got, want := hit["media"], (map[string]any{
		"blob_id": "blob-audio", "part_key": "audio take", "media_type": "audio/mpeg", "modality": "audio", "duration_ms": float64(9000),
		"content_path": "/v0/records/record-image/versions/version-image/parts/audio%20take/content",
	}); !reflect.DeepEqual(got, want) {
		t.Fatalf("audio media = %v, want %v", got, want)
	}

	for _, tc := range []struct{ body, code string }{
		{`{"query":"harbour","query_blob_id":"blob-query","corpus_ids":["corpus_a"]}`, "invalid_schema"},
		{`{"corpus_ids":["corpus_a"],"include_media":true}`, "invalid_schema"},
		{`{"query":"harbour","corpus_ids":["corpus_a"],"filter":{"modalities":["image","image"]}}`, "invalid_schema"},
		{`{"query":"harbour","corpus_ids":["corpus_a"],"filter":{"modalities":["hologram"]}}`, "invalid_schema"},
		{`{"query_blob_id":"blob-unknown","corpus_ids":["corpus_a"]}`, "unverified_blob"},
		{`{"query_blob_id":"blob-query","corpus_ids":["corpus_a"],"mode":"lexical"}`, "unsupported_search"},
	} {
		status, body := post(tc.body)
		if status != 422 || body["code"] != tc.code {
			t.Fatalf("%s: %d %v, want 422 %s", tc.body, status, body, tc.code)
		}
	}
}
