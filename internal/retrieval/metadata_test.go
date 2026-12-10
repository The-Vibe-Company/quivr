package retrieval_test

import (
	"context"
	"errors"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"testing"
)

// Owns route exclusion and request inheritance into plugin candidate rounds.
// Engine adapter tests own matching; this test never fakes that behavior.
func TestMetadataFiltersExcludeRoutesAndSurvivePluginRounds(t *testing.T) {
	p := &fakeProjection{}
	s := service(p, &fakeEmbeddings{})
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

// Owns the upgrade boundary of a field added to the common filters: a
// generation built before metadata.persons was projected lacks it on its
// existing Versions, so a persons filter must be refused with the rebuild-required
// error instead of returning partial results, alone or mixed with a rebuilt
// Corpus, while every other filter and a rebuilt generation keep working.
func TestPersonsFilterRequiresPersonsProjectedGenerations(t *testing.T) {
	p := &fakeProjection{}
	s := service(p, &fakeEmbeddings{})
	rebuilt := content.Generation{ID: "new", Collection: "Shared", ProfileVersion: retrieval.ProfileVersion, SpaceID: "space", MetadataProjected: true, ItemKeywordsProjected: true, PersonsProjected: true}
	upgraded := rebuilt
	upgraded.ID, upgraded.PersonsProjected = "old", false
	s.Routing = spaceRouting{"new": rebuilt, "old": upgraded}
	persons := []corpus.MetadataFilter{{Field: "metadata.persons", AnyOf: []any{"Ada Lovelace"}}}
	search := func(ids []string, filters []corpus.MetadataFilter) error {
		_, err := s.Search(context.Background(), searchScope, retrieval.Request{Query: "lanterne", Mode: "lexical", CorpusIDs: ids, Metadata: filters})
		return err
	}
	for _, ids := range [][]string{{"old"}, {"new", "old"}} {
		if err := search(ids, persons); !errors.Is(err, retrieval.ErrMetadataFilterUnavailable) {
			t.Errorf("persons filter on %v: error %v, want metadata_filter_unavailable", ids, err)
		}
	}
	if len(p.searched) != 0 {
		t.Fatalf("an unprojected generation was searched: %+v", p.searched)
	}
	language := []corpus.MetadataFilter{{Field: "metadata.language", AnyOf: []any{"fr"}}}
	if err := search([]string{"new"}, persons); err != nil {
		t.Errorf("persons filter on a rebuilt generation: %v", err)
	}
	if err := search([]string{"new", "old"}, language); err != nil {
		t.Errorf("language filter on mixed generations: %v", err)
	}
	if err := search([]string{"old"}, nil); err != nil {
		t.Errorf("unfiltered search on an upgraded generation: %v", err)
	}
}

// personsRouting adds the stored-row answer a previous binary's publications
// change: which generations hold only Versions published with persons.
type personsRouting struct {
	spaceRouting
	complete map[string]bool
	err      error
}

func (r *personsRouting) PersonsComplete(_ context.Context, _, generationID string) (bool, error) {
	return r.complete[generationID], r.err
}

// Owns the search-side reaction to the stored-row answer: a generation that
// records the capability but holds a Version a previous writer published
// without persons is refused like an older generation, only for persons; a
// failed read is unavailable, not an empty or unfiltered result.
func TestPersonsFilterRequiresEveryStoredVersionToBeProjected(t *testing.T) {
	p := &fakeProjection{}
	s := service(p, &fakeEmbeddings{})
	g := content.Generation{ID: "gen", Collection: "Shared", ProfileVersion: retrieval.ProfileVersion, SpaceID: "space", MetadataProjected: true, ItemKeywordsProjected: true, PersonsProjected: true}
	routing := &personsRouting{spaceRouting: spaceRouting{"a": g}, complete: map[string]bool{"gen": true}}
	s.Routing = routing
	search := func(field string) error {
		_, err := s.Search(context.Background(), searchScope, retrieval.Request{Query: "lanterne", Mode: "lexical", CorpusIDs: []string{"a"},
			Metadata: []corpus.MetadataFilter{{Field: field, AnyOf: []any{"x"}}}})
		return err
	}
	if err := search("metadata.persons"); err != nil {
		t.Fatalf("complete generation: %v", err)
	}
	routing.complete["gen"] = false
	if err := search("metadata.persons"); !errors.Is(err, retrieval.ErrMetadataFilterUnavailable) {
		t.Fatalf("generation holding a Version without persons: %v, want metadata_filter_unavailable", err)
	}
	if err := search("metadata.language"); err != nil {
		t.Fatalf("another field on the same generation: %v", err)
	}
	routing.err = errors.New("offline")
	if err := search("metadata.persons"); err == nil || errors.Is(err, retrieval.ErrMetadataFilterUnavailable) {
		t.Fatalf("failed coverage read: %v, want an unavailable error", err)
	}
}
