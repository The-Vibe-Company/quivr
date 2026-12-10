package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/app"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/operations"
	"github.com/The-Vibe-Company/quivr/internal/quarantine"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"
)

// The cutover guards public tests cannot isolate: coverage validation against
// promotions and enrichment landing on the old generation mid-build, atomic
// idempotent activation, stale work after cutover and neighbour Corpus routing.
func TestRebuildCoverageReconciliationAndAtomicCutover(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := postgres.MigratedAdapterPool(t, ctx)
	if err := app.BootstrapDatabase(ctx, pool, nil); err != nil {
		t.Fatal(err)
	}
	org := fmt.Sprintf("adapter-rebuild-%d", time.Now().UnixNano())
	scope := corpus.Scope{Organization: org, Actions: []string{"corpora:write", "content:write", "content:read", "search:query"}, Corpora: []string{"*"}}
	corpora := corpus.Service{Store: postgres.Store{Pool: pool}}
	a, _, err := corpora.Create(ctx, scope, corpus.CreateInput{Key: "a", Name: "A"})
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := corpora.Create(ctx, scope, corpus.CreateInput{Key: "b", Name: "B"})
	if err != nil {
		t.Fatal(err)
	}
	store := contentStores(pool)
	var rebuild retrieval.RebuildStore = store
	segmented := func(corpusID, key string) content.Segmentation {
		return rebuildSegmentation(t, ctx, store, scope, corpusID, key)
	}
	promote := func(corpusID string, seg content.Segmentation) error {
		g, err := store.Generation(ctx, org, corpusID)
		if err != nil {
			t.Fatal(err)
		}
		return store.Promote(ctx, org, seg, g)
	}
	x1 := rebuildSegmentation(t, ctx, store, scope, a.ID, "x1",
		content.SegmentInput{Start: 0, End: 3}, content.SegmentInput{Start: 3, End: 6}, content.SegmentInput{Start: 6, End: 10})
	y1 := segmented(b.ID, "y1")
	if err = promote(a.ID, x1); err != nil {
		t.Fatal(err)
	}
	if err = promote(b.ID, y1); err != nil {
		t.Fatal(err)
	}
	// Model an already serving pre-upgrade generation; rebuilding, not an
	// ALTER default, is the only way this Corpus gains item keyword, modality
	// and persons semantics.
	if _, err := pool.Exec(ctx, `UPDATE projection_generations SET item_keywords_projected=false,modality_projected=false,persons_projected=false WHERE id=(SELECT id FROM projection_generations WHERE active)`); err != nil {
		t.Fatal(err)
	}
	prior, err := store.Generation(ctx, org, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	op, err := store.AcceptRebuild(ctx, org, a.ID, "rebuild", []byte(`{"idempotency_key":"rebuild"}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = rebuild.ActivateRebuild(ctx, org, op.ID); !errors.Is(err, operations.ErrNotRunning) {
		t.Fatalf("queued Operation activated: %v", err)
	}
	target, err := rebuild.BeginRebuild(ctx, org, op.ID)
	if err != nil || target.Operation.State != operations.StateRunning || target.Generation.ID != op.TargetGenerationID || target.Generation.Collection != prior.Collection || target.Generation.SpaceID != prior.SpaceID || !target.Generation.ItemKeywordsProjected || prior.ItemKeywordsProjected || !target.Generation.ModalityProjected || prior.ModalityProjected || !target.Generation.PersonsProjected || prior.PersonsProjected {
		t.Fatalf("begin %+v %v", target, err)
	}
	candidates := func(want ...string) []retrieval.RebuildCandidate {
		t.Helper()
		got, err := rebuild.RebuildCandidates(ctx, org, op.ID, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != len(want) {
			t.Fatalf("candidates %+v, want versions %v", got, want)
		}
		for i := range want {
			if got[i].VersionID != want[i] {
				t.Fatalf("candidates %+v, want versions %v", got, want)
			}
		}
		return got
	}
	activate := func(want bool) {
		t.Helper()
		done, err := rebuild.ActivateRebuild(ctx, org, op.ID)
		if err != nil || done != want {
			t.Fatalf("activate = %v %v, want %v", done, err, want)
		}
	}
	candidates(x1.VersionID)
	activate(false) // Empty target coverage cannot be activated.
	tampered := x1
	tampered.Segments = []content.Segment{{ID: x1.Segments[0].ID, PartKey: "body", Start: 0, End: 3, Text: "Reb"}}
	if _, err = rebuild.CoverRebuild(ctx, org, op.ID, tampered, nil); !errors.Is(err, content.ErrConflict) {
		t.Fatalf("segmentation differing from the durable artifact: %v", err)
	}
	if covered, err := rebuild.CoverRebuild(ctx, org, op.ID, x1, nil); err != nil || !covered {
		t.Fatalf("cover %v %v", covered, err)
	}
	candidates()
	// A promotion committed on the still-routed generation during the build
	// reopens a gap that activation must detect.
	x2 := segmented(a.ID, "x2")
	if err = promote(a.ID, x2); err != nil {
		t.Fatal(err)
	}
	activate(false)
	candidates(x2.VersionID)
	if _, err = rebuild.CoverRebuild(ctx, org, op.ID, x2, nil); err != nil {
		t.Fatal(err)
	}
	// A terminal refusal of an already searchable version is held atomically.
	// Retrying the same observation must not duplicate the counter or sample.
	blocked := segmented(a.ID, "blocked")
	if err = promote(a.ID, blocked); err != nil {
		t.Fatal(err)
	}
	reason := content.Diagnostic{Code: "ingestion_refused", Message: "invalid provider output", Plugin: "example.paged", PluginVersion: "0.1.0"}
	for range 2 {
		if err = rebuild.QuarantineRebuild(ctx, org, op.ID, blocked.VersionID, reason); err != nil {
			t.Fatal(err)
		}
	}
	// A neighboring corpus must never be quarantined by this operation.
	if err = rebuild.QuarantineRebuild(ctx, org, op.ID, y1.VersionID, reason); err != nil {
		t.Fatal(err)
	}
	admin := scope
	admin.Actions = append(admin.Actions, operations.BackfillPermission)
	q := quarantine.Service{Store: store}
	entries, err := q.List(ctx, admin, quarantine.Filter{CorpusID: a.ID}, "", quarantine.MaxPage)
	if err != nil || len(entries) != 1 || entries[0].VersionID != blocked.VersionID || entries[0].Reason.Plugin != reason.Plugin || entries[0].Stage != content.QuarantineIngestion {
		t.Fatalf("rebuild refusal absent from quarantine: %+v %v", entries, err)
	}
	activeReprocessPlan(t, ctx, pool)
	estimate, _, err := q.Request(ctx, admin, quarantine.Request{Key: "repair", Filter: quarantine.Filter{CorpusID: a.ID}, DryRun: true})
	if err != nil || estimate.Versions != 1 {
		t.Fatalf("rebuild quarantine cannot be reprocessed: %+v %v", estimate, err)
	}
	// Enrichment committed on the old generation after lexical coverage requires
	// the target to reuse the stored vector artifact.
	var manifest []byte
	if err = pool.QueryRow(ctx, `SELECT manifest FROM vector_spaces WHERE id=$1`, prior.SpaceID).Scan(&manifest); err != nil {
		manifest = []byte(`{"fixture":true}`)
	}
	var artifacts []content.Embedding
	for _, passage := range x1.Segments {
		artifact := content.Embedding{ID: "artifact-" + passage.ID, DerivationID: "derivation-" + passage.ID, Organization: org, CorpusID: a.ID, VersionID: x1.VersionID, SegmentID: passage.ID, SegmentationID: x1.ID, SpaceID: prior.SpaceID}
		if err = saveFixtureEmbedding(ctx, store, &artifact, content.VectorSpace{ID: prior.SpaceID, Manifest: json.RawMessage(manifest)}); err != nil {
			t.Fatal(err)
		}
		artifacts = append(artifacts, artifact)
	}
	artifact := artifacts[0]
	if err = store.CommitEnrichment(ctx, org, x1, prior, artifacts); err != nil {
		t.Fatal(err)
	}
	activate(false)
	if got := candidates(x1.VersionID); !got[0].VectorsRequired {
		t.Fatalf("vector coverage not required: %+v", got)
	}
	// Concurrent workers and retries can submit the same coverage. Journal
	// and Operation locks serialize commits; duplicate submissions must count
	// each Version and embedding once.
	if _, err = rebuild.CoverRebuild(ctx, org, op.ID, x1, artifacts); err != nil {
		t.Fatal(err)
	}
	var covers errgroup.Group
	covers.SetLimit(8)
	for range 8 {
		covers.Go(func() error {
			_, err := rebuild.CoverRebuild(ctx, org, op.ID, x1, artifacts)
			return err
		})
		covers.Go(func() error { _, err := rebuild.CoverRebuild(ctx, org, op.ID, x2, nil); return err })
	}
	if err = covers.Wait(); err != nil {
		t.Fatal(err)
	}
	activate(true)
	read, err := store.Operation(ctx, org, op.ID)
	_, hasIndexed := read.Counters["indexed"]
	_, hasReused := read.Counters["vectors_reused"]
	if err != nil || hasIndexed || hasReused || read.State != operations.StateSucceeded || read.ResultGenerationID != op.TargetGenerationID || read.Counters["versions_covered"] != 2 || read.Counters["passages_covered"] != 3 || read.Counters["versions_quarantined"] != 1 || len(read.Errors) != 1 || read.Errors[0].Code != reason.Code {
		t.Fatalf("succeeded operation %+v %v", read, err)
	}
	if g, _ := store.Generation(ctx, org, a.ID); g.ID != op.TargetGenerationID {
		t.Fatalf("Corpus A routed to %s", g.ID)
	}
	if g, _ := store.Generation(ctx, org, b.ID); g.ID != prior.ID {
		t.Fatalf("neighbour Corpus B rerouted to %s", g.ID)
	}
	// Hydration follows canonical routing, not whichever generation a candidate names.
	if _, err = hydrateOne(ctx, store, scope, content.Candidate{SegmentID: x1.Segments[0].ID, GenerationID: prior.ID}); !errors.Is(err, corpus.ErrNotFound) {
		t.Fatalf("stale-generation candidate hydrated: %v", err)
	}
	h, err := hydrateOne(ctx, store, scope, content.Candidate{SegmentID: x1.Segments[0].ID, GenerationID: op.TargetGenerationID})
	if err != nil || h.GenerationID != op.TargetGenerationID || h.EmbeddingID != artifact.ID {
		t.Fatalf("target hydration %+v %v", h, err)
	}
	if _, err = hydrateOne(ctx, store, scope, content.Candidate{SegmentID: y1.Segments[0].ID, GenerationID: prior.ID}); err != nil {
		t.Fatalf("neighbour Corpus hydration: %v", err)
	}
	// Work still carrying the old generation after cutover must retry on the new route.
	x3 := segmented(a.ID, "x3")
	if err = store.Promote(ctx, org, x3, prior); !errors.Is(err, postgres.ErrGenerationChanged) {
		t.Fatalf("stale promotion after cutover: %v", err)
	}
	if err = promote(a.ID, x3); err != nil {
		t.Fatal(err)
	}
	// Recovery after activation recognizes the same target without new facts.
	activate(true)
	if err = rebuild.FailRebuild(ctx, org, op.ID, operations.Error{Code: "late_failure", Message: "late failure"}); err != nil {
		t.Fatal(err)
	}
	if read, _ = store.Operation(ctx, org, op.ID); read.State != operations.StateSucceeded || len(read.Errors) != 1 {
		t.Fatalf("terminal success overwritten: %+v", read)
	}
	var transitions int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM change_events WHERE organization=$1 AND event_type='operation.updated' AND resource_id=$2`, org, op.ID).Scan(&transitions); err != nil || transitions != 3 {
		t.Fatalf("operation.updated transitions = %d %v, want queued/running/succeeded", transitions, err)
	}
	// A terminal failure never installs its route.
	failed, err := store.AcceptRebuild(ctx, org, b.ID, "doomed", []byte(`{"idempotency_key":"doomed"}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = rebuild.BeginRebuild(ctx, org, failed.ID); err != nil {
		t.Fatal(err)
	}
	if err = rebuild.FailRebuild(ctx, org, failed.ID, operations.Error{Code: "embedding_artifact_unavailable", Message: "stored embedding artifact unavailable"}); err != nil {
		t.Fatal(err)
	}
	if _, err = rebuild.ActivateRebuild(ctx, org, failed.ID); !errors.Is(err, operations.ErrNotRunning) {
		t.Fatalf("failed Operation activated: %v", err)
	}
	if read, _ = store.Operation(ctx, org, failed.ID); read.State != operations.StateFailed || len(read.Errors) != 1 || read.Errors[0].Code != "embedding_artifact_unavailable" {
		t.Fatalf("failed operation %+v", read)
	}
	if g, _ := store.Generation(ctx, org, b.ID); g.ID != prior.ID {
		t.Fatalf("failed rebuild rerouted Corpus B to %s", g.ID)
	}
}

func rebuildSegmentation(t *testing.T, ctx context.Context, store fixtureContentStores, scope corpus.Scope, corpusID, key string, cuts ...content.SegmentInput) content.Segmentation {
	org := scope.Organization
	service := content.Service{Submissions: store, Receipts: store, RecordStore: store, Versions: store, Materialization: store, Baseline: store}
	t.Helper()
	cmd := content.Command{Key: key, Source: content.Source{CorpusID: corpusID, Namespace: "rebuild", RecordKey: key}, Content: content.Text{Kind: "text", Text: "Rebuild " + key}}
	r, err := service.Accept(ctx, scope, cmd)
	if err != nil {
		t.Fatal(err)
	}
	work, _, err := store.Work(ctx, org, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	text := content.Blob{Key: "fixture/" + key, SHA256: "rebuild-text-" + key, Size: int64(len("Rebuild " + key))}
	if err = store.Publish(ctx, work, publication(text, content.Blob{Key: "fixture/m-" + key, SHA256: "rebuild-manifest-" + key, Size: 2})); err != nil {
		t.Fatal(err)
	}
	seg := content.Segmentation{ID: content.StableID("segmentation", org, work.VersionID, "fixture"), VersionID: work.VersionID, Recipe: "fixture", Provenance: json.RawMessage(`{}`), Segments: []content.Segment{{ID: content.StableID("segment", work.VersionID), PartKey: "body", Start: 0, End: len([]rune("Rebuild " + key)), Text: "Rebuild " + key}}}
	if len(cuts) > 0 {
		seg.Segments = nil
		text := []rune("Rebuild " + key)
		for i, cut := range cuts {
			seg.Segments = append(seg.Segments, content.Segment{ID: content.StableID("segment", work.VersionID, fmt.Sprint(i)), PartKey: "body", Start: cut.Start, End: cut.End, Text: string(text[cut.Start:cut.End])})
		}
	}
	if err = store.SaveSegmentation(ctx, org, seg); err != nil {
		t.Fatal(err)
	}
	return seg
}

// Progress survives a new store instance; changes behind it wait for the final
// reconciliation pass rather than slowing every forward candidate lookup.
func TestRebuildCursorResumesAndSweepsNewVersions(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool := postgres.MigratedAdapterPool(t, ctx)
	if err := app.BootstrapDatabase(ctx, pool, app.Config{}.DeploymentSpaces(nil)); err != nil {
		t.Fatal(err)
	}
	// Fixed domain identities in a fresh database make ordering reproducible.
	f := controlFixture{t: t, ctx: ctx, pool: pool, org: "adapter-rebuild-cursor", store: contentStores(pool)}
	corpusID := f.corpus("cursor")
	scope := corpus.Scope{Organization: f.org, Actions: []string{"content:write"}, Corpora: []string{"*"}}
	var versions []content.Segmentation
	for i := range 4 {
		versions = append(versions, rebuildSegmentation(t, f.ctx, f.store, scope, corpusID, fmt.Sprint(i)))
	}
	sort.Slice(versions, func(i, j int) bool { return versions[i].VersionID < versions[j].VersionID })
	prior, err := f.store.Generation(f.ctx, f.org, corpusID)
	if err != nil {
		t.Fatal(err)
	}
	for _, seg := range versions[1:] {
		if err := f.store.Promote(f.ctx, f.org, seg, prior); err != nil {
			t.Fatal(err)
		}
	}
	op := f.rebuild(corpusID, "cursor")
	if _, err := f.store.BeginRebuild(f.ctx, f.org, op.ID); err != nil {
		t.Fatal(err)
	}
	checkpoint := f.store.RebuildStore
	page, err := f.store.RebuildCandidates(f.ctx, f.org, op.ID, 2)
	if err != nil || len(page) != 2 || page[0].VersionID != versions[1].VersionID || page[1].VersionID != versions[2].VersionID {
		t.Fatalf("first page=%+v err=%v", page, err)
	}
	// Dispatch can move beyond an unfinished low Version without committing
	// that scan position. Forward exhaustion must not wrap into active work.
	forward, err := checkpoint.RebuildCandidatesAfter(f.ctx, f.org, op.ID, page[1].VersionID, 2)
	if err != nil || len(forward) != 1 || forward[0].VersionID != versions[3].VersionID {
		t.Fatalf("forward scan=%+v err=%v; want only highest Version", forward, err)
	}
	if exhausted, err := checkpoint.RebuildCandidatesAfter(f.ctx, f.org, op.ID, versions[3].VersionID, 2); err != nil || len(exhausted) != 0 {
		t.Fatalf("forward exhaustion wrapped into unfinished work: %+v %v", exhausted, err)
	}
	if _, err := checkpoint.CoverRebuild(f.ctx, f.org, op.ID, versions[2], nil); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		version string
		pending bool
	}{
		{versions[1].VersionID, true}, {versions[2].VersionID, false}, {"missing-version", false},
	} {
		if pending, err := checkpoint.RebuildCandidatePending(f.ctx, f.org, op.ID, tc.version); err != nil || pending != tc.pending {
			t.Fatalf("Version %s pending=%v err=%v, want %v", tc.version, pending, err, tc.pending)
		}
	}
	interrupted := postgres.RebuildStore{Pool: f.pool}
	target, err := interrupted.BeginRebuild(f.ctx, f.org, op.ID)
	if err != nil || target.Cursor != "" {
		t.Fatalf("dispatch changed durable cursor: %q %v", target.Cursor, err)
	}
	unfinished, err := interrupted.RebuildCandidates(f.ctx, f.org, op.ID, 2)
	if err != nil || len(unfinished) != 2 || unfinished[0].VersionID != versions[1].VersionID || unfinished[1].VersionID != versions[3].VersionID {
		t.Fatalf("resume skipped unfinished low Version: %+v %v", unfinished, err)
	}
	for _, seg := range versions[1:3] {
		if _, err := interrupted.CoverRebuild(f.ctx, f.org, op.ID, seg, nil); err != nil {
			t.Fatal(err)
		}
	}
	progress, err := f.store.Operation(f.ctx, f.org, op.ID)
	if err != nil || progress.Counters["versions_covered"] != 2 {
		t.Fatalf("out-of-order coverage replay counted twice: %+v %v", progress.Counters, err)
	}
	if err := checkpoint.CheckpointRebuild(f.ctx, f.org, op.ID, page[1].VersionID); err != nil {
		t.Fatal(err)
	}
	// Accept and promote a new Version behind the durable cursor. IDs are opaque
	// hashes, so select a lower one through bounded real acceptance attempts.
	var late content.Segmentation
	for i := range 64 {
		candidate := rebuildSegmentation(t, f.ctx, f.store, scope, corpusID, fmt.Sprintf("late-%d", i))
		if candidate.VersionID < page[1].VersionID {
			late = candidate
			break
		}
	}
	if late.ID == "" {
		t.Fatal("no newly accepted Version sorted behind the checkpoint")
	}
	versions[0] = late
	if err := f.store.Promote(f.ctx, f.org, versions[0], prior); err != nil {
		t.Fatal(err)
	}
	resumed := postgres.RebuildStore{Pool: f.pool}
	page, err = resumed.RebuildCandidates(f.ctx, f.org, op.ID, 2)
	if err != nil || len(page) != 1 || page[0].VersionID != versions[3].VersionID {
		t.Fatalf("resumed forward page=%+v err=%v; must exclude new Version behind cursor", page, err)
	}
	if done, err := resumed.ActivateRebuild(f.ctx, f.org, op.ID); err != nil || done {
		t.Fatalf("partial activation=%v err=%v", done, err)
	}
	if _, err := resumed.CoverRebuild(f.ctx, f.org, op.ID, versions[3], nil); err != nil {
		t.Fatal(err)
	}
	if err := checkpoint.CheckpointRebuild(f.ctx, f.org, op.ID, versions[3].VersionID); err != nil {
		t.Fatal(err)
	}
	page, err = resumed.RebuildCandidates(f.ctx, f.org, op.ID, 2)
	if err != nil || len(page) != 1 || page[0].VersionID != versions[0].VersionID {
		t.Fatalf("final sweep=%+v err=%v", page, err)
	}
	if _, err := resumed.CoverRebuild(f.ctx, f.org, op.ID, versions[0], nil); err != nil {
		t.Fatal(err)
	}
	if err := checkpoint.CheckpointRebuild(f.ctx, f.org, op.ID, versions[0].VersionID); err != nil {
		t.Fatal(err)
	}
	if done, err := resumed.ActivateRebuild(f.ctx, f.org, op.ID); err != nil || !done {
		t.Fatalf("complete activation=%v err=%v", done, err)
	}
	if err := checkpoint.CheckpointRebuild(f.ctx, f.org, op.ID, versions[3].VersionID); !errors.Is(err, operations.ErrNotRunning) {
		t.Fatalf("terminal checkpoint=%v", err)
	}
}

// Completion has its own durable cursor: an already-running, fully covered
// Operation must resume after deployment and catch new work behind that cursor.
func TestRunningRebuildResumesBoundedValidation(t *testing.T) {
	parallelAdapterTest(t)
	ctx := t.Context()
	pool := postgres.MigratedAdapterPool(t, ctx)
	if err := app.BootstrapDatabase(ctx, pool, app.Config{}.DeploymentSpaces(nil)); err != nil {
		t.Fatal(err)
	}
	f := controlFixture{t: t, ctx: ctx, pool: pool, org: "adapter-rebuild-validation", store: contentStores(pool)}
	c := f.corpus("validation")
	scope := corpus.Scope{Organization: f.org, Actions: []string{"content:write"}, Corpora: []string{"*"}}
	seed := rebuildSegmentation(t, ctx, f.store, scope, c, "seed")
	prior, err := f.store.Generation(ctx, f.org, c)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.store.Promote(ctx, f.org, seed, prior); err != nil {
		t.Fatal(err)
	}
	op := f.rebuild(c, "already-running")
	if _, err = f.store.BeginRebuild(ctx, f.org, op.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = f.store.CoverRebuild(ctx, f.org, op.ID, seed, nil); err != nil {
		t.Fatal(err)
	}
	// Cross the 2048-record validation page boundary.
	cloneRebuildRecords(t, f, seed.VersionID, 2052)
	if err = f.store.CheckpointRebuild(ctx, f.org, op.ID, "version_zz002052"); err != nil {
		t.Fatal(err)
	}
	// Bound validation and fence checks independently of fixture creation.
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	f.ctx = ctx
	readProgress := func() (cursor string, scanned bool) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT scan_cursor,scanned FROM projection_rebuild_validation WHERE organization=$1 AND operation_id=$2`, f.org, op.ID).Scan(&cursor, &scanned); err != nil {
			t.Fatalf("read validation progress for %s: %v", op.ID, err)
		}
		return cursor, scanned
	}
	resumed := postgres.RebuildStore{Pool: pool}
	// A previously admitted writer prevents observer registration, but neither
	// candidate discovery nor activation may queue an exclusive request.
	writer, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback(context.Background())
	if _, err = writer.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(642003)`); err != nil {
		t.Fatal(err)
	}
	if page, err := resumed.RebuildCandidates(ctx, f.org, op.ID, 25); err != nil || len(page) != 0 {
		t.Fatalf("registration while writer is active: %v %v", page, err)
	}
	if done, err := resumed.ActivateRebuild(ctx, f.org, op.ID); err != nil || done {
		t.Fatalf("activation while writer is active: %v %v", done, err)
	}
	if err = writer.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if done, err := resumed.ActivateRebuild(ctx, f.org, op.ID); err != nil || done {
		t.Fatalf("first bounded validation: done=%v err=%v; want incomplete", done, err)
	}
	// The seed sorts before the clones, so the first 2,048 rows end here.
	const firstPageCursor = "version_zz002047"
	if cursor, scanned := readProgress(); cursor != firstPageCursor || scanned {
		t.Fatalf("first validation page: cursor=%q scanned=%v, want %q and false", cursor, scanned, firstPageCursor)
	}
	// Queue bootstrap updates derived counts while publication is fenced.
	// It must neither wait for that fence nor create unfenced rebuild dirties.
	maintenanceFence, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer maintenanceFence.Rollback(context.Background())
	if _, err = maintenanceFence.Exec(ctx, `SELECT pg_advisory_xact_lock(642003)`); err != nil {
		t.Fatal(err)
	}
	if _, err = (postgres.QueueSnapshots{Pool: pool}).Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	var bootstrapDirties int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM projection_rebuild_dirty_records WHERE organization=$1 AND operation_id=$2`, f.org, op.ID).Scan(&bootstrapDirties); err != nil || bootstrapDirties != 0 {
		t.Fatalf("queue bootstrap wrote unfenced rebuild dirties=%d err=%v", bootstrapDirties, err)
	}
	if err = maintenanceFence.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	// An epoch replacement invalidates a clean prefix even if it happens to
	// retain the same generation settings. A fresh store must rescan that prefix.
	if _, err = pool.Exec(ctx, `INSERT INTO routing_switch_state(singleton,epoch) VALUES(true,'validation-epoch') ON CONFLICT(singleton) DO UPDATE SET epoch=EXCLUDED.epoch`); err != nil {
		t.Fatal(err)
	}
	resumed = postgres.RebuildStore{Pool: pool}
	if done, err := resumed.ActivateRebuild(ctx, f.org, op.ID); err != nil || done {
		t.Fatalf("changed epoch skipped prefix validation: %v %v", done, err)
	}
	if cursor, scanned := readProgress(); cursor != firstPageCursor || scanned {
		t.Fatalf("validation after epoch change: cursor=%q scanned=%v, want %q and false", cursor, scanned, firstPageCursor)
	}
	late := rebuildSegmentation(t, ctx, f.store, scope, c, "late")
	if late.VersionID >= firstPageCursor {
		t.Fatalf("late version %q must sort behind validation cursor %q", late.VersionID, firstPageCursor)
	}
	if err = f.store.Promote(ctx, f.org, late, prior); err != nil {
		t.Fatal(err)
	}
	resumed = postgres.RebuildStore{Pool: pool}
	fence, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer fence.Rollback(context.Background())
	if _, err = fence.Exec(ctx, `SELECT pg_advisory_xact_lock(642003)`); err != nil {
		t.Fatal(err)
	}
	if done, err := resumed.ActivateRebuild(ctx, f.org, op.ID); err != nil || done {
		t.Fatalf("busy publication fence: %v %v", done, err)
	}
	if err = fence.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if done, err := resumed.ActivateRebuild(ctx, f.org, op.ID); err != nil || done {
		t.Fatalf("new version behind validation: done=%v err=%v", done, err)
	}
	page, err := resumed.RebuildCandidates(ctx, f.org, op.ID, 25)
	if err != nil || len(page) != 1 || page[0].VersionID != late.VersionID {
		t.Fatalf("late candidate=%+v err=%v", page, err)
	}
	if _, err = resumed.CoverRebuild(ctx, f.org, op.ID, late, nil); err != nil {
		t.Fatal(err)
	}
	cursor, scanned := readProgress()
	for {
		done, err := resumed.ActivateRebuild(ctx, f.org, op.ID)
		if err != nil {
			t.Fatalf("resume validation for %s after cursor %q: %v", op.ID, cursor, err)
		}
		if done {
			break
		}
		nextCursor, nextScanned := readProgress()
		if nextCursor <= cursor && (scanned || !nextScanned) {
			t.Fatalf("validation for %s stalled: cursor=%q scanned=%v after cursor=%q scanned=%v", op.ID, nextCursor, nextScanned, cursor, scanned)
		}
		cursor, scanned = nextCursor, nextScanned
	}
	if state, routed := f.state(op.ID), f.routed(c); state != operations.StateSucceeded || routed != op.TargetGenerationID {
		t.Fatalf("activation for %s: state=%q routed=%q, want %q and %q", op.ID, state, routed, operations.StateSucceeded, op.TargetGenerationID)
	}
}

// cloneRebuildRecords copies a seed record and its coverage without ingestion round trips.
func cloneRebuildRecords(t *testing.T, f controlFixture, version string, count int) {
	t.Helper()
	// Use the seed row as the base and expand the LATERAL result. Expanding
	// (jsonb_populate_record(...)).* in the SELECT list repeats the conversion
	// per column, and converting the seed to JSON first copies every field.
	for _, sql := range []string{
		`INSERT INTO records SELECT clone.* FROM records r CROSS JOIN generate_series(1,$3) n
		 CROSS JOIN LATERAL jsonb_populate_record(r,jsonb_build_object('id','r'||lpad(n::text,6,'0'),'record_key',n::text,'current_version_id','version_zz'||lpad(n::text,6,'0'),'desired_version_id','version_zz'||lpad(n::text,6,'0'))) clone
		 WHERE r.organization=$1 AND r.current_version_id=$2`,
		`INSERT INTO record_versions SELECT clone.* FROM record_versions v CROSS JOIN generate_series(1,$3) n
		 CROSS JOIN LATERAL jsonb_populate_record(v,jsonb_build_object('id','version_zz'||lpad(n::text,6,'0'),'record_id','r'||lpad(n::text,6,'0'),'provenance','{}'::jsonb)) clone
		 WHERE v.organization=$1 AND v.id=$2`,
		`INSERT INTO accepted_revisions SELECT clone.* FROM accepted_revisions a CROSS JOIN generate_series(1,$3) n
		 CROSS JOIN LATERAL jsonb_populate_record(a,jsonb_build_object('record_id','r'||lpad(n::text,6,'0'),'version_id','version_zz'||lpad(n::text,6,'0'))) clone
		 WHERE a.organization=$1 AND a.version_id=$2`,
		`INSERT INTO version_parts SELECT clone.* FROM version_parts p CROSS JOIN generate_series(1,$3) n
		 CROSS JOIN LATERAL jsonb_populate_record(p,jsonb_build_object('version_id','version_zz'||lpad(n::text,6,'0'))) clone
		 WHERE p.organization=$1 AND p.version_id=$2`,
		`INSERT INTO segmentations SELECT clone.* FROM segmentations s CROSS JOIN generate_series(1,$3) n
		 CROSS JOIN LATERAL jsonb_populate_record(s,jsonb_build_object('id','seg'||n,'version_id','version_zz'||lpad(n::text,6,'0'))) clone
		 WHERE s.organization=$1 AND s.version_id=$2`,
		`INSERT INTO segments SELECT clone.* FROM segments s CROSS JOIN generate_series(1,$3) n
		 CROSS JOIN LATERAL jsonb_populate_record(s,jsonb_build_object('id','segment'||n,'segmentation_id','seg'||n,'version_id','version_zz'||lpad(n::text,6,'0'))) clone
		 WHERE s.organization=$1 AND s.version_id=$2`,
		`INSERT INTO projection_coverage SELECT clone.* FROM projection_coverage p CROSS JOIN generate_series(1,$3) n
		 CROSS JOIN LATERAL jsonb_populate_record(p,jsonb_build_object('version_id','version_zz'||lpad(n::text,6,'0'),'segmentation_id','seg'||n)) clone
		 WHERE p.organization=$1 AND p.version_id=$2`,
	} {
		if _, err := f.pool.Exec(f.ctx, sql, f.org, version, count); err != nil {
			t.Fatalf("clone rebuild records: %v", err)
		}
	}
}

// rebuildStatements records the SQL a pool sends, batch members included.
type rebuildStatements struct {
	mu  sync.Mutex
	sql []string
}

func (s *rebuildStatements) record(sql string) {
	s.mu.Lock()
	s.sql = append(s.sql, sql)
	s.mu.Unlock()
}
func (s *rebuildStatements) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	s.record(d.SQL)
	return ctx
}
func (*rebuildStatements) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
func (*rebuildStatements) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	return ctx
}
func (s *rebuildStatements) TraceBatchQuery(_ context.Context, _ *pgx.Conn, d pgx.TraceBatchQueryData) {
	s.record(d.SQL)
}
func (*rebuildStatements) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

