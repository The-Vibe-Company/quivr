package plugin

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// legacyPageCacheKey is the historical organization-scoped cache key formula.
// Cached vectors from earlier releases must keep resolving under it.
func legacyPageCacheKey(org, input string) [32]byte {
	return sha256.Sum256([]byte(org + "\x00" + input))
}

// legacyBisectLeaves mirrors monotone Unicode bisection over code point
// offsets: a passage longer than limit code points is split at its midpoint.
func legacyBisectLeaves(start, end, limit int) [][2]int {
	if end-start <= limit {
		return [][2]int{{start, end}}
	}
	mid := start + (end-start)/2
	return append(legacyBisectLeaves(start, mid, limit), legacyBisectLeaves(mid, end, limit)...)
}

type pagedPerfRun struct {
	ing   *ingester
	c     configuration
	pages []quivrplugin.IngestPage
}

// runPagedPerf pages through text with a provider that refuses any input
// longer than maxRunes code points (after the document prefix).
func runPagedPerf(t *testing.T, text string, maxRunes, maxSegments, batchSize int) pagedPerfRun {
	t.Helper()
	const prefix = "title: none | text: "
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		data := make([]map[string]any, len(request.Input))
		for n, input := range request.Input {
			body := strings.TrimPrefix(input, prefix)
			if maxRunes > 0 && utf8.RuneCountInString(body) > maxRunes {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"code":"context_length_exceeded"}}`))
				return
			}
			data[n] = map[string]any{"index": n, "embedding": []float32{float32(utf8.RuneCountInString(body)), float32(len(body))}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer server.Close()

	c := testConfig("openai", server.URL)
	c.DocumentTemplate = "title: {title} | text: {text}"
	c.Auth = "none"
	c.Dimensions = 2
	c.BodyTokens = 5
	c.MaxTokens = 64
	c.MaxChunks = maxSegments
	c.BatchSize = batchSize
	c.BatchTokens = 8192
	c.BatchWaitMS = 0
	c.RebalanceTail = false
	ing := newIngester(c, "", slog.New(slog.DiscardHandler))
	ing.tokenizer = wordCounter{}
	ing.provider.counter = wordCounter{}

	run := pagedPerfRun{ing: ing, c: c}
	start := 0
	for guard := 0; ; guard++ {
		if guard > 10000 {
			t.Fatal("paging did not terminate")
		}
		req := ingestRequest(c, text, true)
		req.Page = &quivrplugin.IngestPageRequest{Start: start, MaxSegments: maxSegments}
		page, err := ing.SegmentAndEmbedPage(t.Context(), req)
		if err != nil {
			t.Fatalf("start=%d: %v", start, err)
		}
		run.pages = append(run.pages, page)
		if page.NextStart == nil {
			break
		}
		start = *page.NextStart
	}
	return run
}

// assertPagedParity checks rune-based coordinates, contiguous coverage,
// NextStart chaining, and that every segment's vector is stored under the
// legacy SHA-256 key of the legacy []rune-sliced model input.
func assertPagedParity(t *testing.T, run pagedPerfRun, text string) []quivrplugin.Segment {
	t.Helper()
	runes := []rune(text)
	space := run.c.spaceID()
	var all []quivrplugin.Segment
	cursor := 0
	for p, page := range run.pages {
		if len(page.Segments) == 0 {
			t.Fatalf("page %d is empty", p)
		}
		for _, s := range page.Segments {
			if s.Start != cursor || s.End <= s.Start || s.End > len(runes) {
				t.Fatalf("page %d segment [%d,%d) breaks coverage at %d", p, s.Start, s.End, cursor)
			}
			for _, r := range s.SourceRanges {
				if r.Start < s.Start || r.End > s.End || r.Start > r.End {
					t.Fatalf("source range %+v outside segment [%d,%d)", r, s.Start, s.End)
				}
			}
			body := string(runes[s.Start:s.End])
			input := run.c.documentInput("", body)
			run.ing.mu.Lock()
			_, cached := run.ing.cache[legacyPageCacheKey("org", input)]
			run.ing.mu.Unlock()
			if !cached {
				t.Fatalf("segment [%d,%d) %q is not cached under the legacy key", s.Start, s.End, body)
			}
			if !strings.ContainsRune(body, '\n') && !strings.ContainsRune(body, ' ') {
				want := []float32{float32(utf8.RuneCountInString(body)), float32(len(body))}
				if got := s.Vectors[space]; len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
					t.Fatalf("segment [%d,%d) vector=%v, want %v (input mismatch)", s.Start, s.End, got, want)
				}
			}
			cursor = s.End
			all = append(all, s)
		}
		last := page.Segments[len(page.Segments)-1].End
		if p < len(run.pages)-1 {
			if page.NextStart == nil || *page.NextStart != last {
				t.Fatalf("page %d NextStart=%v, want %d", p, page.NextStart, last)
			}
		} else if page.NextStart != nil {
			t.Fatalf("final page NextStart=%d, want nil", *page.NextStart)
		}
	}
	if cursor != len(runes) {
		t.Fatalf("coverage ended at %d, want %d", cursor, len(runes))
	}
	return all
}

func TestPagedSlicingParityCoordinatesAndCacheKeys(t *testing.T) {
	words := func(token string, n int) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = fmt.Sprintf("%s%d", token, i)
		}
		return strings.Join(parts, " ")
	}
	for _, tc := range []struct {
		name string
		text string
	}{
		{"ascii", words("word", 60) + "\n\n" + words("next", 40)},
		{"multi-byte", words("ßéλжท", 50) + "\n\n" + words("中文", 30)},
		{"emoji", words("👩‍💻🚀", 40) + "\n\n" + words("🇫🇷x", 25)},
		{"mixed", "ascii start " + words("é", 20) + "\n\n" + words("😀", 20) + " tail ascii"},
	} {
		for _, maxSegments := range []int{1, 2, 3, 16} {
			for _, batchSize := range []int{1, 4} {
				t.Run(fmt.Sprintf("%s/max%d/batch%d", tc.name, maxSegments, batchSize), func(t *testing.T) {
					run := runPagedPerf(t, tc.text, 0, maxSegments, batchSize)
					assertPagedParity(t, run, tc.text)
				})
			}
		}
	}
}

func TestPagedBisectionParityAcrossPages(t *testing.T) {
	for _, tc := range []struct {
		name     string
		text     string
		maxRunes int
	}{
		{"ascii", strings.Repeat("abcdefghij", 13) + "xyz", 7},
		{"multi-byte", strings.Repeat("αβγδεζηθικ", 9) + "中文字", 5},
		{"emoji", strings.Repeat("😀🚀👩🏽‍💻🇫🇷", 11), 4},
		{"mixed", "ab" + strings.Repeat("é😀z中", 17) + "q", 6},
	} {
		for _, maxSegments := range []int{1, 3, 5, 64} {
			for _, batchSize := range []int{1, 3, 8} {
				t.Run(fmt.Sprintf("%s/max%d/batch%d", tc.name, maxSegments, batchSize), func(t *testing.T) {
					run := runPagedPerf(t, tc.text, tc.maxRunes, maxSegments, batchSize)
					got := assertPagedParity(t, run, tc.text)
					// The whitespace-free window packs into one passage, so every
					// page restarts bisection at its NextStart. Recompute the exact
					// legacy cut points page by page.
					total := utf8.RuneCountInString(tc.text)
					var want [][2]int
					for start := 0; start < total; {
						leaves := legacyBisectLeaves(start, total, tc.maxRunes)
						if len(leaves) > maxSegments {
							leaves = leaves[:maxSegments]
						}
						want = append(want, leaves...)
						start = leaves[len(leaves)-1][1]
					}
					if len(got) != len(want) {
						t.Fatalf("segments=%d, want %d", len(got), len(want))
					}
					for n, s := range got {
						if s.Start != want[n][0] || s.End != want[n][1] {
							t.Fatalf("segment %d=[%d,%d), want %v", n, s.Start, s.End, want[n])
						}
						if s.End-s.Start > 0 && len(s.SourceRanges) > 0 && s.Provenance["provider_split"] == true {
							if len(s.SourceRanges) != 1 || s.SourceRanges[0].Start != s.Start || s.SourceRanges[0].End != s.End {
								t.Fatalf("segment %d SourceRanges=%+v", n, s.SourceRanges)
							}
						}
					}
				})
			}
		}
	}
}

// Invalid UTF-8 keeps the historical []rune normalization: each invalid byte
// is one U+FFFD code point in coordinates and model inputs.
func TestPagedInvalidUTF8MatchesRuneNormalization(t *testing.T) {
	text := "ab\xffcd\xe2\x82efg\xf0hij"
	normalized := string([]rune(text))
	run := runPagedPerf(t, text, 3, 2, 2)
	got := assertPagedParity(t, run, normalized)
	if got[len(got)-1].End != utf8.RuneCountInString(text) {
		t.Fatalf("coverage end=%d, want %d", got[len(got)-1].End, utf8.RuneCountInString(text))
	}
}

func TestAdvanceRunesMatchesRuneSlicing(t *testing.T) {
	for _, text := range []string{"", "plain ascii", "αβγ δ", "😀👩🏽‍💻🇫🇷", "aé中😀z"} {
		runes := []rune(text)
		ascii := len(runes) == len(text)
		for from := 0; from <= len(runes); from++ {
			fromByte := advanceRunes(text, ascii, 0, from)
			if text[:fromByte] != string(runes[:from]) {
				t.Fatalf("%q: prefix %d = %q", text, from, text[:fromByte])
			}
			for n := 0; from+n <= len(runes); n++ {
				end := advanceRunes(text, ascii, fromByte, n)
				if text[fromByte:end] != string(runes[from:from+n]) {
					t.Fatalf("%q: [%d,%d) = %q", text, from, from+n, text[fromByte:end])
				}
			}
		}
	}
}

func makePagedBenchText(unit string, paragraphs int) string {
	paras := make([]string, paragraphs)
	for n := range paras {
		paras[n] = fmt.Sprintf("p%04d %s", n, strings.TrimSpace(strings.Repeat(unit+" ", 3)))
	}
	return strings.Join(paras, "\n\n")
}

// BenchmarkPagedWindowSlice pairs the legacy whole-document []rune copy with
// direct UTF-8 slicing for the late pages of a long document.
func BenchmarkPagedWindowSlice(b *testing.B) {
	for _, tc := range []struct{ name, unit string }{
		{"ascii", "lorem"},
		{"utf8", "λόγος"},
	} {
		text := makePagedBenchText(tc.unit, 4000)
		start := utf8.RuneCountInString(text) * 3 / 4
		b.Run(tc.name+"/legacy", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				runes := []rune(text)
				window := string(runes[start:])
				mid := start + (len(runes)-start)/2
				_ = string(runes[start:mid]) + string(runes[mid:])
				_ = window
			}
		})
		b.Run(tc.name+"/direct", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				total := utf8.RuneCountInString(text)
				ascii := total == len(text)
				startByte := advanceRunes(text, ascii, 0, start)
				window := text[startByte:]
				mid := start + (total-start)/2
				midByte := advanceRunes(window, ascii, 0, mid-start)
				_ = window[:midByte] + window[midByte:]
			}
		})
	}
}

// BenchmarkPagedCacheKey pairs per-passage string concatenation keys with the
// reused key buffer.
func BenchmarkPagedCacheKey(b *testing.B) {
	inputs := make([]string, 64)
	for n := range inputs {
		inputs[n] = "title: none | text: " + makePagedBenchText("word", 8) + fmt.Sprint(n)
	}
	b.Run("legacy", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			for _, input := range inputs {
				_ = legacyPageCacheKey("org-0123456789", input)
			}
		}
	})
	b.Run("reused", func(b *testing.B) {
		b.ReportAllocs()
		var buf []byte
		for b.Loop() {
			for _, input := range inputs {
				buf = append(buf[:0], "org-0123456789"...)
				buf = append(buf, 0)
				buf = append(buf, input...)
				_ = sha256.Sum256(buf)
			}
		}
	})
}

// BenchmarkSegmentAndEmbedPageWarmLatePage measures a cache-warm late page of
// a long document end to end (no provider calls after warm-up).
func BenchmarkSegmentAndEmbedPageWarmLatePage(b *testing.B) {
	for _, tc := range []struct{ name, unit string }{
		{"ascii", "lorem"},
		{"utf8", "λόγος"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			text := makePagedBenchText(tc.unit, 2000)
			server := newFastEmbeddingServer(new(atomic.Int64))
			defer server.Close()
			c := testConfig("openai", server.URL)
			c.Auth = "none"
			c.BodyTokens = 50
			c.MaxChunks = 16
			c.BatchSize = 16
			c.BatchWaitMS = 0
			ing := newIngester(c, "", slog.New(slog.DiscardHandler))
			ing.tokenizer = wordCounter{}
			ing.provider.counter = wordCounter{}
			start := utf8.RuneCountInString(text) * 3 / 4
			req := ingestRequest(c, text, true)
			req.Page = &quivrplugin.IngestPageRequest{Start: start, MaxSegments: 16}
			if _, err := ing.SegmentAndEmbedPage(b.Context(), req); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := ing.SegmentAndEmbedPage(b.Context(), req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
