package plugin

import (
	"math/rand"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

var referenceLigatures = strings.NewReplacer("œ", "oe", "æ", "ae", "Œ", "oe", "Æ", "ae")

// referenceFoldWord is the original Unicode fold: ASCII fast path, then
// lowercase, ligature expansion, NFD, mark stripping, and letter/digit filter.
// It is the parity oracle for foldWord.
func referenceFoldWord(s string) string {
	allASCII := true
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			allASCII = false
			break
		}
	}
	if allASCII {
		var b strings.Builder
		for i := 0; i < len(s); i++ {
			c := s[i]
			switch {
			case c >= 'A' && c <= 'Z':
				b.WriteByte(c + ('a' - 'A'))
			case (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9'):
				b.WriteByte(c)
			}
		}
		return b.String()
	}
	s = referenceLigatures.Replace(strings.ToLower(s))
	var b strings.Builder
	for _, r := range norm.NFD.String(s) {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func referenceHasSuffix(s []rune, n int, suffix string) bool {
	m := len(suffix)
	if n < m {
		return false
	}
	for i := 0; i < m; i++ {
		if s[n-m+i] != rune(suffix[i]) {
			return false
		}
	}
	return true
}

// referenceFrenchLightStem is the original []rune stemmer, the parity oracle
// for frenchLightStem.
func referenceFrenchLightStem(word string) string {
	s := []rune(word)
	n := len(s)
	if n <= 3 {
		return word
	}
	allDigits := true
	for _, r := range s {
		if !unicode.IsDigit(r) {
			allDigits = false
			break
		}
	}
	if allDigits {
		return word
	}
	ends := func(suffix string) bool { return referenceHasSuffix(s, n, suffix) }
	if n > 5 && s[n-1] == 'x' {
		if s[n-3] == 'a' && s[n-2] == 'u' && s[n-4] != 'e' {
			s[n-2] = 'l'
		}
		n--
	}
	if n > 3 && s[n-1] == 'x' {
		n--
	}
	if n > 3 && s[n-1] == 's' {
		n--
	}
	switch {
	case n > 9 && ends("issement"):
		n -= 6
		s[n-1] = 'r'
	case n > 8 && ends("issant"):
		n -= 4
		s[n-1] = 'r'
	case n > 6 && ends("ement"):
		n -= 4
		if n > 3 && ends("ive") {
			n--
			s[n-1] = 'f'
		}
	case n > 11 && ends("ficatrice"):
		n -= 5
		s[n-2], s[n-1] = 'e', 'r'
	case n > 10 && ends("ficateur"):
		n -= 4
		s[n-2], s[n-1] = 'e', 'r'
	case n > 9 && ends("catrice"):
		n -= 3
		s[n-4], s[n-3], s[n-2] = 'q', 'u', 'e'
	case n > 8 && ends("cateur"):
		n -= 2
		s[n-4], s[n-3], s[n-2], s[n-1] = 'q', 'u', 'e', 'r'
	case n > 8 && ends("atrice"):
		n -= 4
		s[n-2], s[n-1] = 'e', 'r'
	case n > 7 && ends("ateur"):
		n -= 3
		s[n-2], s[n-1] = 'e', 'r'
	default:
		if n > 6 && ends("trice") {
			n--
			s[n-3], s[n-2], s[n-1] = 'e', 'u', 'r'
		}
		switch {
		case n > 5 && ends("ieme"):
			n -= 4
		case n > 7 && ends("teuse"):
			n -= 2
			s[n-1] = 'r'
		case n > 6 && ends("teur"):
			n--
			s[n-1] = 'r'
		case n > 5 && ends("euse"):
			n -= 2
		case n > 8 && ends("ere"):
			n--
			s[n-2] = 'e'
		case n > 7 && ends("ive"):
			n--
			s[n-1] = 'f'
		case n > 4 && (ends("folle") || ends("molle")):
			n -= 2
			s[n-1] = 'u'
		case n > 9 && ends("nnelle"):
			n -= 5
		case n > 9 && ends("nnel"):
			n -= 3
		default:
			if n > 4 && ends("ete") {
				n--
				s[n-2] = 'e'
			}
			if n > 8 && ends("ique") {
				n -= 4
			}
			switch {
			case n > 8 && ends("esse"):
				n -= 3
			case n > 7 && ends("inage"):
				n -= 3
			case n > 9 && ends("isation"):
				n -= 7
				if n > 5 && ends("ual") {
					s[n-2] = 'e'
				}
			case n > 9 && ends("isateur"):
				n -= 7
			case n > 8 && (ends("ation") || ends("ition")):
				n -= 5
			}
		}
	}
	s = s[:n]
	if len(s) > 4 {
		out := s[:1]
		for _, r := range s[1:] {
			if r != out[len(out)-1] || !unicode.IsLetter(r) {
				out = append(out, r)
			}
		}
		s = out
	}
	if len(s) > 4 && referenceHasSuffix(s, len(s), "ie") {
		s = s[:len(s)-2]
	}
	if len(s) > 4 {
		if s[len(s)-1] == 'r' {
			s = s[:len(s)-1]
		}
		if s[len(s)-1] == 'e' {
			s = s[:len(s)-1]
		}
		if s[len(s)-1] == 'e' {
			s = s[:len(s)-1]
		}
		if s[len(s)-1] == s[len(s)-2] && unicode.IsLetter(s[len(s)-1]) {
			s = s[:len(s)-1]
		}
	}
	return string(s)
}

func checkFold(t *testing.T, in string) {
	t.Helper()
	if got, want := foldWord(in), referenceFoldWord(in); got != want {
		t.Fatalf("foldWord(%q) = %q, want %q", in, got, want)
	}
}

func checkStem(t *testing.T, in string) {
	t.Helper()
	if got, want := frenchLightStem(in), referenceFrenchLightStem(in); got != want {
		t.Fatalf("frenchLightStem(%q) = %q, want %q", in, got, want)
	}
}

// foldEdgeRunes are runes outside the table that must take the NFD path:
// combining marks, letters whose lowercase or decomposition matters, other
// scripts, digits from other scripts, and the replacement character.
var foldEdgeRunes = []rune{
	0x00AA, 0x00B2, 0x00B5, 0x00BA, 0x00BF, // ª ² µ º ¿ just below the table
	0x0180, 0x01C4, 0x01C5, 0x01F1, 0x0218, 0x0237, // just above the table
	0x0300, 0x0301, 0x0302, 0x0308, 0x0327, 0x0345, // combining marks
	0x0391, 0x03A3, 0x03C2, 0x0410, 0x0451, 0x05D0, 0x0627, 0x0660, // Greek, Cyrillic, Hebrew, Arabic
	0x0903, 0x0966, 0x1E9E, 0x1EA0, 0x1EF9, 0x2160, 0x212A, 0x212B, // Mc mark, Devanagari, ẞ, Vietnamese, numerals, Kelvin, Ångström
	0xFB01, 0xFF21, 0xFF10, 0x3042, 0x4E2D, 0x1F600, utf8.RuneError,
}

func TestFoldWordParitySingleRunes(t *testing.T) {
	for r := rune(0); r <= 0x024F; r++ {
		checkFold(t, string(r))
	}
	for _, r := range foldEdgeRunes {
		checkFold(t, string(r))
	}
}

// TestFoldWordParityTableInContext puts every Latin-1 and Latin Extended-A
// rune between ASCII letters, digits, punctuation, ligatures, and combining
// marks, before and after.
func TestFoldWordParityTableInContext(t *testing.T) {
	contexts := []string{"", "a", "Z", "7", "-", "'", "’", " ", "é", "Œ", "æ", "́", "̧́", "Ω", "ß"}
	for r := rune(0x00A0); r <= 0x017F; r++ {
		for _, pre := range contexts {
			for _, post := range contexts {
				checkFold(t, pre+string(r)+post)
			}
		}
	}
}

// TestFoldWordParityPairs covers every ordered pair over ASCII printable,
// Latin-1, and Latin Extended-A.
func TestFoldWordParityPairs(t *testing.T) {
	var runes []rune
	for r := rune(0x20); r <= 0x017F; r++ {
		if r >= 0x7F && r < 0xA0 {
			continue
		}
		runes = append(runes, r)
	}
	for _, a := range runes {
		for _, b := range runes {
			checkFold(t, string([]rune{a, b}))
		}
	}
}

func TestFoldWordExpected(t *testing.T) {
	cases := map[string]string{
		"":             "",
		"abc123":       "abc123",
		"Déjà-Vu!":     "dejavu",
		"Œuvre":        "oeuvre",
		"cœur":         "coeur",
		"Æsir":         "aesir",
		"ex-æquo":      "exaequo",
		"ÉLYSÉE":       "elysee",
		"garçon":       "garcon",
		"Noël":         "noel",
		"Straße":       "straße",
		"Łódź":         "łodz",
		"Ørsted":       "ørsted",
		"İstanbul":     "istanbul",
		"été":        "ete",
		"Ελλάδα":       "ελλαδα",
		"l’État":       "letat",
		"2024×3":       "20243",
		"\xffcafé\xfe": "cafe",
		"naïve façon":  "naivefacon",
	}
	for in, want := range cases {
		if got := foldWord(in); got != want {
			t.Errorf("foldWord(%q) = %q, want %q", in, got, want)
		}
		checkFold(t, in)
	}
}

func TestFoldWordParityRandom(t *testing.T) {
	alphabet := []rune("aZ09 -'.,éÈçÇàÂîÏôÖùÛÿŸœŒæÆßøÐþ×÷ıİſĳ̧́̈ΑωЖ中 ’")
	rng := rand.New(rand.NewSource(34388))
	buf := make([]rune, 0, 16)
	for i := 0; i < 50000; i++ {
		buf = buf[:0]
		for j := rng.Intn(12); j >= 0; j-- {
			buf = append(buf, alphabet[rng.Intn(len(alphabet))])
		}
		checkFold(t, string(buf))
	}
	for i := 0; i < 5000; i++ {
		b := make([]byte, rng.Intn(10))
		rng.Read(b)
		checkFold(t, string(b))
	}
}

// stemSuffixes holds every suffix the stemmer tests, plus plural and -aux
// variants, so each branch is hit at, below, and above its length threshold.
var stemSuffixes = []string{
	"issement", "issant", "ement", "ivement", "ficatrice", "ficateur", "catrice", "cateur",
	"atrice", "ateur", "trice", "ieme", "teuse", "teur", "euse", "ere", "ive", "folle", "molle",
	"nnelle", "nnel", "ete", "ique", "esse", "inage", "isation", "ualisation", "isateur",
	"ation", "ition", "ie", "er", "ee", "aux", "eaux", "x", "s", "ll", "nn", "123", "",
}

var stemStems = []string{"", "a", "b", "ba", "abc", "mmm", "lisi", "progr", "naturel", "internation", "rr9", "é", "çà"}

func TestFrenchLightStemParityBranches(t *testing.T) {
	for _, stem := range stemStems {
		for _, suf := range stemSuffixes {
			for _, tail := range []string{"", "s", "x", "aux", "sx"} {
				checkStem(t, stem+suf+tail)
			}
		}
	}
}

func TestFrenchLightStemParityWords(t *testing.T) {
	words := []string{
		"chevaux", "travaux", "beaux", "eaux", "rapidement", "activement", "finissement", "finissant",
		"amplificatrice", "amplificateur", "communicatrice", "communicateur", "creatrice", "createur",
		"actrices", "deuxieme", "chanteuse", "chanteur", "heureuse", "premiere", "sportive", "folles",
		"molles", "personnelle", "personnel", "societe", "politique", "politiques", "jeunesse",
		"jardinage", "actualisation", "normalisation", "organisateur", "information", "competition",
		"pharmacie", "appelle", "elle", "tous", "2024", "12345", "4g5g", "covid19", "aaaa", "aaaaa",
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", strings.Repeat("ation", 6), strings.Repeat("ation", 7),
		strings.Repeat("ab", 16), strings.Repeat("ab", 16) + "s", "élévation", "ßßßßß", "øøøøør",
		"straße", "ελληνικα", "١٢٣٤٥", "١٢٣٤x", "\xff\xfe\xfd\xfc", "ÉCOLE", "ECOLES", "Chevaux",
	}
	for _, w := range words {
		checkStem(t, w)
	}
}

// TestFrenchLightStemParityExhaustive stems every word up to length 6 over a
// small alphabet that hits the x/s, -aux, -ie, r/e trimming, and dedup rules.
func TestFrenchLightStemParityExhaustive(t *testing.T) {
	alphabet := "aeiurxsl1"
	maxLen := 6
	if testing.Short() {
		maxLen = 5
	}
	buf := make([]byte, 0, maxLen)
	var walk func()
	walk = func() {
		checkStem(t, string(buf))
		if len(buf) == maxLen {
			return
		}
		for i := 0; i < len(alphabet); i++ {
			buf = append(buf, alphabet[i])
			walk()
			buf = buf[:len(buf)-1]
		}
	}
	walk()
}

func TestFrenchLightStemParityRandom(t *testing.T) {
	rng := rand.New(rand.NewSource(5))
	pieces := append(append([]string{}, stemSuffixes...), "a", "e", "i", "r", "u", "q", "é", "ç", "Ω", "9")
	for i := 0; i < 50000; i++ {
		var b strings.Builder
		for j := rng.Intn(6); j >= 0; j-- {
			b.WriteString(pieces[rng.Intn(len(pieces))])
		}
		checkStem(t, b.String())
	}
}

// TestFoldStemPipelineParity runs fold then stem, as contentToken does, over
// the same inputs as the fold tests.
func TestFoldStemPipelineParity(t *testing.T) {
	for r := rune(0x00C0); r <= 0x017F; r++ {
		for _, w := range []string{"%cuvre", "%tations", "maladi%", "%%%%%x"} {
			in := strings.ReplaceAll(w, "%", string(r))
			if got, want := frenchLightStem(foldWord(in)), referenceFrenchLightStem(referenceFoldWord(in)); got != want {
				t.Fatalf("stem(fold(%q)) = %q, want %q", in, got, want)
			}
		}
	}
}

func TestFoldWordAndStemDoNotAllocateOnCommonPaths(t *testing.T) {
	cases := []struct {
		name string
		fn   func()
	}{
		{"fold-folded-ascii", func() { _ = foldWord("informations") }},
		{"stem-ascii-truncate", func() { _ = frenchLightStem("informations") }},
		{"stem-ascii-short", func() { _ = frenchLightStem("abc") }},
		{"stem-digits", func() { _ = frenchLightStem("2024") }},
	}
	for _, c := range cases {
		if n := testing.AllocsPerRun(100, c.fn); n != 0 {
			t.Errorf("%s: %v allocs/op, want 0", c.name, n)
		}
	}
}

func FuzzFoldWordParity(f *testing.F) {
	for _, s := range []string{"", "Déjà", "Œuvre", "é", "Straße", "\xff", "İ", "×÷"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) { checkFold(t, s) })
}

func FuzzFrenchLightStemParity(f *testing.F) {
	for _, s := range []string{"", "chevaux", "actualisation", "élévation", "aaaaa", "\xff\xfe\xfd\xfc", "2024"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) { checkStem(t, s) })
}