// take returns how many recorded statements contain each fragment, then resets.
func (s *rebuildStatements) take(fragments ...string) []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]int, len(fragments))
	for _, sql := range s.sql {
		for i, f := range fragments {
			if strings.Contains(sql, f) {
				out[i]++
			}
		}
	}
	s.sql = nil
	return out
}

// Owns the per-batch statement budget of rebuild bookkeeping: the validation
// scan marks every gap of a page in one statement, CoverRebuildBatch takes the
// Operation lock, inserts coverage and records progress once per batch with
// CoverRebuild's per-item results, and catalog metadata of a batch is written
// in one upsert behind one writability fence.
func TestRebuildBookkeepingUsesOneStatementPerBatch(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool := postgres.MigratedAdapterPool(t, ctx)
	if err := app.BootstrapDatabase(ctx, pool, app.Config{}.DeploymentSpaces(nil)); err != nil {
		t.Fatal(err)
	}
	f := controlFixture{t: t, ctx: ctx, pool: pool, org: "adapter-rebuild-batch", store: contentStores(pool)}
	corpusID := f.corpus("batch")
	scope := corpus.Scope{Organization: f.org, Actions: []string{"content:write"}, Corpora: []string{"*"}}
	const versions = 16
	var segs []content.Segmentation
	for i := range versions {
		segs = append(segs, rebuildSegmentation(t, ctx, f.store, scope, corpusID, fmt.Sprint(i)))
	}
	sort.Slice(segs, func(i, j int) bool { return segs[i].VersionID < segs[j].VersionID })
	prior, err := f.store.Generation(ctx, f.org, corpusID)
	if err != nil {
		t.Fatal(err)
	}
	for _, seg := range segs {
		if err = f.store.Promote(ctx, f.org, seg, prior); err != nil {
			t.Fatal(err)
		}
	}
	op := f.rebuild(corpusID, "batch")
	if _, err = f.store.BeginRebuild(ctx, f.org, op.ID); err != nil {
		t.Fatal(err)
	}
	trace := &rebuildStatements{}
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = trace
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer traced.Close()
	store := postgres.RebuildStore{Pool: traced}
	const (
		lock     = `FROM operations WHERE organization=$1 AND id=$2 FOR UPDATE`
		coverage = `INSERT INTO projection_coverage`
		progress = `UPDATE operations SET counters`
		gaps     = `UPDATE projection_rebuild_dirty_records d SET checked=true`
		metadata = `INSERT INTO projection_metadata`
		writable = `FROM unnest($2::text[]) WITH ORDINALITY k(version_id,ord)`
	)

	page, err := store.RebuildCandidates(ctx, f.org, op.ID, versions)
	if err != nil || len(page) != versions {
		t.Fatalf("candidates %+v %v", page, err)
	}
	if n := trace.take(gaps); n[0] != 1 {
		t.Fatalf("validation marked %d gaps with %d statements, want one", versions, n[0])
	}

	cover := func(segs ...content.Segmentation) []retrieval.RebuildCovered {
		items := make([]retrieval.RebuildCoverage, len(segs))
		for i, seg := range segs {
			items[i] = retrieval.RebuildCoverage{Segmentation: seg}
		}
		return store.CoverRebuildBatch(ctx, f.org, op.ID, items)
	}
	counted := func(want int) {
		t.Helper()
		read, err := f.store.Operation(ctx, f.org, op.ID)
		if err != nil || read.Counters["versions_covered"] != want {
			t.Fatalf("counters %+v %v, want %d Versions covered", read.Counters, err, want)
		}
	}
	for i, out := range cover(segs[:4]...) {
		if !out.Covered || out.Err != nil {
			t.Fatalf("item %d: %+v", i, out)
		}
	}
	if n := trace.take(lock, coverage, progress); n[0] != 1 || n[1] != 1 || n[2] != 1 {
		t.Fatalf("4 Versions took %d Operation locks, %d coverage inserts, %d progress updates; want one each", n[0], n[1], n[2])
	}
	counted(4)

	// A conflicting item gets CoverRebuild's own result; the others of its
	// batch are still covered alone, and repeated coverage is counted once.
	tampered := segs[4]
	tampered.Segments = []content.Segment{{ID: tampered.Segments[0].ID, PartKey: "body", Start: 0, End: 3, Text: "Reb"}}
	out := cover(segs[0], tampered, segs[4])
	if !out[0].Covered || out[0].Err != nil || out[1].Covered || !errors.Is(out[1].Err, content.ErrConflict) || !out[2].Covered || out[2].Err != nil {
		t.Fatalf("mixed batch %+v", out)
	}
	counted(5)
	if single, err := store.CoverRebuild(ctx, f.org, op.ID, tampered, nil); single || !errors.Is(err, content.ErrConflict) {
		t.Fatalf("CoverRebuild of the conflicting item = %v %v", single, err)
	}
	trace.take()

	// A large batch bisects around its conflicting item instead of covering
	// every item alone: of 16 items with the conflict at index 4, [0,4) and
	// [8,16) commit as halves and only [4,8) is covered item by item.
	bisected := slices.Clone(segs)
	bisected[4] = tampered
	for i, out := range cover(bisected...) {
		if i == 4 {
			if out.Covered || !errors.Is(out.Err, content.ErrConflict) {
				t.Fatalf("bisected conflicting item %+v", out)
			}
		} else if !out.Covered || out.Err != nil {
			t.Fatalf("bisected item %d: %+v", i, out)
		}
	}
	if n := trace.take(progress); n[0] != 5 {
		t.Fatalf("one conflict among %d items took %d committed transactions, want 5 from bisection", versions, n[0])
	}
	counted(versions)

	// Catalog metadata: one fenced read and one upsert. An unknown Version is
	// not writable, and a repeated Version keeps its last values.
	records := postgres.RecordStore{Pool: traced}
	items := []retrieval.VersionMetadata{{VersionID: "unknown-version", Values: map[string]any{"metadata.kind": "x"}}}
	for _, seg := range segs {
		items = append(items, retrieval.VersionMetadata{VersionID: seg.VersionID, Values: map[string]any{"metadata.kind": "first"}})
	}
	items = append(items, retrieval.VersionMetadata{VersionID: segs[0].VersionID, Values: map[string]any{"metadata.kind": "last"}})
	if err = records.SaveProjectionMetadataBatch(ctx, f.org, prior.ID, items); err != nil {
		t.Fatal(err)
	}
	if n := trace.take(writable, metadata); n[0] != 1 || n[1] != 1 {
		t.Fatalf("one metadata batch took %d fenced writability reads and %d upserts, want one each", n[0], n[1])
	}
	rows, err := pool.Query(ctx, `SELECT version_id,data->>'metadata.kind' FROM projection_metadata WHERE organization=$1 AND generation_id=$2 ORDER BY version_id`, f.org, prior.ID)
	if err != nil {
		t.Fatal(err)
	}
	saved := map[string]string{}
	for rows.Next() {
		var id, kind string
		if err = rows.Scan(&id, &kind); err != nil {
			t.Fatal(err)
		}
		saved[id] = kind
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(saved) != versions || saved[segs[0].VersionID] != "last" || saved[segs[1].VersionID] != "first" {
		t.Fatalf("saved metadata %v", saved)
	}
}

// Owns the self-poisoning and compact-coverage batching contracts of
// CoverRebuildBatch: covering Versions with embeddings runs one compact
// coverage batch and one dirty-mark statement, updates only pre-existing dirty
// rows of the calling Operation (never inserting unscanned rows for itself),
// and still marks other running rebuild Operations on the same Corpus.
func TestRebuildCoverBatchAvoidsSelfPoisoningAndBatchesCompactCoverage(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	pool := postgres.MigratedAdapterPool(t, ctx)
	if err := app.BootstrapDatabase(ctx, pool, app.Config{}.DeploymentSpaces(nil)); err != nil {
		t.Fatal(err)
	}
	f := controlFixture{t: t, ctx: ctx, pool: pool, org: "adapter-rebuild-self-poison", store: contentStores(pool)}
	corpusID := f.corpus("self-poison")
	scope := corpus.Scope{Organization: f.org, Actions: []string{"content:write"}, Corpora: []string{"*"}}
	prior, err := f.store.Generation(ctx, f.org, corpusID)
	if err != nil {
		t.Fatal(err)
	}
	var manifest []byte
	if err = pool.QueryRow(ctx, `SELECT manifest FROM vector_spaces WHERE id=$1`, prior.SpaceID).Scan(&manifest); err != nil {
		manifest = []byte(`{"fixture":true}`)
	}
	const count = 4
	items := make([]retrieval.RebuildCoverage, 0, count)
	recordIDs := make([]string, 0, count)
	for i := range count {
		seg := rebuildSegmentation(t, ctx, f.store, scope, corpusID, fmt.Sprintf("doc-%d", i))
		if err = f.store.Promote(ctx, f.org, seg, prior); err != nil {
			t.Fatal(err)
		}
		var recordID string
		if err = pool.QueryRow(ctx, `SELECT record_id FROM record_versions WHERE organization=$1 AND id=$2`, f.org, seg.VersionID).Scan(&recordID); err != nil {
			t.Fatal(err)
		}
		recordIDs = append(recordIDs, recordID)
		artifact := content.Embedding{
			ID:             "artifact-" + seg.Segments[0].ID,
			DerivationID:   "derivation-" + seg.Segments[0].ID,
			Organization:   f.org,
			CorpusID:       corpusID,
			VersionID:      seg.VersionID,
			SegmentID:      seg.Segments[0].ID,
			SegmentationID: seg.ID,
			SpaceID:        prior.SpaceID,
		}
		if err = saveFixtureEmbedding(ctx, f.store, &artifact, content.VectorSpace{ID: prior.SpaceID, Manifest: json.RawMessage(manifest)}); err != nil {
			t.Fatal(err)
		}
		if err = f.store.CommitEnrichment(ctx, f.org, seg, prior, []content.Embedding{artifact}); err != nil {
			t.Fatal(err)
		}
		items = append(items, retrieval.RebuildCoverage{Segmentation: seg, Artifacts: []content.Embedding{artifact}})
	}
	opA := f.rebuild(corpusID, "op-a")
	opB := f.rebuild(corpusID, "op-b")
	if _, err = f.store.BeginRebuild(ctx, f.org, opA.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = f.store.BeginRebuild(ctx, f.org, opB.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = f.store.RebuildCandidates(ctx, f.org, opA.ID, count); err != nil {
		t.Fatal(err)
	}
	if _, err = f.store.RebuildCandidates(ctx, f.org, opB.ID, count); err != nil {
		t.Fatal(err)
	}
	// Keep recordIDs[0] as a known checked=true gap on opA while leaving
	// recordIDs[1:] unscanned on both opA and opB.
	if _, err = pool.Exec(ctx, `DELETE FROM projection_rebuild_dirty_records WHERE organization=$1 AND operation_id=$2 AND record_id=ANY($3::text[])`, f.org, opA.ID, recordIDs[1:]); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `DELETE FROM projection_rebuild_dirty_records WHERE organization=$1 AND operation_id=$2`, f.org, opB.ID); err != nil {
		t.Fatal(err)
	}

	trace := &rebuildStatements{}
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = trace
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer traced.Close()
	store := postgres.RebuildStore{Pool: traced}

	out := store.CoverRebuildBatch(ctx, f.org, opA.ID, items)
	for i, res := range out {
		if !res.Covered || res.Err != nil {
			t.Fatalf("item %d: %+v", i, res)
		}
	}
	const (
		compactUpsert = `INSERT INTO compact_embedding_coverage`
		routingMark   = `INSERT INTO routing_dirty_records`
		projInsert    = `INSERT INTO projection_coverage`
	)
	if n := trace.take(compactUpsert, routingMark, projInsert); n[0] != 1 || n[1] != 1 || n[2] != 1 {
		t.Fatalf("4-version batch with embeddings took %d compact upserts, %d routing marks, %d projection inserts; want 1 each", n[0], n[1], n[2])
	}

	// opA must only have recordIDs[0] (flipped to checked=false) — zero
	// self-poisoned rows inserted for recordIDs[1:].
	rows, err := pool.Query(ctx, `SELECT record_id,checked FROM projection_rebuild_dirty_records WHERE organization=$1 AND operation_id=$2 ORDER BY record_id`, f.org, opA.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type dirtyRow struct {
		recordID string
		checked  bool
	}
	opADirty, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (dirtyRow, error) {
		var d dirtyRow
		return d, r.Scan(&d.recordID, &d.checked)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(opADirty) != 1 || opADirty[0].recordID != recordIDs[0] || opADirty[0].checked {
		t.Fatalf("opA dirty ledger = %+v, want only pre-existing %s with checked=false", opADirty, recordIDs[0])
	}

	// opB (another running rebuild on the same corpus) must still observe every
	// covered record as unchecked.
	opBRows, err := pool.Query(ctx, `SELECT record_id FROM projection_rebuild_dirty_records WHERE organization=$1 AND operation_id=$2 AND NOT checked ORDER BY record_id`, f.org, opB.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer opBRows.Close()
	opBDirty, err := pgx.CollectRows(opBRows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	wantOpB := slices.Clone(recordIDs)
	sort.Strings(wantOpB)
	if !slices.Equal(opBDirty, wantOpB) {
		t.Fatalf("opB unchecked dirty records = %v, want %v", opBDirty, wantOpB)
	}
	read, err := f.store.Operation(ctx, f.org, opA.ID)
	if err != nil || read.Counters["versions_covered"] != count || read.Counters["passages_covered"] != count {
		t.Fatalf("opA counters = %+v err=%v, want %d versions and %d passages", read.Counters, err, count, count)
	}
	if done, err := store.ActivateRebuild(ctx, f.org, opA.ID); err != nil || !done {
		t.Fatalf("opA activation = %v err=%v, want true", done, err)
	}
}

// Owns clean-page zero-write validation, multi-page validation progress,
// stale checked-row self-healing, bounded exclusive fence acquisition under
// concurrent shared routing lock holders, and lock-free idle polling.
func TestRebuildValidationSkipsCleanWritesAndActivatesUnderSharedLoad(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	pool := postgres.MigratedAdapterPool(t, ctx)
	if err := app.BootstrapDatabase(ctx, pool, app.Config{}.DeploymentSpaces(nil)); err != nil {
		t.Fatal(err)
	}
	f := controlFixture{t: t, ctx: ctx, pool: pool, org: "adapter-rebuild-fast-activate", store: contentStores(pool)}
	c := f.corpus("fast-activate")
	scope := corpus.Scope{Organization: f.org, Actions: []string{"content:write"}, Corpora: []string{"*"}}
	seed := rebuildSegmentation(t, ctx, f.store, scope, c, "seed")
	prior, err := f.store.Generation(ctx, f.org, c)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.store.Promote(ctx, f.org, seed, prior); err != nil {
		t.Fatal(err)
	}
	op := f.rebuild(c, "multi-page")
	if _, err = f.store.BeginRebuild(ctx, f.org, op.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = f.store.CoverRebuild(ctx, f.org, op.ID, seed, nil); err != nil {
		t.Fatal(err)
	}
	// Clone 4100 covered records (4101 total -> 3 pages of 2048).
	cloneRebuildRecords(t, f, seed.VersionID, 4100)

	trace := &rebuildStatements{}
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = trace
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer traced.Close()
	store := postgres.RebuildStore{Pool: traced}

	const (
		dirtyInsert = `INSERT INTO projection_rebuild_dirty_records`
		dirtyDelete = `DELETE FROM projection_rebuild_dirty_records`
		tryLock     = `pg_try_advisory_xact_lock`
	)

	// Call 1 scans page 1 cleanly with zero dirty-ledger INSERTs or DELETEs.
	if done, err := store.ActivateRebuild(ctx, f.org, op.ID); err != nil || done {
		t.Fatalf("first page activation = %v err=%v, want false", done, err)
	}
	if n := trace.take(dirtyInsert, dirtyDelete); n[0] != 0 || n[1] != 0 {
		t.Fatalf("clean page validation ran %d dirty inserts and %d dirty deletes, want 0", n[0], n[1])
	}

	// Inject a stale checked=true row for an already-covered record to verify
	// ActivateRebuild self-heals a concurrent CoverRebuild/scan race.
	var seedRecordID string
	if err = pool.QueryRow(ctx, `SELECT record_id FROM record_versions WHERE organization=$1 AND id=$2`, f.org, seed.VersionID).Scan(&seedRecordID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO projection_rebuild_dirty_records(organization,operation_id,record_id,version_id,checked) VALUES($1,$2,$3,$4,true)`, f.org, op.ID, seedRecordID, seed.VersionID); err != nil {
		t.Fatal(err)
	}

	// Hold projectionRoutingLock SHARED while Call 2 runs: Call 2 must finish
	// pages 2 and 3 in one call, self-heal the stale row, queue behind the
	// active shared writer, and activate as soon as the writer commits.
	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(context.Background())
	if _, err = holder.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(642003)`); err != nil {
		t.Fatal(err)
	}
	type activateOutcome struct {
		done bool
		err  error
	}
	resultCh := make(chan activateOutcome, 1)
	go func() {
		done, err := store.ActivateRebuild(ctx, f.org, op.ID)
		resultCh <- activateOutcome{done: done, err: err}
	}()
	for {
		var waiting bool
		if err = pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM pg_locks WHERE locktype='advisory' AND objid=642003 AND mode='ExclusiveLock' AND NOT granted)`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case res := <-resultCh:
			t.Fatalf("ActivateRebuild returned before waiting on active shared writer: done=%v err=%v", res.done, res.err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		default:
		}
	}
	if err = holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	res := <-resultCh
	if res.err != nil || !res.done {
		t.Fatalf("multi-page activation under shared writer = %+v, want done=true", res)
	}
	if n := trace.take(dirtyInsert); n[0] != 0 {
		t.Fatalf("multi-page clean validation inserted %d dirty rows, want 0", n[0])
	}
	if got := f.routed(c); got != op.TargetGenerationID {
		t.Fatalf("routed generation = %s, want %s", got, op.TargetGenerationID)
	}

	// Idle ClaimOperations must not touch projectionRoutingLock.
	ops := postgres.OperationStore{Pool: traced}
	trace.take()
	if _, err = ops.ClaimOperations(ctx, 5); err != nil {
		t.Fatal(err)
	}
	if n := trace.take(tryLock, dirtyDelete); n[0] != 0 || n[1] != 0 {
		t.Fatalf("idle ClaimOperations ran %d advisory try-locks and %d dirty deletes, want 0", n[0], n[1])
	}
}

// Dispatcher polling reclaims a canceled rebuild's scratch in bounded batches.
// It drains the dirty rows under a shared writer but keeps the validation row
// until the writer finishes, so an in-flight writer cannot orphan its rows.
func TestCanceledRebuildValidationCleanup(t *testing.T) {
	parallelAdapterTest(t)
	ctx := t.Context()
	pool := postgres.MigratedAdapterPool(t, ctx)
	if err := app.BootstrapDatabase(ctx, pool, app.Config{}.DeploymentSpaces(nil)); err != nil {
		t.Fatal(err)
	}
	f := controlFixture{t: t, ctx: ctx, pool: pool, org: "adapter-rebuild-cleanup", store: contentStores(pool)}
	c := f.corpus("cleanup")
	scope := corpus.Scope{Organization: f.org, Actions: []string{"content:write"}, Corpora: []string{"*"}}
	seed := rebuildSegmentation(t, ctx, f.store, scope, c, "seed")
	prior, err := f.store.Generation(ctx, f.org, c)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.store.Promote(ctx, f.org, seed, prior); err != nil {
		t.Fatal(err)
	}
	// The seed and clones make one more gap than a cleanup batch can drain.
	const cleanupBatch = 1024
	cloneRebuildRecords(t, f, seed.VersionID, cleanupBatch)
	stopped := f.rebuild(c, "cancel-validation")
	if _, err = f.store.BeginRebuild(ctx, f.org, stopped.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = f.store.RebuildCandidates(ctx, f.org, stopped.ID, 25); err != nil {
		t.Fatal(err)
	}
	if _, err = f.store.CancelOperation(ctx, f.org, stopped.ID); err != nil {
		t.Fatal(err)
	}
	if err = f.store.ConfirmCancel(ctx, f.org, stopped.ID); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	readScratch := func() (dirty, validation int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT
 (SELECT count(*) FROM projection_rebuild_dirty_records WHERE organization=$1 AND operation_id=$2),
 (SELECT count(*) FROM projection_rebuild_validation WHERE organization=$1 AND operation_id=$2)`, f.org, stopped.ID).Scan(&dirty, &validation); err != nil {
			t.Fatalf("read validation scratch for %s: %v", stopped.ID, err)
		}
		return dirty, validation
	}
	dirty, validation := readScratch()
	if dirty != cleanupBatch+1 || validation != 1 {
		t.Fatalf("scratch after canceling %s: dirty=%d validation=%d, want %d and 1", stopped.ID, dirty, validation, cleanupBatch+1)
	}
	writer, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback(context.Background())
	if _, err = writer.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(642003)`); err != nil {
		t.Fatal(err)
	}
	for dirty > 0 {
		if _, err = f.store.ClaimOperations(ctx, 25); err != nil {
			t.Fatalf("poll dispatcher with %d dirty rows for %s: %v", dirty, stopped.ID, err)
		}
		remaining, validation := readScratch()
		if removed := dirty - remaining; removed <= 0 || removed > cleanupBatch || validation != 1 {
			t.Fatalf("cleanup under shared fence for %s: dirty=%d (was %d) validation=%d, want 1 to %d removed and validation retained", stopped.ID, remaining, dirty, validation, cleanupBatch)
		}
		dirty = remaining
	}
	if err = writer.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = f.store.ClaimOperations(ctx, 25); err != nil {
		t.Fatal(err)
	}
	if dirty, validation := readScratch(); dirty != 0 || validation != 0 {
		t.Fatalf("scratch after releasing writer for %s: dirty=%d validation=%d, want 0 and 0", stopped.ID, dirty, validation)
	}
}
