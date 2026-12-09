package weaviate

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/The-Vibe-Company/quivr/internal/buildinfo"
	"github.com/The-Vibe-Company/quivr/internal/outbound"
)

// headerRecorder records the integration and authorization values each
// request carried, per transport.
type headerRecorder struct {
	mu   sync.Mutex
	seen map[string][][2]string
}

func (r *headerRecorder) record(transport, integration, authorization string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seen == nil {
		r.seen = map[string][][2]string{}
	}
	r.seen[transport] = append(r.seen[transport], [2]string{integration, authorization})
}

func (r *headerRecorder) recordMD(transport string, ctx context.Context) {
	md, _ := metadata.FromIncomingContext(ctx)
	first := func(key string) string {
		if values := md.Get(key); len(values) == 1 {
			return values[0]
		}
		return ""
	}
	r.record(transport, first(IntegrationHeader), first("authorization"))
}

type batchStreamServer struct{ pb.UnimplementedWeaviateServer }

func (batchStreamServer) BatchStream(stream grpc.BidiStreamingServer[pb.BatchStreamRequest, pb.BatchStreamReply]) error {
	return nil
}

// Weaviate counts integrations by X-Weaviate-Client-Integration, so every
// REST request and gRPC call carries it next to the API key.
func TestRequestsIdentifyQuivr(t *testing.T) {
	var seen headerRecorder
	rest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.record("rest", r.Header.Get(IntegrationHeader), r.Header.Get("Authorization"))
	}))
	t.Cleanup(rest.Close)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer(
		grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			seen.recordMD("unary", ctx)
			return &pb.SearchReply{}, nil
		}),
		grpc.StreamInterceptor(func(srv any, stream grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
			seen.recordMD("stream", stream.Context())
			return nil
		}),
	)
	pb.RegisterWeaviateServer(server, batchStreamServer{})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	store, closeStore, err := NewWithTransport(rest.URL, listener.Addr().String(), outbound.TLS{}, "index-secret")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeStore)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := store.Ready(ctx); err != nil {
		t.Fatalf("REST: %v", err)
	}
	rpcCtx, rpcCancel := store.rpcContext(ctx, "query", true)
	defer rpcCancel()
	if _, err := store.grpc.Search(rpcCtx, &pb.SearchRequest{Collection: "Example"}); err != nil {
		t.Fatalf("unary gRPC: %v", err)
	}
	stream, err := store.grpc.BatchStream(rpcCtx)
	if err != nil {
		t.Fatalf("stream gRPC: %v", err)
	}
	_ = stream.CloseSend()
	_, _ = stream.Recv() // wait for the server to end the stream

	want := [2]string{"quivr/" + buildinfo.Version, "Bearer index-secret"}
	seen.mu.Lock()
	defer seen.mu.Unlock()
	for _, transport := range []string{"rest", "unary", "stream"} {
		if len(seen.seen[transport]) == 0 {
			t.Fatalf("no %s request reached the index", transport)
		}
		for _, got := range seen.seen[transport] {
			if got != want {
				t.Fatalf("%s request carried integration %q, authorization %q; want %q, %q", transport, got[0], got[1], want[0], want[1])
			}
		}
	}
}
