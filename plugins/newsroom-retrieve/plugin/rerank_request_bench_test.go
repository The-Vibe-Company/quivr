package plugin

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

type rerankTestTransport func(*http.Request) (*http.Response, error)

func (f rerankTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	defer req.Body.Close()
	return f(req)
}

func BenchmarkRerankRequest(b *testing.B) {
	const query = "réouverture du port: grues et pénurie"
	doc := buildRerankDoc(longArticle(), 2000, false)
	docs := make([]string, 15)
	var response strings.Builder
	response.WriteByte('[')
	for i := range docs {
		docs[i] = doc
		if i != 0 {
			response.WriteByte(',')
		}
		fmt.Fprintf(&response, `{"index":%d,"score":0.75,"raw_score":1.1}`, i)
	}
	response.WriteByte(']')
	raw := response.String()
	ret := retriever{client: &http.Client{Transport: rerankTestTransport(func(req *http.Request) (*http.Response, error) {
		if _, err := io.Copy(io.Discard, req.Body); err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(raw))}, nil
	})}}
	cfg := configuration{RerankEndpoint: "http://reranker.test/rerank", RerankProtocol: "tei"}
	ctx := context.Background()
	for b.Loop() {
		if _, err := ret.callRerankerScores(ctx, cfg, query, docs); err != nil {
			b.Fatal(err)
		}
	}
}
