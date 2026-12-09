package keywords_test

import (
	"math/rand/v2"
	"strings"
	"testing"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/The-Vibe-Company/quivr/internal/keywords"
)

func TestAnalyzers(t *testing.T) {
	for _, tc := range []struct{ analyzer, in, want string }{
		{"french_light", "Les élections françaises", "election francais"},
		{"french_light", "chevaux cheval", "cheval cheval"},
		{"french_light", "actrices acteurs", "acteu acteu"},
		{"french_light", "LE port et la mer", "port mer"},
		{"french_light", "cœur coeur ŒUVRES oeuvres", "coeu coeu oeuvr oeuvr"},
		{"french_light", "organisation", "organ"},
		// Stored French copies never change: no compatibility folding.
		{"french_light", "ﬁn 10²", "ﬁn 10"},
		// Folded is language-neutral: no stopwords and no stemming.
		{"folded", "Les élections françaises", "les elections francaises"},
		{"folded", "Café, CRÈME-brûlée; cœur Cæsar ﬁnance ＡＢＣ", "cafe creme brulee coeur caesar finance abc"},
		{"folded", "Paris¹ 10² 2½ Brand™ 𝐀𝐁𝐂", "paris 10 2 brand abc"},
		{"folded", "The organisation of organs", "the organisation of organs"},
	} {
		a, ok := keywords.Lookup(tc.analyzer)
		if !ok {
			t.Fatalf("analyzer %q is not registered", tc.analyzer)
		}
		if got := a.Analyze(tc.in); got != tc.want {
			t.Errorf("%s %q: %q, want %q", tc.analyzer, tc.in, got, tc.want)
		}
	}
	// An empty name means the field has no analyzer and no keyword copy.
	for _, name := range []string{"", "unknown"} {
		if _, ok := keywords.Lookup(name); ok {
			t.Fatalf("analyzer %q registered", name)
		}
	}
}

// Stored analyzed copies must never change, so the analyzers are pinned
// byte for byte to the straightforward reference implementation below.
var referenceFixtures = []string{
	"",
	" ",
	"a",
	"Les élections françaises",
	"LE port et la mer, AU bord des EAUX",
	"cœur coeur ŒUVRES oeuvres Cæsar ÆTHER",
	"ﬁn ﬂeur ﬃ 10² 2½ Brand™ 𝐀𝐁𝐂 ＡＢＣ Paris¹",
	"élève café ñ ą́",
	"́̂ leading marks",
	"Straße İstanbul ΣΊΣΥΦΟΣ Ωμέγα привет мир 東京 タワー",
	"invalid \xff\xfe bytes \xc3 and \xe2\x82",
	"tab\tnew\nline\r\ncarriage nbsp thin",
	"chevaux cheval journaux travaux bijoux genoux eaux",
	"établissement agrandissement finissant blanchissant",
	"rapidement activement naïvement lentement",
	"certificatrice certificateur identificatrice identificateur",
	"communicatrice indicateur fabricatrice éducateur",
	"admiratrice conservateur organisatrice animateur",
	"actrices acteurs directrice lectrice",
	"deuxième troisième centième",
	"chanteuse menteuse chanteur menteur",
	"heureuse joueuse sérieuse",
	"boulangère étrangère première dernière",
	"sportive créative active passive",
	"folle molle follement mollement",
	"personnelle traditionnelle personnel traditionnel",
	"société liberté qualité",
	"politique électronique informatique",
	"politesse jeunesse richesse",
	"jardinage voisinage",
	"organisation actualisation individualisation",
	"organisateur réalisateur",
	"nation information définition addition",
	"allée balle grosse terre ville comme",
	"aïeul Noël naïf maïs Haïti",
	"crieur oublie pluie sortie partie",
	"aaaaaa bbbbbbbb eeeee rrrrr",
	"ééééé ççççç 11111 22222",
	"anticonstitutionnellement intergouvernementalisation",
	strings.Repeat("abcdefghij", 5) + " " + strings.Repeat("éèêëàâ", 10),
	strings.Repeat("x", 100) + "ement " + strings.Repeat("ï", 40) + "issement",
	"MIXED Case WORDS With UPPER ÉLÈVES ÇA",
	"x xx xxx xxxx xxxxx xxxxxx s ss sss ssss sssss",
	"aux eaux peaux beaux taux",
	"123abc abc123 4ème 1er",
	"the organisation of organs is done by computers",
}

func TestAnalyzersMatchReference(t *testing.T) {
	inputs := append([]string(nil), referenceFixtures...)
	rng := rand.New(rand.NewPCG(34232, 1))
	for range 20000 {
		inputs = append(inputs, randomText(rng))
	}
	for _, in := range inputs {
		checkReference(t, in)
	}
}

func FuzzAnalyzersMatchReference(f *testing.F) {
	for _, in := range referenceFixtures {
		f.Add(in)
	}
	f.Fuzz(func(t *testing.T, in string) { checkReference(t, in) })
}

