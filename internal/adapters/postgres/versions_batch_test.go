package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
	"github.com/jackc/pgx/v5/pgxpool"
)

// diverseVersions seeds canonical Versions and moves them through every
// branch Version's availability, processing and diagnostics take: withdrawn,
// baseline running, enrichment blocked with and without a stored reason,
// enrichment awaiting a rebuild, quarantined with and without a structured
// reason, failed evaluations, and a recorded normalizer conflict.
func diverseVersions(t *testing.T, ctx context.Context, pool *pgxpool.Pool) canonicalFixture {
	t.Helper()
	f := seedCanonicalVersions(t, ctx, pool, 9)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	v := func(i int) string { return f.versions[i].ID }
	scope := corpus.Scope{Organization: f.org, Actions: []string{"content:write"}, Corpora: []string{"*"}}
	if _, err := f.service.Withdraw(ctx, scope, content.Withdrawal{Key: "withdraw-r0", Source: content.Source{CorpusID: f.corpusID, Namespace: "example", RecordKey: "r0"}}); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE record_versions SET processing='running' WHERE organization=$1 AND id=$2`, f.org, v(1))
	exec(`UPDATE record_versions SET baseline_ready=true,processing='idle',enrichment_state='blocked',enrichment_error='enrichment_failed',enrichment_reason='{"code":"enrichment_failed","message":"The enricher refused the Version."}' WHERE organization=$1 AND id=$2`, f.org, v(2))
	exec(`UPDATE record_versions SET baseline_ready=true,processing='idle',enrichment_state='blocked',enrichment_error=$3 WHERE organization=$1 AND id=$2`, f.org, v(3), content.CodeRebuildRequired)
	exec(`UPDATE record_versions SET quarantined=true,processing='blocked',error_code='short_text_limit' WHERE organization=$1 AND id=$2`, f.org, v(4))
	exec(`UPDATE record_versions SET quarantined=true,processing='blocked',error_code='unsupported',quarantine='{"code":"unsafe_content","message":"Withheld."}' WHERE organization=$1 AND id=$2`, f.org, v(5))
	exec(`UPDATE record_versions SET baseline_ready=true,processing='idle',enrichment_state='idle' WHERE organization=$1 AND id=$2`, f.org, v(6))

	// Two failed evaluations, inserted out of plugin order.
	var generation string
	if err := pool.QueryRow(ctx, `SELECT id FROM projection_generations ORDER BY id LIMIT 1`).Scan(&generation); err != nil {
		t.Fatal(err)
	}
	plan := "plan-" + f.org
	exec(`INSERT INTO pipeline_plans(id) VALUES($1)`, plan)
	for _, plugin := range []string{"zeta.evaluator", "alpha.evaluator"} {
		registration := plugin + "-" + f.org
		exec(`INSERT INTO plugin_registrations(id,plugin_id,version,endpoint,manifest_digest,contributions,roles,state) VALUES($1,$2,'1','http://example.invalid','example','{}','{}','active')`, registration, plugin)
		exec(`INSERT INTO ingestion_evaluations(organization,id,record_id,version_id,generation_id,plugin_id,registration_id,plan_id,spaces,state,diagnostic,work_queue)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,'{}','failed',$9,'live')`, f.org, "evaluation-"+plugin, f.versions[6].RecordID, v(6), generation, plugin, registration, plan, fmt.Sprintf(`{"code":"evaluation_failed","message":"%s failed."}`, plugin))
	}

	// A recorded normalization, then a conflicting later one.
	normalizer := postgres.NormalizationStore{Pool: pool}
	n := content.Normalized{Manifest: content.Blob{Key: "manifest", SHA256: "digest", Size: 1}, Provenance: content.Normalization{PluginID: "example.normalize", PluginVersion: "1.0.0", InvocationID: "call", IdempotencyKey: plugins.NormalizerKey("plan-1", "normalizer", f.org, v(7), "input")}}
	if _, err := normalizer.SaveNormalized(ctx, f.org, v(7), n); err != nil {
		t.Fatal(err)
	}
	if err := normalizer.RecordConflict(ctx, f.org, v(7), content.NormalizationConflict{InvocationID: "later-call", ManifestSHA256: "different"}); err != nil {
		t.Fatal(err)
	}
	return f
}

// VersionsByID reads each Version exactly as Version reads it, under every
// visibility, in at most three statements whatever the number of Versions. Versions
// that are absent, not of their named Record, or invisible are omitted.
func TestVersionsByIDMatchesVersion(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	pool, statements := countedPool(t, ctx)
	f := diverseVersions(t, ctx, pool)
	var refs []content.VersionRef
	for _, v := range f.versions {
		refs = append(refs, content.VersionRef{RecordID: v.RecordID, ID: v.ID})
	}
	refs = append(refs,
		refs[3], // duplicate
		content.VersionRef{RecordID: f.versions[0].RecordID, ID: f.versions[3].ID}, // another Record's Version
		content.VersionRef{RecordID: f.versions[0].RecordID, ID: "unknown-version"},
	)
	branches := map[string]bool{}
	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{"unrestricted", ctx},
		{"principal", visibility.WithPrincipals(ctx, []string{"group:even"})},
		{"no principal", visibility.WithPrincipals(ctx, []string{"group:odd"})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := statements.n.Load()
			acquires := pool.Stat().AcquireCount()
			got, err := f.stores.VersionsByID(tc.ctx, f.org, refs)
			if err != nil {
				t.Fatal(err)
			}
			if n := statements.n.Load() - before; n != 3 {
				t.Fatalf("VersionsByID sent %d statements, want 3", n)
			}
			if n := pool.Stat().AcquireCount() - acquires; n != 1 {
				t.Fatalf("VersionsByID acquired %d connections, want 1", n)
			}
			seen := 0
			for _, ref := range refs {
				want, err := f.stores.Version(tc.ctx, f.org, ref.RecordID, ref.ID)
				read, found := got[ref]
				v := read.Version
				if errors.Is(err, corpus.ErrNotFound) {
					if found {
						t.Fatalf("%v: VersionsByID found a Version Version reports absent", ref)
					}
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				if !found || read.Err != nil || !reflect.DeepEqual(v, want) {
					t.Fatalf("%v:\n got %+v (found %v)\nwant %+v", ref, v, found, want)
				}
				seen++
				branches[fmt.Sprintf("%s/%s/%s/%d", want.Availability.State, want.Processing.State, want.Processing.Phase, len(want.Diagnostics))] = true
			}
			if len(got) > seen {
				t.Fatalf("VersionsByID returned %d Versions, Version reads %d", len(got), seen)
			}
		})
	}
	got, err := f.stores.VersionsByID(ctx, f.org, refs)
	if err != nil {
		t.Fatal(err)
	}
	evaluated, conflicted := got[refs[6]].Version.Diagnostics, got[refs[7]].Version.Diagnostics
	if len(evaluated) != 2 || evaluated[0].Message != "alpha.evaluator failed." || evaluated[1].Message != "zeta.evaluator failed." {
		t.Fatalf("evaluation diagnostics %+v, want both failures in plugin order", evaluated)
	}
	if len(conflicted) != 1 || conflicted[0].Code != content.CodeNormalizerConflict {
		t.Fatalf("normalization diagnostics %+v, want the recorded conflict", conflicted)
	}
	if q := got[refs[5]].Version.Diagnostics; len(q) != 1 || q[0].Code != "unsafe_content" {
		t.Fatalf("quarantine diagnostics %+v, want the structured reason", q)
	}
	// The fixture reaches the distinct branches it seeds.
	if len(branches) < 7 {
		t.Fatalf("fixture covers %d status/diagnostic shapes, want at least 7: %v", len(branches), branches)
	}
	if got, err := f.stores.VersionsByID(ctx, f.org, nil); err != nil || len(got) != 0 {
		t.Fatalf("no refs: %v %v", got, err)
	}
}

// RecordsByID reads each Record exactly as Record reads it, in one statement,
// omitting absent and invisible Records.
func TestRecordsByIDMatchesRecord(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	pool, statements := countedPool(t, ctx)
	f := diverseVersions(t, ctx, pool)
	ids := []string{"unknown-record"}
	for _, v := range f.versions {
		ids = append(ids, v.RecordID)
	}
	for _, rctx := range []context.Context{ctx, visibility.WithPrincipals(ctx, []string{"group:even"}), visibility.WithPrincipals(ctx, []string{"group:odd"})} {
		before := statements.n.Load()
		got, err := f.stores.RecordsByID(rctx, f.org, ids)
		if err != nil {
			t.Fatal(err)
		}
		if n := statements.n.Load() - before; n != 1 {
			t.Fatalf("RecordsByID sent %d statements, want 1", n)
		}
		for _, id := range ids {
			want, err := f.stores.Record(rctx, f.org, id)
			r, found := got[id]
			if errors.Is(err, corpus.ErrNotFound) {
				if found {
					t.Fatalf("%s: RecordsByID found a Record Record reports absent", id)
				}
				continue
			}
			if err != nil || !found || !reflect.DeepEqual(r, want) {
				t.Fatalf("%s:\n got %+v (found %v)\nwant %+v (%v)", id, r, found, want, err)
			}
		}
	}
}

// Lookup over the PostgreSQL stores answers every entry as Record and Version
// answer it, with a constant number of statements for the whole lookup.
func TestLookupMatchesSingleReads(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	pool, statements := countedPool(t, ctx)
	f := diverseVersions(t, ctx, pool)
	service := f.service
	service.Corpora = postgres.Store{Pool: pool}
	service.Relations = f.stores.RecordStore
	service.BlobCache = content.NewHydrationBlobCache(content.DefaultHydrationBlobCacheBytes)
	entries := []content.LookupEntry{{RecordID: "unknown-record", VersionID: f.versions[1].ID}, {RecordID: f.versions[1].RecordID}}
	for _, v := range f.versions {
		entries = append(entries, content.LookupEntry{RecordID: v.RecordID, VersionID: v.ID})
	}
	entries = append(entries, content.LookupEntry{RecordID: f.versions[0].RecordID, VersionID: f.versions[3].ID})
	for _, tc := range []struct {
		name  string
		scope corpus.Scope
		ctx   context.Context
	}{
		{"unrestricted", corpus.Scope{Organization: f.org, Actions: []string{"content:read"}, Corpora: []string{"*"}}, ctx},
		{"principal", corpus.Scope{Organization: f.org, Actions: []string{"content:read"}, Corpora: []string{f.corpusID}}, visibility.WithPrincipals(ctx, []string{"group:even"})},
		{"no principal", corpus.Scope{Organization: f.org, Actions: []string{"content:read"}, Corpora: []string{f.corpusID}}, visibility.WithPrincipals(ctx, []string{"group:odd"})},
		{"other corpus", corpus.Scope{Organization: f.org, Actions: []string{"content:read"}, Corpora: []string{"another-corpus"}}, ctx},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := statements.n.Load()
			got := service.Lookup(tc.ctx, tc.scope, entries)
			// The Record statement also returns Corpus visibility.
			if n := statements.n.Load() - before; n > 4 {
				t.Fatalf("Lookup of %d entries sent %d statements, want at most 4", len(entries), n)
			}
			for i, e := range entries {
				record, err := service.Record(tc.ctx, tc.scope, e.RecordID)
				want := content.LookupResult{Record: record, Err: err}
				if err == nil && e.VersionID != "" {
					v, err := service.Version(tc.ctx, tc.scope, e.RecordID, e.VersionID)
					if err != nil {
						want = content.LookupResult{Err: err}
					} else {
						want.Version = &v
					}
				}
				if !reflect.DeepEqual(got[i], want) {
					t.Fatalf("entry %d %+v:\n got %+v\nwant %+v", i, e, got[i], want)
				}
			}
		})
	}
	if _, err := pool.Exec(ctx, "UPDATE corpora SET archived=true WHERE organization=$1 AND id=$2", f.org, f.corpusID); err != nil {
		t.Fatal(err)
	}
	service.BlobCache = content.NewHydrationBlobCache(content.DefaultHydrationBlobCacheBytes)
	before := f.objects.reads.Load()
	scope := corpus.Scope{Organization: f.org, Actions: []string{"content:read"}, Corpora: []string{f.corpusID}}
	for i, got := range service.Lookup(ctx, scope, entries) {
		if !errors.Is(got.Err, corpus.ErrNotFound) || got.Record.ID != "" || got.Version != nil {
			t.Fatalf("archived entry %d leaked content: %+v", i, got)
		}
	}
	if n := f.objects.reads.Load() - before; n != 0 {
		t.Fatalf("archived lookup made %d Blob reads", n)
	}

}

// unbatchedRecords and unbatchedVersions hide the batched reads, as a store
// without them would.
type unbatchedRecords struct{ content.RecordReader }
type unbatchedVersions struct{ content.VersionReader }

// BenchmarkLookup50 looks up 50 Records with their Version on PostgreSQL
// through per-entry reads and through batched reads, Blobs in memory, and
// reports the statements each lookup sends.
func BenchmarkLookup50(b *testing.B) {
	ctx := context.Background()
	pool, statements := countedPool(b, ctx)
	f := seedCanonicalVersions(b, ctx, pool, 50)
	entries := make([]content.LookupEntry, len(f.versions))
	for i, v := range f.versions {
		entries[i] = content.LookupEntry{RecordID: v.RecordID, VersionID: v.ID}
	}
	scope := corpus.Scope{Organization: f.org, Actions: []string{"content:read"}, Corpora: []string{f.corpusID}}
	batched := f.service
	batched.Corpora, batched.Relations = postgres.Store{Pool: pool}, f.stores.RecordStore
	single := batched
	single.RecordStore, single.Versions = unbatchedRecords{f.stores.RecordStore}, unbatchedVersions{f.stores.VersionStore}
	for _, tc := range []struct {
		name string
		svc  content.Service
	}{{"single", single}, {"batched", batched}} {
		b.Run(tc.name, func(b *testing.B) {
			before := statements.n.Load()
			for b.Loop() {
				for i, r := range tc.svc.Lookup(ctx, scope, entries) {
					if r.Err != nil || r.Version == nil {
						b.Fatalf("entry %d: %+v", i, r)
					}
				}
			}
			b.ReportMetric(float64(statements.n.Load()-before)/float64(b.N), "statements/op")
		})
	}
}

// A Version whose stored JSON does not decode fails alone, with the error
// Version fails with; the other Versions of the batch are still read.
func TestVersionsByIDIsolatesUndecodableVersions(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	pool, _ := countedPool(t, ctx)
	f := diverseVersions(t, ctx, pool)
	if _, err := pool.Exec(ctx, `UPDATE record_versions SET provenance='"not an object"' WHERE organization=$1 AND id=$2`, f.org, f.versions[1].ID); err != nil {
		t.Fatal(err)
	}
	var refs []content.VersionRef
	for _, v := range f.versions {
		refs = append(refs, content.VersionRef{RecordID: v.RecordID, ID: v.ID})
	}
	got, err := f.stores.VersionsByID(ctx, f.org, refs)
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range refs {
		want, wantErr := f.stores.Version(ctx, f.org, ref.RecordID, ref.ID)
		read := got[ref]
		if (wantErr == nil) != (read.Err == nil) || wantErr != nil && wantErr.Error() != read.Err.Error() {
			t.Fatalf("%v: error %v, want %v", ref, read.Err, wantErr)
		}
		if wantErr == nil && !reflect.DeepEqual(read.Version, want) {
			t.Fatalf("%v:\n got %+v\nwant %+v", ref, read.Version, want)
		}
	}
	if got[refs[1]].Err == nil {
		t.Fatal("the undecodable Version read without error")
	}
}

func TestAuthorizeAndRouteMatchesSingleReads(t *testing.T) {
	parallelAdapterTest(t)
	ctx := t.Context()
	pool, statements := countedPool(t, ctx)
	f := seedCanonicalVersions(t, ctx, pool, 1)
	scope := corpus.Scope{Organization: f.org, Actions: []string{"corpora:write"}, Corpora: []string{"*"}}
	corpora := corpus.Service{Store: postgres.Store{Pool: pool}}
	router := postgres.ProjectionStore{Pool: pool}

	other, _, err := corpora.Create(ctx, scope, corpus.CreateInput{Key: "other", Name: "Other"})
	if err != nil {
		t.Fatal(err)
	}
	pinned := "route-" + f.org
	if _, err := pool.Exec(ctx, `INSERT INTO projection_generations(id,collection,profile_version)
 VALUES($1,'pinned-collection','fixture-profile')`, pinned); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO corpus_projection_routes(organization,corpus_id,generation_id)
 VALUES($1,$2,$3)`, f.org, other.ID, pinned); err != nil {
		t.Fatal(err)
	}
	ids := []string{other.ID, f.corpusID}
	before, acquires := statements.n.Load(), pool.Stat().AcquireCount()
	got, routeErrs, err := router.AuthorizeAndRoute(ctx, scope, ids)
	if err != nil || len(got) != len(ids) || len(routeErrs) != len(ids) {
		t.Fatalf("batch routing returned %d generations, %v route errors and %v", len(got), routeErrs, err)
	}
	if statements.n.Load()-before != 1 || pool.Stat().AcquireCount()-acquires != 1 {
		t.Fatalf("routing sent %d statements with %d acquisitions", statements.n.Load()-before, pool.Stat().AcquireCount()-acquires)
	}
	if got[0].ID != pinned || got[1].ID == pinned {
		t.Fatalf("want the pinned generation only for the first Corpus, got %+v", got)
	}
	for i, id := range ids {
		want, err := router.Generation(ctx, f.org, id)
		if err != nil || routeErrs[i] != nil || want.ID == "" || !reflect.DeepEqual(got[i], want) {
			t.Fatalf("route %s: got %+v (%v), want %+v (%v)", id, got[i], routeErrs[i], want, err)
		}
	}
	if _, err = pool.Exec(ctx, "UPDATE corpora SET archived=true WHERE organization=$1 AND id=$2", f.org, other.ID); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		ids  []string
		want error
	}{
		{ids, corpus.ErrArchived},
		{[]string{other.ID, "missing"}, corpus.ErrForbidden},
	} {
		if got, _, err := router.AuthorizeAndRoute(ctx, scope, tc.ids); !errors.Is(err, tc.want) || len(got) != 0 {
			t.Fatalf("refused Corpora returned %d routes and %v, want %v", len(got), err, tc.want)
		}
	}
}
