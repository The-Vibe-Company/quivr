package plugin

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"regexp"
	"strings"
	"testing"
	"unicode"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func TestNewsroomPackingDefaultsBitExact(t *testing.T) {
	base := testConfig("openai", "http://127.0.0.1:9")
	raw, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"overlap_tokens", "lead_max_tokens", "include_title_in_lead", "contextual_anchor", "normalize_wire_text", "dual_lead_segment"} {
		if strings.Contains(string(raw), `"`+key+`"`) {
			t.Fatalf("default config serialized opt-in field %q: %s", key, raw)
		}
	}
	other := base
	other.LeadMaxTokens = 180
	if other.spaceID() == base.spaceID() {
		t.Fatal("opt-in lead_max_tokens must produce a distinct vector space ID")
	}
}

func TestNormalizeWireText(t *testing.T) {
	in := "PARIS (Agency) - ## *Major summit opens in Geneva*\n\nSee [official report](https://example.org/doc) and https://example.org/raw.\n\nab/cd"
	got := normalizeWireText(in)
	for _, bad := range []string{"PARIS (Agency)", "##", "*", "https://example.org", "ab/cd"} {
		if strings.Contains(got, bad) {
			t.Fatalf("expected %q stripped from %q", bad, got)
		}
	}
	for _, good := range []string{"Major summit opens in Geneva", "See official report"} {
		if !strings.Contains(got, good) {
			t.Fatalf("expected %q preserved in %q", good, got)
		}
	}
	unicodeIn := "ČESKÝ KRUMLOV (Wire) — Regional festival opens today."
	unicodeGot := normalizeWireText(unicodeIn)
	if strings.Contains(unicodeGot, "ČESKÝ KRUMLOV") || unicodeGot != "Regional festival opens today." {
		t.Fatalf("expected Unicode uppercase dateline stripped, got %q", unicodeGot)
	}
}

func TestLeadIsolationAndContextualAnchors(t *testing.T) {
	c := testConfig("openai", "http://127.0.0.1:9")
	c.DocumentTemplate = "title: {title} | text: {text}"
	c.MaxTokens = 1024
	c.BodyTokens = 160
	c.LeadMaxTokens = 80
	c.IncludeTitleInLead = true
	c.ContextualAnchor = "title_lead_slot"
	c.NormalizeWireText = true

	parts := []quivrplugin.IngestPart{
		{Key: "title", Role: "title", Text: "European Rail Accord Signed"},
		{Key: "body", Role: "body", Text: "BRUSSELS (Wire) - ## Ministers finalized the cross-border rail treaty on Tuesday.\n\nThe agreement harmonizes freight corridors across twelve member states with new signaling standards.\n\nIndustry groups welcomed the timetable while regional operators requested transitional funding for depot upgrades.\n\nOfficials confirmed ratification votes will begin next quarter in national parliaments."},
	}
	segs, inputs, _, err := c.packedSegments(context.Background(), parts, byteCounter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) < 3 {
		t.Fatalf("expected >=3 segments with lead isolation, got %d", len(segs))
	}
	// Segment 0 must carry title + body lead in SourceRanges.
	if segs[0].PartKey != "title" || len(segs[0].SourceRanges) != 2 || segs[0].SourceRanges[0].PartKey != "title" || segs[0].SourceRanges[1].PartKey != "body" || segs[0].SourceRanges[1].Start != 0 {
		t.Fatalf("unexpected lead segment source ranges: %+v", segs[0])
	}
	// Deep chunks must carry Title — LeadSentence in the title slot and clean wire text.
	if !strings.Contains(inputs[1], "title: European Rail Accord Signed — Ministers finalized the cross-border rail treaty on Tuesday.") {
		t.Fatalf("deep chunk missing title_lead_slot anchor: %q", inputs[1])
	}
	if strings.Contains(inputs[0], "BRUSSELS (Wire)") || strings.Contains(inputs[0], "##") {
		t.Fatalf("lead chunk input was not normalized: %q", inputs[0])
	}
}

