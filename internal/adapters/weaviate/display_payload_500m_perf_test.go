package weaviate

import (
	"context"
	"slices"
	"strings"
	"testing"

	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"
	"google.golang.org/grpc"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

// displayPayload500mPerfRecorder wraps the fake index to record the filters
// each display read sends and to inject rows a replica could return.
type displayPayload500mPerfRecorder struct {
	*fakeWeaviate
	filters [][]string
	inject  []*pb.SearchResult
}

func (r *displayPayload500mPerfRecorder) Search(ctx context.Context, req *pb.SearchRequest, opts ...grpc.CallOption) (*pb.SearchReply, error) {
	var leaves []string
	displayPayload500mPerfCollectLeaves(req.GetFilters(), &leaves)
	r.filters = append(r.filters, leaves)
	reply, err := r.fakeWeaviate.Search(ctx, req, opts...)
	if err == nil && len(r.inject) > 0 {
		reply.Results = append(reply.Results, r.inject...)
		r.inject = nil
	}
	return reply, err
}

func displayPayload500mPerfCollectLeaves(f *pb.Filters, leaves *[]string) {
	if f == nil {
		return
	}
	switch f.GetOperator() {
	case pb.Filters_OPERATOR_AND, pb.Filters_OPERATOR_OR, pb.Filters_OPERATOR_NOT:
		for _, child := range f.GetFilters() {
			displayPayload500mPerfCollectLeaves(child, leaves)
		}
		return
	}
	*leaves = append(*leaves, f.GetTarget().GetProperty())
}

func displayPayload500mPerfDocument(t *testing.T, labels map[int]string) (content.Generation, retrieval.DocumentProjection) {
	t.Helper()
	g := batchGeneration(true)
	doc := batchDocuments(t, g, 1, 8, 1, 0)[0]
	doc.Embeddings = nil
	doc.Version.Extensions = content.Extensions{
		content.CommonMetadataNamespace: {Data: map[string]any{"language": "en"}},
	}
	for i := range doc.Segmentation.Segments {
		label, region := labels[i]
		if !region {
			continue
		}
		width, height := 1.0, 1.0
		if label != "" && !strings.HasPrefix(label, "visual_full") && !strings.HasPrefix(label, "joint") {
			width, height = 0.7, 0.7
		}
		doc.Segmentation.Segments[i].Text = ""
		doc.Segmentation.Segments[i].Derivation.Region = &content.ImageRegion{
			CoordinateSystem: "normalized_bbox", Width: width, Height: height, Label: label,
		}
	}
	return g, doc
}

// Owns the storage contract of the 500M-scale audit: the four visual crops of
// an image repeat the document's common metadata, so they carry no compact
// copy while text, full-frame and joint segments keep it.
func TestDisplayPayload500mPerfVisualCropsSkipCompactCopy(t *testing.T) {
	labels := map[int]string{
		1: "", // full frame
		2: "joint",
		3: "visual_crop_tl",
		4: "visual_crop_tr",
		5: "visual_crop_bl",
		6: "visual_crop_br",
		7: "grid:0,0",
	}
	crops := map[int]bool{3: true, 4: true, 5: true, 6: true, 7: true}
	g, doc := displayPayload500mPerfDocument(t, labels)
	wantCompact := make(map[string]bool, len(doc.Segmentation.Segments))
	for i, segment := range doc.Segmentation.Segments {
		wantCompact[segment.ID] = !crops[i]
	}
	for name, publish := range map[string]func(*Store) error{
		"per-document": func(s *Store) error {
			return s.Publish(t.Context(), g, batchOrg, "corpus", doc.Namespace, doc.Version, doc.Segmentation)
		},
		"batched": func(s *Store) error {
			return s.PublishDocuments(t.Context(), g, batchOrg, "corpus", []retrieval.DocumentProjection{doc})
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeWeaviate()
			if err := publish(f.store()); err != nil {
				t.Fatal(err)
			}
			seen := map[string]bool{}
			for _, object := range f.objects {
				segmentID := object.props["segmentId"].GetTextValue()
				if segmentID == "" {
					continue
				}
				seen[segmentID] = true
				compact := object.props[compactDisplayProperty] != nil
				if compact != wantCompact[segmentID] {
					t.Fatalf("segment %s compact display=%t, want %t", segmentID, compact, wantCompact[segmentID])
				}
				if compact && !strings.Contains(object.props[compactDisplayProperty].GetTextValue(), `"cm":{"language":"en"}`) {
					t.Fatalf("segment %s lost its common metadata: %s", segmentID,
						object.props[compactDisplayProperty].GetTextValue())
				}
			}
			if len(seen) != len(doc.Segmentation.Segments) {
				t.Fatalf("published %d segments, want %d", len(seen), len(doc.Segmentation.Segments))
			}
		})
	}
}

