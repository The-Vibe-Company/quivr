package plugin

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

const coverageBenchmarkQuery = "réouverture du port après la tempête"

func coverageBenchmarkMetadata() *quivrplugin.CommonMetadata {
	return &quivrplugin.CommonMetadata{
		Source:   "newswire",
		Author:   []string{"Port desk", "Weather service"},
		Subjects: []string{"port", "tempête", "réouverture", "navigation"},
		Tags:     []string{"logistique", "maritime", "météo", "cargo"},
		Country:  []string{"France"},
		Place:    []string{"Brest", "Nantes", "Le Havre"},
		Persons:  []string{"Capitaine Martin", "Ingénieur Dubois"},
	}
}

func coverageBenchmarkCandidates() []quivrplugin.Candidate {
	body := strings.Repeat("Le port reste fermé après la tempête; les grues et les cargos attendent la réouverture progressive de la navigation. ", 8)
	lead := "Les autorités portuaires annoncent une réouverture partielle après le passage de la tempête."
	metadata := coverageBenchmarkMetadata()
	candidates := make([]quivrplugin.Candidate, 48)
	for i := range candidates {
		candidates[i] = quivrplugin.Candidate{
			SegmentID:      fmt.Sprintf("segment-%02d", i),
			RecordID:       fmt.Sprintf("record-%02d", i),
			Title:          "Réouverture progressive du port",
			Text:           body,
			PassageText:    "grues cargos tempête navigation",
			LeadPassage:    lead,
			CommonMetadata: metadata,
		}
	}
	return candidates
}

func coverageBenchmarkPoolCandidates() []quivrplugin.Candidate {
	metadata := &quivrplugin.CommonMetadata{
		Source:  "newswire",
		Author:  []string{"News desk"},
		Tags:    []string{"logistique", "maritime", "cargo"},
		Country: []string{"France"},
	}
	body := strings.Repeat("Les grues et les cargos attendent une amélioration de la navigation; les conteneurs restent alignés sur les quais. ", 8)
	candidates := make([]quivrplugin.Candidate, 48)
	for i := range candidates {
		candidates[i] = quivrplugin.Candidate{
			SegmentID:      fmt.Sprintf("segment-%02d", i),
			Title:          "Grues et cargos à quai",
			Text:           body,
			PassageText:    "conteneurs alignés sur les quais",
			LeadPassage:    "Les équipages attendent une amélioration de la navigation.",
			CommonMetadata: metadata,
		}
	}
	candidates[2].Text = "Le port accueille les cargos. " + body
	candidates[5].Title = "Réouverture progressive de la navigation"
	candidates[6].LeadPassage = "La tempête a touché la côte avant l'accalmie."
	return candidates
}

func coverageBenchmarkBundle() *recordBundle {
	candidates := coverageBenchmarkCandidates()
	lex := candidates[0]
	lead := candidates[1]
	return &recordBundle{
		RecordID:       "record-00",
		Title:          "Réouverture progressive du port",
		CommonMetadata: coverageBenchmarkMetadata(),
		LeadPassage:    "Les autorités portuaires annoncent une réouverture partielle.",
		BestSeg:        candidates[0],
		HasBestSeg:     true,
		LexSeg:         &lex,
		LeadSeg:        &lead,
	}
}

// referenceLexicalEvidence mirrors the previous full-string evidence build so
// the coverage tests can prove the streaming implementation is score-identical.
func referenceLexicalEvidence(c quivrplugin.Candidate) string {
	parts := []string{c.Title, c.Text, c.PassageText, c.LeadPassage}
	return strings.Join(appendEvidenceMetadata(parts, c.CommonMetadata), " ")
}

func referenceLexicalPoolCoverage(aspects []string, lexical []quivrplugin.Candidate) float64 {
	pool := make(map[string]bool, 256)
	for _, cand := range lexical {
		for token := range tokenSetOf(referenceLexicalEvidence(cand)) {
			pool[token] = true
		}
	}
	covered := 0
	for _, aspect := range aspects {
		if pool[aspect] {
			covered++
		}
	}
	return float64(covered) / float64(len(aspects))
}

func referenceCandidateLexicalCoverageScale(aspects []string, b *recordBundle) float64 {
	if len(aspects) < 2 || b == nil {
		return 1
	}
	parts := []string{b.Title, b.LeadPassage, b.BestSeg.Title, b.BestSeg.Text, b.BestSeg.PassageText, b.BestSeg.LeadPassage}
	if b.LexSeg != nil {
		parts = append(parts, b.LexSeg.Title, b.LexSeg.Text, b.LexSeg.PassageText, b.LexSeg.LeadPassage)
	}
	if b.LeadSeg != nil {
		parts = append(parts, b.LeadSeg.Title, b.LeadSeg.Text, b.LeadSeg.PassageText, b.LeadSeg.LeadPassage)
	}
	evidence := strings.Join(appendEvidenceMetadata(parts, b.CommonMetadata), " ")
	tokens := tokenSetOf(evidence)
	if len(tokens) == 0 {
		return 1
	}
	covered := 0
	for _, aspect := range aspects {
		if tokens[aspect] {
			covered++
		}
	}
	if covered >= len(aspects) {
		return 1
	}
	cov := float64(covered) / float64(len(aspects))
	return cov * cov
}

