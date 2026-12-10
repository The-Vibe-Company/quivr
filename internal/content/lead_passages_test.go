package content_test

import (
	"context"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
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
