package retrieval

import (
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"math"
	"math/rand/v2"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"golang.org/x/text/unicode/norm"
)

func rcqPerfReferenceNormalizeCandidateRanks(rows []content.Candidate) []content.Candidate {
	pool := map[string]content.Candidate{}
	for _, row := range rows {
		key := row.GenerationID + "/" + row.SegmentID
		if previous, ok := pool[key]; !ok || row.Score > previous.Score {
			pool[key] = row
		}
	}
	out := make([]content.Candidate, 0, len(pool))
	for _, row := range pool {
		out = append(out, row)
	}
	slices.SortFunc(out, func(a, b content.Candidate) int {
		return cmp.Or(
			cmp.Compare(b.Score, a.Score),
			cmp.Compare(a.SegmentID, b.SegmentID),
			cmp.Compare(a.GenerationID+"/"+a.VersionID, b.GenerationID+"/"+b.VersionID),
		)
	})
	for i := range out {
		out[i].Score = 1 / float64(60+i+1)
	}
	return out
}

func rcqPerfReferenceQueryVectorKey(parts ...string) string {
	var size [binary.MaxVarintLen64]byte
	var b strings.Builder
	for _, part := range parts {
		m := binary.PutUvarint(size[:], uint64(len(part)))
		b.Write(size[:m])
		b.WriteString(part)
	}
	return b.String()
}

func rcqPerfReferenceNormalizeQueryCacheText(text string) string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return text
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] >= utf8.RuneSelf {
			if !norm.NFC.IsNormalString(trimmed) {
				return norm.NFC.String(trimmed)
			}
			return trimmed
		}
	}
	return trimmed
}

func rcqPerfEqualCandidates(a, b []content.Candidate) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if math.Float64bits(x.Score) != math.Float64bits(y.Score) {
			return false
		}
		x.Score, y.Score = 0, 0
		if !reflect.DeepEqual(x, y) {
			return false
		}
	}
	return true
}

