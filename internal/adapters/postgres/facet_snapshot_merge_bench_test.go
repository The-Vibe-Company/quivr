package postgres

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

// benchmarkSnapshotDatetime builds the routed Corpora's snapshots of one date
// field: each keeps the same span of UTC days, as a nightly refresh does.
func benchmarkSnapshotDatetime(corpora, days int) []facetSnapshot {
	base := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	snapshots := make([]facetSnapshot, corpora)
	for c := range snapshots {
		buckets := make([]rawBucket, days)
		for d := range days {
			text, _ := json.Marshal(base.AddDate(0, 0, d).Format("2006-01-02T15:04:05Z"))
			buckets[d] = rawBucket{Value: text, Count: int64(days - d + c)}
		}
		snapshots[c] = mergeSnap("metadata.published_at", snapshotField{Type: "datetime", Complete: true, Buckets: buckets})
	}
	return snapshots
}

// BenchmarkMergeSnapshotsDatetime measures the request-path merge of a timeline
// histogram across several Corpora. Day, month and year intervals walk the same
// stored day buckets; day keeps canonical text while the others truncate.
func BenchmarkMergeSnapshotsDatetime(b *testing.B) {
	snapshots := benchmarkSnapshotDatetime(8, 1000)
	for _, interval := range []string{"day", "month", "year"} {
		b.Run(interval, func(b *testing.B) {
			field := content.FacetField{Field: "metadata.published_at", Type: "datetime", Interval: interval, Limit: 30}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if _, ok, _ := mergeSnapshots(snapshots, field, dayRange{}); !ok {
					b.Fatal("merge refused")
				}
			}
		})
	}
}

// BenchmarkMergeSnapshotsString measures the same merge for a sidebar value
// field whose snapshots keep every value.
func BenchmarkMergeSnapshotsString(b *testing.B) {
	const (
		corpora = 8
		values  = 1000
	)
	snapshots := make([]facetSnapshot, corpora)
	for c := range snapshots {
		buckets := make([]rawBucket, values)
		for i := range buckets {
			text, _ := json.Marshal(fmt.Sprintf("subject-%04d", (i*7+c)%values))
			buckets[i] = rawBucket{Value: text, Count: int64(values - i + c)}
		}
		snapshots[c] = mergeSnap("metadata.subjects", snapshotField{Type: "string", Complete: true, Buckets: buckets})
	}
	field := content.FacetField{Field: "metadata.subjects", Type: "string", Limit: 50}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, ok, _ := mergeSnapshots(snapshots, field, dayRange{}); !ok {
			b.Fatal("merge refused")
		}
	}
}

// BenchmarkMergeSnapshotsStringIncomplete measures multi-corpus Fagin/threshold
// merging across bounded top-1000 snapshots (e.g. Explorer metadata.subjects).
func BenchmarkMergeSnapshotsStringIncomplete(b *testing.B) {
	const (
		corpora = 8
		values  = facetSnapshotValues
	)
	snapshots := make([]facetSnapshot, corpora)
	for c := range snapshots {
		buckets := make([]rawBucket, values)
		for i := range buckets {
			text, _ := json.Marshal(fmt.Sprintf("subject-%04d", (i*7+c)%values))
			buckets[i] = rawBucket{Value: text, Count: int64(values - i + c)}
		}
		snapshots[c] = mergeSnap("metadata.subjects", snapshotField{Type: "string", Complete: false, Buckets: buckets})
	}
	field := content.FacetField{Field: "metadata.subjects", Type: "string", Limit: 50}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, ok, _ := mergeSnapshots(snapshots, field, dayRange{}); !ok {
			b.Fatal("merge refused")
		}
	}
}
