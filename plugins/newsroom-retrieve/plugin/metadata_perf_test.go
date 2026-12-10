package plugin

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// Legacy reference implementations kept solely for parity testing and paired
// benchmarks against the optimized functions in metadata.go.

func legacyParsePublishedAt(m *quivrplugin.CommonMetadata) (time.Time, bool) {
	if m == nil {
		return time.Time{}, false
	}
	raw := strings.TrimSpace(m.PublishedAt)
	if raw == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, strings.ToUpper(raw))
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

func legacyMetadataTokenSet(m *quivrplugin.CommonMetadata) map[string]bool {
	if m == nil {
		return nil
	}
	var set map[string]bool
	add := func(s string) {
		if strings.TrimSpace(s) == "" {
			return
		}
		for _, tok := range tokenizeContent(s) {
			if set == nil {
				set = map[string]bool{}
			}
			set[tok] = true
		}
	}
	for _, v := range m.Subjects {
		add(v)
	}
	for _, v := range m.Persons {
		add(v)
	}
	for _, v := range m.Tags {
		add(v)
	}
	for _, v := range m.Place {
		add(v)
	}
	for _, v := range m.Country {
		add(v)
	}
	for _, v := range m.Author {
		add(v)
	}
	add(m.Source)
	return set
}

func legacyParseDayOfMonth(tok string) bool {
	if len(tok) < 1 || len(tok) > 2 || !isAllDigits(tok) {
		return false
	}
	d, err := strconv.Atoi(tok)
	return err == nil && d >= 1 && d <= 31
}

func legacyParseMentionYear(tok string) (int, bool) {
	if len(tok) != 4 || !isAllDigits(tok) {
		return 0, false
	}
	y, err := strconv.Atoi(tok)
	if err != nil || y < minMentionYear || y > maxMentionYear {
		return 0, false
	}
	return y, true
}

func legacyExtractQueryDates(query string) []queryDate {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return nil
	}

	seen := map[queryDate]bool{}
	var out []queryDate
	add := func(qd queryDate) {
		if !seen[qd] {
			seen[qd] = true
			out = append(out, qd)
		}
	}

	isoYears := map[int]int{}
	for _, field := range strings.FieldsFunc(trimmed, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-'
	}) {
		parts := strings.Split(field, "-")
		if len(parts) < 2 || len(parts) > 3 {
			continue
		}
		y, ok := legacyParseMentionYear(parts[0])
		if !ok || len(parts[1]) != 2 || !isAllDigits(parts[1]) {
			continue
		}
		m, err := strconv.Atoi(parts[1])
		if err != nil || m < 1 || m > 12 {
			continue
		}
		if len(parts) == 3 {
			if len(parts[2]) != 2 || !isAllDigits(parts[2]) {
				continue
			}
			d, derr := strconv.Atoi(parts[2])
			if derr != nil || d < 1 || d > 31 {
				continue
			}
		}
		add(queryDate{Year: y, Month: m})
		isoYears[y]++
	}

	raw := strings.FieldsFunc(trimmed, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	tokens := make([]string, 0, len(raw))
	for _, r := range raw {
		if f := foldWord(r); f != "" {
			tokens = append(tokens, f)
		}
	}

	pairedYearIdx := make([]bool, len(tokens))
	for i, tok := range tokens {
		month, isMonth := monthNames[tok]
		if !isMonth {
			continue
		}
		if i+1 < len(tokens) {
			if y, ok := legacyParseMentionYear(tokens[i+1]); ok {
				add(queryDate{Year: y, Month: month})
				pairedYearIdx[i+1] = true
				continue
			}
		}
		if i+2 < len(tokens) && legacyParseDayOfMonth(tokens[i+1]) {
			if y, ok := legacyParseMentionYear(tokens[i+2]); ok {
				add(queryDate{Year: y, Month: month})
				pairedYearIdx[i+2] = true
				continue
			}
		}
		if i > 0 {
			if y, ok := legacyParseMentionYear(tokens[i-1]); ok {
				add(queryDate{Year: y, Month: month})
				pairedYearIdx[i-1] = true
			}
		}
	}

	for i, tok := range tokens {
		if pairedYearIdx[i] {
			continue
		}
		y, ok := legacyParseMentionYear(tok)
		if !ok {
			continue
		}
		if isoYears[y] > 0 {
			isoYears[y]--
			continue
		}
		add(queryDate{Year: y})
	}
	return out
}

