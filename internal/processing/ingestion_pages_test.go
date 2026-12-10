package processing_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/processing"
)

// The external owner supplies known four-passage output. This test owns the
// engine's selection and persistence; text.embed owns actual paragraph packing.
type boundedItemOwner struct {
	wholeError            error
	failPage              bool
	wholeCalls, pageCalls int
}

func (*boundedItemOwner) Descriptor() processing.IngestionDescriptor {
	return processing.IngestionDescriptor{Recipe: "plugin:example.paged@1", Producer: "plugin:example.paged@1", Paged: true,
		Spaces: []string{"example.paged.text@1"}, VectorSpaces: map[string]content.VectorSpace{
			"example.paged.text@1": {ID: "example.paged.text@1", Dimensions: 2, Manifest: json.RawMessage(`{"space":"example.paged.text"}`)},
		}}
}

func (p *boundedItemOwner) SegmentAndEmbed(_ context.Context, _, _ string, v content.Version, spaces []string) ([]processing.PluginSegment, error) {
	p.wholeCalls++
	if p.wholeError != nil {
		return nil, p.wholeError
	}
	var bodyParts []content.Part
	for _, part := range v.Manifest.Parts {
		if part.Role == "body" {
			bodyParts = append(bodyParts, part)
		}
	}
	var out []processing.PluginSegment
	for first := 0; first < len(bodyParts); first += 5 {
		var ranges []content.SourceRange
		for _, part := range bodyParts[first:min(first+5, len(bodyParts))] {
			ranges = append(ranges, content.SourceRange{PartKey: part.Key, End: len([]rune(part.Content.Text))})
		}
		out = append(out, processing.PluginSegment{SegmentInput: content.SegmentInput{PartKey: ranges[0].PartKey, End: ranges[0].End, SourceRanges: ranges, SourceSeparator: "\n\n"}, Vectors: map[string][]float32{spaces[0]: {1, 0}}})
	}
	return out, nil
}

func (p *boundedItemOwner) SegmentAndEmbedPage(_ context.Context, _, _ string, v content.Version, spaces []string, cursor json.RawMessage) (processing.PluginPage, error) {
	p.pageCalls++
	part := 0
	if len(cursor) > 0 {
		if err := json.Unmarshal(cursor, &part); err != nil {
			return processing.PluginPage{}, err
		}
	}
	if p.failPage && part == 1 {
		return processing.PluginPage{}, errors.New("page interrupted")
	}
	source := v.Manifest.Parts[part]
	page := processing.PluginPage{Segments: []processing.PluginSegment{{SegmentInput: content.SegmentInput{PartKey: source.Key, End: len([]rune(source.Content.Text))}, Vectors: map[string][]float32{spaces[0]: {1, 0}}}}}
	if part+1 < len(v.Manifest.Parts) {
		page.Next, _ = json.Marshal(part + 1)
	}
	return page, nil
}

type itemDerivationStore struct {
	content.BaselineRepository
	seg           content.Segmentation
	hasSeg        bool
	pages         map[int]content.IngestionPage
	savePageCalls int
	deleteCalls   int
}

func (s *itemDerivationStore) SaveSegmentation(_ context.Context, _ string, seg content.Segmentation) error {
	s.seg = seg
	s.hasSeg = true
	return nil
}
func (s *itemDerivationStore) StoredSegmentation(_ context.Context, _, _, _ string) (content.StoredSegmentation, error) {
	if !s.hasSeg {
		return content.StoredSegmentation{}, corpus.ErrNotFound
	}
	out := content.StoredSegmentation{ID: s.seg.ID, Digest: content.SegmentationDigest(s.seg), Provenance: s.seg.Provenance}
	for _, p := range s.seg.Segments {
		out.Segments = append(out.Segments, content.StoredSegment{
			ID: p.ID, PartKey: p.PartKey, Start: p.Start, End: p.End, Derivation: p.Derivation,
		})
	}
	return out, nil
}
func (s *itemDerivationStore) IngestionPage(_ context.Context, _, _, _, _ string, n int) (content.IngestionPage, bool, error) {
	p, ok := s.pages[n]
	return p, ok, nil
}
func (s *itemDerivationStore) SaveIngestionPage(_ context.Context, _, _, _, _ string, n int, p content.IngestionPage) (content.IngestionPage, error) {
	s.savePageCalls++
	s.pages[n] = p
	return p, nil
}

