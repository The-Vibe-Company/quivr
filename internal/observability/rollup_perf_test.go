package observability

import (
	"context"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
	"unicode"
)

// legacyKey preserves the pre-optimization Key implementation for paired parity
// tests and before/after benchmarks.
func legacyKey(parts ...string) string {
	clean := make([]string, len(parts))
	for i, p := range parts {
		clean[i] = strings.ReplaceAll(p, keySeparator, "_")
	}
	return strings.Join(clean, keySeparator)
}

// legacyNormalizeQuery preserves the pre-optimization NormalizeQuery
// implementation for paired parity tests and before/after benchmarks.
func legacyNormalizeQuery(q string) string {
	q = strings.Join(strings.Fields(strings.ToLower(q)), " ")
	if r := []rune(q); len(r) > maxQueryRunes {
		q = strings.TrimSpace(string(r[:maxQueryRunes]))
	}
	return q
}

// legacyRecorderSearch preserves the pre-optimization Recorder.Search
// implementation for paired parity tests and before/after benchmarks.
func legacyRecorderSearch(r *Recorder, s Search) {
	if r == nil || s.Organization == "" {
		return
	}
	r.metrics.search(s)
	var over int64
	if s.OverObjective {
		over = 1
	}
	r.add(s.Organization, SeriesSearch, legacyKey(s.Mode, s.Profile), Tiers, s.Duration, int64(max(s.Results, 0)), over, s.ErrorCode)
	if q := legacyNormalizeQuery(s.Query); r.recordQueryText && q != "" {
		r.add(s.Organization, SeriesSearchQuery, q, []Tier{QueryTier}, s.Duration, 0, 0, s.ErrorCode)
	}
}

func TestKeyParity(t *testing.T) {
	cases := [][]string{
		nil,
		{},
		{""},
		{"plain"},
		{"|"},
		{"a|b"},
		{"|a||b|"},
		{"", ""},
		{"hybrid", "default"},
		{"core.ingest", "1.0.0", "embed_query"},
		{"core|ingest", "1.0|0", "embed|query"},
		{"", "|", "x||y", ""},
		{"héllo|wörld", "日本語|テスト"},
		{"\xff|\xfe", "a|b", "\x80"},
	}
	for _, parts := range cases {
		got := Key(parts...)
		want := legacyKey(parts...)
		if got != want {
			t.Fatalf("Key(%q) = %q, want %q", parts, got, want)
		}
		if len(parts) > 0 {
			split := KeyParts(got, len(parts))
			if len(split) != len(parts) {
				t.Fatalf("KeyParts(%q, %d) len = %d", got, len(parts), len(split))
			}
			for i, p := range parts {
				if wantPart := strings.ReplaceAll(p, keySeparator, "_"); split[i] != wantPart {
					t.Fatalf("KeyParts(%q)[%d] = %q, want %q", got, i, split[i], wantPart)
				}
			}
		}
	}

	rng := rand.New(rand.NewPCG(42, 7))
	alphabet := []string{"a", "Z", "|", "_", " ", "é", "日", "\xff", "||"}
	for range 500 {
		n := rng.IntN(6)
		parts := make([]string, n)
		for i := range parts {
			var b strings.Builder
			for range rng.IntN(12) {
				b.WriteString(alphabet[rng.IntN(len(alphabet))])
			}
			parts[i] = b.String()
		}
		if got, want := Key(parts...), legacyKey(parts...); got != want {
			t.Fatalf("Key(%q) = %q, want %q", parts, got, want)
		}
	}
}

// Verifies the Unicode invariant NormalizeQuery relies on: unicode.ToLower
// never maps a space rune to non-space or a non-space rune to space.
func TestNormalizeQueryUnicodeSpaceCaseInvariant(t *testing.T) {
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if unicode.IsSpace(r) != unicode.IsSpace(unicode.ToLower(r)) {
			t.Fatalf("rune U+%04X changed IsSpace under ToLower (ToLower=U+%04X)", r, unicode.ToLower(r))
		}
	}
}