func legacyScorePoolRecency(pubTimes []time.Time, hasPub []bool, halfLifeDays float64) []float64 {
	out := make([]float64, len(pubTimes))
	if halfLifeDays <= 0 {
		halfLifeDays = 30
	}
	var minPub, maxPub time.Time
	dated := 0
	for i, ok := range hasPub {
		if !ok {
			continue
		}
		t := pubTimes[i]
		if dated == 0 {
			minPub, maxPub = t, t
		} else {
			if t.Before(minPub) {
				minPub = t
			}
			if t.After(maxPub) {
				maxPub = t
			}
		}
		dated++
	}
	if dated < 2 || !maxPub.After(minPub) {
		return out
	}
	for i, ok := range hasPub {
		if !ok {
			continue
		}
		ageDays := max(0.0, maxPub.Sub(pubTimes[i]).Hours()/24.0)
		out[i] = math.Pow(0.5, ageDays/halfLifeDays)
	}
	return out
}

func TestParsePublishedAtParity(t *testing.T) {
	if _, ok := parsePublishedAt(nil); ok {
		t.Fatal("nil CommonMetadata must return false")
	}

	cases := []string{
		// Empty and whitespace
		"",
		"   ",
		"\t\n",
		// Standard UTC and lowercase t/z variants
		"2024-03-15T14:30:00Z",
		"2024-03-15t14:30:00z",
		"2024-03-15T14:30:00z",
		"2024-03-15t14:30:00Z",
		"  2024-03-15t14:30:00z \t\n",
		// Leap years and month-length boundaries
		"2024-02-29T12:00:00Z",
		"2000-02-29T23:59:59Z",
		"0000-02-29T00:00:00Z",
		"2023-02-29T12:00:00Z",
		"1900-02-29T12:00:00Z",
		"2100-02-29T12:00:00Z",
		"2024-02-30T00:00:00Z",
		"2024-04-30T23:59:59Z",
		"2024-04-31T00:00:00Z",
		"2024-06-30T12:00:00Z",
		"2024-06-31T12:00:00Z",
		"2024-09-30T12:00:00Z",
		"2024-09-31T12:00:00Z",
		"2024-11-30T12:00:00Z",
		"2024-11-31T12:00:00Z",
		"2024-01-31T23:59:59Z",
		"2024-01-32T00:00:00Z",
		"2024-12-31T23:59:59Z",
		"2024-12-32T00:00:00Z",
		"9999-12-31T23:59:59.999999999Z",
		"0001-01-01T00:00:00Z",
		// Fractional seconds (1..12 digits)
		"2024-03-15T14:30:00.0Z",
		"2024-03-15T14:30:00.5Z",
		"2024-03-15T14:30:00.05Z",
		"2024-03-15T14:30:00.123Z",
		"2024-03-15T14:30:00.123456Z",
		"2024-03-15T14:30:00.123456789Z",
		"2024-03-15T14:30:00.123456789987Z",
		"2024-03-15T14:30:00.000000001Z",
		"2024-03-15t14:30:00.987654321z",
		"2024-03-15t14:30:00.123456+02:00",
		"2024-03-15T14:30:00.5-05:30",
		// Numeric timezone offsets (cached quarter-hour + non-quarter-hour + boundaries)
		"2024-03-15T14:30:00+00:00",
		"2024-03-15T14:30:00-00:00",
		"2024-03-15T14:30:00+01:00",
		"2024-03-15T14:30:00+02:00",
		"2024-03-15T14:30:00-05:00",
		"2024-03-15T14:30:00-08:00",
		"2024-03-15T14:30:00+05:30",
		"2024-03-15T14:30:00+05:45",
		"2024-03-15T14:30:00-03:30",
		"2024-03-15T14:30:00+12:45",
		"2024-03-15T14:30:00+14:00",
		"2024-03-15T14:30:00-12:00",
		"2024-03-15T14:30:00+23:45",
		"2024-03-15T14:30:00-23:45",
		"2024-03-15T14:30:00+23:59",
		"2024-03-15T14:30:00-23:59",
		"2024-03-15T14:30:00+05:37",
		// Offset crossing month/year boundary relative to UTC
		"2024-03-31T23:30:00-05:00",
		"2024-12-31T23:30:00-02:00",
		"2025-01-01T00:30:00+02:00",
		// Rare fallback cases accepted by Go's time.Parse(RFC3339Nano)
		"2024-03-15T14:30:00,5Z",
		"2024-03-15t14:30:00,123456z",
		"2024-03-15T5:04:05Z",
		"2024-03-15t5:04:05z",
		// Malformed inputs
		"not-a-date",
		"2024-03-15",
		"2024-03-15T14:30:00",
		"2024-03-15 14:30:00Z",
		"2024/03/15T14:30:00Z",
		"2024-00-15T14:30:00Z",
		"2024-13-15T14:30:00Z",
		"2024-03-00T14:30:00Z",
		"2024-03-15T24:00:00Z",
		"2024-03-15T14:60:00Z",
		"2024-03-15T14:30:60Z",
		"2024-03-15T14:30:00.Z",
		"2024-03-15T14:30:00.+02:00",
		"2024-03-15T14:30:00+0200",
		"2024-03-15T14:30:00Zextra",
		"2024-03-15T14:30:00+02:00extra",
		"2024-03-15T14:30:00+24:00",
		"2024-03-15T14:30:00-00:60",
		"2024-03-15T14:30:00+02:99",
		"2024-03-15T14:30:00*02:00",
		"2024-03-15T14:30:00+0a:00",
		"2024-03-15T14:30:00+02:0a",
		"202a-03-15T14:30:00Z",
		"２０２４-03-15T14:30:00Z",
		"2024-03-15T14:30:00.12aZ",
	}

	probeDates := []queryDate{
		{Year: 2024, Month: 3},
		{Year: 2024, Month: 4},
		{Year: 2024, Month: 12},
		{Year: 2025, Month: 1},
	}

	for _, raw := range cases {
		m := &quivrplugin.CommonMetadata{PublishedAt: raw}
		got, gotOK := parsePublishedAt(m)
		want, wantOK := legacyParsePublishedAt(m)
		if gotOK != wantOK {
			t.Errorf("parsePublishedAt(%q): ok=%v, want %v (got=%v, want=%v)", raw, gotOK, wantOK, got, want)
			continue
		}
		if !gotOK {
			continue
		}
		if !got.Equal(want) {
			t.Errorf("parsePublishedAt(%q): instant %v != want %v", raw, got, want)
		}
		if got.UnixNano() != want.UnixNano() {
			t.Errorf("parsePublishedAt(%q): UnixNano %d != want %d", raw, got.UnixNano(), want.UnixNano())
		}
		if got.Year() != want.Year() || got.Month() != want.Month() || got.Day() != want.Day() ||
			got.Hour() != want.Hour() || got.Minute() != want.Minute() || got.Second() != want.Second() ||
			got.Nanosecond() != want.Nanosecond() {
			t.Errorf("parsePublishedAt(%q): local fields %v != want %v", raw, got, want)
		}
		_, gotOff := got.Zone()
		_, wantOff := want.Zone()
		if gotOff != wantOff {
			t.Errorf("parsePublishedAt(%q): zone offset %d != want %d", raw, gotOff, wantOff)
		}
		if gotAlign, wantAlign := scoreDateAlignment(got, probeDates), scoreDateAlignment(want, probeDates); gotAlign != wantAlign {
			t.Errorf("scoreDateAlignment(%q): %v != want %v", raw, gotAlign, wantAlign)
		}
	}
}

