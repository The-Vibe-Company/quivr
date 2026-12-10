package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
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

// hotHydrateScalePerfBlobStore is an in-memory content.Blobs implementation
// that verifies SHA-256 on Read and counts canonical blob reads.
type hotHydrateScalePerfBlobStore struct {
	mu    sync.Mutex
	blobs map[string][]byte
	seq   int
	gets  atomic.Int64
}

func hotHydrateScalePerfNewBlobStore() *hotHydrateScalePerfBlobStore {
	return &hotHydrateScalePerfBlobStore{blobs: map[string][]byte{}}
}

func (s *hotHydrateScalePerfBlobStore) Put(_ context.Context, org string, data []byte) (content.Blob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	key := fmt.Sprintf("%s/blob-%d", org, s.seq)
	cp := slices.Clone(data)
	s.blobs[key] = cp
	return content.Blob{Key: key, SHA256: content.Hash(cp), Size: int64(len(cp))}, nil
}

func (s *hotHydrateScalePerfBlobStore) Read(_ context.Context, blob content.Blob) ([]byte, error) {
	s.gets.Add(1)
	s.mu.Lock()
	data, ok := s.blobs[blob.Key]
	s.mu.Unlock()
	if !ok {
		return nil, content.ErrArtifactMissing
	}
	if int64(len(data)) != blob.Size || content.Hash(data) != blob.SHA256 {
		return nil, content.ErrArtifactCorrupt
	}
	return slices.Clone(data), nil
}

// hotHydrateScalePerfTracer counts PostgreSQL queries issued during hydration.
type hotHydrateScalePerfTracer struct {
	queries  atomic.Int64
	lookups  atomic.Int64
	rechecks atomic.Int64
}

func (t *hotHydrateScalePerfTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	t.queries.Add(1)
	switch {
	case strings.Contains(data.SQL, "hits AS MATERIALIZED"):
		t.lookups.Add(1)
	case strings.Contains(data.SQL, "SELECT c.n,r.corpus_id"):
		t.rechecks.Add(1)
	}
	return ctx
}

func (*hotHydrateScalePerfTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (t *hotHydrateScalePerfTracer) reset() {
	t.queries.Store(0)
	t.lookups.Store(0)
	t.rechecks.Store(0)
}

func hotHydrateScalePerfPublishedRecord(
	t *testing.T,
	ctx context.Context,
	service content.Service,
	store MaterializationStore,
	blobs *hotHydrateScalePerfBlobStore,
	scope corpus.Scope,
	corpusID string,
	g content.Generation,
	key string,
	ext content.Extensions,
	manifest content.Manifest,
	segInputs []content.SegmentInput,
) (recordID, versionID, segmentationID string, segments []content.Segment) {
	t.Helper()
	cmd := content.Command{
		Key:        key,
		Source:     content.Source{CorpusID: corpusID, Namespace: "perf", RecordKey: key},
		Extensions: ext,
		Content:    content.Text{Kind: "manifest"},
		Manifest:   &manifest,
	}
	receipt, err := service.Accept(ctx, scope, cmd)
	if err != nil {
		t.Fatalf("accept %s: %v", key, err)
	}
	work, _, err := store.Work(ctx, scope.Organization, receipt.ID)
	if err != nil {
		t.Fatalf("work %s: %v", key, err)
	}
	var parts []content.PartBlob
	for _, p := range manifest.Parts {
		if p.Content.Kind != "text" {
			continue
		}
		b, err := blobs.Put(ctx, scope.Organization, []byte(p.Content.Text))
		if err != nil {
			t.Fatalf("put part %s/%s: %v", key, p.Key, err)
		}
		parts = append(parts, content.PartBlob{Key: p.Key, Role: p.Role, Blob: b})
	}
	rawManifest, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("marshal manifest %s: %v", key, err)
	}
	manifestBlob, err := blobs.Put(ctx, scope.Organization, rawManifest)
	if err != nil {
		t.Fatalf("put manifest %s: %v", key, err)
	}
	if err := store.Publish(ctx, work, content.Publication{
		Normalized: parts[0].Blob,
		Manifest:   manifestBlob,
		Parts:      parts,
	}); err != nil {
		t.Fatalf("publish %s: %v", key, err)
	}
	v := content.Version{ID: work.VersionID, RecordID: work.RecordID, Manifest: manifest}
	seg, err := content.PluginSegmentation(scope.Organization, v, "plugin:perf.fixture@1", json.RawMessage(`{"plugin_id":"perf.fixture"}`), segInputs)
	if err != nil {
		t.Fatalf("segment %s: %v", key, err)
	}
	if err := service.SaveSegmentation(ctx, scope.Organization, v, seg); err != nil {
		t.Fatalf("save segmentation %s: %v", key, err)
	}
	if err := service.Promote(ctx, scope.Organization, seg, g); err != nil {
		t.Fatalf("promote %s: %v", key, err)
	}
	return work.RecordID, work.VersionID, seg.ID, seg.Segments
}