func TestNormalizeQueryParity(t *testing.T) {
	cases := []struct {
		name string
		in   string
	}{
		{"empty", ""},
		{"ascii_spaces_only", "   \t\n\v\f\r   "},
		{"unicode_spaces_only", "\u00a0\u1680\u2000\u2003\u202f\u205f\u3000\u0085"},
		{"mixed_spaces_only", " \t\u00a0\n\u3000 "},
		{"already_normalized_ascii", "solar energy policy 2026"},
		{"leading_trailing_ascii", "  \tsolar energy\r\n  "},
		{"leading_unicode_space", "\u00a0 \u3000solar energy"},
		{"trailing_unicode_space", "solar energy\u00a0\u3000 "},
		{"repeated_mixed_spaces", "  Secret   Plans\t\nfor\u00a0Q4\u3000Review  "},
		{"already_normalized_unicode", "café crème 日本語 2026"},
		{"mixed_case_unicode", "  ÉNERGIE   SOLAIRE  ÜBER  ΟΜΗΡΟΣ  "},
		{"turkish_and_kelvin_shrink", "İSTANBUL \u212Aelvin \u017F"},
		{"growing_to_lower_rune", strings.Repeat("\u023A", 205)},
		{"growing_to_lower_boundary", strings.Repeat("\u023A", 199) + " \u023A"},
		{"exact_200_ascii_clean", strings.Repeat("a", 200)},
		{"over_200_ascii_clean", strings.Repeat("a", 250)},
		{"over_200_ascii_dirty", "  " + strings.Repeat("A", 250) + "  "},
		{"198_plus_space_word_clean", strings.Repeat("a", 198) + " bbb"},
		{"198_plus_double_space_word", strings.Repeat("a", 198) + "  bbb"},
		{"198_plus_trailing_spaces", strings.Repeat("a", 198) + "   \t "},
		{"198_plus_space_nbsp", strings.Repeat("a", 198) + " \u00a0"},
		{"198_plus_space_nbsp_word", strings.Repeat("a", 198) + " \u00a0b"},
		{"199_plus_space_word_clean", strings.Repeat("a", 199) + " bbb"},
		{"199_plus_dirty_space_upper", strings.Repeat("a", 199) + "   \t  BBB"},
		{"199_plus_space_invalid_utf8", strings.Repeat("a", 199) + " \xff"},
		{"199_plus_space_nbsp", strings.Repeat("a", 199) + " \u00a0"},
		{"199_plus_invalid_utf8_no_space", strings.Repeat("a", 199) + "\xff"},
		{"200_plus_space_word", strings.Repeat("a", 200) + " bbb"},
		{"200_plus_invalid_utf8", strings.Repeat("a", 200) + "\xff"},
		{"multibyte_199_plus_space_word", strings.Repeat("é", 199) + " éé"},
		{"multibyte_198_plus_space_word", strings.Repeat("é", 198) + " Éé"},
		{"multibyte_200_clean", strings.Repeat("日", 200)},
		{"multibyte_205_clean", strings.Repeat("日", 205)},
		{"emoji_over_200", strings.Repeat("😀", 205)},
		{"invalid_utf8_only", "\xff\xfe\x80"},
		{"invalid_utf8_middle", "foo\xffbar\xc3\x28baz"},
		{"valid_replacement_char", "foo\xef\xbf\xbdbar"},
		{"nel_separator", "alpha\u0085beta\u0085gamma"},
		{"ascii_prefix_then_unicode_dirty", strings.Repeat("a", 100) + " " + strings.Repeat("É", 150)},
		{"upper_prefix_then_multibyte_over_200", "A" + strings.Repeat("é", 210)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := NormalizeQuery(tc.in)
			want := legacyNormalizeQuery(tc.in)
			if got != want {
				t.Fatalf("NormalizeQuery(%q)\n got: %q (len=%d)\nwant: %q (len=%d)", tc.in, got, len(got), want, len(want))
			}
		})
	}

	// Randomized parity across ASCII, Unicode whitespace, case-changing runes
	// (including byte-length-shrinking and byte-length-growing ones), 4-byte
	// emoji, and invalid UTF-8 bytes around the 200-rune boundary.
	rng := rand.New(rand.NewPCG(2026, 34750))
	tokens := []string{
		"a", "z", "0", "A", "Z", " ", "  ", "\t", "\n", "\r",
		"\u00a0", "\u0085", "\u2003", "\u3000",
		"é", "É", "İ", "Ⱥ", "\u212A", "日", "😀", "\xef\xbf\xbd",
		"\xff", "\xfe", "\xc3",
	}
	for range 2000 {
		n := rng.IntN(260)
		var b strings.Builder
		b.Grow(n * 2)
		for range n {
			b.WriteString(tokens[rng.IntN(len(tokens))])
		}
		in := b.String()
		if got, want := NormalizeQuery(in), legacyNormalizeQuery(in); got != want {
			t.Fatalf("NormalizeQuery(%q)\n got: %q\nwant: %q", in, got, want)
		}
	}
}

