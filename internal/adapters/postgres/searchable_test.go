package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Fault injection here targets the PostgreSQL atomic boundary; public journeys own end-to-end publication.
func TestBaselinePromotionRollbackAndHydrationFences(t *testing.T) {
	path := os.Getenv("QUIVR_ADAPTER_CONFIG")
	if path == "" {
		t.Skip("make verify real adapters")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		DatabaseURL string `json:"database_url"`
	}
	if err = json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	scope := corpus.Scope{Organization: "adapter-promotion", Actions: []string{"corpora:write", "content:write", "content:read", "search:query"}, Corpora: []string{"*"}}
	c, _, err := (corpus.Service{Store: postgres.Store{Pool: pool}}).Create(ctx, scope, corpus.CreateInput{Key: "promotion", Name: "Promotion"})
	if err != nil {
		t.Fatal(err)
	}
	store := contentStores(pool)
	service := content.Service{Submissions: store, Receipts: store, RecordStore: store, Versions: store, Materialization: store, Baseline: store}
	cmd := content.Command{Key: "guarded", Source: content.Source{CorpusID: c.ID, Namespace: "adapter", RecordKey: "guarded"}, Content: content.Text{Kind: "text", Text: "Atomic baseline"}}
	r, err := service.Accept(ctx, scope, cmd)
	if err != nil {
		t.Fatal(err)
	}
	work, _, err := store.Work(ctx, scope.Organization, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Publish(ctx, work, publication(content.Blob{Key: "fixture/text", SHA256: "guard-text", Size: 15}, content.Blob{Key: "fixture/manifest", SHA256: "guard-manifest", Size: 2})); err != nil {
		t.Fatal(err)
	}
	v := content.Version{ID: work.VersionID, RecordID: work.RecordID, Manifest: content.ManifestFor(cmd)}
	seg, err := wholeParts(scope.Organization, v)
	if err != nil {
		t.Fatal(err)
	}
	if err = service.SaveSegmentation(ctx, scope.Organization, v, seg); err != nil {
		t.Fatal(err)
	}
	if err = service.SaveSegmentation(ctx, scope.Organization, v, seg); err != nil {
		t.Fatal("retry changed segmentation", err)
	}
	var mask *int16
	var leadDigest string
	if err := pool.QueryRow(ctx, `SELECT modality_mask,coalesce(lead_text_sha256,'') FROM segmentations WHERE organization=$1 AND id=$2`,
		scope.Organization, seg.ID).Scan(&mask, &leadDigest); err != nil {
		t.Fatalf("read saved segmentation %s: %v", seg.ID, err)
	}
	if mask == nil || *mask != 1 {
		t.Fatalf("saved segmentation %s has modality mask %v, want text bit 1", seg.ID, mask)
	}
	if want := content.Hash([]byte(cmd.Content.Text)); leadDigest != want {
		t.Fatalf("saved segmentation %s has lead digest %q, want %q", seg.ID, leadDigest, want)
	}
	// Immutable artifact writes do not wait for unrelated journal commits.
	// The real row lock controls the slow path; a deadline bounds observation.
	journal, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Rollback(ctx)
	if _, err = journal.Exec(ctx, "SELECT 1 FROM organization_journals WHERE organization=$1 FOR UPDATE", scope.Organization); err != nil {
		t.Fatal(err)
	}
	attempt, release := context.WithTimeout(ctx, time.Second)
	err = service.SaveSegmentation(attempt, scope.Organization, v, seg)
	release()
	if err != nil {
		t.Fatal("artifact replay waited for the organization journal", err)
	}
	if err = journal.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	divergent := seg
	divergent.Recipe = "other" // Engine rejects inconsistent derivation identities.
	if err = service.SaveSegmentation(ctx, scope.Organization, v, divergent); err == nil {
		t.Fatal("invalid contribution accepted")
	}
	g, err := store.Generation(ctx, scope.Organization, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(ctx, `CREATE FUNCTION fail_fixture_promotion() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.organization='adapter-promotion' AND NEW.event_type='record.retrieval_ready' THEN RAISE EXCEPTION 'synthetic promotion interruption'; END IF; RETURN NEW; END $$; CREATE TRIGGER fail_fixture_promotion BEFORE INSERT ON change_events FOR EACH ROW EXECUTE FUNCTION fail_fixture_promotion()`)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Exec(context.Background(), "DROP TRIGGER IF EXISTS fail_fixture_promotion ON change_events; DROP FUNCTION IF EXISTS fail_fixture_promotion()")
	if err = service.Promote(ctx, scope.Organization, seg, g); err == nil {
		t.Fatal("failure injection absent")
	}
	record, err := service.Record(ctx, scope, work.RecordID)
	if err != nil || record.CurrentVersionID != "" {
		t.Fatal("partial current promotion", record, err)
	}
	var coverage int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM projection_coverage WHERE organization=$1`, scope.Organization).Scan(&coverage); err != nil || coverage != 0 {
		t.Fatal("partial readiness coverage", coverage, err)
	}
	_, err = pool.Exec(ctx, "DROP TRIGGER fail_fixture_promotion ON change_events; DROP FUNCTION fail_fixture_promotion()")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err = service.Promote(ctx, scope.Organization, seg, g); err != nil {
			t.Fatal(err)
		}
	}
	var events int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM change_events WHERE organization=$1 AND event_type='record.retrieval_ready'`, scope.Organization).Scan(&events); err != nil || events != 1 {
		t.Fatal("retry duplicated readiness fact", events, err)
	}
	candidate := content.Candidate{SegmentID: seg.Segments[0].ID, GenerationID: g.ID}
	search := retrieval.Service{Routing: store, Content: service, Projection: coverageIndex{candidate: candidate}, Ranker: coverageRanker{}}
	search.Content.Blobs = &objectMemory{objects: map[string][]byte{"fixture/text": []byte("Atomic baseline")}}
	result, err := search.Search(ctx, scope, retrieval.Request{Query: "Atomic baseline", Mode: "lexical", CorpusIDs: []string{c.ID}})
	if err != nil || len(result.Hits) != 1 || result.Hits[0].Segment.ID != candidate.SegmentID {
		t.Fatalf("search must return the promoted segment %s: %+v, %v", candidate.SegmentID, result, err)
	}
	// One batch lookup fences each candidate on its own and keeps its position.
	batch, err := store.Hydrate(ctx, scope, []content.Candidate{{SegmentID: "absent", GenerationID: g.ID}, candidate, {SegmentID: candidate.SegmentID, GenerationID: "unrouted"}})
	if err != nil || len(batch) != 1 || batch[1].Segment.ID != candidate.SegmentID || batch[1].Blob.Key != "fixture/text" {
		t.Fatalf("batch hydration = %+v, %v; want only the routed candidate, at position 1, with its blob", batch, err)
	}
	inaccessible := scope
	inaccessible.Corpora = []string{"ungranted"}
	if _, err = hydrateOne(ctx, store, inaccessible, candidate); !errors.Is(err, corpus.ErrNotFound) {
		t.Fatal("unauthorized hydration", err)
	}
	if _, err = pool.Exec(ctx, `UPDATE record_versions SET quarantined=true WHERE organization=$1 AND id=$2`, scope.Organization, work.VersionID); err != nil {
		t.Fatal(err)
	}
	if _, err = hydrateOne(ctx, store, scope, candidate); !errors.Is(err, corpus.ErrNotFound) {
		t.Fatal("quarantined candidate leaked", err)
	}
	if _, err = pool.Exec(ctx, `UPDATE record_versions SET quarantined=false WHERE organization=$1 AND id=$2`, scope.Organization, work.VersionID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO tombstones VALUES($1,$2)`, scope.Organization, work.RecordID); err != nil {
		t.Fatal(err)
	}
	if _, err = hydrateOne(ctx, store, scope, candidate); !errors.Is(err, corpus.ErrNotFound) {
		t.Fatal("tombstoned candidate leaked", err)
	}
	if err = service.Promote(ctx, scope.Organization, seg, g); err != nil {
		t.Fatal(err)
	}
	if _, err = hydrateOne(ctx, store, scope, candidate); !errors.Is(err, corpus.ErrNotFound) {
		t.Fatal("late promotion resurrected withdrawn content", err)
	}
	// Withdrawal while the baseline is running keeps that work observable until
	// late promotion settles it, without publishing a retrieval-ready Version.
	cmd.Key = "withdraw-running"
	cmd.Source.RecordKey = "withdraw-running"
	wr, err := service.Accept(ctx, scope, cmd)
	if err != nil {
		t.Fatal(err)
	}
	ww, _, err := store.Work(ctx, scope.Organization, wr.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Publish(ctx, ww, publication(content.Blob{Key: "fixture/text", SHA256: "guard-text", Size: 15}, content.Blob{Key: "fixture/manifest", SHA256: "guard-manifest", Size: 2})); err != nil {
		t.Fatal(err)
	}
	wv := content.Version{ID: ww.VersionID, RecordID: ww.RecordID, Manifest: content.ManifestFor(cmd)}
	wseg, err := wholeParts(scope.Organization, wv)
	if err != nil {
		t.Fatal(err)
	}
	if err = service.SaveSegmentation(ctx, scope.Organization, wv, wseg); err != nil {
		t.Fatal(err)
	}
	if err = service.BaselineProgress(ctx, scope.Organization, wv.ID, "running", "", false); err != nil {
		t.Fatal(err)
	}
	if _, err = service.Withdraw(ctx, scope, content.Withdrawal{Key: "withdraw-running", Source: cmd.Source}); err != nil {
		t.Fatal(err)
	}
	a, p, code, err := store.VersionStatus(ctx, scope.Organization, wv.ID)
	if err != nil || p.State != "running" || p.Phase != "baseline" || a.Searchable {
		t.Fatalf("withdrawn Version %s before completion: availability=%+v processing=%+v error=%v", wv.ID, a, p, err)
	}
	// A retry's diagnostic must also disappear once indexing completes.
	if err = service.BaselineProgress(ctx, scope.Organization, wv.ID, "retrying", "baseline_unavailable", false); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err = service.Promote(ctx, scope.Organization, wseg, g); err != nil {
			t.Fatal(err)
		}
	}
	a, p, code, err = store.VersionStatus(ctx, scope.Organization, wv.ID)
	if err != nil || p.State != "idle" || p.Phase != "" || code != "" || a.State != "materialized" || a.Current || a.Searchable {
		t.Fatalf("withdrawn Version %s after completion: availability=%+v processing=%+v code=%q error=%v; want idle without phase or diagnostic and no retrieval readiness", wv.ID, a, p, code, err)
	}
	// A terminal unsupported result must invalidate synchronized Record views atomically.
	cmd.Key = "quarantine"
	cmd.Source.RecordKey = "quarantine"
	qr, err := service.Accept(ctx, scope, cmd)
	if err != nil {
		t.Fatal(err)
	}
	qw, _, err := store.Work(ctx, scope.Organization, qr.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Publish(ctx, qw, publication(content.Blob{Key: "fixture/text", SHA256: "guard-text", Size: 15}, content.Blob{Key: "fixture/manifest", SHA256: "guard-manifest", Size: 2})); err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(ctx, `CREATE FUNCTION fail_fixture_quarantine() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.organization='adapter-promotion' AND NEW.event_type='record.quarantined' THEN RAISE EXCEPTION 'synthetic quarantine interruption'; END IF; RETURN NEW; END $$; CREATE TRIGGER fail_fixture_quarantine BEFORE INSERT ON change_events FOR EACH ROW EXECUTE FUNCTION fail_fixture_quarantine()`)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Exec(context.Background(), "DROP TRIGGER IF EXISTS fail_fixture_quarantine ON change_events; DROP FUNCTION IF EXISTS fail_fixture_quarantine()")
	if err = service.BaselineProgress(ctx, scope.Organization, qw.VersionID, "blocked", "short_text_limit", true); err == nil {
		t.Fatal("quarantine event failure not atomic")
	}
	a, _, _, err = store.VersionStatus(ctx, scope.Organization, qw.VersionID)
	if err != nil || a.State == "quarantined" {
		t.Fatal("quarantine committed without invalidation", a, err)
	}
	_, err = pool.Exec(ctx, "DROP TRIGGER fail_fixture_quarantine ON change_events; DROP FUNCTION fail_fixture_quarantine()")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err = service.BaselineProgress(ctx, scope.Organization, qw.VersionID, "blocked", "short_text_limit", true); err != nil {
			t.Fatal(err)
		}
	}
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM change_events WHERE organization=$1 AND event_type='record.quarantined'`, scope.Organization).Scan(&events); err != nil || events != 1 {
		t.Fatal("quarantine event duplicated or absent", events, err)
	}
	a, _, _, err = store.VersionStatus(ctx, scope.Organization, qw.VersionID)
	if err != nil || a.State != "quarantined" {
		t.Fatal("quarantine missing", a, err)
	}

}

// wholeParts is a plugin segmentation with one segment per text Part.
func wholeParts(org string, v content.Version) (content.Segmentation, error) {
	var in []content.SegmentInput
	for _, p := range v.Manifest.Parts {
		if p.Content.Kind == "text" && p.Content.Text != "" {
			in = append(in, content.SegmentInput{PartKey: p.Key, End: len([]rune(p.Content.Text))})
		}
	}
	return content.PluginSegmentation(org, v, "plugin:adapter.fixture@1", json.RawMessage(`{"plugin_id":"adapter.fixture"}`), in)
}

// hydrateOne looks one candidate up; it is corpus.ErrNotFound when fenced.
func hydrateOne(ctx context.Context, store fixtureContentStores, scope corpus.Scope, c content.Candidate) (content.Hydrated, error) {
	found, err := store.Hydrate(ctx, scope, []content.Candidate{c})
	if err != nil {
		return content.Hydrated{}, err
	}
	still, err := store.RecheckHydration(ctx, scope, []content.Candidate{c})
	if err != nil {
		return content.Hydrated{}, err
	}
	if still[0] != (len(found) == 1) {
		return content.Hydrated{}, errors.New("hydration and its serving fence disagree")
	}
	l, ok := found[0]
	if !ok {
		return content.Hydrated{}, corpus.ErrNotFound
	}
	return l.Hydrated, nil
}

type hydrationPlan struct {
	Relation         string          `json:"Relation Name"`
	SharedHitBlocks  int             `json:"Shared Hit Blocks"`
	SharedReadBlocks int             `json:"Shared Read Blocks"`
	LocalHitBlocks   int             `json:"Local Hit Blocks"`
	LocalReadBlocks  int             `json:"Local Read Blocks"`
	Plans            []hydrationPlan `json:"Plans"`
}

func (p hydrationPlan) pages() int {
	return p.SharedHitBlocks + p.SharedReadBlocks + p.LocalHitBlocks + p.LocalReadBlocks
}

func (p hydrationPlan) relationPages(relation string) int {
	if p.Relation == relation {
		return p.pages()
	}
	pages := 0
	for _, child := range p.Plans {
		pages += child.relationPages(relation)
	}
	return pages
}

// TestHydrationCostFollowsTheBatch owns hydration's cost (THE-875): a batch
// uses two statements and bounded page work for 50 hits, regardless of
// Organization size,
// even while the planner's statistics do not count the Organization yet, as
// on a new deployment or while a backfill grows it. PostgreSQL reports the
// pages each lookup reads through auto_explain on the store's own connection.
func TestHydrationCostFollowsTheBatch(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool := adapterPool(t, ctx)
	org := "adapter-hydration-cost-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	scope := corpus.Scope{Organization: org, Actions: []string{"corpora:write", "content:write", "content:read", "search:query"}, Corpora: []string{"*"}}
	c, _, err := (corpus.Service{Store: postgres.Store{Pool: pool}}).Create(ctx, scope, corpus.CreateInput{Key: "cost", Name: "Cost"})
	if err != nil {
		t.Fatal(err)
	}
	store := contentStores(pool)
	service := content.Service{Submissions: store, Receipts: store, RecordStore: store, Versions: store, Materialization: store, Baseline: store, Blobs: store.objects}
	g, err := store.Generation(ctx, org, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Model a current plugin-routed generation, where hydration must check the
	// accepted source and rollback-gap fence as well as the immutable keys.
	generationID := "hydration-" + org
	_, err = pool.Exec(ctx, `INSERT INTO projection_generations(id,collection,profile_version,space_id,organization,corpus_id,spaces,spaces_projected,ingestion_routing,coverage_routed)
 SELECT $1,collection,profile_version,space_id,$2,$3,spaces,spaces_projected,'{"default":"adapter.fixture"}'::jsonb,true FROM projection_generations WHERE id=$4`, generationID, org, c.ID, g.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(ctx, `INSERT INTO corpus_projection_routes(organization,corpus_id,generation_id) VALUES($1,$2,$3)`, org, c.ID, generationID)
	if err != nil {
		t.Fatal(err)
	}
	g.ID = generationID
	var batch []content.Candidate
	var versions []string
	for i := range 150 {
		key := "record-" + strconv.Itoa(i)
		cmd := content.Command{Key: key, Source: content.Source{CorpusID: c.ID, Namespace: "adapter", RecordKey: key}, Content: content.Text{Kind: "text", Text: "Cost of " + key}}
		r, err := service.Accept(ctx, scope, cmd)
		if err != nil {
			t.Fatal(err)
		}
		work, _, err := store.Work(ctx, org, r.ID)
		if err != nil {
			t.Fatal(err)
		}
		blob, err := store.objects.Put(ctx, org, []byte(cmd.Content.Text))
		if err != nil {
			t.Fatal(err)
		}
		if err = store.Publish(ctx, work, publication(blob, content.Blob{Key: "fixture/manifest-" + key, SHA256: "manifest-" + key, Size: 2})); err != nil {
			t.Fatal(err)
		}
		v := content.Version{ID: work.VersionID, RecordID: work.RecordID, Manifest: content.ManifestFor(cmd)}
		seg, err := wholeParts(org, v)
		if err != nil {
			t.Fatal(err)
		}
		if err = service.SaveSegmentation(ctx, org, v, seg); err != nil {
			t.Fatal(err)
		}
		if err = service.Promote(ctx, org, seg, g); err != nil {
			t.Fatal(err)
		}
		if i%3 == 0 {
			batch = append(batch, content.Candidate{SegmentID: seg.Segments[0].ID, GenerationID: g.ID})
			versions = append(versions, work.VersionID)
		}
	}
	// Give media to the two smallest Version IDs so each miss encounters
	// the same later Version's group.
	sortedVersions := slices.Clone(versions)
	slices.Sort(sortedVersions)
	preferred, fallback := sortedVersions[0], sortedVersions[1]
	mediaParts := map[string]string{preferred: "body", fallback: "a-image"}
	hotTables := []string{"segments", "segmentations", "record_versions", "records", "version_parts", "content_blobs", "projection_coverage", "corpora", "corpus_projection_routes", "accepted_revisions", "tombstones", "routing_coverage_gaps"}
	cfg := pool.Config().Copy()
	cfg.MaxConns = 1
	var plans []string
	cfg.ConnConfig.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) { plans = append(plans, n.Message) }
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		// A private copy of the hot tables gives every run genuinely empty
		// statistics, independent of test order and autovacuum on public tables.
		// LIKE retains the real indexes; no production hook or global tuning.
		for _, table := range hotTables {
			if _, err := conn.Exec(ctx, "CREATE TEMP TABLE "+table+" (LIKE public."+table+" INCLUDING ALL); ANALYZE "+table); err != nil {
				return err
			}
			if _, err := conn.Exec(ctx, "INSERT INTO pg_temp."+table+" SELECT * FROM public."+table+" WHERE organization=$1", org); err != nil {
				return err
			}
		}
		// Import unrelated media before the first ANALYZE, including one
		// Version with many Parts after the candidates in key order. A
		// candidate without media must not read the neighboring group.
		if _, err := conn.Exec(ctx, "CREATE TEMP TABLE version_blob_parts (LIKE public.version_blob_parts INCLUDING ALL)"); err != nil {
			return err
		}
		if _, err := conn.Exec(ctx, `INSERT INTO version_blob_parts(organization,version_id,part_key,blob_id,role,media_type,byte_length,sha256)
 SELECT $1,CASE WHEN n%2=1 THEN 'zz-neighbor' ELSE 'other-'||md5(n::text) END,
   'image-'||md5(n::text),md5((n*13)::text),'image','image/jpeg',10,'img'
 FROM generate_series(1,155) n
 UNION ALL SELECT $1,p.version_id,p.part_key,p.version_id||'-'||p.part_key,'source',p.media_type,10,'img'
 FROM (VALUES ($2,'body','IMAGE/PNG'),($2,'a-image','image/jpeg'),
              ($3,'a-image','image/png'),($3,'z-image','image/webp'),($3,'body','application/pdf')) p(version_id,part_key,media_type)`, org, preferred, fallback); err != nil {
			return err
		}
		_, err := conn.Exec(ctx, `LOAD 'auto_explain'; SET auto_explain.log_min_duration=0; SET auto_explain.log_analyze=on; SET auto_explain.log_buffers=on; SET auto_explain.log_format=json; SET auto_explain.log_level=notice`)
		return err
	}
	explained, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer explained.Close()
	// Cover the automatic custom-to-generic decision, then explicitly force
	// both choices. Repeat with current statistics so ANALYZE cannot regress it.
	for _, statistics := range []string{"empty", "analyzed"} {
		if statistics == "analyzed" {
			if _, err = explained.Exec(ctx, "ANALYZE version_blob_parts, "+strings.Join(hotTables, ", ")); err != nil {
				t.Fatal(err)
			}
		}
		for _, mode := range []string{"auto", "force_custom_plan", "force_generic_plan"} {
			if _, err = explained.Exec(ctx, "SET plan_cache_mode="+mode); err != nil {
				t.Fatal(err)
			}
			for run := range 7 {
				plans = nil
				reader := content.Service{Baseline: postgres.ProjectionStore{Pool: explained}, Blobs: store.objects}
				found, err := reader.Hydrate(ctx, scope, batch)
				if err != nil || len(found) != len(batch) {
					t.Fatalf("%s/%s run %d: hydrated %d of %d candidates, %v", statistics, mode, run, len(found), len(batch), err)
				}
				for i, candidate := range batch {
					h, exists := found[i]
					if !exists || h.Segment.ID != candidate.SegmentID {
						t.Fatalf("candidate %d (%s) hydrated as %s", i, candidate.SegmentID, h.Segment.ID)
					}
					if want := mediaParts[versions[i]]; (want == "" && h.Media != nil) || (want != "" && (h.Media == nil || h.Media.PartKey != want)) {
						t.Fatalf("candidate %d (%s) media = %+v, want part %q", i, candidate.SegmentID, h.Media, want)
					}
				}
				if len(plans) != 2 {
					t.Fatalf("%s/%s run %d: %d statements reported, want one metadata lookup and one serving fence", statistics, mode, run, len(plans))
				}
				pages, mediaPages := 0, 0
				for _, raw := range plans {
					var plan struct{ Plan hydrationPlan }
					if err = json.Unmarshal([]byte(raw[strings.Index(raw, "{"):]), &plan); err != nil {
						t.Fatal(err)
					}
					pages += plan.Plan.pages()
					mediaPages += plan.Plan.relationPages("version_blob_parts")
				}
				if run == 0 || run == 6 {
					t.Logf("%s/%s run %d: %d statements, %d pages (%d media) for %d hits", statistics, mode, run, len(plans), pages, mediaPages, len(found))
				}
				if mediaPages > 5*len(batch) {
					t.Fatalf("%s/%s run %d: media lookup touched %d pages for %d hits, want at most %d", statistics, mode, run, mediaPages, len(batch), 5*len(batch))
				}
				if pages > 44*len(batch) {
					t.Fatalf("%s/%s run %d: hydrating %d candidates touched %d pages, want at most %d; plans: %v", statistics, mode, run, len(batch), pages, 44*len(batch), plans)
				}
			}
		}
	}
	// Packed multi-part segments must resolve their source_ranges in the same
	// hydrateSQL round-trip (two statements total: one lookup + one fence).
	packedCmd := content.Command{
		Key:    "packed-record",
		Source: content.Source{CorpusID: c.ID, Namespace: "adapter", RecordKey: "packed-record"},
		Content: content.Text{
			Kind: "manifest",
		},
		Manifest: &content.Manifest{
			Kind: "manifest",
			Parts: []content.Part{
				{Key: "p1", Role: "body", Content: content.Text{Kind: "text", Text: "één 🌌"}},
				{Key: "p2", Role: "body", Content: content.Text{Kind: "text", Text: "second paragraph"}},
				{Key: "p3", Role: "body", Content: content.Text{Kind: "text", Text: "第二段"}},
			},
		},
	}
	pr, err := service.Accept(ctx, scope, packedCmd)
	if err != nil {
		t.Fatal(err)
	}
	pw, _, err := store.Work(ctx, org, pr.ID)
	if err != nil {
		t.Fatal(err)
	}
	var partBlobs []content.PartBlob
	var ranges []content.SourceRange
	for _, p := range packedCmd.Manifest.Parts {
		blob, err := store.objects.Put(ctx, org, []byte(p.Content.Text))
		if err != nil {
			t.Fatal(err)
		}
		partBlobs = append(partBlobs, content.PartBlob{Key: p.Key, Role: p.Role, Blob: blob})
		ranges = append(ranges, content.SourceRange{PartKey: p.Key, Start: 0, End: len([]rune(p.Content.Text))})
	}
	manifestJSON, err := json.Marshal(packedCmd.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	manifestBlob, err := store.objects.Put(ctx, org, manifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Publish(ctx, pw, content.Publication{Normalized: partBlobs[0].Blob, Manifest: manifestBlob, Parts: partBlobs}); err != nil {
		t.Fatal(err)
	}
	pv := content.Version{ID: pw.VersionID, RecordID: pw.RecordID, Manifest: *packedCmd.Manifest}
	pseg, err := content.PluginSegmentation(org, pv, "plugin:adapter.fixture@1", json.RawMessage(`{"plugin_id":"adapter.fixture"}`), []content.SegmentInput{{
		PartKey:         ranges[0].PartKey,
		Start:           ranges[0].Start,
		End:             ranges[0].End,
		SourceRanges:    ranges,
		SourceSeparator: "\n\n",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err = service.SaveSegmentation(ctx, org, pv, pseg); err != nil {
		t.Fatal(err)
	}
	if err = service.Promote(ctx, org, pseg, g); err != nil {
		t.Fatal(err)
	}
	// Copy the new packed rows into pg_temp so auto_explain observes the merged SQL.
	for _, table := range []string{"segments", "segmentations", "record_versions", "records", "version_parts", "content_blobs", "projection_coverage", "accepted_revisions"} {
		if _, err := explained.Exec(ctx, "TRUNCATE pg_temp."+table); err != nil {
			t.Fatal(err)
		}
		if _, err := explained.Exec(ctx, "INSERT INTO pg_temp."+table+" SELECT * FROM public."+table+" WHERE organization=$1", org); err != nil {
			t.Fatal(err)
		}
	}
	plans = nil
	packedCandidate := content.Candidate{SegmentID: pseg.Segments[0].ID, GenerationID: g.ID}
	packedReader := content.Service{Baseline: postgres.ProjectionStore{Pool: explained}, Blobs: store.objects, BlobCache: content.NewHydrationBlobCache(1 << 20)}
	packedGot, err := packedReader.Hydrate(ctx, scope, []content.Candidate{packedCandidate})
	if err != nil || len(packedGot) != 1 {
		t.Fatalf("packed hydrate = %+v, %v", packedGot, err)
	}
	wantPacked := "één 🌌\n\nsecond paragraph\n\n第二段"
	if packedGot[0].Segment.Text != wantPacked || len(packedGot[0].Segment.SourceExcerpts) != 3 {
		t.Fatalf("packed segment = %+v; want text %q with 3 source excerpts", packedGot[0].Segment, wantPacked)
	}
	if len(plans) != 2 {
		t.Fatalf("packed hydration reported %d statements, want 2 (merged lookup + serving fence)", len(plans))
	}
	ungranted := scope
	ungranted.Corpora = []string{"other-corpus"}
	if denied, err := packedReader.Hydrate(ctx, ungranted, []content.Candidate{packedCandidate}); err != nil || len(denied) != 0 {
		t.Fatalf("ungranted packed hydrate = %+v, %v; want empty", denied, err)
	}
}