// TestHotHydrateScalePerfShardFloorAndCap verifies that hydration stays single-batch
// for all K < 128 and caps fan-out to 4..6 shards for K >= 128.
func TestHotHydrateScalePerfShardFloorAndCap(t *testing.T) {
	t.Parallel()
	if hydrateShardThreshold != 128 {
		t.Fatalf("hydrateShardThreshold = %d, want 128", hydrateShardThreshold)
	}
	if hydrateMaxShards < 4 || hydrateMaxShards > 6 {
		t.Fatalf("hydrateMaxShards = %d, want within [4, 6]", hydrateMaxShards)
	}
	for k := 0; k < 128; k++ {
		for _, maxConns := range []int32{1, 4, 16, 32, 64, 128, 256} {
			if got := hydrateShards(k, maxConns); got != 1 {
				t.Fatalf("hydrateShards(%d, %d) = %d, want 1 below threshold 128", k, maxConns, got)
			}
		}
	}
	for _, tc := range []struct {
		k        int
		maxConns int32
		want     int
	}{
		{k: 128, maxConns: 1, want: 1},
		{k: 128, maxConns: 8, want: 2},
		{k: 128, maxConns: 16, want: 4},
		{k: 128, maxConns: 24, want: hydrateMaxShards},
		{k: 128, maxConns: 100, want: hydrateMaxShards},
		{k: 200, maxConns: 64, want: hydrateMaxShards},
		{k: 512, maxConns: 200, want: hydrateMaxShards},
	} {
		if got := hydrateShards(tc.k, tc.maxConns); got != tc.want {
			t.Fatalf("hydrateShards(%d, %d) = %d, want %d", tc.k, tc.maxConns, got, tc.want)
		}
	}
}

// TestHotHydrateScalePerfPassageTextWithoutDisplayPayload verifies that candidates
// carrying passageText without compactDisplayPayload request inline metadata in
// hydrationVisibility, pass matchesDisplay only when SHA-256 (and optional VersionID)
// verify, and reject tampered or empty text cleanly.
func TestHotHydrateScalePerfPassageTextWithoutDisplayPayload(t *testing.T) {
	t.Parallel()
	text := "Harbor digest: café naïve 日本語 🚢 opening report"
	digest := content.Hash([]byte(text))
	hydrated := &content.Hydrated{
		VersionID:  "v-1",
		TextSHA256: digest,
		Segment: content.Segment{
			ID:      "seg-1",
			PartKey: "body",
			Start:   0,
			End:     utf8.RuneCountInString(text),
		},
	}

	// Missing DisplayPayload with verified passageText passes with matching or empty VersionID.
	for _, tc := range []struct {
		name      string
		candidate content.Candidate
		want      bool
	}{
		{
			name:      "verified passageText without DisplayPayload and matching version",
			candidate: content.Candidate{SegmentID: "seg-1", GenerationID: "g-1", VersionID: "v-1", Text: text},
			want:      true,
		},
		{
			name:      "verified passageText without DisplayPayload and empty version",
			candidate: content.Candidate{SegmentID: "seg-1", GenerationID: "g-1", Text: text},
			want:      true,
		},
		{
			name:      "tampered passageText without DisplayPayload rejected by SHA-256",
			candidate: content.Candidate{SegmentID: "seg-1", GenerationID: "g-1", VersionID: "v-1", Text: text + " tampered"},
			want:      false,
		},
		{
			name:      "wrong VersionID without DisplayPayload rejected",
			candidate: content.Candidate{SegmentID: "seg-1", GenerationID: "g-1", VersionID: "v-other", Text: text},
			want:      false,
		},
		{
			name:      "empty text without DisplayPayload rejected",
			candidate: content.Candidate{SegmentID: "seg-1", GenerationID: "g-1", VersionID: "v-1", Text: ""},
			want:      false,
		},
	} {
		if got := matchesDisplay(tc.candidate, hydrated); got != tc.want {
			t.Fatalf("%s: matchesDisplay = %t, want %t", tc.name, got, tc.want)
		}
	}

	// hydrationVisibility marks display_metadata_missing=true for DisplayPayload==nil && Text!=""
	// so hotHydrate reads inline record_versions.extensions or resolves extensions_blob_id.
	cs := []content.Candidate{
		{SegmentID: "s-text-only", GenerationID: "g-1", Text: text},
		{SegmentID: "s-canonical", GenerationID: "g-1"},
		{SegmentID: "s-compact-no-cm", GenerationID: "g-1", Text: text, DisplayPayload: &content.DisplayPayload{Compact: true, VersionID: "v-1"}},
		{SegmentID: "s-compact-with-cm", GenerationID: "g-1", Text: text, DisplayPayload: &content.DisplayPayload{Compact: true, VersionID: "v-1", CommonMetadata: json.RawMessage(`{"language":"en"}`)}},
	}
	_, args := hydrationVisibility(context.Background(), corpus.Scope{Organization: "org", Corpora: []string{"*"}}, cs, false, true)
	missing, ok := args[8].([]bool)
	if !ok || len(missing) != len(cs) {
		t.Fatalf("hot hydrationVisibility missing arg = %#v, want []bool of len %d", args[8], len(cs))
	}
	wantMissing := []bool{true, false, true, false}
	if !reflect.DeepEqual(missing, wantMissing) {
		t.Fatalf("hot display_metadata_missing = %v, want %v", missing, wantMissing)
	}

	// Hot SQL must project multi-range derivation fields, inline metadata, extensions blob gate,
	// and serving fences (baseline_ready, quarantined, has_image_parts).
	hotSQL := hotHydrateHeadSQL + hotHydrateTailSQL
	for _, fragment := range []string{
		"sg.derivation->'source_ranges'",
		"sg.derivation->>'source_separator'",
		"c.display_metadata_missing AND v.extensions ? 'quivr.metadata' THEN v.extensions->'quivr.metadata'->'data' END AS common_metadata",
		"c.display_metadata_missing AND v.extensions_blob_id IS NOT NULL AND NOT (v.extensions ? 'quivr.metadata') AS needs_extensions_blob",
		"v.baseline_ready",
		"v.quarantined",
		"v.has_image_parts IS FALSE AND v.image_parts_materialized_at=v.materialized_at",
	} {
		if !strings.Contains(hotSQL, fragment) {
			t.Fatalf("hotHydrate SQL missing %q", fragment)
		}
	}
}