func TestRecorderSearchParity(t *testing.T) {
	searches := []Search{
		{Organization: "org_a", Mode: "hybrid", Profile: "default", Query: "  Secret   Plans ", Results: 3, Duration: 12 * time.Millisecond},
		{Organization: "org_a", Mode: "hybrid", Profile: "default", Query: "secret plans", Results: 7, Duration: 42 * time.Millisecond},
		{Organization: "org_a", Mode: "lexical", Profile: "deep|v2", Query: "ÉNERGIE\u00a0SOLAIRE  " + strings.Repeat("x", 220), Results: 0, Duration: 3 * time.Second, OverObjective: true},
		{Organization: "org_a", Mode: "hybrid", Profile: "default", Query: "   \t\u3000 ", Results: -1, Duration: 35 * time.Second, ErrorCode: "search_timeout"},
		{Organization: "org_a", Mode: "semantic", Profile: "fast", Query: "", Results: 5, Duration: 2 * time.Millisecond},
		{Organization: "", Mode: "hybrid", Profile: "default", Query: "ignored"},
	}

	for _, recordQueryText := range []bool{false, true} {
		name := "record_query_off"
		if recordQueryText {
			name = "record_query_on"
		}
		t.Run(name, func(t *testing.T) {
			optStore := &memoryStore{}
			legStore := &memoryStore{}
			optRec := NewRecorder(optStore, Config{RecordQueryText: recordQueryText}, false)
			legRec := NewRecorder(legStore, Config{RecordQueryText: recordQueryText}, false)

			for _, s := range searches {
				optRec.Search(s)
				legacyRecorderSearch(legRec, s)
			}
			if err := optRec.Flush(context.Background()); err != nil {
				t.Fatal(err)
			}
			if err := legRec.Flush(context.Background()); err != nil {
				t.Fatal(err)
			}

			// Aggregate per (Organization, Series, Resolution, Key) so a minute
			// boundary tick between the two calls cannot cause a flake.
			type groupKey struct {
				org, series, key string
				res              time.Duration
			}
			aggregate := func(rows []Row) map[groupKey]Row {
				out := map[groupKey]Row{}
				for _, row := range rows {
					k := groupKey{row.Organization, row.Series, row.Key, row.Resolution}
					agg := out[k]
					agg.merge(row)
					out[k] = agg
				}
				return out
			}
			got := aggregate(optStore.rows)
			want := aggregate(legStore.rows)
			if len(got) != len(want) {
				t.Fatalf("aggregated row groups = %d, want %d", len(got), len(want))
			}
			for k, wantRow := range want {
				gotRow, ok := got[k]
				if !ok {
					t.Fatalf("missing group %+v", k)
				}
				if gotRow.Count != wantRow.Count ||
					gotRow.Errors != wantRow.Errors ||
					gotRow.Items != wantRow.Items ||
					gotRow.OverObjective != wantRow.OverObjective ||
					gotRow.DurationSumMS != wantRow.DurationSumMS ||
					gotRow.Buckets != wantRow.Buckets ||
					gotRow.LastErrorCode != wantRow.LastErrorCode {
					t.Fatalf("group %+v:\n got: %+v\nwant: %+v", k, gotRow, wantRow)
				}
				gotP50, gotOK50 := Quantile(0.5, gotRow.Buckets[:])
				wantP50, wantOK50 := Quantile(0.5, wantRow.Buckets[:])
				gotP95, gotOK95 := Quantile(0.95, gotRow.Buckets[:])
				wantP95, wantOK95 := Quantile(0.95, wantRow.Buckets[:])
				if gotP50 != wantP50 || gotOK50 != wantOK50 || gotP95 != wantP95 || gotOK95 != wantOK95 {
					t.Fatalf("group %+v quantiles mismatch: got (%v,%v)/(%v,%v), want (%v,%v)/(%v,%v)",
						k, gotP50, gotOK50, gotP95, gotOK95, wantP50, wantOK50, wantP95, wantOK95)
				}
			}
		})
	}
}

