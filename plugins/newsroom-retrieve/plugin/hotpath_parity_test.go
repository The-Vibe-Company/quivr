package plugin

import (
	"fmt"
	"math"
	"reflect"
	"sync"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// TestHotpathConcurrentDedupParity protects the best-score, earliest-position
// contract and shows concurrent reads of one candidate slice stay stable under
// -race.
func TestHotpathConcurrentDedupParity(t *testing.T) {
	cands := []quivrplugin.Candidate{
		{RecordID: "a", SegmentID: "a0", Score: 0.25},
		{RecordID: "b", SegmentID: "b0", Score: 0.75},
		{RecordID: "a", SegmentID: "a1", Score: 0.50},
		{RecordID: "c", SegmentID: "c0", Score: 0.75},
		{RecordID: "b", SegmentID: "b1", Score: 0.75},
	}
	want := []quivrplugin.Candidate{cands[1], cands[3], cands[2]}
	if got := dedupByRecord(cands); !reflect.DeepEqual(got, want) {
		t.Fatalf("serial dedup = %#v, want %#v", got, want)
	}
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for range 20 {
				if got := dedupByRecord(cands); !reflect.DeepEqual(got, want) {
					t.Errorf("concurrent dedup output differs")
					return
				}
			}
		})
	}
	wg.Wait()
}

func TestDedupByRecordPutsNaNLast(t *testing.T) {
	cands := []quivrplugin.Candidate{
		{RecordID: "nan", SegmentID: "s0", Score: math.NaN()},
		{RecordID: "low", SegmentID: "s1", Score: 0.1},
		{RecordID: "high", SegmentID: "s2", Score: 0.9},
	}
	got := dedupByRecord(cands)
	if len(got) != 3 {
		t.Fatalf("dedup returned %d records, want 3", len(got))
	}
	for i, want := range []string{"high", "low", "nan"} {
		if got[i].RecordID != want {
			t.Fatalf("candidate %d = %q, want %q", i, got[i].RecordID, want)
		}
	}
}

func BenchmarkHotpathDedupByRecord(b *testing.B) {
	cands := make([]quivrplugin.Candidate, 200)
	for i := range cands {
		cands[i] = quivrplugin.Candidate{
			RecordID:  fmt.Sprintf("rec_%03d", i%80),
			SegmentID: fmt.Sprintf("seg_%04d", i),
			Score:     float64(i%8) * 0.125,
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		_ = dedupByRecord(cands)
	}
}
