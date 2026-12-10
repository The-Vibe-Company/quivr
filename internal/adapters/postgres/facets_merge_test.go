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

// Owns exactness and Fagin/threshold bounds of merged snapshots: complete
// snapshots and single-valued incomplete snapshots merge exactly; multi-corpus
// incomplete non-datetime snapshots certify exact only when every top-K item
// appears in every incomplete Corpus and strictly beats unseen and outside
// upper bounds, and otherwise return a fast approximate top-K; datetime and
// truncated snapshots (< limit) are still refused.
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
			got, ok, approx := mergeSnapshots(snaps, field, dayRange{})
			if !ok || approx {
				t.Fatalf("%d empty corpora: ok=%v approx=%v, want exact merge", others, ok, approx)
			}
			if !reflect.DeepEqual(got, full[:field.Limit]) {
				t.Fatalf("%d empty corpora: got %v, want %v", others, got, full[:field.Limit])
			}
		}
	})

	t.Run("a snapshot that dropped values is never certified exact", func(t *testing.T) {
		// The same kept buckets as the exact cases above, from a field the
		// refresh could not hold in full: alone, beside empty Corpora, and
		// beside a complete Corpus that would otherwise certify them.
		dropped := incomplete
		dropped.Approximate = true
		small := snapshotField{Type: "string", Complete: true, Buckets: []rawBucket{mergeBucket("v0000", 50), mergeBucket("rare", 5)}}
		want := append([]rawBucket(nil), full[:field.Limit]...)
		for name, tc := range map[string]struct {
			snaps []facetSnapshot
			want  []rawBucket
		}{
			"alone":        {[]facetSnapshot{mergeSnap(name, dropped)}, want},
			"beside empty": {[]facetSnapshot{mergeSnap(name, empty), mergeSnap(name, dropped)}, want},
			"beside exact": {[]facetSnapshot{mergeSnap(name, dropped), mergeSnap(name, small)}, append([]rawBucket{{Value: want[0].Value, Count: want[0].Count + 50}}, want[1:]...)},
		} {
			got, ok, approx := mergeSnapshots(tc.snaps, field, dayRange{})
			if !ok || !approx || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("%s: ok=%v approx=%v got %v, want approximate %v", name, ok, approx, got, tc.want)
			}
		}
	})

	t.Run("the full kept depth merges exactly", func(t *testing.T) {
		at := field
		at.Limit = facetSnapshotValues
		got, ok, approx := mergeSnapshots([]facetSnapshot{mergeSnap(name, empty), mergeSnap(name, incomplete)}, at, dayRange{})
		if !ok || approx || !reflect.DeepEqual(got, full) {
			t.Fatalf("ok=%v approx=%v, got %d buckets, want exact %d", ok, approx, len(got), len(full))
		}
	})

	t.Run("a corpus missing the field is not empty", func(t *testing.T) {
		if _, ok, _ := mergeSnapshots([]facetSnapshot{{Fields: map[string]snapshotField{}}, mergeSnap(name, incomplete)}, field, dayRange{}); ok {
			t.Fatal("merged with a snapshot that does not hold the field")
		}
	})

	t.Run("huge incomplete and small complete corpus certify exact via Fagin bounds", func(t *testing.T) {
		// incomplete keeps v0000(2000)..v0999(1001), so tailFloor=1001.
		// small complete corpus adds 50 to v0000 and has a rare value with count 5.
		// Every top-10 item is in incomplete (UB == LB), and the 10th item
		// v0009(1991) > max(unseenUB=1001, UB(v0010)=1990, UB(rare)=5+1001=1006).
		small := snapshotField{Type: "string", Complete: true, Buckets: []rawBucket{
			mergeBucket("v0000", 50),
			mergeBucket("rare", 5),
		}}
		got, ok, approx := mergeSnapshots([]facetSnapshot{mergeSnap(name, incomplete), mergeSnap(name, small), mergeSnap(name, empty)}, field, dayRange{})
		want := append([]rawBucket(nil), full[:field.Limit]...)
		want[0].Count += 50
		if !ok || approx || !reflect.DeepEqual(got, want) {
			t.Fatalf("ok=%v approx=%v got %v, want exact %v", ok, approx, got, want)
		}
	})

	t.Run("incomplete with complete corpus returns fast approximate when an outside UB threatens top-K", func(t *testing.T) {
		// rare has LB=995 in complete corpus and is absent from incomplete (tailFloor=1001),
		// so UB(rare)=1996 >= LB(v0009)=1991: cannot certify exact, must mark approx=true.
		threatening := snapshotField{Type: "string", Complete: true, Buckets: []rawBucket{
			mergeBucket("v0000", 50),
			mergeBucket("rare", 995),
		}}
		got, ok, approx := mergeSnapshots([]facetSnapshot{mergeSnap(name, incomplete), mergeSnap(name, threatening)}, field, dayRange{})
		want := append([]rawBucket(nil), full[:field.Limit]...)
		want[0].Count += 50
		if !ok || !approx || !reflect.DeepEqual(got, want) {
			t.Fatalf("ok=%v approx=%v got %v, want approximate %v", ok, approx, got, want)
		}
	})

	t.Run("incomplete with complete corpus returns fast approximate when a top-K item is missing from incomplete", func(t *testing.T) {
		// "omitted" leads with LB=5000 but was omitted by incomplete (tailFloor=1001),
		// so its true count is in [5000, 6001] (UB != LB): must serve fast with approx=true.
		other := snapshotField{Type: "string", Complete: true, Buckets: []rawBucket{mergeBucket("omitted", 5000)}}
		got, ok, approx := mergeSnapshots([]facetSnapshot{mergeSnap(name, incomplete), mergeSnap(name, other), mergeSnap(name, empty)}, field, dayRange{})
		want := append([]rawBucket{mergeBucket("omitted", 5000)}, full[:field.Limit-1]...)
		if !ok || !approx || !reflect.DeepEqual(got, want) {
			t.Fatalf("ok=%v approx=%v got %v, want approximate %v", ok, approx, got, want)
		}
	})

	t.Run("two overlapping incomplete corpora certify exact when top-K beats unseen and outside UBs", func(t *testing.T) {
		// Each has v0000(2000)..v0999(1001), tailFloor=1001 -> unseenUB=2002.
		// All top-10 items appear in both corpora (exact counts 4000..3982), and
		// 3982 > max(unseenUB=2002, UB(v0010)=3980).
		got, ok, approx := mergeSnapshots([]facetSnapshot{mergeSnap(name, incomplete), mergeSnap(name, incomplete)}, field, dayRange{})
		want := make([]rawBucket, field.Limit)
		for i := range want {
			want[i] = rawBucket{Value: full[i].Value, Count: full[i].Count * 2}
		}
		if !ok || approx || !reflect.DeepEqual(got, want) {
			t.Fatalf("ok=%v approx=%v got %v, want exact %v", ok, approx, got, want)
		}
	})

	t.Run("two overlapping incomplete corpora serve fast approximate when tail bounds overlap", func(t *testing.T) {
		// Corpus A keeps v0000(1100)..v0999(101), tailFloor=101.
		// Corpus B keeps v0000(1050), v0001(1049), ..., plus corpus-specific values
		// so some top-10 items are missing from one corpus and unseenUB overlaps.
		bucketsA := make([]rawBucket, facetSnapshotValues)
		bucketsB := make([]rawBucket, facetSnapshotValues)
		for i := range facetSnapshotValues {
			bucketsA[i] = mergeBucket(fmt.Sprintf("a%04d", i), int64(facetSnapshotValues+100-i))
			bucketsB[i] = mergeBucket(fmt.Sprintf("b%04d", i), int64(facetSnapshotValues+50-i))
		}
		// Shared top values appear in both corpora and get exact summed counts.
		bucketsA[0] = mergeBucket("shared-top", 5000)
		bucketsB[0] = mergeBucket("shared-top", 4000)
		bucketsA[1] = mergeBucket("shared-second", 3000)
		bucketsB[1] = mergeBucket("shared-second", 2500)
		snapA := mergeSnap(name, snapshotField{Type: "string", Complete: false, Buckets: bucketsA})
		snapB := mergeSnap(name, snapshotField{Type: "string", Complete: false, Buckets: bucketsB})

		got, ok, approx := mergeSnapshots([]facetSnapshot{snapA, snapB}, field, dayRange{})
		if !ok || !approx {
			t.Fatalf("ok=%v approx=%v, want fast approximate merge", ok, approx)
		}
		if len(got) != field.Limit {
			t.Fatalf("len=%d, want %d", len(got), field.Limit)
		}
		if !reflect.DeepEqual(got[0], mergeBucket("shared-top", 9000)) || !reflect.DeepEqual(got[1], mergeBucket("shared-second", 5500)) {
			t.Fatalf("top overlapping buckets = %v, want shared-top(9000), shared-second(5500)", got[:2])
		}
	})

	t.Run("exact cutoff tie with maxOutsideUB is conservatively marked approximate", func(t *testing.T) {
		// Limit=2; v0000(2000), v0001(1999) are in incomplete (tailFloor=1001).
		// Complete corpus has "tie-outside" with count 998 -> UB=998+1001=1999 == LB(v0001).
		tight := content.FacetField{Field: name, Type: "string", Limit: 2}
		other := snapshotField{Type: "string", Complete: true, Buckets: []rawBucket{mergeBucket("tie-outside", 998)}}
		got, ok, approx := mergeSnapshots([]facetSnapshot{mergeSnap(name, incomplete), mergeSnap(name, other)}, tight, dayRange{})
		if !ok || !approx || !reflect.DeepEqual(got, full[:2]) {
			t.Fatalf("boundary tie: ok=%v approx=%v got %v, want approx=true %v", ok, approx, got, full[:2])
		}
		// One less (997 -> UB=1998 < 1999) certifies exact!
		otherBelow := snapshotField{Type: "string", Complete: true, Buckets: []rawBucket{mergeBucket("tie-outside", 997)}}
		got, ok, approx = mergeSnapshots([]facetSnapshot{mergeSnap(name, incomplete), mergeSnap(name, otherBelow)}, tight, dayRange{})
		if !ok || approx || !reflect.DeepEqual(got, full[:2]) {
			t.Fatalf("strictly below boundary: ok=%v approx=%v got %v, want exact %v", ok, approx, got, full[:2])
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
			if _, ok, _ := mergeSnapshots(snaps, dated, dayRange{}); ok {
				t.Fatalf("%s: merged an incomplete date snapshot", label)
			}
		}
		complete := partial
		complete.Complete = true
		got, ok, approx := mergeSnapshots([]facetSnapshot{mergeSnap(dated.Field, complete), mergeSnap(dated.Field, none)}, dated, dayRange{})
		if !ok || approx || !reflect.DeepEqual(got, days[:2]) {
			t.Fatalf("complete dates: ok=%v approx=%v got %v, want exact %v", ok, approx, got, days[:2])
		}
	})

	t.Run("incomplete with fewer buckets than the limit is refused", func(t *testing.T) {
		short := snapshotField{Type: "string", Complete: false, Buckets: full[:5]}
		for label, snaps := range map[string][]facetSnapshot{
			"empty peer after":  {mergeSnap(name, short), mergeSnap(name, empty)},
			"empty peer before": {mergeSnap(name, empty), mergeSnap(name, short)},
		} {
			if _, ok, _ := mergeSnapshots(snaps, field, dayRange{}); ok {
				t.Fatalf("%s: merged %d kept values for a limit of %d", label, len(short.Buckets), field.Limit)
			}
		}
		// One Corpus's snapshot is still read alone as before.
		if got, ok, approx := mergeSnapshots([]facetSnapshot{mergeSnap(name, short)}, field, dayRange{}); !ok || approx || !reflect.DeepEqual(got, short.Buckets) {
			t.Fatalf("alone: ok=%v approx=%v got %v", ok, approx, got)
		}
		within := field
		within.Limit = len(short.Buckets)
		got, ok, approx := mergeSnapshots([]facetSnapshot{mergeSnap(name, short), mergeSnap(name, empty)}, within, dayRange{})
		if !ok || approx || !reflect.DeepEqual(got, short.Buckets) {
			t.Fatalf("limit within kept values: ok=%v approx=%v got %v", ok, approx, got)
		}
	})

	t.Run("complete corpora still merge and sum", func(t *testing.T) {
		a := snapshotField{Type: "string", Complete: true, Buckets: []rawBucket{mergeBucket("x", 3), mergeBucket("y", 2)}}
		b := snapshotField{Type: "string", Complete: true, Buckets: []rawBucket{mergeBucket("y", 2), mergeBucket("z", 1)}}
		got, ok, approx := mergeSnapshots([]facetSnapshot{mergeSnap(name, a), mergeSnap(name, b), mergeSnap(name, empty)}, field, dayRange{})
		want := []rawBucket{mergeBucket("y", 4), mergeBucket("x", 3), mergeBucket("z", 1)}
		if !ok || approx || !reflect.DeepEqual(got, want) {
			t.Fatalf("ok=%v approx=%v got %v, want exact %v", ok, approx, got, want)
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
		got, ok, approx := mergeSnapshots([]facetSnapshot{mergeSnap(name, a), mergeSnap(name, b)}, field, dayRange{})
		want := []rawBucket{
			mergeBucket("2026-01-01T00:00:00Z", 6),
			mergeBucket("2026-01-02T00:00:00Z", 2),
			mergeBucket("2026-01-03T00:00:00Z", 4),
		}
		if !ok || approx || !reflect.DeepEqual(got, want) {
			t.Fatalf("ok=%v approx=%v got %v, want exact %v", ok, approx, got, want)
		}
	})
}