func TestOverlapAndDualLeadSegment(t *testing.T) {
	c := testConfig("openai", "http://127.0.0.1:9")
	c.DocumentTemplate = "title: {title} | text: {text}"
	c.MaxTokens = 1024
	c.BodyTokens = 140
	c.OverlapTokens = 45
	c.DualLeadSegment = true

	parts := []quivrplugin.IngestPart{
		{Key: "title", Role: "title", Text: "Harbor Expansion Plan"},
		{Key: "body", Role: "body", Text: "First paragraph introduces the new northern terminal project and budget.\n\nSecond paragraph describes dredging schedules and environmental permits.\n\nThird paragraph outlines rail connections to inland logistics hubs.\n\nFourth paragraph details labor negotiations with dockworker unions."},
	}
	segs, _, _, err := c.packedSegments(context.Background(), parts, byteCounter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) < 3 {
		t.Fatalf("expected >=3 segments (dual lead + >=2 overlapping body), got %d", len(segs))
	}
	if segs[0].PartKey != "title" || segs[0].Provenance["packing"] != "lead_summary" {
		t.Fatalf("expected segment 0 to be dual lead summary, got %+v", segs[0])
	}
	// Body chunk 1 must start before body chunk 0 ends (overlap).
	if segs[2].Start >= segs[1].End {
		t.Fatalf("expected overlap between body chunks: seg1=[%d,%d) seg2=[%d,%d)", segs[1].Start, segs[1].End, segs[2].Start, segs[2].End)
	}
}

func TestPagedIngestionCoversContiguouslyAndDisablesLeadLimit(t *testing.T) {
	c := testConfig("openai", "http://127.0.0.1:9")
	c.DocumentTemplate = "title: {title} | text: {text}"
	c.MaxTokens = 1024
	c.BodyTokens = 100
	c.OverlapTokens = 30
	c.LeadMaxTokens = 40
	c.ContextualAnchor = "title_lead_slot"
	c.IncludeTitleInLead = true
	c.DualLeadSegment = true

	ing := newIngester(c, "", nil)
	body := "First paragraph introduces the new northern terminal project and budget.\n\nSecond paragraph describes dredging schedules and environmental permits.\n\nThird paragraph outlines rail connections to inland logistics hubs."
	page, err := ing.SegmentAndEmbedPage(context.Background(), &quivrplugin.IngestRequest{
		Parts: []quivrplugin.IngestPart{{Key: "body", Role: "body", Text: body}},
		Page:  &quivrplugin.IngestPageRequest{Start: 0, MaxSegments: 16},
	})
	if err != nil {
		t.Fatalf("paged ingestion failed with overlap/lead enabled: %v", err)
	}
	if len(page.Segments) < 2 {
		t.Fatalf("expected >= 2 paged segments, got %d", len(page.Segments))
	}
	if got := page.Segments[0].End - page.Segments[0].Start; got <= c.LeadMaxTokens {
		t.Fatalf("expected LeadMaxTokens (%d) to be disabled on paged windows, got first segment len %d", c.LeadMaxTokens, got)
	}
	for i := 1; i < len(page.Segments); i++ {
		if page.Segments[i].Start != page.Segments[i-1].End {
			t.Fatalf("paged segments must cover code points contiguously without overlap: seg[%d]=[%d,%d) seg[%d]=[%d,%d)",
				i-1, page.Segments[i-1].Start, page.Segments[i-1].End, i, page.Segments[i].Start, page.Segments[i].End)
		}
	}
}

