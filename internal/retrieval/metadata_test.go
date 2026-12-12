package retrieval_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

// Owns route exclusion and request inheritance into plugin candidate rounds.
// Engine adapter tests own matching; this test never fakes that behavior.
func TestMetadataFiltersExcludeRoutesAndSurvivePluginRounds(t *testing.T) {
	p := &fakeProjection{}
	s := service(p)
	a := content.Generation{ID: "gen", Collection: "Shared", ProfileVersion: retrieval.ProfileVersion, SpaceID: "space", MetadataProjected: true, ItemKeywordsProjected: true, Fields: []corpus.Field{{Name: "urgency", Type: "number", Roles: []string{"filter"}}}}
	b := a
	b.Fields = nil
	s.Routing = spaceRouting{"a": a, "b": b}
	q := retrieval.Request{Query: "lanterne", Mode: "lexical", CorpusIDs: []string{"a", "b"}, RecordIDs: []string{"r1"}, VersionIDs: []string{"v1"}, Metadata: []corpus.MetadataFilter{{Field: "urgency", AnyOf: []any{2.0}}}}
	got, err := s.Search(context.Background(), searchScope, q)
	if err != nil || len(got.ExcludedCorpora) != 1 || got.ExcludedCorpora[0].CorpusID != "b" {
		t.Fatalf("exclusions %v %v", got.ExcludedCorpora, err)
	}
	if len(p.searched) != 1 || len(p.searched[0].Metadata) != 1 || p.searched[0].Metadata[0].Field != "urgency" || len(p.searched[0].RecordIDs) != 1 || p.searched[0].RecordIDs[0] != "r1" || len(p.searched[0].VersionIDs) != 1 || p.searched[0].VersionIDs[0] != "v1" || len(p.searched[0].CorpusIDs) != 1 || p.searched[0].CorpusIDs[0] != "a" {
		t.Fatalf("plugin candidate request lost scope/filter: %+v", p.searched)
	}
	a.MetadataProjected = false
	s.Routing = spaceRouting{"a": a, "b": b}
	if _, err = s.Search(context.Background(), searchScope, q); !errors.Is(err, retrieval.ErrMetadataFilterUnavailable) {
		t.Fatalf("legacy generation error %v", err)
	}
	q.Metadata = []corpus.MetadataFilter{{Field: "absent", AnyOf: []any{true}}}
	calls := len(p.searched)
	got, err = s.Search(context.Background(), searchScope, q)
	if err != nil || len(got.Hits) != 0 || len(got.ExcludedCorpora) != 2 || len(p.searched) != calls || got.Usage == nil || got.Usage.Phases.Routing != got.Usage.Elapsed || got.Usage.Rounds != 0 {
		t.Fatalf("all routes excluded: %+v %v, projection calls %d", got, err, len(p.searched))
	}
}

// personsRouting adds the stored-row answer a previous binary's publications
// change: which generations hold only Versions published with persons.
type personsRouting struct {
	spaceRouting
	complete map[string]bool
	err      error
	reads    [][]string
}

func (r *personsRouting) PersonsComplete(_ context.Context, _ string, generationIDs []string) (bool, error) {
	r.reads = append(r.reads, slices.Clone(generationIDs))
	for _, id := range generationIDs {
		if !r.complete[id] {
			return false, r.err
		}
	}
	return true, r.err
}

// One read per fence, regardless of the number of admitted Corpora. A
// previous writer can invalidate a different generation during ranking.
func TestPersonsSearchChecksTheWholeSelectionBeforeAndAfterRanking(t *testing.T) {
	s := service(&fakeProjection{})
	g := content.Generation{ID: "one", Collection: "Shared", ProfileVersion: retrieval.ProfileVersion, SpaceID: "space", MetadataProjected: true, PersonsProjected: true}
	excluded := g
	excluded.ID = "excluded"
	g.Fields = []corpus.Field{{Name: "category", Type: "string", Roles: []string{"filter"}}}
	other := g
	other.ID = "two"
	routing := &personsRouting{spaceRouting: spaceRouting{"a": g, "b": excluded, "c": other}, complete: map[string]bool{"one": true, "two": true}}
	s.Routing = routing
	s.Ranker = &scriptedRanker{answer: func(ctx context.Context, req plugins.SearchRequest) ([]byte, error) {
		routing.complete["two"] = false
		return passthrough(ctx, req)
	}}
	q := retrieval.Request{Query: "harbour", Mode: "lexical", CorpusIDs: []string{"a", "b", "c"}, Metadata: []corpus.MetadataFilter{
		{Field: corpus.PersonsField, AnyOf: []any{"example"}}, {Field: "category", AnyOf: []any{"outdoors"}},
	}}
	result, err := s.Search(t.Context(), searchScope, q)
	if !errors.Is(err, retrieval.ErrMetadataFilterUnavailable) {
		t.Fatalf("incomplete second generation after ranking: %v", err)
	}
	if result.Usage == nil || result.Usage.Rounds != 2 || len(result.Hits) != 0 || len(result.ExcludedCorpora) != 0 {
		t.Fatalf("final refusal must keep both rounds and discard the result, got %+v", result)
	}
	if len(routing.reads) != 2 || !slices.Equal(routing.reads[0], []string{"one", "two"}) || !slices.Equal(routing.reads[1], []string{"one", "two"}) {
		t.Fatalf("coverage reads %v, want both included generations once per fence", routing.reads)
	}
}

