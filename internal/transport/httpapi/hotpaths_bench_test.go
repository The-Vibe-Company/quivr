package httpapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/transport/httpapi"
	"github.com/The-Vibe-Company/quivr/internal/uploads"
)

type hotPathStore struct {
	content.RecordCatalog
	records []content.Record
	buckets []content.FacetBucket
}

func (s hotPathStore) Records(_ context.Context, _, _ string, q content.RecordQuery) ([]content.Record, error) {
	return s.records[:min(q.Limit, len(s.records))], nil
}

func (s hotPathStore) CountFacets(_ context.Context, _ string, q content.FacetQuery) ([]content.Facet, error) {
	out := make([]content.Facet, len(q.Fields))
	for i, field := range q.Fields {
		out[i] = content.Facet{Field: field.Field, Buckets: s.buckets[:field.Limit]}
	}
	return out, nil
}

type hotPathSearch struct {
	imageSearch
	candidates []content.Candidate
}

func (s *hotPathSearch) Search(context.Context, []retrieval.Route, corpus.Scope, retrieval.Request) ([]content.Candidate, error) {
	return s.candidates, nil
}

func (s *hotPathSearch) Round(ctx context.Context, q plugins.SearchRequest) ([]byte, error) {
	if q.Round == 1 {
		return []byte(`{"requests":[{"primitive":"near_vector","space":"image@1","k":50,"query_text":"coastal survey"}]}`), nil
	}
	return s.imageSearch.Round(ctx, q)
}

type hotPathHydrator struct {
	imageSearchBaseline
	hits map[string]content.Hydrated
}

func (s *hotPathHydrator) Hydrate(_ context.Context, _ corpus.Scope, candidates []content.Candidate) (map[int]content.Located, error) {
	out := make(map[int]content.Located, len(candidates))
	for i, candidate := range candidates {
		out[i] = content.Located{Hydrated: s.hits[candidate.SegmentID], VerifiedText: true}
	}
	return out, nil
}

func hotPathPassage(random *rand.Rand, i int) string {
	words := strings.Fields("anchor atlas barrier basin beacon blue boundary bridge channel chart city coast common construction current delta dock east estuary field flood forecast gravel harbour inlet lake land level line marine meadow morning mud north observation ocean outer passage pebble pier plain point port rain reed ridge river road rock route sand season shore signal slope south spring station stone stream survey tide trail valley view water west wind woodland")
	var text strings.Builder
	fmt.Fprintf(&text, "Survey %03d — ", i)
	for word := range 180 {
		text.WriteString(words[random.IntN(len(words))])
		if word%16 == 15 {
			text.WriteString(". ")
		} else {
			text.WriteByte(' ')
		}
	}
	return text.String()
}

type hotPathRequest struct {
	name, method, path, body string
	items                    int
}

func hotPathFixture(b *testing.B, k int) (http.Handler, []hotPathRequest) {
	b.Helper()
	_, lookup := lookupHandler(b)
	store := hotPathStore{}
	search := &hotPathSearch{}
	hydrator := &hotPathHydrator{hits: make(map[string]content.Hydrated, k)}
	random := rand.New(rand.NewPCG(30824, 5))
	entries := make([]map[string]string, 0, k)
	for i := range k {
		record, version, segment := fmt.Sprintf("rec-%03d", i), fmt.Sprintf("ver-%03d", i), fmt.Sprintf("segment-%03d", i)
		passage := hotPathPassage(random, i)
		lookup.add(b, "corpus_a", record, version, passage)
		store.records = append(store.records, lookup.records[record])
		store.buckets = append(store.buckets, content.FacetBucket{Value: fmt.Sprintf("Survey group %03d", i), Count: int64(k - i)})
		entries = append(entries, map[string]string{"record_id": record, "version_id": version})
		if i >= 50 {
			continue
		}
		search.candidates = append(search.candidates, content.Candidate{SegmentID: segment, GenerationID: "generation", Score: 1 / float64(i+1)})
		hydrator.hits[segment] = content.Hydrated{
			RecordID: record, VersionID: version, SegmentationID: "segmentation", GenerationID: "generation",
			CorpusID: "corpus_a", Namespace: "feed", RecordKey: record, AcceptedAt: *lookup.versions[version].AcceptedAt,
			Title: fmt.Sprintf("Coastal survey %03d", i), CommonMetadata: json.RawMessage(`{"tags":["coast","survey"],"featured":true,"language":"en","ordinal":9223372036854775807}`),
			EmbeddingID: "embedding-" + segment, SpaceID: "image@1", TextSHA256: content.Hash([]byte(passage)),
			Availability: content.Availability{State: "retrieval_ready", Current: true, Searchable: true},
			Segment: content.Segment{ID: segment, PartKey: "body", Text: passage, End: len([]rune(passage)),
				SourceExcerpts: []content.SourceExcerpt{{SourceRange: content.SourceRange{PartKey: "body", End: len([]rune(passage))}, Text: passage}}},
		}
	}
	// Give facets a metadata-projected route and keep the search route separate.
	routes := &hotPathRouting{hotPathSearch: search}
	handler, err := httpapi.New(knownCorpora{}, content.Service{
		Catalog: store, Facets: store, RecordStore: lookup, Versions: lookup, Blobs: lookup,
	}, retrieval.Service{Ranker: search, Routing: routes, Projection: search, Registry: search, Spaces: search,
		Hydrator: content.Hydrator{Baseline: hydrator}}, uploads.Service{},
		map[string]corpus.Scope{observer: {Organization: "org_a", Actions: []string{"content:read", "search:query"}, Corpora: []string{"*"}}}, catalogCursorKey)
	if err != nil {
		b.Fatal(err)
	}
	lookupBody, err := json.Marshal(map[string]any{"items": entries})
	if err != nil {
		b.Fatal(err)
	}
	requests := []hotPathRequest{
		{"browse", "GET", fmt.Sprintf("/v0/records?corpus_id=corpus_a&limit=%d", k), "", k},
		{"lookup", "POST", "/v0/records/lookup", string(lookupBody), k},
		{"facets", "POST", "/v0/facets", fmt.Sprintf(`{"corpus_ids":["corpus_b"],"fields":[{"field":"metadata.language","limit":%d}]}`, k), 1},
	}
	if k == 50 {
		requests = append(requests,
			hotPathRequest{"search", "POST", "/v0/search", `{"query":"coastal survey","mode":"semantic","corpus_ids":["corpus_a"],"limit":50}`, k},
			hotPathRequest{"tiny", "POST", "/v0/facets", `{"corpus_ids":["corpus_b"],"fields":[{"field":"metadata.language","limit":1}]}`, 1})
	}
	return handler, requests
}

