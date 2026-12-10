package content

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

type batchPrefetchBaseline struct {
	BaselineRepository
	mu          sync.Mutex
	segs        map[string]StoredSegmentation
	pages       map[string]bool
	singleReads int
	batchReads  int
	pageBatches int
}

func (b *batchPrefetchBaseline) StoredSegmentation(_ context.Context, _, versionID, _ string) (StoredSegmentation, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.singleReads++
	seg, ok := b.segs[versionID]
	if !ok {
		return StoredSegmentation{}, corpus.ErrNotFound
	}
	return seg, nil
}

func (b *batchPrefetchBaseline) StoredSegmentations(_ context.Context, _ string, versionIDs []string, _ string) (map[string]StoredSegmentation, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.batchReads++
	out := map[string]StoredSegmentation{}
	for _, id := range versionIDs {
		if seg, ok := b.segs[id]; ok {
			out[id] = seg
		}
	}
	return out, nil
}

func (b *batchPrefetchBaseline) HasIngestionPages(_ context.Context, _ string, versionIDs []string, _ string) (map[string]bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pageBatches++
	out := map[string]bool{}
	for _, id := range versionIDs {
		if b.pages[id] {
			out[id] = true
		}
	}
	return out, nil
}

type batchPrefetchEmbeddings struct {
	EmbeddingRepository
	mu          sync.Mutex
	groups      map[string]StoredEmbeddingGroup
	singleReads int
	batchReads  int
}

func (e *batchPrefetchEmbeddings) EmbeddingGroup(_ context.Context, _, segID, _ string) (EmbeddingFile, []Embedding, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.singleReads++
	g, ok := e.groups[segID]
	if !ok {
		return EmbeddingFile{}, nil, corpus.ErrNotFound
	}
	return g.File, g.Artifacts, nil
}

func (e *batchPrefetchEmbeddings) EmbeddingGroups(_ context.Context, _ string, segIDs []string, _ string) (map[string]StoredEmbeddingGroup, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.batchReads++
	out := map[string]StoredEmbeddingGroup{}
	for _, id := range segIDs {
		if g, ok := e.groups[id]; ok {
			out[id] = g
		}
	}
	return out, nil
}

