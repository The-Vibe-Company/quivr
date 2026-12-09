package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func BenchmarkScoreProgressiveSharded(b *testing.B) {
	// Model replicas that each process up to eight documents per 250 ms
	// microbatch. An unsharded 15-document request needs two microbatches
	// on one replica. Network latency can be set separately using netem.
	const batchSize = 8
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Texts []string `json:"texts"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, "invalid payload", http.StatusBadRequest)
			return
		}
		requests.Add(1)
		batches := (len(payload.Texts) + batchSize - 1) / batchSize
		time.Sleep(time.Duration(batches) * 250 * time.Millisecond)
		scores := make([]struct {
			Index int     `json:"index"`
			Score float64 `json:"score"`
		}, len(payload.Texts))
		for i := range scores {
			scores[i].Index, scores[i].Score = i, 0.75
		}
		_ = json.NewEncoder(w).Encode(scores)
	}))
	defer server.Close()

	cfg, err := readConfig(json.RawMessage(fmt.Sprintf(`{"rerank_endpoint":%q,"rerank_parallel_requests":2,"rerank_depth_policy":"joint_15_20","rerank_band_end":0}`, server.URL)))
	if err != nil {
		b.Fatal(err)
	}
	req := poolRequest(server.URL, "", strings.Repeat("T", 50), []string{"text"}, 10)
	bundles, _ := fuseAndScore(req, cfg, req.Served[0].Candidates, nil, nil)
	opts := newSurrogateOpts(cfg, req.Query.Text)
	ret := retriever{client: server.Client()}
	var docs int
	for b.Loop() {
		res, err := ret.scoreProgressive(context.Background(), req, cfg, opts, bundles, len(bundles), cfg.RerankMaxDocChars)
		if err != nil || len(res.scores) != 15 || res.docsSent != 15 {
			b.Fatalf("expected 15 scores and documents sent, got scores=%d sent=%d err=%v", len(res.scores), res.docsSent, err)
		}
		docs += res.docsSent
	}
	b.ReportMetric(float64(requests.Load())/float64(b.N), "requests/op")
	b.ReportMetric(float64(docs)/float64(b.N), "docs/op")
}

func BenchmarkFuseAndScoreDeep(b *testing.B) {
	req, cfg, dense, lexical := deepFusionFixture(b)
	for b.Loop() {
		fuseAndScore(req, cfg, dense, lexical, nil)
	}
}

func deepFusionFixture(tb testing.TB) (*quivrplugin.SearchRequest, configuration, []quivrplugin.Candidate, []quivrplugin.Candidate) {
	tb.Helper()
	cfg, err := readConfig(json.RawMessage(`{"title_lead_weight":0.1,"passage_support_weight":0.1}`))
	if err != nil {
		tb.Fatal(err)
	}
	req := &quivrplugin.SearchRequest{Profile: "deep", Limit: 20}
	req.Query.Text = "réouverture du port: grues et pénurie"
	req.Query.Mode = "hybrid"
	dense := make([]quivrplugin.Candidate, 320)
	for i := range dense {
		title, lead := "Réouverture du port", "Le conseil révise ses prévisions après la réouverture."
		switch i % 4 {
		case 0:
			title, lead = "Pénurie d'eau", "Les réserves d'eau ont baissé après un été sec."
		case 1:
			lead = "De nouvelles grues arrivent au port."
		case 2:
			title, lead = "", "Le chantier naval attend des pièces."
		}
		dense[i] = quivrplugin.Candidate{
			RecordID:       fmt.Sprintf("rec_%03d", i/2),
			SegmentID:      fmt.Sprintf("seg_%03d", i),
			PartKey:        "body",
			Title:          title,
			LeadPassage:    lead,
			Text:           "Les équipes locales ont publié leur rapport.",
			PassageOrdinal: intPtr(i % 2),
			TotalPassages:  2,
			Score:          0.9 - float64(i/2)/1000,
		}
	}
	lexical := make([]quivrplugin.Candidate, 80)
	for i := range lexical {
		lexical[i] = dense[i*4+2]
		lexical[i].Score = 80 - float64(i)
	}
	return req, cfg, dense, lexical
}
