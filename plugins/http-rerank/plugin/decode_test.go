package plugin

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func buildTEIResponse(indices []int, scores []float64) string {
	var b strings.Builder
	b.WriteByte('[')
	for i := range indices {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"index":%d,"score":%g}`, indices[i], scores[i])
	}
	b.WriteByte(']')
	return b.String()
}

func TestDecodeScores(t *testing.T) {
	const largeCount = 65
	largeIndices := make([]int, largeCount)
	largeEntryScores := make([]float64, largeCount)
	wantLargeScores := make([]float64, largeCount)
	for i := 0; i < largeCount; i++ {
		idx := largeCount - 1 - i
		score := float64(idx) * 0.25
		largeIndices[i] = idx
		largeEntryScores[i] = score
		wantLargeScores[idx] = score
	}
	dupLargeIndices := make([]int, largeCount)
	copy(dupLargeIndices, largeIndices)
	dupLargeIndices[largeCount-1] = largeCount - 1

	const wantInvalidErr = "reranker response must contain one valid score per document"

	cases := []struct {
		name       string
		raw        string
		protocol   string
		count      int
		wantScores []float64
		wantErr    bool
	}{
		{name: "tei ordered", raw: `[{"index":0,"score":0.1},{"index":1,"score":0.2}]`, protocol: "tei", count: 2, wantScores: []float64{0.1, 0.2}},
		{name: "tei reordered", raw: `[{"index":1,"score":0.2},{"index":0,"score":0.1}]`, protocol: "tei", count: 2, wantScores: []float64{0.1, 0.2}},
		{name: "tei whitespace", raw: "\n[ {\"score\" : 0.25 , \"index\" : 0 } ]\t", protocol: "tei", count: 1, wantScores: []float64{0.25}},
		{name: "tei zero scores", raw: `[{"index":0,"score":0},{"index":1,"score":-0}]`, protocol: "tei", count: 2, wantScores: []float64{0, 0}},
		{name: "tei unknown fields", raw: `[{"index":0,"score":0.5,"document":"x","extra":[1,2]}]`, protocol: "tei", count: 1, wantScores: []float64{0.5}},
		{name: "tei escaped key", raw: `[{"\u0069ndex":0,"score":0.5}]`, protocol: "tei", count: 1, wantScores: []float64{0.5}},
		{name: "tei duplicate key last wins", raw: `[{"index":1,"index":0,"score":0.5}]`, protocol: "tei", count: 1, wantScores: []float64{0.5}},
		{name: "tei more than 64 docs", raw: buildTEIResponse(largeIndices, largeEntryScores), protocol: "tei", count: largeCount, wantScores: wantLargeScores},
		{name: "tei more than 64 docs duplicate index", raw: buildTEIResponse(dupLargeIndices, largeEntryScores), protocol: "tei", count: largeCount, wantErr: true},
		{name: "tei null then value", raw: `[{"index":null,"score":0.5},{"index":1,"score":0.6}]`, protocol: "tei", count: 2, wantErr: true},
		{name: "tei missing index", raw: `[{"score":0.5}]`, protocol: "tei", count: 1, wantErr: true},
		{name: "tei missing score", raw: `[{"index":0}]`, protocol: "tei", count: 1, wantErr: true},
		{name: "tei null index", raw: `[{"index":null,"score":0.5}]`, protocol: "tei", count: 1, wantErr: true},
		{name: "tei null score", raw: `[{"index":0,"score":null}]`, protocol: "tei", count: 1, wantErr: true},
		{name: "tei wrong index type", raw: `[{"index":"0","score":0.5}]`, protocol: "tei", count: 1, wantErr: true},
		{name: "tei fractional index", raw: `[{"index":1.0,"score":0.5}]`, protocol: "tei", count: 1, wantErr: true},
		{name: "tei negative index", raw: `[{"index":-1,"score":0.5}]`, protocol: "tei", count: 1, wantErr: true},
		{name: "tei out of range index", raw: `[{"index":2,"score":0.5}]`, protocol: "tei", count: 2, wantErr: true},
		{name: "tei duplicate index", raw: `[{"index":0,"score":0.1},{"index":0,"score":0.2}]`, protocol: "tei", count: 2, wantErr: true},
		{name: "tei wrong score type", raw: `[{"index":0,"score":"0.5"}]`, protocol: "tei", count: 1, wantErr: true},
		{name: "tei score overflow", raw: `[{"index":0,"score":1e400}]`, protocol: "tei", count: 1, wantErr: true},
		{name: "tei too few", raw: `[{"index":0,"score":0.5}]`, protocol: "tei", count: 2, wantErr: true},
		{name: "tei too many", raw: `[{"index":0,"score":0.1},{"index":1,"score":0.2}]`, protocol: "tei", count: 1, wantErr: true},
		{name: "tei null element", raw: `[null]`, protocol: "tei", count: 1, wantErr: true},
		{name: "tei object", raw: `{"results":[{"index":0,"score":0.5}]}`, protocol: "tei", count: 1, wantErr: true},
		{name: "tei invalid", raw: `[{"index":0,"score":0.5},]`, protocol: "tei", count: 1, wantErr: true},
		{name: "cohere ordered", raw: `{"results":[{"index":0,"relevance_score":0.1},{"index":1,"relevance_score":0.2}]}`, protocol: "cohere", count: 2, wantScores: []float64{0.1, 0.2}},
		{name: "cohere reordered", raw: `{"results":[{"index":1,"relevance_score":0.2},{"index":0,"relevance_score":0.1}]}`, protocol: "cohere", count: 2, wantScores: []float64{0.1, 0.2}},
		{name: "cohere ignores score", raw: `{"results":[{"index":0,"score":9,"relevance_score":0.1}]}`, protocol: "cohere", count: 1, wantScores: []float64{0.1}},
		{name: "cohere missing relevance", raw: `{"results":[{"index":0,"score":9}]}`, protocol: "cohere", count: 1, wantErr: true},
		{name: "cohere null relevance", raw: `{"results":[{"index":0,"relevance_score":null}]}`, protocol: "cohere", count: 1, wantErr: true},
		{name: "cohere missing results", raw: `{}`, protocol: "cohere", count: 1, wantErr: true},
		{name: "cohere null results", raw: `{"results":null}`, protocol: "cohere", count: 1, wantErr: true},
		{name: "cohere unknown fields", raw: `{"model":"x","results":[{"index":0,"relevance_score":0.5,"text":"y"}]}`, protocol: "cohere", count: 1, wantScores: []float64{0.5}},
		{name: "cohere duplicate index", raw: `{"results":[{"index":0,"relevance_score":0.1},{"index":0,"relevance_score":0.2}]}`, protocol: "cohere", count: 2, wantErr: true},
		{name: "cohere array", raw: `[{"index":0,"relevance_score":0.5}]`, protocol: "cohere", count: 1, wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotScores, err := decodeScores([]byte(tc.raw), tc.protocol, tc.count)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("decodeScores succeeded with %v, want error %q", gotScores, wantInvalidErr)
				}
				if err.Error() != wantInvalidErr {
					t.Fatalf("error = %q, want %q", err.Error(), wantInvalidErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("decodeScores returned unexpected error: %v", err)
			}
			if !reflect.DeepEqual(gotScores, tc.wantScores) {
				t.Fatalf("scores = %v, want %v", gotScores, tc.wantScores)
			}
		})
	}
}
