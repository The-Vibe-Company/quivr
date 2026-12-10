package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func makeTextArticle(id, title, lead, bestBody string, score float64) *recordBundle {
	best := quivrplugin.Candidate{
		SegmentID: id + "_best",
		RecordID:  id,
		PartKey:   "body",
		Modality:  "text",
		Title:     title,
		Text:      bestBody,
		Score:     score,
	}
	leadOrd := 0
	leadSeg := quivrplugin.Candidate{
		SegmentID:      id + "_lead",
		RecordID:       id,
		PartKey:        "body",
		Modality:       "text",
		Title:          title,
		Text:           lead,
		PassageOrdinal: &leadOrd,
		Score:          score,
	}
	return &recordBundle{
		RecordID:   id,
		Title:      title,
		BestSeg:    best,
		HasBestSeg: true,
		LeadSeg:    &leadSeg,
		Modality:   "text",
		FinalScore: score,
	}
}

func TestGenreStructuralFeaturesSyntheticDocs(t *testing.T) {
	normalLead := "Port authorities announced on Tuesday that new automated gantry cranes will enter service next month after months of engineering testing across the northern maritime terminal, improving container throughput for regional exporters, cutting truck congestion near the gates, and reducing vessel turnaround times during peak shipping weeks."
	normal := extractGenreFeatures("Port authority deploys automated gantry cranes", normalLead, nil)
	if normal.ShortLead != 0 || normal.listinessScore() != 0 {
		t.Fatalf("normal article must have ShortLead=0 and listiness=0, got %+v (score=%v)", normal, normal.listinessScore())
	}

	// Brief breaking-news wire dispatch without list/agenda structure must not be penalized.
	shortDispatch := extractGenreFeatures("Central bank holds rates steady", "The central bank kept its benchmark rate unchanged on Thursday.", nil)
	if shortDispatch.ShortLead != 1 || shortDispatch.listinessScore() != 0 {
		t.Fatalf("short clean dispatch must have ShortLead=1 and listiness=0, got %+v (score=%v)", shortDispatch, shortDispatch.listinessScore())
	}

	// Separator-list headline (|, ;, •).
	sepDoc := extractGenreFeatures("Harbour strike | Budget vote ; Summit opens • Market update", normalLead, nil)
	if !(sepDoc.TitleSeparators == 1.0 && sepDoc.listinessScore() >= 0.8) {
		t.Fatalf("separator-list headline expected high listiness, got %+v (score=%v)", sepDoc, sepDoc.listinessScore())
	}

	// Timestamped agenda (H:MM and HhMM markers).
	agendaLead := "08:30 Opening remarks\n09h15 Committee briefing\n11:00 Trade panel\n14h30 Press conference\n17:00 Closing vote"
	agenda := extractGenreFeatures("Schedule for Tuesday", agendaLead, nil)
	if !(agenda.TimestampDensity == 1.0 && agenda.listinessScore() >= 0.9) {
		t.Fatalf("timestamped agenda expected high listiness, got %+v (score=%v)", agenda, agenda.listinessScore())
	}

	// Bulleted / numbered roundup (>= 3 lines vs < 3 lines).
	bulletLead := "- Harbour crane upgrade delayed\n- Rail union sets strike date\n- Energy ministry revises forecast\n- Regional elections calendar"
	bulleted := extractGenreFeatures("Monday stories", bulletLead, nil)
	if !(bulleted.BulletDensity == 1.0 && bulleted.listinessScore() >= 0.85) {
		t.Fatalf("bulleted roundup expected high listiness, got %+v (score=%v)", bulleted, bulleted.listinessScore())
	}
	numberedLead := "1. First item\n2) Second item\n3. Third item"
	numbered := extractGenreFeatures("Summary", numberedLead, nil)
	if !(numbered.BulletDensity == 1.0 && numbered.listinessScore() >= 0.85) {
		t.Fatalf("numbered roundup expected high listiness, got %+v (score=%v)", numbered, numbered.listinessScore())
	}
	twoLines := extractGenreFeatures("Summary", "- Only one\n- Only two", nil)
	if twoLines.BulletDensity != 0 {
		t.Fatalf("fewer than 3 lines must yield BulletDensity=0, got %v", twoLines.BulletDensity)
	}

	// Operator-configured genre_phrases (head of title = 1.0, later = 0.5, absent = 0).
	phrases := compileGenrePhrases([]string{"daily briefing", "revue de presse"})
	headPhrase := extractGenreFeatures("Daily briefing: Tuesday headlines", normalLead, phrases)
	if headPhrase.PhraseMatch != 1.0 || headPhrase.listinessScore() != 1.0 {
		t.Fatalf("head phrase match expected 1.0, got %+v", headPhrase)
	}
	latePhrase := extractGenreFeatures("Tuesday morning regional daily briefing", normalLead, phrases)
	if latePhrase.PhraseMatch != 0.5 || latePhrase.listinessScore() != 0.5 {
		t.Fatalf("late phrase match expected 0.5, got %+v", latePhrase)
	}
	nonePhrase := extractGenreFeatures("Port authority deploys automated gantry cranes", normalLead, phrases)
	if nonePhrase.PhraseMatch != 0 {
		t.Fatalf("unmatched phrase expected 0, got %v", nonePhrase.PhraseMatch)
	}
}

