package content_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

// bigBlobText builds a deterministic ~size-byte canonical Part of prose. The
// unicode variant is mostly ASCII with a 2-, 3- or 4-byte code point every few
// words, as accented or mixed-script text is, so rune and byte offsets
// diverge throughout the blob.
func bigBlobText(blob, size int, unicode bool) string {
	words := []string{"canonical", "immutable", "hydration", "passage", "segment", "retrieval", "search", "engine"}
	accented := []string{"naïve", "第二段", "🌌", "façade"}
	var b strings.Builder
	b.Grow(size + 32)
	for i := 0; b.Len() < size; i++ {
		if unicode && i%8 == 3 {
			b.WriteString(accented[(i/8+blob)%len(accented)])
		} else {
			b.WriteString(words[(i*7+blob)%len(words)])
		}
		b.WriteByte(' ')
	}
	return b.String()
}

// BenchmarkHydrateBigBlobs hydrates a 50-candidate page cut from ten ~200 KB
// cached Parts, five 1000 code-point excerpts per Part spread through it, so
// warm hydration cost is dominated by locating code points in large blobs.
func BenchmarkHydrateBigBlobs(b *testing.B) {
	const numBlobs, blobBytes, perBlob, excerptRunes = 10, 200 << 10, 5, 1000
	for _, variant := range []struct {
		name    string
		unicode bool
	}{{"ascii", false}, {"unicode", true}} {
		b.Run(variant.name, func(b *testing.B) {
			blobs := &fixtureBlobStore{data: map[string][]byte{}}
			repo := &fixtureHydrationRepo{located: map[string]content.Located{}, withdrawn: map[string]bool{}, deniedOrg: map[string]bool{}}
			var candidates []content.Candidate
			for n := range numBlobs {
				text := bigBlobText(n, blobBytes, variant.unicode)
				runes := []rune(text)
				blob := content.Blob{Key: fmt.Sprintf("org/sha256/big-%d", n), SHA256: content.Hash([]byte(text)), Size: int64(len(text))}
				blobs.data[blob.Key] = []byte(text)
				for k := range perBlob {
					start := k * (len(runes) - excerptRunes) / (perBlob - 1)
					end := start + excerptRunes
					id := fmt.Sprintf("big-%d-%d", n, k)
					candidates = append(candidates, content.Candidate{SegmentID: id, GenerationID: "gen-1"})
					repo.located[id] = content.Located{
						Hydrated: content.Hydrated{
							RecordID:   fmt.Sprintf("rec-%d", n),
							VersionID:  fmt.Sprintf("ver-%d", n),
							TextSHA256: content.Hash([]byte(string(runes[start:end]))),
							Segment:    content.Segment{ID: id, PartKey: "body", Start: start, End: end},
						},
						Blob: blob,
					}
				}
			}
			scope := corpus.Scope{Organization: "bench-org", Actions: []string{"content:read", "search:query"}, Corpora: []string{"*"}}
			svc := content.Service{Baseline: repo, Blobs: blobs, BlobCache: content.NewHydrationBlobCache(content.DefaultHydrationBlobCacheBytes)}
			ctx := context.Background()
			if _, err := svc.Hydrate(ctx, scope, candidates); err != nil {
				b.Fatal(err)
			}
			readsAfterWarm := blobs.reads.Load()
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				got, err := svc.Hydrate(ctx, scope, candidates)
				if err != nil || len(got) != len(candidates) {
					b.Fatalf("hydrate failed: %d, %v", len(got), err)
				}
			}
			if blobs.reads.Load() != readsAfterWarm {
				b.Fatalf("warm benchmark triggered %d blob reads", blobs.reads.Load()-readsAfterWarm)
			}
		})
	}
}

