package postgres_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/pluginhttp"
	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/normalization"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/processing"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/transport/httpapi"
	"github.com/The-Vibe-Company/quivr/internal/uploads"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
	"github.com/jackc/pgx/v5/pgconn"
)

// OpenVerified streams a stored object like the S3 adapter does.
func (m *objectMemory) OpenVerified(ctx context.Context, b content.Blob) (io.ReadCloser, error) {
	data, err := m.Read(ctx, b)
	if err != nil {
		return nil, err
	}
	return content.VerifiedReader(io.NopCloser(bytes.NewReader(data)), b), nil
}

func syntheticPNG(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for x := 0; x < width; x++ {
		img.Set(x, height/2, color.RGBA{R: 200, G: 120, B: 40, A: 255})
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// TestImageNormalizationPublishesMediaAndFencesContent owns the Slice 1
// storage contract against real PostgreSQL: a normalizer's Blob Part facts and
// engine-verified thumbnail are published with the Version, and the
// Record-scoped content lookup refuses, as absent, every caller or state a
// Version read would hide plus withdrawn Records and quarantined Versions.
func TestImageNormalizationPublishesMediaAndFencesContent(t *testing.T) {
	// This test sets the process-wide plugin signing keys.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := adapterPool(t, ctx)
	ring, err := plugins.NewSigningKeys()
	if err != nil {
		t.Fatal(err)
	}
	signing, _ := json.Marshal(map[string]plugins.SigningKeys{"example.photo": ring})
	t.Setenv(plugins.EnvSigningKeys, string(signing))
	run := time.Now().UTC().Format("20060102T150405.000000000")
	org := "adapter-derivatives-" + run
	scope := corpus.Scope{Organization: org, Actions: []string{"corpora:write", "content:write", "content:read"}, Corpora: []string{"*"}}
	corpora := corpus.Service{Store: postgres.Store{Pool: pool}}
	c, _, err := corpora.Create(ctx, scope, corpus.CreateInput{Key: "photos", Name: "Photos"})
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := corpora.Create(ctx, scope, corpus.CreateInput{Key: "other", Name: "Other"})
	if err != nil {
		t.Fatal(err)
	}

	input := syntheticPNG(t, 64, 48)
	thumbnail := syntheticPNG(t, 16, 12)
	blob := content.VerifiedBlob{ID: "blob_" + run, MediaType: "image/png", Blob: content.Blob{Key: "uploads/" + run, SHA256: content.Hash(input), Size: int64(len(input))}}
	if _, err := pool.Exec(ctx, `INSERT INTO verified_blobs(organization,blob_id,object_key,sha256,byte_length,media_type) VALUES($1,$2,$3,$4,$5,$6)`, org, blob.ID, blob.Blob.Key, blob.Blob.SHA256, blob.Blob.Size, blob.MediaType); err != nil {
		t.Fatal(err)
	}

	manifestPath := filepath.Join(t.TempDir(), plugins.ManifestFile)
	if err := os.WriteFile(manifestPath, []byte("id: example.photo\nversion: 1.0.0\ncompatibility:\n  engine: \">=0.1.0 <0.3.0\"\n  plugin_api: \">=0.22.0 <0.23.0\"\ncontributions:\n  normalizer:\n    media_types: [image/png]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var digest atomic.Value
	var invocations atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v0/discovery" {
			_ = json.NewEncoder(w).Encode(map[string]any{"plugin_api": "0.22.0", "plugin": map[string]any{"id": "example.photo", "version": "1.0.0"}, "manifest_digest": digest.Load(), "contributions": []string{"normalizer"}})
			return
		}
		invocations.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		_ = json.NewEncoder(w).Encode(plugins.NormalizerResponse{
			Manifest: content.Manifest{Kind: "manifest", Parts: []content.Part{
				{Key: "image", Role: "image", Content: content.Text{Kind: "blob", BlobID: blob.ID, MediaType: "image/png"}},
				{Key: "caption", ParentKey: "image", Role: "caption", Content: content.Text{Kind: "text", Text: "Harbour lights at dusk"}},
			}},
			PartMedia: []content.BlobPartFacts{{PartKey: "image", Width: 64, Height: 48, ExifOrientation: 1, OrientationNormalized: true}},
			Derivatives: []plugins.NormalizerDerivative{{PartKey: "image", Kind: "image_rendition", Variant: "thumbnail", MediaType: "image/png",
				Width: 16, Height: 12, SHA256: content.Hash(thumbnail), Data: thumbnail}},
		})
	}))
	defer server.Close()
	pin, err := plugins.LoadPin(plugins.PinConfig{Manifest: manifestPath, Endpoint: server.URL, Routes: []plugins.RouteConfig{{MediaType: "image/png"}}})
	if err != nil {
		t.Fatal(err)
	}
	digest.Store(pin.ManifestDigest)

	store := contentStores(pool)
	objects := &objectMemory{objects: map[string][]byte{blob.Blob.Key: input}}
	contents := content.Service{Corpora: postgres.Store{Pool: pool}, Submissions: store, Receipts: store, RecordStore: store, Versions: store, Materialization: store.MaterializationStore, Catalog: store, Blobs: objects,
		BlobSource: store.UploadStore, Relations: store, Routes: liveOf(t, pin), Normalizations: store.NormalizationStore, Supersession: store.NormalizationStore, Parts: store, Streams: objects}
	source := content.Source{CorpusID: c.ID, Namespace: "photos", RecordKey: "harbour"}
	receipt, err := contents.Accept(ctx, scope, content.Command{Key: "photo-" + run, Source: source, ACL: []string{"group:editors"}, Content: content.Text{Kind: "blob", BlobID: blob.ID, MediaType: "image/png"}})
	if err != nil {
		t.Fatal(err)
	}
	normalizer := normalization.Service{Content: contents, Store: store, Signer: staticSigner{}, Plugin: pluginhttp.Normalizer{}, Pin: liveOf(t, pin)}
	stage := &content.Stage1Normalization{}
	if err := contents.MaterializeStage1(ctx, org, receipt.ID, stage); !errors.Is(err, content.ErrNormalizationPending) {
		t.Fatalf("new routed receipt: got %v, want pending normalization", err)
	}
	if err := normalizer.NormalizeStage1(ctx, org, receipt.ID, stage); err != nil {
		t.Fatal(err)
	}
	if err := contents.MaterializeStage1(ctx, org, receipt.ID, stage); err != nil {
		t.Fatal(err)
	}
	if err := contents.MaterializeStage1(ctx, org, receipt.ID, stage); err != nil {
		t.Fatalf("resolved receipt replay: %v", err)
	}
	resolved, err := contents.Receipt(ctx, scope, receipt.ID)
	if err != nil || resolved.Outcome != "created" {
		t.Fatalf("receipt %+v %v", resolved, err)
	}
	// A newer acceptance between materialization and normalization must
	// prevent the plugin call, even though the activity retained Work.
	t.Run("superseded between stages", func(t *testing.T) {
		command := content.Command{
			Key: "older-" + run, Revision: "older", Position: "1",
			Source:  content.Source{CorpusID: c.ID, Namespace: "photos", RecordKey: "superseded"},
			Content: content.Text{Kind: "blob", BlobID: blob.ID, MediaType: "image/png"},
		}
		older, err := contents.Accept(ctx, scope, command)
		if err != nil {
			t.Fatal(err)
		}
		processor := processing.Service{Content: contents, Normalizer: normalizer}
		derive := func(run func(context.Context) error) error { return run(ctx) }
		normalize := func(invoke func(context.Context) error) error {
			command.Key, command.Revision, command.Position = "newer-"+run, "newer", "2"
			if _, err := contents.Accept(ctx, scope, command); err != nil {
				return err
			}
			return invoke(ctx)
		}
		before := invocations.Load()
		if err := processor.RunStage1(ctx, org, older.ID, derive, normalize, 3); err != nil {
			t.Fatal(err)
		}
		if got := invocations.Load(); got != before {
			t.Fatalf("superseded receipt reached the plugin: calls %d before, %d after", before, got)
		}
		view, err := contents.ProcessingVersion(ctx, org, older.ID)
		if err != nil || view.Availability.State != "quarantined" || len(view.Diagnostics) != 1 || view.Diagnostics[0].Code != content.CodeNormalizationSuperseded {
			t.Fatalf("superseded version availability=%+v diagnostics=%+v error=%v", view.Availability, view.Diagnostics, err)
		}
	})

	recordID, versionID := resolved.RecordID, resolved.VersionID

	// The Blob Part takes its type, length and checksum from the verified
	// Blob, its image facts from the normalizer; the derivative is the
	// engine's content-addressed object.
	var mediaType, sha string
	var size int64
	var width, height, orientation int
	var normalized bool
	if err := pool.QueryRow(ctx, `SELECT media_type,byte_length,sha256,width,height,exif_orientation,orientation_normalized FROM version_blob_parts WHERE organization=$1 AND version_id=$2 AND part_key='image'`, org, versionID).
		Scan(&mediaType, &size, &sha, &width, &height, &orientation, &normalized); err != nil {
		t.Fatal(err)
	}
	if mediaType != "image/png" || size != blob.Blob.Size || sha != blob.Blob.SHA256 || width != 64 || height != 48 || orientation != 1 || !normalized {
		t.Fatalf("blob part %s %d %s %dx%d %d %v", mediaType, size, sha, width, height, orientation, normalized)
	}
	var objectKey, producer string
	if err := pool.QueryRow(ctx, `SELECT object_key,producer FROM version_derivatives WHERE organization=$1 AND version_id=$2 AND part_key='image' AND kind='image_rendition' AND variant='thumbnail'`, org, versionID).
		Scan(&objectKey, &producer); err != nil {
		t.Fatal(err)
	}
	if objectKey != content.Hash([]byte(org))+"/sha256/"+content.Hash(thumbnail) || producer != "example.photo@1.0.0" {
		t.Fatalf("derivative %s by %s", objectKey, producer)
	}
	// The schema itself refuses a derivative without its Blob Part.
	var pgErr *pgconn.PgError
	_, err = pool.Exec(ctx, `INSERT INTO version_derivatives(organization,version_id,part_key,kind,variant,object_key,media_type,byte_length,sha256,width,height,producer) VALUES($1,$2,'caption','image_rendition','thumbnail',$3,'image/png',$4,$5,16,12,'example.photo@1.0.0')`,
		org, versionID, objectKey, len(thumbnail), content.Hash(thumbnail))
	if !errors.As(err, &pgErr) || pgErr.Code != "23503" {
		t.Fatalf("orphan derivative: %v", err)
	}

	// Multimodal ingestion reads each Blob Part's intrinsic size and its
	// preview, else its thumbnail, else nothing (the original).
	versions := postgres.VersionStore{Pool: pool}
	media, err := versions.IngestionMedia(ctx, org, versionID)
	if d := media["image"].Rendition; err != nil || len(media) != 1 || media["image"].Width != 64 || media["image"].Height != 48 || d == nil ||
		d.Variant != "thumbnail" || d.Blob.Key != objectKey || d.Blob.SHA256 != content.Hash(thumbnail) || d.Blob.Size != int64(len(thumbnail)) || d.MediaType != "image/png" || d.Width != 16 || d.Height != 12 {
		t.Fatalf("ingestion media %+v %+v %v", media, media["image"].Rendition, err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO version_derivatives(organization,version_id,part_key,kind,variant,object_key,media_type,byte_length,sha256,width,height,producer) VALUES($1,$2,'image','image_rendition','preview','preview-object','image/jpeg',7,$3,32,24,'example.photo@1.0.0')`,
		org, versionID, content.Hash([]byte("preview"))); err != nil {
		t.Fatal(err)
	}
	media, err = versions.IngestionMedia(ctx, org, versionID)
	if d := media["image"].Rendition; err != nil || d == nil ||
		d.Variant != "preview" || d.Blob.Key != "preview-object" || d.Width != 32 || d.Height != 24 || d.MediaType != "image/jpeg" {
		t.Fatalf("preview beside a thumbnail must win: %+v %v", media, err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM version_derivatives WHERE organization=$1 AND version_id=$2 AND variant='preview'`, org, versionID); err != nil {
		t.Fatal(err)
	}
	if media, err = versions.IngestionMedia(ctx, org, versionID); err != nil || media["image"].Rendition == nil || media["image"].Rendition.Variant != "thumbnail" || media["image"].Rendition.Blob.Key != objectKey {
		t.Fatalf("thumbnail fallback: %+v %v", media, err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM version_derivatives WHERE organization=$1 AND version_id=$2`, org, versionID); err != nil {
		t.Fatal(err)
	}
	if media, err = versions.IngestionMedia(ctx, org, versionID); err != nil || media["image"].Rendition != nil || media["image"].Width != 64 {
		t.Fatalf("no rendition: %+v %v", media, err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO version_derivatives(organization,version_id,part_key,kind,variant,object_key,media_type,byte_length,sha256,width,height,producer) VALUES($1,$2,'image','image_rendition','thumbnail',$3,'image/png',$4,$5,16,12,'example.photo@1.0.0')`,
		org, versionID, objectKey, len(thumbnail), content.Hash(thumbnail)); err != nil {
		t.Fatal(err)
	}

	editor := visibility.WithPrincipals(ctx, []string{"group:editors"})
	read := func(ctx context.Context, scope corpus.Scope, recordID, partKey, variant string) ([]byte, content.PartObject, error) {
		object, err := contents.PartContent(ctx, scope, recordID, versionID, partKey, variant)
		if err != nil {
			return nil, object, err
		}
		body, err := contents.OpenPartContent(ctx, object)
		if err != nil {
			return nil, object, err
		}
		defer body.Close()
		data, err := io.ReadAll(body)
		return data, object, err
	}
	for _, tc := range []struct {
		variant string
		want    []byte
		w, h    int
	}{{"", input, 64, 48}, {"original", input, 64, 48}, {"thumbnail", thumbnail, 16, 12}} {
		data, object, err := read(editor, scope, recordID, "image", tc.variant)
		if err != nil || !bytes.Equal(data, tc.want) || object.MediaType != "image/png" || object.Width != tc.w || object.Height != tc.h {
			t.Fatalf("variant %q: %d bytes %+v %v", tc.variant, len(data), object, err)
		}
	}

	otherScope := scope
	otherScope.Corpora = []string{other.ID}
	delegated, delegatedOther := scope, otherScope
	delegated.VisibilityMode, delegatedOther.VisibilityMode = visibility.Enforce, visibility.Enforce
	handler, err := httpapi.New(corpora.Store, contents, retrieval.Service{}, uploads.Service{},
		map[string]corpus.Scope{"delegated": delegated, "other": delegatedOther}, []byte("part-content-cursor-key-0123456789"))
	if err != nil {
		t.Fatal(err)
	}
	rangeGET := func(key, principal string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v0/records/"+recordID+"/versions/"+versionID+"/parts/image/content", nil)
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("X-Quivr-Actor", "0123456789abcdef0123456789abcdef")
		req.Header.Set("X-Quivr-Principals", principal)
		req.Header.Set("Range", "bytes=0-2")
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		return res
	}
	if res := rangeGET("delegated", "group:editors"); res.Code != http.StatusPartialContent || !bytes.Equal(res.Body.Bytes(), input[:3]) {
		t.Fatalf("authorized range: HTTP %d, body %q", res.Code, res.Body)
	}
	for _, tc := range []struct{ key, principal string }{
		{"delegated", "group:visitors"},
		{"other", "group:editors"},
	} {
		if res := rangeGET(tc.key, tc.principal); res.Code != http.StatusNotFound || res.Header().Get("Content-Range") != "" {
			t.Fatalf("hidden range for %s/%s: HTTP %d, headers %v", tc.key, tc.principal, res.Code, res.Header())
		}
	}

	hidden := map[string]func() error{
		"principal outside the ACL": func() error {
			_, _, err := read(visibility.WithPrincipals(ctx, []string{"group:visitors"}), scope, recordID, "image", "")
			return err
		},
		"scope without the Corpus": func() error { _, _, err := read(editor, otherScope, recordID, "image", ""); return err },
		"another Record":           func() error { _, _, err := read(editor, scope, "record_missing", "image", ""); return err },
		"text Part":                func() error { _, _, err := read(editor, scope, recordID, "caption", ""); return err },
		"missing derivative":       func() error { _, _, err := read(editor, scope, recordID, "image", "preview"); return err },
		"unknown variant":          func() error { _, _, err := read(editor, scope, recordID, "image", "poster"); return err },
	}
	for name, attempt := range hidden {
		if err := attempt(); !errors.Is(err, corpus.ErrNotFound) {
			t.Fatalf("%s: %v, want not found", name, err)
		}
	}
	noRead := scope
	noRead.Actions = []string{"content:write"}
	if _, _, err := read(editor, noRead, recordID, "image", ""); err == nil || errors.Is(err, corpus.ErrNotFound) {
		t.Fatalf("missing content:read: %v", err)
	}

	// Search hydration of the caption carries its Version's image Blob Part
	// and the thumbnail's storage locator, never a signed URL, under the same
	// fences as the hit.
	v, err := contents.TrustedVersion(ctx, org, c.ID, recordID, versionID)
	if err != nil {
		t.Fatal(err)
	}
	seg, err := wholeParts(org, v)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.SaveSegmentation(ctx, org, seg); err != nil {
		t.Fatal(err)
	}
	g, err := store.Generation(ctx, org, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Promote(ctx, org, seg, g); err != nil {
		t.Fatal(err)
	}
	caption := content.Candidate{SegmentID: seg.Segments[0].ID, GenerationID: g.ID}
	hit, err := hydrateOne(editor, store, scope, caption)
	want := content.HitMedia{PartKey: "image", MediaType: "image/png", BlobID: blob.ID, Width: 64, Height: 48, ThumbnailObjectKey: objectKey}
	if err != nil || hit.Media == nil || *hit.Media != want {
		t.Fatalf("hydrated media %+v %v, want %+v", hit.Media, err, want)
	}
	if _, err := hydrateOne(visibility.WithPrincipals(ctx, []string{"group:visitors"}), store, scope, caption); !errors.Is(err, corpus.ErrNotFound) {
		t.Fatalf("hydration outside the ACL: %v", err)
	}

	// A quarantined Version and a withdrawn Record serve nothing.
	if _, err := pool.Exec(ctx, `UPDATE record_versions SET quarantined=true WHERE organization=$1 AND id=$2`, org, versionID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := read(editor, scope, recordID, "image", ""); !errors.Is(err, corpus.ErrNotFound) {
		t.Fatalf("quarantined: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE record_versions SET quarantined=false WHERE organization=$1 AND id=$2`, org, versionID); err != nil {
		t.Fatal(err)
	}
	if _, err := contents.Withdraw(ctx, scope, content.Withdrawal{Key: "withdraw-" + run, Source: source}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := read(editor, scope, recordID, "image", "thumbnail"); !errors.Is(err, corpus.ErrNotFound) {
		t.Fatalf("withdrawn: %v", err)
	}
	if res := rangeGET("delegated", "group:editors"); res.Code != http.StatusNotFound || res.Header().Get("Content-Range") != "" {
		t.Fatalf("tombstoned range: HTTP %d, headers %v", res.Code, res.Header())
	}

}
