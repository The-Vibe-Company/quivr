package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/app"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

// Owns the rolling-upgrade truth of metadata.persons: whether a generation's
// stored catalog rows vouch for every Version, for the routed generation and a
// rebuild target alike. A generation that records the capability can still
// receive Versions from a previous binary, which projects the same canonical
// metadata without persons (and without the marker). The previous writer's
// values are what its field list produces, here ProjectionMetadata without the
// persons key; a Version with persons is a real Version with the extension.
func TestPersonsCoverageFollowsTheWriterOfEachVersion(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := postgres.MigratedAdapterPool(t, ctx)
	if err := app.BootstrapDatabase(ctx, pool, nil); err != nil {
		t.Fatal(err)
	}
	// The probe reads the optional partial index of unmarked rows once it is built.
	if err := postgres.EnsureIndexes(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var indexed bool
	if err := pool.QueryRow(ctx, `SELECT COALESCE(bool_and(indisvalid),false) FROM pg_index WHERE indexrelid=to_regclass('projection_metadata_persons_pending')`).Scan(&indexed); err != nil || !indexed {
		t.Fatalf("persons pending index valid = %v %v", indexed, err)
	}
	stores := contentStores(pool)
	svc := content.Service{Submissions: stores, Receipts: stores, Materialization: stores, Catalog: stores}
	scope := corpus.Scope{Organization: "adapter-persons-coverage", Actions: []string{"corpora:write", "content:write", "content:read", "search:query"}, Corpora: []string{"*"}}
	c, _, err := (corpus.Service{Store: postgres.Store{Pool: pool}}).Create(ctx, scope, corpus.CreateInput{Key: "persons", Name: "Persons"})
	if err != nil {
		t.Fatal(err)
	}
	projection := postgres.ProjectionStore{Pool: pool}
	g, err := projection.Generation(ctx, scope.Organization, c.ID)
	if err != nil || !g.PersonsProjected {
		t.Fatalf("routed generation %+v %v, want one recording the capability", g, err)
	}
	version := func(key string) (content.Version, string) {
		t.Helper()
		receipt, err := svc.Accept(ctx, scope, content.Command{Key: key, Source: content.Source{CorpusID: c.ID, Namespace: "source", RecordKey: key}, Content: content.Text{Kind: "text", Text: key}})
		if err != nil {
			t.Fatal(err)
		}
		work, _, err := stores.Work(ctx, scope.Organization, receipt.ID)
		if err != nil {
			t.Fatal(err)
		}
		v := content.Version{ID: work.VersionID, Extensions: content.Extensions{"quivr.metadata": {SchemaVersion: "1", Data: map[string]any{
			"language": "fr", "persons": []any{"Ada Lovelace"}}}}}
		return v, work.VersionID
	}
	capable := func(v content.Version) map[string]any { return content.CatalogMetadata(v, g.Fields) }
	previous := func(v content.Version) map[string]any {
		values := content.ProjectionMetadata(v, g.Fields)
		delete(values, "metadata.persons")
		return values
	}
	save := func(generation, id string, values map[string]any) {
		t.Helper()
		if err := (postgres.RecordStore{Pool: pool}).SaveProjectionMetadataBatch(ctx, scope.Organization, generation, []retrieval.VersionMetadata{{VersionID: id, Values: values}}); err != nil {
			t.Fatal(err)
		}
	}
	complete := func(generation string, want bool, why string) {
		t.Helper()
		if got, err := projection.PersonsComplete(ctx, scope.Organization, generation); err != nil || got != want {
			t.Fatalf("%s: PersonsComplete(%s) = %v %v, want %v", why, generation, got, err, want)
		}
	}
	service := retrieval.Service{Routing: projection}
	answers := func(generation content.Generation, fields []string, want bool, why string) {
		t.Helper()
		if got, err := service.ProjectsFilter(ctx, scope.Organization, generation, fields); err != nil || got != want {
			t.Fatalf("%s: ProjectsFilter(%v) = %v %v, want %v", why, fields, got, err, want)
		}
	}
	persons := []string{"metadata.persons"}

	complete(g.ID, true, "no row to miss")
	first, firstID := version("first")
	save(g.ID, firstID, capable(first))
	complete(g.ID, true, "capable writer")
	answers(g, persons, true, "capable generation")

	// A previous binary publishes a Version with persons: it stores no persons
	// and no marker, so the generation stops vouching for the field, but every
	// other field and the generation's other reads stay available.
	second, secondID := version("second")
	save(g.ID, secondID, previous(second))
	complete(g.ID, false, "previous writer on the routed generation")
	answers(g, persons, false, "mixed writers")
	answers(g, []string{"metadata.language"}, true, "another field on mixed writers")

	// Publishing the Version again with a capable writer restores it; a
	// previous writer overwriting a capable row removes it again.
	save(g.ID, secondID, capable(second))
	complete(g.ID, true, "capable republish")
	save(g.ID, firstID, previous(first))
	complete(g.ID, false, "previous republish of a capable row")

	// A generation recorded before the capability never answers, whatever its rows hold.
	old := g
	old.PersonsProjected = false
	answers(old, persons, false, "generation recorded before the capability")
	answers(old, []string{"metadata.language"}, true, "older generation, other field")

	// The rebuild path: the target created for a rebuild records the
	// capability, and a previous worker covering it leaves the target unvouched
	// while the routed generation keeps its own answer.
	op, err := (postgres.OperationStore{Pool: pool}).AcceptRebuild(ctx, scope.Organization, c.ID, "persons-rebuild", []byte(`{"idempotency_key":"persons-rebuild"}`))
	if err != nil {
		t.Fatal(err)
	}
	target := op.TargetGenerationID
	complete(target, true, "rebuild target before publication")
	save(target, firstID, capable(first))
	save(target, secondID, previous(second))
	complete(target, false, "previous worker publishing into the rebuild target")
	save(target, secondID, capable(second))
	complete(target, true, "capable worker republishing the rebuild target")
	complete(g.ID, false, "routed generation unaffected by the rebuild target")
}