// Owns the server filter shape of a segmentId-scoped display read: the
// corpus-wide itemKind bitmap is redundant because item anchors have no
// segmentId, while organization and generation still fence a shared read.
func TestDisplayPayload500mPerfReadDisplayBatchSkipsItemKindBitmap(t *testing.T) {
	g, doc := displayPayload500mPerfDocument(t, nil)
	f := newFakeWeaviate()
	store := f.store()
	if err := store.Publish(t.Context(), g, batchOrg, "corpus", doc.Namespace, doc.Version, doc.Segmentation); err != nil {
		t.Fatal(err)
	}
	recorder := &displayPayload500mPerfRecorder{fakeWeaviate: f}
	store.grpc = recorder
	segmentID := doc.Segmentation.Segments[0].ID
	rows := store.readDisplayBatch(t.Context(), g.Collection, batchOrg, []displayRowID{
		{candidateID{g.ID, segmentID}, doc.Version.ID},
		{candidateID{g.ID, ""}, doc.Version.ID},
	}, []string{compactDisplayProperty})
	if len(rows) != 1 || rows[0].SegmentID != segmentID {
		t.Fatalf("display read returned %+v, want only %s", rows, segmentID)
	}
	if len(recorder.filters) != 1 {
		t.Fatalf("display read sent %d requests, want 1", len(recorder.filters))
	}
	leaves := recorder.filters[0]
	if slices.Contains(leaves, itemKind) {
		t.Fatalf("segmentId-scoped display read still loads the corpus-wide %s bitmap: %v", itemKind, leaves)
	}
	for _, want := range []string{"segmentId", "organization", "generationId"} {
		if !slices.Contains(leaves, want) {
			t.Fatalf("display read dropped the %s clause: %v", want, leaves)
		}
	}
}

// Two generations can index the same segments. The three requested copies
// must fit in one read even when the fourth pair precedes one of them.
func TestSharedDisplayKeepsGenerationAndSegmentPaired(t *testing.T) {
	g, doc := displayPayload500mPerfDocument(t, nil)
	other := g
	other.ID = "other-generation"
	f := newFakeWeaviate()
	store := f.store()
	for _, generation := range []content.Generation{g, other} {
		if err := store.Publish(t.Context(), generation, batchOrg, "corpus", doc.Namespace, doc.Version, doc.Segmentation); err != nil {
			t.Fatal(err)
		}
	}
	first, second := doc.Segmentation.Segments[0], doc.Segmentation.Segments[1]
	// Swap the generation requesting the second segment so the regression
	// is independent of the order in which the index returns the four pairs.
	for _, generation := range []string{g.ID, other.ID} {
		candidates := []content.Candidate{
			{GenerationID: g.ID, VersionID: doc.Version.ID, SegmentID: first.ID},
			{GenerationID: other.ID, VersionID: doc.Version.ID, SegmentID: first.ID},
			{GenerationID: generation, VersionID: doc.Version.ID, SegmentID: second.ID},
		}
		f.reset()
		store.loadCandidateDisplay(t.Context(), g.Collection, batchOrg, candidates, nil, false)
		for i, want := range []string{first.Text, first.Text, second.Text} {
			c := candidates[i]
			if c.Text != want || c.DisplayPayload == nil {
				t.Fatalf("display for %s/%s = %q, want %q", c.GenerationID, c.SegmentID, c.Text, want)
			}
		}
		if calls := f.grpcCalls(); calls != 1 {
			t.Fatalf("display used %d calls, want 1", calls)
		}
	}
}