func (s *itemDerivationStore) DeleteIngestionPages(context.Context, string, string, string, string) error {
	s.deleteCalls++
	clear(s.pages)
	return nil
}

func TestDerivePacksBoundedItemsAndPagesSizeRefusals(t *testing.T) {
	v := content.Version{ID: "item", RecordID: "record", Manifest: content.Manifest{Parts: []content.Part{
		{Key: "slug", Role: "context", Content: content.Text{Kind: "text", Text: "update"}},
		{Key: "headline", Role: "title", Content: content.Text{Kind: "text", Text: "Library opens"}},
	}}}
	for n := range 20 {
		v.Manifest.Parts = append(v.Manifest.Parts, content.Part{Key: fmt.Sprintf("paragraph-%02d", n), Role: "body", Content: content.Text{Kind: "text", Text: strings.Repeat("word ", 80)}})
	}
	sizeRefusal := func(code string, retryable bool) error {
		return errors.Join(content.Refused("owner refusal"), &plugins.PluginError{Code: code, Retryable: retryable})
	}
	for _, tc := range []struct {
		name         string
		parts        int
		extraBytes   int
		customRole   bool
		refusal      error
		whole, pages int
		want         error
	}{
		{name: "packed item", whole: 1},
		{name: "exact Part bound", parts: 64, whole: 1},
		{name: "too many Parts", parts: 65, pages: 65},
		{name: "exact text bound", extraBytes: (256 << 10) - 8019, whole: 1},
		{name: "custom text role", customRole: true, pages: 22},
		{name: "too much text", extraBytes: 256 << 10, pages: 22},
		{name: "segmentation limit", refusal: sizeRefusal("segmentation_limit", false), whole: 1, pages: 22},
		{name: "provider input size", refusal: sizeRefusal("input_size", false), whole: 1, pages: 22},
		{name: "resume committed pages", refusal: sizeRefusal("input_size", false), whole: 1, pages: 23},
		{name: "other refusal", refusal: sizeRefusal("invalid_text", false), whole: 1, want: content.ErrIngestionRefused},
		{name: "retryable size error", refusal: sizeRefusal("input_size", true), whole: 1, want: content.ErrIngestionRefused},
		{name: "outage", refusal: errors.New("provider unavailable"), whole: 1},
		{name: "single Part unchanged", parts: 1, pages: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := v
			item.Manifest.Parts = append([]content.Part(nil), v.Manifest.Parts...)
			if tc.parts == 1 {
				item.Manifest.Parts = item.Manifest.Parts[2:3]
			}
			for len(item.Manifest.Parts) < tc.parts {
				n := len(item.Manifest.Parts)
				item.Manifest.Parts = append(item.Manifest.Parts, content.Part{Key: fmt.Sprint(n), Role: "body", Content: content.Text{Kind: "text", Text: "tail"}})
			}
			item.Manifest.Parts[0].Content.Text += strings.Repeat("x", tc.extraBytes)
			if tc.customRole {
				item.Manifest.Parts[2].Role = "caption"
			}
			owner := &boundedItemOwner{wholeError: tc.refusal}
			owner.failPage = tc.name == "resume committed pages"
			baseline := &itemDerivationStore{pages: map[int]content.IngestionPage{}}
			artifacts := &memoryArtifacts{byDerivation: map[string]content.Embedding{}, blobs: map[string][]byte{}}
			d := processing.PluginDeriver{Content: content.Service{Baseline: baseline, Embeddings: artifacts, Blobs: artifacts}, Plugin: owner}
			if owner.failPage {
				if _, _, err := d.Derive(t.Context(), "org", "corpus", item, content.Generation{SpaceID: "example.paged.text@1"}); err == nil {
					t.Fatal("page outage did not interrupt derivation")
				}
				owner.failPage, owner.wholeError = false, nil
			}
			seg, data, err := d.Derive(t.Context(), "org", "corpus", item, content.Generation{SpaceID: "example.paged.text@1"})
			want := tc.want
			if tc.name == "outage" {
				want = tc.refusal
			}
			if !errors.Is(err, want) {
				t.Fatalf("err=%v; want %v", err, want)
			}
			if owner.wholeCalls != tc.whole || owner.pageCalls != tc.pages {
				t.Fatalf("whole=%d pages=%d; want whole=%d pages=%d", owner.wholeCalls, owner.pageCalls, tc.whole, tc.pages)
			}
			if want != nil {
				return
			}
			if len(seg.Segments) != len(data) {
				t.Fatalf("segments=%d vectors=%d", len(seg.Segments), len(data))
			}
			if tc.pages == 0 {
				if baseline.savePageCalls != 0 || baseline.deleteCalls != 0 {
					t.Fatalf("whole-item fast path touched pages: saves=%d deletes=%d", baseline.savePageCalls, baseline.deleteCalls)
				}
				passages := 4
				source := 2
				if tc.parts == 64 {
					passages = 13
				}
				if len(seg.Segments) != passages {
					t.Fatalf("got %d passages; want %d", len(seg.Segments), passages)
				}
				for _, s := range seg.Segments {
					if len(s.Derivation.SourceRanges) < 2 {
						t.Fatalf("passage does not span Parts: %+v", s)
					}
					for _, r := range s.Derivation.SourceRanges {
						part := item.Manifest.Parts[source]
						if r.PartKey != part.Key || r.Start != 0 || r.End != len([]rune(part.Content.Text)) {
							t.Fatalf("lost whole-item source: %+v", r)
						}
						source++
					}
				}
				if source != len(item.Manifest.Parts) {
					t.Fatalf("covered %d of %d Parts", source, len(item.Manifest.Parts))
				}
			} else {
				if baseline.deleteCalls != 1 {
					t.Fatalf("paged derivation deleteCalls=%d; want 1", baseline.deleteCalls)
				}
				if len(seg.Segments) != len(item.Manifest.Parts) {
					t.Fatalf("incomplete paged item: %d passages for %d Parts", len(seg.Segments), len(item.Manifest.Parts))
				}
				for n, s := range seg.Segments {
					part := item.Manifest.Parts[n]
					if s.PartKey != part.Key || s.Start != 0 || s.End != len([]rune(part.Content.Text)) {
						t.Fatalf("lost source: %+v", s)
					}
				}
			}
			// Re-running Derive when stored segmentation and artifacts are
			// already complete must skip DeleteIngestionPages when no orphan
			// pages remain, and still heal committed orphan pages if present.
			prevWhole, prevPages, prevDeletes := owner.wholeCalls, owner.pageCalls, baseline.deleteCalls
			if _, _, err := d.Derive(t.Context(), "org", "corpus", item, content.Generation{SpaceID: "example.paged.text@1"}); err != nil {
				t.Fatalf("cached Derive: %v", err)
			}
			if owner.wholeCalls != prevWhole || owner.pageCalls != prevPages || baseline.deleteCalls != prevDeletes {
				t.Fatalf("cached Derive triggered extra work: whole %d->%d pages %d->%d deletes %d->%d",
					prevWhole, owner.wholeCalls, prevPages, owner.pageCalls, prevDeletes, baseline.deleteCalls)
			}
			baseline.pages[0] = content.IngestionPage{Segments: json.RawMessage(`[]`)}
			if _, _, err := d.Derive(t.Context(), "org", "corpus", item, content.Generation{SpaceID: "example.paged.text@1"}); err != nil {
				t.Fatalf("cached Derive healing orphan page: %v", err)
			}
			if owner.wholeCalls != prevWhole || owner.pageCalls != prevPages || baseline.deleteCalls != prevDeletes+1 || len(baseline.pages) != 0 {
				t.Fatalf("cached Derive did not heal orphan page cleanly: deletes %d->%d remaining=%d",
					prevDeletes, baseline.deleteCalls, len(baseline.pages))
			}
		})
	}
}

