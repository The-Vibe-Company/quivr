package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// imageHotHydratePerfTracer counts every PostgreSQL exchange and tells the
// hot statement apart from the canonical one and the post-read recheck.
type imageHotHydratePerfTracer struct {
	queries, hot, canonical, rechecks atomic.Int64
}

func (t *imageHotHydratePerfTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	t.queries.Add(1)
	switch {
	case strings.Contains(data.SQL, "image_leads AS MATERIALIZED"):
		t.hot.Add(1)
	case strings.Contains(data.SQL, "storage_orgs AS MATERIALIZED"):
		t.canonical.Add(1)
	case strings.Contains(data.SQL, "SELECT c.n,r.corpus_id"):
		t.rechecks.Add(1)
	}
	return ctx
}

func (*imageHotHydratePerfTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (t *imageHotHydratePerfTracer) reset() {
	t.queries.Store(0)
	t.hot.Store(0)
	t.canonical.Store(0)
	t.rechecks.Store(0)
}

// imageHotHydratePerfCounts is one hydration's exchange profile.
type imageHotHydratePerfCounts struct{ queries, hot, canonical, rechecks, gets int64 }

// imageHotHydratePerfFixture is a published Record whose later segments are
// image regions on a stored image Part with a thumbnail, beside text segments.
type imageHotHydratePerfFixture struct {
	ctx        context.Context
	pool       *pgxpool.Pool
	tracer     *imageHotHydratePerfTracer
	blobs      *hotHydrateScalePerfBlobStore
	store      ProjectionStore
	reader     content.Service
	scope      corpus.Scope
	principals context.Context
	org        string
	corpusID   string
	generation string
	recordID   string
	versionID  string
	otherVer   string
	// text holds the text segments (ordinal 0 is the segmentation lead);
	// crops the image region segments; orphan a crop whose Part has no blob.
	text   []content.Segment
	crops  []content.Segment
	orphan content.Segment
	other  content.Segment
}

var imageHotHydratePerfRegions = []string{
	`{"coordinate_system":"normalized_bbox","x":0,"y":0,"width":1,"height":1,"image_width":640,"image_height":480}`,
	`{"coordinate_system":"normalized_bbox","x":0.25,"y":0.1,"width":0.5,"height":0.4,"label":"visual_crop_0"}`,
	`{"coordinate_system":"normalized_bbox","x":0.6,"y":0.55,"width":0.35,"height":0.4,"label":"visual_crop_1"}`,
}

func imageHotHydratePerfSetup(tb testing.TB) *imageHotHydratePerfFixture {
	tb.Helper()
	ctx := tb.Context()
	poolCfg := AdapterPoolConfig(tb, ctx)
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(pool.Close)
	f := &imageHotHydratePerfFixture{ctx: ctx, pool: pool, tracer: &imageHotHydratePerfTracer{}, blobs: hotHydrateScalePerfNewBlobStore()}
	cfg := poolCfg.Copy()
	cfg.ConnConfig.Tracer = f.tracer
	observed, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(observed.Close)

	f.org = "image-hot-hydrate-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	f.scope = corpus.Scope{
		Organization: f.org,
		Actions:      []string{"corpora:write", "content:write", "content:read", "search:query"},
		Corpora:      []string{"*"},
	}
	corpora := Store{Pool: pool}
	c, _, err := (corpus.Service{Store: corpora}).Create(ctx, f.scope, corpus.CreateInput{Key: "images", Name: "Images"})
	if err != nil {
		tb.Fatal(err)
	}
	f.corpusID = c.ID
	mat := MaterializationStore{Pool: pool, Blobs: f.blobs}
	writer := content.Service{
		Corpora: corpora, RecordStore: RecordStore{Pool: pool}, Versions: VersionStore{Pool: pool},
		Submissions: SubmissionStore{Pool: pool}, Receipts: ReceiptStore{Pool: pool},
		Materialization: mat, Baseline: ProjectionStore{Pool: pool}, Blobs: f.blobs,
	}
	f.store = ProjectionStore{Pool: observed}
	f.reader = content.Service{Baseline: f.store, Blobs: f.blobs}

	g, err := ProjectionStore{Pool: pool}.Generation(ctx, f.org, c.ID)
	if err != nil {
		tb.Fatal(err)
	}
	f.generation = "image-gen-" + f.org
	if _, err := pool.Exec(ctx, `INSERT INTO projection_generations(id,collection,profile_version,space_id,organization,corpus_id,spaces,spaces_projected,ingestion_routing,coverage_routed)
 SELECT $1,collection,profile_version,space_id,$2,$3,spaces,spaces_projected,'{"default":"perf.fixture"}'::jsonb,true FROM projection_generations WHERE id=$4`, f.generation, f.org, c.ID, g.ID); err != nil {
		tb.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO corpus_projection_routes(organization,corpus_id,generation_id) VALUES($1,$2,$3)`, f.org, c.ID, f.generation); err != nil {
		tb.Fatal(err)
	}
	g.ID = f.generation

	ext := content.Extensions{
		content.CommonMetadataNamespace: {SchemaVersion: "1", Data: map[string]any{"language": "en", "source_type": "camera"}},
	}
	caption := "Harbor photo caption: café terrace at dusk 🌆"
	notes := "Second paragraph of field notes about the pier."
	body := caption + "\n\n" + notes
	notesStart := utf8.RuneCountInString(caption + "\n\n")
	inputs := []content.SegmentInput{
		{PartKey: "body", Start: 0, End: utf8.RuneCountInString(caption)},
		{PartKey: "body", Start: notesStart, End: utf8.RuneCountInString(body)},
	}
	// Placeholder text segments become image regions (and one orphan crop) below.
	for range len(imageHotHydratePerfRegions) + 1 {
		inputs = append(inputs, content.SegmentInput{PartKey: "body", Start: 0, End: 1 + len(inputs)})
	}
	var segments []content.Segment
	f.recordID, f.versionID, _, segments = hotHydrateScalePerfPublishedRecord(tb, ctx, writer, mat, f.blobs, f.scope, c.ID, g, "photo-doc", ext,
		content.Manifest{Kind: "manifest", Parts: []content.Part{
			{Key: "title", Role: "title", Content: content.Text{Kind: "text", Text: "Harbor Photo"}},
			{Key: "body", Role: "body", Content: content.Text{Kind: "text", Text: body}},
		}}, inputs)
	var others []content.Segment
	_, f.otherVer, _, others = hotHydrateScalePerfPublishedRecord(tb, ctx, writer, mat, f.blobs, f.scope, c.ID, g, "other-doc", ext,
		content.Manifest{Kind: "manifest", Parts: []content.Part{
			{Key: "body", Role: "body", Content: content.Text{Kind: "text", Text: "Unrelated text record."}},
		}}, []content.SegmentInput{{PartKey: "body", Start: 0, End: 9}})
	f.other = others[0]
	f.text = segments[:2]
	empty := content.Hash(nil)
	for k, s := range segments[2:] {
		part, region := "photo", imageHotHydratePerfRegions[min(k, len(imageHotHydratePerfRegions)-1)]
		if k == len(imageHotHydratePerfRegions) {
			part = "scan"
		}
		derivation := `{"ordinal":` + strconv.Itoa(s.Derivation.Ordinal) + `,"region":` + region + `}`
		if _, err := pool.Exec(ctx, `UPDATE segments SET part_key=$3,start_offset=0,end_offset=0,text_sha256=$4,derivation=$5::jsonb
 WHERE (organization,id)=($1,$2)`, f.org, s.ID, part, empty, derivation); err != nil {
			tb.Fatal(err)
		}
		s.PartKey, s.Start, s.End, s.Text = part, 0, 0, ""
		if k == len(imageHotHydratePerfRegions) {
			f.orphan = s
		} else {
			f.crops = append(f.crops, s)
		}
	}
	// The preferred image Part sorts after an alternate, as on a real upload.
	if _, err := pool.Exec(ctx, `INSERT INTO version_blob_parts(organization,version_id,part_key,blob_id,role,media_type,byte_length,sha256,width,height)
 VALUES($1,$2,'photo','photo-blob','image','image/png',1,$3,640,480),
       ($1,$2,'alternate','alternate-blob','image','image/jpeg',1,$3,200,100)`, f.org, f.versionID, content.Hash([]byte{1})); err != nil {
		tb.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO version_derivatives(organization,version_id,part_key,kind,variant,object_key,media_type,byte_length,sha256,width,height,producer)
 SELECT organization,version_id,part_key,$3,$4,'thumbnail-'||part_key,media_type,byte_length,sha256,width,height,'fixture'
 FROM version_blob_parts WHERE (organization,version_id)=($1,$2) AND part_key='photo'`, f.org, f.versionID, content.DerivativeImageRendition, content.VariantThumbnail); err != nil {
		tb.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE record_versions SET has_image_parts=true,materialized_at=materialized_at + interval '1 microsecond'
 WHERE (organization,id)=($1,$2)`, f.org, f.versionID); err != nil {
		tb.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE records SET record_acl=ARRAY['reader'] WHERE organization=$1`, f.org); err != nil {
		tb.Fatal(err)
	}
	f.principals = visibility.WithPrincipals(ctx, []string{"reader"})
	return f
}

