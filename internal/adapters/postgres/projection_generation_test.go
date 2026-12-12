package postgres

import (
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

func TestStoredRoutingReplacesPinnedOverrides(t *testing.T) {
	pinned := &content.IngestionRouting{Default: "original", Routes: map[string]string{"text/plain": "old"}}
	for _, tc := range []struct {
		stored string
		want   string
	}{
		{"", "old"}, // No snapshot on a legacy generation.
		{`{"default":"current"}`, "current"},
		{`{"default":"current","routes":{"text/plain":"new"}}`, "new"},
		{"null", ""},
	} {
		routing, err := decodeIngestionRouting([]byte(tc.stored), pinned)
		if err != nil {
			t.Fatal(err)
		}
		var got string
		if routing != nil {
			got = routing.For("text/plain")
		}
		if got != tc.want {
			t.Fatalf("stored route %q selected %q, want %q", tc.stored, got, tc.want)
		}
	}
}
