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
	reader    *bytes.Reader
	bytesRead int
	drained   bool
}

func (b *trackingBody) Read(p []byte) (int, error) {
	n, err := b.reader.Read(p)
	b.bytesRead += n
	if err == io.EOF {
		b.drained = true
	}
	return n, err
}

func (b *trackingBody) Close() error { return nil }

func TestNonSuccessResponseBodyIsDrainedForReuse(t *testing.T) {
	cases := []struct {
		name          string
		payload       []byte
		wantBytesRead int
		wantDrained   bool
	}{
		{
			name:          "small error body is drained to EOF",
			payload:       []byte(strings.Repeat("error ", 20)),
			wantBytesRead: len("error ") * 20,
			wantDrained:   true,
		},
		{
			name:          "oversized error body stops at drain cap",
			payload:       bytes.Repeat([]byte("x"), 16<<10),
			wantBytesRead: maxErrorDrainBytes,
			wantDrained:   false,
		},
	}

	cfg := configuration{Endpoint: "https://rerank.example/rerank", Protocol: "tei", TimeoutMS: 1000}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := &trackingBody{reader: bytes.NewReader(tc.payload)}
			r := retriever{client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusBadGateway,
					Status:     "502 Bad Gateway",
					Header:     make(http.Header),
					Body:       body,
					Request:    req,
				}, nil
			})}, stats: &diagnostics{}}

			_, phase, err := r.rerank(context.Background(), cfg, "query", []string{"doc"})
			if err == nil || err.Error() != "reranker returned HTTP 502" || phase != timeoutPhaseNone {
				t.Fatalf("rerank = %q, %v; want the unchanged HTTP failure", phase, err)
			}
			if body.bytesRead != tc.wantBytesRead {
				t.Fatalf("bytesRead = %d, want %d", body.bytesRead, tc.wantBytesRead)
			}
			if body.drained != tc.wantDrained {
				t.Fatalf("drained = %v, want %v", body.drained, tc.wantDrained)
			}
		})
	}
}
