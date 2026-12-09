package postgres_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/pluginhttp"
	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/normalization"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
)

type verifiedBlobs map[string]content.VerifiedBlob

func (b verifiedBlobs) VerifiedBlob(_ context.Context, _, id string) (content.VerifiedBlob, error) {
	if v, ok := b[id]; ok {
		return v, nil
	}
	return content.VerifiedBlob{}, content.ErrUnverifiedBlob
}

// normalizerServer serves one normalizer over the Plugin Protocol; answer
// builds its output from the request's input Blob.
func normalizerServer(t *testing.T, id, api, mediaType string, answer func(plugins.NormalizerInput) plugins.NormalizerResponse) (*plugins.Pin, *[]string) {
	t.Helper()
	manifest := filepath.Join(t.TempDir(), plugins.ManifestFile)
	yaml := fmt.Sprintf("id: %s\nversion: 1.0.0\ncompatibility:\n  engine: \">=0.1.0 <0.3.0\"\n  plugin_api: \">=%s <0.26.0\"\ncontributions:\n  normalizer:\n    media_types: [%s]\n", id, api, mediaType)
	if err := os.WriteFile(manifest, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var inputs []string
	var pin *plugins.Pin
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v0/discovery" {
			_ = json.NewEncoder(w).Encode(map[string]any{"plugin_api": api, "plugin": map[string]any{"id": id, "version": "1.0.0"}, "manifest_digest": pin.ManifestDigest, "contributions": []string{"normalizer"}})
			return
		}
		var req plugins.NormalizerRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		inputs = append(inputs, req.Input.BlobID)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(answer(req.Input))
	}))
	t.Cleanup(server.Close)
	var err error
	if pin, err = plugins.LoadPin(plugins.PinConfig{Manifest: manifest, Endpoint: server.URL, Routes: []plugins.RouteConfig{{MediaType: mediaType}}}); err != nil {
		t.Fatal(err)
	}
	return pin, &inputs
}