// BenchmarkHydrateLeads hydrates a warm 200-candidate search page whose hits
// ask for their leads: four passages of each of 50 cached ~4 KB articles,
// three after the lead. inline resolves leads in the hits' lookup and cuts
// them in the same excerpt pass (content.LeadHydrator); two_step is the former
// path, a second hydration of the lead segments as candidates.
func BenchmarkHydrateLeads(b *testing.B) {
	const articles, passages = 50, 4
	blobs := &fixtureBlobStore{data: map[string][]byte{}}
	repo := &fixtureHydrationRepo{located: map[string]content.Located{}, withdrawn: map[string]bool{}, deniedOrg: map[string]bool{}}
	leadsOf := map[string]string{}
	var page, leadPage []content.Candidate
	for n := range articles {
		text := bigBlobText(n, 4<<10, true)
		runes := []rune(text)
		blob := content.Blob{Key: fmt.Sprintf("org/sha256/article-%d", n), SHA256: content.Hash([]byte(text)), Size: int64(len(text))}
		blobs.data[blob.Key] = []byte(text)
		step := len(runes) / passages
		lead := fmt.Sprintf("article-%d-0", n)
		for k := range passages {
			id := fmt.Sprintf("article-%d-%d", n, k)
			start, end := k*step, (k+1)*step
			repo.located[id] = content.Located{
				Hydrated: content.Hydrated{RecordID: fmt.Sprintf("rec-%d", n), VersionID: fmt.Sprintf("ver-%d", n), SegmentationID: fmt.Sprintf("seg-%d", n), TextSHA256: content.Hash([]byte(string(runes[start:end]))),
					Segment: content.Segment{ID: id, PartKey: "body", Start: start, End: end, Derivation: content.SegmentDerivation{Ordinal: k}}},
				Blob: blob,
			}
			leadsOf[id] = lead
			page = append(page, content.Candidate{SegmentID: id, GenerationID: "gen-1", IncludeLead: true})
		}
		leadPage = append(leadPage, content.Candidate{SegmentID: lead, GenerationID: "gen-1"})
	}
	scope := corpus.Scope{Organization: "bench-org", Actions: []string{"content:read", "search:query"}, Corpora: []string{"*"}}
	ctx := context.Background()
	for _, mode := range []string{"inline", "two_step"} {
		b.Run(mode, func(b *testing.B) {
			svc := content.Service{Baseline: &leadRepo{fixtureHydrationRepo: repo, leads: leadsOf, inline: mode == "inline"}, Blobs: blobs, BlobCache: content.NewHydrationBlobCache(content.DefaultHydrationBlobCacheBytes)}
			run := func() {
				got, err := svc.Hydrate(ctx, scope, page)
				if err != nil || len(got) != len(page) {
					b.Fatalf("hydrate failed: %d, %v", len(got), err)
				}
				if mode == "inline" {
					if got[1].Lead == nil || got[1].Lead.SegmentID != page[0].SegmentID {
						b.Fatalf("inline lead missing: %+v", got[1].Lead)
					}
					return
				}
				if leads, err := svc.Hydrate(ctx, scope, leadPage); err != nil || len(leads) != len(leadPage) {
					b.Fatalf("lead hydrate failed: %d, %v", len(leads), err)
				}
			}
			run()
			reads, lookups := blobs.reads.Load(), repo.lookups.Load()
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				run()
			}
			b.StopTimer()
			if blobs.reads.Load() != reads {
				b.Fatalf("warm benchmark triggered %d blob reads", blobs.reads.Load()-reads)
			}
			b.ReportMetric(float64(repo.lookups.Load()-lookups)/float64(b.N), "lookups/op")
		})
	}
}

// fullReadBlobStore hides ReadRange so the same fixture measures full reads.
type fullReadBlobStore struct{ content.Blobs }

// BenchmarkHydratePackedSubrange compares hydrating packed Parts cut from one
// large blob by reading the whole object with reading only their spanned byte
// window. Every excerpt is digest-verified in both modes.
func BenchmarkHydratePackedSubrange(b *testing.B) {
	const blobBytes, excerpts, excerptRunes, windowRunes = 4 << 20, 24, 400, 4096
	body := bigBlobText(4, blobBytes, true)
	runes := []rune(body)
	blob := content.Blob{Key: "org/sha256/packed-bench", SHA256: content.Hash([]byte(body)), Size: int64(len(body))}
	repo := &fixtureHydrationRepo{located: map[string]content.Located{}, withdrawn: map[string]bool{}, deniedOrg: map[string]bool{}}
	candidates := make([]content.Candidate, excerpts)
	step := (windowRunes - excerptRunes) / (excerpts - 1)
	window := len(runes) / 2
	for k := range excerpts {
		startRune := window + k*step
		endRune := startRune + excerptRunes
		offset := int64(len(string(runes[:startRune])))
		length := int64(len(string(runes[startRune:endRune])))
		id := fmt.Sprintf("packed-range-bench-%d", k)
		candidates[k] = content.Candidate{SegmentID: id, GenerationID: "gen-1"}
		repo.located[id] = content.Located{
			Hydrated: content.Hydrated{
				RecordID:   "rec-packed-range",
				VersionID:  "ver-packed-range",
				TextSHA256: content.Hash([]byte(string(runes[startRune:endRune]))),
				Segment:    content.Segment{ID: id, PartKey: "body", Start: 0, End: excerptRunes},
			},
			Blob: blob,
			Pack: content.PackRange{Offset: &offset, Length: &length},
		}
	}
	scope := corpus.Scope{Organization: "bench-org", Actions: []string{"content:read", "search:query"}, Corpora: []string{"*"}}
	ctx := context.Background()
	for _, mode := range []string{"full", "range"} {
		b.Run(mode, func(b *testing.B) {
			store := &rangeFixtureBlobStore{fixtureBlobStore: &fixtureBlobStore{data: map[string][]byte{blob.Key: []byte(body)}}}
			var blobs content.Blobs = store
			if mode == "full" {
				blobs = fullReadBlobStore{Blobs: store}
			}
			svc := content.Service{Baseline: repo, Blobs: blobs}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				got, err := svc.Hydrate(ctx, scope, candidates)
				if err != nil || len(got) != len(candidates) {
					b.Fatalf("hydrate failed: %d, %v", len(got), err)
				}
			}
			b.StopTimer()
			if mode == "range" {
				if store.reads.Load() != 0 || store.rangeReads.Load() == 0 {
					b.Fatalf("range mode made %d full reads and %d range reads, want range reads only", store.reads.Load(), store.rangeReads.Load())
				}
			} else if store.reads.Load() == 0 {
				b.Fatal("full mode made no full reads")
			}
		})
	}
}