// prefetchPageStore is a paged baseline with batch reads that counts page
// reads and can force the committed page bytes to differ from the encoded
// page, as when a concurrent derivation committed first.
type prefetchPageStore struct {
	itemDerivationStore
	pageReads   int
	pageBatches int
	reencode    bool
}

func (s *prefetchPageStore) StoredSegmentations(ctx context.Context, org string, ids []string, recipe string) (map[string]content.StoredSegmentation, error) {
	out := map[string]content.StoredSegmentation{}
	for _, id := range ids {
		if seg, err := s.StoredSegmentation(ctx, org, id, recipe); err == nil {
			out[id] = seg
		}
	}
	return out, nil
}

func (s *prefetchPageStore) HasIngestionPages(_ context.Context, _ string, ids []string, _ string) (map[string]bool, error) {
	s.pageBatches++
	out := map[string]bool{}
	if _, ok := s.pages[0]; ok {
		for _, id := range ids {
			out[id] = true
		}
	}
	return out, nil
}

func (s *prefetchPageStore) IngestionPage(ctx context.Context, org, v, recipe, key string, n int) (content.IngestionPage, bool, error) {
	s.pageReads++
	return s.itemDerivationStore.IngestionPage(ctx, org, v, recipe, key, n)
}

func (s *prefetchPageStore) SaveIngestionPage(ctx context.Context, org, v, recipe, key string, n int, p content.IngestionPage) (content.IngestionPage, error) {
	if s.reencode {
		p.Segments = append(append(json.RawMessage{}, p.Segments...), ' ')
	}
	return s.itemDerivationStore.SaveIngestionPage(ctx, org, v, recipe, key, n, p)
}