// pinned returns the ranked, copyless shape of segment s: Weaviate omits the
// compact display payload of a visual crop and an image has no passage text.
func (f *imageHotHydratePerfFixture) pinned(s content.Segment) content.Candidate {
	return content.Candidate{SegmentID: s.ID, GenerationID: f.generation, VersionID: f.versionID}
}

// canonical is the same hit with no pin and no copy, which HydrateStreaming
// sends to hydrateCanonical alone: the reference every hot hit must equal.
func (f *imageHotHydratePerfFixture) canonical(cs []content.Candidate) []content.Candidate {
	out := make([]content.Candidate, len(cs))
	for i, c := range cs {
		out[i] = content.Candidate{SegmentID: c.SegmentID, GenerationID: c.GenerationID, IncludeLead: c.IncludeLead}
	}
	return out
}

func (f *imageHotHydratePerfFixture) hydrate(tb testing.TB, ctx context.Context, reader content.Service, cs []content.Candidate) (map[int]content.Hydrated, imageHotHydratePerfCounts, error) {
	tb.Helper()
	f.tracer.reset()
	f.blobs.gets.Store(0)
	got, err := reader.Hydrate(ctx, f.scope, cs)
	return got, imageHotHydratePerfCounts{f.tracer.queries.Load(), f.tracer.hot.Load(), f.tracer.canonical.Load(), f.tracer.rechecks.Load(), f.blobs.gets.Load()}, err
}