// Reference regex- and []rune-based implementations matching the original
// newsroom_pack.go logic, used for exact parity tests and paired benchmarks.
var (
	refReWireDateline       = regexp.MustCompile(`^[\p{Lu}0-9][\p{Lu}0-9\s,'-]{1,35}\s*\([^)]{2,25}\)\s*[-–—]\s*`)
	refReTrailingCredit     = regexp.MustCompile(`(?:\r?\n)[ \t]*[a-z]{2,4}/[a-z]{2,4}(?:/[a-z]{2,4})?[ \t]*$`)
	refReMarkdownHeading    = regexp.MustCompile(`(?m)^#{1,6}\s+`)
	refReMarkdownBlockquote = regexp.MustCompile(`(?m)^>\s+`)
	refReMarkdownLink       = regexp.MustCompile(`\[([^\]]+)\]\(https?://[^)\s]+\)`)
	refReBareURL            = regexp.MustCompile(`https?://\S+`)
	refReMarkdownEmphasis   = regexp.MustCompile(`\*{1,3}([^*\n]+)\*{1,3}`)
	refReMultiSpaces        = regexp.MustCompile(`[ \t]{2,}`)
	refReMultiNewlines      = regexp.MustCompile(`\n{3,}`)
)

func refNormalizeEditorialText(raw string, stripDateline bool) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return raw
	}
	if stripDateline {
		s = refReWireDateline.ReplaceAllString(s, "")
	}
	s = refReMarkdownLink.ReplaceAllString(s, "$1")
	s = refReBareURL.ReplaceAllString(s, "")
	s = refReMarkdownHeading.ReplaceAllString(s, "")
	s = refReMarkdownBlockquote.ReplaceAllString(s, "")
	s = refReMarkdownEmphasis.ReplaceAllString(s, "$1")
	s = refReTrailingCredit.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "()", "")
	s = refReMultiSpaces.ReplaceAllString(s, " ")
	s = refReMultiNewlines.ReplaceAllString(s, "\n\n")
	s = strings.TrimSpace(s)
	if s == "" {
		return raw
	}
	return s
}

func refExtractLeadSentence(body string) string {
	s := strings.TrimSpace(body)
	if s == "" {
		return ""
	}
	if idx := strings.Index(s, "\n\n"); idx > 0 {
		s = strings.TrimSpace(s[:idx])
	}
	runes := []rune(s)
	maxRunes := 280
	for i := 40; i < len(runes) && i < maxRunes; i++ {
		if strings.ContainsRune(".!?。！？", runes[i]) && (i+1 == len(runes) || unicode.IsSpace(runes[i+1])) {
			return strings.TrimSpace(string(runes[:i+1]))
		}
	}
	if len(runes) <= maxRunes {
		return s
	}
	cut := maxRunes
	for cut > 120 && !unicode.IsSpace(runes[cut-1]) {
		cut--
	}
	if cut <= 120 {
		cut = maxRunes
	}
	return strings.TrimSpace(string(runes[:cut]))
}