// TestHotHydrateScalePerfSplitSourceExcerptsParity compares splitSourceExcerpts
// directly against content.PluginSegmentation across [title, body@0], multi-paragraph,
// and Unicode rune-offset packed segments, and checks malformed range rejections.
func TestHotHydrateScalePerfSplitSourceExcerptsParity(t *testing.T) {
	t.Parallel()
	title := "Überblick: 日本語タイトル 🧭"
	body := "First café paragraph with naïve runes.\n\nSecond paragraph — 東京駅 🚆 arrives on time.\n\nThird paragraph closing note ü."
	p2 := "Appendix αβγδ with multi-byte symbols ✓✓."
	manifest := content.Manifest{
		Kind: "manifest",
		Parts: []content.Part{
			{Key: "title", Role: "title", Content: content.Text{Kind: "text", Text: title}},
			{Key: "body", Role: "body", Content: content.Text{Kind: "text", Text: body}},
			{Key: "appendix", Role: "body", Content: content.Text{Kind: "text", Text: p2}},
		},
	}
	titleRunes := utf8.RuneCountInString(title)
	para1 := "First café paragraph with naïve runes."
	para2Start := utf8.RuneCountInString(para1 + "\n\n")
	para2 := "Second paragraph — 東京駅 🚆 arrives on time."
	para2End := para2Start + utf8.RuneCountInString(para2)
	para3Start := para2End + utf8.RuneCountInString("\n\n")
	para3End := utf8.RuneCountInString(body)
	p2Runes := utf8.RuneCountInString(p2)

	inputs := []content.SegmentInput{
		// Packed lead: [title, body@0] (include_title_in_lead: true shape)
		{
			PartKey: "title", Start: 0, End: titleRunes,
			SourceRanges: []content.SourceRange{
				{PartKey: "title", Start: 0, End: titleRunes},
				{PartKey: "body", Start: 0, End: utf8.RuneCountInString(para1)},
			},
			SourceSeparator: "\n\n",
		},
		// Multi-paragraph packed segment within the same part + cross-part appendix with Unicode separator
		{
			PartKey: "body", Start: para2Start, End: para2End,
			SourceRanges: []content.SourceRange{
				{PartKey: "body", Start: para2Start, End: para2End},
				{PartKey: "body", Start: para3Start, End: para3End},
				{PartKey: "appendix", Start: 0, End: p2Runes},
			},
			SourceSeparator: " ⁂ ",
		},
		// Single-range segment
		{
			PartKey: "body", Start: 0, End: utf8.RuneCountInString(para1),
			SourceRanges: []content.SourceRange{{PartKey: "body", Start: 0, End: utf8.RuneCountInString(para1)}},
		},
	}
	v := content.Version{ID: "v-pack", RecordID: "r-pack", Manifest: manifest}
	seg, err := content.PluginSegmentation("org-pack", v, "plugin:perf.fixture@1", json.RawMessage(`{}`), inputs)
	if err != nil {
		t.Fatalf("PluginSegmentation: %v", err)
	}

	// Multi-range segments must slice identically to PluginSegmentation's canonical SourceExcerpts.
	for _, idx := range []int{0, 1} {
		s := seg.Segments[idx]
		got, ok := splitSourceExcerpts(s.Text, s.Derivation.SourceSeparator, s.PartKey, s.Start, s.End, s.Derivation.SourceRanges)
		if !ok {
			t.Fatalf("segment %d: splitSourceExcerpts failed for canonical text %q", idx, s.Text)
		}
		if !reflect.DeepEqual(got, s.SourceExcerpts) {
			t.Fatalf("segment %d: splitSourceExcerpts = %+v, want %+v", idx, got, s.SourceExcerpts)
		}
		if got[0].Text != s.AnchorText() {
			t.Fatalf("segment %d: anchor = %q, want %q", idx, got[0].Text, s.AnchorText())
		}
		if !content.VerifiesPassage(s.Text, content.Hash([]byte(s.Text))) {
			t.Fatalf("segment %d: VerifiesPassage failed on canonical text", idx)
		}
	}

	// Single-range is rejected by splitSourceExcerpts (handled by sourceRanges==1 branch).
	single := seg.Segments[2]
	if _, ok := splitSourceExcerpts(single.Text, "", single.PartKey, single.Start, single.End, single.Derivation.SourceRanges); ok {
		t.Fatal("single-range segment must not pass splitSourceExcerpts")
	}

	// Empty PartKey in a range cleanly rejects so hotHydrate falls back to canonical.
	lead := seg.Segments[0]
	badRanges := slices.Clone(lead.Derivation.SourceRanges)
	badRanges[1].PartKey = ""
	if _, ok := splitSourceExcerpts(lead.Text, lead.Derivation.SourceSeparator, lead.PartKey, lead.Start, lead.End, badRanges); ok {
		t.Fatal("empty PartKey range must be rejected by splitSourceExcerpts")
	}
}