func TestRCQPerfNormalizeCandidateRanksParity(t *testing.T) {
	t.Run("empty and single", func(t *testing.T) {
		if got := NormalizeCandidateRanks(nil); len(got) != 0 {
			t.Fatalf("nil input returned %v, want empty", got)
		}
		if got := NormalizeCandidateRanks([]content.Candidate{}); len(got) != 0 {
			t.Fatalf("empty input returned %v, want empty", got)
		}
		orig := []content.Candidate{{GenerationID: "g1", SegmentID: "s1", VersionID: "v1", Score: 4.2, Text: "keep"}}
		snap := slices.Clone(orig)
		got := NormalizeCandidateRanks(orig)
		want := rcqPerfReferenceNormalizeCandidateRanks(snap)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("single got %+v, want %+v", got, want)
		}
		if !reflect.DeepEqual(orig, snap) {
			t.Fatalf("input slice mutated: %+v", orig)
		}
	})

	t.Run("tie breaking and slash edge cases", func(t *testing.T) {
		// '-' (45) < '/' (47) < '0' (48): "g1/" > "g1-a/" even though "g1" < "g1-a".
		cases := [][]content.Candidate{
			{
				{GenerationID: "g1", SegmentID: "seg", VersionID: "v2", Score: 5},
				{GenerationID: "g1-a", SegmentID: "seg", VersionID: "v1", Score: 5},
				{GenerationID: "g10", SegmentID: "seg", VersionID: "v1", Score: 5},
				{GenerationID: "g1", SegmentID: "seg", VersionID: "v1", Score: 5}, // duplicate key, equal score: first must win
			},
			{
				// Adversarial slash collision in key: "g1/a" + "/" + "b" == "g1" + "/" + "a/b".
				{GenerationID: "g1/a", SegmentID: "b", VersionID: "v1", Score: 2, Text: "first"},
				{GenerationID: "g1", SegmentID: "a/b", VersionID: "v2", Score: 3, Text: "higher"},
				{GenerationID: "g1/a", SegmentID: "b", VersionID: "v3", Score: 3, Text: "equal-later"},
			},
			{
				// NaN scores and equal scores with different VersionID.
				{GenerationID: "g2", SegmentID: "s1", VersionID: "v1", Score: math.NaN()},
				{GenerationID: "g1", SegmentID: "s1", VersionID: "v2", Score: 1.5},
				{GenerationID: "g1", SegmentID: "s1", VersionID: "v9", Score: 1.5},
				{GenerationID: "g1", SegmentID: "s2", VersionID: "v1", Score: math.Inf(1)},
				{GenerationID: "g1", SegmentID: "s3", VersionID: "v1", Score: math.Inf(-1)},
			},
		}
		for idx, rows := range cases {
			snap := slices.Clone(rows)
			got := NormalizeCandidateRanks(rows)
			want := rcqPerfReferenceNormalizeCandidateRanks(snap)
			if !rcqPerfEqualCandidates(got, want) {
				t.Fatalf("case %d:\n got: %+v\nwant: %+v", idx, got, want)
			}
			if !rcqPerfEqualCandidates(rows, snap) {
				t.Fatalf("case %d mutated input slice", idx)
			}
		}
	})

	t.Run("randomized parity matrix", func(t *testing.T) {
		rng := rand.New(rand.NewPCG(42, 99))
		gens := []string{"g1", "g1-a", "g10", "g2", "g/slash"}
		segs := []string{"s0", "s1", "s2", "s3", "s4", "s5", "s6", "s7", "s8", "s9", "slash/s"}
		vers := []string{"v1", "v2", "v3", ""}
		for _, n := range []int{0, 1, 2, 5, 8, 12, 16, 32, 64, 150} {
			for trial := range 10 {
				rows := make([]content.Candidate, n)
				for i := range rows {
					rows[i] = content.Candidate{
						GenerationID: gens[rng.IntN(len(gens))],
						SegmentID:    segs[rng.IntN(len(segs))],
						VersionID:    vers[rng.IntN(len(vers))],
						Score:        float64(rng.IntN(7)),
						Text:         strconv.Itoa(i),
					}
				}
				snap := slices.Clone(rows)
				got := NormalizeCandidateRanks(rows)
				want := rcqPerfReferenceNormalizeCandidateRanks(snap)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("n=%d trial=%d mismatch:\n got=%+v\nwant=%+v", n, trial, got, want)
				}
				if !reflect.DeepEqual(rows, snap) {
					t.Fatalf("n=%d trial=%d mutated input", n, trial)
				}
			}
		}
	})
}