func TestNormalizeEditorialTextParity(t *testing.T) {
	cases := []struct {
		name string
		in   string
	}{
		{"empty", ""},
		{"spaces_only", "   \t\n  "},
		{"all_stripped_fallback", "PARIS (Agency) - "},
		{"clean_ascii", "Ministers finalized the cross-border rail treaty on Tuesday with unanimous backing."},
		{"clean_punctuation", "Issue #42: ratio > 1.5 (preliminary estimate, 2026) — details at noon."},
		{"clean_utf8", "Příliš žluťoučký kůň úpěl ďábelské ódy — регіональний саміт открыт."},
		{"dateline_ascii_hyphen", "PARIS (Agency) - Talks opened at dawn."},
		{"dateline_endash", "ZÜRICH (Agentur) – Markets rallied sharply."},
		{"dateline_emdash", "ČESKÝ KRUMLOV (Wire) — Regional festival opens today."},
		{"dateline_greek", "ΑΘΗΝΑ (Πρακτορείο) - Νέα συμφωνία υπεγράφη σήμερα."},
		{"dateline_cyrillic", "МОСКВА (ТАСС) — Переговоры продолжаются."},
		{"dateline_digits_punct", "2026 O'HARE, IL-NORTH (News Desk) - Operations resumed."},
		{"dateline_dot_rejected", "ST. LOUIS (Wire) - Period is outside dateline class."},
		{"dateline_lowercase_rejected", "Paris (Agency) - Not uppercase."},
		{"dateline_min_len_1_rejected", "A(AB) - Too short before paren."},
		{"dateline_min_len_2_ok", "AB(CD) - Minimum length."},
		{"dateline_max_35_plus_spaces", "A" + strings.Repeat("B", 35) + "   (CD) - Max 35 plus trailing spaces."},
		{"dateline_36_rejected", "A" + strings.Repeat("B", 36) + " (CD) - Exceeds 35 runes."},
		{"dateline_paren_1_rejected", "PARIS (A) - Paren too short."},
		{"dateline_paren_2_ok", "PARIS (AB) - Paren min 2."},
		{"dateline_paren_25_utf8_ok", "PARIS (" + strings.Repeat("č", 25) + ") - Paren 25 multibyte runes."},
		{"dateline_paren_26_utf8_rejected", "PARIS (" + strings.Repeat("č", 26) + ") - Paren 26 multibyte runes."},
		{"dateline_nested_paren_rejected", "PARIS (A(B)) - Nested paren."},
		{"dateline_newline_in_paren", "PARIS (Wire\nDesk) - Multiline paren."},
		{"dateline_vtab_not_re2_space", "PARIS (Wire)\v-\vBody text."},
		{"dateline_nbsp_not_re2_space", "PARIS (Wire)\u00a0-\u00a0Body text."},
		{"dateline_and_credit_only", "GENEVA (Wire) — Clean wire dispatch without markup.\n\nab/cd"},
		{"md_link_basic", "Read [official report](https://example.org/doc) and [summary](http://example.org/s)."},
		{"md_link_adjacent", "[one](http://a.test)[two](https://b.test/p?q=1&r=2)"},
		{"md_link_nested_open_bracket", "See [outer [inner](https://example.org/x) here."},
		{"md_link_empty_text", "Empty [](https://example.org/x) stays."},
		{"md_link_non_http", "Keep [mail](mailto:test@example.org) and [ftp](ftp://example.org/f)."},
		{"md_link_empty_url", "Keep [broken](https://) intact."},
		{"md_link_space_in_url", "Keep [broken](https://example.org/a b) and fix [ok](https://example.org/ok)."},
		{"md_link_extra_close_paren", "See [report](https://example.org/a)) done."},
		{"md_link_broken_then_valid", "[first](not-a-url) then [second](https://example.org/2)"},
		{"md_link_nested_link_in_url", "[foo](https://[bar](https://y.example.org))"},
		{"md_link_utf8", "Viz [Český článek](https://example.org/článek?x=1) dnes."},
		{"bare_url_basic", "Visit http://example.org/a and https://example.org/b?k=v#h now."},
		{"bare_url_empty_scheme", "Keep http:// and https:// alone."},
		{"bare_url_non_http", "Keep ftp://example.org/file intact."},
		{"bare_url_prefix_attached", "prefixhttp://example.org/a and https://ahttps://b"},
		{"bare_url_utf8_nbsp_vtab", "See https://example.org/a\u00a0tail and http://example.org/b\vtail end."},
		{"bare_url_in_parens", "See (https://example.org/doc) and ( https://example.org/doc ) and ()."},
		{"headings_1_to_7", "# H1\n## H2\n### H3\n#### H4\n##### H5\n###### H6\n####### H7\n#NoSpace"},
		{"headings_multiline_ws", "##\n\n# Title\n###  \t  Sub\nbody # not heading"},
		{"headings_crlf_vs_cr", "line1\r\n## CRLF Heading\r## CR Only"},
		{"headings_vtab_nbsp", "#\vVerticalTab\n#\u00a0NBSP"},
		{"blockquotes", "> Quote one\n>> Nested stays\n>NoSpace\n>\n> Quote two\nmid > stay"},
		{"heading_blockquote_order_1", "# > Both stripped in order"},
		{"heading_blockquote_order_2", "> # Only blockquote stripped"},
		{"emphasis_variants", "*one* **two** ***three*** *mixed*** ***mixed2*"},
		{"emphasis_four_five_stars", "****four* and *****five* and *foo****bar* and *foo**bar*"},
		{"emphasis_multiline_and_unmatched", "*across\nline* and single * star and ****"},
		{"emphasis_utf8", "*Příliš žluťoučký* and **東京ニュース** and ***Ελλάδα***"},
		{"trailing_credit_variants_1", "Body text.\n\nab/cd"},
		{"trailing_credit_variants_2", "Body text.\r\n  ab/cd/ef \t "},
		{"trailing_credit_variants_3", "Body text.\nabcd/efgh/ijkl"},
		{"trailing_credit_rejected_1", "ab/cd"},
		{"trailing_credit_rejected_2", "Body\na/bc"},
		{"trailing_credit_rejected_3", "Body\nabcde/fg"},
		{"trailing_credit_rejected_4", "Body\nAB/cd"},
		{"trailing_credit_rejected_5", "Body\nab/cd/ef/gh"},
		{"trailing_credit_rejected_6", "Body\nab/cd\n"},
		{"trailing_credit_double_cr", "Body\r\r\nab/cd"},
		{"trailing_credit_exposed_by_emphasis", "Body line\n*ab/cd*"},
		{"trailing_credit_exposed_by_url", "Body line\nab/cd https://example.org/x"},
		{"empty_parens_nested", "Keep nested (()) reduced once and strip () () here."},
		{"multi_spaces_and_tabs", "a  b\t\tc \td\t e\tf\u00a0\u00a0g"},
		{"multi_newlines", "p1\n\np2\n\n\np3\n\n\n\n\np4"},
		{"full_dirty_dispatch", "PARIS (Agency) - ## *Major summit opens in Geneva*\n\n> See [official report](https://example.org/doc) and () https://example.org/raw.   \t  More   details.\n\n\n\nSecond **paragraph** with   spaces.\r\n\tab/cd/ef  "},
	}

	for _, tc := range cases {
		for _, stripDateline := range []bool{true, false} {
			got := normalizeEditorialText(tc.in, stripDateline)
			want := refNormalizeEditorialText(tc.in, stripDateline)
			if got != want {
				t.Errorf("%s (stripDateline=%v):\n in:   %q\n got:  %q\n want: %q", tc.name, stripDateline, tc.in, got, want)
			}
		}
	}
}

