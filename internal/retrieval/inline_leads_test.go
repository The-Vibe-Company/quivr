package retrieval_test

import (
	"context"
	"reflect"
	"slices"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

// inlineLeadBaseline is a content.LeadHydrator: Hydrate attaches the lead of
// a candidate that asks for it, as PostgreSQL does in its one lookup.
type inlineLeadBaseline struct {
	*richBaseline
	// hydrations counts lookups and their fence rechecks (this baseline has
	// no narrow rechecker); leadHydrated counts leads hydrated as candidates.
	hydrations   int
	leadHydrated int
	leadAsked    int
	noLead       bool
}

func (b *inlineLeadBaseline) HydratesLeads() bool { return true }

func (b *inlineLeadBaseline) Hydrate(ctx context.Context, scope corpus.Scope, cs []content.Candidate) (map[int]content.Located, error) {
	b.hydrations++
	for _, c := range cs {
		if c.SegmentID == "seg-lead" {
			b.leadHydrated++
		}
	}
	out, err := b.richBaseline.Hydrate(ctx, scope, cs)
	if err != nil {
		return nil, err
	}
	lead, err := b.richBaseline.Hydrate(ctx, scope, []content.Candidate{{SegmentID: "seg-lead", GenerationID: "gen-rich"}})
	if err != nil {
		return nil, err
	}
	shared := lead[0]
	for i, c := range cs {
		l, ok := out[i]
		if !ok || !c.IncludeLead || l.SegmentationID != "segmentation-1" || l.Segment.Derivation.Ordinal == 0 {
			continue
		}
		b.leadAsked++
		if !b.noLead {
			l.Lead = &shared
		}
		out[i] = l
	}
	return out, nil
}

// A LeadHydrator's inline lead reaches the ranker with no LeadSegments lookup
// and no second hydration; a ranker that did not ask for leads, or a composed
// profile whose inner hits were hydrated without them, keeps the located path.
func TestInlineLeadPassagesNeedNoSecondLookup(t *testing.T) {
	gen := content.Generation{ID: "gen-rich", Collection: "Shared", ProfileVersion: retrieval.ProfileVersion, SpaceID: "core.ingest.e5-small@1"}
	proj := &spaceProjection{bySpace: map[string][]content.Candidate{"": {
		{SegmentID: "seg-deep", GenerationID: gen.ID, Score: 0.9},
		{SegmentID: "seg-legacy", GenerationID: gen.ID, Score: 0.5},
	}}}
	search := func(t *testing.T, base *inlineLeadBaseline, ranker retrieval.Ranker, router retrieval.ProfileRouter) {
		t.Helper()
		svc := retrieval.Service{Routing: spaceRouting{"corpus": gen}, Projection: proj, Ranker: ranker, ProfilesRouter: router, Hydrator: content.Hydrator{Baseline: base, Blobs: richBlobs{}}}
		if _, err := svc.Search(context.Background(), searchScope, retrieval.Request{Query: "harbour", CorpusIDs: []string{"corpus"}, Profile: "default", Mode: "lexical", Limit: 5}); err != nil {
			t.Fatalf("Search: %v", err)
		}
	}

	t.Run("inline lead", func(t *testing.T) {
		base := &inlineLeadBaseline{richBaseline: &richBaseline{}}
		ranker := &richRanker{id: "example.rich", apiRange: ">=0.21.0 <0.22.0", includeLead: true, maxCand: 250, reqK: 200}
		search(t, base, ranker, nil)
		if base.leadCalls != 0 || base.hydrations != 2 || base.leadHydrated != 0 || base.leadAsked != 2 {
			t.Fatalf("LeadSegments calls %d, hydrations %d, lead hydrations %d, leads asked %d; want 0, one lookup and its recheck, 0, 2", base.leadCalls, base.hydrations, base.leadHydrated, base.leadAsked)
		}
		deep, legacy := ranker.served[0].Candidates[0], ranker.served[0].Candidates[1]
		if deep.LeadPassage != richLeadText || legacy.LeadPassage != "" {
			t.Fatalf("lead passages = %q, %q; want %q, none", deep.LeadPassage, legacy.LeadPassage, richLeadText)
		}
	})

	t.Run("no other lead", func(t *testing.T) {
		base := &inlineLeadBaseline{richBaseline: &richBaseline{}, noLead: true}
		ranker := &richRanker{id: "example.rich", apiRange: ">=0.21.0 <0.22.0", includeLead: true}
		search(t, base, ranker, nil)
		if base.leadCalls != 0 || base.hydrations != 2 || base.leadHydrated != 0 {
			t.Fatalf("LeadSegments calls %d, hydrations %d, lead hydrations %d; want 0, one lookup and its recheck, 0", base.leadCalls, base.hydrations, base.leadHydrated)
		}
		if got := ranker.served[0].Candidates[0].LeadPassage; got != "" {
			t.Fatalf("lead passage %q for a segmentation without another lead", got)
		}
	})

	t.Run("without include_lead", func(t *testing.T) {
		base := &inlineLeadBaseline{richBaseline: &richBaseline{}}
		ranker := &richRanker{id: "example.rich", apiRange: ">=0.21.0 <0.22.0"}
		search(t, base, ranker, nil)
		if base.leadCalls != 0 || base.leadAsked != 0 || ranker.served[0].Candidates[0].LeadPassage != "" {
			t.Fatalf("leads resolved without include_lead: calls %d, asked %d, %+v", base.leadCalls, base.leadAsked, ranker.served[0].Candidates[0])
		}
	})

	t.Run("composed profile", func(t *testing.T) {
		base := &inlineLeadBaseline{richBaseline: &richBaseline{}}
		inner := &richRanker{id: "inner.retrieve", apiRange: ">=0.20.0 <0.21.0"}
		outer := &richRanker{id: "outer.rerank", apiRange: ">=0.21.0 <0.22.0", primitive: plugins.PrimitiveProfile, includeLead: true,
			requires: []plugins.Requirement{{Plugin: "inner.retrieve", Version: ">=0.1.0 <2.0.0", Profiles: []string{"default"}}}}
		search(t, base, outer, staticRouter{rankers: map[string]retrieval.Ranker{"default": outer, "inner.retrieve/default": inner}})
		if base.leadCalls != 1 || base.leadHydrated == 0 {
			t.Fatalf("LeadSegments calls %d, lead hydrations %d for inner hits hydrated without leads; want 1 and the lead hydrated", base.leadCalls, base.leadHydrated)
		}
		if got := outer.served[0].Candidates[0].LeadPassage; got != richLeadText {
			t.Fatalf("composed lead passage %q, want %q", got, richLeadText)
		}
	})
}

type leadReplayProjection struct {
	spaceProjection
}

func (p leadReplayProjection) Search(_ context.Context, _ []retrieval.Route, _ corpus.Scope, q retrieval.Request) ([]content.Candidate, error) {
	return p.bySpace[q.Query], nil
}

type leadReplayRanker struct {
	*richRanker
}

func (r leadReplayRanker) Round(ctx context.Context, q plugins.SearchRequest) ([]byte, error) {
	switch q.Round {
	case 1:
		return []byte(`{"requests":[{"primitive":"bm25","query_text":"harbour","k":1},{"primitive":"bm25","query_text":"port","k":1,"include_lead":true}]}`), nil
	case 2:
		return []byte(`{"requests":[{"primitive":"bm25","query_text":"harbour","k":1,"include_lead":true}]}`), nil
	default:
		r.served = q.Served
		return []byte(`{"ranking":{"hits":[{"segment_id":"seg-deep","score":1}]}}`), nil
	}
}

// Separate passages of one segmentation share an already resolved inline
// lead. Delegated hydration must still ask the repository under live ACLs.
func TestInlineLeadReuseAcrossRounds(t *testing.T) {
	const generationID = "gen-rich"
	for _, tc := range []struct {
		name             string
		delegated        bool
		wantLeadRequests int
	}{
		{name: "unrestricted", wantLeadRequests: 1},
		{name: "delegated", delegated: true, wantLeadRequests: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			if tc.delegated {
				ctx = visibility.WithPrincipals(ctx, []string{"user:reader"})
			}
			base := &inlineLeadBaseline{richBaseline: &richBaseline{}}
			ranker := leadReplayRanker{&richRanker{id: "example.rich", apiRange: ">=0.21.0 <0.22.0"}}
			proj := leadReplayProjection{spaceProjection{bySpace: map[string][]content.Candidate{
				"harbour": {{SegmentID: "seg-deep", GenerationID: generationID, Score: 0.9}},
				"port":    {{SegmentID: "seg-deep-next", GenerationID: generationID, Score: 0.5}},
			}}}
			svc := retrieval.Service{
				Routing:    spaceRouting{"corpus": {ID: generationID, Collection: "Shared", ProfileVersion: retrieval.ProfileVersion, SpaceID: "space"}},
				Projection: &proj, Ranker: ranker, Hydrator: content.Hydrator{Baseline: base, Blobs: richBlobs{}},
			}
			result, err := svc.Search(ctx, searchScope, retrieval.Request{Query: "harbour", CorpusIDs: []string{"corpus"}, Profile: "default", Mode: "lexical", Limit: 2})
			if err != nil || len(result.Hits) != 1 || result.Hits[0].Segment.ID != "seg-deep" {
				t.Fatalf("Search hits %v, error %v", result.Hits, err)
			}
			var leads []string
			for _, request := range ranker.served {
				for _, candidate := range request.Candidates {
					leads = append(leads, candidate.LeadPassage)
				}
			}
			if !slices.Equal(leads, []string{"", richLeadText, richLeadText}) {
				t.Fatalf("transcript leads %q, want a lead only on the two opt-in legs", leads)
			}
			// This counts full hydration requests and their fallback rechecks.
			if got := base.leadAsked; got != 2*tc.wantLeadRequests || base.leadCalls != 0 {
				t.Fatalf("inline lead requests %d, locator calls %d, want %d and 0", got, base.leadCalls, 2*tc.wantLeadRequests)
			}
		})
	}
}