func checkReference(t *testing.T, in string) {
	t.Helper()
	fr, _ := keywords.Lookup("french_light")
	if got, want := fr.Analyze(in), referenceFrenchLight(in); got != want {
		t.Errorf("french_light %q: %q, want %q", in, got, want)
	}
	if got, want := keywords.Folded.Analyze(in), referenceFolded(in); got != want {
		t.Errorf("folded %q: %q, want %q", in, got, want)
	}
}

var randomPieces = []string{
	"a", "e", "i", "o", "u", "x", "s", "r", "t", "n", "l", "m", "c", "q", "f", "v",
	"A", "E", "X", "S", "R", "Z", "0", "1", "9",
	"ement", "issement", "issant", "ficatrice", "ficateur", "catrice", "cateur",
	"atrice", "ateur", "trice", "ieme", "teuse", "teur", "euse", "ere", "ive",
	"folle", "molle", "nnelle", "nnel", "ete", "ique", "esse", "inage",
	"isation", "isateur", "ation", "ition", "ual", "ie", "aux", "eaux",
	"é", "è", "ê", "ë", "à", "â", "ç", "ï", "î", "ô", "û", "ù", "ÿ", "É", "È", "Ç",
	"œ", "Œ", "æ", "Æ", "ß", "ﬁ", "ﬂ", "Ａ", "ｂ", "𝐀", "²", "½", "™", "¹",
	"́", "̀", "̧", "̈", "⃝", "ः",
	"Σ", "ς", "İ", "ı", "東", "ﾀ", " ", " ",
	" ", " ", " ", "  ", "-", ",", ".", "'", "\t", "\n", "\xff", "\xc3",
}

func randomText(rng *rand.Rand) string {
	var b strings.Builder
	for range rng.IntN(24) {
		b.WriteString(randomPieces[rng.IntN(len(randomPieces))])
	}
	return b.String()
}

// referenceFrenchLight and referenceFolded are the analyzers as first written,
// kept verbatim as the compatibility oracle.
func referenceFrenchLight(text string) string {
	words := referenceFold(text, norm.NFD)
	out := words[:0]
	for _, word := range words {
		if !referenceStopwords[word] {
			out = append(out, referenceFrenchLightStem(word))
		}
	}
	return strings.Join(out, " ")
}

func referenceFolded(text string) string {
	text = strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) {
			return r
		}
		return ' '
	}, text)
	return strings.ToLower(strings.Join(referenceFold(text, norm.NFKD), " "))
}

var referenceLigatures = strings.NewReplacer("œ", "oe", "æ", "ae")

func referenceFold(text string, form norm.Form) []string {
	text = referenceLigatures.Replace(strings.ToLower(text))
	folded := strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) {
			return -1
		}
		return r
	}, form.String(text))
	return strings.FieldsFunc(folded, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

var referenceStopwords = func() map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.Fields("a au aux avec ce ces dans de des du elle en et eux il je la le les leur lui ma mais me meme mes moi mon ne nos notre nous on ou par pas pour qu que qui sa se ses son sur ta te tes toi ton tu un une vos votre vous c d j l m n s t y est sont ete etre avait avoir fait") {
		out[w] = true
	}
	return out
}()

func referenceFrenchLightStem(word string) string {
	s := []rune(word)
	n := len(s)
	ends := func(suffix string) bool { return strings.HasSuffix(string(s[:n]), suffix) }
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
	if len(s) > 4 && strings.HasSuffix(string(s), "ie") {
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

// Paragraph-sized inputs matching what ingestion and passage selection feed
// the analyzers: plain ASCII prose and accented French prose.
var (
	benchASCII  = strings.Repeat("The organisation of rapidly growing companies depends on information, communication and certification. Les actrices et les directeurs travaillent ensemble pour la realisation des projets. ", 8)
	benchFrench = strings.Repeat("Les élections françaises: les électeurs naïfs ont choisi une personnalité créative. Cœur, œuvres et Cæsar ﬁnissent la réalisation des activités. ", 8)
)

func benchmarkAnalyzer(b *testing.B, name, text string) {
	a, ok := keywords.Lookup(name)
	if !ok {
		b.Fatalf("analyzer %q is not registered", name)
	}
	b.SetBytes(int64(len(text)))
	b.ReportAllocs()
	for b.Loop() {
		a.Analyze(text)
	}
}

func BenchmarkFrenchLightASCII(b *testing.B)  { benchmarkAnalyzer(b, "french_light", benchASCII) }
func BenchmarkFrenchLightFrench(b *testing.B) { benchmarkAnalyzer(b, "french_light", benchFrench) }
func BenchmarkFoldedASCII(b *testing.B)       { benchmarkAnalyzer(b, "folded", benchASCII) }
func BenchmarkFoldedFrench(b *testing.B)      { benchmarkAnalyzer(b, "folded", benchFrench) }