func TestRCQPerfSearchChainAndAppendDegradationParity(t *testing.T) {
	t.Run("searchChain inline and overflow sets", func(t *testing.T) {
		for _, count := range []int{0, 1, 3, 4, 5, 16, 32} {
			chain := &searchChain{}
			routes := make([]Route, count)
			for i := range routes {
				routes[i] = Route{CorpusID: "corpus-" + strconv.Itoa(count-i)}
			}
			// Add duplicates and partial recovery across vector/degraded sets.
			chain.addDegraded(routes)
			chain.addDegraded(routes)
			half := routes[:count/2]
			chain.addVectors(half)
			chain.addVectors(half)

			got := chain.degradations()
			var wantIDs []string
			for _, r := range routes[count/2:] {
				wantIDs = append(wantIDs, r.CorpusID)
			}
			slices.Sort(wantIDs)
			if len(wantIDs) == 0 {
				if got != nil {
					t.Fatalf("count=%d: degradations = %+v, want nil", count, got)
				}
			} else {
				want := []Degradation{{Reason: DegradationVectorsUnavailable, CorpusIDs: wantIDs}}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("count=%d: degradations = %+v, want %+v", count, got, want)
				}
			}

			// Recover remaining corpora.
			chain.addVectors(routes[count/2:])
			if got := chain.degradations(); got != nil {
				t.Fatalf("count=%d: after full vector recovery got %+v, want nil", count, got)
			}
		}
	})

	t.Run("searchChain concurrent race check", func(t *testing.T) {
		chain := &searchChain{}
		p1 := &profileSpend{max: 10, usage: ProfileUsage{Profile: "outer"}}
		p2 := &profileSpend{max: 10, usage: ProfileUsage{Profile: "inner"}}
		p3 := &profileSpend{max: 10, usage: ProfileUsage{Profile: "leaf"}}
		chain.addProfile(p1)
		chain.addProfile(p2)
		chain.addProfile(p3)
		frames := []*profileSpend{p1, p2, p3}

		var wg sync.WaitGroup
		for g := range 8 {
			wg.Go(func() {
				routes := []Route{
					{CorpusID: "c-" + strconv.Itoa(g)},
					{CorpusID: "c-shared"},
					{CorpusID: "c-" + strconv.Itoa(g+8)},
				}
				for range 50 {
					chain.addDegraded(routes[:2])
					chain.addVectors(routes[1:])
					_ = chain.degradations()
					_ = chain.remainingCost(frames)
					if err := chain.record(frames, &plugins.SearchUsage{PaidCalls: 1, CostCents: 0.001}); err != nil {
						t.Errorf("record failed: %v", err)
						return
					}
					_, _, _ = chain.snapshotUsage()
				}
			})
		}
		wg.Wait()
		paid, _, profs := chain.snapshotUsage()
		if paid != 8*50 || len(profs) != 3 {
			t.Fatalf("paid=%d len(profs)=%d, want 400 and 3", paid, len(profs))
		}
	})

	t.Run("appendDegradation parity", func(t *testing.T) {
		routes := []Route{{CorpusID: "c3"}, {CorpusID: ""}, {CorpusID: "c1"}, {CorpusID: "c3"}, {CorpusID: "c2"}}
		got := appendDegradation(nil, DegradationRerankerUnavailable, routes)
		want := []Degradation{{Reason: DegradationRerankerUnavailable, CorpusIDs: []string{"c1", "c2", "c3"}}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
		// Duplicate reason returns existing unchanged.
		got2 := appendDegradation(got, DegradationRerankerUnavailable, []Route{{CorpusID: "c9"}})
		if !reflect.DeepEqual(got2, want) {
			t.Fatalf("duplicate reason mutated existing: %+v", got2)
		}
		// Single route fast path.
		got3 := appendDegradation(got, DegradationRerankerBudgetExceeded, []Route{{CorpusID: "c9"}})
		want3 := append(want, Degradation{Reason: DegradationRerankerBudgetExceeded, CorpusIDs: []string{"c9"}})
		if !reflect.DeepEqual(got3, want3) {
			t.Fatalf("single route got %+v, want %+v", got3, want3)
		}
		// Empty corpus IDs returns existing unchanged.
		got4 := appendDegradation(got3, "other", []Route{{CorpusID: ""}, {CorpusID: ""}})
		if !reflect.DeepEqual(got4, want3) {
			t.Fatalf("empty ids got %+v, want %+v", got4, want3)
		}
	})
}

type rcqPerfCaptureRanker struct {
	got plugins.SearchRequest
}

func (r *rcqPerfCaptureRanker) Manifest() *plugins.Manifest    { return &plugins.Manifest{} }
func (r *rcqPerfCaptureRanker) Configuration() json.RawMessage { return nil }
func (r *rcqPerfCaptureRanker) Round(_ context.Context, req plugins.SearchRequest) ([]byte, error) {
	r.got = req
	return []byte(`{}`), nil
}