func TestAllocationBudgets(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping allocation assertions in short mode")
	}
	assertAllocs := func(name string, maxAllocs float64, fn func()) {
		t.Helper()
		allocs := testing.AllocsPerRun(100, fn)
		if allocs > maxAllocs {
			t.Errorf("%s: got %.0f allocs/run, want <= %.0f", name, allocs, maxAllocs)
		}
	}

	var sink string
	assertAllocs("Key()", 0, func() { sink = Key() })
	assertAllocs("Key(plain)", 0, func() { sink = Key("plain") })
	assertAllocs("Key(2 parts)", 1, func() { sink = Key("hybrid", "default") })
	assertAllocs("Key(3 parts)", 1, func() { sink = Key("core.ingest", "1.0.0", "embed_query") })
	assertAllocs("Key(3 parts with sep)", 1, func() { sink = Key("core|ingest", "1.0|0", "embed|query") })

	longClean := strings.Repeat("a", 250)
	assertAllocs("NormalizeQuery(empty)", 0, func() { sink = NormalizeQuery("") })
	assertAllocs("NormalizeQuery(spaces)", 0, func() { sink = NormalizeQuery("   \t\n  ") })
	assertAllocs("NormalizeQuery(clean ascii)", 0, func() { sink = NormalizeQuery("solar energy policy") })
	assertAllocs("NormalizeQuery(trimmed clean ascii)", 0, func() { sink = NormalizeQuery("  solar energy policy  ") })
	assertAllocs("NormalizeQuery(clean unicode)", 0, func() { sink = NormalizeQuery("café crème") })
	assertAllocs("NormalizeQuery(clean over 200)", 0, func() { sink = NormalizeQuery(longClean) })
	assertAllocs("NormalizeQuery(dirty ascii)", 1, func() { sink = NormalizeQuery("  Secret   Plans  ") })
	assertAllocs("NormalizeQuery(dirty unicode)", 1, func() { sink = NormalizeQuery("  ÉNERGIE   SOLAIRE  ") })
	_ = sink

	// When record_query_text is off, Recorder.Search must spend zero
	// allocations on Query regardless of query dirtiness or length.
	rec := NewRecorder(&memoryStore{}, Config{RecordQueryText: false}, false)
	emptyQuery := Search{Organization: "org_a", Mode: "hybrid", Profile: "default", Results: 5, Duration: 20 * time.Millisecond}
	dirtyQuery := emptyQuery
	dirtyQuery.Query = "  ÉNERGIE   SOLAIRE\t" + strings.Repeat("QuIvR   Search  ", 20)
	// Warm up metric label maps and pending rollup map entries.
	rec.Search(emptyQuery)
	rec.Search(dirtyQuery)

	allocsEmpty := testing.AllocsPerRun(100, func() { rec.Search(emptyQuery) })
	allocsDirty := testing.AllocsPerRun(100, func() { rec.Search(dirtyQuery) })
	if allocsDirty != allocsEmpty {
		t.Errorf("Recorder.Search(record_query_text=false) allocs with dirty query = %.0f, with empty query = %.0f (query normalization should not run)",
			allocsDirty, allocsEmpty)
	}
}

var benchStringSink string

func BenchmarkKey(b *testing.B) {
	cases := []struct {
		name  string
		parts []string
	}{
		{"single_clean", []string{"news-feed"}},
		{"two_parts_clean", []string{"hybrid", "default"}},
		{"three_parts_clean", []string{"core.ingest", "1.0.0", "embed_query"}},
		{"three_parts_with_sep", []string{"core|ingest", "1.0|0", "embed|query"}},
	}
	for _, tc := range cases {
		b.Run(tc.name+"/legacy", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				benchStringSink = legacyKey(tc.parts...)
			}
		})
		b.Run(tc.name+"/optimized", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				benchStringSink = Key(tc.parts...)
			}
		})
	}
}

func BenchmarkNormalizeQuery(b *testing.B) {
	cases := []struct {
		name string
		in   string
	}{
		{"clean_ascii", "solar energy policy 2026"},
		{"dirty_ascii_short", "  Secret   Plans\tfor  Q4  Review  "},
		{"dirty_unicode_short", "  ÉNERGIE\u00a0Solaire  \u3000 CAFÉ  "},
		{"dirty_ascii_over_200", "  " + strings.Repeat("Solar   Energy   Policy   ", 15)},
		{"dirty_unicode_over_200", "  " + strings.Repeat("Énergie\u00a0Solaire   日本語   ", 15)},
	}
	for _, tc := range cases {
		b.Run(tc.name+"/legacy", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				benchStringSink = legacyNormalizeQuery(tc.in)
			}
		})
		b.Run(tc.name+"/optimized", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				benchStringSink = NormalizeQuery(tc.in)
			}
		})
	}
}

func BenchmarkRecorderSearch(b *testing.B) {
	cases := []struct {
		name            string
		recordQueryText bool
		query           string
	}{
		{"record_query_off_dirty", false, "  Secret   Plans\tfor  Q4  " + strings.Repeat("Energy  ", 25)},
		{"record_query_on_clean", true, "solar energy policy 2026"},
		{"record_query_on_dirty", true, "  ÉNERGIE\u00a0Solaire  \u3000 CAFÉ  2026  "},
	}
	for _, tc := range cases {
		search := Search{
			Organization: "org_a",
			Mode:         "hybrid",
			Profile:      "default",
			Query:        tc.query,
			Results:      10,
			Duration:     25 * time.Millisecond,
		}
		b.Run(tc.name+"/legacy", func(b *testing.B) {
			r := NewRecorder(&memoryStore{}, Config{RecordQueryText: tc.recordQueryText}, false)
			legacyRecorderSearch(r, search) // warm pending map & metric series
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				legacyRecorderSearch(r, search)
			}
		})
		b.Run(tc.name+"/optimized", func(b *testing.B) {
			r := NewRecorder(&memoryStore{}, Config{RecordQueryText: tc.recordQueryText}, false)
			r.Search(search) // warm pending map & metric series
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				r.Search(search)
			}
		})
	}
}