func TestNormalizeEditorialTextZeroAllocFastPath(t *testing.T) {
	cleanCases := []struct {
		name          string
		in            string
		stripDateline bool
	}{
		{"clean_prose", "The agreement harmonizes freight corridors across twelve member states with new signaling standards.", true},
		{"clean_title", "European Rail Accord Signed (2026) — Issue #42", false},
		{"dateline_and_credit_only", "ČESKÝ KRUMLOV (Wire) — Regional festival opens today with guests from five countries.\n\nab/cd", true},
	}
	for _, tc := range cleanCases {
		allocs := testing.AllocsPerRun(100, func() {
			_ = normalizeEditorialText(tc.in, tc.stripDateline)
		})
		if allocs != 0 {
			t.Errorf("%s: expected 0 allocs on fast path, got %.1f", tc.name, allocs)
		}
	}
}

func TestExtractLeadSentenceParity(t *testing.T) {
	cases := []struct {
		name string
		in   string
	}{
		{"empty", ""},
		{"whitespace_only", "   \n\t  "},
		{"short_under_40", "Short headline without period"},
		{"short_with_period", "Short sentence ending early."},
		{"leading_double_newline", "\n\nFirst paragraph after leading blank line. Second sentence follows here for context."},
		{"multi_paragraph", "First paragraph has no early terminator but ends before double newline\n\nSecond paragraph should never appear."},
		{"abbrev_before_40", "Dr. Smith met officials at 10 a.m. in Geneva to finalize the cross-border rail agreement. Details followed later."},
		{"exact_rune_39_ignored", strings.Repeat("a", 39) + ". " + strings.Repeat("b", 30) + ". Tail."},
		{"exact_rune_40_matched", strings.Repeat("a", 40) + ". Tail sentence."},
		{"terminator_at_eof", strings.Repeat("a", 45) + "!"},
		{"terminator_no_space_ignored", strings.Repeat("a", 45) + ".NextWordWithoutSpace and more text after."},
		{"question_and_tab", strings.Repeat("a", 42) + "?\tNext sentence here."},
		{"exclamation_and_nbsp", strings.Repeat("a", 42) + "!\u00a0Next sentence after NBSP."},
		{"cjk_fullwidth_period_space", strings.Repeat("東", 42) + "。 次の文が続きます。"},
		{"cjk_fullwidth_period_ideographic_space", strings.Repeat("東", 42) + "。\u3000次の文が続きます。"},
		{"cjk_fullwidth_no_space", strings.Repeat("東", 42) + "。次の文が続きます"},
		{"cjk_excl_question", strings.Repeat("京", 45) + "！ 続き and " + strings.Repeat("都", 10) + "？ 終わり"},
		{"exact_280_runes_no_punct", strings.Repeat("a", 280)},
		{"exact_280_runes_utf8", strings.Repeat("č", 280)},
		{"exact_281_runes_no_space", strings.Repeat("a", 281)},
		{"exact_279_terminator_space", strings.Repeat("a", 279) + ". trailing text"},
		{"exact_280_terminator_space", strings.Repeat("a", 280) + ". trailing text"},
		{"snap_space_at_119_ignored", strings.Repeat("a", 119) + " " + strings.Repeat("b", 200)},
		{"snap_space_at_120_used", strings.Repeat("a", 120) + " " + strings.Repeat("b", 200)},
		{"snap_space_at_121_used", strings.Repeat("a", 121) + " " + strings.Repeat("b", 200)},
		{"snap_space_at_279_used", strings.Repeat("a", 279) + " " + strings.Repeat("b", 40)},
		{"snap_unicode_space_utf8", strings.Repeat("ř", 150) + "\u3000" + strings.Repeat("ž", 160)},
		{"snap_emoji_4byte_runes", strings.Repeat("🚀", 130) + " " + strings.Repeat("🌍", 180)},
		{"long_paragraph_with_words", strings.Repeat("word ", 90)},
	}

	for _, tc := range cases {
		got := extractLeadSentence(tc.in)
		want := refExtractLeadSentence(tc.in)
		if got != want {
			t.Errorf("%s:\n got:  %q\n want: %q", tc.name, got, want)
		}
	}

	// Streaming extractLeadSentence must never allocate.
	for _, tc := range cases {
		allocs := testing.AllocsPerRun(50, func() {
			_ = extractLeadSentence(tc.in)
		})
		if allocs != 0 {
			t.Errorf("%s: expected 0 allocs in extractLeadSentence, got %.1f", tc.name, allocs)
		}
	}
}