type hotPathRouting struct{ *hotPathSearch }

func (r *hotPathRouting) Generation(ctx context.Context, org, id string) (content.Generation, error) {
	if id == "corpus_b" {
		return content.Generation{ID: "facets", MetadataProjected: true}, nil
	}
	return r.hotPathSearch.Generation(ctx, org, id)
}

// BenchmarkHTTPHotPaths uses warm HTTP/1.1 connections and immutable in-memory
// dependencies. Latency includes the client reading the encoded response;
// response-body bytes exclude HTTP framing. The WAN estimate adds 30 ms RTT
// and payload transfer at 20 Mbit/s to the measured latency.
func BenchmarkHTTPHotPaths(b *testing.B) {
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	b.Cleanup(func() { slog.SetDefault(previous) })

	for _, k := range []int{50, 100} {
		handler, requests := hotPathFixture(b, k)
		server := httptest.NewServer(handler)
		b.Cleanup(server.Close)
		transport := &http.Transport{DisableCompression: true, MaxIdleConnsPerHost: 8}
		b.Cleanup(transport.CloseIdleConnections)
		client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
		for _, request := range requests {
			for _, acceptEncoding := range []string{"identity", "gzip"} {
				for _, clients := range []int{1, 8} {
					b.Run(fmt.Sprintf("%s/K%d/accept=%s/C%d", request.name, k, acceptEncoding, clients), func(b *testing.B) {
						benchHTTPHotPath(b, client, server.URL, request, acceptEncoding, clients)
					})
				}
			}
		}
	}
}

func benchHTTPHotPath(b *testing.B, client *http.Client, baseURL string, request hotPathRequest, acceptEncoding string, clients int) {
	call := func(enc string) (*http.Response, error) {
		req, err := http.NewRequest(request.method, baseURL+request.path, strings.NewReader(request.body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+observer)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept-Encoding", enc)
		return client.Do(req)
	}
	warm, err := call("identity")
	if err != nil {
		b.Fatal(err)
	}
	var body struct {
		Items []json.RawMessage
		Code  string
	}
	decodeErr := json.NewDecoder(warm.Body).Decode(&body)
	warm.Body.Close()
	if warm.StatusCode != 200 || decodeErr != nil || len(body.Items) != request.items {
		b.Fatalf("%s: status=%d items=%d want=%d code=%s decode=%v", request.path, warm.StatusCode, len(body.Items), request.items, body.Code, decodeErr)
	}

	// The request header describes the client's capabilities. Measure the
	// server-selected encoding independently so a gzip-capable client can
	// also benchmark a server that sends identity.
	negotiated, err := call(acceptEncoding)
	if err != nil {
		b.Fatal(err)
	}
	responseEncoding := negotiated.Header.Get("Content-Encoding")
	_, readErr := io.Copy(io.Discard, negotiated.Body)
	negotiated.Body.Close()
	if negotiated.StatusCode != http.StatusOK || readErr != nil {
		b.Fatalf("%s: status=%d read=%v", request.path, negotiated.StatusCode, readErr)
	}
	var gzipResponse float64
	if responseEncoding == "gzip" {
		gzipResponse = 1
	}

	latencies := make([]time.Duration, b.N)
	var bytes atomic.Int64
	var next atomic.Int64
	var wg sync.WaitGroup
	b.ReportAllocs()
	b.ResetTimer()
	for range clients {
		wg.Go(func() {
			for {
				i := next.Add(1) - 1
				if i >= int64(b.N) {
					return
				}
				start := time.Now()
				response, err := call(acceptEncoding)
				if err != nil {
					b.Error(err)
					return
				}
				n, err := io.Copy(io.Discard, response.Body)
				response.Body.Close()
				if err != nil || response.StatusCode != 200 {
					b.Errorf("%s: status=%d read=%v", request.path, response.StatusCode, err)
					return
				}
				latencies[i] = time.Since(start)
				bytes.Add(n)
			}
		})
	}
	wg.Wait()
	b.StopTimer()
	slices.Sort(latencies)
	p50, p95 := latencies[(b.N-1)/2], latencies[(b.N-1)*95/100]
	wire := float64(bytes.Load()) / float64(b.N)
	b.ReportMetric(float64(p50)/float64(time.Microsecond), "p50-us/op")
	b.ReportMetric(float64(p95)/float64(time.Microsecond), "p95-us/op")
	b.ReportMetric(wire, "wire-B/op")
	b.ReportMetric(gzipResponse, "gzip/warmup")
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "req/s")
	b.ReportMetric(30+wire/2500+float64(p50)/float64(time.Millisecond), "wan-p50-ms/op")
}
