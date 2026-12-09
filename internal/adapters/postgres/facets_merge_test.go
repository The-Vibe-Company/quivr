package postgres

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

func mergeBucket(value string, n int64) rawBucket {
	text, _ := json.Marshal(value)
	return rawBucket{Value: text, Count: n}
}

// topBuckets is a full snapshot's kept values: n buckets with distinct,
// strictly decreasing counts.
func topBuckets(n int) []rawBucket {
	out := make([]rawBucket, n)
	for i := range out {
		out[i] = mergeBucket(fmt.Sprintf("v%04d", i), int64(2*n-i))
	}
	return out
}

func mergeSnap(field string, f snapshotField) facetSnapshot {
	return facetSnapshot{Fields: map[string]snapshotField{field: f}}
}

// Owns exactness of merged snapshots: an incomplete snapshot merges only
// when every other Corpus holds no value of the field, never for dates, and
// only when it kept at least the values asked for.
func TestFacetSnapshotMergeExactness(t *testing.T) {
	t.Parallel()
	const name = "metadata.subjects"
	full := topBuckets(facetSnapshotValues)
	incomplete := snapshotField{Type: "string", Complete: false, Buckets: full}
	empty := snapshotField{Type: "string", Complete: true, Buckets: []rawBucket{}}
	field := content.FacetField{Field: name, Type: "string", Limit: 10}

	t.Run("one incomplete and empty complete corpora merge exactly", func(t *testing.T) {
		for _, others := range []int{0, 1, 2, 5} {
			snaps := []facetSnapshot{}
			for range others {
				snaps = append(snaps, mergeSnap(name, empty))
			}
			// The incomplete Corpus is not first, so order does not matter.
			snaps = append(snaps, mergeSnap(name, incomplete))
			got, ok := mergeSnapshots(snaps, field, dayRange{})
			if !ok {
				t.Fatalf("%d empty corpora: merge refused", others)
			}
			if !reflect.DeepEqual(got, full[:field.Limit]) {
				t.Fatalf("%d empty corpora: got %v, want %v", others, got, full[:field.Limit])
			}
		}
	})

	t.Run("the full kept depth merges exactly", func(t *testing.T) {
		at := field
		at.Limit = facetSnapshotValues
		got, ok := mergeSnapshots([]facetSnapshot{mergeSnap(name, empty), mergeSnap(name, incomplete)}, at, dayRange{})
		if !ok || !reflect.DeepEqual(got, full) {
			t.Fatalf("ok=%v, got %d buckets, want all %d", ok, len(got), len(full))
		}
	})

	t.Run("a corpus missing the field is not empty", func(t *testing.T) {
		if _, ok := mergeSnapshots([]facetSnapshot{{Fields: map[string]snapshotField{}}, mergeSnap(name, incomplete)}, field, dayRange{}); ok {
			t.Fatal("merged with a snapshot that does not hold the field")
		}
	})

	t.Run("incomplete with a non-empty complete corpus is refused", func(t *testing.T) {
		// An omitted value of the incomplete Corpus could reach the top
		// once added to the other Corpus's count.
		other := snapshotField{Type: "string", Complete: true, Buckets: []rawBucket{mergeBucket("omitted", 5000)}}
		if _, ok := mergeSnapshots([]facetSnapshot{mergeSnap(name, incomplete), mergeSnap(name, other), mergeSnap(name, empty)}, field, dayRange{}); ok {
			t.Fatal("merged an incomplete snapshot with a non-empty one")
		}
	})

	t.Run("two incomplete corpora are refused", func(t *testing.T) {
		if _, ok := mergeSnapshots([]facetSnapshot{mergeSnap(name, incomplete), mergeSnap(name, incomplete)}, field, dayRange{}); ok {
			t.Fatal("merged two incomplete snapshots")
		}
	})

	t.Run("datetime stays complete only", func(t *testing.T) {
		days := make([]rawBucket, 3)
		for i := range days {
			days[i] = mergeBucket(fmt.Sprintf("2024-01-%02dT00:00:00Z", i+1), int64(10-i))
		}
		dated := content.FacetField{Field: "metadata.date", Type: "datetime", Interval: "day", Limit: 2}
		partial := snapshotField{Type: "datetime", Complete: false, Buckets: days}
		none := snapshotField{Type: "datetime", Complete: true, Buckets: []rawBucket{}}
		for label, snaps := range map[string][]facetSnapshot{
			"alone":           {mergeSnap(dated.Field, partial)},
			"with empty peer": {mergeSnap(dated.Field, partial), mergeSnap(dated.Field, none)},
		} {
			if _, ok := mergeSnapshots(snaps, dated, dayRange{}); ok {
				t.Fatalf("%s: merged an incomplete date snapshot", label)
			}
		}
		complete := partial
		complete.Complete = true
		got, ok := mergeSnapshots([]facetSnapshot{mergeSnap(dated.Field, complete), mergeSnap(dated.Field, none)}, dated, dayRange{})
		if !ok || !reflect.DeepEqual(got, days[:2]) {
			t.Fatalf("complete dates: ok=%v got %v, want %v", ok, got, days[:2])
		}
	})

	t.Run("incomplete with fewer buckets than the limit is refused", func(t *testing.T) {
		short := snapshotField{Type: "string", Complete: false, Buckets: full[:5]}
		for label, snaps := range map[string][]facetSnapshot{
			"empty peer after":  {mergeSnap(name, short), mergeSnap(name, empty)},
			"empty peer before": {mergeSnap(name, empty), mergeSnap(name, short)},
		} {
			if _, ok := mergeSnapshots(snaps, field, dayRange{}); ok {
				t.Fatalf("%s: merged %d kept values for a limit of %d", label, len(short.Buckets), field.Limit)
			}
		}
		// One Corpus's snapshot is still read alone as before.
		if got, ok := mergeSnapshots([]facetSnapshot{mergeSnap(name, short)}, field, dayRange{}); !ok || !reflect.DeepEqual(got, short.Buckets) {
			t.Fatalf("alone: ok=%v got %v", ok, got)
		}
		within := field
		within.Limit = len(short.Buckets)
		got, ok := mergeSnapshots([]facetSnapshot{mergeSnap(name, short), mergeSnap(name, empty)}, within, dayRange{})
		if !ok || !reflect.DeepEqual(got, short.Buckets) {
			t.Fatalf("limit within kept values: ok=%v got %v", ok, got)
		}
	})

	t.Run("complete corpora still merge and sum", func(t *testing.T) {
		a := snapshotField{Type: "string", Complete: true, Buckets: []rawBucket{mergeBucket("x", 3), mergeBucket("y", 2)}}
		b := snapshotField{Type: "string", Complete: true, Buckets: []rawBucket{mergeBucket("y", 2), mergeBucket("z", 1)}}
		got, ok := mergeSnapshots([]facetSnapshot{mergeSnap(name, a), mergeSnap(name, b), mergeSnap(name, empty)}, field, dayRange{})
		want := []rawBucket{mergeBucket("y", 4), mergeBucket("x", 3), mergeBucket("z", 1)}
		if !ok || !reflect.DeepEqual(got, want) {
			t.Fatalf("ok=%v got %v, want %v", ok, got, want)
		}
	})
}
