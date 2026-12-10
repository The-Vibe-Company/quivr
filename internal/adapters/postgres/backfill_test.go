package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/backfill"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/operations"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/plugins/registry"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// backfillFixture is a Corpus routed to a generation of its own that serves
// a space of the run, with Versions segmented by a plugin and, when
// enriched, a vector in the served space for every segment.
type backfillFixture struct {
	pool                  *pgxpool.Pool
	store                 fixtureContentStores
	org, corpusID         string
	served, target        string
	generation            content.Generation
	registration, plan    string
	versions, unenriched  []string
	segments              map[string]content.Segmentation
	accepted              map[string]time.Time
	recordOf              map[string]string
	window                time.Time
	servedArtifactOfSegID map[string]string
}

func newBackfillFixture(t *testing.T, ctx context.Context, enriched, unenriched int) *backfillFixture {
	t.Helper()
	return newBackfillFixtureForPlugin(t, ctx, enriched, unenriched, "example.fill")
}

func backfillRegistration(t *testing.T, pluginID, served, target string, state string) registry.Registration {
	t.Helper()
	servedName := strings.TrimSuffix(served, "@1")
	targetName := strings.TrimSuffix(target, "@1")
	manifest := fmt.Sprintf(`id: %s
version: 0.1.0
compatibility:
  engine: ">=0.1.0 <0.3.0"
  plugin_api: ">=0.8.0 <0.9.0"
contributions:
  ingestion:
    spaces:
      %s:
        version: "1"
        model: fake/backfill
        dimensions: 4
        metric: cosine
        indexes: [text]
        query_modalities: [text]
      %s:
        version: "1"
        model: fake/backfill
        dimensions: 4
        metric: cosine
        indexes: [text]
        query_modalities: [text]
    timeout_ms: 5000
    query_timeout_ms: 1000
    limits:
      max_segments: 256
`, pluginID, servedName, targetName)
	pin, err := plugins.LoadPinManifest([]byte(manifest), "backfill fixture", plugins.PinConfig{
		Endpoint: "http://127.0.0.1:1",
		Spaces:   map[string]string{servedName: plugins.SpaceServed, targetName: plugins.SpaceEvaluation},
	})
	if err != nil {
		t.Fatal(err)
	}
	set, err := plugins.NewPinSet([]*plugins.Pin{pin})
	if err != nil {
		t.Fatal(err)
	}
	r := registry.FromPins(set).Registrations[0]
	r.State = state
	return r
}

func newBackfillFixtureForPlugin(t *testing.T, ctx context.Context, enriched, unenriched int, pluginID string) *backfillFixture {
	t.Helper()
	return newBackfillFixtureWithPool(t, ctx, adapterPool(t, ctx), enriched, unenriched, pluginID)
}

func newBackfillFixtureWithPool(t *testing.T, ctx context.Context, pool *pgxpool.Pool, enriched, unenriched int, pluginID string) *backfillFixture {
	t.Helper()
	run := time.Now().UnixNano()
	f := &backfillFixture{pool: pool, store: contentStores(pool), org: fmt.Sprintf("adapter-backfill-%d", run),
		served: fmt.Sprintf("%s.small%d@1", pluginID, run), target: fmt.Sprintf("%s.large%d@1", pluginID, run),
		segments: map[string]content.Segmentation{}, accepted: map[string]time.Time{}, recordOf: map[string]string{}, servedArtifactOfSegID: map[string]string{}}
	for i, space := range []string{f.served, f.target} {
		// Spaces of the run only: the deployment's registry is left as it is.
		role := "evaluation"
		if i == 0 {
			role = "served"
		}
		if _, err := pool.Exec(ctx, `INSERT INTO vector_spaces(id,manifest,role,metric,owner_plugin_id) VALUES($1,'{}',$3,'cosine',$2)`, space, pluginID, role); err != nil {
			t.Fatal(err)
		}
	}
	initial := backfillRegistration(t, pluginID, f.served, f.target, registry.StateActive)
	f.registration, f.plan = initial.ID, fmt.Sprintf("plan-%d", run)
	if _, _, err := (postgres.PluginStore{Pool: pool}).RegisterPlugin(ctx, initial, fmt.Sprintf("backfill-registration-%d", run)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO pipeline_plans(id) VALUES($1)`, f.plan); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO pipeline_plan_roles(plan_id,role,registration_id) VALUES($1,'ingestion',$2),($1,$3,$2)`, f.plan, f.registration, initial.Roles[0]); err != nil {
		t.Fatal(err)
	}
	// A backfill is pinned to the active plan, which names its registration:
	// the fixture's plan is active for the test, then the deployment's again.
	var active *string
	if err := pool.QueryRow(ctx, `SELECT (SELECT plan_id FROM active_pipeline_plan)`).Scan(&active); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO active_pipeline_plan(plan_id) VALUES($1) ON CONFLICT(singleton) DO UPDATE SET plan_id=EXCLUDED.plan_id`, f.plan); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		restore, args := `DELETE FROM active_pipeline_plan`, []any{}
		if active != nil {
			restore, args = `UPDATE active_pipeline_plan SET plan_id=$1`, []any{*active}
		}
		if _, err := pool.Exec(context.Background(), restore, args...); err != nil {
			t.Errorf("restore the active plan: %v", err)
		}
	})
	scope := corpus.Scope{Organization: f.org, Actions: []string{"corpora:write", "content:write", "content:read"}, Corpora: []string{"*"}}
	c, _, err := (corpus.Service{Store: postgres.Store{Pool: pool}}).Create(ctx, scope, corpus.CreateInput{Key: "fill", Name: "Fill"})
	if err != nil {
		t.Fatal(err)
	}
	f.corpusID = c.ID
	f.generation = content.Generation{ID: fmt.Sprintf("generation-fill-%d", run), Collection: fmt.Sprintf("Fill%d", run), ProfileVersion: "fill", SpaceID: f.served, SourceNamespaceProjected: true,
		Spaces: []content.GenerationSpace{{ID: f.served, Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: pluginID}}, SpacesProjected: true}
	if _, err = pool.Exec(ctx, `INSERT INTO projection_generations(id,collection,profile_version,active,space_id,source_namespace_projected,spaces,spaces_projected) VALUES($1,$2,'fill',false,$3,true,jsonb_build_array(jsonb_build_object('id',$3::text,'metric','cosine','role','served','owner_plugin_id',$4::text)),true)`, f.generation.ID, f.generation.Collection, f.served, pluginID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO corpus_projection_routes(organization,corpus_id,generation_id) VALUES($1,$2,$3)`, f.org, f.corpusID, f.generation.ID); err != nil {
		t.Fatal(err)
	}
	service := content.Service{Submissions: f.store, Receipts: f.store, RecordStore: f.store, Versions: f.store, Materialization: f.store, Baseline: f.store}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < enriched+unenriched; i++ {
		text := fmt.Sprintf("Article %d about the harbour.", i)
		r, err := service.Accept(ctx, scope, content.Command{Key: fmt.Sprintf("a%d", i), Source: content.Source{CorpusID: f.corpusID, Namespace: "fill", RecordKey: fmt.Sprintf("a%d", i)}, Content: content.Text{Kind: "text", Text: text}})
		if err != nil {
			t.Fatal(err)
		}
		work, _, err := f.store.Work(ctx, f.org, r.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err = f.store.Publish(ctx, work, publication(content.Blob{Key: "fixture/text", SHA256: fmt.Sprintf("fill-text-%d", i), Size: int64(len(text))}, content.Blob{Key: "fixture/manifest", SHA256: "fill-manifest", Size: 2})); err != nil {
			t.Fatal(err)
		}
		// One Version a day, so a window selects some of them.
		accepted := base.AddDate(0, 0, i)
		if _, err = pool.Exec(ctx, `UPDATE ingestion_receipts SET accepted_at=$3 WHERE organization=$1 AND record_id=$2`, f.org, work.RecordID, accepted); err != nil {
			t.Fatal(err)
		}
		v := content.Version{ID: work.VersionID, RecordID: work.RecordID, Manifest: content.Manifest{Parts: []content.Part{{Key: "body", Role: "body", Content: content.Text{Kind: "text", Text: text}}}}}
		seg, err := content.PluginSegmentation(f.org, v, "plugin:"+pluginID+"@0.1.0", json.RawMessage(`{}`), []content.SegmentInput{{PartKey: "body", Start: 0, End: 10}, {PartKey: "body", Start: 11, End: len([]rune(text))}})
		if err != nil {
			t.Fatal(err)
		}
		if err = f.store.SaveSegmentation(ctx, f.org, seg); err != nil {
			t.Fatal(err)
		}
		if err = f.store.Promote(ctx, f.org, seg, f.generation); err != nil {
			t.Fatal(err)
		}
		f.segments[v.ID], f.accepted[v.ID], f.recordOf[v.ID] = seg, accepted, v.RecordID
		if i >= enriched {
			f.unenriched = append(f.unenriched, v.ID)
			continue
		}
		f.versions = append(f.versions, v.ID)
		for _, p := range seg.Segments {
			f.servedArtifactOfSegID[p.ID] = f.cover(t, ctx, v.ID, p.ID, f.served)
		}
	}
	return f
}