// A replica that returns an item anchor despite the missing segmentId clause
// must not shadow the segment rows. Empty segment IDs are ignored in Go.
func TestDisplayPayload500mPerfReadDisplayRowsIgnoreEmptySegments(t *testing.T) {
	g, doc := displayPayload500mPerfDocument(t, nil)
	f := newFakeWeaviate()
	store := f.store()
	if err := store.Publish(t.Context(), g, batchOrg, "corpus", doc.Namespace, doc.Version, doc.Segmentation); err != nil {
		t.Fatal(err)
	}
	segmentID := doc.Segmentation.Segments[0].ID
	recorder := &displayPayload500mPerfRecorder{fakeWeaviate: f, inject: []*pb.SearchResult{{
		Properties: &pb.PropertiesResult{NonRefProps: &pb.Properties{Fields: map[string]*pb.Value{
			"segmentId":    textValue(""),
			"generationId": textValue(g.ID),
			"versionId":    textValue(doc.Version.ID),
		}}},
	}}}
	store.grpc = recorder
	into := map[displayRowID]itemRow{}
	store.readDisplayRows(t.Context(), g.Collection, batchOrg, []displayRowID{
		{candidateID{g.ID, segmentID}, doc.Version.ID},
		{candidateID{g.ID, ""}, doc.Version.ID},
	}, []string{compactDisplayProperty}, into)
	for key := range into {
		if key.id == "" {
			t.Fatalf("empty segmentId row entered the display map: %+v", into)
		}
	}
	if _, ok := into[displayRowID{candidateID{g.ID, segmentID}, doc.Version.ID}]; !ok {
		t.Fatalf("segment row missing from display map: %+v", into)
	}
}

// A legacy vector object can share a segmentId with its unified segment. The
// server-side segmentId lookup can return both once the itemKind bitmap is
// gone, so the Go kind check must keep the segment row authoritative.
func TestDisplayPayload500mPerfReadDisplayBatchIgnoresLegacyVectorDuplicates(t *testing.T) {
	g, doc := displayPayload500mPerfDocument(t, nil)
	f := newFakeWeaviate()
	store := f.store()
	if err := store.Publish(t.Context(), g, batchOrg, "corpus", doc.Namespace, doc.Version, doc.Segmentation); err != nil {
		t.Fatal(err)
	}
	segmentID := doc.Segmentation.Segments[0].ID
	recorder := &displayPayload500mPerfRecorder{fakeWeaviate: f, inject: []*pb.SearchResult{{
		Properties: &pb.PropertiesResult{NonRefProps: &pb.Properties{Fields: map[string]*pb.Value{
			"segmentId":            textValue(segmentID),
			"generationId":         textValue(g.ID),
			"versionId":            textValue(doc.Version.ID),
			itemKind:               textValue("vector"),
			compactDisplayProperty: textValue(`{"cm":{"duplicate":true}}`),
		}}},
	}}}
	store.grpc = recorder
	into := map[displayRowID]itemRow{}
	store.readDisplayRows(t.Context(), g.Collection, batchOrg, []displayRowID{
		{candidateID{g.ID, segmentID}, doc.Version.ID},
	}, []string{compactDisplayProperty}, into)
	row, ok := into[displayRowID{candidateID{g.ID, segmentID}, doc.Version.ID}]
	if !ok {
		t.Fatalf("segment row missing from display map: %+v", into)
	}
	if row.Kind != segmentKind || strings.Contains(row.CompactDisplay, "duplicate") {
		t.Fatalf("legacy vector duplicate shadowed the segment row: %+v", row)
	}
}
