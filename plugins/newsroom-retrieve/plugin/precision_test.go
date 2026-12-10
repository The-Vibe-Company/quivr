package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func TestZeroRelevanceAbstentionThroughSearch(t *testing.T) {
	const layout = "TTTT"
	runLayout := func(t *testing.T, layout, extra string, score func(string, int) float64) *quivrplugin.SearchAnswer {
		t.Helper()
		tei := newTEI(t, score)
		ans, err := retriever{client: newRerankHTTPClient()}.Search(context.Background(), poolRequest(tei.srv.URL, extra, layout, nil, 10))
		if err != nil {
			t.Fatal(err)
		}
		return ans
	}
	run := func(t *testing.T, extra string, score func(string, int) float64) *quivrplugin.SearchAnswer {
		t.Helper()
		return runLayout(t, layout, extra, score)
	}
	rejectAll := func(string, int) float64 { return -8 }
	sparse := func(doc string, _ int) float64 {
		if strings.Contains(doc, "T002") {
			return -1
		}
		return -8
	}
	const abstain = `,"abstention_logit_floor":-3`

	// Every candidate confidently rejected: the confidence gate alone falls
	// back to the pure Stage-1 order (weight 0) and returns everything...
	if w := confidenceGateWeight([]float64{-8, -8, -8}, 0.9, -2.2, 2.2); w != 0 {
		t.Fatalf("gate weight on zero-relevance logits = %v, want 0", w)
	}
	if got := run(t, "", rejectAll); len(got.Ranking) != len(layout) {
		t.Fatalf("without abstention all %d candidates are returned, got %d", len(layout), len(got.Ranking))
	}
	// ...while the abstention gate answers "nothing matches".
	if got := run(t, abstain, rejectAll); len(got.Ranking) != 0 {
		t.Fatalf("zero-relevance query must abstain, got %v", rankIDs(got))
	}
	// A sparse genuine hit with a low but above-floor logit keeps the whole
	// result, and the gate still gives the reranker a say.
	if w := confidenceGateWeight([]float64{-1, -8, -8}, 0.9, -2.2, 2.2); !(w > 0) {
		t.Fatalf("gate weight on a sparse hit = %v, want > 0", w)
	}
	got := run(t, abstain, sparse)
	if len(got.Ranking) != len(layout) || !slices.Contains(rankIDs(got), "T002") {
		t.Fatalf("a sparse hit must keep the result, got %v", rankIDs(got))
	}

}

func TestRelevanceCutoffMinKeepZeroCanEmpty(t *testing.T) {
	cfg, err := readConfig(json.RawMessage(`{"relevance_floor":0,"relevance_cutoff_conf":-10,"relevance_cutoff_min_keep":0}`))
	if err != nil {
		t.Fatal(err)
	}
	rejected := []*recordBundle{scored("a", -5), scored("b", -6), {RecordID: "tail"}}
	if got := applyRelevanceCutoff(rejected, cfg); len(got) != 0 {
		t.Fatalf("min_keep 0 with every reranked Record below the floor must empty, got %d", len(got))
	}
	cfg.RelevanceCutoffMinKeep = 1
	if got := applyRelevanceCutoff([]*recordBundle{scored("a", -5), scored("b", -6)}, cfg); len(got) != 1 {
		t.Fatalf("min_keep 1 keeps the top Record, got %d", len(got))
	}
}

func TestDeepCutoffFill(t *testing.T) {
	const limit = 3
	const fill = `,"relevance_cutoff_fill":true`
	const soft = `,"soft_abstention":true`
	for _, tc := range []struct {
		name, layout, winner string
		scope                []string
	}{
		{"text", "TTTT", "T003", []string{"text"}},
	} {
		for _, space := range []string{"logit", "prob"} {
			t.Run(tc.name+"/"+space, func(t *testing.T) {
				tei := newProbabilityTEI(t, func(doc string) float64 {
					if strings.Contains(doc, tc.winner) {
						return 6
					}
					return -8
				})
				config := fmt.Sprintf(`,"rerank_score_space":%q,"rerank_ranking":"rerank_only","relevance_floor":0.5,"relevance_cutoff_conf":0.6,"relevance_cutoff_min_keep":0,"abstention_logit_floor":0.5`, space)
				ranker := retriever{client: newRerankHTTPClient()}
				run := func(req *quivrplugin.SearchRequest) *quivrplugin.SearchAnswer {
					t.Helper()
					answer, err := ranker.Search(t.Context(), req)
					if err != nil {
						t.Fatal(err)
					}
					return answer
				}

				fast := poolRequest(tei.srv.URL, config+fill, tc.layout, tc.scope, limit)
				fast.Profile = "default"
				// Deep fill and soft abstention use their own stage-one page.
				// Supply the incumbent order as the oracle for both deep routes.
				fastPage := run(fast)
				fastIDs := rankIDs(fastPage)
				remaining := slices.DeleteFunc(fastIDs, func(id string) bool { return id == tc.winner })
				if len(remaining) < limit-1 {
					t.Fatalf("fixture needs two distinct fast candidates besides %s, got %v", tc.winner, remaining)
				}
				want := append([]string{tc.winner}, remaining[:limit-1]...)
				if got := rankIDs(run(poolRequest(tei.srv.URL, config, tc.layout, tc.scope, limit))); !slices.Equal(got, want[:1]) {
					t.Fatalf("omitted fill option must return only the candidate above the cutoff, got %v", got)
				}
				if got := rankIDs(run(poolRequest(tei.srv.URL, config+fill+soft, tc.layout, tc.scope, limit))); !slices.Equal(got, want) {
					t.Fatalf("deep hit followed by remaining fast candidates: got %v, want %v", got, want)
				}

				rejectAll := newProbabilityTEI(t, func(string) float64 { return -8 })
				if got := run(poolRequest(rejectAll.srv.URL, config+fill, tc.layout, tc.scope, limit)); len(got.Ranking) != 0 {
					t.Fatalf("rejected query must still abstain with fill enabled, got %v", rankIDs(got))
				}
				got := run(poolRequest(rejectAll.srv.URL, config+fill+soft, tc.layout, tc.scope, limit))
				assertSoftAbstentionPage(t, fastPage, got, limit)

				// Every verdict clears abstention but falls below the relevance floor.
				score := newProbabilityTEI(t, func(string) float64 { return 2 })
				cutoffOnly := fmt.Sprintf(`,"rerank_score_space":%q,"relevance_floor":10,"relevance_cutoff_conf":0.6,"relevance_cutoff_min_keep":0,"abstention_logit_floor":0.5`, space)
				if got := run(poolRequest(score.srv.URL, cutoffOnly+fill+soft, tc.layout, tc.scope, limit)); len(got.Ranking) != 0 {
					t.Fatalf("a relevance cutoff without abstention must stay empty, got %v", rankIDs(got))
				}
			})
		}
	}
}

