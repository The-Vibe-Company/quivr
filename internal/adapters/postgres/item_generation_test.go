package postgres_test

import (
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/app"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

// Upgrading may change the default for NEW Corpora; an existing Corpus must
// stay pinned to its old immutable projection recipe until its own rebuild.
// Each projection capability a generation records rotates the default the
// same way when a pre-upgrade default lacks it.
func TestProjectionCapabilityUpgradePreservesCorpusRoute(t *testing.T) {
	parallelAdapterTest(t)
	for _, c := range []struct {
		column    string
		projected func(content.Generation) bool
	}{
		{"item_keywords_projected", func(g content.Generation) bool { return g.ItemKeywordsProjected }},
		{"modality_projected", func(g content.Generation) bool { return g.ModalityProjected }},
		{"persons_projected", func(g content.Generation) bool { return g.PersonsProjected }},
	} {
		t.Run(c.column, func(t *testing.T) {
			parallelAdapterTest(t)
			ctx := t.Context()
			pool := postgres.MigratedAdapterPool(t, ctx)
			if err := app.BootstrapDatabase(ctx, pool, nil); err != nil {
				t.Fatal(err)
			}
			scope := corpus.Scope{Organization: "item-generation", Actions: []string{"corpora:write"}, Corpora: []string{"*"}}
			corpora := corpus.Service{Store: postgres.Store{Pool: pool}}
			old, _, err := corpora.Create(ctx, scope, corpus.CreateInput{Key: "old", Name: "Existing"})
			if err != nil {
				t.Fatal(err)
			}
			store := postgres.ProjectionStore{Pool: pool}
			if g, err := store.Generation(ctx, scope.Organization, old.ID); err != nil || !c.projected(g) {
				t.Fatalf("bootstrapped default lacks %s: %+v %v", c.column, g, err)
			}
			// Model a default recorded before the capability: the column default.
			if _, err := pool.Exec(ctx, `UPDATE projection_generations SET `+c.column+`=DEFAULT WHERE active`); err != nil {
				t.Fatal(err)
			}
			prior, err := store.Generation(ctx, scope.Organization, old.ID)
			if err != nil || c.projected(prior) {
				t.Fatalf("legacy default reads %s: %+v %v", c.column, prior, err)
			}
			if err := app.BootstrapDatabase(ctx, pool, nil); err != nil {
				t.Fatal(err)
			}
			retained, err := store.Generation(ctx, scope.Organization, old.ID)
			if err != nil || retained.ID != prior.ID || c.projected(retained) {
				t.Fatalf("existing Corpus moved: %+v %v", retained, err)
			}
			fresh, _, err := corpora.Create(ctx, scope, corpus.CreateInput{Key: "fresh", Name: "New"})
			if err != nil {
				t.Fatal(err)
			}
			next, err := store.Generation(ctx, scope.Organization, fresh.ID)
			if err != nil || !c.projected(next) || next.ID == prior.ID {
				t.Fatalf("new default: %+v %v", next, err)
			}
		})
	}
}