func TestGenrePriorLanguageParityFREN(t *testing.T) {
	// Identical structural shape in English and French must produce identical
	// listiness scores with no language-specific code path.
	cases := []struct {
		name               string
		enTitle, enLead    string
		frTitle, frLead    string
		enPhrase, frPhrase string
	}{
		{
			name:    "separator_headline",
			enTitle: "Port strike | Budget vote | Rail talks | Energy bill",
			enLead:  strings.Repeat("word ", 45),
			frTitle: "Grève portuaire | Vote budget | Dialogue rail | Loi énergie",
			frLead:  strings.Repeat("mot ", 45),
		},
		{
			name:    "timestamped_agenda",
			enTitle: "Tuesday schedule",
			enLead:  "08:30 Opening session\n10:15 Press briefing\n13:00 Plenary vote\n15:45 Trade talks\n18:00 Closing note",
			frTitle: "Programme mardi",
			frLead:  "08h30 Session ouverture\n10h15 Point presse\n13h00 Vote plénier\n15h45 Discussions commerce\n18h00 Note finale",
		},
		{
			name:    "bulleted_roundup",
			enTitle: "Morning headlines",
			enLead:  "- Harbour crane expansion\n- Central bank rate decision\n- Railway modernization plan\n- Coastal storm warning",
			frTitle: "Titres matin",
			frLead:  "- Extension grues portuaires\n- Décision taux banque centrale\n- Plan modernisation rail\n- Alerte tempête côtière",
		},
		{
			name:     "configured_phrase_head",
			enTitle:  "Morning roundup: key events",
			enLead:   strings.Repeat("story ", 45),
			frTitle:  "Revue presse: faits majeurs",
			frLead:   strings.Repeat("sujet ", 45),
			enPhrase: "morning roundup",
			frPhrase: "revue presse",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var enP, frP genrePhraseIndex
			if tc.enPhrase != "" {
				enP = compileGenrePhrases([]string{tc.enPhrase})
				frP = compileGenrePhrases([]string{tc.frPhrase})
			}
			enF := extractGenreFeatures(tc.enTitle, tc.enLead, enP)
			frF := extractGenreFeatures(tc.frTitle, tc.frLead, frP)
			if math.Abs(enF.listinessScore()-frF.listinessScore()) > 1e-12 {
				t.Fatalf("FR/EN listiness diverged: EN=%+v (%v) FR=%+v (%v)", enF, enF.listinessScore(), frF, frF.listinessScore())
			}
			if enF.listinessScore() <= 0 {
				t.Fatalf("expected positive listiness for %s, got 0", tc.name)
			}
		})
	}
}

