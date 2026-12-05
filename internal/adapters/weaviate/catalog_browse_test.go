package weaviate

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

func TestCatalogBrowseKeyset(t *testing.T) {
	rest, grpc := realTenantStores(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	g := content.Generation{
		ID: "generation", Collection: fmt.Sprintf("CatalogBrowse%d", time.Now().UnixNano()),
		ItemKeywordsProjected: true, ModalityProjected: true,
	}
	if err := grpc.Bootstrap(ctx, g.Collection); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := rest.call(context.Background(), http.MethodDelete, "/v1/schema/"+g.Collection, nil, nil); err != nil {
			t.Error(err)
		}
	})
	const org, cid = "org", "corpus"
	older := time.Date(2026, 1, 1, 0, 0, 0, 53000, time.UTC)
	newer := older.Add(time.Microsecond)
	doc := func(record, version string, at *time.Time, modality string) retrieval.DocumentProjection {
		return retrieval.DocumentProjection{
			Namespace: "source", Version: content.Version{RecordID: record, ID: version, AcceptedAt: at},
			Segmentation: content.Segmentation{ID: "sg_" + version, Segments: []content.Segment{
				{ID: "s_" + version, Derivation: content.SegmentDerivation{Modality: modality}},
			}},
		}
	}
	x := doc("r2", "v2", &older, content.ModalityImage)
	if err := rest.Publish(ctx, g, org, cid, x.Namespace, x.Version, x.Segmentation); err != nil {
		t.Fatal(err)
	}
	if err := grpc.PublishDocuments(ctx, g, org, cid, []retrieval.DocumentProjection{
		x, // Replay the single-document write through the batch path.
		doc("r1", "v1", &newer, content.ModalityImage),
		doc("r3", "v3", &older, content.ModalityImage),
		doc("r3", "v4", &older, content.ModalityImage),
		doc("r5", "v5", nil, content.ModalityImage),
		doc("r6", "v6", nil, content.ModalityImage),
		doc("r7", "v7", &newer, content.ModalityText),
	}); err != nil {
		t.Fatal(err)
	}
	scope := corpus.Scope{Organization: org, Corpora: []string{cid}}
	q := content.RecordQuery{
		Modality:     content.ModalityImage,
		FilterRoutes: []content.CatalogFilterRoute{{CorpusID: cid, GenerationID: g.ID, Generation: g}},
	}
	for name, store := range map[string]*Store{"REST": rest, "gRPC": grpc} {
		for order, want := range map[content.RecordOrder][]string{
			content.AcceptedAtDesc: {"v1", "v4", "v3", "v2", "v6", "v5"},
			content.RecordIDOrder:  {"v1", "v2", "v3", "v4", "v5", "v6"},
		} {
			t.Run(name+"/"+string(order), func(t *testing.T) {
				q.Order = order
				seek, err := store.OpenCatalogBrowse(ctx, scope, q)
				if err != nil {
					t.Fatal(err)
				}
				var after content.CatalogPosition
				var got []string
				for range len(want) {
					hits, err := seek(ctx, after, 2)
					if err != nil {
						t.Fatal(err)
					}
					if len(hits) == 0 {
						break
					}
					for _, hit := range hits {
						got = append(got, hit.VersionID)
					}
					after = hits[len(hits)-1].CatalogPosition
				}
				if !slices.Equal(got, want) {
					t.Fatalf("traversed %v, want %v", got, want)
				}
			})
		}
	}
	// A pre-upgrade item in a null-capable schema still makes its generation
	// ineligible. Missing acceptance dates on legacy items are ambiguous.
	legacy := doc("r8", "v8", &older, content.ModalityImage)
	anchor := itemAnchor(g, org, cid, legacy.Namespace, legacy.Version, legacy.Segmentation, nil)
	delete(anchor.Properties, catalogIndexed)
	delete(anchor.Properties, catalogAcceptedAt)
	if err := grpc.insertBatch(ctx, []projectionObject{anchor}); err != nil {
		t.Fatal(err)
	}
	if err := rest.Publish(ctx, g, org, cid, legacy.Namespace, legacy.Version, legacy.Segmentation); err != nil {
		t.Fatal(err)
	}
	if _, err := grpc.OpenCatalogBrowse(ctx, scope, q); !errors.Is(err, errCatalogBrowseUnavailable) {
		t.Fatalf("legacy item should keep the generation on canonical fallback: %v", err)
	}
}
