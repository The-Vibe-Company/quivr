package postgres

import (
	"os"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

// Two members of one group can share a plan registration while only one
// generation carries a served space for that owner.
func TestServingRecipeReuseChecksEachGeneration(t *testing.T) {
	t.Parallel()
	manifest, err := os.ReadFile("../../../tests/plugin-contract/ingestion-valid/quivr-plugin.yaml")
	if err != nil {
		t.Fatal(err)
	}
	const owner = "certified.ingestion-valid"
	const space = owner + ".small@1"
	const pinned = "plugin:" + owner + "@0.1.0#pinned"
	row := servingRecipeRow{
		servingRegistration: servingRegistration{
			registrationID: "registration", pluginID: owner, regVersion: "0.1.0", endpoint: "http://127.0.0.1:9900",
			manifest: manifest, settings: []byte(`{"spaces":{"certified.ingestion-valid.small":"served","certified.ingestion-valid.large":"evaluation"}}`),
		},
		recipe: pinned,
	}
	recipes := make(map[string]servingRecipe)
	for _, tc := range []struct {
		role string
		want string
	}{
		{content.SpaceServed, pinned},
		{content.SpaceEvaluation, ""},
		{"", ""},
		{content.SpaceServed, pinned},
	} {
		g := content.Generation{SpaceID: space}
		if tc.role != "" {
			g.Spaces = []content.GenerationSpace{{ID: space, OwnerPluginID: owner, Role: tc.role}}
		}
		got, err := row.recipeFor(&g, recipes)
		if err != nil || got != tc.want {
			t.Fatalf("role %q: recipe %q, err %v, want %q", tc.role, got, err, tc.want)
		}
	}
}
