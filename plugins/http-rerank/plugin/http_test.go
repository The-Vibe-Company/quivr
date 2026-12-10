package plugin

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type trackingBody struct {
	reader  *bytes.Reader
	drained bool
}

func (b *trackingBody) Read(p []byte) (int, error) {
	n, err := b.reader.Read(p)
	if err == io.EOF {
		b.drained = true
	}
	return n, err
}

func (b *trackingBody) Close() error { return nil }

func TestNonSuccessResponseBodyIsDrainedForReuse(t *testing.T) {
	body := &trackingBody{reader: bytes.NewReader([]byte(strings.Repeat("error ", 20)))}
	r := retriever{client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusBadGateway,
			Status:     "502 Bad Gateway",
			Header:     make(http.Header),
			Body:       body,
			Request:    req,
		}, nil
	})}, stats: &diagnostics{}}
	cfg := configuration{Endpoint: "https://rerank.example/rerank", Protocol: "tei", TimeoutMS: 1000}
	_, phase, err := r.rerank(context.Background(), cfg, "query", []string{"doc"})
	if err == nil || err.Error() != "reranker returned HTTP 502" || phase != timeoutPhaseNone {
		t.Fatalf("rerank = %q, %v; want the unchanged HTTP failure", phase, err)
	}
	if !body.drained {
		t.Fatal("non-success response body was not drained, so the connection cannot be reused")
	}
}
