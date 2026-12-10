package httpapi

import "time"

// WithMCPDeadline shortens the deadline of one /mcp request, so a test of the
// timeout does not wait for the production one.
func WithMCPDeadline(d time.Duration) Option { return func(a *API) { a.mcpDeadline = d } }
