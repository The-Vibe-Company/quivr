package content_test

import (
	"context"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

func TestLeadPassagesTravelWithTheContext(t *testing.T) {
	if content.LeadPassagesFrom(t.Context()) != nil {
		t.Fatal("a plain context carries a lead copy reader")
	}
	var asked []content.LeadPassage
	ctx := content.WithLeadPassages(t.Context(), func(_ context.Context, leads []content.LeadPassage) (map[int]string, error) {
		asked = leads
		return map[int]string{0: "lead"}, nil
	})
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	read := content.LeadPassagesFrom(child)
	if read == nil {
		t.Fatal("derived context lost its lead copy reader")
	}
	want := content.LeadPassage{CorpusID: "c", GenerationID: "g", VersionID: "v", SegmentID: "s"}
	if got, err := read(child, []content.LeadPassage{want}); err != nil || got[0] != "lead" || len(asked) != 1 || asked[0] != want {
		t.Fatalf("read = %v, %v; asked %+v", got, err, asked)
	}
}

// leadCopyBaseline is an atomic LeadHydrator whose hit carries a verified
// excerpt and reads its lead through the context's lead copy reader.
type leadCopyBaseline struct {
	content.BaselineRepository
	request  bool
	rechecks int
	revoked  bool
}

func (*leadCopyBaseline) HydratesLeads() bool                       { return true }
func (*leadCopyBaseline) HydrateIsAtomic(context.Context, int) bool { return true }

func (b *leadCopyBaseline) Hydrate(ctx context.Context, _ corpus.Scope, cs []content.Candidate) (map[int]content.Located, error) {
	l := content.Located{VerifiedText: true, Hydrated: content.Hydrated{
		VersionID: "v", Segment: content.Segment{ID: cs[0].SegmentID, Text: "hit", Derivation: content.SegmentDerivation{Ordinal: 1}},
	}}
	if read := content.LeadPassagesFrom(ctx); read != nil {
		var requests []content.LeadPassage
		if b.request {
			requests = []content.LeadPassage{{VersionID: "v", SegmentID: "lead"}}
		}
		texts, err := read(ctx, requests)
		if err != nil {
			return nil, err
		}
		if text, ok := texts[0]; ok {
			l.Lead = &content.Located{VerifiedText: true, Hydrated: content.Hydrated{Segment: content.Segment{ID: "lead", Text: text}}}
		}
	}
	return map[int]content.Located{0: l}, nil
}

func (b *leadCopyBaseline) RecheckHydration(_ context.Context, _ corpus.Scope, cs []content.Candidate) (map[int]bool, error) {
	b.rechecks++
	return map[int]bool{0: !b.revoked}, nil
}

// Lead copies are read after the lookup's fence: like a blob read, reading
// any makes Hydrate recheck before serving (ADR 0014).
func TestHydrateRechecksAfterReadingLeadCopies(t *testing.T) {
	scope := corpus.Scope{Organization: "org", Actions: []string{"content:read", "search:query"}, Corpora: []string{"*"}}
	cs := []content.Candidate{{SegmentID: "hit", IncludeLead: true}}
	reader := func(context.Context, []content.LeadPassage) (map[int]string, error) {
		return map[int]string{0: "lead"}, nil
	}
	for _, tc := range []struct {
		name                     string
		reader, request, revoked bool
		wantRechecks             int
		wantServed               bool
	}{
		{name: "no reader", wantRechecks: 0, wantServed: true},
		{name: "reader asked nothing", reader: true, wantRechecks: 0, wantServed: true},
		{name: "copies read", reader: true, request: true, wantRechecks: 1, wantServed: true},
		{name: "revoked while reading", reader: true, request: true, revoked: true, wantRechecks: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := &leadCopyBaseline{request: tc.request, revoked: tc.revoked}
			ctx := t.Context()
			if tc.reader {
				ctx = content.WithLeadPassages(ctx, reader)
			}
			got, err := content.Service{Baseline: base}.Hydrate(ctx, scope, cs)
			if err != nil {
				t.Fatal(err)
			}
			if base.rechecks != tc.wantRechecks {
				t.Fatalf("rechecks = %d, want %d", base.rechecks, tc.wantRechecks)
			}
			h, served := got[0]
			if served != tc.wantServed {
				t.Fatalf("served = %t, want %t", served, tc.wantServed)
			}
			if served && tc.request && (h.Lead == nil || h.Lead.Text != "lead") {
				t.Fatalf("lead = %+v, want the verified copy", h.Lead)
			}
		})
	}
}