// leadCopyProjection is a LeadPassageProjection recording what it was asked.
type leadCopyProjection struct {
	*spaceProjection
	routes []retrieval.Route
	org    string
	leads  []content.LeadPassage
}

func (p *leadCopyProjection) ReadLeadPassages(_ context.Context, routes []retrieval.Route, org string, leads []content.LeadPassage) (map[int]string, error) {
	p.routes, p.org, p.leads = routes, org, leads
	return map[int]string{0: richLeadText}, nil
}

// leadCopyBaseline asks the lead copy reader its lookup receives, if any.
type leadCopyBaseline struct {
	*inlineLeadBaseline
	readers int
	copies  map[int]string
}

func (b *leadCopyBaseline) Hydrate(ctx context.Context, scope corpus.Scope, cs []content.Candidate) (map[int]content.Located, error) {
	if read := content.LeadPassagesFrom(ctx); read != nil {
		b.readers++
		var err error
		if b.copies, err = read(ctx, []content.LeadPassage{{CorpusID: "corpus", GenerationID: "gen-rich", VersionID: "v", SegmentID: "seg-lead"}}); err != nil {
			return nil, err
		}
	}
	return b.inlineLeadBaseline.Hydrate(ctx, scope, cs)
}

// A search asking for leads lets its LeadHydrator read projected lead
// copies, only within the search's own routes and Organization.
func TestInlineLeadsReadProjectedCopiesWithinRoutes(t *testing.T) {
	gen := content.Generation{ID: "gen-rich", Collection: "Shared", ProfileVersion: retrieval.ProfileVersion, SpaceID: "core.ingest.e5-small@1"}
	for _, includeLead := range []bool{true, false} {
		proj := &leadCopyProjection{spaceProjection: &spaceProjection{bySpace: map[string][]content.Candidate{"": {
			{SegmentID: "seg-deep", GenerationID: gen.ID, Score: 0.9},
		}}}}
		base := &leadCopyBaseline{inlineLeadBaseline: &inlineLeadBaseline{richBaseline: &richBaseline{}}}
		ranker := &richRanker{id: "example.rich", apiRange: ">=0.21.0 <0.22.0", includeLead: includeLead}
		svc := retrieval.Service{Routing: spaceRouting{"corpus": gen}, Projection: retrieval.MetadataProjection{Projection: proj}, Ranker: ranker,
			Hydrator: content.Hydrator{Baseline: base, Blobs: richBlobs{}}}
		if _, err := svc.Search(context.Background(), searchScope, retrieval.Request{Query: "harbour", CorpusIDs: []string{"corpus"}, Profile: "default", Mode: "lexical", Limit: 5}); err != nil {
			t.Fatalf("Search: %v", err)
		}
		if !includeLead {
			if base.readers != 0 || proj.leads != nil {
				t.Fatalf("lead copies read without include_lead: %d readers, %+v", base.readers, proj.leads)
			}
			continue
		}
		wantRoutes := []retrieval.Route{{CorpusID: "corpus", Generation: gen}}
		if base.readers == 0 || proj.org != searchScope.Organization || !reflect.DeepEqual(proj.routes, wantRoutes) ||
			len(proj.leads) != 1 || proj.leads[0].SegmentID != "seg-lead" || base.copies[0] != richLeadText {
			t.Fatalf("readers %d, org %q, routes %+v, leads %+v, copies %v", base.readers, proj.org, proj.routes, proj.leads, base.copies)
		}
	}
}

// A projection without lead copies leaves every lead to canonical storage.
func TestMetadataProjectionWithoutLeadCopies(t *testing.T) {
	got, err := retrieval.MetadataProjection{Projection: &spaceProjection{}}.ReadLeadPassages(context.Background(), nil, "org",
		[]content.LeadPassage{{SegmentID: "seg-lead"}})
	if err != nil || len(got) != 0 {
		t.Fatalf("lead copies = %v, %v; want none", got, err)
	}
}