// cover stores an artifact of a segment in a space and records its coverage
// in the fixture's generation, as enrichment does.
func (f *backfillFixture) cover(t *testing.T, ctx context.Context, versionID, segmentID, space string) string {
	t.Helper()
	e := content.Embedding{ID: "artifact-" + segmentID + "-" + space, DerivationID: "derivation-" + segmentID + "-" + space, Organization: f.org, CorpusID: f.corpusID, VersionID: versionID, SegmentID: segmentID, SpaceID: space, Producer: f.segments[versionID].Recipe}
	if err := saveFixtureEmbedding(ctx, f.store, &e, content.VectorSpace{ID: space, Manifest: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	if err := coverFixtureEmbedding(ctx, f.store, e, f.generation); err != nil {
		t.Fatal(err)
	}
	return e.ID
}

// fill fills a Version's target space the way a step does.
func (f *backfillFixture) fill(ctx context.Context, t *testing.T, opID string, g content.Generation, versionID string) error {
	t.Helper()
	var artifacts []content.Embedding
	for _, p := range f.segments[versionID].Segments {
		e := content.Embedding{ID: "artifact-" + p.ID + "-" + f.target, DerivationID: "derivation-" + p.ID + "-" + f.target, Organization: f.org, CorpusID: f.corpusID, VersionID: versionID, SegmentID: p.ID, SpaceID: f.target, Producer: "plugin:example.fill@0.2.0"}
		if err := saveFixtureEmbedding(ctx, f.store, &e, content.VectorSpace{ID: f.target, Manifest: []byte(`{}`)}); err != nil {
			t.Fatal(err)
		}
		artifacts = append(artifacts, e)
	}
	return f.store.CoverBackfill(ctx, f.org, opID, g, versionID, artifacts)
}

func (f *backfillFixture) spec(after *time.Time) operations.Backfill {
	return operations.Backfill{RegistrationID: f.registration, Spaces: []string{f.target}, AcceptedAfter: after, Estimate: operations.BackfillEstimate{Versions: 2}}
}

func (f *backfillFixture) events(t *testing.T, ctx context.Context) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM change_events WHERE organization=$1 AND event_type<>'operation.updated'`, f.org).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// addSecondaryOwner adds a second ingestion member to the fixture's active
// plan and publishes one Version for it in the same Corpus. The content path
// remains public API based; the two registry rows are fixture setup so the
// explicit registration can be accepted by the backfill store.
func addSecondaryOwner(t *testing.T, ctx context.Context, f *backfillFixture) (registration, space, version string) {
	t.Helper()
	run := time.Now().UnixNano()
	pluginID := "example.secondary_fill"
	secondaryServed := fmt.Sprintf("example.secondary_fill.small%d@1", run)
	space = fmt.Sprintf("example.secondary_fill.large%d@1", run)
	for _, item := range []struct {
		id, role string
	}{{secondaryServed, "served"}, {space, "evaluation"}} {
		if _, err := f.pool.Exec(ctx, `INSERT INTO vector_spaces(id,manifest,role,metric,owner_plugin_id) VALUES($1,'{}',$3,'cosine',$2)`, item.id, pluginID, item.role); err != nil {
			t.Fatal(err)
		}
	}
	secondary := backfillRegistration(t, pluginID, secondaryServed, space, registry.StateRegistered)
	pluginStore := postgres.PluginStore{Pool: f.pool}
	if stored, queued, err := pluginStore.RegisterPlugin(ctx, secondary, fmt.Sprintf("backfill-secondary-registration-%d", run)); err != nil || !queued || stored.State != registry.StateRegistered {
		t.Fatalf("register secondary owner: %+v queued %v (%v)", stored, queued, err)
	}
	if err := pluginStore.RecordCheck(ctx, secondary.ID, registry.CheckReport{Certified: true, Checks: []registry.CheckResult{}}); err != nil {
		t.Fatal(err)
	}
	plan, err := (registry.Service{Store: pluginStore, Reach: func(context.Context, registry.Registration) error { return nil }}).Activate(ctx, corpus.Scope{Actions: []string{registry.Action}, Corpora: []string{"*"}}, secondary.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.plan = plan.ID
	registration = secondary.ID
	f.generation.Spaces = append(f.generation.Spaces, content.GenerationSpace{ID: secondaryServed, Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: pluginID})
	if _, err = f.pool.Exec(ctx, `UPDATE projection_generations SET spaces=spaces||jsonb_build_array(jsonb_build_object('id',$2::text,'metric','cosine','role','served','owner_plugin_id',$3::text)) WHERE id=$1`, f.generation.ID, secondaryServed, pluginID); err != nil {
		t.Fatal(err)
	}

	scope := corpus.Scope{Organization: f.org, Actions: []string{"corpora:write", "content:write", "content:read"}, Corpora: []string{"*"}}
	text := fmt.Sprintf("A secondary segmentation for the same corpus, %d.", run)
	contentService := content.Service{Submissions: f.store, Receipts: f.store, RecordStore: f.store, Versions: f.store, Materialization: f.store, Baseline: f.store}
	receipt, err := contentService.Accept(ctx, scope, content.Command{Key: fmt.Sprintf("secondary-%d", run), Source: content.Source{CorpusID: f.corpusID, Namespace: "fill", RecordKey: fmt.Sprintf("secondary-%d", run)}, Content: content.Text{Kind: "text", Text: text}})
	if err != nil {
		t.Fatal(err)
	}
	work, _, err := f.store.Work(ctx, f.org, receipt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.store.Publish(ctx, work, publication(content.Blob{Key: "fixture/secondary-text", SHA256: fmt.Sprintf("secondary-text-%d", run), Size: int64(len(text))}, content.Blob{Key: "fixture/secondary-manifest", SHA256: fmt.Sprintf("secondary-manifest-%d", run), Size: 2})); err != nil {
		t.Fatal(err)
	}
	v := content.Version{ID: work.VersionID, RecordID: work.RecordID, Manifest: content.Manifest{Parts: []content.Part{{Key: "body", Role: "body", Content: content.Text{Kind: "text", Text: text}}}}}
	seg, err := content.PluginSegmentation(f.org, v, "plugin:"+pluginID+"@0.1.0", json.RawMessage(`{}`), []content.SegmentInput{{PartKey: "body", Start: 0, End: len([]rune(text))}})
	if err != nil {
		t.Fatal(err)
	}
	if err = f.store.SaveSegmentation(ctx, f.org, seg); err != nil {
		t.Fatal(err)
	}
	if err = f.store.Promote(ctx, f.org, seg, f.generation); err != nil {
		t.Fatal(err)
	}
	f.segments[v.ID] = seg
	f.accepted[v.ID] = time.Now().UTC()
	f.recordOf[v.ID] = v.RecordID
	for _, p := range seg.Segments {
		f.servedArtifactOfSegID[p.ID] = f.cover(t, ctx, v.ID, p.ID, secondaryServed)
	}
	version = v.ID
	return registration, space, version
}

// A backfill measures only the enriched Versions of its window, is accepted
// once per key and scope, adds its spaces to the Corpus's generation on its
// first step, fills Versions after its checkpoint without a content event,
// and stops committing as soon as it is paused or canceled.
func TestBackfillScopeCheckpointAndControl(t *testing.T) {
	parallelAdapterTest(t)
	// A fresh bulk acceptance can outpace PostgreSQL's statistics refresh.
	// The API gives an estimate five seconds; candidate lookup must also keep
	// progressing after committed coverage, without waiting for autovacuum.
	t.Run("fresh corpus progresses before statistics refresh", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()
		cfg := postgres.AdapterPoolConfig(t, ctx)
		// Only fixture seeding uses asynchronous commits. The backfill reads
		// and writes below use the configured pool after seeding.
		seedConfig := cfg.Copy()
		seedConfig.ConnConfig.RuntimeParams["synchronous_commit"] = "off"
		seed, err := pgxpool.NewWithConfig(ctx, seedConfig)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(seed.Close)
		f := newBackfillFixtureWithPool(t, ctx, seed, 92, 100, "example.fill")
		pool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		f.pool, f.store = pool, contentStores(pool)
		query, done := context.WithTimeout(ctx, 5*time.Second)
		size, err := f.store.BackfillSize(query, f.org, f.spec(nil), f.corpusID)
		done()
		if err != nil || size.Versions != 92 || size.Segments != 184 {
			t.Fatalf("fresh corpus estimate %+v %v, want 92 Versions and 184 segments within the API budget", size, err)
		}
		op, err := f.store.AcceptBackfill(ctx, f.org, f.corpusID, "fresh", []byte("fresh"), f.spec(nil))
		if err != nil {
			t.Fatal(err)
		}
		target, err := f.store.BeginBackfill(ctx, f.org, op.ID, f.plan)
		if err != nil {
			t.Fatal(err)
		}
		generation, err := f.store.CarryBackfillSpaces(ctx, f.org, op.ID)
		if err != nil {
			t.Fatal(err)
		}
		if generation.ID != target.Generation.ID {
			t.Fatalf("backfill changed generation from %s to %s", target.Generation.ID, generation.ID)
		}
		query, done = context.WithTimeout(ctx, 5*time.Second)
		batch, _, err := f.store.BackfillCandidates(query, f.org, op.ID, generation, 4)
		done()
		if err != nil || len(batch) != 4 {
			t.Fatalf("first batch %+v %v, want four candidates", batch, err)
		}
		for _, c := range batch {
			if err := f.fill(ctx, t, op.ID, generation, c.VersionID); err != nil {
				t.Fatal(err)
			}
		}
		query, done = context.WithTimeout(ctx, 5*time.Second)
		next, _, err := f.store.BackfillCandidates(query, f.org, op.ID, generation, 4)
		done()
		if err != nil || len(next) != 4 || next[0].VersionID <= batch[3].VersionID {
			t.Fatalf("after four committed Versions %+v %v, want four new candidates beyond %s", next, err, batch[3].VersionID)
		}
		read, err := f.store.Operation(ctx, f.org, op.ID)
		if err != nil || read.Counters["versions_done"] != 4 || read.Counters["versions_in_scope"] != 92 {
			t.Fatalf("progress counters %+v %v, want 4/92", read.Counters, err)
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	f := newBackfillFixture(t, ctx, 4, 1)
	store := f.store
	secondaryRegistration, secondarySpace, secondaryVersion := addSecondaryOwner(t, ctx, f)
	secondarySpec := operations.Backfill{RegistrationID: secondaryRegistration, Spaces: []string{secondarySpace}, Estimate: operations.BackfillEstimate{Versions: 1, Segments: 1}}
	secondarySize, err := store.BackfillSize(ctx, f.org, secondarySpec, f.corpusID)
	if err != nil || secondarySize.Versions != 1 || secondarySize.Segments != 1 {
		t.Fatalf("secondary owner size %+v %v, want only version %s", secondarySize, err, secondaryVersion)
	}
	secondaryOp, err := store.AcceptBackfill(ctx, f.org, f.corpusID, "secondary-key", []byte("secondary-scope"), secondarySpec)
	if err != nil || secondaryOp.State != operations.StateQueued || secondaryOp.Backfill == nil || secondaryOp.Backfill.RegistrationID != secondaryRegistration {
		t.Fatalf("secondary owner acceptance %+v %v", secondaryOp, err)
	}
	secondaryCandidates, _, err := store.BackfillCandidates(ctx, f.org, secondaryOp.ID, f.generation, 10)
	if err != nil || len(secondaryCandidates) != 1 || secondaryCandidates[0].VersionID != secondaryVersion || secondaryCandidates[0].Recipe != "plugin:example.secondary_fill@0.1.0" {
		t.Fatalf("secondary owner candidates %+v %v, want only %s", secondaryCandidates, err, secondaryVersion)
	}
	if canceled, err := store.CancelOperation(ctx, f.org, secondaryOp.ID); err != nil || canceled.State != operations.StateCanceled {
		t.Fatalf("cancel secondary owner backfill %+v %v", canceled, err)
	}
	after := f.accepted[f.versions[1]]
	spec := f.spec(&after)

	// The window holds the 3 last enriched Versions; the unenriched one is
	// left to live enrichment.
	size, err := store.BackfillSize(ctx, f.org, spec, f.corpusID)
	if err != nil || size.Versions != 3 || size.Segments != 6 {
		t.Fatalf("size %+v %v", size, err)
	}
	if whole, err := store.BackfillSize(ctx, f.org, f.spec(nil), f.corpusID); err != nil || whole.Versions != 4 {
		t.Fatalf("whole Corpus %+v %v", whole, err)
	}
	// A dry run is kept under its key; another scope under the key conflicts.
	if err = store.RecordEstimate(ctx, f.org, f.corpusID, "k", []byte("scope-a"), operations.BackfillEstimate{Versions: 3}); err != nil {
		t.Fatal(err)
	}
	if err = store.RecordEstimate(ctx, f.org, f.corpusID, "k", []byte("scope-b"), operations.BackfillEstimate{}); !errors.Is(err, operations.ErrConflict) {
		t.Fatalf("another scope under the key: %v", err)
	}
	if canonical, e, err := store.BackfillEstimate(ctx, f.org, f.corpusID, "k"); err != nil || string(canonical) != "scope-a" || e.Versions != 3 {
		t.Fatalf("estimate %s %+v %v", canonical, e, err)
	}
	if _, err = store.AcceptBackfill(ctx, f.org, f.corpusID, "k0", []byte("scope-0"), operations.Backfill{RegistrationID: "registration-elsewhere", Spaces: spec.Spaces}); !errors.Is(err, backfill.ErrRegistrationNotActive) {
		t.Fatalf("a registration the active plan does not name: %v", err)
	}
	op, err := store.AcceptBackfill(ctx, f.org, f.corpusID, "k", []byte("scope-a"), spec)
	if err != nil || op.State != operations.StateQueued || op.Backfill == nil || op.Backfill.RegistrationID != f.registration || op.Backfill.PlanID != f.plan {
		t.Fatalf("accept %+v %v", op, err)
	}
	// It is pinned to that plan from acceptance on, before any worker step.
	var pinned string
	if err = f.pool.QueryRow(ctx, `SELECT plan_id FROM pipeline_plan_work WHERE kind='operation' AND organization=$1 AND work_id=$2`, f.org, op.ID).Scan(&pinned); err != nil || pinned != f.plan {
		t.Fatalf("pinned to %q %v, want %s", pinned, err, f.plan)
	}
	if again, err := store.AcceptBackfill(ctx, f.org, f.corpusID, "k", []byte("scope-a"), spec); err != nil || again.ID != op.ID {
		t.Fatalf("replay %+v %v", again, err)
	}
	if _, err = store.AcceptBackfill(ctx, f.org, f.corpusID, "k", []byte("scope-b"), spec); !errors.Is(err, operations.ErrConflict) {
		t.Fatalf("another scope under an accepted key: %v", err)
	}

	if _, err = f.pool.Exec(ctx, `UPDATE projection_generations SET metadata_projected=true,retrieval='{"fields":[{"name":"urgency","source_pointer":"/provenance/urgency","type":"number","roles":["filter"]}]}' WHERE id=$1`, f.generation.ID); err != nil {
		t.Fatal(err)
	}
	// The first step runs it, pins its plan, counts its scope and makes the
	// generation carry the target space.
	target, err := store.BeginBackfill(ctx, f.org, op.ID, f.plan)
	if err != nil || target.Operation.State != operations.StateRunning || target.Operation.Backfill.PlanID != f.plan || target.Generation.Carries(f.target) || !target.Generation.MetadataProjected || len(target.Generation.Fields) != 1 || target.Generation.Fields[0].SourcePointer != "/provenance/urgency" {
		t.Fatalf("begin %+v %+v %v", target.Operation, target.Generation, err)
	}
	g, err := store.CarryBackfillSpaces(ctx, f.org, op.ID)
	if err != nil || g.ID != f.generation.ID || g.SpaceID != f.served || !g.Carries(f.target) || len(g.Spaces) != 3 || !g.MetadataProjected || len(g.Fields) != 1 || g.Fields[0].Name != "urgency" {
		t.Fatalf("generation %+v %v", g, err)
	}
	if again, err := store.CarryBackfillSpaces(ctx, f.org, op.ID); err != nil || len(again.Spaces) != 3 {
		t.Fatalf("carrying the spaces again %+v %v", again, err)
	}
	if counted, err := store.Operation(ctx, f.org, op.ID); err != nil || counted.Counters["versions_in_scope"] != 3 {
		t.Fatalf("scope counted once %+v %v", counted.Counters, err)
	}
	if routed, err := store.Generation(ctx, f.org, f.corpusID); err != nil || !routed.Carries(f.target) {
		t.Fatalf("routed generation %+v %v", routed, err)
	}
	candidates, _, err := store.BackfillCandidates(ctx, f.org, op.ID, g, 2)
	if err != nil || len(candidates) != 2 || candidates[0].Recipe != "plugin:example.fill@0.1.0" {
		t.Fatalf("candidates %+v %v", candidates, err)
	}
	events := f.events(t, ctx)
	if err = f.fill(ctx, t, op.ID, g, candidates[0].VersionID); err != nil {
		t.Fatal(err)
	}
	if f.events(t, ctx) != events {
		t.Fatal("a backfilled Version appended a change event")
	}
	// The checkpoint moves past it: it is never listed again.
	next, _, err := store.BackfillCandidates(ctx, f.org, op.ID, g, 10)
	if err != nil || len(next) != 2 || next[0].VersionID != candidates[1].VersionID {
		t.Fatalf("after the checkpoint %+v %v", next, err)
	}
	for _, c := range next {
		if f.accepted[c.VersionID].Before(after) {
			t.Fatalf("a Version outside the window is a candidate: %s", c.VersionID)
		}
	}
	skippedVersion := next[0].VersionID
	if err = store.SkipBackfill(ctx, f.org, op.ID, skippedVersion, backfill.SkipSegmentationDiffers); err != nil {
		t.Fatal(err)
	}

	// Paused, it commits nothing until resumed.
	if paused, err := store.PauseOperation(ctx, f.org, op.ID); err != nil || paused.State != operations.StatePaused {
		t.Fatalf("pause %+v %v", paused, err)
	}
	if err = f.fill(ctx, t, op.ID, g, next[1].VersionID); !errors.Is(err, operations.ErrNotRunning) {
		t.Fatalf("fill while paused: %v", err)
	}
	// A terminal sibling or empty batch must not retire the worker while
	// paused: resume needs that same workflow to keep its plan pin.
	if err = store.FailBackfill(ctx, f.org, op.ID, operations.Error{Code: "pinned_plugin_unavailable"}); !errors.Is(err, operations.ErrNotRunning) {
		t.Fatalf("terminal failure while paused: %v", err)
	}
	if err = store.CompleteBackfill(ctx, f.org, op.ID, g.ID); !errors.Is(err, operations.ErrNotRunning) {
		t.Fatalf("complete while paused: %v", err)
	}
	if held, err := store.BeginBackfill(ctx, f.org, op.ID, f.plan); err != nil || held.Operation.State != operations.StatePaused {
		t.Fatalf("a step while paused %+v %v", held.Operation, err)
	}
	if resumed, err := store.ResumeOperation(ctx, f.org, op.ID); err != nil || resumed.State != operations.StateRunning {
		t.Fatalf("resume %+v %v", resumed, err)
	}
	if err = f.fill(ctx, t, op.ID, g, next[1].VersionID); err != nil {
		t.Fatal(err)
	}
	if rest, _, err := store.BackfillCandidates(ctx, f.org, op.ID, g, 10); err != nil || len(rest) != 0 {
		t.Fatalf("left %+v %v", rest, err)
	}
	read, err := store.Operation(ctx, f.org, op.ID)
	if err != nil || read.Counters["versions_done"] != 2 || read.Counters["versions_skipped"] != 1 || read.Counters["skipped_segmentation_differs"] != 1 || read.Counters["segments"] != 4 || read.Backfill.Checkpoint != next[1].VersionID {
		t.Fatalf("progress %+v %+v %v", read.Counters, read.Backfill, err)
	}
	// The window's first Version and the ones outside it hold no target vector.
	var covered int
	if err = f.pool.QueryRow(ctx, `SELECT coalesce(sum(bit_count(c.covered)),0) FROM compact_embedding_coverage c JOIN storage_organizations o ON o.id=c.organization_id JOIN embedding_files f ON f.id=c.file_id JOIN storage_spaces sp ON sp.id=f.space_id WHERE o.organization=$1 AND c.generation_id=$2 AND sp.space_id=$3`, f.org, g.ID, f.target).Scan(&covered); err != nil || covered != 4 {
		t.Fatalf("target coverage %d %v", covered, err)
	}
	if err = store.CompleteBackfill(ctx, f.org, op.ID, g.ID); err != nil {
		t.Fatal(err)
	}
	if done, err := store.Operation(ctx, f.org, op.ID); err != nil || done.State != operations.StateSucceeded || done.ResultGenerationID != g.ID {
		t.Fatalf("done %+v %v", done, err)
	}

	// A paused backfill is canceled once its worker confirms it stopped.
	other, err := store.AcceptBackfill(ctx, f.org, f.corpusID, "k2", []byte("scope-c"), f.spec(nil))
	if err != nil {
		t.Fatal(err)
	}
	// One backfill of a Corpus at a time.
	if _, err = store.AcceptBackfill(ctx, f.org, f.corpusID, "k3", []byte("scope-d"), f.spec(nil)); !errors.Is(err, backfill.ErrInProgress) {
		t.Fatalf("a second backfill of the Corpus: %v", err)
	}
	// After the target became the served space (a forced promotion), the
	// Versions enriched in the former served space only are still
	// candidates: the one outside the first window and the one it skipped.
	if _, err = f.pool.Exec(ctx, `UPDATE projection_generations SET space_id=$2 WHERE id=$1`, g.ID, f.target); err != nil {
		t.Fatal(err)
	}
	if _, err = store.BeginBackfill(ctx, f.org, other.ID, f.plan); err != nil {
		t.Fatal(err)
	}
	promoted, err := store.CarryBackfillSpaces(ctx, f.org, other.ID)
	if err != nil {
		t.Fatal(err)
	}
	left, _, err := store.BackfillCandidates(ctx, f.org, other.ID, promoted, 10)
	if err != nil || len(left) != 2 || !((left[0].VersionID == f.versions[0] && left[1].VersionID == skippedVersion) || (left[1].VersionID == f.versions[0] && left[0].VersionID == skippedVersion)) {
		t.Fatalf("candidates after a promotion %+v %v, want %s and skipped %s exactly once", left, err, f.versions[0], skippedVersion)
	}
	if _, err = store.PauseOperation(ctx, f.org, other.ID); err != nil {
		t.Fatal(err)
	}
	if canceled, err := store.CancelOperation(ctx, f.org, other.ID); err != nil || canceled.State != operations.StateCancelRequested {
		t.Fatalf("cancel a paused backfill %+v %v", canceled, err)
	}
	if err = store.FailBackfill(ctx, f.org, other.ID, operations.Error{Code: "pinned_plugin_unavailable"}); !errors.Is(err, operations.ErrNotRunning) {
		t.Fatalf("terminal failure while cancellation is pending: %v", err)
	}
	if err = store.CompleteBackfill(ctx, f.org, other.ID, g.ID); !errors.Is(err, operations.ErrNotRunning) {
		t.Fatalf("complete while cancellation is pending: %v", err)
	}
	if err = store.ConfirmCancel(ctx, f.org, other.ID); err != nil {
		t.Fatal(err)
	}
	if canceled, err := store.Operation(ctx, f.org, other.ID); err != nil || canceled.State != operations.StateCanceled {
		t.Fatalf("canceled %+v %v", canceled, err)
	}
	// One canceled before any step releases the pin its acceptance took, so
	// its registration can stop draining.
	queued, err := store.AcceptBackfill(ctx, f.org, f.corpusID, "k4", []byte("scope-e"), f.spec(nil))
	if err != nil {
		t.Fatal(err)
	}
	if canceled, err := store.CancelOperation(ctx, f.org, queued.ID); err != nil || canceled.State != operations.StateCanceled {
		t.Fatalf("cancel a queued backfill %+v %v", canceled, err)
	}
	var pins int
	if err = f.pool.QueryRow(ctx, `SELECT count(*) FROM pipeline_plan_work WHERE kind='operation' AND organization=$1 AND work_id=$2`, f.org, queued.ID).Scan(&pins); err != nil || pins != 0 {
		t.Fatalf("pins left by a queued backfill canceled: %d %v", pins, err)
	}
}

// A backfill follows the accepted source media assignments and the selected
// owner's projection. Missing owner coverage takes the independent path;
// an existing owner's cuts stay on the Fill path even when those cuts differ
// from the served segmentation.
func TestBackfillEvaluationSelectionAndAtomicCoverage(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	f := newBackfillFixture(t, ctx, 3, 0)
	store := f.store
	secondaryRegistration, secondarySpace, secondaryVersion := addSecondaryOwner(t, ctx, f)
	const secondaryPlugin = "example.secondary_fill"

	_, err := f.pool.Exec(ctx, `INSERT INTO pipeline_plan_roles(plan_id,role,registration_id)
VALUES($1,$2,$3) ON CONFLICT DO NOTHING`, f.plan, "ingestion-evaluation:text/plain:"+secondaryPlugin, secondaryRegistration)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.pool.Exec(ctx, `INSERT INTO pipeline_plan_roles(plan_id,role,registration_id)
VALUES($1,$2,$3) ON CONFLICT DO NOTHING`, f.plan, "ingestion-route:application/pdf", f.registration)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.pool.Exec(ctx, `UPDATE accepted_revisions SET source_media_type='application/pdf' WHERE organization=$1 AND record_id=$2`, f.org, f.recordOf[f.versions[0]]); err != nil {
		t.Fatal(err)
	}

	existingVersion := content.Version{ID: f.versions[1], RecordID: f.recordOf[f.versions[1]], Manifest: content.Manifest{Parts: []content.Part{{Key: "body", Role: "body", Content: content.Text{Kind: "text", Text: "Article 1 about the harbour."}}}}}
	existing, err := content.PluginSegmentation(f.org, existingVersion, "plugin:"+secondaryPlugin+"@0.1.0", json.RawMessage(`{}`), []content.SegmentInput{{PartKey: "body", Start: 0, End: 5}})
	if err != nil {
		t.Fatal(err)
	}
	if err = store.SaveSegmentation(ctx, f.org, existing); err != nil {
		t.Fatal(err)
	}
	if _, err = f.pool.Exec(ctx, `INSERT INTO projection_coverage(organization,version_id,generation_id,segmentation_id,role)
VALUES($1,$2,$3,$4,'evaluation')`, f.org, existing.VersionID, f.generation.ID, existing.ID); err != nil {
		t.Fatal(err)
	}

	spec := operations.Backfill{RegistrationID: secondaryRegistration, Spaces: []string{secondarySpace}}
	size, err := store.BackfillSize(ctx, f.org, spec, f.corpusID)
	if err != nil || size.Versions != 3 || size.Segments != 4 {
		t.Fatalf("evaluation size %+v %v, want one missing-owner cut and two stored owner cuts", size, err)
	}
	op, err := store.AcceptBackfill(ctx, f.org, f.corpusID, "evaluation-selection", []byte("evaluation-selection"), spec)
	if err != nil || op.Backfill == nil || op.Backfill.PlanID != f.plan {
		t.Fatalf("evaluation backfill acceptance %+v %v", op, err)
	}

	// A later active plan must not change the source assignments of this
	// accepted operation.
	nextPlan := f.plan + "-next"
	if _, err = f.pool.Exec(ctx, `INSERT INTO pipeline_plans(id) VALUES($1)`, nextPlan); err != nil {
		t.Fatal(err)
	}
	if _, err = f.pool.Exec(ctx, `INSERT INTO pipeline_plan_roles(plan_id,role,registration_id) VALUES($1,$2,$3)`, nextPlan, "ingestion-evaluation:application/pdf:"+secondaryPlugin, secondaryRegistration); err != nil {
		t.Fatal(err)
	}
	if _, err = f.pool.Exec(ctx, `UPDATE active_pipeline_plan SET plan_id=$1`, nextPlan); err != nil {
		t.Fatal(err)
	}
	candidates, _, err := store.BackfillCandidates(ctx, f.org, op.ID, f.generation, 20)
	if err != nil {
		t.Fatal(err)
	}
	byVersion := map[string]backfill.Candidate{}
	for _, candidate := range candidates {
		byVersion[candidate.VersionID] = candidate
	}
	if _, found := byVersion[f.versions[0]]; found {
		t.Fatalf("unrelated routed media was selected: %+v", byVersion[f.versions[0]])
	}
	missing, found := byVersion[f.versions[2]]
	if !found || !missing.Independent || missing.OwnerPluginID != secondaryPlugin || missing.SourceMediaType != "text/plain" {
		t.Fatalf("missing owner candidate %+v, all candidates %+v", missing, byVersion)
	}
	stored, found := byVersion[f.versions[1]]
	if !found || stored.Independent || stored.Recipe != "plugin:"+secondaryPlugin+"@0.1.0" {
		t.Fatalf("stored owner candidate %+v, all candidates %+v", stored, byVersion)
	}
	if _, found = byVersion[secondaryVersion]; !found {
		t.Fatalf("secondary owner Version was not selected: %+v", byVersion)
	}

	target, err := store.BeginBackfill(ctx, f.org, op.ID, f.plan)
	if err != nil {
		t.Fatal(err)
	}
	g, err := store.CarryBackfillSpaces(ctx, f.org, op.ID)
	if err != nil || !g.Carries(secondarySpace) {
		t.Fatalf("carry evaluation space %+v %v", g, err)
	}
	independentVersion := content.Version{ID: f.versions[2], RecordID: f.recordOf[f.versions[2]], Manifest: content.Manifest{Parts: []content.Part{{Key: "body", Role: "body", Content: content.Text{Kind: "text", Text: "Article 2 about the harbour."}}}}}
	independent, err := content.PluginSegmentation(f.org, independentVersion, "plugin:"+secondaryPlugin+"@0.1.0", json.RawMessage(`{}`), []content.SegmentInput{{PartKey: "body", Start: 0, End: 6}, {PartKey: "body", Start: 7, End: 10}})
	if err != nil {
		t.Fatal(err)
	}
	if err = store.SaveSegmentation(ctx, f.org, independent); err != nil {
		t.Fatal(err)
	}
	artifacts := make([]content.Embedding, 0, len(independent.Segments))
	for _, segment := range independent.Segments {
		artifact := content.Embedding{
			ID:             "evaluation-" + segment.ID,
			DerivationID:   "evaluation-derivation-" + segment.ID,
			Organization:   f.org,
			CorpusID:       f.corpusID,
			VersionID:      independent.VersionID,
			SegmentID:      segment.ID,
			SegmentationID: independent.ID,
			SpaceID:        secondarySpace,
			Producer:       "plugin:" + secondaryPlugin + "@0.1.0",
		}
		if err = saveFixtureEmbedding(ctx, store, &artifact, content.VectorSpace{ID: secondarySpace, Manifest: []byte(`{}`)}); err != nil {
			t.Fatal(err)
		}
		artifacts = append(artifacts, artifact)
	}
	before, err := store.Operation(ctx, f.org, op.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.CoverBackfillEvaluation(ctx, f.org, op.ID, content.Generation{ID: "other-generation"}, independent.VersionID, independent, artifacts); !errors.Is(err, postgres.ErrGenerationChanged) {
		t.Fatalf("wrong generation: %v", err)
	}
	afterWrongGeneration, err := store.Operation(ctx, f.org, op.ID)
	if err != nil || afterWrongGeneration.Backfill.Checkpoint != before.Backfill.Checkpoint {
		t.Fatalf("wrong generation advanced checkpoint: before %+v after %+v err %v", before.Backfill, afterWrongGeneration.Backfill, err)
	}
	if err = store.CoverBackfillEvaluation(ctx, f.org, op.ID, g, independent.VersionID, independent, nil); !errors.Is(err, content.ErrInvalid) {
		t.Fatalf("empty independent artifacts: %v", err)
	}
	wrongOwner := independent
	wrongOwner.Recipe = "plugin:example.fill@0.1.0"
	if err = store.CoverBackfillEvaluation(ctx, f.org, op.ID, g, independent.VersionID, wrongOwner, artifacts); !errors.Is(err, backfill.ErrInvalid) {
		t.Fatalf("independent owner mismatch: %v", err)
	}
	var wrongTarget string
	for _, space := range g.Spaces {
		if space.OwnerPluginID == secondaryPlugin && space.ID != secondarySpace {
			wrongTarget = space.ID
			break
		}
	}
	if wrongTarget == "" {
		t.Fatal("fixture has no carried secondary space outside the target")
	}
	wrongTargetArtifacts := append([]content.Embedding(nil), artifacts...)
	for _, artifact := range artifacts {
		wrong := artifact
		wrong.ID = "wrong-target-" + artifact.SegmentID
		wrong.DerivationID = "wrong-target-derivation-" + artifact.SegmentID
		wrong.SpaceID = wrongTarget
		if err = saveFixtureEmbedding(ctx, store, &wrong, content.VectorSpace{ID: wrongTarget, Manifest: []byte(`{}`)}); err != nil {
			t.Fatal(err)
		}
		wrongTargetArtifacts = append(wrongTargetArtifacts, wrong)
	}
	if err = store.CoverBackfillEvaluation(ctx, f.org, op.ID, g, independent.VersionID, independent, wrongTargetArtifacts); !errors.Is(err, content.ErrInvalid) {
		t.Fatalf("independent target mismatch: %v", err)
	}
	if err = store.CoverBackfillEvaluation(ctx, f.org, op.ID, g, independent.VersionID, independent, artifacts); err != nil {
		t.Fatal(err)
	}
	first, err := store.Operation(ctx, f.org, op.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.CoverBackfillEvaluation(ctx, f.org, op.ID, g, independent.VersionID, independent, artifacts); err != nil {
		t.Fatalf("replay independent coverage: %v", err)
	}
	replay, err := store.Operation(ctx, f.org, op.ID)
	if err != nil {
		t.Fatal(err)
	}
	if replay.Backfill.Checkpoint != first.Backfill.Checkpoint || replay.Counters["versions_done"] != first.Counters["versions_done"] || replay.Counters["segments"] != first.Counters["segments"] {
		t.Fatalf("replay changed checkpoint/counters: first %+v %+v replay %+v %+v", first.Backfill, first.Counters, replay.Backfill, replay.Counters)
	}
	var projectionPlugin, projectionRole, projectionSegmentation string
	if err = f.pool.QueryRow(ctx, `SELECT plugin_id,role,segmentation_id FROM projection_coverage WHERE organization=$1 AND version_id=$2 AND generation_id=$3 AND plugin_id=$4`, f.org, independent.VersionID, g.ID, secondaryPlugin).Scan(&projectionPlugin, &projectionRole, &projectionSegmentation); err != nil {
		t.Fatal(err)
	}
	if projectionPlugin != secondaryPlugin || projectionRole != "evaluation" || projectionSegmentation != independent.ID {
		t.Fatalf("independent projection coverage %q %q %q", projectionPlugin, projectionRole, projectionSegmentation)
	}
	var embeddingCoverage, checkpoint string
	if err = f.pool.QueryRow(ctx, `SELECT count(*)::text,(SELECT checkpoint FROM backfills WHERE organization=$1 AND operation_id=$2) FROM compact_embeddings e JOIN storage_organizations o ON o.id=e.organization_id JOIN storage_segments k ON (k.organization_id,k.id)=(e.organization_id,e.segment_id) JOIN compact_embedding_coverage c ON (c.organization_id,c.file_id)=(e.organization_id,e.file_id) WHERE o.organization=$1 AND c.generation_id=$3 AND k.segment_id=ANY($4) AND get_bit(c.covered,e.ordinal)=1`, f.org, op.ID, g.ID, []string{independent.Segments[0].ID, independent.Segments[1].ID}).Scan(&embeddingCoverage, &checkpoint); err != nil {
		t.Fatal(err)
	}
	if embeddingCoverage != "2" || checkpoint != independent.VersionID {
		t.Fatalf("independent coverage/checkpoint count=%s checkpoint=%q", embeddingCoverage, checkpoint)
	}
	if target.Operation.State != operations.StateRunning {
		t.Fatalf("target operation state %+v", target.Operation)
	}
}

type backfillQueryCounter struct {
	mu  sync.Mutex
	sql []string
}

func (q *backfillQueryCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	q.mu.Lock()
	q.sql = append(q.sql, d.SQL)
	q.mu.Unlock()
	return ctx
}

func (*backfillQueryCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (q *backfillQueryCounter) take() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := q.sql
	q.sql = nil
	return out
}

func countMatchingSQL(queries []string, substr string) int {
	n := 0
	for _, s := range queries {
		if strings.Contains(s, substr) {
			n++
		}
	}
	return n
}

// Owns CoverBackfillBatch: constant O(1) PostgreSQL statements per batch
// (1 operations FOR UPDATE check, 1 unnest projection_coverage upsert, 1
// compact_embedding_coverage upsert, 1 progress counter increment), exact
// mixed standard/independent/skip/withdrawn accounting, idempotent replay,
// and pause/generation fencing.
func TestCoverBackfillBatchStatementsAndSemantics(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	basePool := adapterPool(t, ctx)
	tracer := &backfillQueryCounter{}
	cfg := basePool.Config()
	cfg.ConnConfig.Tracer = tracer
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)

	f := newBackfillFixtureWithPool(t, ctx, basePool, 14, 0, "example.fill")
	tracedStore := postgres.BackfillStore{Pool: traced}

	op, err := f.store.AcceptBackfill(ctx, f.org, f.corpusID, "batch-test", []byte("batch-test"), f.spec(nil))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.store.BeginBackfill(ctx, f.org, op.ID, f.plan); err != nil {
		t.Fatal(err)
	}
	g, err := f.store.CarryBackfillSpaces(ctx, f.org, op.ID)
	if err != nil {
		t.Fatal(err)
	}

	candidates, _, err := f.store.BackfillCandidates(ctx, f.org, op.ID, g, 20)
	if err != nil || len(candidates) != 14 {
		t.Fatalf("candidates len=%d err=%v, want 14", len(candidates), err)
	}

	// Build a batch of 10 standard covers + 1 explicit skip + 1 withdrawn version.
	// Withdraw through content.Service so maintained queue observations stay exact.
	withdrawnVersion := candidates[11].VersionID
	withdrawnRecord := f.recordOf[withdrawnVersion]
	var withdrawnKey string
	if err = f.pool.QueryRow(ctx, `SELECT record_key FROM records WHERE organization=$1 AND id=$2`, f.org, withdrawnRecord).Scan(&withdrawnKey); err != nil {
		t.Fatal(err)
	}
	withdrawSvc := content.Service{Submissions: f.store, Receipts: f.store, RecordStore: f.store, Versions: f.store, Materialization: f.store, Baseline: f.store}
	withdrawScope := corpus.Scope{Organization: f.org, Actions: []string{"content:write"}, Corpora: []string{f.corpusID}}
	if _, err = withdrawSvc.Withdraw(ctx, withdrawScope, content.Withdrawal{Key: "withdraw-batch-test", Source: content.Source{CorpusID: f.corpusID, Namespace: "fill", RecordKey: withdrawnKey}}); err != nil {
		t.Fatal(err)
	}

	buildStandardItem := func(vid string) backfill.BatchCoverItem {
		var artifacts []content.Embedding
		for _, p := range f.segments[vid].Segments {
			e := content.Embedding{
				ID:           "batch-art-" + p.ID + "-" + f.target,
				DerivationID: "batch-deriv-" + p.ID + "-" + f.target,
				Organization: f.org,
				CorpusID:     f.corpusID,
				VersionID:    vid,
				SegmentID:    p.ID,
				SpaceID:      f.target,
				Producer:     "plugin:example.fill@0.2.0",
			}
			if err := saveFixtureEmbedding(ctx, f.store, &e, content.VectorSpace{ID: f.target, Manifest: []byte(`{}`)}); err != nil {
				t.Fatal(err)
			}
			artifacts = append(artifacts, e)
		}
		return backfill.BatchCoverItem{VersionID: vid, Artifacts: artifacts}
	}

	items := make([]backfill.BatchCoverItem, 0, 12)
	for i := 0; i < 10; i++ {
		items = append(items, buildStandardItem(candidates[i].VersionID))
	}
	items = append(items, backfill.BatchCoverItem{VersionID: candidates[10].VersionID, SkipCode: backfill.SkipSegmentationDiffers})
	items = append(items, buildStandardItem(withdrawnVersion))

	// Wrong generation must fail without advancing checkpoint.
	if err = tracedStore.CoverBackfillBatch(ctx, f.org, op.ID, content.Generation{ID: "wrong-gen"}, items, ""); !errors.Is(err, postgres.ErrGenerationChanged) {
		t.Fatalf("wrong generation: %v, want ErrGenerationChanged", err)
	}

	tracer.take()
	if err = tracedStore.CoverBackfillBatch(ctx, f.org, op.ID, g, items, ""); err != nil {
		t.Fatalf("CoverBackfillBatch: %v", err)
	}
	batchSQL := tracer.take()

	// Verify O(1) statement counts per batch (1 FOR UPDATE, 1 compact upsert, 1 counter update).
	if got := countMatchingSQL(batchSQL, "FROM operations WHERE organization=$1 AND id=$2 FOR UPDATE"); got != 1 {
		t.Fatalf("operations FOR UPDATE statements = %d, want 1 (sql=%v)", got, batchSQL)
	}
	if got := countMatchingSQL(batchSQL, "INSERT INTO compact_embedding_coverage"); got != 1 {
		t.Fatalf("compact_embedding_coverage upsert statements = %d, want 1", got)
	}
	if got := countMatchingSQL(batchSQL, "UPDATE operations SET counters="); got != 1 {
		t.Fatalf("progress counter increment statements = %d, want 1", got)
	}
	if got := countMatchingSQL(batchSQL, "UPDATE backfills SET checkpoint="); got != 1 {
		t.Fatalf("checkpoint update statements = %d, want 1", got)
	}

	// Verify counters, checkpoint, and coverage in PostgreSQL.
	read, err := f.store.Operation(ctx, f.org, op.ID)
	if err != nil {
		t.Fatal(err)
	}
	if read.Counters["versions_done"] != 10 || read.Counters["segments"] != 20 ||
		read.Counters["versions_skipped"] != 2 || read.Counters["skipped_"+backfill.SkipSegmentationDiffers] != 1 ||
		read.Counters["skipped_"+backfill.SkipUnavailable] != 1 || read.Backfill.Checkpoint != withdrawnVersion {
		t.Fatalf("unexpected progress after batch: counters=%+v checkpoint=%q want=%q", read.Counters, read.Backfill.Checkpoint, withdrawnVersion)
	}

	// Replaying the same batch must be idempotent without double-counting counters.
	if err = tracedStore.CoverBackfillBatch(ctx, f.org, op.ID, g, items, ""); err != nil {
		t.Fatalf("replay CoverBackfillBatch: %v", err)
	}
	replayed, err := f.store.Operation(ctx, f.org, op.ID)
	if err != nil {
		t.Fatal(err)
	}
	if replayed.Counters["versions_done"] != 10 || replayed.Counters["versions_skipped"] != 2 || replayed.Counters["segments"] != 20 {
		t.Fatalf("replay changed counters: %+v", replayed.Counters)
	}

	// Compare with single-doc CoverBackfill on remaining 2 items: batch stays constant O(1).
	tracer.take()
	for _, c := range candidates[12:] {
		item := buildStandardItem(c.VersionID)
		if err = tracedStore.CoverBackfill(ctx, f.org, op.ID, g, item.VersionID, item.Artifacts); err != nil {
			t.Fatal(err)
		}
	}
	twoSingleSQL := tracer.take()
	if got := countMatchingSQL(twoSingleSQL, "UPDATE operations SET counters="); got != 2 {
		t.Fatalf("2 single CoverBackfill counter updates = %d, want 2", got)
	}
	if len(batchSQL) >= len(twoSingleSQL) {
		t.Fatalf("12-doc CoverBackfillBatch sent %d statements, expected fewer than 2 single CoverBackfill calls (%d)", len(batchSQL), len(twoSingleSQL))
	}

	// Paused backfill refuses CoverBackfillBatch with ErrNotRunning.
	if _, err = f.store.PauseOperation(ctx, f.org, op.ID); err != nil {
		t.Fatal(err)
	}
	if err = tracedStore.CoverBackfillBatch(ctx, f.org, op.ID, g, items[:1], ""); !errors.Is(err, operations.ErrNotRunning) {
		t.Fatalf("paused CoverBackfillBatch: %v, want ErrNotRunning", err)
	}

	// Independent evaluation batch: verify ONE unnest projection_coverage upsert for 3 versions.
	t.Run("independent evaluation batch uses one projection_coverage unnest upsert", func(t *testing.T) {
		ef := newBackfillFixtureWithPool(t, ctx, basePool, 3, 0, "example.fill")
		secondaryRegistration, secondarySpace, _ := addSecondaryOwner(t, ctx, ef)
		const secondaryPlugin = "example.secondary_fill"
		if _, err := ef.pool.Exec(ctx, `INSERT INTO pipeline_plan_roles(plan_id,role,registration_id) VALUES($1,$2,$3) ON CONFLICT DO NOTHING`, ef.plan, "ingestion-evaluation:text/plain:"+secondaryPlugin, secondaryRegistration); err != nil {
			t.Fatal(err)
		}
		spec := operations.Backfill{RegistrationID: secondaryRegistration, Spaces: []string{secondarySpace}}
		eop, err := ef.store.AcceptBackfill(ctx, ef.org, ef.corpusID, "eval-batch", []byte("eval-batch"), spec)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = ef.store.BeginBackfill(ctx, ef.org, eop.ID, ef.plan); err != nil {
			t.Fatal(err)
		}
		eg, err := ef.store.CarryBackfillSpaces(ctx, ef.org, eop.ID)
		if err != nil {
			t.Fatal(err)
		}
		cands, _, err := ef.store.BackfillCandidates(ctx, ef.org, eop.ID, eg, 10)
		if err != nil {
			t.Fatal(err)
		}
		var evalBatch []backfill.BatchCoverItem
		for _, c := range cands {
			if !c.Independent {
				continue
			}
			ver := content.Version{ID: c.VersionID, RecordID: c.RecordID, Manifest: content.Manifest{Parts: []content.Part{{Key: "body", Role: "body", Content: content.Text{Kind: "text", Text: "Article about the harbour."}}}}}
			seg, err := content.PluginSegmentation(ef.org, ver, "plugin:"+secondaryPlugin+"@0.1.0", json.RawMessage(`{}`), []content.SegmentInput{{PartKey: "body", Start: 0, End: 7}})
			if err != nil {
				t.Fatal(err)
			}
			if err = ef.store.SaveSegmentation(ctx, ef.org, seg); err != nil {
				t.Fatal(err)
			}
			var arts []content.Embedding
			for _, p := range seg.Segments {
				art := content.Embedding{
					ID: "eval-batch-" + p.ID, DerivationID: "eval-batch-deriv-" + p.ID,
					Organization: ef.org, CorpusID: ef.corpusID, VersionID: seg.VersionID,
					SegmentID: p.ID, SegmentationID: seg.ID, SpaceID: secondarySpace,
					Producer: "plugin:" + secondaryPlugin + "@0.1.0",
				}
				if err = saveFixtureEmbedding(ctx, ef.store, &art, content.VectorSpace{ID: secondarySpace, Manifest: []byte(`{}`)}); err != nil {
					t.Fatal(err)
				}
				arts = append(arts, art)
			}
			evalBatch = append(evalBatch, backfill.BatchCoverItem{
				VersionID:    seg.VersionID,
				Segmentation: seg,
				Artifacts:    arts,
				Independent:  true,
			})
		}
		if len(evalBatch) != 3 {
			t.Fatalf("got %d independent eval items, want 3", len(evalBatch))
		}
		tracer.take()
		if err = tracedStore.CoverBackfillBatch(ctx, ef.org, eop.ID, eg, evalBatch, ""); err != nil {
			t.Fatalf("CoverBackfillBatch independent: %v", err)
		}
		evalSQL := tracer.take()
		if got := countMatchingSQL(evalSQL, "FROM operations WHERE organization=$1 AND id=$2 FOR UPDATE"); got != 1 {
			t.Fatalf("eval batch operations FOR UPDATE = %d, want 1", got)
		}
		if got := countMatchingSQL(evalSQL, "INSERT INTO projection_coverage"); got != 1 {
			t.Fatalf("eval batch projection_coverage unnest upsert = %d, want 1", got)
		}
		if got := countMatchingSQL(evalSQL, "UPDATE operations SET counters="); got != 1 {
			t.Fatalf("eval batch counter increment = %d, want 1", got)
		}
		var projRows int
		if err = ef.pool.QueryRow(ctx, `SELECT count(*) FROM projection_coverage WHERE organization=$1 AND generation_id=$2 AND plugin_id=$3 AND role='evaluation'`, ef.org, eg.ID, secondaryPlugin).Scan(&projRows); err != nil || projRows != 3 {
			t.Fatalf("projection_coverage evaluation rows = %d err=%v, want 3", projRows, err)
		}
		doneOp, err := ef.store.Operation(ctx, ef.org, eop.ID)
		if err != nil || doneOp.Counters["versions_done"] != 3 || doneOp.Counters["segments"] != 3 {
			t.Fatalf("eval batch progress = %+v err=%v", doneOp.Counters, err)
		}
	})
}

// Owns CoveredEmbeddingsBatch: one statement returns, per segmentation, exactly
// what CoveredEmbeddings returns for it, including spaces of both roles,
// segmentations without coverage, an empty one and a repeated one.
func TestCoveredEmbeddingsBatchMatchesPerSegmentationReads(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	basePool := adapterPool(t, ctx)
	tracer := &backfillQueryCounter{}
	cfg := basePool.Config()
	cfg.ConnConfig.Tracer = tracer
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)

	f := newBackfillFixtureWithPool(t, ctx, basePool, 3, 1, "example.fill")
	// One Version also holds a target vector, so a segment has two spaces.
	first := f.versions[0]
	f.cover(t, ctx, first, f.segments[first].Segments[0].ID, f.target)
	segs := []content.Segmentation{f.segments[f.versions[2]], f.segments[first], f.segments[f.unenriched[0]], {}, f.segments[f.versions[1]], f.segments[first]}

	store := postgres.BackfillStore{Pool: traced}
	tracer.take()
	got, err := store.CoveredEmbeddingsBatch(ctx, f.org, f.generation.ID, segs)
	if err != nil {
		t.Fatal(err)
	}
	if queries := tracer.take(); len(queries) != 1 {
		t.Fatalf("CoveredEmbeddingsBatch ran %d statements, want 1: %v", len(queries), queries)
	}
	if len(got) != len(segs) {
		t.Fatalf("got %d segmentations, want %d", len(got), len(segs))
	}
	covered := 0
	for i, seg := range segs {
		want, err := f.store.CoveredEmbeddings(ctx, f.org, f.generation.ID, seg)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got[i], want) {
			t.Fatalf("segmentation %d (%s): batch %+v, single %+v", i, seg.ID, got[i], want)
		}
		covered += len(want)
	}
	// Two segments per Version: 3 served Versions, the first one twice, and
	// its extra target vector twice.
	if covered != 2*4+2 {
		t.Fatalf("covered %d artifacts across the batch, want 10", covered)
	}
	if got, err := store.CoveredEmbeddingsBatch(ctx, f.org, "generation-absent", segs[:2]); err != nil || len(got) != 2 || len(got[0]) != 0 || len(got[1]) != 0 {
		t.Fatalf("another generation: %+v %v, want two empty lists", got, err)
	}
}