func newPrefetchPageStore() *prefetchPageStore {
	return &prefetchPageStore{itemDerivationStore: itemDerivationStore{pages: map[int]content.IngestionPage{}}}
}

func inputSizeRefusal() error {
	return errors.Join(content.Refused("owner refusal"), &plugins.PluginError{Code: "input_size"})
}

func boundedItem() content.Version {
	v := content.Version{ID: "item", RecordID: "record", Manifest: content.Manifest{Parts: []content.Part{
		{Key: "slug", Role: "context", Content: content.Text{Kind: "text", Text: "update"}},
		{Key: "headline", Role: "title", Content: content.Text{Kind: "text", Text: "Library opens"}},
	}}}
	for n := range 6 {
		v.Manifest.Parts = append(v.Manifest.Parts, content.Part{Key: fmt.Sprintf("paragraph-%02d", n), Role: "body", Content: content.Text{Kind: "text", Text: strings.Repeat("word ", 20)}})
	}
	return v
}

// A fresh paged Version whose page 0 a batch prefetch confirmed absent is
// derived without reading page 0, and a size-refused whole item reads page 0
// once rather than twice. The hint is one-shot: a retry under the same
// context reads committed pages from the store and resumes them.
func TestDeriveSkipsPrefetchedPageZeroRead(t *testing.T) {
	g := content.Generation{SpaceID: "example.paged.text@1"}
	refusal := inputSizeRefusal()
	for _, tc := range []struct {
		name      string
		prefetch  bool
		refusal   error
		pageReads int
	}{
		{name: "whole item without prefetch", pageReads: 1},
		{name: "whole item with prefetch", prefetch: true, pageReads: 0},
		// Pages 1..7 are read; page 0 is read once (was twice) or not at all.
		{name: "refused item without prefetch", refusal: refusal, pageReads: 8},
		{name: "refused item with prefetch", prefetch: true, refusal: refusal, pageReads: 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := boundedItem()
			owner := &boundedItemOwner{wholeError: tc.refusal}
			store := newPrefetchPageStore()
			artifacts := &memoryArtifacts{byDerivation: map[string]content.Embedding{}, blobs: map[string][]byte{}}
			d := processing.PluginDeriver{Content: content.Service{Baseline: store, Embeddings: artifacts, Blobs: artifacts}, Plugin: owner}
			ctx := t.Context()
			if tc.prefetch {
				decorate := d.PrefetchDerivation(ctx, "org", []content.Version{v}, g)
				if decorate == nil {
					t.Fatal("no prefetch")
				}
				ctx = decorate(ctx)
				if store.pageBatches != 1 {
					t.Fatalf("page batches=%d; want 1", store.pageBatches)
				}
			}
			seg, data, err := d.Derive(ctx, "org", "corpus", v, g)
			if err != nil {
				t.Fatal(err)
			}
			if store.pageReads != tc.pageReads {
				t.Fatalf("page reads=%d; want %d", store.pageReads, tc.pageReads)
			}
			if len(seg.Segments) == 0 || len(seg.Segments) != len(data) {
				t.Fatalf("segments=%d vectors=%d", len(seg.Segments), len(data))
			}
		})
	}

	t.Run("retry under same context resumes committed pages", func(t *testing.T) {
		v := boundedItem()
		owner := &boundedItemOwner{wholeError: refusal, failPage: true}
		store := newPrefetchPageStore()
		artifacts := &memoryArtifacts{byDerivation: map[string]content.Embedding{}, blobs: map[string][]byte{}}
		d := processing.PluginDeriver{Content: content.Service{Baseline: store, Embeddings: artifacts, Blobs: artifacts}, Plugin: owner}
		ctx := d.PrefetchDerivation(t.Context(), "org", []content.Version{v}, g)(t.Context())
		if _, _, err := d.Derive(ctx, "org", "corpus", v, g); err == nil {
			t.Fatal("page outage did not interrupt derivation")
		}
		if store.pageReads != 1 || len(store.pages) != 1 {
			t.Fatalf("first attempt page reads=%d committed=%d; want 1 and 1", store.pageReads, len(store.pages))
		}
		owner.failPage = false
		reads := store.pageReads
		if _, _, err := d.Derive(ctx, "org", "corpus", v, g); err != nil {
			t.Fatal(err)
		}
		// Page 0 is read from the store, not hidden by the consumed hint.
		if owner.pageCalls != len(v.Manifest.Parts)+1 || store.pageReads-reads != len(v.Manifest.Parts) {
			t.Fatalf("pageCalls=%d page reads=%d; want %d and %d", owner.pageCalls, store.pageReads-reads, len(v.Manifest.Parts)+1, len(v.Manifest.Parts))
		}
	})
}