func TestGenrePriorWeightZeroUnchangedAndDemotesLowCoverageDigest(t *testing.T) {
	query := "automated gantry cranes northern terminal"
	digestBody := "08:30 Opening\n09:15 Harbour cranes mentioned briefly\n11:00 Budget\n14:00 Rail\n16:00 Weather"
	articleBody := "Port engineers installed automated gantry cranes across the northern terminal to speed container unloading."
	highCovDigestBody := "08:30 Automated gantry cranes installed at the northern terminal\n09:15 Budget\n11:00 Rail\n14:00 Energy\n16:00 Weather"

	buildHead := func() []*recordBundle {
		digest := makeTextArticle("digest", "Harbour | Budget | Rail | Weather", digestBody, digestBody, 1.50)
		article := makeTextArticle("article", "Automated gantry cranes open at northern terminal", articleBody, articleBody, 1.30)
		fullCovDigest := makeTextArticle("digest_cov", "Harbour | Budget | Rail | Weather", highCovDigestBody, highCovDigestBody, 1.20)
		photo := &recordBundle{RecordID: "photo", Modality: "image", FinalScore: 1.10}
		photo.Title = "A | B | C | D"
		return []*recordBundle{digest, article, fullCovDigest, photo}
	}

	// Weight 0 (default): exact scores untouched.
	cfgOff, err := readConfig(json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	hOff := buildHead()
	applyGenrePrior(query, hOff, cfgOff)
	if hOff[0].FinalScore != 1.50 || hOff[1].FinalScore != 1.30 || hOff[2].FinalScore != 1.20 || hOff[3].FinalScore != 1.10 {
		t.Fatalf("genre_prior_weight=0 altered scores: %v %v %v %v", hOff[0].FinalScore, hOff[1].FinalScore, hOff[2].FinalScore, hOff[3].FinalScore)
	}

	// Weight 0.6: low-coverage digest drops below the dedicated article;
	// full-coverage digest and photo are untouched.
	cfgOn, err := readConfig(json.RawMessage(`{"genre_prior_weight":0.6}`))
	if err != nil {
		t.Fatal(err)
	}
	hOn := buildHead()
	applyGenrePrior(query, hOn, cfgOn)
	if !(hOn[0].FinalScore < hOn[1].FinalScore) {
		t.Fatalf("low-coverage digest (%v) should drop below dedicated article (%v)", hOn[0].FinalScore, hOn[1].FinalScore)
	}
	if hOn[1].FinalScore != 1.30 {
		t.Fatalf("clean article must not be penalized, got %v", hOn[1].FinalScore)
	}
	if hOn[2].FinalScore != 1.20 {
		t.Fatalf("digest whose best passage covers all aspects must get 0 penalty, got %v", hOn[2].FinalScore)
	}
	if hOn[3].FinalScore != 1.10 {
		t.Fatalf("photo must never be penalized by genre prior, got %v", hOn[3].FinalScore)
	}
}

func TestGenrePriorEndToEndDeepRerank(t *testing.T) {
	// Digest wins the cross-encoder slightly over the dedicated article among
	// a realistic 4-doc pool; enabling genre_prior_weight flips rank #1 to the
	// dedicated article.
	tei := newTEI(t, func(doc string, _ int) float64 {
		switch {
		case strings.Contains(doc, "Budget | Rail"):
			return 4.2
		case strings.Contains(doc, "northern terminal"):
			return 4.0
		default:
			return -2.0
		}
	})
	makePool := func() []*recordBundle {
		digestText := "08:30 Opening\n09:15 Harbour cranes mentioned\n11:00 Budget\n14:00 Rail\n16:00 Weather"
		articleText := "Port engineers deployed automated gantry cranes across the northern terminal."
		return []*recordBundle{
			makeTextArticle("digest", "Harbour | Budget | Rail | Weather", digestText, digestText, 0.90),
			makeTextArticle("article", "Automated gantry cranes open at northern terminal", articleText, articleText, 0.88),
			makeTextArticle("bg1", "Regional ferry timetable", "Passenger ferries resumed winter sailings.", "Passenger ferries resumed winter sailings.", 0.60),
			makeTextArticle("bg2", "Coastal weather advisory", "High winds expected along the southern coast.", "High winds expected along the southern coast.", 0.55),
		}
	}
	req := &quivrplugin.SearchRequest{Profile: "deep", Limit: 10}
	req.Query.Text = "automated gantry cranes northern terminal"
	req.Scope.Modalities = []string{"text"}
	r := retriever{client: newRerankHTTPClient()}

	cfgOff := configurationForGenreTest(t, tei.srv.URL, "")
	outOff, _, err := r.applyTextRerank(context.Background(), req, cfgOff, time.Now(), makePool(), cascadeTierFull)
	if err != nil {
		t.Fatal(err)
	}
	if outOff[0].RecordID != "digest" {
		t.Fatalf("baseline expected digest at #1, got %s", outOff[0].RecordID)
	}

	cfgOn := configurationForGenreTest(t, tei.srv.URL, `,"genre_prior_weight":0.5`)
	outOn, _, err := r.applyTextRerank(context.Background(), req, cfgOn, time.Now(), makePool(), cascadeTierFull)
	if err != nil {
		t.Fatal(err)
	}
	if outOn[0].RecordID != "article" {
		t.Fatalf("with genre_prior_weight expected article at #1, got %s", outOn[0].RecordID)
	}
}

// The genre weight is in z units: under the zscore blend the penalty is
// applied as is; under rrf / linear / rerank_only (whose final scores live on
// other scales) it is scaled by the head's final-score standard deviation, so
// the same weight demotes the digest by the same relative amount.
func TestGenrePriorPenaltyScalesWithNonZScoreRankings(t *testing.T) {
	query := "automated gantry cranes northern terminal"
	digestBody := "08:30 Opening\n09:15 Harbour cranes mentioned briefly\n11:00 Budget\n14:00 Rail\n16:00 Weather"
	articleBody := "Port engineers installed automated gantry cranes across the northern terminal to speed container unloading."
	head := func(scale float64) []*recordBundle {
		return []*recordBundle{
			makeTextArticle("digest", "Harbour | Budget | Rail | Weather", digestBody, digestBody, 1.5*scale),
			makeTextArticle("article", "Automated gantry cranes open at northern terminal", articleBody, articleBody, 1.3*scale),
			makeTextArticle("other", "Rail freight volumes rise", "Freight volumes rose.", "Freight volumes rose.", 0.2*scale),
		}
	}
	penalty := func(ranking string, scale float64) float64 {
		cfg, err := readConfig(json.RawMessage(`{"genre_prior_weight":0.6,"rerank_ranking":"` + ranking + `"}`))
		if err != nil {
			t.Fatal(err)
		}
		h := head(scale)
		before := h[0].FinalScore
		applyGenrePrior(query, h, cfg)
		if h[1].FinalScore != 1.3*scale {
			t.Fatalf("%s: the dedicated article must not move", ranking)
		}
		return before - h[0].FinalScore
	}
	z := penalty("zscore", 1)
	if !(z > 0) {
		t.Fatalf("zscore penalty = %v, want > 0", z)
	}
	if got := penalty("zscore", 0.01); got != z {
		t.Fatalf("zscore penalty must not depend on the score scale: %v vs %v", got, z)
	}
	// A flat non-zscore head keeps the unit scale: the prior still demotes.
	flatCfg, _ := readConfig(json.RawMessage(`{"genre_prior_weight":0.6,"rerank_ranking":"rerank_only"}`))
	flat := head(1)
	for _, b := range flat {
		b.FinalScore = 2
	}
	applyGenrePrior(query, flat, flatCfg)
	if math.Abs((2-flat[0].FinalScore)-z) > 1e-12 {
		t.Fatalf("flat head penalty = %v, want the unit-scale %v", 2-flat[0].FinalScore, z)
	}
	_, sd := meanSD([]float64{1.5, 1.3, 0.2})
	for _, ranking := range []string{"rrf", "linear", "rerank_only"} {
		for _, scale := range []float64{1, 0.01} {
			if got, want := penalty(ranking, scale), z*sd*scale; math.Abs(got-want) > 1e-12 {
				t.Fatalf("%s at scale %v: penalty %v, want %v (z penalty x head stdev)", ranking, scale, got, want)
			}
		}
	}
}

func configurationForGenreTest(t *testing.T, endpoint, extra string) configuration {
	t.Helper()
	cfg, err := readConfig(json.RawMessage(fmt.Sprintf(`{"rerank_endpoint":%q%s}`, endpoint, extra)))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// legacyGenreFeatures is the pre-index implementation of extractGenreFeatures
// (three separator scans, FieldsFunc tokenization, linear phrase scan). It is
// the reference that the optimized path must match bit for bit.
func legacyGenreFeatures(title, lead string, phrases [][]string) genreFeatures {
	var f genreFeatures
	seps := strings.Count(title, "|") + strings.Count(title, ";") + strings.Count(title, "•")
	f.TitleSeparators = float64(min(seps, 3)) / 3.0
	f.TimestampDensity = float64(min(genreClockMarkers(lead), 5)) / 5.0
	f.BulletDensity = genreBulletDensity(lead)
	if words := legacyGenreWordCount(lead); words > 0 && words < genreShortLeadWordLimit {
		f.ShortLead = 1.0
	}
	if len(phrases) > 0 {
		titleScore := legacyGenrePhraseScore(legacyGenreFoldTokens(title), phrases)
		headTokens := legacyGenreFoldTokens(genreLeadHead(lead))
		if len(headTokens) > genreLeadHeadMaxTokens {
			headTokens = headTokens[:genreLeadHeadMaxTokens]
		}
		leadScore := legacyGenrePhraseScore(headTokens, phrases)
		f.PhraseMatch = max(titleScore, leadScore)
	}
	return f
}

func legacyCompileGenrePhrases(raw []string) [][]string {
	out := make([][]string, 0, len(raw))
	for _, p := range raw {
		if toks := legacyGenreFoldTokens(p); len(toks) > 0 {
			out = append(out, toks)
		}
	}
	return out
}

func legacyGenreFoldTokens(s string) []string {
	raw := strings.FieldsFunc(s, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	out := make([]string, 0, len(raw))
	for _, tok := range raw {
		if f := foldWord(tok); f != "" {
			out = append(out, f)
		}
	}
	return out
}

func legacyGenreWordCount(s string) int {
	n := 0
	inWord := false
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if !inWord {
				n++
				inWord = true
			}
		} else {
			inWord = false
		}
	}
	return n
}

func legacyGenrePhraseScore(words []string, list [][]string) float64 {
	first := -1
	for _, p := range list {
		for i := 0; i+len(p) <= len(words) && (first < 0 || i < first); i++ {
			if genreEqualWordsLegacy(words[i:i+len(p)], p) {
				first = i
				break
			}
		}
	}
	switch {
	case first < 0:
		return 0
	case first <= 1:
		return 1
	default:
		return 0.5
	}
}

func genreEqualWordsLegacy(a, b []string) bool {
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

var genreFixturePhrases = []string{
	"daily briefing", "revue de presse", "morning roundup", "what to watch", "en bref",
	"live updates", "the week ahead", "agenda du jour", "à la une", "Œuvres choisies",
	"news in brief", "top stories", "le point sur", "today in", "weekend reading",
}

// genreRandomText draws words, separators, clock markers, bullets, mixed
// case, accented and non-Latin runes and occasional invalid UTF-8.
func genreRandomText(r *rand.Rand, words int) string {
	vocab := []string{
		"daily", "Daily", "BRIEFING", "briefing", "revue", "de", "presse", "Presse", "morning", "roundup",
		"what", "to", "watch", "en", "bref", "à", "la", "une", "Œuvres", "choisies", "ÉTÉ", "straße",
		"東京", "Ⅻ", "ﬁnance", "café", "naïve", "x1", "2026", "today", "in", "top", "stories", "le", "point", "sur",
	}
	seps := []string{" ", " ", " ", ", ", " | ", "; ", " • ", "\n", "\n- ", "\n1. ", ": ", " 08:30 ", " 9h15 ", "\xff", "–", "'"}
	var b strings.Builder
	for range words {
		b.WriteString(vocab[r.IntN(len(vocab))])
		b.WriteString(seps[r.IntN(len(seps))])
	}
	return b.String()
}

func TestGenreFeaturesMatchLegacyImplementation(t *testing.T) {
	r := rand.New(rand.NewPCG(34675, 7))
	phraseSets := [][]string{
		nil,
		{"daily briefing"},
		genreFixturePhrases,
		{"to", "de la", "en bref en bref", "", "!!", "daily briefing", "daily briefing"},
	}
	for iter := range 4000 {
		title := genreRandomText(r, r.IntN(12))
		lead := genreRandomText(r, r.IntN(90))
		raw := phraseSets[iter%len(phraseSets)]
		got := extractGenreFeatures(title, lead, compileGenrePhrases(raw))
		want := legacyGenreFeatures(title, lead, legacyCompileGenrePhrases(raw))
		if got != want || math.Float64bits(got.listinessScore()) != math.Float64bits(want.listinessScore()) {
			t.Fatalf("diverged from legacy for title=%q lead=%q phrases=%q:\n got %+v\nwant %+v", title, lead, raw, got, want)
		}
		if g, w := genreWordCount(lead), legacyGenreWordCount(lead); g != w {
			t.Fatalf("genreWordCount(%q) = %d, want %d", lead, g, w)
		}
		if g, w := genreFoldTokens(title), legacyGenreFoldTokens(title); strings.Join(g, "\x00") != strings.Join(w, "\x00") || len(g) != len(w) {
			t.Fatalf("genreFoldTokens(%q) = %q, want %q", title, g, w)
		}
	}
}

func TestGenreTitleSeparatorsSinglePass(t *testing.T) {
	for _, tc := range []struct {
		title string
		want  int
	}{
		{"", 0},
		{"plain headline", 0},
		{"a | b", 1},
		{"a ; b • c", 2},
		{"a | b | c | d | e", 3},
		{"•••", 3},
		{"\xe2\x80", 0},       // truncated '•'
		{"\xe2\x80\xa3 x", 0}, // '‣' shares the lead bytes but is not a separator
		{"– — ·", 0},
	} {
		if got := genreTitleSeparators(tc.title); got != tc.want {
			t.Errorf("genreTitleSeparators(%q) = %d, want %d", tc.title, got, tc.want)
		}
	}
}

func TestCompileGenrePhrasesIndexesByFirstToken(t *testing.T) {
	idx := compileGenrePhrases([]string{"Daily Briefing", "daily news", "  ", "Revue de presse"})
	if len(idx) != 2 || len(idx["daily"]) != 2 || len(idx["revue"]) != 1 {
		t.Fatalf("unexpected index %q", idx)
	}
	if compileGenrePhrases(nil) != nil || compileGenrePhrases([]string{"--"}) != nil {
		t.Fatal("phrases without tokens must compile to a nil index")
	}
	// A phrase longer than the remaining words cannot match, and the lead
	// head is capped at genreLeadHeadMaxTokens words.
	idx = compileGenrePhrases([]string{"in brief"})
	if got := extractGenreFeatures("Markets in", "", idx).PhraseMatch; got != 0 {
		t.Fatalf("truncated phrase matched: %v", got)
	}
	lead := strings.Repeat("word ", genreLeadHeadMaxTokens-1) + "in brief"
	if got := extractGenreFeatures("Title", lead, idx).PhraseMatch; got != 0 {
		t.Fatalf("phrase past the lead-head token cap matched: %v", got)
	}
}

func genreBenchFixture() (title, lead string, raw []string) {
	title = "Tuesday Morning Roundup: Harbour Strike | Budget Vote ; Regional Elections"
	lead = "Port authorities announced on Tuesday that new automated gantry cranes will enter service next month after months of engineering testing across the northern maritime terminal, improving container throughput for regional exporters, cutting truck congestion near the gates, and reducing vessel turnaround times during peak shipping weeks."
	raw = make([]string, 0, 60)
	for i := range 4 {
		for _, p := range genreFixturePhrases {
			raw = append(raw, fmt.Sprintf("%s %d", p, i))
		}
	}
	return title, lead, raw
}

func BenchmarkGenreFeaturesLegacy(b *testing.B) {
	title, lead, raw := genreBenchFixture()
	phrases := legacyCompileGenrePhrases(raw)
	b.ReportAllocs()
	for b.Loop() {
		_ = legacyGenreFeatures(title, lead, phrases)
	}
}

func BenchmarkGenreFeaturesIndexed(b *testing.B) {
	title, lead, raw := genreBenchFixture()
	phrases := compileGenrePhrases(raw)
	b.ReportAllocs()
	for b.Loop() {
		_ = extractGenreFeatures(title, lead, phrases)
	}
}

func BenchmarkGenreWordCountLegacy(b *testing.B) {
	_, lead, _ := genreBenchFixture()
	for b.Loop() {
		_ = legacyGenreWordCount(lead)
	}
}

func BenchmarkGenreWordCountASCII(b *testing.B) {
	_, lead, _ := genreBenchFixture()
	for b.Loop() {
		_ = genreWordCount(lead)
	}
}
