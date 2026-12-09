package pluginhttp_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/pluginhttp"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
)

const multimodalManifest = `id: example.vision
version: 1.0.0
compatibility:
  engine: ">=0.1.0 <0.3.0"
  plugin_api: ">=0.20.0 <0.21.0"
contributions:
  ingestion:
    spaces:
      example.vision.image:
        version: "1"
        model: example/vision-2
        dimensions: 2
        metric: cosine
        indexes: [image]
        query_modalities: [text]
`

type stubBlobSource struct {
	blobs map[string]content.VerifiedBlob
	err   error
}

func (s stubBlobSource) VerifiedBlob(_ context.Context, _, blobID string) (content.VerifiedBlob, error) {
	if s.err != nil {
		return content.VerifiedBlob{}, s.err
	}
	b, ok := s.blobs[blobID]
	if !ok {
		return content.VerifiedBlob{}, content.ErrUnverifiedBlob
	}
	return b, nil
}

type stubBatchBlobSource struct {
	stubBlobSource
	org              string
	ids              []string
	batches, singles int
}

func (s *stubBatchBlobSource) VerifiedBlob(ctx context.Context, org, id string) (content.VerifiedBlob, error) {
	s.singles++
	return s.stubBlobSource.VerifiedBlob(ctx, org, id)
}

func (s *stubBatchBlobSource) VerifiedBlobs(_ context.Context, org string, ids []string) (map[string]content.VerifiedBlob, error) {
	s.batches++
	s.org, s.ids = org, slices.Clone(ids)
	return s.blobs, s.err
}

type stubSigner struct {
	signedKey string
}

func (s *stubSigner) PresignGet(_ context.Context, objectKey string, ttl time.Duration) (string, time.Time, error) {
	s.signedKey = objectKey
	return "https://storage.example/signed/" + objectKey, time.Now().UTC().Add(ttl), nil
}

