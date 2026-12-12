package weaviate

import (
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

func TestDenseTailPreservesSparseTextWindow(t *testing.T) {
	// A scan pinned by Version can also return passages for the same
	// Version in a second generation, whose dense hit is outside the window.
	choices := groupPassageRows([]itemRow{
		{GenerationID: "top", VersionID: "shared", SegmentID: "a"},
		{GenerationID: "tail", VersionID: "shared", SegmentID: "a"},
		{GenerationID: "tail", VersionID: "shared", SegmentID: "b"},
	}, 2)
	tail := content.Candidate{GenerationID: "tail", VersionID: "shared"}
	dense := tail
	dense.SegmentID = "c"
	key := candidateKey(tail, true)
	choices.addDenseTail([]content.Candidate{tail}, map[candidateID]content.Candidate{key: dense}, false, 2)
	pin, n := choices.textFilter(t.Context())
	if n != 2 || !protoHasContainsAny(pin.proto(), "segmentId", []string{"a", "b"}) {
		t.Fatalf("want tail text for a and b from the sparse scan, got %d rows pinned by %v", n, pin.proto())
	}
	if got := choices.rows[choices.index[key]].SegmentID; got != "c" {
		t.Fatalf("want dense fallback c if the text read is exhausted, got %q", got)
	}
}