func assertSoftAbstentionPage(t *testing.T, fast, soft *quivrplugin.SearchAnswer, limit int) {
	t.Helper()
	const marker = " [newsroom:low_confidence=abstained]"
	if len(fast.Ranking) != limit || len(soft.Ranking) != limit {
		t.Fatalf("expected %d fast hits and %d marked hits, got %v and %v", limit, limit, rankIDs(fast), rankIDs(soft))
	}
	for i, got := range soft.Ranking {
		want := fast.Ranking[i]
		want.Explanation += marker
		if got != want {
			t.Fatalf("hit %d must preserve the fast hit and append the marker: got %+v, want %+v", i, got, want)
		}
	}
}

func TestDeepCutoffFillMinimumPrefix(t *testing.T) {
	const layout = "TTTTTTT"
	const config = `,"relevance_cutoff_fill":true,"relevance_fill_min_prefix":5,"rerank_ranking":"rerank_only","relevance_floor":0.5,"relevance_cutoff_conf":0.6,"relevance_cutoff_min_keep":0,"abstention_logit_floor":0.5`
	for _, tc := range []struct {
		prefix int
		want   []string
	}{
		{4, []string{"T003", "T004", "T005", "T006"}},
		{5, []string{"T002", "T003", "T004", "T005", "T006", "T000", "T001"}},
		{0, nil},
	} {
		t.Run(fmt.Sprint(tc.prefix), func(t *testing.T) {
			rejected := idRange("T", 0, len(layout)-tc.prefix)
			tei := newProbabilityTEI(t, func(doc string) float64 {
				for _, id := range rejected {
					if strings.Contains(doc, id) {
						return -8
					}
				}
				return 6
			})
			req := poolRequest(tei.srv.URL, config, layout, []string{"text"}, len(layout))
			answer, err := retriever{client: newRerankHTTPClient()}.Search(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			if got := rankIDs(answer); !slices.Equal(got, tc.want) {
				t.Fatalf("prefix %d: got %v, want %v", tc.prefix, got, tc.want)
			}
		})
	}
}

func TestDeepCutoffFillUsesOnlyReturnedFastPage(t *testing.T) {
	winner := &recordBundle{RecordID: "deep-hit", FinalScore: 2}
	shared := &recordBundle{RecordID: "shared-hit", FinalScore: 1}
	fastOnly := &recordBundle{RecordID: "fast-hit", FinalScore: 0.5}
	nextFast := &recordBundle{RecordID: "next-fast-hit", FinalScore: 3}
	fastCut := &recordBundle{RecordID: "fast-cut", FinalScore: 0.25}
	fused := []*recordBundle{shared, fastOnly, nextFast, fastCut}

	// A short fast page can include a shared hit and still contribute its
	// remaining hit alongside a record that only deep kept.
	got := fillShortDeepResults([]*recordBundle{winner, shared}, resultPage(fused, 3), 5, 0)
	if !slices.Equal(got, []*recordBundle{winner, shared, fastOnly, nextFast}) {
		ids := make([]string, 0, len(got))
		for _, b := range got {
			ids = append(ids, b.RecordID)
		}
		t.Fatalf("expected [deep-hit shared-hit fast-hit next-fast-hit] without fast-cut, got %v", ids)
	}
	if got[3].FinalScore != got[2].FinalScore {
		t.Fatalf("a filled hit with higher deep score must be clamped to its predecessor: got %v after %v", got[3].FinalScore, got[2].FinalScore)
	}
}

func longArticle() *recordBundle {
	filler := strings.Repeat("Les marchés ont ouvert en légère hausse dans un climat attentiste. ", 30)
	deep := filler + "La banque centrale européenne relève ses taux pour freiner l'inflation persistante. " + filler
	ord0, ord3 := 0, 3
	return &recordBundle{
		RecordID: "rec_T900",
		Title:    "Prévisions de la semaine",
		LeadSeg: &quivrplugin.Candidate{SegmentID: "T900-0", RecordID: "rec_T900", PartKey: "body", Modality: "text", PassageOrdinal: &ord0,
			Text: "Point d'étape hebdomadaire sur les principaux rendez-vous économiques et politiques. " + filler},
		BestSeg:    quivrplugin.Candidate{SegmentID: "T900-3", RecordID: "rec_T900", PartKey: "body", Modality: "text", PassageOrdinal: &ord3, TotalPassages: 6, Text: deep},
		HasBestSeg: true,
		Modality:   "text",
		CommonMetadata: &quivrplugin.CommonMetadata{PublishedAt: "2024-03-07T10:00:00Z", Place: []string{"Frankfurt"}, Country: []string{"Germany"},
			Subjects: []string{"economy"}, Tags: []string{"rates"}},
	}
}

func TestQueryFocusedSurrogateKeepsMatchedWindowAndMetadata(t *testing.T) {
	const query = "inflation banque centrale europeenne"
	b := longArticle()
	legacy := buildRerankDoc(b, 900, false)
	if strings.Contains(legacy, "banque centrale") {
		t.Fatalf("test premise: the legacy surrogate front-truncates the match away:\n%s", legacy)
	}
	off, _ := readConfig(json.RawMessage(`{}`))
	if got := newSurrogateOpts(off, query).rerankDoc(b, 900, false); got != legacy {
		t.Fatalf("disabled options must equal buildRerankDoc:\n%s\n---\n%s", got, legacy)
	}
	on, _ := readConfig(json.RawMessage(`{"rerank_query_snippets":true,"rerank_metadata_header":true}`))
	opts := newSurrogateOpts(on, query)
	doc := opts.rerankDoc(b, 900, false)
	for _, want := range []string{
		"[TITLE]: Prévisions de la semaine",
		"[DATE] 2024-03-07 [LOCATION] Frankfurt, Germany [TOPICS] economy, rates",
		"[LEAD]: Point d'étape hebdomadaire",
		"[MATCHED DEEP PASSAGE]: Les marchés",
		snippetGap,
		"banque centrale européenne relève ses taux",
	} {
		if !strings.Contains(doc, want) {
			t.Fatalf("focused surrogate lacks %q:\n%s", want, doc)
		}
	}
	if n := utf8.RuneCountInString(doc); n > 900 {
		t.Fatalf("focused surrogate is %d runes, cap 900", n)
	}
	// Header only (no snippets): the legacy layout on the budget the header
	// leaves, with the header line after [TITLE].
	hdr, _ := readConfig(json.RawMessage(`{"rerank_metadata_header":true}`))
	header := metadataHeader(b, 900/5)
	doc = newSurrogateOpts(hdr, query).rerankDoc(b, 900, false)
	if utf8.RuneCountInString(doc) > 900 || !strings.Contains(doc, "\n\n"+header+"\n\n[LEAD]: ") ||
		strings.Replace(doc, "\n\n"+header, "", 1) != buildRerankDoc(b, 900-utf8.RuneCountInString(header)-2, false) {
		t.Fatalf("header-only surrogate must be the legacy one plus the header:\n%s", doc)
	}
	noMeta := longArticle()
	noMeta.CommonMetadata = nil
	if got := newSurrogateOpts(hdr, query).rerankDoc(noMeta, 900, false); got != buildRerankDoc(noMeta, 900, false) {
		t.Fatalf("header-only without metadata must equal the legacy document:\n%s", got)
	}
	// Band (title + lead) view gets the header within its own budget.
	if band := opts.rerankDoc(b, 400, true); !strings.Contains(band, "[DATE]") || !strings.Contains(band, "[LEAD]: ") || utf8.RuneCountInString(band) > 400 {
		t.Fatalf("band view:\n%s", band)
	}
	// Photos keep their own surrogate.
}

func TestFocusSnippetBoundsAndFallbacks(t *testing.T) {
	aspects := queryAspects("banque centrale inflation")
	words := []string{"marché", "hausse", "été", "banque", "taux", "centrale", "inflation", "écart", "zone", "euro", "œuvre", "2024"}
	rng := rand.New(rand.NewPCG(7, 11))
	for trial := 0; trial < 300; trial++ {
		var sb strings.Builder
		for i := 0; i < 20+rng.IntN(400); i++ {
			sb.WriteString(words[rng.IntN(len(words))])
			sb.WriteString([]string{" ", ", ", ". ", "\n"}[rng.IntN(4)])
		}
		text := sb.String()
		budget := 1 + rng.IntN(700)
		got := focusSnippet(text, budget, aspects)
		if utf8.RuneCountInString(text) <= budget {
			if got != text {
				t.Fatalf("a text within budget must be unchanged")
			}
			continue
		}
		if n := utf8.RuneCountInString(got); n > budget {
			t.Fatalf("trial %d: snippet of %d runes exceeds budget %d", trial, n, budget)
		}
		if !utf8.ValidString(got) {
			t.Fatalf("trial %d: invalid UTF-8", trial)
		}
	}
	text := strings.Repeat("rien à signaler ici. ", 60)
	if got := focusSnippet(text, 300, aspects); got != string([]rune(text)[:300]) {
		t.Fatalf("no query aspect beyond the lead: the end is cut, got %q", got)
	}
	if got := focusSnippet(text, 300, nil); got != string([]rune(text)[:300]) {
		t.Fatalf("no aspects: the end is cut, got %q", got)
	}
}

func TestMetadataHeaderReachesTextRerankerThroughSearch(t *testing.T) {
	tei := newTEI(t, func(string, int) float64 { return 1 })
	req := poolRequest(tei.srv.URL, `,"rerank_metadata_header":true`, "TTT", []string{"text"}, 10)
	req.Served[0].Candidates[0].CommonMetadata = &quivrplugin.CommonMetadata{PublishedAt: "2023-11-02T08:00:00Z", Place: []string{"Rotterdam"}}
	if _, err := (retriever{client: newRerankHTTPClient()}).Search(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if tei.count() != 1 {
		t.Fatalf("expected one text rerank request, got %d", tei.count())
	}
	found := false
	for _, doc := range tei.requests[0] {
		if strings.Contains(doc, "T000") {
			found = strings.Contains(doc, "[DATE] 2023-11-02 [LOCATION] Rotterdam")
		}
	}
	if !found {
		t.Fatalf("the text reranker must see the metadata header: %q", tei.requests[0])
	}
}

func TestSoftAndKeywordMatchOnTextBM25Legs(t *testing.T) {
	spaces := []quivrplugin.SearchSpace{{ID: "text-space", Role: "served", QueryModalities: []string{"text"}, Indexes: []string{"text"}}}
	round1 := func(cfg, query string) []quivrplugin.CandidateRequest {
		t.Helper()
		req := &quivrplugin.SearchRequest{Round: 1, Limit: 10, Spaces: spaces, Configuration: json.RawMessage(cfg)}
		req.Query.Text, req.Query.Mode = query, "hybrid"
		ans, err := retriever{}.Search(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		return ans.Requests
	}
	bm25 := func(reqs []quivrplugin.CandidateRequest) []quivrplugin.CandidateRequest {
		var out []quivrplugin.CandidateRequest
		for _, r := range reqs {
			if r.Primitive == quivrplugin.PrimitiveBM25 {
				out = append(out, r)
			}
		}
		return out
	}
	for _, tc := range []struct {
		query string
		want  int // minimum_or_tokens_match, 0 for no keyword_match
	}{
		{"guerre ukraine drones", 2},
		{"inflation banque centrale européenne", 3},
		{"ukraine drones", 0},          // below bm25_soft_and_min_aspects
		{"la guerre et les drones", 0}, // stopwords cleaned: two tokens
		{"Quels effets de la guerre en Ukraine sur les drones ?", 3},
	} {
		legs := bm25(round1(`{"bm25_soft_and_ratio":0.6}`, tc.query))
		if len(legs) == 0 {
			t.Fatalf("%q: no BM25 leg", tc.query)
		}
		for _, r := range legs {
			switch {
			case tc.want == 0 && r.KeywordMatch != nil:
				t.Fatalf("%q: unexpected keyword_match %+v", tc.query, r.KeywordMatch)
			case tc.want > 0 && (r.KeywordMatch == nil || r.KeywordMatch.Operator != "or" || r.KeywordMatch.MinimumOrTokensMatch < 2):
				t.Fatalf("%q: leg %q keyword_match = %+v", tc.query, r.QueryText, r.KeywordMatch)
			}
		}
		if tc.want > 0 && legs[0].KeywordMatch.MinimumOrTokensMatch != tc.want {
			t.Fatalf("%q: minimum = %d, want %d", tc.query, legs[0].KeywordMatch.MinimumOrTokensMatch, tc.want)
		}
	}
	// Disabled (the default): the wire request carries no keyword_match.
	raw, _ := json.Marshal(round1(`{}`, "guerre ukraine drones"))
	if strings.Contains(string(raw), "keyword_match") {
		t.Fatalf("default requests must not carry keyword_match: %s", raw)
	}
	// Round 2 still recognizes the lexical leg that carried keyword_match.
	reqs := round1(`{"bm25_soft_and_ratio":0.6,"dense_view_mode":"none","lexical_view_mode":"none"}`, "guerre ukraine drones")
	served := make([]quivrplugin.ServedRequest, len(reqs))
	for i, r := range reqs {
		served[i] = quivrplugin.ServedRequest{Round: 1, RequestIndex: i, Request: r}
		if r.Primitive == quivrplugin.PrimitiveBM25 {
			served[i].Candidates = []quivrplugin.Candidate{{SegmentID: "L1", RecordID: "rec_L1", Text: "Guerre en Ukraine : les drones", Score: 7}}
		}
	}
	req := &quivrplugin.SearchRequest{Round: 2, Limit: 10, Spaces: spaces, Served: served,
		Configuration: json.RawMessage(`{"bm25_soft_and_ratio":0.6,"dense_view_mode":"none","lexical_view_mode":"none"}`)}
	req.Query.Text, req.Query.Mode = "guerre ukraine drones", "hybrid"
	ans, err := retriever{}.Search(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if got := rankIDs(ans); !slices.Equal(got, []string{"L1"}) {
		t.Fatalf("round 2 ranking = %v", got)
	}
}

func textDoc(id, text string) *recordBundle {
	c := quivrplugin.Candidate{SegmentID: id, RecordID: "rec_" + id, Text: text, PartKey: "body", Modality: "text"}
	return &recordBundle{RecordID: c.RecordID, BestSeg: c, HasBestSeg: true}
}

func TestMultiEntityGateIsLanguageSafe(t *testing.T) {
	head := []*recordBundle{
		textDoc("A", "Marie Dupont remporte l'élection municipale."),
		textDoc("B", "En mars, l'élection municipale a été reportée."),
		textDoc("C", "Résultats de l'élection régionale."),
		textDoc("D", "Annonce du résultat de l'élection."),
		textDoc("E", "Mise à jour du résultat de l'élection."),
	}
	head[3].CommonMetadata = &quivrplugin.CommonMetadata{Persons: []string{"Marie Dupont"}}
	head[4].CommonMetadata = &quivrplugin.CommonMetadata{Author: []string{"Marie Dupont"}}
	// The French light stemmer folds "Marie" and "mars" to the same stem, so
	// the single gate sees the entity in B.
	if frenchLightStem("marie") != frenchLightStem("mars") {
		t.Fatal("test premise: marie and mars share a light stem")
	}
	single := entityGatePenalties("Marie élection", head, 1)
	if want := []float64{0, 0, 1, 0, 0}; !slices.Equal(single, want) {
		t.Fatalf("single gate penalties (including stem match and metadata matches) = %v, want %v", single, want)
	}
	multi := multiEntityGatePenalties("Marie élection", head, 1, 0)
	if want := []float64{0, 1, 1, 0, 0}; !slices.Equal(multi, want) {
		t.Fatalf("multi gate penalties (including exact names in metadata) = %v, want %v", multi, want)
	}
}

func TestMultiEntityGateRequiresTwoRarestEntitiesAndPhrases(t *testing.T) {
	head := []*recordBundle{
		textDoc("A", "Obama and Merkel met at the summit."),
		textDoc("B", "Obama spoke at the summit."),
		textDoc("C", "Merkel spoke at the summit."),
		textDoc("D", "The summit opened."),
	}
	pen := multiEntityGatePenalties("Obama Merkel summit", head, 1, 0)
	if want := []float64{0, 0.5, 0.5, 1}; !slices.Equal(pen, want) {
		t.Fatalf("penalties = %v, want %v", pen, want)
	}
	// Phrase proximity: every document holds all three words, so only the
	// adjacency of "banque centrale" and "centrale europeenne" discriminates.
	// The trailing "europeenne taux" pair never matches and must not dilute the penalty.
	phrase := []*recordBundle{
		textDoc("A", "Taux en hausse. La banque centrale européenne publie son rapport."),
		textDoc("B", "Taux en hausse. La banque publique finance depuis des années une nouvelle centrale solaire, un projet salué par la Commission européenne."),
		textDoc("C", "Taux en hausse. Selon la banque centrale, la croissance de la zone ralentit nettement selon la Commission européenne."),
	}
	const phraseQuery = "banque centrale européenne taux"
	if multiEntityGatePenalties(phraseQuery, phrase, 1, 0) != nil {
		t.Fatal("without proximity no term discriminates: no penalty")
	}
	pen = multiEntityGatePenalties(phraseQuery, phrase, 1, 0.5)
	if want := []float64{0, 0.5, 0.25}; !slices.Equal(pen, want) {
		t.Fatalf("proximity penalties = %v, want %v from two discriminating pairs", pen, want)
	}
	// A captionless bundle has no evidence and must not make a pair universal among
	// evidence-bearing hits look discriminating.
	withEmpty := []*recordBundle{
		textDoc("A", "La banque centrale européenne publie son rapport."),
		textDoc("B", "Selon la banque centrale, la croissance ralentit pour la Commission européenne."),
		textDoc("E", ""),
	}
	if got, want := multiEntityGatePenalties("banque centrale européenne", withEmpty, 1, 0.5), []float64{0, 0.5, 0}; !slices.Equal(got, want) {
		t.Fatalf("proximity with empty bundle = %v, want %v", got, want)
	}
	// The configuration routes to the right gate.
	cfg, _ := readConfig(json.RawMessage(`{"entity_gate_strength":1,"entity_gate_mode":"multi","entity_gate_proximity":0.5}`))
	if got := cfg.entityGate(phraseQuery, phrase); !slices.Equal(got, pen) {
		t.Fatalf("entityGate(multi) = %v, want %v", got, pen)
	}
	legacy, _ := readConfig(json.RawMessage(`{"entity_gate_strength":1}`))
	if got := legacy.entityGate("Obama Merkel summit", head); !slices.Equal(got, entityGatePenalties("Obama Merkel summit", head, 1)) {
		t.Fatalf("default entity_gate_mode must stay the single gate: %v", got)
	}
}

func TestNearDuplicateFoldingFreesRerankBudget(t *testing.T) {
	tei := newTEI(t, func(string, int) float64 { return 1 })
	req := poolRequest(tei.srv.URL, `,"near_dup_jaccard":0.9,"rerank_top_k":2,"rerank_band_end":0`, "TTTT", nil, 10)
	// T001 re-sends T000's story (same headline and lead).
	dup := &req.Served[0].Candidates[1]
	dup.Title, dup.Text = req.Served[0].Candidates[0].Title, req.Served[0].Candidates[0].Text
	ans, err := retriever{client: newRerankHTTPClient()}.Search(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if tei.count() != 1 || !slices.Equal(tei.ids(0), []string{"T000", "T002"}) {
		t.Fatalf("the reranker must score distinct stories only: %v", tei.requests)
	}
	got := rankIDs(ans)
	if len(got) != 4 || !slices.Contains(got, "T001") || slices.Index(got, "T001") < 2 {
		t.Fatalf("the folded duplicate stays in the result after the window: %v", got)
	}
	for i := 1; i < len(ans.Ranking); i++ {
		if ans.Ranking[i].Score > ans.Ranking[i-1].Score {
			t.Fatalf("scores must stay non-increasing: %+v", ans.Ranking)
		}
	}
	if !strings.Contains(ans.Ranking[slices.Index(got, "T001")].Explanation, "near_dup") {
		t.Fatalf("folded explanation = %q", ans.Ranking[slices.Index(got, "T001")].Explanation)
	}
}

// With the default Recall Band on, folded duplicates are parked past the band
// so neither the window nor the band scores them, and they keep their tag.
func TestNearDuplicateFoldingSkipsRecallBand(t *testing.T) {
	for _, policy := range []string{"fixed", "map_safe"} {
		t.Run(policy, func(t *testing.T) {
			tei := newTEI(t, func(string, int) float64 { return 1 })
			layout := strings.Repeat("T", 60)
			req := poolRequest(tei.srv.URL, `,"near_dup_jaccard":0.9,"rerank_depth_policy":"`+policy+`"`, layout, nil, 60)
			dup := &req.Served[0].Candidates[1]
			dup.Title, dup.Text = req.Served[0].Candidates[0].Title, req.Served[0].Candidates[0].Text
			ans, err := retriever{client: newRerankHTTPClient()}.Search(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			sent := 0
			for n := 0; n < tei.count(); n++ {
				for _, id := range tei.ids(n) {
					sent++
					if id == "T000" && sent > 1 {
						t.Fatalf("the duplicate of T000 was sent to the reranker: %v", tei.requests)
					}
				}
			}
			if policy == "fixed" && sent != 59 {
				t.Fatalf("the reranker must score the 59 distinct stories (window + band), got %d", sent)
			}
			got := rankIDs(ans)
			if i := slices.Index(got, "T001"); i != 59 || !strings.Contains(ans.Ranking[i].Explanation, "near_dup") {
				t.Fatalf("the folded duplicate must follow the band with its tag: rank %d, %q", i, ans.Ranking[max(0, i)].Explanation)
			}
		})
	}
}

// Under preserve_rank the text Records are folded (pinned photos do not
// count against the window).
// A pool no larger than rerank_top_k must not pull folded Records back into
// the rerank window.
func TestNearDuplicateFoldingSmallPool(t *testing.T) {
	tei := newTEI(t, func(string, int) float64 { return 1 })
	req := poolRequest(tei.srv.URL, `,"near_dup_jaccard":0.9`, strings.Repeat("T", 10), nil, 10)
	dup := &req.Served[0].Candidates[1]
	dup.Title, dup.Text = req.Served[0].Candidates[0].Title, req.Served[0].Candidates[0].Text
	ans, err := retriever{client: newRerankHTTPClient()}.Search(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if tei.count() != 1 || len(tei.ids(0)) != 9 {
		t.Fatalf("the reranker must score the 9 distinct stories only: %v", tei.requests)
	}
	got := rankIDs(ans)
	if i := slices.Index(got, "T001"); i != 9 || !strings.Contains(ans.Ranking[i].Explanation, "near_dup") {
		t.Fatalf("the folded duplicate must rank last with its tag: rank %d, %q", i, ans.Ranking[max(0, i)].Explanation)
	}
}

// Fast text search folds near-duplicates even though it never runs the text
// reranker: the duplicate leaves its early slot, keeps its tag, and the page
// stays score-monotone.
func TestFastTextNearDuplicateFolding(t *testing.T) {
	tei := newTEI(t, func(string, int) float64 { return 1 })
	req := poolRequest(tei.srv.URL, `,"near_dup_jaccard":0.85`, strings.Repeat("T", 6), []string{"text"}, 6)
	req.Profile = "fast"
	dup := &req.Served[0].Candidates[1]
	dup.Title, dup.Text = req.Served[0].Candidates[0].Title, req.Served[0].Candidates[0].Text
	ans, err := retriever{client: newRerankHTTPClient()}.Search(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if tei.count() != 0 {
		t.Fatalf("fast text search must not call the reranker: %v", tei.requests)
	}
	got := rankIDs(ans)
	want := []string{"T000", "T002", "T003", "T004", "T005", "T001"}
	if !slices.Equal(got, want) {
		t.Fatalf("fast ranking = %v, want %v", got, want)
	}
	if i := slices.Index(got, "T001"); !strings.Contains(ans.Ranking[i].Explanation, "near_dup") {
		t.Fatalf("folded duplicate explanation = %q", ans.Ranking[i].Explanation)
	}
	for i := 1; i < len(ans.Ranking); i++ {
		if ans.Ranking[i].Score > ans.Ranking[i-1].Score {
			t.Fatalf("scores must stay non-increasing: %+v", ans.Ranking)
		}
	}
}

// With a page shorter than the pool, the folded duplicate is parked past the
// returned page so the fast frame shows only distinct stories.
func TestFastTextNearDuplicateFoldingPastPage(t *testing.T) {
	tei := newTEI(t, func(string, int) float64 { return 1 })
	req := poolRequest(tei.srv.URL, `,"near_dup_jaccard":0.85`, strings.Repeat("T", 8), []string{"text"}, 3)
	req.Profile = "fast"
	dup := &req.Served[0].Candidates[1]
	dup.Title, dup.Text = req.Served[0].Candidates[0].Title, req.Served[0].Candidates[0].Text
	ans, err := retriever{client: newRerankHTTPClient()}.Search(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := rankIDs(ans), []string{"T000", "T002", "T003"}; !slices.Equal(got, want) {
		t.Fatalf("fast page = %v, want %v", got, want)
	}
}

// near_dup_jaccard 0 is the default and leaves the fast path untouched.
func TestFastTextNearDuplicateFoldingDisabled(t *testing.T) {
	tei := newTEI(t, func(string, int) float64 { return 1 })
	req := poolRequest(tei.srv.URL, ``, strings.Repeat("T", 6), []string{"text"}, 6)
	req.Profile = "fast"
	dup := &req.Served[0].Candidates[1]
	dup.Title, dup.Text = req.Served[0].Candidates[0].Title, req.Served[0].Candidates[0].Text
	ans, err := retriever{client: newRerankHTTPClient()}.Search(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := rankIDs(ans), []string{"T000", "T001", "T002", "T003", "T004", "T005"}; !slices.Equal(got, want) {
		t.Fatalf("fast ranking without near_dup_jaccard = %v, want %v", got, want)
	}
	for _, hit := range ans.Ranking {
		if strings.Contains(hit.Explanation, "near_dup") {
			t.Fatalf("unexpected near_dup tag with folding disabled: %q", hit.Explanation)
		}
	}
}

// Deep reranking folds once; the reranked path must not apply the fast folding
// a second time and duplicate the tag.
func TestDeepTextNearDuplicateFoldingDoesNotDoubleFold(t *testing.T) {
	tei := newTEI(t, func(string, int) float64 { return 1 })
	req := poolRequest(tei.srv.URL, `,"near_dup_jaccard":0.9,"rerank_top_k":2,"rerank_band_end":0`, strings.Repeat("T", 6), []string{"text"}, 10)
	dup := &req.Served[0].Candidates[1]
	dup.Title, dup.Text = req.Served[0].Candidates[0].Title, req.Served[0].Candidates[0].Text
	ans, err := retriever{client: newRerankHTTPClient()}.Search(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	got := rankIDs(ans)
	if n := slices.Index(got, "T001"); n < 0 {
		t.Fatalf("the folded duplicate must stay in the result: %v", got)
	}
	if n := slices.Index(got, "T001"); strings.Count(ans.Ranking[n].Explanation, "near_dup") != 1 {
		t.Fatalf("the folded duplicate must be tagged exactly once: %q", ans.Ranking[n].Explanation)
	}
	count := 0
	for _, id := range got {
		if id == "T001" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("the duplicate must appear once, got %d: %v", count, got)
	}
}

func TestPrecisionConfigDefaultsAndBounds(t *testing.T) {
	cfg, err := readConfig(json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CacheScores || cfg.CacheMaxEntries != 4096 || cfg.CacheTTLSeconds != 300 ||
		cfg.SoftAbstention || cfg.AbstentionLogitFloor != nil ||
		cfg.RerankQuerySnippets || cfg.RerankMetadataHeader || cfg.BM25SoftAndRatio != 0 || cfg.BM25SoftAndMinAspects != 3 ||

		cfg.EntityGateMode != "single" || cfg.EntityGateProximity != 0 || cfg.NearDupJaccard != 0 || cfg.RelevanceCutoffMinKeep != 3 {
		t.Fatalf("unexpected precision defaults: %+v", cfg)
	}
	if _, err := readConfig(json.RawMessage(`{"abstention_logit_floor":-3,
		"rerank_query_snippets":true,"rerank_metadata_header":true,"bm25_soft_and_ratio":0.6,"bm25_soft_and_min_aspects":4,
		"entity_gate_mode":"multi","entity_gate_proximity":0.5,
		"near_dup_jaccard":0.85,"relevance_cutoff_min_keep":0}`)); err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string]string{

		"abst": `{"abstention_logit_floor":31}`,

		"soft_abstention_no_floor": `{"soft_abstention":true}`,
		"cache_max_entries":        `{"cache_max_entries":65537}`,
		"cache_ttl_seconds":        `{"cache_ttl_seconds":0}`,
		"ratio":                    `{"bm25_soft_and_ratio":1.5}`,
		"min_aspects":              `{"bm25_soft_and_min_aspects":1}`,

		"gate_mode": `{"entity_gate_mode":"pairs"}`,
		"proximity": `{"entity_gate_proximity":3}`,
		"near_dup":  `{"near_dup_jaccard":1.1}`,
	} {
		if _, err := readConfig(json.RawMessage(raw)); err == nil {
			t.Fatalf("%s: expected invalid_configuration for %s", name, raw)
		}
	}
}

// Every configuration key is declared in the manifest schema, which rejects
// unknown properties, so each knob can actually be set.
func TestEveryConfigKeyIsDeclaredInManifest(t *testing.T) {
	raw, err := os.ReadFile("../quivr-plugin.yaml")
	if err != nil {
		t.Fatal(err)
	}
	manifest := string(raw)
	typ := reflect.TypeOf(configuration{})
	for i := 0; i < typ.NumField(); i++ {
		key := strings.Split(typ.Field(i).Tag.Get("json"), ",")[0]
		if key == "" || key == "-" {
			continue
		}
		if !strings.Contains(manifest, "\n      "+key+":\n") {
			t.Errorf("configuration key %q is not declared in quivr-plugin.yaml", key)
		}
	}
}

func BenchmarkRerankDocLegacy(b *testing.B) {
	doc := longArticle()
	for b.Loop() {
		_ = buildRerankDoc(doc, 2000, false)
	}
}

func BenchmarkRerankDocFocused(b *testing.B) {
	cfg, _ := readConfig(json.RawMessage(`{"rerank_query_snippets":true,"rerank_metadata_header":true}`))
	opts := newSurrogateOpts(cfg, "inflation banque centrale europeenne")
	doc := longArticle()
	for b.Loop() {
		_ = opts.rerankDoc(doc, 2000, false)
	}
}

func scored(id string, s float64) *recordBundle {
	return &recordBundle{RecordID: id, BestSeg: quivrplugin.Candidate{SegmentID: id}, HasBestSeg: true, RerankScore: s, HasRerankScore: true}
}

func TestRelevanceCutoff(t *testing.T) {
	floor := -4.0
	cfg, err := readConfig(json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	tailDoc := &recordBundle{RecordID: "tail", BestSeg: quivrplugin.Candidate{SegmentID: "tail"}, HasBestSeg: true}
	sparse := []*recordBundle{scored("a", 5), scored("b", -1), scored("c", -6), scored("d", -7), scored("e", -2), tailDoc}
	if got := applyRelevanceCutoff(sparse, cfg); len(got) != len(sparse) {
		t.Fatal("cutoff must be off by default")
	}
	cfg.RelevanceFloor = &floor
	cfg.RelevanceCutoffMinKeep = 1
	ids := func(bs []*recordBundle) string {
		var s []string
		for _, b := range bs {
			s = append(s, b.RecordID)
		}
		return strings.Join(s, ",")
	}
	if got := ids(applyRelevanceCutoff(sparse, cfg)); got != "a,b,e" {
		t.Fatalf("sparse query cutoff = %s", got)
	}
	// Unconfident top-1: no cutoff (zero-match queries are left to the caller).
	weak := []*recordBundle{scored("a", 1), scored("b", -9)}
	if got := applyRelevanceCutoff(weak, cfg); len(got) != 2 {
		t.Fatal("cutoff must require a confident top-1")
	}
	// Broad query: everything clears the floor, nothing is dropped, tail kept.
	broad := []*recordBundle{scored("a", 6), scored("b", 4), scored("c", 1), tailDoc}
	if got := applyRelevanceCutoff(broad, cfg); len(got) != 4 {
		t.Fatal("broad queries must be untouched")
	}
	// min_keep is honoured and the result is never empty.
	cfg.RelevanceCutoffMinKeep = 3
	if got := ids(applyRelevanceCutoff(sparse, cfg)); got != "a,b,c,e" {
		t.Fatalf("min_keep cutoff = %s", got)
	}
}

func TestTailDropGapMeasuresFromRankOne(t *testing.T) {
	cfg, err := readConfig(json.RawMessage(`{"tail_drop_gap":4.5,"relevance_cutoff_min_keep":0,"relevance_cutoff_conf":2}`))
	if err != nil {
		t.Fatal(err)
	}
	// Rank 1 scores 3; rank 2 scores 6 (the max); rank 3 trails rank 1 by 4.4
	// (kept) but the max by 7.4.
	pool := []*recordBundle{scored("a", 3), scored("b", 6), scored("c", -1.4), scored("d", -2)}
	if got := applyRelevanceCutoff(pool, cfg); !slices.Equal(got, pool[:3]) {
		t.Fatalf("kept %v, want the first three hits", got)
	}
}

// --- near-duplicate folding: exactness and speed ---

// legacyFoldNearDuplicates is the pre-optimization folding path (joined
// title+lead string, tokenSetOf, full jaccard), kept as the reference for the
// equivalence tests and the paired benchmarks.
func legacyFoldNearDuplicates(bundles []*recordBundle, window, horizon int, tau float64, leadChars int) []*recordBundle {
	if !(tau > 0) || window <= 0 || len(bundles) < 2 {
		return bundles
	}
	var kept, folded []*recordBundle
	var keptSets []map[string]bool
	i := 0
	for ; i < len(bundles) && len(kept) < window; i++ {
		b := bundles[i]
		var set map[string]bool
		if !isPhotoBundle(b) {
			title, lead := extractTitleAndLead(b, leadChars)
			set = tokenSetOf(title + " " + lead)
		}
		dup := false
		if len(set) >= nearDupMinTokens {
			for _, k := range keptSets {
				if len(k) >= nearDupMinTokens && jaccard(set, k) >= tau {
					dup = true
					break
				}
			}
		}
		if dup {
			folded = append(folded, b)
			continue
		}
		kept = append(kept, b)
		keptSets = append(keptSets, set)
	}
	if len(folded) == 0 {
		return bundles
	}
	rest := bundles[i:]
	split := min(len(rest), max(0, horizon-len(kept)))
	out := make([]*recordBundle, 0, len(bundles))
	out = append(out, kept...)
	out = append(out, rest[:split]...)
	ceiling := out[len(out)-1].FinalScore
	for _, b := range folded {
		b.FinalScore = math.Min(b.FinalScore, ceiling)
		b.NearDup = true
		appendExplanationTag(b, "near_dup")
		out = append(out, b)
	}
	return append(out, rest[split:]...)
}

func setOf(words ...string) map[string]bool {
	s := make(map[string]bool, len(words))
	for _, w := range words {
		s[w] = true
	}
	return s
}

// interned maps two string sets to the sorted id slices jaccardAtLeast takes.
func interned(a, b map[string]bool) ([]int32, []int32) {
	ids := map[string]int32{}
	conv := func(m map[string]bool) []int32 {
		out := []int32{}
		for t := range m {
			id, ok := ids[t]
			if !ok {
				id = int32(len(ids))
				ids[t] = id
			}
			out = append(out, id)
		}
		slices.Sort(out)
		return out
	}
	return conv(a), conv(b)
}

func atLeast(a, b map[string]bool, tau float64) bool {
	x, y := interned(a, b)
	return jaccardAtLeast(x, y, tau)
}

func numberedSet(prefix string, from, to int) map[string]bool {
	s := make(map[string]bool, to-from)
	for i := from; i < to; i++ {
		s[fmt.Sprintf("%s%d", prefix, i)] = true
	}
	return s
}

func TestJaccardAtLeastBoundaries(t *testing.T) {
	empty := map[string]bool{}
	abcd := setOf("a", "b", "c", "d")
	// |a|=10, |b|=10, inter=8: J = 8/12 = 2/3 exactly as computed by jaccard.
	a, b := numberedSet("w", 0, 10), numberedSet("w", 2, 12)
	j := jaccard(a, b)
	for _, tc := range []struct {
		name string
		a, b map[string]bool
		tau  float64
		want bool
	}{
		{"both empty, positive tau", empty, empty, 0.5, false},
		{"both empty, zero tau", empty, empty, 0, true},
		{"one empty", empty, abcd, 0.1, false},
		{"one empty, zero tau", abcd, empty, 0, true},
		{"identical at tau 1", abcd, setOf("d", "c", "b", "a"), 1, true},
		{"identical below 1", abcd, abcd, 0.9, true},
		{"disjoint", abcd, setOf("e", "f", "g", "h"), 0.01, false},
		{"exactly tau", a, b, j, true},
		{"tau minus ulp", a, b, math.Nextafter(j, 0), true},
		{"tau plus ulp", a, b, math.Nextafter(j, 1), false},
		{"tau minus eps", a, b, j - 1e-12, true},
		{"tau plus eps", a, b, j + 1e-12, false},
		// Cardinality bound: 4/10 caps J at 0.4 even for a subset.
		{"subset at size ratio", numberedSet("w", 0, 4), numberedSet("w", 0, 10), 0.4, true},
		{"subset above size ratio", numberedSet("w", 0, 4), numberedSet("w", 0, 10), math.Nextafter(0.4, 1), false},
		{"NaN tau", abcd, abcd, math.NaN(), false},
	} {
		if got := atLeast(tc.a, tc.b, tc.tau); got != tc.want {
			t.Errorf("%s: jaccardAtLeast = %v, want %v", tc.name, got, tc.want)
		}
		if got, ref := atLeast(tc.a, tc.b, tc.tau), jaccard(tc.a, tc.b) >= tc.tau; got != ref {
			t.Errorf("%s: jaccardAtLeast = %v but jaccard >= tau is %v", tc.name, got, ref)
		}
	}
}

// jaccardAtLeast must agree with jaccard(a, b) >= tau everywhere, including at
// every attainable ratio and its float neighbours.
func TestJaccardAtLeastMatchesJaccard(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 11))
	for iter := 0; iter < 4000; iter++ {
		na, nb := rng.IntN(40), rng.IntN(40)
		universe := 1 + rng.IntN(60)
		a, b := map[string]bool{}, map[string]bool{}
		for range na {
			a[fmt.Sprint(rng.IntN(universe))] = true
		}
		for range nb {
			b[fmt.Sprint(rng.IntN(universe))] = true
		}
		j := jaccard(a, b)
		taus := []float64{j, math.Nextafter(j, 0), math.Nextafter(j, 2), rng.Float64(), 1, 1e-9}
		// Every ratio inter/(total-inter) attainable for these sizes.
		total := len(a) + len(b)
		for k := 0; k <= min(len(a), len(b)) && total > 0; k++ {
			r := float64(k) / float64(total-k)
			taus = append(taus, r, math.Nextafter(r, 0), math.Nextafter(r, 2))
		}
		for _, tau := range taus {
			if got, want := atLeast(a, b, tau), j >= tau; got != want {
				t.Fatalf("|a|=%d |b|=%d J=%v tau=%v: jaccardAtLeast=%v want %v", len(a), len(b), j, tau, got, want)
			}
			if got := atLeast(b, a, tau); got != (j >= tau) {
				t.Fatalf("jaccardAtLeast is not symmetric at J=%v tau=%v", j, tau)
			}
		}
	}
}

func TestTitleLeadTokenSetMatchesJoinedTokenSet(t *testing.T) {
	cases := [][2]string{
		{"", ""},
		{"Titre", ""},
		{"", "Le chapeau de l'article."},
		{"La BCE relève ses taux", "Francfort — La Banque centrale européenne a relevé ses taux directeurs de 25 points."},
		{"ends-mid", "word continues"},
		{"Élection: 2024", "résultats définitifs, 12% d'abstention"},
		{"bad\xffutf8", "\xfe\xfflead text"},
		{"   ", "  ,,  "},
	}
	dict := newTokenDict(len(cases))
	for _, c := range cases {
		ids := dict.titleLeadSet(c[0], c[1])
		if !slices.IsSorted(ids) || len(slices.Compact(slices.Clone(ids))) != len(ids) {
			t.Fatalf("titleLeadSet(%q, %q) = %v is not strictly increasing", c[0], c[1], ids)
		}
		names := make(map[int32]string, len(dict.ids))
		for tok, id := range dict.ids {
			names[id] = tok
		}
		got := map[string]bool{}
		for _, id := range ids {
			got[names[id]] = true
		}
		if want := tokenSetOf(c[0] + " " + c[1]); !maps.Equal(got, want) {
			t.Errorf("titleLeadSet(%q, %q) = %v, want %v", c[0], c[1], got, want)
		}
	}
	for _, s := range []string{"", " a  b ", "x", "naïve café,déjà-vu", "\xffab\xffcd\xff", "42 l'an 2000!"} {
		var got []string
		forEachWord(s, func(w string) { got = append(got, w) })
		if want := strings.FieldsFunc(s, contentSeparator); !slices.Equal(got, want) && !(len(got) == 0 && len(want) == 0) {
			t.Errorf("forEachWord(%q) = %q, want %q", s, got, want)
		}
	}
}

// newsPool builds n text bundles with realistic headline+lead texts; every
// dupEvery-th bundle re-sends an earlier story with a one-word edit.
func newsPool(n, dupEvery int) []*recordBundle {
	topics := []string{"banque centrale européenne", "élection municipale", "réforme des retraites", "climat et énergie",
		"marché de l'emploi", "inflation alimentaire", "transport ferroviaire", "santé publique", "budget de l'État", "football européen"}
	verbs := []string{"annonce", "relève", "conteste", "publie", "reporte", "examine", "prolonge", "suspend"}
	out := make([]*recordBundle, 0, n)
	for i := range n {
		src := i
		if dupEvery > 0 && i > 0 && i%dupEvery == 0 {
			src = i - 1
		}
		topic, verb := topics[src%len(topics)], verbs[(src/len(topics))%len(verbs)]
		title := fmt.Sprintf("Le gouvernement %s un plan sur %s numéro %d", verb, topic, src)
		lead := fmt.Sprintf("Paris — Le ministre %s ce mardi les détails du dossier %s, %d semaines après les premières consultations avec les partenaires sociaux et les élus locaux.", verb, topic, src)
		if src != i {
			lead += " Mise à jour."
		}
		c := quivrplugin.Candidate{SegmentID: fmt.Sprintf("S%03d", i), RecordID: fmt.Sprintf("R%03d", i), PartKey: "body", Start: 0, Text: lead, Modality: "text"}
		out = append(out, &recordBundle{RecordID: c.RecordID, Title: title, BestSeg: c, HasBestSeg: true, LeadSeg: &c,
			FinalScore: 1 - float64(i)/float64(2*n), Explanation: "newsroom(convex,legs=2)"})
	}
	return out
}

func cloneBundles(in []*recordBundle) []*recordBundle {
	out := make([]*recordBundle, len(in))
	for i, b := range in {
		c := *b
		out[i] = &c
	}
	return out
}

func TestFoldNearDuplicatesMatchesLegacy(t *testing.T) {
	for _, dupEvery := range []int{0, 2, 3, 7} {
		for _, tau := range []float64{0.3, 0.6, 0.85, 0.9, 1} {
			for _, window := range []int{1, 5, 20, 60} {
				pool := newsPool(60, dupEvery)
				got := foldNearDuplicates(cloneBundles(pool), window, window+10, tau, 250)
				want := legacyFoldNearDuplicates(cloneBundles(pool), window, window+10, tau, 250)
				if len(got) != len(want) {
					t.Fatalf("dup=%d tau=%v window=%d: len %d != %d", dupEvery, tau, window, len(got), len(want))
				}
				for i := range got {
					g, w := got[i], want[i]
					if g.RecordID != w.RecordID || g.FinalScore != w.FinalScore || g.NearDup != w.NearDup || g.Explanation != w.Explanation {
						t.Fatalf("dup=%d tau=%v window=%d rank %d: got %s/%v/%v/%q want %s/%v/%v/%q", dupEvery, tau, window, i,
							g.RecordID, g.FinalScore, g.NearDup, g.Explanation, w.RecordID, w.FinalScore, w.NearDup, w.Explanation)
					}
				}
			}
		}
	}
}

// Folded Records keep the "near_dup" tag and are clamped to the score of
// their new predecessor.
func TestFoldNearDuplicatesCeilingAndTag(t *testing.T) {
	pool := newsPool(6, 2) // R002 and R004 re-send R001 and R003.
	pool[2].FinalScore = 5 // above every kept score: must be clamped
	out := foldNearDuplicates(pool, 3, 3, 0.8, 250)
	var ids []string
	for _, b := range out {
		ids = append(ids, b.RecordID)
	}
	if want := []string{"R000", "R001", "R003", "R002", "R004", "R005"}; !slices.Equal(ids, want) {
		t.Fatalf("fold order = %v, want %v", ids, want)
	}
	if out[3].FinalScore != out[2].FinalScore || !out[3].NearDup || !strings.Contains(out[3].Explanation, "near_dup") {
		t.Fatalf("folded record = %+v", out[3])
	}
}

func BenchmarkFoldNearDuplicatesLegacy(b *testing.B) {
	pool := newsPool(60, 3)
	b.ReportAllocs()
	for b.Loop() {
		_ = legacyFoldNearDuplicates(cloneBundles(pool), 40, 50, 0.85, 250)
	}
}

func BenchmarkFoldNearDuplicates(b *testing.B) {
	pool := newsPool(60, 3)
	b.ReportAllocs()
	for b.Loop() {
		_ = foldNearDuplicates(cloneBundles(pool), 40, 50, 0.85, 250)
	}
}

func BenchmarkNearDupJaccardLegacy(b *testing.B) {
	sets := make([]map[string]bool, 0, 40)
	for _, bd := range newsPool(40, 0) {
		title, lead := extractTitleAndLead(bd, 250)
		sets = append(sets, tokenSetOf(title+" "+lead))
	}
	b.ReportAllocs()
	for b.Loop() {
		for i := range sets {
			for j := range i {
				_ = jaccard(sets[i], sets[j]) >= 0.85
			}
		}
	}
}

func BenchmarkNearDupJaccard(b *testing.B) {
	sets := make([][]int32, 0, 40)
	dict := newTokenDict(40)
	for _, bd := range newsPool(40, 0) {
		title, lead := extractTitleAndLead(bd, 250)
		sets = append(sets, dict.titleLeadSet(title, lead))
	}
	b.ReportAllocs()
	for b.Loop() {
		for i := range sets {
			for j := range i {
				_ = jaccardAtLeast(sets[i], sets[j], 0.85)
			}
		}
	}
}

func BenchmarkNearDupTokenSetLegacy(b *testing.B) {
	title, lead := extractTitleAndLead(newsPool(1, 0)[0], 250)
	b.ReportAllocs()
	for b.Loop() {
		_ = tokenSetOf(title + " " + lead)
	}
}

func BenchmarkNearDupTokenSet(b *testing.B) {
	title, lead := extractTitleAndLead(newsPool(1, 0)[0], 250)
	dict := newTokenDict(1)
	b.ReportAllocs()
	for b.Loop() {
		dict.arena = dict.arena[:0]
		_ = dict.titleLeadSet(title, lead)
	}
}
