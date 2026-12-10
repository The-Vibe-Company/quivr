package postgres

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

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

// Owns the day-bucket-to-period mapping used when merging stored snapshots:
// canonical day text stays verbatim, other instants re-encode through the
// same fixed formatter the live aggregation uses, month and year truncate,
// windows drop whole days outside them, and malformed values refuse the merge.
func TestFacetSnapshotMergeDatePeriods(t *testing.T) {
	t.Parallel()
	const name = "metadata.published_at"

	t.Run("canonical day text is kept verbatim", func(t *testing.T) {
		for _, day := range []string{
			`"2026-01-01T00:00:00Z"`,
			`"2026-02-01T12:34:56Z"`,
			`"2024-02-29T00:00:00Z"`,
			`"0001-01-01T00:00:00Z"`,
			`"9999-12-31T23:59:59Z"`,
		} {
			if got, ok := period(json.RawMessage(day), "day", dayRange{}); !ok || got != day {
				t.Fatalf("day %s: got %q ok=%v, want verbatim", day, got, ok)
			}
		}
	})

	t.Run("non-canonical instants re-encode through the fixed formatter", func(t *testing.T) {
		for raw, want := range map[string]string{
			`"2026-02-01T01:00:00+02:00"`: `"2026-02-01T01:00:00Z"`,
			`"2026-02-01T00:00:00.123Z"`:  `"2026-02-01T00:00:00Z"`,
			`"2026-02-01T00:00:00\u005A"`: `"2026-02-01T00:00:00Z"`,
		} {
			if got, ok := period(json.RawMessage(raw), "day", dayRange{}); !ok || got != want {
				t.Fatalf("raw %s: got %q ok=%v, want %q", raw, got, ok, want)
			}
		}
	})

	t.Run("month and year truncate", func(t *testing.T) {
		for _, tc := range []struct{ interval, want string }{
			{"month", `"2026-02-01T00:00:00Z"`},
			{"year", `"2026-01-01T00:00:00Z"`},
		} {
			if got, ok := period(json.RawMessage(`"2026-02-15T13:45:00Z"`), tc.interval, dayRange{}); !ok || got != tc.want {
				t.Fatalf("%s: got %q ok=%v, want %q", tc.interval, got, ok, tc.want)
			}
		}
	})

	t.Run("window drops whole days outside it", func(t *testing.T) {
		days := dayRange{
			from: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
			to:   time.Date(2026, 2, 28, 0, 0, 0, 0, time.UTC),
		}
		for raw, want := range map[string]string{
			`"2026-01-31T00:00:00Z"`: "",
			`"2026-02-01T00:00:00Z"`: `"2026-02-01T00:00:00Z"`,
			`"2026-02-28T00:00:00Z"`: `"2026-02-28T00:00:00Z"`,
			`"2026-03-01T00:00:00Z"`: "",
		} {
			if got, ok := period(json.RawMessage(raw), "day", days); !ok || got != want {
				t.Fatalf("%s: got %q ok=%v, want %q", raw, got, ok, want)
			}
		}
	})

	t.Run("malformed values refuse the merge", func(t *testing.T) {
		for _, raw := range []string{
			`"not-a-date"`,
			`123`,
			`null`,
			`"2026-02-30T00:00:00Z"`,
			`"2025-02-29T00:00:00Z"`,
			`"2026-01-01"T00:00:00Z"`,
			`"2026-01-01","2026-01-02"`,
		} {
			if got, ok := period(json.RawMessage(raw), "day", dayRange{}); ok {
				t.Fatalf("raw %s: got %q ok=true, want refusal", raw, got)
			}
		}
	})

	t.Run("day merge keeps text and sums corpora chronologically", func(t *testing.T) {
		field := content.FacetField{Field: name, Type: "datetime", Interval: "day", Limit: 10}
		a := snapshotField{Type: "datetime", Complete: true, Buckets: []rawBucket{
			mergeBucket("2026-01-02T00:00:00Z", 2),
			mergeBucket("2026-01-01T00:00:00Z", 5),
		}}
		b := snapshotField{Type: "datetime", Complete: true, Buckets: []rawBucket{
			mergeBucket("2026-01-01T00:00:00Z", 1),
			mergeBucket("2026-01-03T00:00:00Z", 4),
		}}
		got, ok := mergeSnapshots([]facetSnapshot{mergeSnap(name, a), mergeSnap(name, b)}, field, dayRange{})
		want := []rawBucket{
			mergeBucket("2026-01-01T00:00:00Z", 6),
			mergeBucket("2026-01-02T00:00:00Z", 2),
			mergeBucket("2026-01-03T00:00:00Z", 4),
		}
		if !ok || !reflect.DeepEqual(got, want) {
			t.Fatalf("ok=%v got %v, want %v", ok, got, want)
		}
	})
}
