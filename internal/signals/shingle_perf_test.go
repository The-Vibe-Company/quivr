package signals

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// Reference implementations of the pre-optimization foldText, foldTokens, and
// shingles algorithms for bit-exact parity verification.

var refLigatures = strings.NewReplacer("œ", "oe", "Œ", "oe", "æ", "ae", "Æ", "ae", "ß", "ss")

func refIsWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r)
}

func refIsSeparator(r rune) bool { return !refIsWordRune(r) }

func refFoldText(text string) string {
	return strings.Map(func(r rune) rune {
		if r == 'ـ' || unicode.Is(unicode.Mn, r) {
			return -1
		}
		return unicode.ToLower(r)
	}, norm.NFKD.String(refLigatures.Replace(text)))
}

func refFoldTokens(text string) []string {
	return strings.FieldsFunc(refFoldText(text), refIsSeparator)
}

func refShingles(title, lead string) []uint64 {
	words := refFoldTokens(title + "\n" + lead)
	if len(words) == 0 {
		return nil
	}
	n := min(shingleSize, len(words))
	out := make([]uint64, 0, len(words)-n+1)
	for i := 0; i+n <= len(words); i++ {
		h := uint64(fnvOffset64)
		for j, w := range words[i : i+n] {
			if j > 0 {
				h = (h ^ ' ') * fnvPrime64
			}
			for k := 0; k < len(w); k++ {
				h = (h ^ uint64(w[k])) * fnvPrime64
			}
		}
		out = append(out, h)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func TestFoldAndShingleParity(t *testing.T) {
	texts := []struct {
		name string
		in   string
	}{
		{"empty", ""},
		{"spaces only", "   \t\n\r  "},
		{"punctuation only", "---...!!!???___///"},
		{"ascii lowercase", "the council approved a five year transit budget of 120 million"},
		{"ascii uppercase", "THE COUNCIL APPROVED A FIVE YEAR TRANSIT BUDGET OF 120 MILLION"},
		{"ascii mixed case short", "Riverside Budget 2026"},
		{"ascii mixed case long", strings.Repeat("The Regional Council Approved 120 Million For Two New Tram Lines. ", 8)},
		{"ascii digits and underscores", "item_01 foo_BAR baz99 42_bottles"},
		{"ascii all printable", " !\"#$%&'()*+,-./0123456789:;<=>?@ABCDEFGHIJKLMNOPQRSTUVWXYZ[\\]^_`abcdefghijklmnopqrstuvwxyz{|}~"},
		{"ascii control bytes", "\x00\x01\x07\x08\x09\x0a\x0b\x0c\x0d\x1fABC\x7fdef"},
		{"french ligatures lower and upper", "Les Œuvres de cœur et d'œuf à l'école d'Æther et d'æon"},
		{"german eszett and umlauts", "Die Große Straße in München überquert die Brücke für Fußgänger"},
		{"ligature at start", "œuf"},
		{"ligature at end", "cœur"},
		{"ligature at final two bytes", "aß"},
		{"all ligatures contiguous", "œŒæÆß"},
		{"overlapping invalid ligature lead bytes", "foo\xc3\xc3\x86bar \xc5\xc5\x93baz \xc3\xc3\x9f"},
		{"french accents without ligatures", "Le conseil de Riverside a adopté mardi un plan d'été à très grande échelle"},
		{"spanish accents without ligatures", "El consejo aprobó un presupuesto de tránsito para cinco años en la región"},
		{"compatibility ligature fi and fullwidth", "THE CAFÉ offers a ﬁnal ﬂight with Ｆｕｌｌｗｉｄｔｈ １２３ and ²superscript"},
		{"combining marks decomposed", "Cafe\u0301 re\u0301sume\u0301 nai\u0308ve co\u0308operate"},
		{"leading combining mark", "\u0301hello \u0308world"},
		{"trailing combining mark", "hello\u0301 world\u0308"},
		{"only combining marks and tatweel", "\u0301\u0308ـ\u064e\u064f\u0650ـ"},
		{"arabic with tatweel and tashkeel", "السَّلَامُ عَلَيْكُمْ وَرَحْمَةُ اللَّهِ — تـطـوِيـلٌ كَثِيرٌ في الخَـبَـرِ"},
		{"arabic indic digits", "ميزانية ٢٠٢٦ تبلغ ١٢٠ مليون"},
		{"ascii prefix then unicode", strings.Repeat("plain ascii words here ", 30) + "CAFÉ Œuvres Straße"},
		{"ascii prefix then unicode inside word", "one two three fooÉbar baz"},
		{"ascii prefix then combining mark on word", "one two three hello\u0301 world"},
		{"ascii prefix then nbsp", "one two three foo\u00a0bar baz"},
		{"spacing combining mark Mc", "hello \u093eworld foo\u093ebar"},
		{"em dash and curly quotes no ligatures", "Council — “approved” the plan’s 5-year budget"},
		{"invalid utf8 isolated", "hello \xff world \x80 test \xc3 end"},
		{"invalid utf8 partial ligature lead", "foo \xc3bar \xc5baz \xc3\x20\xc5\x20"},
		{"invalid utf8 before ligature", "\xffœuf \x80ß"},
		{"exact 64 byte ascii mixed", "Abcdefghijklmnopqrstuvwxyz0123456789Abcdefghijklmnopqrstuvwxyz01"},
		{"exact 65 byte ascii mixed", "Abcdefghijklmnopqrstuvwxyz0123456789Abcdefghijklmnopqrstuvwxyz012"},
		{"over 64 words ascii", strings.Repeat("Alpha beta Gamma delta Epsilon ", 20)},
	}

	for _, tc := range texts {
		t.Run("foldText/"+tc.name, func(t *testing.T) {
			got := foldText(tc.in)
			want := refFoldText(tc.in)
			if got != want {
				t.Errorf("foldText(%q) = %q, want %q", tc.in, got, want)
			}
		})
		t.Run("foldTokens/"+tc.name, func(t *testing.T) {
			got := foldTokens(tc.in)
			want := refFoldTokens(tc.in)
			if !slices.Equal(got, want) {
				t.Errorf("foldTokens(%q) = %q, want %q", tc.in, got, want)
			}
		})
	}

	// Exhaustive check of all 128 ASCII code points for isWordRune and foldText.
	for b := range 128 {
		r := rune(b)
		if got, want := isWordRune(r), refIsWordRune(r); got != want {
			t.Errorf("isWordRune(0x%02x) = %v, want %v", b, got, want)
		}
		s := string([]byte{byte(b)})
		if got, want := foldText(s), refFoldText(s); got != want {
			t.Errorf("foldText(0x%02x) = %q, want %q", b, got, want)
		}
	}

	// Paired title + lead shingle parity cases.
	pairs := []struct {
		name        string
		title, lead string
	}{
		{"both empty", "", ""},
		{"empty title", "", "The Riverside regional council voted on Tuesday to approve a transit budget"},
		{"empty lead", "Riverside council approves five year transit budget", ""},
		{"separators only", "   ---   ", "!!! ???"},
		{"under 5 words split across title and lead", "Two words", "and two"},
		{"exact 5 words split across title and lead", "One two", "three four five"},
		{"6 words split across title and lead", "Alpha Beta", "Gamma Delta Epsilon Zeta"},
		{"single word title and lead", "Hello", "World"},
		{"duplicate shingles", "a b c d e a b c d e", "a b c d e"},
		{"ascii title and lead", wireTitle, wireLead},
		{"ascii title unicode lead", "Transit Plan", "Les Œuvres de cœur à l'école et la Große Straße"},
		{"unicode title ascii lead", "Les Œuvres de cœur", "The Riverside regional council voted on Tuesday to approve a budget"},
		{"french accents and ligatures", "Le cœur d'un été à l'école", "Les Œuvres et l'æon ont été présentés au café près du port mardi"},
		{"german eszett", "Große Straße in München", "Die Fußgänger überqueren die Brücke über den Fluss seit fünf Jahren"},
		{"arabic tatweel and tashkeel", "خَـبَـرٌ عَـاجِـلٌ في المَـدِيـنَـةِ", "أَعْلَنَ المَجْلِسُ المَحَلِّيُّ عَنْ مِيزَانِيَّةِ النَّقْلِ العَامِّ لِخَمْسِ سَنَوَاتٍ"},
		{"lead starts with combining mark", "Hello world", "\u0301foo bar baz qux"},
		{"lead starts with spacing mark Mc", "Hello world", "\u093efoo bar baz qux"},
		{"title ends with incomplete utf8 lead starts with continuation", "alpha beta \xc3", "\xa6 gamma delta epsilon"},
		{"title ends with ligature lead starts with ligature", "one two cœur", "œuf ß four five"},
		{"mixed quotes and punctuation", `Council says "Yes, 100%"`, `A spokesperson noted: « Les œuvres — très bien! »`},
	}

	for _, tc := range pairs {
		t.Run("shingles/"+tc.name, func(t *testing.T) {
			got := shingles(tc.title, tc.lead)
			want := refShingles(tc.title, tc.lead)
			if (got == nil) != (want == nil) || !slices.Equal(got, want) {
				t.Errorf("shingles(%q, %q) = %v (nil=%v), want %v (nil=%v)",
					tc.title, tc.lead, got, got == nil, want, want == nil)
			}
		})
	}
}

func TestFoldAndShingleRandomizedParity(t *testing.T) {
	rng := rand.New(rand.NewPCG(42, 99))
	alphabet := []string{
		"a", "b", "Z", "M", "0", "9", " ", "\n", ",", ".", "-", "_", "'",
		"é", "É", "è", "ü", "ñ", "ç",
		"œ", "Œ", "æ", "Æ", "ß",
		"ﬁ", "²", "\u00a0", "\u0301", "\u0308", "\u093e",
		"ـ", "م", "َ", "ُ", "ِ", "س", "ل", "ا", "٢",
		"\xff", "\xc3", "\xc5", "\x80",
	}
	gen := func(n int) string {
		var sb strings.Builder
		for range n {
			sb.WriteString(alphabet[rng.IntN(len(alphabet))])
		}
		return sb.String()
	}

	for range 300 {
		title := gen(rng.IntN(25))
		lead := gen(rng.IntN(80))
		if got, want := foldText(lead), refFoldText(lead); got != want {
			t.Fatalf("foldText(%q) = %q, want %q", lead, got, want)
		}
		if got, want := foldTokens(lead), refFoldTokens(lead); !slices.Equal(got, want) {
			t.Fatalf("foldTokens(%q) = %q, want %q", lead, got, want)
		}
		gotS, wantS := shingles(title, lead), refShingles(title, lead)
		if (gotS == nil) != (wantS == nil) || !slices.Equal(gotS, wantS) {
			t.Fatalf("shingles(%q, %q) mismatch:\n got %v\nwant %v", title, lead, gotS, wantS)
		}
	}
}

func TestASCIIFastPathAllocs(t *testing.T) {
	if allocs := testing.AllocsPerRun(100, func() {
		benchSinkStr = foldText(benchLeadLower)
	}); allocs != 0 {
		t.Errorf("foldText(lowercase ASCII) allocs = %v, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(100, func() {
		benchSinkStr = foldText(benchLeadASCII)
	}); allocs > 1 {
		t.Errorf("foldText(mixed ASCII) allocs = %v, want <= 1", allocs)
	}
	if allocs := testing.AllocsPerRun(100, func() {
		benchSinkTokens = foldTokens(benchLeadLower)
	}); allocs > 1 {
		t.Errorf("foldTokens(lowercase ASCII) allocs = %v, want <= 1", allocs)
	}
	if allocs := testing.AllocsPerRun(100, func() {
		benchSinkHashes = shingles(benchTitleASCII, benchLeadASCII)
	}); allocs > 1 {
		t.Errorf("shingles(ASCII) allocs = %v, want <= 1", allocs)
	}
}

const (
	benchTitleASCII   = "Riverside Council Approves 120 Million Five-Year Public Transit Budget"
	benchLeadASCII    = "The Riverside regional council voted on Tuesday to approve a transit budget of 120 million for the next five years, funding two new tram lines, renewing the bus fleet across the northern districts, and keeping fares frozen without raising local taxes. Councillors backed the spending plan after a three-hour debate in the main chamber."
	benchLeadLower    = "the riverside regional council voted on tuesday to approve a transit budget of 120 million for the next five years funding two new tram lines renewing the bus fleet across the northern districts and keeping fares frozen without raising local taxes councillors backed the spending plan after a three hour debate in the main chamber"
	benchTitleAccents = "Le conseil de Riverside adopte le budget des transports"
	benchLeadAccents  = "Le conseil a voté mardi son budget de 120 millions pour les cinq prochaines années, finançant deux nouvelles lignes de tramway, renouvelant la flotte de bus dans les quartiers nord et gèlant les tarifs sans augmenter les impôts locaux après un long débat."
	benchTitleLig     = "Les Œuvres de cœur sur la Große Straße"
	benchLeadLig      = "Les Œuvres de cœur et d'œuf ont été présentées sur la Große Straße pour les Fußgänger et les visiteurs venus d'Æther après un débat de trois heures au conseil régional de la ville."
	benchTitleArabic  = "المَـجْـلِـسُ المَـحَـلِّـيُّ يُـقِـرُّ مِـيـزَانِـيَّـةَ النَّـقْـلِ"
	benchLeadArabic   = "أَعْلَنَ المَجْلِسُ الإِقْلِيمِيُّ يَوْمَ الثُّلَاثَاءِ عَنِ المُوافَقَةِ عَلَى مِيزَانِيَّةِ النَّقْلِ العَامِّ البَالِغَةِ ١٢٠ مِلْيُونًا لِلسَّنَوَاتِ الخَمْسِ المُقْبِلَةِ مَعَ تـطـوِيـرِ خُطُوطِ الحَافِلَاتِ وَتَثْبِيتِ الأَسْعَارِ."
)

var (
	benchSinkStr    string
	benchSinkTokens []string
	benchSinkHashes []uint64
)

func BenchmarkFoldText_ASCII_Lower(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		benchSinkStr = foldText(benchLeadLower)
	}
}

func BenchmarkFoldText_ASCII_Mixed(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		benchSinkStr = foldText(benchLeadASCII)
	}
}

