package httpapi

import (
	"encoding/json"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	transport "github.com/The-Vibe-Company/quivr/internal/transport/generated"
)

// WithMCPDeadline shortens the deadline of one /mcp request, so a test of the
// timeout does not wait for the production one.
func WithMCPDeadline(d time.Duration) Option { return func(a *API) { a.mcpDeadline = d } }

// SearchResponseJSON is the body POST /v0/search sends for the hits of a
// search, serialized by the handler's own encoder.
func SearchResponseJSON(hits []retrieval.Hit, profile, version string) ([]byte, error) {
	return json.Marshal(searchResponse{
		SearchResponse: transport.SearchResponse{ExcludedCorpora: exclusionsToTransport(nil), RetrievalProfile: transport.SearchProfile{Name: profile, Version: version}},
		Items:          searchHitsToTransport(hits),
	})
}