func TestParsePublishedAtZeroAlloc(t *testing.T) {
	inputs := []string{
		"2024-03-15T14:30:00Z",
		"2024-03-15t14:30:00.123456789z",
		"2024-03-15T14:30:00+02:00",
		"2024-03-15t14:30:00.5-05:30",
		"2024-03-15T14:30:00+00:00",
		"not-a-date",
		"2024-03-15",
	}
	for _, raw := range inputs {
		m := &quivrplugin.CommonMetadata{PublishedAt: raw}
		allocs := testing.AllocsPerRun(100, func() {
			_, _ = parsePublishedAt(m)
		})
		if allocs != 0 {
			t.Errorf("parsePublishedAt(%q) allocated %.1f allocs/op, want 0", raw, allocs)
		}
	}
}

func TestMetadataTokenSetParity(t *testing.T) {
	cases := []struct {
		name string
		meta *quivrplugin.CommonMetadata
	}{
		{name: "nil", meta: nil},
		{name: "empty", meta: &quivrplugin.CommonMetadata{}},
		{
			name: "blank_and_stopwords",
			meta: &quivrplugin.CommonMetadata{
				Subjects: []string{" ", "\t", "the and of"},
				Persons:  []string{"  ", "de la"},
				Tags:     []string{"---", "a"},
				Source:   " ",
			},
		},
		{
			name: "persons_only",
			meta: &quivrplugin.CommonMetadata{
				Persons: []string{"Barack Obama", "Emmanuel Macron", "Ursula von der Leyen"},
			},
		},
		{
			name: "rich_multilingual",
			meta: &quivrplugin.CommonMetadata{
				Subjects: []string{"Politique étrangère", "Économie mondiale", "Œuvres culturelles"},
				Persons:  []string{"Jean-Luc Mélenchon", "Christine Lagarde"},
				Tags:     []string{"climate-change", "COP28", "énergie", "réforme des retraites", "2024"},
				Place:    []string{"Paris", "Île-de-France", "Bruxelles"},
				Country:  []string{"France", "Belgique"},
				Author:   []string{"Marie-Claire Dupuis", "A. Martin"},
				Source:   "Agence Presse Internationale",
			},
		},
		{
			name: "duplicates_and_unicode",
			meta: &quivrplugin.CommonMetadata{
				Subjects: []string{"Paris\u00a0Nord", "café\u0301", "cœur", "æther", "invalid\xffbyte"},
				Persons:  []string{"Paris", "CAFE"},
				Tags:     []string{"1", "42", "x"},
				Place:    []string{"Lyon", "Marseille", "Lyon"},
				Country:  []string{"France"},
				Author:   []string{"Élodie"},
				Source:   "Le Journal",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := metadataTokenSet(tc.meta)
			want := legacyMetadataTokenSet(tc.meta)
			if (got == nil) != (want == nil) {
				t.Fatalf("nil mismatch: got=%v, want=%v", got, want)
			}
			if len(got) != len(want) {
				t.Fatalf("len mismatch: got=%v, want=%v", got, want)
			}
			for k, v := range want {
				if got[k] != v {
					t.Errorf("token %q: got=%v, want=%v", k, got[k], v)
				}
			}
		})
	}
}