func sameCoverage(t *testing.T, name string, got, want float64) {
	t.Helper()
	if math.IsNaN(want) || math.IsNaN(got) {
		if !(math.IsNaN(want) && math.IsNaN(got)) {
			t.Fatalf("%s: got %v, want %v", name, got, want)
		}
		return
	}
	if got != want {
		t.Fatalf("%s: got %v, want %v", name, got, want)
	}
}

func TestLexicalPoolCoverageMatchesFullEvidenceReference(t *testing.T) {
	accented := coverageBenchmarkCandidates()
	accented[0].CommonMetadata = nil
	accented[1].CommonMetadata = &quivrplugin.CommonMetadata{Persons: []string{"Œuvre & Fils"}, Source: "agence"}
	accented[2].Text = ""
	accented[2].Title = "———"
	accented[3].Text = "123 456 789 2026"
	accented[4].Text = "Ports port portuaire portuaires réouverture réouvertures"

	cases := []struct {
		name    string
		aspects []string
		lexical []quivrplugin.Candidate
	}{
		{name: "empty aspects", aspects: nil, lexical: accented[:3]},
		{name: "empty pool", aspects: queryAspects(coverageBenchmarkQuery)},
		{name: "benchmark pool", aspects: queryAspects(coverageBenchmarkQuery), lexical: accented},
		{name: "duplicate aspects", aspects: []string{"port", "port", "tempete"}, lexical: accented},
		{name: "unknown aspects", aspects: []string{"inconnu", "absent"}, lexical: accented},
		{name: "metadata persons", aspects: []string{"oeuvre", "fils", "agence"}, lexical: accented[:2]},
		{name: "numeric tokens", aspects: []string{"123", "2026"}, lexical: accented},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := lexicalPoolCoverage(tc.aspects, tc.lexical)
			want := referenceLexicalPoolCoverage(tc.aspects, tc.lexical)
			sameCoverage(t, "lexicalPoolCoverage", got, want)
		})
	}
}

func TestCandidateLexicalCoverageScaleMatchesFullEvidenceReference(t *testing.T) {
	withSegs := coverageBenchmarkBundle()

	withoutSegs := *withSegs
	withoutSegs.LexSeg = nil
	withoutSegs.LeadSeg = nil

	withoutBestSegText := *withSegs
	withoutBestSegText.BestSeg.Text = ""
	withoutBestSegText.BestSeg.PassageText = ""

	blank := &recordBundle{Title: "———", BestSeg: quivrplugin.Candidate{Text: "!!! ???"}}

	metadataOnly := &recordBundle{
		Title:          "———",
		CommonMetadata: &quivrplugin.CommonMetadata{Subjects: []string{"port", "tempête"}},
	}

	cases := []struct {
		name    string
		aspects []string
		bundle  *recordBundle
	}{
		{name: "nil bundle", aspects: []string{"port", "tempete"}, bundle: nil},
		{name: "single aspect", aspects: []string{"port"}, bundle: withSegs},
		{name: "benchmark bundle", aspects: queryAspects(coverageBenchmarkQuery), bundle: withSegs},
		{name: "without extra segments", aspects: queryAspects(coverageBenchmarkQuery), bundle: &withoutSegs},
		{name: "without best segment text", aspects: queryAspects(coverageBenchmarkQuery), bundle: &withoutBestSegText},
		{name: "blank evidence", aspects: []string{"port", "tempete"}, bundle: blank},
		{name: "metadata only", aspects: []string{"port", "tempete"}, bundle: metadataOnly},
		{name: "duplicate aspects", aspects: []string{"port", "port", "tempete"}, bundle: withSegs},
		{name: "no matching aspects", aspects: []string{"inconnu", "absent"}, bundle: withSegs},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := candidateLexicalCoverageScale(tc.aspects, tc.bundle)
			want := referenceCandidateLexicalCoverageScale(tc.aspects, tc.bundle)
			sameCoverage(t, "candidateLexicalCoverageScale", got, want)
		})
	}
}

func BenchmarkLexicalPoolCoverage(b *testing.B) {
	aspects := queryAspects(coverageBenchmarkQuery)
	lexical := coverageBenchmarkPoolCandidates()
	b.ReportAllocs()
	for b.Loop() {
		_ = lexicalPoolCoverage(aspects, lexical)
	}
}

func BenchmarkCandidateLexicalCoverageScale(b *testing.B) {
	aspects := queryAspects(coverageBenchmarkQuery)
	bundle := coverageBenchmarkBundle()
	b.ReportAllocs()
	for b.Loop() {
		_ = candidateLexicalCoverageScale(aspects, bundle)
	}
}