// Owns the search-side reaction to the stored-row answer: a generation that
// records the capability but holds a Version a previous writer published
// without persons is refused like an older generation, only for persons; a
// failed read is unavailable, not an empty or unfiltered result.
func TestPersonsFilterRequiresEveryStoredVersionToBeProjected(t *testing.T) {
	p := &fakeProjection{}
	s := service(p)
	g := content.Generation{ID: "gen", Collection: "Shared", ProfileVersion: retrieval.ProfileVersion, SpaceID: "space", MetadataProjected: true, ItemKeywordsProjected: true, PersonsProjected: true}
	routing := &personsRouting{spaceRouting: spaceRouting{"a": g}, complete: map[string]bool{"gen": true}}
	s.Routing = routing
	search := func(field string) error {
		q := retrieval.Request{Query: "lanterne", Mode: "lexical", CorpusIDs: []string{"a"}}
		if field != "" {
			q.Metadata = []corpus.MetadataFilter{{Field: field, AnyOf: []any{"x"}}}
		}
		_, err := s.Search(context.Background(), searchScope, q)
		return err
	}
	if err := search("metadata.persons"); err != nil {
		t.Fatalf("complete generation: %v", err)
	}
	routing.complete["gen"] = false
	if err := search("metadata.persons"); !errors.Is(err, retrieval.ErrMetadataFilterUnavailable) {
		t.Fatalf("generation holding a Version without persons: %v, want metadata_filter_unavailable", err)
	}
	// Batching must not let a later route or source failure mask the
	// missing projection, or probe a generation after a failed route.
	routing.spaceRouting["b"] = content.Generation{ID: "unsupported"}
	q := retrieval.Request{Query: "lanterne", Mode: "lexical", CorpusIDs: []string{"a", "b"},
		Metadata: []corpus.MetadataFilter{{Field: corpus.PersonsField, AnyOf: []any{"x"}}}}
	routing.reads = nil
	if _, err := s.Search(t.Context(), searchScope, q); !errors.Is(err, retrieval.ErrMetadataFilterUnavailable) {
		t.Errorf("incomplete before unsupported: %v", err)
	}
	q.CorpusIDs = []string{"b", "a"}
	if _, err := s.Search(t.Context(), searchScope, q); !errors.Is(err, retrieval.ErrUnsupported) {
		t.Errorf("unsupported before incomplete: %v", err)
	}
	if len(routing.reads) != 1 || !slices.Equal(routing.reads[0], []string{"gen"}) {
		t.Errorf("coverage before the first failed route: %v", routing.reads)
	}
	q.CorpusIDs, q.SourceNamespaces = []string{"a"}, []string{"library"}
	if _, err := s.Search(t.Context(), searchScope, q); !errors.Is(err, retrieval.ErrMetadataFilterUnavailable) {
		t.Errorf("incomplete before missing source projection: %v", err)
	}
	if err := search("metadata.language"); err != nil {
		t.Fatalf("another field on the same generation: %v", err)
	}
	if err := search(""); err != nil {
		t.Fatalf("unfiltered search on the same generation: %v", err)
	}
	routing.err = errors.New("offline")
	if err := search("metadata.persons"); err == nil || errors.Is(err, retrieval.ErrMetadataFilterUnavailable) {
		t.Fatalf("failed coverage read: %v, want an unavailable error", err)
	}
}