func TestDerivationPrefetchEliminatesPerVersionStoreReads(t *testing.T) {
	ctx := context.Background()
	org, corpusID, recipe := "org", "corpus", "plugin:text.embed@1.2.0"
	space := VectorSpace{ID: "space@1", Manifest: json.RawMessage(`{"space":"s"}`), Dimensions: 4}
	blobs := &countingBlobs{}

	makeVersion := func(id, text string) Version {
		return Version{
			ID:       id,
			RecordID: "rec-" + id,
			Manifest: Manifest{Parts: []Part{{Key: "body", Role: "body", Content: Text{Kind: "text", Text: text}}}},
		}
	}
	v1 := makeVersion("v1", "alpha beta gamma")
	v2 := makeVersion("v2", "delta epsilon zeta")
	vUnprefetched := makeVersion("v3", "eta theta iota")

	buildStored := func(v Version, vec []float32) (Segmentation, StoredSegmentation, StoredEmbeddingGroup, []Embedding) {
		seg, err := PluginSegmentation(org, v, recipe, nil, []SegmentInput{{PartKey: "body", Start: 0, End: len(v.Manifest.Parts[0].Content.Text)}})
		if err != nil {
			t.Fatal(err)
		}
		stored := StoredSegmentation{
			ID: seg.ID, Digest: SegmentationDigest(seg), Provenance: seg.Provenance,
			Segments: []StoredSegment{{ID: seg.Segments[0].ID, PartKey: seg.Segments[0].PartKey, Start: seg.Segments[0].Start, End: seg.Segments[0].End, Derivation: seg.Segments[0].Derivation}},
		}
		embRepo := &memoryEmbeddingFiles{}
		svc := Service{Embeddings: embRepo, Blobs: blobs}
		input := EmbeddingInput(org, corpusID, v, seg, seg.Segments[0], space, "producer")
		saved, err := svc.SaveEmbeddingGroup(ctx, seg, space, []EmbeddingData{{Artifact: input, Vector: vec}})
		if err != nil {
			t.Fatal(err)
		}
		f, arts, err := embRepo.EmbeddingGroup(ctx, org, seg.ID, space.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(saved) != 1 {
			t.Fatalf("saved=%d", len(saved))
		}
		return seg, stored, StoredEmbeddingGroup{File: f, Artifacts: arts}, []Embedding{input}
	}

	seg1, stored1, group1, inputs1 := buildStored(v1, []float32{1, 2, 3, 4})
	_, stored3, group3, inputs3 := buildStored(vUnprefetched, []float32{5, 6, 7, 8})

	base := &batchPrefetchBaseline{
		segs:  map[string]StoredSegmentation{"v1": stored1, "v3": stored3},
		pages: map[string]bool{"v3": true},
	}
	embs := &batchPrefetchEmbeddings{
		groups: map[string]StoredEmbeddingGroup{seg1.ID: group1, stored3.ID: group3},
	}
	svc := Service{Baseline: base, Embeddings: embs, Blobs: blobs}

	prefetch := svc.PrefetchDerivation(ctx, org, []DerivationPrefetchBatch{{
		Recipe:     recipe,
		VersionIDs: []string{"v1", "v2"},
		Spaces:     []string{space.ID},
		Paged:      true,
	}})
	if prefetch == nil {
		t.Fatal("expected non-nil prefetch")
	}
	pctx := WithDerivationPrefetch(ctx, prefetch)

	// Prefetched hit: 0 single-item DB reads.
	gotSeg, err := svc.PluginSegmentationOf(pctx, org, v1, recipe)
	if err != nil || gotSeg.ID != seg1.ID {
		t.Fatalf("prefetched seg: %+v err=%v", gotSeg, err)
	}
	gotData, ok, err := svc.LoadEmbeddingGroup(pctx, inputs1)
	if err != nil || !ok || len(gotData) != 1 || gotData[0].Vector[0] != 1 {
		t.Fatalf("prefetched embedding group: data=%+v ok=%v err=%v", gotData, ok, err)
	}
	if !PrefetchedNoIngestionPages(pctx, org, "v1", recipe) {
		t.Fatal("expected v1 to be confirmed free of page 0")
	}

	// Prefetched confirmed miss: returns ErrNotFound without hitting single-item store.
	if _, err := svc.PluginSegmentationOf(pctx, org, v2, recipe); !errors.Is(err, corpus.ErrNotFound) {
		t.Fatalf("prefetched missing seg: got %v, want ErrNotFound", err)
	}
	if base.singleReads != 0 || embs.singleReads != 0 {
		t.Fatalf("prefetched lookups issued single reads: seg=%d emb=%d, want 0", base.singleReads, embs.singleReads)
	}
	if base.batchReads != 1 || embs.batchReads != 1 || base.pageBatches != 1 {
		t.Fatalf("batch reads seg=%d emb=%d page=%d, want 1 each", base.batchReads, embs.batchReads, base.pageBatches)
	}

	// Unprefetched Version falls back to single-item store cleanly.
	if _, err := svc.PluginSegmentationOf(pctx, org, vUnprefetched, recipe); err != nil {
		t.Fatalf("fallback seg: %v", err)
	}
	if data, ok, err := svc.LoadEmbeddingGroup(pctx, inputs3); err != nil || !ok || len(data) != 1 {
		t.Fatalf("fallback emb: data=%+v ok=%v err=%v", data, ok, err)
	}
	if PrefetchedNoIngestionPages(pctx, org, "v3", recipe) {
		t.Fatal("unprefetched v3 must not claim no ingestion pages")
	}
	if base.singleReads != 1 || embs.singleReads != 1 {
		t.Fatalf("fallback single reads seg=%d emb=%d, want 1 each", base.singleReads, embs.singleReads)
	}

	// Multi-file LoadEmbeddingData reads and verifies distinct files concurrently.
	multi := []Embedding{group1.Artifacts[0], group3.Artifacts[0]}
	loaded, err := svc.LoadEmbeddingData(ctx, multi)
	if err != nil || len(loaded) != 2 || loaded[0].Vector[0] != 1 || loaded[1].Vector[0] != 5 {
		t.Fatalf("multi-file LoadEmbeddingData: %+v err=%v", loaded, err)
	}
}

type failingPageBatchBaseline struct{ *batchPrefetchBaseline }

func (failingPageBatchBaseline) HasIngestionPages(context.Context, string, []string, string) (map[string]bool, error) {
	return nil, errors.New("page batch unavailable")
}

// A paged batch reads page-0 flags for fresh Versions in the same statement as
// stored ones. Each fresh hint is consumed at most once, even concurrently,
// and never changes the stored-Version page semantics.
func TestDerivationPrefetchFreshPageZeroHints(t *testing.T) {
	ctx := context.Background()
	org, recipe := "org", "plugin:text.embed@1.2.0"
	stored := StoredSegmentation{ID: "seg-stored"}

	t.Run("hints", func(t *testing.T) {
		base := &batchPrefetchBaseline{
			segs:  map[string]StoredSegmentation{"stored": stored},
			pages: map[string]bool{"fresh-paged": true},
		}
		svc := Service{Baseline: base}
		p := svc.PrefetchDerivation(ctx, org, []DerivationPrefetchBatch{{
			Recipe: recipe, VersionIDs: []string{"stored", "fresh", "fresh-paged"}, Paged: true,
		}})
		if p == nil || base.pageBatches != 1 {
			t.Fatalf("prefetch=%v page batches=%d; want one", p, base.pageBatches)
		}
		pctx := WithDerivationPrefetch(ctx, p)
		if !PrefetchedNoIngestionPages(pctx, org, "stored", recipe) {
			t.Fatal("stored Version lost its page-0 flag")
		}
		if PrefetchedNoIngestionPages(pctx, org, "fresh", recipe) {
			t.Fatal("fresh Version must not claim stored-page semantics")
		}
		for _, tc := range []struct {
			ctx      context.Context
			org, id  string
			recipe   string
			consumed bool
		}{
			{ctx: ctx, org: org, id: "fresh", recipe: recipe},
			{ctx: pctx, org: org, id: "stored", recipe: recipe},
			{ctx: pctx, org: org, id: "fresh-paged", recipe: recipe},
			{ctx: pctx, org: "other", id: "fresh", recipe: recipe},
			{ctx: pctx, org: org, id: "fresh", recipe: "other"},
			{ctx: pctx, org: org, id: "unknown", recipe: recipe},
			{ctx: pctx, org: org, id: "fresh", recipe: recipe, consumed: true},
			{ctx: pctx, org: org, id: "fresh", recipe: recipe},
		} {
			if got := ConsumePrefetchedNoFreshIngestionPage(tc.ctx, tc.org, tc.id, tc.recipe); got != tc.consumed {
				t.Fatalf("consume(%s,%s,%s)=%v; want %v", tc.org, tc.id, tc.recipe, got, tc.consumed)
			}
		}
	})

	t.Run("all fresh", func(t *testing.T) {
		base := &batchPrefetchBaseline{segs: map[string]StoredSegmentation{}}
		p := Service{Baseline: base}.PrefetchDerivation(ctx, org, []DerivationPrefetchBatch{{
			Recipe: recipe, VersionIDs: []string{"a", "b"}, Paged: true,
		}})
		if p == nil || base.pageBatches != 1 {
			t.Fatalf("prefetch=%v page batches=%d; want one", p, base.pageBatches)
		}
		pctx := WithDerivationPrefetch(ctx, p)
		if !ConsumePrefetchedNoFreshIngestionPage(pctx, org, "a", recipe) || !ConsumePrefetchedNoFreshIngestionPage(pctx, org, "b", recipe) {
			t.Fatal("fresh Versions without page 0 got no hint")
		}
	})

	t.Run("unpaged and failed batches give no hint", func(t *testing.T) {
		base := &batchPrefetchBaseline{segs: map[string]StoredSegmentation{"stored": stored}}
		for _, tc := range []struct {
			svc   Service
			paged bool
		}{{svc: Service{Baseline: base}}, {svc: Service{Baseline: failingPageBatchBaseline{base}}, paged: true}} {
			svc, paged := tc.svc, tc.paged
			p := svc.PrefetchDerivation(ctx, org, []DerivationPrefetchBatch{{
				Recipe: recipe, VersionIDs: []string{"stored", "fresh"}, Paged: paged,
			}})
			pctx := WithDerivationPrefetch(ctx, p)
			if ConsumePrefetchedNoFreshIngestionPage(pctx, org, "fresh", recipe) || PrefetchedNoIngestionPages(pctx, org, "stored", recipe) {
				t.Fatalf("paged=%v: page hints without a page read", paged)
			}
		}
		if base.pageBatches != 0 {
			t.Fatalf("unpaged batch read pages %d times", base.pageBatches)
		}
	})

	t.Run("concurrent consumption", func(t *testing.T) {
		base := &batchPrefetchBaseline{segs: map[string]StoredSegmentation{}}
		pctx := WithDerivationPrefetch(ctx, Service{Baseline: base}.PrefetchDerivation(ctx, org, []DerivationPrefetchBatch{{
			Recipe: recipe, VersionIDs: []string{"fresh"}, Paged: true,
		}}))
		var wins sync.WaitGroup
		var mu sync.Mutex
		consumed := 0
		for range 32 {
			wins.Go(func() {
				if ConsumePrefetchedNoFreshIngestionPage(pctx, org, "fresh", recipe) {
					mu.Lock()
					consumed++
					mu.Unlock()
				}
			})
		}
		wins.Wait()
		if consumed != 1 {
			t.Fatalf("hint consumed %d times; want 1", consumed)
		}
	})
}