// TestMetadataDocumentAndMediaFileBecomeOneVersionInEitherOrder is the
// end-to-end contract of sidecar pairing on real PostgreSQL: the commands a
// connector submits for a lone media file and for its metadata document with
// the media file as a companion (ADR 0011), accepted in both orders, leave one
// Record whose desired Version has the document's description and persons
// and the media file as an image Blob Part with its facts and thumbnail.
func TestMetadataDocumentAndMediaFileBecomeOneVersionInEitherOrder(t *testing.T) {
	// This test sets the process-wide plugin signing keys.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := adapterPool(t, ctx)
	ring, err := plugins.NewSigningKeys()
	if err != nil {
		t.Fatal(err)
	}
	signing, _ := json.Marshal(map[string]plugins.SigningKeys{"example.document": ring, "example.photo": ring})
	t.Setenv(plugins.EnvSigningKeys, string(signing))
	const docType = "application/vnd.iptc.g2.newsitem+xml"
	persons := []any{"Jane Example", "John Sample"}
	document, documentInputs := normalizerServer(t, "example.document", "0.25.0", docType, func(in plugins.NormalizerInput) plugins.NormalizerResponse {
		return plugins.NormalizerResponse{
			Manifest: content.Manifest{Kind: "manifest", Parts: []content.Part{
				{Key: "headline", Role: "title", Content: content.Text{Kind: "text", Text: "Harbour lighthouse at sunrise"}},
				{Key: "caption", Role: "caption", Content: content.Text{Kind: "text", Text: "Fishing boats pass the breakwater at dawn."}},
				{Key: "source", Role: "source", Content: content.Text{Kind: "blob", BlobID: in.BlobID, MediaType: in.MediaType}},
			}},
			Extensions: content.Extensions{content.CommonMetadataNamespace: {SchemaVersion: "1", Data: map[string]any{"source_type": "photo", "persons": persons}}},
		}
	})
	thumbnail := syntheticPNG(t, 16, 12)
	photo, photoInputs := normalizerServer(t, "example.photo", "0.22.0", "image/png", func(in plugins.NormalizerInput) plugins.NormalizerResponse {
		return plugins.NormalizerResponse{
			Manifest: content.Manifest{Kind: "manifest", Parts: []content.Part{
				{Key: "image", Role: "image", Content: content.Text{Kind: "blob", BlobID: in.BlobID, MediaType: in.MediaType}},
				{Key: "title", ParentKey: "image", Role: "title", Content: content.Text{Kind: "text", Text: "embedded title the document overrides"}},
			}},
			PartMedia: []content.BlobPartFacts{{PartKey: "image", Width: 64, Height: 48, ExifOrientation: 1, OrientationNormalized: true}},
			Derivatives: []plugins.NormalizerDerivative{{PartKey: "image", Kind: "image_rendition", Variant: "thumbnail", MediaType: "image/png",
				Width: 16, Height: 12, SHA256: content.Hash(thumbnail), Data: thumbnail}},
		}
	})
	set, err := plugins.NewPinSet([]*plugins.Pin{document, photo})
	if err != nil {
		t.Fatal(err)
	}
	live, err := plugins.NewLive("", set)
	if err != nil {
		t.Fatal(err)
	}

	for _, order := range []string{"media file first", "document first"} {
		t.Run(order, func(t *testing.T) {
			run := time.Now().UTC().Format("20060102T150405.000000000")
			org := "adapter-companions-" + run
			scope := corpus.Scope{Organization: org, Actions: []string{"corpora:write", "content:write", "content:read"}, Corpora: []string{"*"}}
			c, _, err := (corpus.Service{Store: postgres.Store{Pool: pool}}).Create(ctx, scope, corpus.CreateInput{Key: "photos", Name: "Photos"})
			if err != nil {
				t.Fatal(err)
			}
			pixels := syntheticPNG(t, 64, 48)
			xml := []byte(`<newsItem><itemMeta><itemClass qcode="ninat:picture"/></itemMeta></newsItem>`)
			doc := content.VerifiedBlob{ID: "blob_doc_" + run, MediaType: docType, Blob: content.Blob{Key: "uploads/doc-" + run, SHA256: content.Hash(xml), Size: int64(len(xml))}}
			media := content.VerifiedBlob{ID: "blob_png_" + run, MediaType: "image/png", Blob: content.Blob{Key: "uploads/png-" + run, SHA256: content.Hash(pixels), Size: int64(len(pixels))}}
			for _, b := range []content.VerifiedBlob{doc, media} {
				if _, err := pool.Exec(ctx, `INSERT INTO verified_blobs(organization,blob_id,object_key,sha256,byte_length,media_type) VALUES($1,$2,$3,$4,$5,$6)`, org, b.ID, b.Blob.Key, b.Blob.SHA256, b.Blob.Size, b.MediaType); err != nil {
					t.Fatal(err)
				}
			}
			store := contentStores(pool)
			objects := &objectMemory{objects: map[string][]byte{doc.Blob.Key: xml, media.Blob.Key: pixels}}
			contents := content.Service{Corpora: postgres.Store{Pool: pool}, Submissions: store, Receipts: store, RecordStore: store, Versions: store, Materialization: store, Catalog: store, Blobs: objects,
				BlobSource: verifiedBlobs{doc.ID: doc, media.ID: media}, Relations: store, Routes: live, Normalizations: store, Parts: store, Streams: objects, Supersession: store}
			normalizer := normalization.Service{Content: contents, Store: store, Signer: staticSigner{}, Plugin: pluginhttp.Normalizer{}, Pin: live}
			// The two commands the connector submits for one photo: the lone
			// media file at its ordinary position, and the document with the
			// media file as a companion in the paired position band.
			source := content.Source{CorpusID: c.ID, Namespace: "wire", RecordKey: "abc%2Fdef"}
			lone := content.Command{Key: "lone-" + run, Source: source, Position: "2", Content: content.Text{Kind: "blob", BlobID: media.ID, MediaType: media.MediaType}}
			paired := content.Command{Key: "paired-" + run, Source: source, Position: "1000000000000000000000000000001", Content: content.Text{Kind: "blob", BlobID: doc.ID, MediaType: docType},
				Companions: []content.Part{{Key: "media", Role: content.CompanionRole, Content: content.Text{Kind: "blob", BlobID: media.ID, MediaType: media.MediaType}}}}
			commands := []content.Command{lone, paired}
			if order == "document first" {
				commands = []content.Command{paired, lone}
			}
			*documentInputs, *photoInputs = nil, nil
			records := map[string]bool{}
			var pairedVersion string
			for _, command := range commands {
				receipt, err := contents.Accept(ctx, scope, command)
				if err != nil {
					t.Fatal(err)
				}
				if err := normalizer.Normalize(ctx, org, receipt.ID); err != nil {
					t.Fatal(err)
				}
				if err := contents.Materialize(ctx, org, receipt.ID); err != nil {
					t.Fatal(err)
				}
				resolved, err := contents.Receipt(ctx, scope, receipt.ID)
				if err != nil {
					t.Fatal(err)
				}
				records[resolved.RecordID] = true
				if command.Key == paired.Key {
					pairedVersion = resolved.VersionID
				}
			}
			if len(records) != 1 {
				t.Fatalf("the document and its media file made %d Records, want one", len(records))
			}
			var recordID string
			for id := range records {
				recordID = id
			}
			// The Version the Record converges on; search ingestion makes it
			// the served current Version.
			var desired string
			if err := pool.QueryRow(ctx, `SELECT desired_version_id FROM records WHERE organization=$1 AND id=$2`, org, recordID).Scan(&desired); err != nil || desired != pairedVersion {
				t.Fatalf("desired Version %q, want the paired Version %q (%v)", desired, pairedVersion, err)
			}
			v, err := contents.Version(ctx, scope, recordID, desired)
			if err != nil {
				t.Fatal(err)
			}
			var keys []string
			var image content.Part
			for _, p := range v.Manifest.Parts {
				keys = append(keys, p.Key)
				if p.Key == "media" {
					image = p
				}
			}
			if !slices.Equal(keys, []string{"headline", "caption", "source", "media"}) || image.Role != "image" || image.Content.Kind != "blob" || image.Content.BlobID != media.ID || image.Content.BlobSHA256 != media.Blob.SHA256 {
				t.Fatalf("desired Version Parts %v, image Part %+v, diagnostics %+v", keys, image, v.Diagnostics)
			}
			if got, _ := v.Extensions[content.CommonMetadataNamespace].Data["persons"].([]any); !slices.Equal(got, persons) {
				t.Fatalf("common_metadata %+v, want persons %v", v.Extensions[content.CommonMetadataNamespace].Data, persons)
			}
			var width, height int
			var producer string
			if err := pool.QueryRow(ctx, `SELECT b.width,b.height,d.producer FROM version_blob_parts b JOIN version_derivatives d ON (d.organization,d.version_id,d.part_key)=(b.organization,b.version_id,b.part_key) WHERE b.organization=$1 AND b.version_id=$2 AND b.part_key='media' AND d.variant='thumbnail'`, org, v.ID).Scan(&width, &height, &producer); err != nil {
				t.Fatalf("the image Part has no facts or thumbnail: %v", err)
			}
			if width != 64 || height != 48 || producer != "example.photo@1.0.0" {
				t.Fatalf("image Part %dx%d thumbnail by %s", width, height, producer)
			}
			// The lone media file is normalized only while it is the current
			// Version: accepted after its pair, it never calls a plugin.
			wantPhoto := []string{media.ID, media.ID}
			if order == "document first" {
				wantPhoto = []string{media.ID}
			}
			if !slices.Equal(*photoInputs, wantPhoto) || !slices.Equal(*documentInputs, []string{doc.ID}) {
				t.Fatalf("photo normalizer inputs %v, document normalizer inputs %v; want %v and one document", *photoInputs, *documentInputs, wantPhoto)
			}
		})
	}
}