func TestEditorialTextAndLeadDifferentialParity(t *testing.T) {
	rng := rand.New(rand.NewPCG(42, 99))
	editorialTokens := []string{
		"PARIS (Agency) - ", "ČESKÝ KRUMLOV (Wire) — ", "ZÜRICH (AB) – ", "2026 CITY, ST' (Desk) - ",
		"Paris (Agency) - ", "A(B) - ", "#", "##", "### ", "####### ", ">", "> ", ">> ",
		"[", "]", "(", ")", "()", "](", "http://", "https://", "ftp://",
		"*", "**", "***", "****", " ", "  ", "\t", "\t\t", "\n", "\n\n", "\n\n\n", "\r\n", "\r", "\v", "\f", "\u00a0",
		"word", "Český", "東京", "Αθήνα", "🚀", "ab/cd", "ab/cd/ef", "abcde/fg", "AB/cd", "example.org/p?a=1",
	}
	for i := 0; i < 400; i++ {
		var sb strings.Builder
		nToks := rng.IntN(25)
		for j := 0; j < nToks; j++ {
			sb.WriteString(editorialTokens[rng.IntN(len(editorialTokens))])
		}
		in := sb.String()
		for _, stripDateline := range []bool{true, false} {
			got := normalizeEditorialText(in, stripDateline)
			want := refNormalizeEditorialText(in, stripDateline)
			if got != want {
				t.Fatalf("diff iter %d (stripDateline=%v):\n in:   %q\n got:  %q\n want: %q", i, stripDateline, in, got, want)
			}
		}
	}

	leadTokens := []string{
		"word", "longerword", "Příliš", "東京", "🚀", "a",
		".", "!", "?", "。", "！", "？",
		" ", "\t", "\n", "\n\n", "\u00a0", "\u3000", "\v",
	}
	for i := 0; i < 400; i++ {
		var sb strings.Builder
		nToks := rng.IntN(120)
		for j := 0; j < nToks; j++ {
			sb.WriteString(leadTokens[rng.IntN(len(leadTokens))])
		}
		in := sb.String()
		got := extractLeadSentence(in)
		want := refExtractLeadSentence(in)
		if got != want {
			t.Fatalf("lead diff iter %d:\n in:   %q\n got:  %q\n want: %q", i, in, got, want)
		}
	}
}

