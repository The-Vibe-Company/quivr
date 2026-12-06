package weaviate

import (
	"context"
	"net/http"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/The-Vibe-Company/quivr/internal/buildinfo"
)

// IntegrationHeader identifies Quivr to the index on every REST request and
// gRPC call, so Weaviate can tell which integration is calling.
const IntegrationHeader = "X-Weaviate-Client-Integration"

func integrationValue() string { return "quivr/" + buildinfo.Version }

// integrationTransport sets IntegrationHeader on every REST request. Like
// authTransport it sits below tracing and is kept when purge copies the client.
type integrationTransport struct {
	base http.RoundTripper
}

func (t integrationTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set(IntegrationHeader, integrationValue())
	return t.base.RoundTrip(clone)
}

func (t integrationTransport) Unwrap() http.RoundTripper { return t.base }

func (t integrationTransport) CloseIdleConnections() {
	if closer, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

// integrationUnary and integrationStream add IntegrationHeader to the
// metadata of every gRPC call. They run when the call starts, after
// rpcContext has set the outgoing metadata, so appending keeps the
// authorization it carries.
func integrationUnary(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	return invoker(withIntegration(ctx), method, req, reply, cc, opts...)
}

func integrationStream(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	return streamer(withIntegration(ctx), desc, cc, method, opts...)
}

func withIntegration(ctx context.Context) context.Context {
	return metadata.AppendToOutgoingContext(ctx, IntegrationHeader, integrationValue())
}