func TestExtractQueryDatesParity(t *testing.T) {
	cases := []string{
		"",
		"   ",
		"maritime port negotiations in Paris",
		"réforme des retraites en France centre-ville",
		"G7 summit in Paris",
		"Article 49.3 reform and COP28 talks",
		"123 456 99-12-31 202 12345",
		"٢٠٢٤ ２０２４",
		"March 14, 2025 summit and 2024-11 review in 2023",
		"14 mars 2025 sommet et revue 2024-11 en 2023",
		"février 2024 manifestations août 2023 décembre 2025",
		"2024-03-15",
		"2024-03-15 and 2024",
		"2024-03-15 and 2024-03-20",
		"2024-00 2024-13 2024-05-00 2024-05-32",
		"foo-2024-11 2024-01-02-03 2024-11- -2024-11 2024--11",
		"1899 1900 2100 2101",
		"2024 March election",
		"May 2024 and May 2024 and 2024-05",
		"Jan 1 2020 Feb 2 2021 Mar 3 2022 Apr 4 2023 May 5 2024 Jun 6 2025 Jul 7 2026 Aug 8 2027 Sep 9 2028 Oct 10 2029",
		// Exceeds 16-token stack buffer
		"one two three four five six seven eight nine ten eleven twelve thirteen fourteen fifteen sixteen seventeen March 2025 eighteen",
	}

	for _, q := range cases {
		got := extractQueryDates(q)
		want := legacyExtractQueryDates(q)
		if len(got) != len(want) {
			t.Errorf("extractQueryDates(%q): got %+v, want %+v", q, got, want)
			continue
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("extractQueryDates(%q)[%d]: got %+v, want %+v", q, i, got[i], want[i])
			}
		}
	}
}

func TestExtractQueryDatesNoDigitZeroAlloc(t *testing.T) {
	queries := []string{
		"",
		"maritime port negotiations in Paris",
		"réforme des retraites en France centre-ville",
		"G7 summit Article 49.3 COP28",
	}
	for _, q := range queries {
		allocs := testing.AllocsPerRun(100, func() {
			if got := extractQueryDates(q); got != nil {
				t.Fatalf("expected nil for %q, got %+v", q, got)
			}
		})
		if allocs != 0 {
			t.Errorf("extractQueryDates(%q) allocated %.1f allocs/op, want 0", q, allocs)
		}
	}
}

