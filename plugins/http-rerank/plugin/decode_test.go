package plugin

import (
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"testing"
)

type legacyResult struct {
	Index          *int     `json:"index"`
	Score          *float64 `json:"score"`
	RelevanceScore *float64 `json:"relevance_score"`
}

func legacyDecodeScores(raw []byte, protocol string, count int) ([]float64, error) {
	var results []legacyResult
	var err error
	if protocol == "tei" {
		err = json.Unmarshal(raw, &results)
	} else {
		var response struct {
			Results []legacyResult `json:"results"`
		}
		err = json.Unmarshal(raw, &response)
		results = response.Results
	}
	invalid := errors.New("reranker response must contain one valid score per document")
	if err != nil || len(results) != count {
		return nil, invalid
	}
	scores := make([]float64, count)
	seen := make([]bool, count)
	for _, entry := range results {
		score := entry.Score
		if protocol == "cohere" {
			score = entry.RelevanceScore
		}
		if entry.Index == nil || *entry.Index < 0 || *entry.Index >= count ||
			seen[*entry.Index] || score == nil || math.IsNaN(*score) || math.IsInf(*score, 0) {
			return nil, invalid
		}
		scores[*entry.Index] = *score
		seen[*entry.Index] = true
	}
	return scores, nil
}

func TestDecodeScoresMatchesLegacy(t *testing.T) {
	cases := []struct {
		name     string
		raw      string
		protocol string
		count    int
	}{
		{"tei ordered", `[{"index":0,"score":0.1},{"index":1,"score":0.2}]`, "tei", 2},
		{"tei reordered", `[{"index":1,"score":0.2},{"index":0,"score":0.1}]`, "tei", 2},
		{"tei whitespace", "\n[ {\"score\" : 0.25 , \"index\" : 0 } ]\t", "tei", 1},
		{"tei zero scores", `[{"index":0,"score":0},{"index":1,"score":-0}]`, "tei", 2},
		{"tei unknown fields", `[{"index":0,"score":0.5,"document":"x","extra":[1,2]}]`, "tei", 1},
		{"tei escaped key", `[{"\u0069ndex":0,"score":0.5}]`, "tei", 1},
		{"tei duplicate key", `[{"index":0,"index":1,"score":0.5}]`, "tei", 2},
		{"tei null then value", `[{"index":null,"score":0.5},{"index":1,"score":0.6}]`, "tei", 2},
		{"tei missing index", `[{"score":0.5}]`, "tei", 1},
		{"tei missing score", `[{"index":0}]`, "tei", 1},
		{"tei null index", `[{"index":null,"score":0.5}]`, "tei", 1},
		{"tei null score", `[{"index":0,"score":null}]`, "tei", 1},
		{"tei wrong index type", `[{"index":"0","score":0.5}]`, "tei", 1},
		{"tei fractional index", `[{"index":1.0,"score":0.5}]`, "tei", 1},
		{"tei negative index", `[{"index":-1,"score":0.5}]`, "tei", 1},
		{"tei out of range index", `[{"index":2,"score":0.5}]`, "tei", 2},
		{"tei duplicate index", `[{"index":0,"score":0.1},{"index":0,"score":0.2}]`, "tei", 2},
		{"tei wrong score type", `[{"index":0,"score":"0.5"}]`, "tei", 1},
		{"tei score overflow", `[{"index":0,"score":1e400}]`, "tei", 1},
		{"tei too few", `[{"index":0,"score":0.5}]`, "tei", 2},
		{"tei too many", `[{"index":0,"score":0.1},{"index":1,"score":0.2}]`, "tei", 1},
		{"tei null element", `[null]`, "tei", 1},
		{"tei object", `{"results":[{"index":0,"score":0.5}]}`, "tei", 1},
		{"tei invalid", `[{"index":0,"score":0.5},]`, "tei", 1},
		{"cohere ordered", `{"results":[{"index":0,"relevance_score":0.1},{"index":1,"relevance_score":0.2}]}`, "cohere", 2},
		{"cohere reordered", `{"results":[{"index":1,"relevance_score":0.2},{"index":0,"relevance_score":0.1}]}`, "cohere", 2},
		{"cohere ignores score", `{"results":[{"index":0,"score":9,"relevance_score":0.1}]}`, "cohere", 1},
		{"cohere missing relevance", `{"results":[{"index":0,"score":9}]}`, "cohere", 1},
		{"cohere null relevance", `{"results":[{"index":0,"relevance_score":null}]}`, "cohere", 1},
		{"cohere missing results", `{}`, "cohere", 1},
		{"cohere null results", `{"results":null}`, "cohere", 1},
		{"cohere unknown fields", `{"model":"x","results":[{"index":0,"relevance_score":0.5,"text":"y"}]}`, "cohere", 1},
		{"cohere duplicate index", `{"results":[{"index":0,"relevance_score":0.1},{"index":0,"relevance_score":0.2}]}`, "cohere", 2},
		{"cohere array", `[{"index":0,"relevance_score":0.5}]`, "cohere", 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wantScores, wantErr := legacyDecodeScores([]byte(tc.raw), tc.protocol, tc.count)
			gotScores, gotErr := decodeScores([]byte(tc.raw), tc.protocol, tc.count)
			if (wantErr == nil) != (gotErr == nil) {
				t.Fatalf("error parity: got %v, want %v", gotErr, wantErr)
			}
			if gotErr != nil {
				if gotErr.Error() != wantErr.Error() {
					t.Fatalf("error text: got %q, want %q", gotErr, wantErr)
				}
				return
			}
			if !reflect.DeepEqual(gotScores, wantScores) {
				t.Fatalf("scores: got %v, want %v", gotScores, wantScores)
			}
		})
	}
}