var newsroomBenchSink string

func BenchmarkNormalizeEditorialText(b *testing.B) {
	cleanBody := strings.Repeat("The agreement harmonizes freight corridors across twelve member states with updated signaling standards and shared timetables. ", 8)
	dirtyWire := "PARIS (Agency) - ## *Major summit opens in Geneva*\n\n" +
		"> Ministers reviewed [the official report](https://example.org/reports/2026/summit) and supplemental filings https://example.org/raw/12345 () before voting.\n\n\n\n" +
		"### Key Takeaways\n\n" +
		"Delegates emphasized **cross-border coordination**   and   ***long-term funding*** across   all regional corridors. " +
		"Additional background is available at http://example.org/archive/briefing for participating agencies.\n\n\n" +
		"Ratification votes begin next quarter in national parliaments.\r\n  ab/cd/ef  "
	utf8Wire := "ČESKÝ KRUMLOV (Wire) — ## *Regionální dopravní dohoda byla podepsána*\n\n" +
		"Ministři představili [podrobnou zprávu](https://example.org/zpráva/2026) a doplňující dokumenty https://example.org/příloha () pro všechny kraje.\n\n\n" +
		"Nový harmonogram zahrnuje **modernizaci tratí**   a   *sdílené dispečinky* v příštích pěti letech.\n\nxy/zw"

	inputs := []struct {
		name string
		text string
	}{
		{"Clean", cleanBody},
		{"DirtyWire", dirtyWire},
		{"UTF8Wire", utf8Wire},
	}

	for _, tc := range inputs {
		b.Run(tc.name+"/Before", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				newsroomBenchSink = refNormalizeEditorialText(tc.text, true)
			}
		})
		b.Run(tc.name+"/After", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				newsroomBenchSink = normalizeEditorialText(tc.text, true)
			}
		})
	}
}

func BenchmarkExtractLeadSentence(b *testing.B) {
	shortLeadInLongPara := "Ministers finalized the cross-border rail treaty on Tuesday after months of negotiations. " +
		strings.Repeat("The agreement harmonizes freight corridors across twelve member states with updated signaling standards and depot upgrades. ", 12)
	longParaSnap := strings.Repeat("comprehensive regional infrastructure modernization initiative across twelve participating member states ", 12)
	utf8Lead := "Příliš žluťoučký kůň úpěl ďábelské ódy během slavnostního zahájení mezinárodního železničního fóra! " +
		strings.Repeat("東京と大阪を結ぶ新しい貨物輸送計画について詳細な協議が続いています。", 10)

	inputs := []struct {
		name string
		text string
	}{
		{"ShortSentenceInLongPara", shortLeadInLongPara},
		{"LongParagraphSnap", longParaSnap},
		{"UTF8Multibyte", utf8Lead},
	}

	for _, tc := range inputs {
		b.Run(tc.name+"/Before", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				newsroomBenchSink = refExtractLeadSentence(tc.text)
			}
		})
		b.Run(tc.name+"/After", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				newsroomBenchSink = extractLeadSentence(tc.text)
			}
		})
	}
}