func TestRCQPerfScoreOnlyRankerParity(t *testing.T) {
	capture := &rcqPerfCaptureRanker{}
	ranker := scoreOnlyRanker{capture}

	ord := 2
	req := plugins.SearchRequest{
		Round: 2,
		Served: []plugins.ServedRequest{
			{
				Round: 1, RequestIndex: 0,
				Candidates: []plugins.Candidate{
					{
						SegmentID: "s1", RecordID: "r1", VersionID: "v1", PartKey: "body",
						Start: 10, End: 20, Score: 0.9,
						Text: "heavy text", Title: "title", LeadPassage: "lead",
						PassageOrdinal: &ord, TotalPassages: 5,
					},
					{
						SegmentID: "s2", RecordID: "r2", VersionID: "v2", PartKey: "body",
						Start: 30, End: 40, Score: 0.8, Text: "heavy text 2",
					},
				},
			},
			{
				Round: 1, RequestIndex: 1,
				Candidates: []plugins.Candidate{
					{
						SegmentID: "s3", RecordID: "r3", VersionID: "v3", PartKey: "caption",
						Start: 0, End: 15, Score: 0.7, Text: "caption text",
					},
				},
			},
		},
	}
	if _, err := ranker.Round(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if len(capture.got.Served) != 2 {
		t.Fatalf("served len = %d, want 2", len(capture.got.Served))
	}
	// Verify exact projection and that original request was not mutated.
	if req.Served[0].Candidates[0].Text != "heavy text" {
		t.Fatalf("original request mutated")
	}
	want0 := plugins.Candidate{
		SegmentID: "s1", RecordID: "r1", VersionID: "v1", PartKey: "body",
		Start: 10, End: 20, Score: 0.9,
	}
	if !reflect.DeepEqual(capture.got.Served[0].Candidates[0], want0) {
		t.Fatalf("projected[0][0] = %+v, want %+v", capture.got.Served[0].Candidates[0], want0)
	}
	// Verify appending to entry 0's Candidates cannot clobber entry 1's backing array.
	capture.got.Served[0].Candidates = append(capture.got.Served[0].Candidates, plugins.Candidate{SegmentID: "mutated"})
	if capture.got.Served[1].Candidates[0].SegmentID != "s3" {
		t.Fatalf("backing slice aliased across Served entries: %+v", capture.got.Served[1].Candidates[0])
	}
}

func TestRCQPerfQueryVectorKeyAndNormalizeParity(t *testing.T) {
	parts := []string{
		"",
		"a",
		"engine",
		"org-1",
		"google/embeddinggemma-2@1",
		strings.Repeat("x", 127),
		strings.Repeat("y", 128),
		strings.Repeat("z", 300),
		"caf\u00e9",
	}
	for _, a := range parts[:5] {
		for _, b := range parts {
			if got, want := queryVectorKey(a, b), rcqPerfReferenceQueryVectorKey(a, b); got != want {
				t.Fatalf("queryVectorKey(%q, %q) mismatch", a, b)
			}
			if got, want := queryVectorKey4("engine", a, "space", b), rcqPerfReferenceQueryVectorKey("engine", a, "space", b); got != want {
				t.Fatalf("queryVectorKey4 mismatch for len(b)=%d", len(b))
			}
			if got, want := queryVectorKey5("plugin", a, "space", "pin", b), rcqPerfReferenceQueryVectorKey("plugin", a, "space", "pin", b); got != want {
				t.Fatalf("queryVectorKey5 mismatch for len(b)=%d", len(b))
			}
		}
	}

	// Test normalizeQueryCacheText across ASCII lengths (SWAR boundaries), whitespace, and Unicode.
	normInputs := []string{
		"",
		" ",
		"   \t\r\n  ",
		"a",
		"how to index a record",
		"  leading and trailing  \n",
		"\u00a0unicode space\u2003",
		"cafe\u0301",
		"  cafe\u0301 \t",
		"caf\u00e9",
		strings.Repeat("a", 255),
		strings.Repeat("b", 17) + "e\u0301",
	}
	for n := range 33 {
		normInputs = append(normInputs, strings.Repeat("k", n))
		normInputs = append(normInputs, strings.Repeat("k", n)+"\u00e9")
		normInputs = append(normInputs, strings.Repeat("k", n)+"e\u0301")
	}
	for _, in := range normInputs {
		if got, want := normalizeQueryCacheText(in), rcqPerfReferenceNormalizeQueryCacheText(in); got != want {
			t.Fatalf("normalizeQueryCacheText(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRCQPerfQueryVectorCacheConcurrentCoalesceOwnership(t *testing.T) {
	cache := newQueryVectorCache(16, 1<<20)
	var wg sync.WaitGroup
	for round := range 25 {
		key := queryVectorKey4("engine", "org", "google/embeddinggemma-2@1", "q-"+strconv.Itoa(round))
		gate := make(chan struct{})
		for g := range 8 {
			wg.Go(func() {
				<-gate
				vec, err := cache.encode(t.Context(), key, func(context.Context) ([]float32, error) {
					return []float32{float32(round + 1), float32(round + 2), 0.25}, nil
				})
				if err != nil {
					t.Errorf("round %d g %d err: %v", round, g, err)
					return
				}
				if len(vec) != 3 || vec[0] != float32(round+1) || vec[1] != float32(round+2) || vec[2] != 0.25 {
					t.Errorf("round %d g %d vec = %v", round, g, vec)
					return
				}
				// Mutate caller's private copy to verify isolation across coalesced waiters and cache.
				vec[0] = -float32(g + 100)
				vec[1] = -999
			})
		}
		close(gate)
		wg.Wait()
		vec, ok := cache.lookup(key)
		if !ok || len(vec) != 3 || vec[0] != float32(round+1) || vec[1] != float32(round+2) {
			t.Fatalf("round %d cached vec corrupted: ok=%v vec=%v", round, ok, vec)
		}
	}
}

func rcqPerfMakeCandidates(n int, sorted, ties bool) []content.Candidate {
	rng := rand.New(rand.NewPCG(7, 13))
	rows := make([]content.Candidate, n)
	for i := range rows {
		segIdx := i
		if i%5 == 4 && i > 0 {
			// ~20% duplicate (GenerationID, SegmentID) entries.
			segIdx = i - 1
		}
		score := float64(n-i) * 0.01
		if ties {
			score = float64((n - i) / 10)
		}
		rows[i] = content.Candidate{
			GenerationID: "gen-" + strconv.Itoa(i%3),
			SegmentID:    "seg-" + strconv.Itoa(segIdx),
			VersionID:    "ver-" + strconv.Itoa(i%4),
			Score:        score,
		}
	}
	if !sorted {
		rng.Shuffle(len(rows), func(i, j int) { rows[i], rows[j] = rows[j], rows[i] })
	}
	return rows
}

func BenchmarkNormalizeCandidateRanks(b *testing.B) {
	for _, tc := range []struct {
		name   string
		n      int
		sorted bool
		ties   bool
	}{
		{name: "small_8", n: 8, sorted: true},
		{name: "sorted_150", n: 150, sorted: true},
		{name: "unsorted_150", n: 150, sorted: false},
		{name: "ties_150", n: 150, sorted: false, ties: true},
		{name: "large_500", n: 500, sorted: false},
	} {
		b.Run(tc.name, func(b *testing.B) {
			rows := rcqPerfMakeCandidates(tc.n, tc.sorted, tc.ties)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				out := NormalizeCandidateRanks(rows)
				if len(out) == 0 {
					b.Fatal("empty output")
				}
			}
		})
	}
}

func BenchmarkSearchChainLifecycle(b *testing.B) {
	for _, corpora := range []int{1, 4, 16} {
		b.Run("corpora="+strconv.Itoa(corpora), func(b *testing.B) {
			routes := make([]Route, corpora)
			for i := range routes {
				routes[i] = Route{CorpusID: "corpus-" + strconv.Itoa(i)}
			}
			usage := &plugins.SearchUsage{PaidCalls: 1, CostCents: 0.125}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				chain := &searchChain{}
				p1 := &profileSpend{max: 1.0, usage: ProfileUsage{Profile: "example.rerank/default"}}
				p2 := &profileSpend{max: 1.0, usage: ProfileUsage{Profile: "core.retrieve/default"}}
				chain.addProfile(p1)
				chain.addProfile(p2)
				frames := []*profileSpend{p1, p2}
				chain.addVectors(routes)
				if err := chain.record(frames, usage); err != nil {
					b.Fatal(err)
				}
				_ = chain.remainingCost(frames)
				_ = chain.degradations()
				_, _, _ = chain.snapshotUsage()
			}
		})
	}
}

func BenchmarkAppendDegradation(b *testing.B) {
	routes1 := []Route{{CorpusID: "corpus-0"}}
	routes16 := make([]Route, 16)
	for i := range routes16 {
		routes16[i] = Route{CorpusID: "corpus-" + strconv.Itoa(15-i)}
	}
	existing := []Degradation{{Reason: DegradationRerankerUnavailable, CorpusIDs: []string{"corpus-0"}}}

	b.Run("new_1", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			out := appendDegradation(nil, DegradationRerankerBudgetExceeded, routes1)
			if len(out) != 1 {
				b.Fatal(out)
			}
		}
	})
	b.Run("new_16", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			out := appendDegradation(nil, DegradationRerankerBudgetExceeded, routes16)
			if len(out) != 1 {
				b.Fatal(out)
			}
		}
	})
	b.Run("duplicate_reason_16", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			out := appendDegradation(existing, DegradationRerankerUnavailable, routes16)
			if len(out) != 1 {
				b.Fatal(out)
			}
		}
	})
}