func TestScorePoolRecencyParity(t *testing.T) {
	base := time.Date(2025, 3, 15, 12, 0, 0, 0, time.UTC)
	agesDays := []float64{0, 0.25, 0.5, 1, 3.5, 7, 15, 30, 45, 60, 90, 180, 365, 1000}
	pubTimes := make([]time.Time, len(agesDays)+2)
	hasPub := make([]bool, len(agesDays)+2)
	for i, d := range agesDays {
		pubTimes[i] = base.Add(-time.Duration(d * float64(24*time.Hour)))
		hasPub[i] = true
	}
	// Include undated slots and a non-UTC offset matching base+0h.
	pubTimes[len(agesDays)] = time.Time{}
	hasPub[len(agesDays)] = false
	pubTimes[len(agesDays)+1] = base.In(time.FixedZone("", 2*3600))
	hasPub[len(agesDays)+1] = true

	for _, halfLife := range []float64{0, -10, 7, 30, 90} {
		got := scorePoolRecency(pubTimes, hasPub, halfLife)
		want := legacyScorePoolRecency(pubTimes, hasPub, halfLife)
		if len(got) != len(want) {
			t.Fatalf("halfLife=%v: len %d != %d", halfLife, len(got), len(want))
		}
		for i := range want {
			diff := math.Abs(got[i] - want[i])
			if diff > 1e-15 {
				t.Errorf("halfLife=%v idx=%d: got %.17g, want %.17g (diff=%g)", halfLife, i, got[i], want[i], diff)
			}
		}
	}

	// Fewer than 2 distinct timestamps must return all zeros.
	same := []time.Time{base, base.In(time.FixedZone("", -5*3600))}
	sameOK := []bool{true, true}
	for i, v := range scorePoolRecency(same, sameOK, 30) {
		if v != 0 {
			t.Errorf("identical instants[%d]: got %v, want 0", i, v)
		}
	}
}

func TestFuseAndScoreMetadataParity(t *testing.T) {
	cfg, err := readConfig(json.RawMessage(`{
		"metadata_overlap_weight": 0.15,
		"date_alignment_weight": 0.10,
		"recency_weight": 0.08,
		"recency_half_life_days": 30
	}`))
	if err != nil {
		t.Fatalf("readConfig: %v", err)
	}
	req := &quivrplugin.SearchRequest{
		Limit: 10,
	}
	req.Query.Text = "March 2025 Barack Obama climate summit Paris"

	cands := []quivrplugin.Candidate{
		{
			SegmentID: "s1", RecordID: "r1", PartKey: "body", Text: "Climate talks continue.",
			Title: "Paris climate update", Score: 0.75,
			CommonMetadata: &quivrplugin.CommonMetadata{
				PublishedAt: "2025-03-14t10:00:00.250z",
				Persons:     []string{"Barack Obama"},
				Place:       []string{"Paris"},
				Subjects:    []string{"climate"},
			},
		},
		{
			SegmentID: "s2", RecordID: "r2", PartKey: "body", Text: "Climate talks continue.",
			Title: "Paris climate update", Score: 0.75,
			CommonMetadata: &quivrplugin.CommonMetadata{
				PublishedAt: "2024-03-14T10:00:00+02:00",
				Subjects:    []string{"climate"},
				Place:       []string{"Lyon"},
			},
		},
		{
			SegmentID: "s3", RecordID: "r3", PartKey: "body", Text: "Climate talks continue.",
			Title: "Paris climate update", Score: 0.75,
			CommonMetadata: &quivrplugin.CommonMetadata{
				PublishedAt: "2025-02-28T23:30:00-05:00",
				Persons:     []string{"Barack Obama"},
				Subjects:    []string{"climate"},
			},
		},
	}

	bundles, _ := fuseAndScore(req, cfg, cands, nil, nil)
	if len(bundles) != 3 {
		t.Fatalf("expected 3 bundles, got %d", len(bundles))
	}
	if bundles[0].RecordID != "r1" || bundles[1].RecordID != "r3" || bundles[2].RecordID != "r2" {
		t.Fatalf("unexpected ranking order: %s, %s, %s", bundles[0].RecordID, bundles[1].RecordID, bundles[2].RecordID)
	}
}

// Paired benchmarks comparing legacy vs optimized implementations.