// parity hydrates cs and its canonical reference and requires equal results,
// returning the profile of the cs hydration.
func (f *imageHotHydratePerfFixture) parity(t *testing.T, ctx context.Context, reader content.Service, cs []content.Candidate) (map[int]content.Hydrated, imageHotHydratePerfCounts) {
	t.Helper()
	want, ref, err := f.hydrate(t, ctx, reader, f.canonical(cs))
	if err != nil {
		t.Fatalf("canonical reference: %v", err)
	}
	if ref.hot != 0 {
		t.Fatalf("canonical reference used %d hot statements, want 0", ref.hot)
	}
	got, counts, err := f.hydrate(t, ctx, reader, cs)
	if err != nil {
		t.Fatalf("hydrate: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("hot image hydration diverged from hydrateCanonical:\ngot:  %+v\nwant: %+v", got, want)
	}
	return got, counts
}

func imageHotHydratePerfExpect(t *testing.T, got, want imageHotHydratePerfCounts) {
	t.Helper()
	if got != want {
		t.Fatalf("exchange profile %+v, want %+v", got, want)
	}
}

// TestImageHotHydratePerfPredicates pins the eligibility of copyless image
// candidates without a database: only a pinned, copyless candidate is
// admitted, it requests canonical metadata, and only a fenced empty image
// region on the canonical empty-passage digest verifies.
func TestImageHotHydratePerfPredicates(t *testing.T) {
	t.Parallel()
	empty := content.Hash(nil)
	region := &content.ImageRegion{CoordinateSystem: "normalized_bbox", X: 0.25, Width: 0.5, Height: 0.5, Label: "visual_crop_0"}
	pinned := content.Candidate{SegmentID: "crop", GenerationID: "g", VersionID: "v"}
	for _, tc := range []struct {
		name string
		c    content.Candidate
		want bool
	}{
		{"pinned copyless", pinned, true},
		{"pinned with lead request", content.Candidate{SegmentID: "crop", GenerationID: "g", VersionID: "v", IncludeLead: true}, true},
		{"unpinned copyless", content.Candidate{SegmentID: "crop", GenerationID: "g"}, false},
		{"passage copy", content.Candidate{SegmentID: "crop", GenerationID: "g", VersionID: "v", Text: "x"}, false},
		{"display copy", content.Candidate{SegmentID: "crop", GenerationID: "g", VersionID: "v", DisplayPayload: &content.DisplayPayload{Compact: true, VersionID: "v"}}, false},
	} {
		if got := pinnedImageCandidate(tc.c); got != tc.want {
			t.Fatalf("%s: pinnedImageCandidate = %t, want %t", tc.name, got, tc.want)
		}
	}

	crop := content.Hydrated{VersionID: "v", TextSHA256: empty, Segment: content.Segment{ID: "crop", PartKey: "photo", Derivation: content.SegmentDerivation{Region: region}}}
	for _, tc := range []struct {
		name string
		c    content.Candidate
		edit func(*content.Hydrated)
		want bool
	}{
		{"image region on empty digest", pinned, func(*content.Hydrated) {}, true},
		{"stale pin binds no copy", content.Candidate{SegmentID: "crop", GenerationID: "g", VersionID: "older"}, func(*content.Hydrated) {}, true},
		{"text digest", pinned, func(h *content.Hydrated) { h.TextSHA256 = content.Hash([]byte("caption")) }, false},
		{"text offsets", pinned, func(h *content.Hydrated) { h.Segment.End = 4 }, false},
		{"no region", pinned, func(h *content.Hydrated) { h.Segment.Derivation.Region = nil }, false},
		{"unpinned", content.Candidate{SegmentID: "crop", GenerationID: "g"}, func(*content.Hydrated) {}, false},
	} {
		h := crop
		tc.edit(&h)
		if got := matchesDisplay(tc.c, &h); got != tc.want {
			t.Fatalf("%s: matchesDisplay = %t, want %t", tc.name, got, tc.want)
		}
	}

	cs := []content.Candidate{
		pinned,
		{SegmentID: "id-only", GenerationID: "g"},
		{SegmentID: "compact", GenerationID: "g", VersionID: "v", DisplayPayload: &content.DisplayPayload{Compact: true, VersionID: "v", CommonMetadata: json.RawMessage(`{"language":"en"}`)}},
	}
	_, args := hydrationVisibility(context.Background(), corpus.Scope{Organization: "org", Corpora: []string{"*"}}, cs, false, true)
	if missing, ok := args[8].([]bool); !ok || !reflect.DeepEqual(missing, []bool{true, false, false}) {
		t.Fatalf("hot display_metadata_missing = %#v, want [true false false]", args[8])
	}
	// The canonical statement keeps requesting metadata for every copyless hit.
	_, args = hydrationVisibility(context.Background(), corpus.Scope{Organization: "org", Corpora: []string{"*"}}, cs, true, false)
	if missing, ok := args[8].([]bool); !ok || !reflect.DeepEqual(missing, []bool{true, true, false}) {
		t.Fatalf("canonical display_metadata_missing = %#v, want [true true false]", args[8])
	}
}

// TestImageHotHydratePerfCanonicalParity proves field-by-field parity of
// hot image and crop hits with hydrateCanonical, their exchange counts, and
// every fallback and fence.
func TestImageHotHydratePerfCanonicalParity(t *testing.T) {
	if IsolatedAdapterDatabases() || adapterDatabases.config == nil {
		t.Parallel()
	}
	f := imageHotHydratePerfSetup(t)
	ctx := f.principals
	images := make([]content.Candidate, len(f.crops))
	for i, s := range f.crops {
		images[i] = f.pinned(s)
	}

	t.Run("image and crop hits hydrate in one hot statement", func(t *testing.T) {
		got, counts := f.parity(t, ctx, f.reader, images)
		imageHotHydratePerfExpect(t, counts, imageHotHydratePerfCounts{queries: 1, hot: 1})
		for i, s := range f.crops {
			h := got[i]
			m := h.Media
			if h.Segment.ID != s.ID || h.VersionID != f.versionID || h.Segment.Text != "" || len(h.Segment.SourceExcerpts) != 0 ||
				h.Segment.Derivation.Region == nil || !h.Segment.Derivation.Region.Valid() ||
				m == nil || m.PartKey != "photo" || m.BlobID != "photo-blob" || m.MediaType != "image/png" ||
				m.Width != 640 || m.Height != 480 || m.ThumbnailObjectKey != "thumbnail-photo" || m.Modality != "" ||
				h.Title != "Harbor Photo" || string(h.CommonMetadata) != `{"language": "en", "source_type": "camera"}` {
				t.Fatalf("crop %d: %+v media %+v metadata %s", i, h, m, h.CommonMetadata)
			}
		}
		if want := `{"coordinate_system":"normalized_bbox","x":0.25,"y":0.1,"width":0.5,"height":0.4,"label":"visual_crop_0"}`; mustImageHotHydratePerfJSON(t, got[1].Segment.Derivation.Region) != want {
			t.Fatalf("crop region %s, want %s", mustImageHotHydratePerfJSON(t, got[1].Segment.Derivation.Region), want)
		}
		hot, fallback, leads, err := f.store.hotHydrate(ctx, f.scope, images)
		if err != nil || len(hot) != len(images) || len(fallback) != 0 || len(leads) != 0 {
			t.Fatalf("hotHydrate verified %d/%d, fallback %v, leads %v: %v", len(hot), len(images), fallback, leads, err)
		}
		for i, l := range hot {
			if !l.VerifiedText || l.Blob.Key != "" || l.ExtensionsBlob.Key != "" {
				t.Fatalf("hot crop %d: %+v", i, l)
			}
		}
	})

	t.Run("mixed text and image batch needs no canonical statement", func(t *testing.T) {
		cs := append([]content.Candidate{
			{SegmentID: f.text[1].ID, GenerationID: f.generation, VersionID: f.versionID, Text: f.text[1].Text},
		}, images...)
		want, _, err := f.hydrate(t, ctx, f.reader, f.canonical(cs))
		if err != nil {
			t.Fatal(err)
		}
		got, counts, err := f.hydrate(t, ctx, f.reader, cs)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("mixed batch diverged: %v\ngot:  %+v\nwant: %+v", err, got, want)
		}
		imageHotHydratePerfExpect(t, counts, imageHotHydratePerfCounts{queries: 1, hot: 1})
	})

	t.Run("batches canonical hydration would shard keep their shards", func(t *testing.T) {
		cs := make([]content.Candidate, 0, hydrateShardThreshold)
		for len(cs) < hydrateShardThreshold {
			cs = append(cs, f.pinned(f.crops[len(cs)%len(f.crops)]))
		}
		shards := hydrateShards(len(cs), f.store.Pool.Config().MaxConns)
		_, counts := f.parity(t, ctx, f.reader, cs)
		switch {
		case shards > 1 && (counts.hot != 0 || counts.canonical == 0):
			t.Fatalf("%d shards: profile %+v, want only canonical statements", shards, counts)
		case shards <= 1:
			imageHotHydratePerfExpect(t, counts, imageHotHydratePerfCounts{queries: 1, hot: 1})
		}
		// Beside a projected copy, the batch is hot whatever its size.
		cs[0] = content.Candidate{SegmentID: f.text[1].ID, GenerationID: f.generation, VersionID: f.versionID, Text: f.text[1].Text}
		_, counts = f.parity(t, ctx, f.reader, cs)
		imageHotHydratePerfExpect(t, counts, imageHotHydratePerfCounts{queries: 1, hot: 1})
	})

	t.Run("stale pin keeps canonical semantics", func(t *testing.T) {
		c := f.pinned(f.crops[1])
		c.VersionID = f.otherVer
		_, counts := f.parity(t, ctx, f.reader, []content.Candidate{c})
		imageHotHydratePerfExpect(t, counts, imageHotHydratePerfCounts{queries: 1, hot: 1})
	})

	t.Run("lead request on an image hit", func(t *testing.T) {
		c := f.pinned(f.crops[1])
		c.IncludeLead = true
		// Alone, the single canonical statement resolves the lead inline; its
		// cold passage read is rechecked as on any canonical hit.
		got, counts := f.parity(t, ctx, f.reader, []content.Candidate{c})
		imageHotHydratePerfExpect(t, counts, imageHotHydratePerfCounts{queries: 2, canonical: 1, rechecks: 1, gets: 1})
		if lead := got[0].Lead; lead == nil || lead.SegmentID != f.text[0].ID || lead.Text != f.text[0].Text {
			t.Fatalf("lead %+v, want %s %q", lead, f.text[0].ID, f.text[0].Text)
		}
		// Beside a projected hit, the verified crop only asks for its lead.
		cs := []content.Candidate{{SegmentID: f.text[1].ID, GenerationID: f.generation, VersionID: f.versionID, Text: f.text[1].Text}, c}
		want, _, err := f.hydrate(t, ctx, f.reader, f.canonical(cs))
		if err != nil {
			t.Fatal(err)
		}
		mixed, counts, err := f.hydrate(t, ctx, f.reader, cs)
		if err != nil || !reflect.DeepEqual(mixed, want) {
			t.Fatalf("mixed lead batch diverged: %v\ngot:  %+v\nwant: %+v", err, mixed, want)
		}
		if counts.hot != 1 || counts.canonical != 1 {
			t.Fatalf("mixed lead batch profile %+v, want one hot and one canonical statement", counts)
		}
		_, fallback, leads, err := f.store.hotHydrate(ctx, f.scope, cs)
		if err != nil || len(fallback) != 0 || !reflect.DeepEqual(leads, []int{1}) {
			t.Fatalf("hotHydrate fallback %v leads %v: %v; want none and [1]", fallback, leads, err)
		}
	})

	t.Run("missing image blob part falls back", func(t *testing.T) {
		cs := []content.Candidate{f.pinned(f.orphan), images[0]}
		got, counts := f.parity(t, ctx, f.reader, cs)
		imageHotHydratePerfExpect(t, counts, imageHotHydratePerfCounts{queries: 2, hot: 1, canonical: 1})
		if len(got) != 2 {
			t.Fatalf("hydrated %d/2 hits", len(got))
		}
		_, fallback, _, err := f.store.hotHydrate(ctx, f.scope, cs)
		if err != nil || !reflect.DeepEqual(fallback, []int{0}) {
			t.Fatalf("hotHydrate fallback %v: %v; want [0]", fallback, err)
		}
	})

	t.Run("text segment with a forged empty copy falls back", func(t *testing.T) {
		cs := []content.Candidate{f.pinned(f.text[1]), images[0]}
		_, counts := f.parity(t, ctx, f.reader, cs)
		if counts.hot != 1 || counts.canonical != 1 || counts.gets == 0 {
			t.Fatalf("forged copy profile %+v, want hot, canonical and a passage read", counts)
		}
		_, fallback, _, err := f.store.hotHydrate(ctx, f.scope, cs)
		if err != nil || !reflect.DeepEqual(fallback, []int{0}) {
			t.Fatalf("hotHydrate fallback %v: %v; want [0]", fallback, err)
		}
	})

	t.Run("access, corpus, eligibility and currentness fences", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			ctx   context.Context
			scope corpus.Scope
			sql   string
			undo  string
		}{
			{name: "other principal", ctx: visibility.WithPrincipals(f.ctx, []string{"other"}), scope: f.scope},
			{name: "corpus outside scope", ctx: ctx, scope: corpus.Scope{Organization: f.org, Actions: f.scope.Actions, Corpora: []string{"other-corpus"}}},
			{name: "other organization", ctx: ctx, scope: corpus.Scope{Organization: f.org + "-other", Actions: f.scope.Actions, Corpora: []string{"*"}}},
			{name: "quarantined", ctx: ctx, scope: f.scope,
				sql: `UPDATE record_versions SET quarantined=true WHERE (organization,id)=($1,$2)`, undo: `UPDATE record_versions SET quarantined=false WHERE (organization,id)=($1,$2)`},
			{name: "baseline not ready", ctx: ctx, scope: f.scope,
				sql: `UPDATE record_versions SET baseline_ready=false WHERE (organization,id)=($1,$2)`, undo: `UPDATE record_versions SET baseline_ready=true WHERE (organization,id)=($1,$2)`},
			{name: "withdrawn", ctx: ctx, scope: f.scope,
				sql: `UPDATE records SET withdrawn=true WHERE organization=$1 AND current_version_id=$2`, undo: `UPDATE records SET withdrawn=false WHERE organization=$1 AND current_version_id=$2`},
			{name: "not current", ctx: ctx, scope: f.scope,
				sql: `UPDATE records SET current_version_id=NULL WHERE organization=$1 AND current_version_id=$2`, undo: `UPDATE records SET current_version_id=$2 WHERE organization=$1 AND id IN (SELECT record_id FROM record_versions WHERE (organization,id)=($1,$2))`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if tc.sql != "" {
					if _, err := f.pool.Exec(f.ctx, tc.sql, f.org, f.versionID); err != nil {
						t.Fatal(err)
					}
					defer func() {
						if _, err := f.pool.Exec(f.ctx, tc.undo, f.org, f.versionID); err != nil {
							t.Fatal(err)
						}
					}()
				}
				for _, cs := range [][]content.Candidate{images, f.canonical(images)} {
					f.tracer.reset()
					got, err := f.reader.Hydrate(tc.ctx, tc.scope, cs)
					if err != nil || len(got) != 0 {
						t.Fatalf("fenced hydration returned %+v, %v; want none", got, err)
					}
				}
			})
		}
		// Restored rows serve hot again.
		_, counts := f.parity(t, ctx, f.reader, images)
		imageHotHydratePerfExpect(t, counts, imageHotHydratePerfCounts{queries: 1, hot: 1})
	})

	t.Run("compacted metadata cold and warm cache", func(t *testing.T) {
		blob, err := f.blobs.Put(f.ctx, f.org, []byte(`{"quivr.metadata":{"data":{"language":"fr","source_type":"camera"}}}`))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.pool.Exec(f.ctx, `INSERT INTO content_blobs(organization,blob_id,object_key,sha256,byte_length)
 VALUES($1,'image-ext',$2,$3,$4)`, f.org, blob.Key, blob.SHA256, blob.Size); err != nil {
			t.Fatal(err)
		}
		if _, err := f.pool.Exec(f.ctx, `UPDATE record_versions SET extensions='{}',extensions_blob_id='image-ext' WHERE (organization,id)=($1,$2)`, f.org, f.versionID); err != nil {
			t.Fatal(err)
		}
		reader := f.reader
		reader.BlobCache = content.NewHydrationBlobCache(1 << 20)
		want, _, err := f.hydrate(t, ctx, f.reader, f.canonical(images))
		if err != nil {
			t.Fatal(err)
		}
		for i := range images {
			if string(want[i].CommonMetadata) != `{"language":"fr","source_type":"camera"}` {
				t.Fatalf("canonical compacted metadata %s", want[i].CommonMetadata)
			}
		}
		for _, tc := range []struct {
			name string
			want imageHotHydratePerfCounts
		}{
			// A cold read of the extensions Blob is rechecked once.
			{"cold", imageHotHydratePerfCounts{queries: 2, hot: 1, rechecks: 1, gets: 1}},
			{"warm", imageHotHydratePerfCounts{queries: 1, hot: 1}},
		} {
			got, counts, err := f.hydrate(t, ctx, reader, images)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("%s: compacted image hydration diverged: %v\ngot:  %+v\nwant: %+v", tc.name, err, got, want)
			}
			imageHotHydratePerfExpect(t, counts, tc.want)
		}

		// A compacted reference whose Blob row is gone is a missing
		// artifact on both paths, never metadata served from elsewhere.
		if _, err := f.pool.Exec(f.ctx, `UPDATE record_versions SET extensions_blob_id='image-ext-gone' WHERE (organization,id)=($1,$2)`, f.org, f.versionID); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := f.store.hotHydrate(ctx, f.scope, images); !errors.Is(err, content.ErrArtifactMissing) {
			t.Fatalf("hotHydrate with a missing extensions Blob: %v; want ErrArtifactMissing", err)
		}
		_, _, canonicalErr := f.hydrate(t, ctx, f.reader, f.canonical(images))
		_, _, hotErr := f.hydrate(t, ctx, reader, images)
		if !errors.Is(canonicalErr, content.ErrArtifactMissing) || !errors.Is(hotErr, content.ErrArtifactMissing) {
			t.Fatalf("missing extensions Blob: canonical %v, hot %v; want ErrArtifactMissing", canonicalErr, hotErr)
		}
	})
}