// TestHotHydrateScalePerfCanonicalParity proves byte-for-byte parity between
// hotHydrate (single-range, multi-range [title, body@0], 3-range multi-paragraph
// Unicode, missing compactDisplayPayload with passageText, compacted extensions,
// tampered text fallback, ACL, quarantined, baseline_ready, has_image_parts)
// and hydrateCanonical against real PostgreSQL.
func TestHotHydrateScalePerfCanonicalParity(t *testing.T) {
	if IsolatedAdapterDatabases() || adapterDatabases.config == nil {
		t.Parallel()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	poolCfg := AdapterPoolConfig(t, ctx)
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	org := "hot-hydrate-parity-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	scope := corpus.Scope{
		Organization: org,
		Actions:      []string{"corpora:write", "content:write", "content:read", "search:query"},
		Corpora:      []string{"*"},
	}
	blobs := hotHydrateScalePerfNewBlobStore()
	tracer := &hotHydrateScalePerfTracer{}
	cfg := poolCfg.Copy()
	cfg.ConnConfig.Tracer = tracer
	observed, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(observed.Close)

	corpora := Store{Pool: pool}
	c, _, err := (corpus.Service{Store: corpora}).Create(ctx, scope, corpus.CreateInput{Key: "docs", Name: "Docs"})
	if err != nil {
		t.Fatal(err)
	}
	matStore := MaterializationStore{Pool: pool, Blobs: blobs}
	projStore := ProjectionStore{Pool: observed}
	writeService := content.Service{
		Corpora:         corpora,
		RecordStore:     RecordStore{Pool: pool},
		Versions:        VersionStore{Pool: pool},
		Submissions:     SubmissionStore{Pool: pool},
		Receipts:        ReceiptStore{Pool: pool},
		Materialization: matStore,
		Baseline:        ProjectionStore{Pool: pool},
		Blobs:           blobs,
	}
	readService := content.Service{
		Baseline: projStore,
		Blobs:    blobs,
	}

	baseGen, err := ProjectionStore{Pool: pool}.Generation(ctx, org, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	genID := "perf-gen-" + org
	if _, err := pool.Exec(ctx, `INSERT INTO projection_generations(id,collection,profile_version,space_id,organization,corpus_id,spaces,spaces_projected,ingestion_routing,coverage_routed)
 SELECT $1,collection,profile_version,space_id,$2,$3,spaces,spaces_projected,'{"default":"perf.fixture"}'::jsonb,true FROM projection_generations WHERE id=$4`, genID, org, c.ID, baseGen.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO corpus_projection_routes(organization,corpus_id,generation_id) VALUES($1,$2,$3)`, org, c.ID, genID); err != nil {
		t.Fatal(err)
	}
	baseGen.ID = genID

	inlineExt := content.Extensions{
		content.CommonMetadataNamespace: {SchemaVersion: "1", Data: map[string]any{"language": "en", "source_type": "rss"}},
	}

	// 1. Single-range record with inline metadata and title.
	singleText := "Single range café passage with Unicode runes 日本語."
	singleRecID, singleVerID, _, singleSegs := hotHydrateScalePerfPublishedRecord(
		t, ctx, writeService, matStore, blobs, scope, c.ID, baseGen,
		"single-doc", inlineExt,
		content.Manifest{Kind: "manifest", Parts: []content.Part{
			{Key: "title", Role: "title", Content: content.Text{Kind: "text", Text: "Harbor Notice"}},
			{Key: "body", Role: "body", Content: content.Text{Kind: "text", Text: singleText}},
		}},
		[]content.SegmentInput{
			{PartKey: "body", Start: 0, End: utf8.RuneCountInString(singleText), SourceRanges: []content.SourceRange{{PartKey: "body", Start: 0, End: utf8.RuneCountInString(singleText)}}},
		},
	)

	// 2. Multi-range [title, body@0] packed lead + later body passage.
	leadTitle := "Tidal Chart — Café ⚓"
	leadBody0 := "Morning tides rise by 2.4m across the northern channel."
	leadBody1 := "Afternoon vessels depart once visibility clears above 3km."
	leadBodyFull := leadBody0 + "\n\n" + leadBody1
	leadBody1Start := utf8.RuneCountInString(leadBody0 + "\n\n")
	leadBody1End := utf8.RuneCountInString(leadBodyFull)
	leadRecID, leadVerID, _, leadSegs := hotHydrateScalePerfPublishedRecord(
		t, ctx, writeService, matStore, blobs, scope, c.ID, baseGen,
		"packed-lead-doc", inlineExt,
		content.Manifest{Kind: "manifest", Parts: []content.Part{
			{Key: "title", Role: "title", Content: content.Text{Kind: "text", Text: leadTitle}},
			{Key: "body", Role: "body", Content: content.Text{Kind: "text", Text: leadBodyFull}},
		}},
		[]content.SegmentInput{
			{
				PartKey: "title", Start: 0, End: utf8.RuneCountInString(leadTitle),
				SourceRanges: []content.SourceRange{
					{PartKey: "title", Start: 0, End: utf8.RuneCountInString(leadTitle)},
					{PartKey: "body", Start: 0, End: utf8.RuneCountInString(leadBody0)},
				},
				SourceSeparator: "\n\n",
			},
			{PartKey: "body", Start: leadBody1Start, End: leadBody1End},
		},
	)

	// 3. Multi-paragraph 3-range Unicode packed segment.
	mp1 := "Ωmega opening paragraph ü"
	mp2 := "第二段 middle packed text 🌌"
	mp3 := "Final closing excerpt ✓"
	_, mpVerID, _, mpSegs := hotHydrateScalePerfPublishedRecord(
		t, ctx, writeService, matStore, blobs, scope, c.ID, baseGen,
		"multipara-doc", inlineExt,
		content.Manifest{Kind: "manifest", Parts: []content.Part{
			{Key: "title", Role: "title", Content: content.Text{Kind: "text", Text: "Multi-Paragraph Study"}},
			{Key: "p1", Role: "body", Content: content.Text{Kind: "text", Text: mp1}},
			{Key: "p2", Role: "body", Content: content.Text{Kind: "text", Text: mp2}},
			{Key: "p3", Role: "body", Content: content.Text{Kind: "text", Text: mp3}},
		}},
		[]content.SegmentInput{
			{
				PartKey: "p1", Start: 0, End: utf8.RuneCountInString(mp1),
				SourceRanges: []content.SourceRange{
					{PartKey: "p1", Start: 0, End: utf8.RuneCountInString(mp1)},
					{PartKey: "p2", Start: 0, End: utf8.RuneCountInString(mp2)},
					{PartKey: "p3", Start: 0, End: utf8.RuneCountInString(mp3)},
				},
				SourceSeparator: " ⁂ ",
			},
		},
	)

	// Attach an image part to the single-range record and invalidate has_image_parts
	// to verify has_image_parts / Media parity.
	if _, err := pool.Exec(ctx, `INSERT INTO version_blob_parts(organization,version_id,part_key,blob_id,role,media_type,byte_length,sha256,width,height)
 VALUES($1,$2,'cover','cover-blob','image','image/png',1,$3,320,240)`, org, singleVerID, content.Hash([]byte{1})); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE record_versions SET has_image_parts=true, materialized_at=materialized_at + interval '1 microsecond'
 WHERE (organization,id)=($1,$2)`, org, singleVerID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE records SET record_acl=ARRAY['reader'] WHERE organization=$1`, org); err != nil {
		t.Fatal(err)
	}

	readerCtx := visibility.WithPrincipals(ctx, []string{"reader"})
	canonicalCandidates := []content.Candidate{
		{SegmentID: singleSegs[0].ID, VersionID: singleVerID, GenerationID: genID, IncludeLead: true},
		{SegmentID: leadSegs[0].ID, VersionID: leadVerID, GenerationID: genID, IncludeLead: true},
		{SegmentID: mpSegs[0].ID, VersionID: mpVerID, GenerationID: genID, IncludeLead: true},
		{SegmentID: leadSegs[1].ID, VersionID: leadVerID, GenerationID: genID, IncludeLead: true},
	}
	canonicalWant, err := readService.Hydrate(readerCtx, scope, canonicalCandidates)
	if err != nil || len(canonicalWant) != len(canonicalCandidates) {
		t.Fatalf("canonical baseline hydrate = %d/%d, err=%v", len(canonicalWant), len(canonicalCandidates), err)
	}

	// A. Pre-backfill rows: passageText present (c.Text != ""), compactDisplayPayload ABSENT (DisplayPayload == nil).
	// Lead segments (indices 0, 1, 2) must hydrate in 1 PG query and 0 blob GETs with 100% parity.
	t.Run("passageText without compactDisplayPayload for single and multi-range leads", func(t *testing.T) {
		cs := []content.Candidate{
			{SegmentID: singleSegs[0].ID, VersionID: singleVerID, GenerationID: genID, Text: singleSegs[0].Text, IncludeLead: true},
			{SegmentID: leadSegs[0].ID, VersionID: leadVerID, GenerationID: genID, Text: leadSegs[0].Text, IncludeLead: true},
			{SegmentID: mpSegs[0].ID, VersionID: mpVerID, GenerationID: genID, Text: mpSegs[0].Text, IncludeLead: true},
		}
		want := map[int]content.Hydrated{0: canonicalWant[0], 1: canonicalWant[1], 2: canonicalWant[2]}
		tracer.reset()
		blobs.gets.Store(0)
		got, err := readService.Hydrate(readerCtx, scope, cs)
		if err != nil {
			t.Fatalf("hot hydrate without DisplayPayload: %v", err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("parity mismatch:\ngot:  %+v\nwant: %+v", got, want)
		}
		if tracer.queries.Load() != 1 || blobs.gets.Load() != 0 {
			t.Fatalf("used %d PG queries and %d blob GETs, want 1 and 0", tracer.queries.Load(), blobs.gets.Load())
		}
	})

	// B. Positive-ordinal passage without DisplayPayload and with IncludeLead=true:
	// passage stays verified, only canonical lead is hydrated, exact parity on LeadText.
	t.Run("passageText without compactDisplayPayload and IncludeLead", func(t *testing.T) {
		cs := []content.Candidate{
			{SegmentID: leadSegs[1].ID, VersionID: leadVerID, GenerationID: genID, Text: leadSegs[1].Text, IncludeLead: true},
		}
		want := map[int]content.Hydrated{0: canonicalWant[3]}
		got, err := readService.Hydrate(readerCtx, scope, cs)
		if err != nil {
			t.Fatalf("hot hydrate with IncludeLead: %v", err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("IncludeLead parity mismatch:\ngot:  %+v\nwant: %+v", got, want)
		}
	})

	// B2. The deep path: a verified passage whose display copy has no lead
	// reads its lead's projected copy instead of the canonical Blob. Only a
	// copy with the fenced lead digest is used; any other copy, a missing
	// one or a failed read leaves the canonical read, with exact parity. The
	// copies are read after the lookup's fence, so a narrow recheck still
	// precedes serving them (ADR 0014): 2 statements, no Blob read and no
	// canonical statement.
	t.Run("projected lead copy replaces the canonical lead read", func(t *testing.T) {
		cs := []content.Candidate{
			{SegmentID: leadSegs[1].ID, VersionID: leadVerID, GenerationID: genID, Text: leadSegs[1].Text, IncludeLead: true},
		}
		want := map[int]content.Hydrated{0: canonicalWant[3]}
		if want[0].Lead == nil || want[0].Lead.SegmentID != leadSegs[0].ID || want[0].Lead.Text != leadSegs[0].Text {
			t.Fatalf("canonical lead = %+v, want the packed lead segment", want[0].Lead)
		}
		wantRequest := []content.LeadPassage{{CorpusID: c.ID, GenerationID: genID, VersionID: leadVerID, SegmentID: leadSegs[0].ID}}
		for _, tc := range []struct {
			name      string
			texts     map[int]string
			err       error
			canonical bool
		}{
			{name: "matching copy", texts: map[int]string{0: leadSegs[0].Text}},
			{name: "tampered copy", texts: map[int]string{0: leadSegs[0].Text + " forged"}, canonical: true},
			{name: "truncated copy", texts: map[int]string{0: string([]rune(leadSegs[0].Text)[:utf8.RuneCountInString(leadSegs[0].Text)-1])}, canonical: true},
			{name: "missing copy", texts: map[int]string{}, canonical: true},
			{name: "failed read", texts: map[int]string{0: leadSegs[0].Text}, err: errors.New("projection unavailable"), canonical: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var calls atomic.Int32
				leadCtx := content.WithLeadPassages(readerCtx, func(_ context.Context, requests []content.LeadPassage) (map[int]string, error) {
					calls.Add(1)
					if !reflect.DeepEqual(requests, wantRequest) {
						t.Errorf("lead requests = %+v, want %+v", requests, wantRequest)
					}
					return tc.texts, tc.err
				})
				tracer.reset()
				blobs.gets.Store(0)
				got, err := readService.Hydrate(leadCtx, scope, cs)
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("lead parity mismatch:\ngot:  %+v\nwant: %+v", got, want)
				}
				if calls.Load() != 1 {
					t.Fatalf("lead reader called %d times, want 1", calls.Load())
				}
				queries, gets := tracer.queries.Load(), blobs.gets.Load()
				if !tc.canonical && (queries != 2 || gets != 0) {
					t.Fatalf("used %d PG queries and %d blob GETs, want the lookup and its recheck, and 0", queries, gets)
				}
				if tc.canonical && (queries < 2 || gets == 0) {
					t.Fatalf("used %d PG queries and %d blob GETs, want the canonical lead read", queries, gets)
				}
			})
		}
		// Access lost while the copies are read is observed before serving.
		for _, revoke := range []struct{ name, apply, restore string }{
			{"withdrawn while reading", `UPDATE records SET withdrawn=true WHERE (organization,id)=($1,$2)`,
				`UPDATE records SET withdrawn=false WHERE (organization,id)=($1,$2)`},
			{"ACL revoked while reading", `UPDATE records SET record_acl=ARRAY['other'] WHERE (organization,id)=($1,$2)`,
				`UPDATE records SET record_acl=ARRAY['reader'] WHERE (organization,id)=($1,$2)`},
		} {
			t.Run(revoke.name, func(t *testing.T) {
				defer func() {
					if _, err := pool.Exec(ctx, revoke.restore, org, leadRecID); err != nil {
						t.Fatal(err)
					}
				}()
				leadCtx := content.WithLeadPassages(readerCtx, func(context.Context, []content.LeadPassage) (map[int]string, error) {
					if _, err := pool.Exec(ctx, revoke.apply, org, leadRecID); err != nil {
						return nil, err
					}
					return map[int]string{0: leadSegs[0].Text}, nil
				})
				blobs.gets.Store(0)
				got, err := readService.Hydrate(leadCtx, scope, cs)
				if err != nil || len(got) != 0 {
					t.Fatalf("hydrated %+v, err=%v; want the revoked candidate dropped", got, err)
				}
				if blobs.gets.Load() != 0 {
					t.Fatalf("revoked candidate read %d blobs, want 0", blobs.gets.Load())
				}
			})
		}

		// The opening passage is its own lead: nothing to read.
		t.Run("opening passage", func(t *testing.T) {
			leadCtx := content.WithLeadPassages(readerCtx, func(context.Context, []content.LeadPassage) (map[int]string, error) {
				t.Error("lead reader called for the opening passage")
				return nil, nil
			})
			tracer.reset()
			blobs.gets.Store(0)
			got, err := readService.Hydrate(leadCtx, scope, []content.Candidate{
				{SegmentID: leadSegs[0].ID, VersionID: leadVerID, GenerationID: genID, Text: leadSegs[0].Text, IncludeLead: true},
			})
			if err != nil || !reflect.DeepEqual(got, map[int]content.Hydrated{0: canonicalWant[1]}) {
				t.Fatalf("opening passage = %+v, %v; want %+v", got, err, canonicalWant[1])
			}
			if tracer.queries.Load() != 1 || blobs.gets.Load() != 0 {
				t.Fatalf("used %d PG queries and %d blob GETs, want 1 and 0", tracer.queries.Load(), blobs.gets.Load())
			}
		})
	})

	// C. Tampered c.Text without DisplayPayload must fail SHA-256 and fall back cleanly to canonical.
	t.Run("tampered passageText without compactDisplayPayload falls back", func(t *testing.T) {
		cs := []content.Candidate{
			{SegmentID: leadSegs[0].ID, VersionID: leadVerID, GenerationID: genID, Text: leadSegs[0].Text + " forged", IncludeLead: true},
		}
		want := map[int]content.Hydrated{0: canonicalWant[1]}
		blobs.gets.Store(0)
		got, err := readService.Hydrate(readerCtx, scope, cs)
		if err != nil {
			t.Fatalf("tampered fallback: %v", err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("tampered fallback mismatch:\ngot:  %+v\nwant: %+v", got, want)
		}
		if blobs.gets.Load() == 0 {
			t.Fatal("tampered passageText must trigger canonical blob read")
		}
	})

	// D. Compacted extensions_blob_id with DisplayPayload == nil && c.Text != "":
	// reads extensions blob for CommonMetadata, never reads passage blob, exact parity.
	t.Run("compacted extensions_blob_id without compactDisplayPayload", func(t *testing.T) {
		extBlob, err := blobs.Put(ctx, org, []byte(`{"quivr.metadata":{"data":{"language":"fr","source_type":"rss"}}}`))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO content_blobs(organization,blob_id,object_key,sha256,byte_length)
 VALUES($1,'ext-compacted',$2,$3,$4)`, org, extBlob.Key, extBlob.SHA256, extBlob.Size); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE record_versions SET extensions='{}', extensions_blob_id='ext-compacted'
 WHERE (organization,id)=($1,$2)`, org, mpVerID); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_, _ = pool.Exec(ctx, `UPDATE record_versions SET extensions='{"quivr.metadata":{"schema_version":"1","data":{"language":"en","source_type":"rss"}}}', extensions_blob_id=NULL
 WHERE (organization,id)=($1,$2)`, org, mpVerID)
		}()

		canonicalCompacted, err := readService.Hydrate(readerCtx, scope, []content.Candidate{
			{SegmentID: mpSegs[0].ID, VersionID: mpVerID, GenerationID: genID},
		})
		if err != nil || len(canonicalCompacted) != 1 {
			t.Fatalf("canonical compacted hydrate: %+v, err=%v", canonicalCompacted, err)
		}
		blobs.gets.Store(0)
		hotCompacted, err := readService.Hydrate(readerCtx, scope, []content.Candidate{
			{SegmentID: mpSegs[0].ID, VersionID: mpVerID, GenerationID: genID, Text: mpSegs[0].Text},
		})
		if err != nil {
			t.Fatalf("hot compacted hydrate: %v", err)
		}
		if !reflect.DeepEqual(hotCompacted, canonicalCompacted) {
			t.Fatalf("compacted metadata parity mismatch:\ngot:  %+v\nwant: %+v", hotCompacted, canonicalCompacted)
		}
		// Only the extensions blob is fetched (1 GET), not the 3-part manifest/passage blobs.
		if blobs.gets.Load() != 1 {
			t.Fatalf("compacted hot hydrate did %d blob GETs, want 1 (extensions blob only)", blobs.gets.Load())
		}
	})

	// D2. A compacted Version that kept an inline stub, or the marker for
	// having no common metadata, hydrates without the object: one lookup, no
	// blob read and no recheck, with the same hit as the canonical read of the
	// full object. A stub-less one (D) still reads the object.
	for i, tc := range []struct{ name, inline, object, metadata string }{
		{"inline stub", `{"quivr.metadata":{"schema_version":"1","data":{"language":"fr","source_type":"rss"}}}`,
			`{"quivr.metadata":{"schema_version":"1","data":{"language":"fr","source_type":"rss"}},"example.editorial":{"data":{"headline":"Harbor"}}}`,
			`{"language":"fr","source_type":"rss"}`},
		{"absence marker", `{"quivr.metadata":null}`, `{"example.editorial":{"data":{"headline":"Harbor"}}}`, ""},
	} {
		t.Run("compacted extensions_blob_id with an "+tc.name, func(t *testing.T) {
			blobID := "ext-stub-" + strconv.Itoa(i)
			extBlob, err := blobs.Put(ctx, org, []byte(tc.object))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `INSERT INTO content_blobs(organization,blob_id,object_key,sha256,byte_length)
 VALUES($1,$2,$3,$4,$5)`, org, blobID, extBlob.Key, extBlob.SHA256, extBlob.Size); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `UPDATE record_versions SET extensions=$3::jsonb, extensions_blob_id=$4
 WHERE (organization,id)=($1,$2)`, org, mpVerID, tc.inline, blobID); err != nil {
				t.Fatal(err)
			}
			defer func() {
				_, _ = pool.Exec(ctx, `UPDATE record_versions SET extensions='{"quivr.metadata":{"schema_version":"1","data":{"language":"en","source_type":"rss"}}}', extensions_blob_id=NULL
 WHERE (organization,id)=($1,$2)`, org, mpVerID)
			}()
			canonicalStub, err := readService.Hydrate(readerCtx, scope, []content.Candidate{
				{SegmentID: mpSegs[0].ID, VersionID: mpVerID, GenerationID: genID},
			})
			if err != nil || len(canonicalStub) != 1 {
				t.Fatalf("canonical hydrate: %+v, err=%v", canonicalStub, err)
			}
			for _, display := range []*content.DisplayPayload{nil, {Compact: true, VersionID: mpVerID}} {
				tracer.reset()
				blobs.gets.Store(0)
				hot, err := readService.Hydrate(readerCtx, scope, []content.Candidate{
					{SegmentID: mpSegs[0].ID, VersionID: mpVerID, GenerationID: genID, Text: mpSegs[0].Text, DisplayPayload: display},
				})
				if err != nil {
					t.Fatalf("hot hydrate: %v", err)
				}
				if !reflect.DeepEqual(hot, canonicalStub) || string(hot[0].CommonMetadata) != tc.metadata {
					t.Fatalf("metadata parity mismatch (display %+v):\ngot:  %+v\nwant: %+v", display, hot, canonicalStub)
				}
				if tracer.lookups.Load() != 1 || tracer.rechecks.Load() != 0 || blobs.gets.Load() != 0 {
					t.Fatalf("hydration (display %+v) did %d lookups, %d rechecks and %d blob GETs, want 1, 0 and 0",
						display, tracer.lookups.Load(), tracer.rechecks.Load(), blobs.gets.Load())
				}
			}
		})
	}

	// E. Serving fences: ACL, quarantined, baseline_ready enforced identically without DisplayPayload.
	t.Run("fences without compactDisplayPayload", func(t *testing.T) {
		cs := []content.Candidate{
			{SegmentID: singleSegs[0].ID, VersionID: singleVerID, GenerationID: genID, Text: singleSegs[0].Text},
		}
		// Wrong principal denied.
		denied, err := readService.Hydrate(visibility.WithPrincipals(ctx, []string{"other"}), scope, cs)
		if err != nil || len(denied) != 0 {
			t.Fatalf("ACL denied = %+v, err=%v; want empty", denied, err)
		}
		// Quarantined Version denied.
		if _, err := pool.Exec(ctx, `UPDATE record_versions SET quarantined=true WHERE (organization,id)=($1,$2)`, org, singleVerID); err != nil {
			t.Fatal(err)
		}
		if got, err := readService.Hydrate(readerCtx, scope, cs); err != nil || len(got) != 0 {
			t.Fatalf("quarantined version = %+v, err=%v; want empty", got, err)
		}
		if _, err := pool.Exec(ctx, `UPDATE record_versions SET quarantined=false WHERE (organization,id)=($1,$2)`, org, singleVerID); err != nil {
			t.Fatal(err)
		}
		// Unready baseline denied.
		if _, err := pool.Exec(ctx, `UPDATE record_versions SET baseline_ready=false WHERE (organization,id)=($1,$2)`, org, singleVerID); err != nil {
			t.Fatal(err)
		}
		if got, err := readService.Hydrate(readerCtx, scope, cs); err != nil || len(got) != 0 {
			t.Fatalf("baseline_ready=false = %+v, err=%v; want empty", got, err)
		}
		if _, err := pool.Exec(ctx, `UPDATE record_versions SET baseline_ready=true WHERE (organization,id)=($1,$2)`, org, singleVerID); err != nil {
			t.Fatal(err)
		}
		// Withdrawn record denied.
		if _, err := pool.Exec(ctx, `UPDATE records SET withdrawn=true WHERE (organization,id)=($1,$2)`, org, singleRecID); err != nil {
			t.Fatal(err)
		}
		if got, err := readService.Hydrate(readerCtx, scope, cs); err != nil || len(got) != 0 {
			t.Fatalf("withdrawn record = %+v, err=%v; want empty", got, err)
		}
		if _, err := pool.Exec(ctx, `UPDATE records SET withdrawn=false WHERE (organization,id)=($1,$2)`, org, singleRecID); err != nil {
			t.Fatal(err)
		}
		// Restored record serves hot again with exact parity.
		got, err := readService.Hydrate(readerCtx, scope, cs)
		if err != nil || !reflect.DeepEqual(got, map[int]content.Hydrated{0: canonicalWant[0]}) {
			t.Fatalf("restored record = %+v, err=%v", got, err)
		}
	})
}