// trickyPageOwner pages segments whose fields stress the JSON round trip:
// nil and non-canonical Provenance, invalid UTF-8, nil and empty slices and
// maps, negative zero, and float32 values that are not exactly decimal.
type trickyPageOwner struct{ boundedItemOwner }

func (p *trickyPageOwner) SegmentAndEmbedPage(ctx context.Context, org, corpusID string, v content.Version, spaces []string, cursor json.RawMessage) (processing.PluginPage, error) {
	page, err := p.boundedItemOwner.SegmentAndEmbedPage(ctx, org, corpusID, v, spaces, cursor)
	if err != nil {
		return page, err
	}
	for i := range page.Segments {
		s := &page.Segments[i]
		n := len(s.PartKey)
		switch n % 4 {
		case 0:
			s.Provenance = json.RawMessage(` { "note" : "<a & b>" , "n" : 1.50 } `)
			s.LexicalText = "caf\xe9 au lait"
		case 1:
			s.Provenance = json.RawMessage(`null`)
			s.SourceRanges = []content.SourceRange{}
		case 2:
			s.LexicalText = "line\u2028sep <tag>"
		case 3:
			s.Provenance = json.RawMessage("\t{\"n\" : [1.50, -0, 2E+3],\n \"s\": \"a b\"} ")
		}
		s.Vectors = map[string][]float32{spaces[0]: {float32(1) / 3, float32(math.Copysign(0, -1))}}
	}
	return page, nil
}

// Using the just-encoded segments in place of decoding the committed page
// derives exactly what decoding derives.
func TestDeriveSkipsRedundantPageDecodeIdentically(t *testing.T) {
	g := content.Generation{SpaceID: "example.paged.text@1"}
	derive := func(reencode bool) (content.Segmentation, []content.EmbeddingData) {
		v := content.Version{ID: "item", RecordID: "record"}
		for n := range 8 {
			v.Manifest.Parts = append(v.Manifest.Parts, content.Part{Key: fmt.Sprintf("p%0*d", n+1, n), Role: "body", Content: content.Text{Kind: "text", Text: "word word"}})
		}
		store := newPrefetchPageStore()
		store.reencode = reencode
		artifacts := &memoryArtifacts{byDerivation: map[string]content.Embedding{}, blobs: map[string][]byte{}}
		d := processing.PluginDeriver{Content: content.Service{Baseline: store, Embeddings: artifacts, Blobs: artifacts}, Plugin: &trickyPageOwner{boundedItemOwner{wholeError: inputSizeRefusal()}}}
		seg, data, err := d.Derive(t.Context(), "org", "corpus", v, g)
		if err != nil {
			t.Fatal(err)
		}
		return seg, data
	}
	fastSeg, fastData := derive(false)
	if len(fastSeg.Segments) != 8 {
		t.Fatalf("paged segments=%d; want 8", len(fastSeg.Segments))
	}
	slowSeg, slowData := derive(true)
	if !reflect.DeepEqual(fastSeg, slowSeg) {
		t.Fatalf("segmentation differs:\nfast %+v\nslow %+v", fastSeg, slowSeg)
	}
	if !reflect.DeepEqual(fastData, slowData) {
		t.Fatalf("embedding data differs:\nfast %+v\nslow %+v", fastData, slowData)
	}
}