func mustImageHotHydratePerfJSON(tb testing.TB, v any) string {
	tb.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		tb.Fatal(err)
	}
	return string(data)
}

// BenchmarkImageHotHydratePerf pairs canonical and hot hydration of the same
// image and crop hits, alone and beside a projected text hit, reporting
// exchanges and allocations per operation. Before hot image hits, the mixed
// batch ran the hot statement and then a canonical one for its crops.
func BenchmarkImageHotHydratePerf(b *testing.B) {
	f := imageHotHydratePerfSetup(b)
	images := make([]content.Candidate, 0, 24)
	for len(images) < cap(images) {
		images = append(images, f.pinned(f.crops[len(images)%len(f.crops)]))
	}
	mixed := append([]content.Candidate{{SegmentID: f.text[1].ID, GenerationID: f.generation, VersionID: f.versionID, Text: f.text[1].Text}}, images[1:]...)
	for _, batch := range []struct {
		name string
		cs   []content.Candidate
	}{
		{"K24", images},
		{"K24Mixed", mixed},
	} {
		for _, mode := range []struct {
			name string
			cs   []content.Candidate
		}{
			{"canonical", f.canonical(batch.cs)},
			{"hot", batch.cs},
		} {
			b.Run(batch.name+"/"+mode.name, func(b *testing.B) {
				if got, err := f.reader.Hydrate(f.principals, f.scope, mode.cs); err != nil || len(got) != len(mode.cs) {
					b.Fatalf("hydrated %d/%d: %v", len(got), len(mode.cs), err)
				}
				f.tracer.reset()
				b.ReportAllocs()
				b.ResetTimer()
				for b.Loop() {
					if _, err := f.reader.Hydrate(f.principals, f.scope, mode.cs); err != nil {
						b.Fatal(err)
					}
				}
				b.ReportMetric(float64(f.tracer.queries.Load())/float64(b.N), "pg_exchanges/op")
				b.ReportMetric(float64(f.tracer.canonical.Load())/float64(b.N), "canonical_stmts/op")
			})
		}
	}
}