func BenchmarkFoldText_Unicode_Accents(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		benchSinkStr = foldText(benchLeadAccents)
	}
}

func BenchmarkFoldText_Unicode_Ligatures(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		benchSinkStr = foldText(benchLeadLig)
	}
}

func BenchmarkFoldText_Arabic_Tatweel(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		benchSinkStr = foldText(benchLeadArabic)
	}
}

func BenchmarkFoldTokens_ASCII_Lower(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		benchSinkTokens = foldTokens(benchLeadLower)
	}
}

func BenchmarkFoldTokens_ASCII_Mixed(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		benchSinkTokens = foldTokens(benchLeadASCII)
	}
}

func BenchmarkFoldTokens_Unicode_Accents(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		benchSinkTokens = foldTokens(benchLeadAccents)
	}
}

func BenchmarkFoldTokens_Unicode_Ligatures(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		benchSinkTokens = foldTokens(benchLeadLig)
	}
}

func BenchmarkShingles_ASCII(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		benchSinkHashes = shingles(benchTitleASCII, benchLeadASCII)
	}
}

func BenchmarkShingles_Unicode_Accents(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		benchSinkHashes = shingles(benchTitleAccents, benchLeadAccents)
	}
}

func BenchmarkShingles_Unicode_Ligatures(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		benchSinkHashes = shingles(benchTitleLig, benchLeadLig)
	}
}

func BenchmarkShingles_Arabic(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		benchSinkHashes = shingles(benchTitleArabic, benchLeadArabic)
	}
}