var (
	benchFoldWords = map[string][]string{
		"ascii-folded": {"informations", "gouvernement", "manifestation", "presidentielle", "2024"},
		"ascii-mixed":  {"Informations", "Gouvernement", "Manifestation!", "PRESIDENTIELLE", "COVID-19"},
		"latin":        {"élévation", "Œuvre", "garçons", "Déjà", "réformées", "Noël", "théâtre", "cœur"},
		"nfd-fallback": {"été", "Ελλάδα", "Straßé", "москва"},
	}
	benchStemWords = map[string][]string{
		"ascii": {"informations", "gouvernement", "manifestation", "presidentielle", "chevaux", "createurs", "politiques", "pharmacie"},
		"runes": {"élévations", "ελληνικα", "øøøøør", "straßes"},
	}
	benchSink string
)

func BenchmarkFoldWord(b *testing.B) {
	for _, kind := range []string{"ascii-folded", "ascii-mixed", "latin", "nfd-fallback"} {
		words := benchFoldWords[kind]
		b.Run(kind+"/reference", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				benchSink = referenceFoldWord(words[i%len(words)])
			}
		})
		b.Run(kind+"/fast", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				benchSink = foldWord(words[i%len(words)])
			}
		})
	}
}

func BenchmarkFrenchLightStem(b *testing.B) {
	for _, kind := range []string{"ascii", "runes"} {
		words := benchStemWords[kind]
		b.Run(kind+"/reference", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				benchSink = referenceFrenchLightStem(words[i%len(words)])
			}
		})
		b.Run(kind+"/fast", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				benchSink = frenchLightStem(words[i%len(words)])
			}
		})
	}
}

func BenchmarkTokenizeContentFrench(b *testing.B) {
	text := "Le Président de la République a annoncé jeudi une réforme des retraites; " +
		"les manifestations se poursuivent à Paris, Lyon et Marseille. Œuvres, cœur, théâtre — 2024."
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = tokenizeContent(text)
	}
}