// A Plugin API 0.20 ingestion plugin declaring an image space receives signed
// Blob Part references (never inline bytes) and returns normalized region
// provenance mapped onto content.SegmentInput. Older text-only plugins continue
// to refuse Blob-only Versions.
func TestMultimodalIngestionSignsBlobPartsAndMapsRegions(t *testing.T) {
	ring, err := plugins.NewSigningKeys()
	if err != nil {
		t.Fatal(err)
	}
	signing, _ := json.Marshal(map[string]plugins.SigningKeys{"example.vision": ring})
	t.Setenv(plugins.EnvSigningKeys, string(signing))
	var received plugins.SegmentAndEmbedRequest
	var pin *plugins.Pin
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveDiscovery(w, r, pin) {
			return
		}
		if r.URL.Path != plugins.SegmentAndEmbedRoute {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"segments": []map[string]any{
				{
					"part_key": "image",
					"start":    0,
					"end":      0,
					"region": map[string]any{
						"coordinate_system": "normalized_bbox",
						"x":                 0.25,
						"y":                 0.5,
						"width":             0.5,
						"height":            0.25,
						"image_width":       800,
						"image_height":      600,
						"label":             "grid:1,0",
					},
					"vectors": map[string][]float64{
						"example.vision.image": {0.6, 0.8},
					},
				},
			},
		})
	}))
	defer srv.Close()

	pin, err = plugins.LoadPinManifest([]byte(multimodalManifest), "vision", plugins.PinConfig{Endpoint: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	sha := strings.Repeat("a", 64)
	signer := &stubSigner{}
	source := &stubBatchBlobSource{stubBlobSource: stubBlobSource{blobs: map[string]content.VerifiedBlob{
		"blob-img-1": {
			ID:        "blob-img-1",
			MediaType: "image/png",
			Blob:      content.Blob{Key: "orgs/o1/blobs/blob-img-1", SHA256: sha, Size: 512},
		},
	}}}
	ingestor := pluginhttp.Ingestor{Pin: pin, BlobSource: source, Signer: signer}
	v := content.Version{
		ID:       "ver-img-1",
		RecordID: "rec-img-1",
		Manifest: content.Manifest{
			Kind: "manifest",
			Parts: []content.Part{{
				Key:  "image",
				Role: "image",
				Content: content.Text{
					Kind:       "blob",
					BlobID:     "blob-img-1",
					MediaType:  "image/png",
					BlobSHA256: sha,
				},
			}},
		},
	}

	segs, err := ingestor.SegmentAndEmbed(context.Background(), "org-1", "corpus-1", v, []string{"example.vision.image@1"})
	if err != nil {
		t.Fatalf("SegmentAndEmbed: %v", err)
	}
	if signer.signedKey != "orgs/o1/blobs/blob-img-1" {
		t.Fatalf("signed key = %q, want orgs/o1/blobs/blob-img-1", signer.signedKey)
	}
	if len(received.BlobParts) != 1 || received.BlobParts[0].Reference.Kind != "signed_url" || received.BlobParts[0].SHA256 != sha {
		t.Fatalf("unexpected blob_parts sent: %+v", received.BlobParts)
	}
	if len(segs) != 1 || segs[0].Region == nil || segs[0].Region.Label != "grid:1,0" || segs[0].Region.X != 0.25 || segs[0].Region.ImageWidth != 800 {
		t.Fatalf("unexpected mapped segment: %+v", segs)
	}

	// Verify content.PluginSegmentation and SaveSegmentation accept image regions
	// and produce stable SegmentIDs.
	segInputs := []content.SegmentInput{segs[0].SegmentInput}
	segmentation, err := content.PluginSegmentation("org-1", v, ingestor.Descriptor().Recipe, nil, segInputs)
	if err != nil {
		t.Fatalf("PluginSegmentation: %v", err)
	}
	if len(segmentation.Segments) != 1 || segmentation.Segments[0].Derivation.Region == nil || segmentation.Segments[0].Derivation.NormalizedSHA256 != sha {
		t.Fatalf("unexpected segmentation: %+v", segmentation)
	}

	// Text-only plugins (<0.20.0) continue to refuse Blob-only Versions cleanly.
	textPin, err := plugins.LoadPinManifest([]byte(embedderManifest), "embedder", plugins.PinConfig{Endpoint: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	_, err = (pluginhttp.Ingestor{Pin: textPin, BlobSource: ingestor.BlobSource, Signer: signer}).SegmentAndEmbed(context.Background(), "org-1", "corpus-1", v, []string{"acme.embedder.small@1"})
	if !errors.Is(err, content.ErrIngestionRefused) {
		t.Fatalf("text-only plugin on blob-only version: got %v, want ErrIngestionRefused", err)
	}

	if source.batches != 1 || source.singles != 0 || source.org != "org-1" || !slices.Equal(source.ids, []string{"blob-img-1"}) {
		t.Fatalf("multimodal lookup used %d batches and %d singles for %s %v", source.batches, source.singles, source.org, source.ids)
	}
	missing := v.Manifest.Parts[0]
	missing.Key, missing.Content.BlobID = "missing", "blob-missing"
	v.Manifest.Parts = append(v.Manifest.Parts, missing)
	_, err = ingestor.SegmentAndEmbed(context.Background(), "org-1", "corpus-1", v, []string{"example.vision.image@1"})
	var refusal *content.Refusal
	if !errors.As(err, &refusal) || refusal.Reason.Message != `Blob Part "missing" (blob-missing) is not a verified Blob: unverified_blob` {
		t.Fatalf("missing Blob diagnostic: %v", err)
	}
	if source.batches != 2 || source.singles != 0 || !slices.Equal(source.ids, []string{"blob-img-1", "blob-missing"}) {
		t.Fatalf("multimodal lookup used %d batches and %d singles for %v", source.batches, source.singles, source.ids)
	}

	// Unverified Blob refuses ingestion; transient BlobSource errors remain retryable ErrUnavailable.
	_, err = (pluginhttp.Ingestor{Pin: pin, BlobSource: stubBlobSource{}, Signer: signer}).SegmentAndEmbed(context.Background(), "org-1", "corpus-1", v, []string{"example.vision.image@1"})
	if !errors.Is(err, content.ErrIngestionRefused) {
		t.Fatalf("unverified blob: got %v, want ErrIngestionRefused", err)
	}
	_, err = (pluginhttp.Ingestor{Pin: pin, BlobSource: stubBlobSource{err: errors.New("db timeout")}, Signer: signer}).SegmentAndEmbed(context.Background(), "org-1", "corpus-1", v, []string{"example.vision.image@1"})
	if !errors.Is(err, pluginhttp.ErrUnavailable) {
		t.Fatalf("transient blob store error: got %v, want ErrUnavailable", err)
	}
}

type stubMedia struct {
	media map[string]content.IngestionMedia
	calls int
}

func (s *stubMedia) IngestionMedia(context.Context, string, string) (map[string]content.IngestionMedia, error) {
	s.calls++
	return s.media, nil
}

// A Plugin API 0.23 plugin reads each image Blob Part through its rendition
// when the Version has one (a preview, else a thumbnail, chosen by the
// store) and receives the Part's intrinsic size; a Part without a rendition
// is read from its original. A 0.20 plugin keeps reading originals with no
// size, even when renditions exist.
func TestMultimodalIngestionPrefersRenditionsAndSendsDimensions(t *testing.T) {
	ring, err := plugins.NewSigningKeys()
	if err != nil {
		t.Fatal(err)
	}
	signing, _ := json.Marshal(map[string]plugins.SigningKeys{"example.vision": ring})
	t.Setenv(plugins.EnvSigningKeys, string(signing))
	var received plugins.SegmentAndEmbedRequest
	var pin *plugins.Pin
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveDiscovery(w, r, pin) {
			return
		}
		received = plugins.SegmentAndEmbedRequest{}
		if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var segments []map[string]any
		for _, bp := range received.BlobParts {
			segments = append(segments, map[string]any{"part_key": bp.Key, "start": 0, "end": 0, "region": map[string]any{"coordinate_system": "normalized_bbox", "x": 0, "y": 0, "width": 1, "height": 1}, "vectors": map[string][]float64{"example.vision.image": {0.6, 0.8}}})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"segments": segments})
	}))
	defer srv.Close()

	thumb := content.Blob{Key: "orgs/o1/sha256/thumb", SHA256: strings.Repeat("b", 64), Size: 2048}
	blobs := stubBlobSource{blobs: map[string]content.VerifiedBlob{
		"blob-photo": {ID: "blob-photo", MediaType: "image/png", Blob: content.Blob{Key: "uploads/photo", SHA256: strings.Repeat("a", 64), Size: 9 << 20}},
		"blob-scan":  {ID: "blob-scan", MediaType: "image/webp", Blob: content.Blob{Key: "uploads/scan", SHA256: strings.Repeat("c", 64), Size: 4096}},
	}}
	media := &stubMedia{media: map[string]content.IngestionMedia{
		"photo": {Width: 4000, Height: 3000, Rendition: &content.Derivative{PartKey: "photo", Kind: "image_rendition", Variant: "thumbnail", MediaType: "image/jpeg", Width: 512, Height: 384, Blob: thumb}},
		"scan":  {Width: 800, Height: 600},
	}}
	v := content.Version{ID: "ver-1", RecordID: "rec-1", Manifest: content.Manifest{Kind: "manifest", Parts: []content.Part{
		{Key: "photo", Role: "image", Content: content.Text{Kind: "blob", BlobID: "blob-photo", MediaType: "image/png"}},
		{Key: "caption", ParentKey: "photo", Role: "caption", Content: content.Text{Kind: "text", Text: "Harbour lights"}},
		{Key: "scan", Role: "image", Content: content.Text{Kind: "blob", BlobID: "blob-scan", MediaType: "image/webp"}},
	}}}
	for _, tc := range []struct {
		api  string
		want []plugins.IngestionBlobPart
	}{
		{">=0.23.0 <0.24.0", []plugins.IngestionBlobPart{
			{Key: "photo", Role: "image", BlobID: "blob-photo", MediaType: "image/jpeg", SizeBytes: thumb.Size, SHA256: thumb.SHA256, Width: 4000, Height: 3000},
			{Key: "scan", Role: "image", BlobID: "blob-scan", MediaType: "image/webp", SizeBytes: 4096, SHA256: strings.Repeat("c", 64), Width: 800, Height: 600},
		}},
		{">=0.20.0 <0.21.0", []plugins.IngestionBlobPart{
			{Key: "photo", Role: "image", BlobID: "blob-photo", MediaType: "image/png", SizeBytes: 9 << 20, SHA256: strings.Repeat("a", 64)},
			{Key: "scan", Role: "image", BlobID: "blob-scan", MediaType: "image/webp", SizeBytes: 4096, SHA256: strings.Repeat("c", 64)},
		}},
	} {
		t.Run(tc.api, func(t *testing.T) {
			manifest := strings.Replace(multimodalManifest, `">=0.20.0 <0.21.0"`, `"`+tc.api+`"`, 1)
			pin, err = plugins.LoadPinManifest([]byte(manifest), "vision", plugins.PinConfig{Endpoint: srv.URL})
			if err != nil {
				t.Fatal(err)
			}
			signer := &stubSigner{}
			ingestor := pluginhttp.Ingestor{Pin: pin, BlobSource: blobs, Signer: signer, Media: media}
			if _, err := ingestor.SegmentAndEmbed(context.Background(), "org-1", "corpus-1", v, []string{"example.vision.image@1"}); err != nil {
				t.Fatal(err)
			}
			if len(received.BlobParts) != len(tc.want) {
				t.Fatalf("blob_parts %+v", received.BlobParts)
			}
			for n, got := range received.BlobParts {
				want := tc.want[n]
				wantURL := "https://storage.example/signed/" + map[string]string{"blob-photo": "uploads/photo", "blob-scan": "uploads/scan"}[want.BlobID]
				if want.SHA256 == thumb.SHA256 {
					wantURL = "https://storage.example/signed/" + thumb.Key
				}
				if got.Reference.URL != wantURL {
					t.Fatalf("part %s signed %s, want %s", got.Key, got.Reference.URL, wantURL)
				}
				got.Reference = plugins.NormalizerReference{}
				if got != want {
					t.Fatalf("part %d: %+v, want %+v", n, got, want)
				}
			}
		})
	}
	if media.calls != 1 {
		t.Fatalf("media read %d times, want once for the 0.23 plugin", media.calls)
	}
}