var (
	benchTimeSink  time.Time
	benchBoolSink  bool
	benchMapSink   map[string]bool
	benchDatesSink []queryDate
	benchFloatSink []float64
)

func BenchmarkParsePublishedAt(b *testing.B) {
	cases := []struct {
		name string
		raw  string
	}{
		{"utc-z", "2024-03-15T14:30:00Z"},
		{"lowercase-tz-nano", "2024-03-15t14:30:00.123456789z"},
		{"offset-plus02", "2024-03-15T14:30:00+02:00"},
		{"offset-minus05-nano", "2024-03-15t14:30:00.543210-05:00"},
		{"malformed-short", "2024-03-15"},
	}
	for _, tc := range cases {
		m := &quivrplugin.CommonMetadata{PublishedAt: tc.raw}
		b.Run(tc.name+"/legacy", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				benchTimeSink, benchBoolSink = legacyParsePublishedAt(m)
			}
		})
		b.Run(tc.name+"/fast", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				benchTimeSink, benchBoolSink = parsePublishedAt(m)
			}
		})
	}
}

func BenchmarkMetadataTokenSet(b *testing.B) {
	cases := []struct {
		name string
		meta *quivrplugin.CommonMetadata
	}{
		{
			name: "typical",
			meta: &quivrplugin.CommonMetadata{
				Subjects: []string{"Politique", "Économie mondiale"},
				Persons:  []string{"Emmanuel Macron"},
				Tags:     []string{"énergie", "climat"},
				Place:    []string{"Paris"},
				Country:  []string{"France"},
				Author:   []string{"Marie Dupuis"},
				Source:   "Agence Presse",
			},
		},
		{
			name: "rich",
			meta: &quivrplugin.CommonMetadata{
				Subjects: []string{"Politique étrangère", "Économie mondiale", "Transition écologique", "Commerce international"},
				Persons:  []string{"Emmanuel Macron", "Christine Lagarde", "Ursula von der Leyen"},
				Tags:     []string{"climate-change", "COP28", "énergie", "réforme", "industrie", "Europe"},
				Place:    []string{"Paris", "Bruxelles", "Strasbourg"},
				Country:  []string{"France", "Belgique", "Allemagne"},
				Author:   []string{"Marie-Claire Dupuis", "Jean Martin"},
				Source:   "Agence Presse Internationale",
			},
		},
		{
			name: "blank",
			meta: &quivrplugin.CommonMetadata{
				Subjects: []string{" "},
				Persons:  []string{"  "},
			},
		},
	}
	for _, tc := range cases {
		b.Run(tc.name+"/legacy", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				benchMapSink = legacyMetadataTokenSet(tc.meta)
			}
		})
		b.Run(tc.name+"/fast", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				benchMapSink = metadataTokenSet(tc.meta)
			}
		})
	}
}

func BenchmarkExtractQueryDates(b *testing.B) {
	cases := []struct {
		name  string
		query string
	}{
		{"no-digits", "réforme des retraites manifestations Paris Lyon"},
		{"short-digits", "sommet G7 Paris article 49.3 COP28"},
		{"month-year-no-hyphen", "March 14, 2025 summit review in 2023"},
		{"iso-and-mixed", "March 14, 2025 summit and 2024-11 review in 2023"},
	}
	for _, tc := range cases {
		b.Run(tc.name+"/legacy", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				benchDatesSink = legacyExtractQueryDates(tc.query)
			}
		})
		b.Run(tc.name+"/fast", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				benchDatesSink = extractQueryDates(tc.query)
			}
		})
	}
}

func BenchmarkScorePoolRecency(b *testing.B) {
	base := time.Date(2025, 3, 15, 12, 0, 0, 0, time.UTC)
	const poolSize = 60
	pubTimes := make([]time.Time, poolSize)
	hasPub := make([]bool, poolSize)
	for i := 0; i < poolSize; i++ {
		if i%10 == 9 {
			continue
		}
		pubTimes[i] = base.Add(-time.Duration(i*17) * time.Hour)
		hasPub[i] = true
	}

	b.Run(fmt.Sprintf("pool-%d/legacy", poolSize), func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			benchFloatSink = legacyScorePoolRecency(pubTimes, hasPub, 30)
		}
	})
	b.Run(fmt.Sprintf("pool-%d/fast", poolSize), func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			benchFloatSink = scorePoolRecency(pubTimes, hasPub, 30)
		}
	})
}