type rcqPerfNoopRanker struct{}

func (rcqPerfNoopRanker) Manifest() *plugins.Manifest    { return &plugins.Manifest{} }
func (rcqPerfNoopRanker) Configuration() json.RawMessage { return nil }
func (rcqPerfNoopRanker) Round(context.Context, plugins.SearchRequest) ([]byte, error) {
	return nil, nil
}

func BenchmarkScoreOnlyRankerRound(b *testing.B) {
	served := make([]plugins.ServedRequest, 4)
	for i := range served {
		cands := make([]plugins.Candidate, 50)
		for j := range cands {
			cands[j] = plugins.Candidate{
				SegmentID: "seg-" + strconv.Itoa(j),
				RecordID:  "rec-" + strconv.Itoa(j),
				VersionID: "ver-1",
				PartKey:   "body",
				Text:      "a realistic candidate passage body with enough content to represent real payload size",
				Title:     "Document Title",
				Start:     j * 100,
				End:       j*100 + 80,
				Score:     float64(50-j) * 0.02,
			}
		}
		served[i] = plugins.ServedRequest{Round: 1, RequestIndex: i, Candidates: cands}
	}
	req := plugins.SearchRequest{Round: 2, Served: served}
	ranker := scoreOnlyRanker{rcqPerfNoopRanker{}}
	ctx := b.Context()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := ranker.Round(ctx, req); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkQueryVectorKey(b *testing.B) {
	longQuery := strings.Repeat("retrieval benchmark query text ", 10)
	b.Run("key4_short", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if k := queryVectorKey4("engine", "org-1", "google/embeddinggemma-2@1", "how to index a record"); len(k) == 0 {
				b.Fatal("empty key")
			}
		}
	})
	b.Run("key4_long", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if k := queryVectorKey4("engine", "org-1", "google/embeddinggemma-2@1", longQuery); len(k) == 0 {
				b.Fatal("empty key")
			}
		}
	})
	b.Run("key5_short", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if k := queryVectorKey5("plugin", "org-1", "google/embeddinggemma-2@1", "pin-42", "how to index a record"); len(k) == 0 {
				b.Fatal("empty key")
			}
		}
	})
}

