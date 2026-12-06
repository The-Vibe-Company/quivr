package processing_test

import (
	"context"
	"errors"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/processing"
)

type servingJobStore struct {
	processing.ServingProjectionStore
	processing.EvaluationStore
	generation content.Generation
	covered    []content.Embedding
	state      string
}

func (s *servingJobStore) ServingProjection(_ context.Context, org, id string) (content.IngestionEvaluation, error) {
	return content.IngestionEvaluation{Organization: org, ID: id, RecordID: "record", VersionID: "version",
		State: s.state, GenerationID: s.generation.ID, Spaces: []string{photoSpace}, PluginID: "example.photo"}, nil
}

func (*servingJobStore) ServingProjectionEligible(context.Context, content.IngestionEvaluation) (bool, error) {
	return true, nil
}

func (s *servingJobStore) PrepareEvaluation(context.Context, string, string, []string) (content.Generation, error) {
	return s.generation, nil
}

func (s *servingJobStore) CoverServingProjection(_ context.Context, _ content.IngestionEvaluation, _ content.Generation, _ content.Segmentation, artifacts []content.Embedding) error {
	s.covered = append(s.covered, artifacts...)
	return nil
}

func (s *servingJobStore) CompleteServingProjection(_ context.Context, _ content.IngestionEvaluation, state string, _ *content.Diagnostic) error {
	s.state = state
	return nil
}

func TestServingPublishesVectorsWithTheKeywordsBeforeCoverage(t *testing.T) {
	store := &servingJobStore{state: "queued", generation: content.Generation{
		ID: "gen", SpaceID: photoSpace, ItemKeywordsProjected: true,
	}}
	version := &oneVersion{}
	artifacts := &memoryArtifacts{byDerivation: map[string]content.Embedding{}, blobs: map[string][]byte{}}
	segments := &pagedSegmentationStore{
		lexicalMemoryBaseline: &lexicalMemoryBaseline{stored: map[string]content.Segmentation{}},
		pages:                 map[int]content.IngestionPage{},
	}
	contents := content.Service{RecordStore: version, Versions: version, Baseline: segments,
		Embeddings: artifacts, Blobs: baselineBlobs{manifest, artifacts}}
	dependencyFailure := errors.New("projection unavailable")
	projection := &baselineProjection{nextErr: dependencyFailure}
	owner := &imageItemOwner{}
	evaluator := processing.Evaluator{Store: store, Serving: store, Content: contents,
		Plugin: &processing.PluginDeriver{Content: contents, Plugin: owner}, Projection: projection}
	if err := evaluator.RunServing(t.Context(), "org", "job"); !errors.Is(err, dependencyFailure) {
		t.Fatalf("first serving attempt returned %v, want unavailable", err)
	}
	if store.state != "queued" || len(store.covered) != 0 {
		t.Fatalf("failed publication set state %s, covered %d artifacts", store.state, len(store.covered))
	}
	if err := evaluator.RunServing(t.Context(), "org", "job"); err != nil {
		t.Fatal(err)
	}
	if store.state != "succeeded" || len(store.covered) != 1 || len(projection.docs) != 2 {
		t.Fatalf("retry produced state %s, %d covered artifacts, and %d document writes", store.state, len(store.covered), len(projection.docs))
	}
	for _, doc := range projection.docs {
		if doc.Version.ID != "version" || len(doc.Embeddings) != 1 || doc.Embeddings[0].Artifact.ID != store.covered[0].ID {
			t.Fatalf("serving write does not match durable coverage: %+v", doc)
		}
	}
}
