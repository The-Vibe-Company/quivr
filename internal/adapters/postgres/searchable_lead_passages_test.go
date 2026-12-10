package postgres

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

// leadPassagesFixture is three verified hits: two passages of one Version
// sharing a lead, and a passage of another Version.
func leadPassagesFixture() (map[int]content.Located, []pendingLead, []content.LeadPassage) {
	hit := func(version, segment string) content.Located {
		return content.Located{VerifiedText: true, Hydrated: content.Hydrated{
			CorpusID: "corpus", GenerationID: "generation", VersionID: version,
			Segment: content.Segment{ID: segment, Text: segment + " text"},
		}}
	}
	out := map[int]content.Located{0: hit("v1", "s1"), 2: hit("v1", "s2"), 3: hit("v2", "s3")}
	pending := []pendingLead{
		{at: 0, id: "lead1", digest: content.Hash([]byte("lead one"))},
		{at: 2, id: "lead1", digest: content.Hash([]byte("lead one"))},
		{at: 3, id: "lead2", digest: content.Hash([]byte("lead two"))},
	}
	requests := []content.LeadPassage{
		{CorpusID: "corpus", GenerationID: "generation", VersionID: "v1", SegmentID: "lead1"},
		{CorpusID: "corpus", GenerationID: "generation", VersionID: "v1", SegmentID: "lead1"},
		{CorpusID: "corpus", GenerationID: "generation", VersionID: "v2", SegmentID: "lead2"},
	}
	return out, pending, requests
}

func TestProjectedLeadsVerifiesEachCopyAgainstItsFencedDigest(t *testing.T) {
	for _, tc := range []struct {
		name string
		// texts and err answer the reader; nil reader when noReader.
		noReader bool
		texts    map[int]string
		err      error
		// want lists the hits left to the canonical lead read, in order.
		want      []int
		wantLeads map[int]string
	}{
		{name: "no reader", noReader: true, want: []int{0, 2, 3}},
		{
			name:      "matching copies replace every canonical read",
			texts:     map[int]string{0: "lead one", 1: "lead one", 2: "lead two"},
			want:      []int{},
			wantLeads: map[int]string{0: "lead one", 2: "lead one", 3: "lead two"},
		},
		{
			name:      "a tampered copy falls back alone",
			texts:     map[int]string{0: "lead one", 1: "lead one", 2: "lead two, forged"},
			want:      []int{3},
			wantLeads: map[int]string{0: "lead one", 2: "lead one"},
		},
		{
			name:      "a truncated copy falls back alone",
			texts:     map[int]string{0: "lead on", 1: "lead one", 2: "lead two"},
			want:      []int{0},
			wantLeads: map[int]string{2: "lead one", 3: "lead two"},
		},
		{
			name:      "a missing copy falls back alone",
			texts:     map[int]string{0: "lead one", 1: "lead one"},
			want:      []int{3},
			wantLeads: map[int]string{0: "lead one", 2: "lead one"},
		},
		{
			name:  "a failed read falls back entirely",
			texts: map[int]string{0: "lead one", 1: "lead one", 2: "lead two"},
			err:   errors.New("projection unavailable"),
			want:  []int{0, 2, 3},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, pending, wantRequests := leadPassagesFixture()
			ctx := t.Context()
			var calls int
			if !tc.noReader {
				ctx = content.WithLeadPassages(ctx, func(_ context.Context, requests []content.LeadPassage) (map[int]string, error) {
					calls++
					if !reflect.DeepEqual(requests, wantRequests) {
						t.Errorf("requests = %+v, want %+v", requests, wantRequests)
					}
					return tc.texts, tc.err
				})
			}
			got := projectedLeads(ctx, out, pending)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("canonical leads = %v, want %v", got, tc.want)
			}
			if wantCalls := map[bool]int{true: 0, false: 1}[tc.noReader]; calls != wantCalls {
				t.Fatalf("reader called %d times, want %d", calls, wantCalls)
			}
			for i, l := range out {
				want, ok := tc.wantLeads[i]
				if !ok {
					if l.Lead != nil {
						t.Fatalf("hit %d got an unverified lead %+v", i, l.Lead)
					}
					continue
				}
				lead := l.Lead
				if lead == nil || !lead.VerifiedText || lead.Segment.Text != want || lead.Segment.ID != pending[pendingIndex(pending, i)].id ||
					lead.Blob != (content.Blob{}) || lead.VersionID != "" {
					t.Fatalf("hit %d lead = %+v, want verified %q", i, lead, want)
				}
			}
			// Passages of one Version share their lead, as canonical leads do.
			if l0, l2 := out[0].Lead, out[2].Lead; l0 != nil && l2 != nil && l0 != l2 {
				t.Fatal("hits of one lead do not share it")
			}
		})
	}
}

// A hit whose segmentation has no other lead, or whose lead has no fenced
// digest, has nothing a copy could be checked against: it is not asked for.
func TestProjectedLeadsAsksOnlyForDigestedLeads(t *testing.T) {
	out, _, _ := leadPassagesFixture()
	pending := []pendingLead{{at: 0}, {at: 2, id: "lead1"}, {at: 3, digest: content.Hash([]byte("x"))}}
	ctx := content.WithLeadPassages(t.Context(), func(context.Context, []content.LeadPassage) (map[int]string, error) {
		t.Fatal("reader called without a digested lead")
		return nil, nil
	})
	if got := projectedLeads(ctx, out, pending); !reflect.DeepEqual(got, []int{0, 2, 3}) {
		t.Fatalf("canonical leads = %v", got)
	}
}

func pendingIndex(pending []pendingLead, at int) int {
	for k, p := range pending {
		if p.at == at {
			return k
		}
	}
	return -1
}