func BenchmarkNormalizeQueryCacheText(b *testing.B) {
	asciiShort := "how to index a record"
	asciiLong := strings.Repeat("distributed vector retrieval benchmark query ", 6)
	trimmedASCII := "  how to index a record \t\n"
	unicodeNFC := "caf\u00e9 recherche"
	unicodeNFD := "cafe\u0301 recherche"
	for _, tc := range []struct {
		name string
		in   string
	}{
		{"ascii_short", asciiShort},
		{"ascii_long", asciiLong},
		{"trimmed_ascii", trimmedASCII},
		{"unicode_nfc", unicodeNFC},
		{"unicode_nfd", unicodeNFD},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if out := normalizeQueryCacheText(tc.in); out == "" {
					b.Fatal("empty")
				}
			}
		})
	}
}

func BenchmarkQueryVectorCacheEvictionChurn(b *testing.B) {
	cache := newQueryVectorCache(64, 1<<20)
	ctx := b.Context()
	keys := make([]string, 256)
	for i := range keys {
		keys[i] = queryVectorKey4("engine", "org", "google/embeddinggemma-2@1", "evict-"+strconv.Itoa(i))
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		vec, err := cache.encode(ctx, keys[i%len(keys)], func(context.Context) ([]float32, error) {
			return make([]float32, benchQueryDimensions), nil
		})
		if err != nil || len(vec) != benchQueryDimensions {
			b.Fatal(err)
		}
	}
}
