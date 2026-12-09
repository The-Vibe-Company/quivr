package weaviate

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"
	"google.golang.org/grpc"
)

func BenchmarkBatchObjectPacking(b *testing.B) {
	g := batchGeneration(true)
	g.Collection = InitialCollection
	f := newFakeWeaviate()
	s := f.store()
	docs := batchDocuments(b, g, 2, 2, 768, 1)
	var objects []projectionObject
	for _, doc := range docs {
		plan, err := s.planDocument(g, batchOrg, "corpus", doc)
		if err != nil {
			b.Fatal(err)
		}
		objects = append(objects, plan.objects...)
	}
	i := 0
	for b.Loop() {
		if _, err := batchObject(objects[i]); err != nil {
			b.Fatal(err)
		}
		i = (i + 1) % len(objects)
	}
}

type replayBenchmarkTransport struct {
	*fakeWeaviate
	rtt time.Duration
}

func (f replayBenchmarkTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/objects/") {
		time.Sleep(f.rtt)
	}
	return f.fakeWeaviate.RoundTrip(r)
}

func (f replayBenchmarkTransport) Search(ctx context.Context, req *pb.SearchRequest, opts ...grpc.CallOption) (*pb.SearchReply, error) {
	time.Sleep(f.rtt)
	reply, err := f.fakeWeaviate.Search(ctx, req, opts...)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, result := range reply.GetResults() {
		object := f.objects[fakeKey(req.GetTenant(), result.GetMetadata().GetId())]
		for _, v := range object.message.GetVectors() {
			for _, name := range req.GetMetadata().GetVectors() {
				if name == v.GetName() {
					result.Metadata.Vectors = append(result.Metadata.Vectors, v)
				}
			}
		}
	}
	return reply, nil
}

// BenchmarkDocumentReplay models a 1 ms round trip on both read transports.
func BenchmarkDocumentReplay(b *testing.B) {
	ctx := b.Context()
	g := batchGeneration(true)
	g.Collection = InitialCollection
	docs := batchDocuments(b, g, 50, 2, 768, 1)
	f := newFakeWeaviate()
	s := f.store()
	if err := s.PublishDocuments(ctx, g, batchOrg, "corpus", docs); err != nil {
		b.Fatal(err)
	}
	transport := replayBenchmarkTransport{fakeWeaviate: f, rtt: time.Millisecond}
	s.grpc = transport
	s.Client.Transport = transport
	f.reset()
	var durations []time.Duration
	for b.Loop() {
		start := time.Now()
		if err := s.PublishDocuments(ctx, g, batchOrg, "corpus", docs); err != nil {
			b.Fatal(err)
		}
		durations = append(durations, time.Since(start))
	}
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	b.ReportMetric(float64(durations[(len(durations)-1)*50/100].Nanoseconds()), "p50-ns/op")
	b.ReportMetric(float64(durations[(len(durations)-1)*95/100].Nanoseconds()), "p95-ns/op")
	b.ReportMetric(float64(f.grpcCalls())/float64(b.N), "grpc-calls/op")
	b.ReportMetric(float64(f.restCalls())/float64(b.N), "rest-calls/op")
}