// vectorPageOwner pages a fixed number of segments with wide vectors.
type vectorPageOwner struct {
	boundedItemOwner
	perPage, dims int
}

func (p *vectorPageOwner) SegmentAndEmbedPage(_ context.Context, _, _ string, v content.Version, spaces []string, cursor json.RawMessage) (processing.PluginPage, error) {
	part := 0
	if len(cursor) > 0 {
		if err := json.Unmarshal(cursor, &part); err != nil {
			return processing.PluginPage{}, err
		}
	}
	source := v.Manifest.Parts[part]
	page := processing.PluginPage{Segments: make([]processing.PluginSegment, p.perPage)}
	step := len(source.Content.Text) / p.perPage
	for i := range page.Segments {
		vec := make([]float32, p.dims)
		for j := range vec {
			vec[j] = float32(math.Sin(float64(part*p.perPage*p.dims + i*p.dims + j)))
		}
		page.Segments[i] = processing.PluginSegment{SegmentInput: content.SegmentInput{PartKey: source.Key, Start: i * step, End: (i + 1) * step}, Vectors: map[string][]float32{spaces[0]: vec}}
	}
	if part+1 < len(v.Manifest.Parts) {
		page.Next, _ = json.Marshal(part + 1)
	}
	return page, nil
}

func (*vectorPageOwner) Descriptor() processing.IngestionDescriptor {
	return processing.IngestionDescriptor{Recipe: "plugin:example.paged@1", Producer: "plugin:example.paged@1", Paged: true,
		Spaces: []string{"example.paged.text@1"}, VectorSpaces: map[string]content.VectorSpace{
			"example.paged.text@1": {ID: "example.paged.text@1", Dimensions: 768, Manifest: json.RawMessage(`{"space":"example.paged.text"}`)},
		}}
}

// BenchmarkDerivePagedVersion derives a fresh paged Version of 8 pages of 16
// segments with 768-dimension vectors under a batch prefetch, reporting the
// page reads issued per Version.
func BenchmarkDerivePagedVersion(b *testing.B) {
	g := content.Generation{SpaceID: "example.paged.text@1"}
	v := content.Version{ID: "item", RecordID: "record"}
	for n := range 8 {
		v.Manifest.Parts = append(v.Manifest.Parts, content.Part{Key: fmt.Sprintf("p%d", n), Role: "body", Content: content.Text{Kind: "text", Text: strings.Repeat("word ", 64)}})
	}
	owner := &vectorPageOwner{boundedItemOwner: boundedItemOwner{wholeError: inputSizeRefusal()}, perPage: 16, dims: 768}
	reads := 0
	b.ReportAllocs()
	for b.Loop() {
		store := newPrefetchPageStore()
		artifacts := &memoryArtifacts{byDerivation: map[string]content.Embedding{}, blobs: map[string][]byte{}}
		d := processing.PluginDeriver{Content: content.Service{Baseline: store, Embeddings: artifacts, Blobs: artifacts}, Plugin: owner}
		ctx := b.Context()
		if decorate := d.PrefetchDerivation(ctx, "org", []content.Version{v}, g); decorate != nil {
			ctx = decorate(ctx)
		}
		if _, _, err := d.Derive(ctx, "org", "corpus", v, g); err != nil {
			b.Fatal(err)
		}
		reads += store.pageReads
	}
	b.ReportMetric(float64(reads)/float64(b.N), "pagereads/op")
}
