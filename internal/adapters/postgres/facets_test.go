package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

// Owns aggregation on real storage: current eligible documents, distinct array
// members, typed values, UTC buckets and predicates before bounded top values.
func TestFacetsAcrossCorpora(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool := adapterPool(t, ctx)
	stores := contentStores(pool)
	svc := content.Service{Submissions: stores, Receipts: stores, Materialization: stores, Facets: postgres.RecordStore{Pool: pool}}
	cs := corpus.Service{Store: postgres.Store{Pool: pool}}
	scope := corpus.Scope{Organization: fmt.Sprintf("adapter-facets-%d", time.Now().UnixNano()), Actions: []string{"corpora:write", "content:write", "content:read"}, Corpora: []string{"*"}}
	a, _, err := cs.Create(ctx, scope, corpus.CreateInput{Key: "a", Name: "Facets A"})
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := cs.Create(ctx, scope, corpus.CreateInput{Key: "b", Name: "Facets B"})
	if err != nil {
		t.Fatal(err)
	}
	g, err := (postgres.ProjectionStore{Pool: pool}).Generation(ctx, scope.Organization, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	publish := func(id, key, language, date string, tags []string, number float64, flag bool) string {
		t.Helper()
		return publishFaceted(t, ctx, pool, svc, scope, g.ID, id, key, map[string]any{"metadata.language": language, "metadata.tags": tags, "metadata.published_at": date, "rating": number, "flag": flag})
	}
	publish(a.ID, "one", "en", "2026-02-01T01:00:00+02:00", []string{"sea", "sea", "wind"}, 2, true)
	publish(b.ID, "two", "en", "2026-02-01T00:00:00Z", []string{"sea"}, 2, false)
	publish(b.ID, "three", "fr", "2026-01-01T01:00:00+02:00", []string{"wind"}, 3, true)
	hidden := publish(a.ID, "withdrawn", "fr", "2026-01-01T00:00:00Z", []string{"hidden"}, 9, true)
	if _, err = pool.Exec(ctx, `UPDATE records SET withdrawn=true WHERE organization=$1 AND id=$2`, scope.Organization, hidden); err != nil {
		t.Fatal(err)
	}
	quarantine := publish(b.ID, "quarantined", "fr", "2026-01-01T00:00:00Z", []string{"hidden"}, 9, true)
	if _, err = pool.Exec(ctx, `UPDATE record_versions SET quarantined=true WHERE organization=$1 AND record_id=$2`, scope.Organization, quarantine); err != nil {
		t.Fatal(err)
	}
	unready := publish(b.ID, "unready", "fr", "2026-01-01T00:00:00Z", []string{"hidden"}, 9, true)
	if _, err = pool.Exec(ctx, `UPDATE record_versions SET baseline_ready=false WHERE organization=$1 AND record_id=$2`, scope.Organization, unready); err != nil {
		t.Fatal(err)
	}
	tombstoned := publish(a.ID, "tombstoned", "fr", "2026-01-01T00:00:00Z", []string{"hidden"}, 9, true)
	if _, err = pool.Exec(ctx, `INSERT INTO tombstones(organization,record_id) VALUES($1,$2)`, scope.Organization, tombstoned); err != nil {
		t.Fatal(err)
	}

	q := content.FacetQuery{Records: content.RecordQuery{CorpusIDs: []string{a.ID, b.ID}, FilterRoutes: []content.CatalogFilterRoute{{CorpusID: a.ID, GenerationID: g.ID}, {CorpusID: b.ID, GenerationID: g.ID}}}, Fields: []content.FacetField{{Field: "metadata.language", Type: "string", Limit: 1}, {Field: "metadata.tags", Type: "string_array", Limit: 10}, {Field: "rating", Type: "number", Limit: 10}, {Field: "flag", Type: "boolean", Limit: 10}, {Field: "metadata.published_at", Type: "datetime", Interval: "month", Limit: 10}}}
	read := func(q content.FacetQuery) []content.Facet {
		t.Helper()
		got, err := svc.CountFacets(ctx, scope, q, nil)
		if err != nil {
			t.Fatal(err)
		}
		return got.Items
	}
	got := read(q)
	expected := [][]content.FacetBucket{{{Value: "en", Count: 2}}, {{Value: "sea", Count: 2}, {Value: "wind", Count: 2}}, {{Value: float64(2), Count: 2}, {Value: float64(3), Count: 1}}, {{Value: true, Count: 2}, {Value: false, Count: 1}}, {{Value: "2025-12-01T00:00:00Z", Count: 1}, {Value: "2026-01-01T00:00:00Z", Count: 1}, {Value: "2026-02-01T00:00:00Z", Count: 1}}}
	for i, want := range expected {
		if !reflect.DeepEqual(got[i].Buckets, want) {
			t.Fatalf("facet %s = %#v, want %#v", got[i].Field, got[i].Buckets, want)
		}
	}
	for _, tc := range []struct {
		interval string
		want     []content.FacetBucket
	}{{"day", []content.FacetBucket{{Value: "2025-12-31T00:00:00Z", Count: 1}, {Value: "2026-01-31T00:00:00Z", Count: 1}, {Value: "2026-02-01T00:00:00Z", Count: 1}}}, {"year", []content.FacetBucket{{Value: "2025-01-01T00:00:00Z", Count: 1}, {Value: "2026-01-01T00:00:00Z", Count: 2}}}} {
		dated := q
		dated.Fields = []content.FacetField{{Field: "metadata.published_at", Type: "datetime", Interval: tc.interval, Limit: 10}}
		if got := read(dated); !reflect.DeepEqual(got[0].Buckets, tc.want) {
			t.Fatalf("%s = %#v, want %#v", tc.interval, got, tc.want)
		}
	}
	filtered := q
	filtered.Records.Metadata = []corpus.MetadataFilter{{Field: "metadata.tags", AnyOf: []any{"wind"}}}
	typed, _, err := corpus.ResolveFilters(filtered.Records.Metadata, nil)
	if err != nil {
		t.Fatal(err)
	}
	filtered.Records.FilterRoutes = append([]content.CatalogFilterRoute(nil), q.Records.FilterRoutes...)
	for i := range filtered.Records.FilterRoutes {
		filtered.Records.FilterRoutes[i].Filters = typed
	}
	if got := read(filtered); !reflect.DeepEqual(got[1].Buckets, []content.FacetBucket{{Value: "wind", Count: 2}, {Value: "sea", Count: 1}}) {
		t.Fatalf("filtered tags = %#v", got)
	}
	filtered = q
	filtered.SourceNamespaces = []string{"other"}
	if got := read(filtered); len(got[0].Buckets) != 0 {
		t.Fatalf("source filter leaked %#v", got)
	}
	before := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	filtered = q
	filtered.Records.AcceptedBefore = &before
	if got := read(filtered); len(got[0].Buckets) != 0 {
		t.Fatalf("time filter leaked %#v", got)
	}
	restricted := scope
	restricted.Corpora = []string{a.ID}
	if _, err := svc.CountFacets(ctx, restricted, q, nil); err != corpus.ErrNotFound {
		t.Fatalf("unauthorized corpus: %v", err)
	}
	selected := q
	selected.Records.CorpusIDs = []string{a.ID}
	prepared, err := svc.CountFacets(ctx, restricted, selected, func() (content.FacetQuery, error) {
		// Mutate the caller's backing slice and return a broader query. Neither
		// may expand the already-authorized corpus set seen by the real reader.
		selected.Records.CorpusIDs[0] = b.ID
		return q, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if prepared.AsOf != nil || prepared.SampleFraction != 0 {
		t.Fatalf("exact count carries a marker: %#v", prepared)
	}
	authorized := [][]content.FacetBucket{{{Value: "en", Count: 1}}, {{Value: "sea", Count: 1}, {Value: "wind", Count: 1}}, {{Value: float64(2), Count: 1}}, {{Value: true, Count: 1}}, {{Value: "2026-01-01T00:00:00Z", Count: 1}}}
	for i, want := range authorized {
		if !reflect.DeepEqual(prepared.Items[i].Buckets, want) {
			t.Fatalf("preparation expanded authorization for %s: %#v, want %#v", prepared.Items[i].Field, prepared.Items[i].Buckets, want)
		}
	}
	filtered = q
	filtered.Records.FilterRoutes = nil
	if got := read(filtered); len(got[0].Buckets) != 0 {
		t.Fatalf("excluded corpora leaked %#v", got)
	}
	// Two documents with equal values across every requested field must retain
	// their multiplicity when the adapter groups facet tuples before counting.
	publish(b.ID, "four", "en", "2026-02-01T01:00:00+02:00", []string{"sea", "sea", "wind"}, 2, true)
	got = read(q)
	weighted := [][]content.FacetBucket{{{Value: "en", Count: 3}}, {{Value: "sea", Count: 3}, {Value: "wind", Count: 3}}, {{Value: float64(2), Count: 3}, {Value: float64(3), Count: 1}}, {{Value: true, Count: 3}, {Value: false, Count: 1}}, {{Value: "2025-12-01T00:00:00Z", Count: 1}, {Value: "2026-01-01T00:00:00Z", Count: 2}, {Value: "2026-02-01T00:00:00Z", Count: 1}}}
	for i, want := range weighted {
		if !reflect.DeepEqual(got[i].Buckets, want) {
			t.Fatalf("weighted facet %s = %#v, want %#v", got[i].Field, got[i].Buckets, want)
		}
	}
}

// publishFaceted publishes a ready current document with projected metadata.
func publishFaceted(t *testing.T, ctx context.Context, pool *pgxpool.Pool, svc content.Service, scope corpus.Scope, generation, corpusID, key string, metadata map[string]any) string {
	t.Helper()
	stores := contentStores(pool)
	receipt, err := svc.Accept(ctx, scope, content.Command{Key: key, Source: content.Source{CorpusID: corpusID, Namespace: "source", RecordKey: key}, Content: content.Text{Kind: "text", Text: key}})
	if err != nil {
		t.Fatal(err)
	}
	work, _, err := stores.Work(ctx, scope.Organization, receipt.ID)
	if err != nil {
		t.Fatal(err)
	}
	blob := content.Blob{Key: key, SHA256: content.Hash([]byte(key)), Size: int64(len(key))}
	if err = stores.Publish(ctx, work, publication(blob, blob)); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE record_versions SET baseline_ready=true WHERE organization=$1 AND id=$2`, scope.Organization, work.VersionID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE records SET current_version_id=$3,current_accepted_at='2026-10-01T00:00:00Z' WHERE organization=$1 AND id=$2`, scope.Organization, work.RecordID, work.VersionID); err != nil {
		t.Fatal(err)
	}
	if err = (postgres.RecordStore{Pool: pool}).SaveProjectionMetadata(ctx, scope.Organization, work.VersionID, generation, metadata); err != nil {
		t.Fatal(err)
	}
	return work.RecordID
}

// Owns fast counting on real storage: a snapshot answers with exactly the
// live counts of when it was taken, keeps answering them as documents change
// until it is refreshed, serves whole days of the timeline, and steps aside
// for another generation; a sample is scaled and says so.
func TestFastFacets(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	pool := adapterPool(t, ctx)
	stores := contentStores(pool)
	rs := postgres.RecordStore{Pool: pool}
	svc := content.Service{Submissions: stores, Receipts: stores, Materialization: stores, Facets: rs}
	cs := corpus.Service{Store: postgres.Store{Pool: pool}}
	scope := corpus.Scope{Organization: fmt.Sprintf("adapter-fast-facets-%d", time.Now().UnixNano()), Actions: []string{"corpora:write", "content:write", "content:read"}, Corpora: []string{"*"}}
	ids := []string{}
	for _, key := range []string{"a", "b", "sampled"} {
		c, _, err := cs.Create(ctx, scope, corpus.CreateInput{Key: key, Name: "Fast " + key})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, c.ID)
	}
	a, b, sampled := ids[0], ids[1], ids[2]
	g, err := (postgres.ProjectionStore{Pool: pool}).Generation(ctx, scope.Organization, a)
	if err != nil {
		t.Fatal(err)
	}
	document := func(id, key, language, date string, tags ...string) string {
		t.Helper()
		return publishFaceted(t, ctx, pool, svc, scope, g.ID, id, key, map[string]any{"metadata.language": language, "metadata.published_at": date, "metadata.tags": tags})
	}
	document(a, "one", "en", "2026-02-01T01:00:00+02:00", "sea", "wind")
	document(b, "two", "en", "2026-02-01T00:00:00Z", "sea")
	withdrawn := document(b, "three", "fr", "2025-12-31T23:00:00Z", "wind")

	declared := []content.FacetField{}
	for _, f := range corpus.FilterFields(nil) {
		declared = append(declared, content.FacetField{Field: f.Name, Type: f.Type})
	}
	routed := func(fields []content.FacetField, filters []corpus.TypedFilter, corpora ...string) content.FacetQuery {
		q := content.FacetQuery{Records: content.RecordQuery{CorpusIDs: corpora}, Fields: fields, Declared: map[string][]content.FacetField{}}
		for _, id := range corpora {
			q.Records.FilterRoutes = append(q.Records.FilterRoutes, content.CatalogFilterRoute{CorpusID: id, GenerationID: g.ID, Filters: filters})
			q.Declared[id] = declared
		}
		return q
	}
	fields := []content.FacetField{{Field: "metadata.language", Type: "string", Limit: 10}, {Field: "metadata.tags", Type: "string_array", Limit: 1}, {Field: "metadata.published_at", Type: "datetime", Interval: "month", Limit: 10}}
	q := routed(fields, nil, a, b)
	exact := func(q content.FacetQuery) []content.Facet {
		t.Helper()
		got, err := rs.CountFacets(ctx, scope.Organization, q)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	fast := func(q content.FacetQuery) content.FacetCounts {
		t.Helper()
		q.Fast = true
		got, err := svc.CountFacets(ctx, scope, q, nil)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	// Each read refreshes a missing or old snapshot in the background; wait
	// until the answer comes from snapshots taken after `after`.
	snapshotAfter := func(q content.FacetQuery, after time.Time) content.FacetCounts {
		t.Helper()
		for {
			got := fast(q)
			if got.AsOf != nil && got.AsOf.After(after) {
				return got
			}
			select {
			case <-ctx.Done():
				t.Fatalf("no snapshot after %v: %#v", after, got)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}

	// Without a snapshot, a quick exact count answers unmarked.
	before := exact(q)
	if got := fast(q); got.AsOf != nil || got.SampleFraction != 0 || !reflect.DeepEqual(got.Items, before) {
		t.Fatalf("first fast read = %#v, want exact %#v", got, before)
	}
	taken := snapshotAfter(q, time.Time{})
	if !reflect.DeepEqual(taken.Items, before) || taken.SampleFraction != 0 {
		t.Fatalf("snapshot = %#v, want the exact counts %#v", taken.Items, before)
	}

	// Later changes wait for a refresh, under the same as_of.
	document(a, "four", "de", "2026-03-02T00:00:00Z", "sea")
	if _, err = pool.Exec(ctx, `UPDATE records SET withdrawn=true WHERE organization=$1 AND id=$2`, scope.Organization, withdrawn); err != nil {
		t.Fatal(err)
	}
	if got := fast(q); !got.AsOf.Equal(*taken.AsOf) || !reflect.DeepEqual(got.Items, before) {
		t.Fatalf("fresh snapshot changed: %#v", got)
	}
	if _, err = pool.Exec(ctx, `UPDATE facet_snapshots SET taken_at=taken_at-interval '1 hour' WHERE organization=$1`, scope.Organization); err != nil {
		t.Fatal(err)
	}
	after := exact(q)
	if got := snapshotAfter(q, *taken.AsOf); !reflect.DeepEqual(got.Items, after) {
		t.Fatalf("refreshed snapshot = %#v, want %#v", got.Items, after)
	}

	// Whole UTC days of the date it counts come from the snapshot; any other
	// predicate counts live.
	day := []content.FacetField{{Field: "metadata.published_at", Type: "datetime", Interval: "day", Limit: 10}}
	for _, tc := range []struct {
		gte, lte string
		snapshot bool
	}{{"2026-01-31T00:00:00.000Z", "2026-02-01T23:59:59.999Z", true}, {"", "2026-02-01T23:59:59.999Z", true}, {"2026-01-31T00:00:00.000Z", "2026-02-01T12:00:00.000Z", false}} {
		window := routed(day, []corpus.TypedFilter{{MetadataFilter: corpus.MetadataFilter{Field: "metadata.published_at", Gte: tc.gte, Lte: tc.lte}, Type: "datetime"}}, a, b)
		if got := fast(window); (got.AsOf != nil) != tc.snapshot || !reflect.DeepEqual(got.Items, exact(window)) {
			t.Fatalf("window %s..%s = %#v, want %#v from snapshot %v", tc.gte, tc.lte, got, exact(window), tc.snapshot)
		}
	}
	filtered := routed(fields, []corpus.TypedFilter{{MetadataFilter: corpus.MetadataFilter{Field: "metadata.language", AnyOf: []any{"en"}}, Type: "string"}}, a, b)
	if got := fast(filtered); got.AsOf != nil || !reflect.DeepEqual(got.Items, exact(filtered)) {
		t.Fatalf("filtered = %#v, want live %#v", got, exact(filtered))
	}

	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, append([]any{scope.Organization, a}, args...)...); err != nil {
			t.Fatal(err)
		}
	}
	snapshotOf := func() (generation string, taken time.Time) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT generation_id,taken_at FROM facet_snapshots WHERE organization=$1 AND corpus_id=$2`, scope.Organization, a).Scan(&generation, &taken); err != nil {
			t.Fatal(err)
		}
		return generation, taken
	}
	// A snapshot of another generation never answers. Reads without declared
	// fields start no refresh, so none outlives the test.
	exec(`UPDATE facet_snapshots SET generation_id='retired' WHERE organization=$1 AND corpus_id=$2`)
	quiet := q
	quiet.Declared = nil
	if got := fast(quiet); got.AsOf != nil {
		t.Fatalf("retired generation answered: %#v", got)
	}
	// A refresh waits for another holder's lease, then replaces the snapshot
	// it finds of another generation, and leaves a fresh one alone.
	exec(`UPDATE facet_snapshots SET refreshing_until=now()+interval '1 hour' WHERE organization=$1 AND corpus_id=$2`)
	if err = rs.RefreshFacetSnapshot(ctx, scope.Organization, a, g.ID, declared); err != nil {
		t.Fatal(err)
	}
	if generation, _ := snapshotOf(); generation != "retired" {
		t.Fatalf("refresh took a held lease: %s", generation)
	}
	exec(`UPDATE facet_snapshots SET refreshing_until=now()-interval '1 second' WHERE organization=$1 AND corpus_id=$2`)
	if err = rs.RefreshFacetSnapshot(ctx, scope.Organization, a, g.ID, declared); err != nil {
		t.Fatal(err)
	}
	generation, refreshed := snapshotOf()
	if err = rs.RefreshFacetSnapshot(ctx, scope.Organization, a, g.ID, declared); err != nil {
		t.Fatal(err)
	}
	if again, retaken := snapshotOf(); generation != g.ID || again != g.ID || !retaken.Equal(refreshed) {
		t.Fatalf("refresh = %s at %v, then %s at %v", generation, refreshed, again, retaken)
	}
	// Values a snapshot cut short still give one Corpus's top values, but
	// neither a merge across Corpora nor days summed into periods.
	exec(`UPDATE facet_snapshots SET data=jsonb_set(data,'{fields,metadata.language,complete}','false') WHERE organization=$1 AND corpus_id=$2`)
	quiet.Fields = fields[:1]
	if got := fast(quiet); got.AsOf != nil {
		t.Fatalf("merged a cut snapshot: %#v", got)
	}
	alone := routed(fields[:1], nil, a)
	alone.Declared = nil
	if got := fast(alone); got.AsOf == nil || !reflect.DeepEqual(got.Items, exact(alone)) {
		t.Fatalf("one Corpus's top values = %#v, want %#v from its snapshot", got, exact(alone))
	}
	exec(`UPDATE facet_snapshots SET data=jsonb_set(data,'{fields,metadata.published_at,complete}','false') WHERE organization=$1 AND corpus_id=$2`)
	alone.Fields = fields[2:]
	if got := fast(alone); got.AsOf != nil {
		t.Fatalf("summed a cut day list: %#v", got)
	}

	// A sample reads a range of hashed Record IDs and scales what it counts.
	// Enough Records that a sample is smaller than the Corpus share two
	// published Versions, one in four the French one. The fixture writes
	// canonical rows directly, without row triggers: nothing here reads what
	// they maintain.
	versions := map[string]string{}
	for _, language := range []string{"en", "fr"} {
		record := document(sampled, "model-"+language, language, "2026-01-01T00:00:00Z")
		var version string
		if err = pool.QueryRow(ctx, `SELECT current_version_id FROM records WHERE organization=$1 AND id=$2`, scope.Organization, record).Scan(&version); err != nil {
			t.Fatal(err)
		}
		versions[language] = version
	}
	const copies = 80000
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `SET LOCAL session_replication_role=replica`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO records(organization,id,corpus_id,namespace,record_key,current_version_id)
 SELECT $1,'record_'||encode(sha256(convert_to('copy'||i,'UTF8')),'hex'),$2,'source','copy'||i,CASE WHEN i%4=0 THEN $4 ELSE $3 END
 FROM generate_series(1,$5::int) i`, scope.Organization, sampled, versions["en"], versions["fr"], copies); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	estimate, err := rs.SampleFacets(ctx, scope.Organization, routed(fields[:1], nil, sampled))
	if err != nil {
		t.Fatal(err)
	}
	if estimate.SampleFraction <= 0 || estimate.SampleFraction >= 1 || estimate.AsOf != nil {
		t.Fatalf("sample marker = %#v", estimate)
	}
	for _, want := range []content.FacetBucket{{Value: "en", Count: copies*3/4 + 1}, {Value: "fr", Count: copies/4 + 1}} {
		var got content.FacetBucket
		for _, b := range estimate.Items[0].Buckets {
			if b.Value == want.Value {
				got = b
			}
		}
		if diff := float64(got.Count-want.Count) / float64(want.Count); diff < -0.05 || diff > 0.05 {
			t.Fatalf("%v estimated %d, want %d within 5%% (fraction %.3f)", want.Value, got.Count, want.Count, estimate.SampleFraction)
		}
	}

	// A snapshot refresh raises PostgreSQL 17's session transaction_timeout
	// before BEGIN (then resets it before releasing the connection) and grants
	// extra work_mem, so a tighter pool default cannot interrupt a
	// refresh before its own budget expires.
	tracer := &facetConfigTracer{}
	tightCfg := pool.Config().Copy()
	tightCfg.MaxConns = 1
	tightCfg.ConnConfig.RuntimeParams["transaction_timeout"] = "50"
	tightCfg.ConnConfig.Tracer = tracer
	tightPool, err := pgxpool.NewWithConfig(ctx, tightCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer tightPool.Close()
	if err = (postgres.RecordStore{Pool: tightPool}).RefreshFacetSnapshot(ctx, scope.Organization, sampled, g.ID, declared); err != nil {
		t.Fatalf("refresh with tight connection transaction_timeout: %v", err)
	}
	if !tracer.sawTx || !tracer.sawStmt || tracer.stmtTimeout != "120000" || tracer.txTimeout != "125000" || tracer.workMem != "64MB" {
		t.Fatalf("snapshot refresh config = (tx=%t stmt=%t stmtTimeout=%q txTimeout=%q work_mem=%q), want stmt=120000 tx=125000 work_mem=64MB",
			tracer.sawTx, tracer.sawStmt, tracer.stmtTimeout, tracer.txTimeout, tracer.workMem)
	}
	var restoredTimeout string
	if err = tightPool.QueryRow(ctx, `SHOW transaction_timeout`).Scan(&restoredTimeout); err != nil || restoredTimeout != "50ms" {
		t.Fatalf("restored transaction_timeout = %q (%v), want 50ms", restoredTimeout, err)
	}

	// Request-path sampling does not request the snapshot refresh's elevated
	// work_mem even when the request context has a long deadline (>10s).
	sampleTracer := &facetConfigTracer{}
	sampleCfg := pool.Config().Copy()
	sampleCfg.ConnConfig.Tracer = sampleTracer
	samplePool, err := pgxpool.NewWithConfig(ctx, sampleCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer samplePool.Close()
	if _, err = (postgres.RecordStore{Pool: samplePool}).SampleFacets(ctx, scope.Organization, routed(fields[:1], nil, sampled)); err != nil {
		t.Fatalf("sample facets with tracer: %v", err)
	}
	if !sampleTracer.sawStmt || sampleTracer.workMem != "" {
		t.Fatalf("sample facets work_mem = %q (seen=%t), want empty", sampleTracer.workMem, sampleTracer.sawStmt)
	}

	// A failed snapshot refresh shrinks its lease to a short back-off instead
	// of holding the full refresh lease.
	broken, _, err := cs.Create(ctx, scope, corpus.CreateInput{Key: "broken-snap", Name: "Broken"})
	if err != nil {
		t.Fatal(err)
	}
	badRecord := publishFaceted(t, ctx, pool, svc, scope, g.ID, broken.ID, "bad-date", map[string]any{"metadata.published_at": "not-a-timestamp"})
	// A malformed date reaches the failing cast only when the count reads
	// projection_metadata: the filter-values index holds no epoch for it, and
	// publication never writes one. Leave this version unindexed.
	if _, err = pool.Exec(ctx, `UPDATE projection_metadata SET filter_indexed=false,compact_indexed=false WHERE organization=$1 AND version_id=(SELECT current_version_id FROM records WHERE organization=$1 AND id=$2)`, scope.Organization, badRecord); err != nil {
		t.Fatal(err)
	}
	err = rs.RefreshFacetSnapshot(ctx, scope.Organization, broken.ID, g.ID, []content.FacetField{{Field: "metadata.published_at", Type: "datetime"}})
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "22007" {
		t.Fatalf("malformed datetime refresh error = %v, want PostgreSQL 22007 invalid_datetime_format", err)
	}
	var leaseShort bool
	if err = pool.QueryRow(ctx, `SELECT refreshing_until IS NOT NULL AND refreshing_until <= now() + interval '1 minute' FROM facet_snapshots WHERE organization=$1 AND corpus_id=$2`, scope.Organization, broken.ID).Scan(&leaseShort); err != nil || !leaseShort {
		t.Fatalf("failed refresh lease shrunk = %t (%v), want <= 1m back-off", leaseShort, err)
	}

	// When a Corpus's stored snapshot duration_ms already exceeds
	// facetExactAttempt (1s), CountFacetsFast skips the doomed 1s exact attempt
	// and goes straight to sampling on both unfiltered misses and filtered reads.
	if _, err = pool.Exec(ctx, `UPDATE facet_snapshots SET duration_ms=2500,generation_id='retired' WHERE organization=$1 AND corpus_id=$2`, scope.Organization, sampled); err != nil {
		t.Fatal(err)
	}
	skipTracer := &facetConfigTracer{}
	skipCfg := pool.Config().Copy()
	skipCfg.ConnConfig.Tracer = skipTracer
	skipPool, err := pgxpool.NewWithConfig(ctx, skipCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer skipPool.Close()
	skipStore := postgres.RecordStore{Pool: skipPool}

	unfilteredMiss := routed(fields[:1], nil, sampled)
	unfilteredMiss.Declared = nil
	gotMiss, err := skipStore.CountFacetsFast(ctx, scope.Organization, unfilteredMiss)
	if err != nil {
		t.Fatalf("slow-snapshot unfiltered miss: %v", err)
	}
	if gotMiss.SampleFraction <= 0 || gotMiss.SampleFraction >= 1 || gotMiss.AsOf != nil {
		t.Fatalf("slow-snapshot unfiltered miss markers = %#v, want sampled", gotMiss)
	}
	if skipTracer.sawStmtTimeout("1000") {
		t.Fatalf("slow-snapshot unfiltered miss still ran 1s exact attempt: timeouts=%v", skipTracer.stmtTimeouts)
	}

	skipTracer.reset()
	filteredMiss := routed(fields[:1], []corpus.TypedFilter{{MetadataFilter: corpus.MetadataFilter{Field: "metadata.language", AnyOf: []any{"en"}}, Type: "string"}}, sampled)
	filteredMiss.Declared = nil
	gotFiltered, err := skipStore.CountFacetsFast(ctx, scope.Organization, filteredMiss)
	if err != nil {
		t.Fatalf("slow-snapshot filtered read: %v", err)
	}
	if gotFiltered.SampleFraction <= 0 || gotFiltered.SampleFraction >= 1 || gotFiltered.AsOf != nil {
		t.Fatalf("slow-snapshot filtered read markers = %#v, want sampled", gotFiltered)
	}
	if skipTracer.sawStmtTimeout("1000") {
		t.Fatalf("slow-snapshot filtered read still ran 1s exact attempt: timeouts=%v", skipTracer.stmtTimeouts)
	}
}

// Owns single-field facet execution across every declared field type on real
// PostgreSQL, catching parameter-binding bugs (e.g., SQLSTATE 42P18 on single
// string_array fields) and asserting exact parity with multi-field aggregation
// across CountFacets, CountFacetsFast, and sampled facetRows (below != "").
func TestFacetsSingleField(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool := adapterPool(t, ctx)
	stores := contentStores(pool)
	rs := postgres.RecordStore{Pool: pool}
	svc := content.Service{Submissions: stores, Receipts: stores, Materialization: stores, Facets: rs}
	cs := corpus.Service{Store: postgres.Store{Pool: pool}}
	scope := corpus.Scope{Organization: fmt.Sprintf("adapter-single-facet-%d", time.Now().UnixNano()), Actions: []string{"corpora:write", "content:write", "content:read"}, Corpora: []string{"*"}}
	c, _, err := cs.Create(ctx, scope, corpus.CreateInput{Key: "single", Name: "Single Field"})
	if err != nil {
		t.Fatal(err)
	}
	g, err := (postgres.ProjectionStore{Pool: pool}).Generation(ctx, scope.Organization, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	publish := func(key string, meta map[string]any) {
		t.Helper()
		publishFaceted(t, ctx, pool, svc, scope, g.ID, c.ID, key, meta)
	}
	publish("one", map[string]any{"metadata.language": "en", "metadata.tags": []string{"sea", "sea", "wind"}, "rating": float64(2), "flag": true, "metadata.published_at": "2026-02-01T01:00:00+02:00"})
	publish("two", map[string]any{"metadata.language": "en", "metadata.tags": []string{"sea", "alpha"}, "rating": float64(2), "flag": false, "metadata.published_at": "2026-02-01T00:00:00Z"})
	publish("three", map[string]any{"metadata.language": "fr", "metadata.tags": []string{"wind", "alpha"}, "rating": float64(3), "flag": true, "metadata.published_at": "2026-01-01T01:00:00+02:00"})
	publish("four", map[string]any{"metadata.language": nil, "metadata.tags": []string{}, "rating": nil, "flag": nil, "metadata.published_at": nil})

	allFields := []content.FacetField{
		{Field: "metadata.language", Type: "string", Limit: 10},
		{Field: "metadata.tags", Type: "string_array", Limit: 10},
		{Field: "rating", Type: "number", Limit: 10},
		{Field: "flag", Type: "boolean", Limit: 10},
		{Field: "metadata.published_at", Type: "datetime", Interval: "month", Limit: 10},
	}
	base := content.FacetQuery{
		Records: content.RecordQuery{
			CorpusIDs:    []string{c.ID},
			FilterRoutes: []content.CatalogFilterRoute{{CorpusID: c.ID, GenerationID: g.ID}},
		},
		Fields: allFields,
	}

	multiExact, err := rs.CountFacets(ctx, scope.Organization, base)
	if err != nil {
		t.Fatalf("multi CountFacets: %v", err)
	}
	const sampleBelow = "record_80"
	multiSampled, err := rs.FacetRowsBelow(ctx, scope.Organization, base, sampleBelow)
	if err != nil {
		t.Fatalf("multi FacetRowsBelow: %v", err)
	}

	for i, f := range allFields {
		t.Run(f.Type, func(t *testing.T) {
			single := base
			single.Fields = []content.FacetField{f}

			gotExact, err := rs.CountFacets(ctx, scope.Organization, single)
			if err != nil {
				t.Fatalf("single CountFacets(%s): %v", f.Type, err)
			}
			if !reflect.DeepEqual(gotExact[0].Buckets, multiExact[i].Buckets) {
				t.Fatalf("single CountFacets(%s) = %#v, want %#v", f.Type, gotExact[0].Buckets, multiExact[i].Buckets)
			}

			gotFast, err := rs.CountFacetsFast(ctx, scope.Organization, single)
			if err != nil {
				t.Fatalf("single CountFacetsFast(%s): %v", f.Type, err)
			}
			if !reflect.DeepEqual(gotFast.Items[0].Buckets, multiExact[i].Buckets) {
				t.Fatalf("single CountFacetsFast(%s) = %#v, want %#v", f.Type, gotFast.Items[0].Buckets, multiExact[i].Buckets)
			}

			gotBelow, err := rs.FacetRowsBelow(ctx, scope.Organization, single, sampleBelow)
			if err != nil {
				t.Fatalf("single FacetRowsBelow(%s): %v", f.Type, err)
			}
			if !reflect.DeepEqual(gotBelow[0].Buckets, multiSampled[i].Buckets) {
				t.Fatalf("single FacetRowsBelow(%s) = %#v, want %#v", f.Type, gotBelow[0].Buckets, multiSampled[i].Buckets)
			}
		})
	}
}

type facetConfigTracer struct {
	mu           sync.Mutex
	sawTx        bool
	sawStmt      bool
	stmtTimeout  string
	stmtTimeouts []string
	txTimeout    string
	workMem      string
}

func (t *facetConfigTracer) reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sawTx, t.sawStmt = false, false
	t.stmtTimeout, t.txTimeout, t.workMem = "", "", ""
	t.stmtTimeouts = nil
}

func (t *facetConfigTracer) sawStmtTimeout(ms string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, s := range t.stmtTimeouts {
		if s == ms {
			return true
		}
	}
	return false
}

func (t *facetConfigTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	t.mu.Lock()
	defer t.mu.Unlock()
	if strings.Contains(d.SQL, "set_config('transaction_timeout'") && len(d.Args) == 1 {
		t.sawTx = true
		t.txTimeout = fmt.Sprint(d.Args[0])
	}
	if strings.Contains(d.SQL, "set_config('statement_timeout'") && len(d.Args) == 2 {
		t.sawStmt = true
		t.stmtTimeout = fmt.Sprint(d.Args[0])
		t.stmtTimeouts = append(t.stmtTimeouts, t.stmtTimeout)
		t.workMem = fmt.Sprint(d.Args[1])
	}
	return ctx
}

func (*facetConfigTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
