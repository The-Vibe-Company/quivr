package postgres_test

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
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

	// A snapshot refresh disarms and re-arms PostgreSQL 17's transaction_timeout
	// locally inside BeginQuery (restored automatically on rollback) and grants
	// extra work_mem, so a tighter pool default cannot interrupt a refresh
	// before its own budget expires.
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
	if !tracer.sawTx || !tracer.sawTxResetZero || tracer.sawResetTx || !tracer.sawStmt || tracer.stmtTimeout != "120000" || tracer.txTimeout != "125000" || tracer.workMem != "64MB" {
		t.Fatalf("snapshot refresh config = (tx=%t zero=%t reset=%t stmt=%t stmtTimeout=%q txTimeout=%q work_mem=%q), want stmt=120000 tx=125000 work_mem=64MB with local disarm and no RESET",
			tracer.sawTx, tracer.sawTxResetZero, tracer.sawResetTx, tracer.sawStmt, tracer.stmtTimeout, tracer.txTimeout, tracer.workMem)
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

// Owns real-PostgreSQL multi-corpus Fagin/threshold snapshot merging,
// per-field snapshot resolution with subset fallback, and field-scoped JSONB
// extraction without spurious refresh on absent fields.
func TestFastFacetsMultiCorpusSnapshotMerge(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := adapterPool(t, ctx)
	stores := contentStores(pool)
	rs := postgres.RecordStore{Pool: pool}
	svc := content.Service{Submissions: stores, Receipts: stores, Materialization: stores, Facets: rs}
	cs := corpus.Service{Store: postgres.Store{Pool: pool}}
	scope := corpus.Scope{
		Organization: fmt.Sprintf("adapter-fast-merge-%d", time.Now().UnixNano()),
		Actions:      []string{"corpora:write", "content:write", "content:read"},
		Corpora:      []string{"*"},
	}
	var ids []string
	for _, key := range []string{"a", "b", "c"} {
		c, _, err := cs.Create(ctx, scope, corpus.CreateInput{Key: key, Name: "Merge " + key})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, c.ID)
	}
	a, b, c := ids[0], ids[1], ids[2]
	g, err := (postgres.ProjectionStore{Pool: pool}).Generation(ctx, scope.Organization, a)
	if err != nil {
		t.Fatal(err)
	}
	document := func(corpusID, key, language, date string, tags ...string) {
		t.Helper()
		publishFaceted(t, ctx, pool, svc, scope, g.ID, corpusID, key, map[string]any{
			"metadata.language":     language,
			"metadata.published_at": date,
			"metadata.tags":         tags,
		})
	}
	document(a, "doc-a", "en", "2026-01-15T00:00:00Z", "alpha")
	document(b, "doc-b", "fr", "2026-02-15T00:00:00Z", "beta")
	document(c, "doc-c", "de", "2026-03-15T00:00:00Z", "gamma")

	declared := []content.FacetField{}
	for _, f := range corpus.FilterFields(nil) {
		declared = append(declared, content.FacetField{Field: f.Name, Type: f.Type})
	}
	for _, id := range ids {
		if err = rs.RefreshFacetSnapshot(ctx, scope.Organization, id, g.ID, declared); err != nil {
			t.Fatalf("refresh %s: %v", id, err)
		}
	}

	var aTakenAt time.Time
	if err = pool.QueryRow(ctx, `UPDATE facet_snapshots SET taken_at=now()-interval '20 seconds' WHERE organization=$1 AND corpus_id=$2 RETURNING taken_at`, scope.Organization, a).Scan(&aTakenAt); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE facet_snapshots SET taken_at=now()-interval '10 seconds' WHERE organization=$1 AND corpus_id=$2`, scope.Organization, b); err != nil {
		t.Fatal(err)
	}

	type snapBucket struct {
		Value string `json:"v"`
		Count int64  `json:"n"`
	}
	type snapFieldJSON struct {
		Type     string       `json:"type"`
		Complete bool         `json:"complete"`
		Buckets  []snapBucket `json:"buckets"`
	}
	makeIncompleteBuckets := func(prefix string, sharedTop int64) []snapBucket {
		out := make([]snapBucket, 1000)
		out[0] = snapBucket{Value: "shared-top", Count: sharedTop}
		for i := 1; i < len(out); i++ {
			out[i] = snapBucket{Value: fmt.Sprintf("%s-%04d", prefix, i), Count: int64(2000 - i)}
		}
		return out
	}
	setSubjectSnapshot := func(corpusID string, complete bool, buckets []snapBucket) {
		t.Helper()
		raw, err := json.Marshal(snapFieldJSON{Type: "string_array", Complete: complete, Buckets: buckets})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = pool.Exec(ctx, `UPDATE facet_snapshots SET data=jsonb_set(data,'{fields,metadata.subjects}',$3::jsonb) WHERE organization=$1 AND corpus_id=$2`,
			scope.Organization, corpusID, raw); err != nil {
			t.Fatal(err)
		}
	}
	setSubjectSnapshot(a, false, makeIncompleteBuckets("a", 2500))
	setSubjectSnapshot(b, true, []snapBucket{{Value: "shared-top", Count: 50}, {Value: "rare-b", Count: 5}})
	setSubjectSnapshot(c, false, makeIncompleteBuckets("c", 2400))

	type tracedCall struct {
		sql  string
		args []any
	}
	var mu sync.Mutex
	var calls []tracedCall
	resetCalls := func() {
		mu.Lock()
		calls = nil
		mu.Unlock()
	}
	snapshotCalls := func() []tracedCall {
		mu.Lock()
		defer mu.Unlock()
		return append([]tracedCall(nil), calls...)
	}
	cfg := pool.Config().Copy()
	cfg.ConnConfig.Tracer = &mergeTestTracer{onStart: func(sql string, args []any) {
		mu.Lock()
		calls = append(calls, tracedCall{sql: sql, args: append([]any(nil), args...)})
		mu.Unlock()
	}}
	tracedPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer tracedPool.Close()
	tracedStore := postgres.RecordStore{Pool: tracedPool}

	routed := func(fields []content.FacetField, corpora ...string) content.FacetQuery {
		q := content.FacetQuery{
			Records: content.RecordQuery{CorpusIDs: corpora},
			Fields:  fields,
		}
		for _, id := range corpora {
			q.Records.FilterRoutes = append(q.Records.FilterRoutes, content.CatalogFilterRoute{CorpusID: id, GenerationID: g.ID})
		}
		return q
	}

	// 1) Huge incomplete corpus + small complete corpus: Fagin exact certification in 1 SQL RTT.
	resetCalls()
	subjField := []content.FacetField{{Field: "metadata.subjects", Type: "string_array", Limit: 5}}
	exactMerged, err := tracedStore.CountFacetsFast(ctx, scope.Organization, routed(subjField, a, b))
	if err != nil {
		t.Fatalf("exact Fagin merge: %v", err)
	}
	exactCalls := snapshotCalls()
	if len(exactCalls) != 1 {
		t.Fatalf("exact Fagin merge ran %d SQL queries, want 1", len(exactCalls))
	}
	if len(exactCalls[0].args) != 6 || !reflect.DeepEqual(exactCalls[0].args[5], []string{"metadata.subjects"}) {
		t.Fatalf("snapshot read $6 = %#v, want [metadata.subjects]", exactCalls[0].args)
	}
	if exactMerged.AsOf == nil || !exactMerged.AsOf.Equal(aTakenAt) || exactMerged.Approximate || exactMerged.SampleFraction != 0 {
		t.Fatalf("exact Fagin markers = (asOf=%v approx=%t sample=%v), want asOf=%v exact", exactMerged.AsOf, exactMerged.Approximate, exactMerged.SampleFraction, aTakenAt)
	}
	if len(exactMerged.Items) != 1 || len(exactMerged.Items[0].Buckets) != 5 || exactMerged.Items[0].Buckets[0] != (content.FacetBucket{Value: "shared-top", Count: 2550}) {
		t.Fatalf("exact Fagin buckets = %#v, want shared-top=2550 with 5 buckets", exactMerged.Items)
	}

	// 2) Two overlapping incomplete corpora with overlapping tail bounds: fast approximate merge in 1 SQL RTT.
	resetCalls()
	approxMerged, err := tracedStore.CountFacetsFast(ctx, scope.Organization, routed(subjField, a, c))
	if err != nil {
		t.Fatalf("approx Fagin merge: %v", err)
	}
	if len(snapshotCalls()) != 1 {
		t.Fatalf("approx Fagin merge ran %d SQL queries, want 1", len(snapshotCalls()))
	}
	if approxMerged.AsOf == nil || !approxMerged.AsOf.Equal(aTakenAt) || !approxMerged.Approximate || approxMerged.SampleFraction != 0 {
		t.Fatalf("approx Fagin markers = (asOf=%v approx=%t sample=%v), want asOf=%v approx=true sample=0", approxMerged.AsOf, approxMerged.Approximate, approxMerged.SampleFraction, aTakenAt)
	}
	if len(approxMerged.Items) != 1 || len(approxMerged.Items[0].Buckets) != 5 || approxMerged.Items[0].Buckets[0] != (content.FacetBucket{Value: "shared-top", Count: 4900}) {
		t.Fatalf("approx Fagin buckets = %#v, want shared-top=4900 with 5 buckets", approxMerged.Items)
	}

	// 3) Per-field resolution with interleaved [snap, live, approx-snap]: incomplete
	// datetime falls back ONLY for metadata.published_at while preserving order,
	// pre-change metadata.language, approx-merged metadata.subjects, and markers.
	if _, err = pool.Exec(ctx, `UPDATE facet_snapshots SET data=jsonb_set(data,'{fields,metadata.published_at,complete}','false') WHERE organization=$1 AND corpus_id=$2`, scope.Organization, a); err != nil {
		t.Fatal(err)
	}
	document(a, "doc-a-late", "es", "2026-04-15T00:00:00Z", "late")

	resetCalls()
	mixedFields := []content.FacetField{
		{Field: "metadata.language", Type: "string", Limit: 10},
		{Field: "metadata.published_at", Type: "datetime", Interval: "month", Limit: 10},
		{Field: "metadata.subjects", Type: "string_array", Limit: 5},
	}
	mixed, err := tracedStore.CountFacetsFast(ctx, scope.Organization, routed(mixedFields, a, c))
	if err != nil {
		t.Fatalf("per-field merge: %v", err)
	}
	if mixed.AsOf == nil || !mixed.AsOf.Equal(aTakenAt) || !mixed.Approximate || mixed.SampleFraction != 0 {
		t.Fatalf("per-field markers = (asOf=%v approx=%t sample=%v), want asOf=%v approx=true sample=0", mixed.AsOf, mixed.Approximate, mixed.SampleFraction, aTakenAt)
	}
	if len(mixed.Items) != 3 || mixed.Items[0].Field != "metadata.language" || mixed.Items[1].Field != "metadata.published_at" || mixed.Items[2].Field != "metadata.subjects" {
		t.Fatalf("per-field order = %#v, want [metadata.language, metadata.published_at, metadata.subjects]", mixed.Items)
	}
	wantLangAC := []content.FacetBucket{{Value: "de", Count: 1}, {Value: "en", Count: 1}}
	if !reflect.DeepEqual(mixed.Items[0].Buckets, wantLangAC) {
		t.Fatalf("language buckets = %#v, want pre-change snapshot %#v", mixed.Items[0].Buckets, wantLangAC)
	}
	wantDateLive := []content.FacetBucket{
		{Value: "2026-01-01T00:00:00Z", Count: 1},
		{Value: "2026-03-01T00:00:00Z", Count: 1},
		{Value: "2026-04-01T00:00:00Z", Count: 1},
	}
	if !reflect.DeepEqual(mixed.Items[1].Buckets, wantDateLive) {
		t.Fatalf("published_at buckets = %#v, want post-change live %#v", mixed.Items[1].Buckets, wantDateLive)
	}
	if len(mixed.Items[2].Buckets) != 5 || mixed.Items[2].Buckets[0] != (content.FacetBucket{Value: "shared-top", Count: 4900}) {
		t.Fatalf("subjects buckets = %#v, want approx-merged shared-top=4900 with 5 buckets", mixed.Items[2].Buckets)
	}
	mixedCalls := snapshotCalls()
	wantMixedFieldsArg := []string{"metadata.language", "metadata.published_at", "metadata.subjects"}
	if len(mixedCalls) < 2 || len(mixedCalls[0].args) != 6 || !reflect.DeepEqual(mixedCalls[0].args[5], wantMixedFieldsArg) {
		t.Fatalf("per-field snapshot read $6 = %#v (calls=%d), want %#v", mixedCalls[0].args, len(mixedCalls), wantMixedFieldsArg)
	}
	for _, tc := range mixedCalls[1:] {
		for _, arg := range tc.args {
			switch v := arg.(type) {
			case string:
				if v == "metadata.language" || v == "metadata.subjects" {
					t.Fatalf("fallback query re-scanned snapshot-resolved field %q: %s", v, tc.sql)
				}
			case []string:
				for _, s := range v {
					if s == "metadata.language" || s == "metadata.subjects" {
						t.Fatalf("fallback query re-scanned snapshot-resolved field %q: %s", s, tc.sql)
					}
				}
			}
		}
	}

	// 4) Absent field in existing snapshot: returns '{}' (not NULL), triggers no refresh,
	// serves present fields from snapshot and falls back only for the absent field.
	if _, err = pool.Exec(ctx, `UPDATE facet_snapshots SET data=data #- '{fields,metadata.tags}',refreshing_until=NULL WHERE organization=$1 AND corpus_id=$2`, scope.Organization, a); err != nil {
		t.Fatal(err)
	}
	assertUnrefreshed := func(label string) {
		t.Helper()
		var leaseCleared, hasTags bool
		var gotTakenAt time.Time
		if err := pool.QueryRow(ctx, `SELECT refreshing_until IS NULL, taken_at, data->'fields' ? 'metadata.tags' FROM facet_snapshots WHERE organization=$1 AND corpus_id=$2`,
			scope.Organization, a).Scan(&leaseCleared, &gotTakenAt, &hasTags); err != nil {
			t.Fatalf("%s: read snapshot state: %v", label, err)
		}
		if !leaseCleared || !gotTakenAt.Equal(aTakenAt) || hasTags {
			t.Fatalf("%s triggered spurious snapshot refresh: leaseCleared=%t takenAt=%v (want %v) hasTags=%t",
				label, leaseCleared, gotTakenAt, aTakenAt, hasTags)
		}
	}
	wantLangAB := []content.FacetBucket{{Value: "en", Count: 1}, {Value: "fr", Count: 1}}
	absentQ := routed([]content.FacetField{
		{Field: "metadata.language", Type: "string", Limit: 10},
		{Field: "metadata.tags", Type: "string_array", Limit: 10},
	}, a, b)
	absentQ.Declared = map[string][]content.FacetField{a: declared, b: declared}
	absentRes, err := tracedStore.CountFacetsFast(ctx, scope.Organization, absentQ)
	if err != nil {
		t.Fatalf("absent-field per-field read: %v", err)
	}
	if absentRes.AsOf == nil || !absentRes.AsOf.Equal(aTakenAt) || !reflect.DeepEqual(absentRes.Items[0].Buckets, wantLangAB) {
		t.Fatalf("absent-field language = %#v, want snapshot %#v asOf=%v", absentRes, wantLangAB, aTakenAt)
	}
	wantTagsLive := []content.FacetBucket{{Value: "alpha", Count: 1}, {Value: "beta", Count: 1}, {Value: "late", Count: 1}}
	if !reflect.DeepEqual(absentRes.Items[1].Buckets, wantTagsLive) {
		t.Fatalf("absent-field tags = %#v, want live %#v", absentRes.Items[1].Buckets, wantTagsLive)
	}
	assertUnrefreshed("absent-field partial read")

	// Querying ONLY the absent field exercises the zero-matching-keys COALESCE('{}'::jsonb)
	// path: falls back cleanly with AsOf==nil and still triggers no refresh.
	onlyAbsentQ := routed([]content.FacetField{{Field: "metadata.tags", Type: "string_array", Limit: 10}}, a, b)
	onlyAbsentQ.Declared = map[string][]content.FacetField{a: declared, b: declared}
	onlyAbsentRes, err := tracedStore.CountFacetsFast(ctx, scope.Organization, onlyAbsentQ)
	if err != nil {
		t.Fatalf("only-absent-field read: %v", err)
	}
	if onlyAbsentRes.AsOf != nil || !reflect.DeepEqual(onlyAbsentRes.Items[0].Buckets, wantTagsLive) {
		t.Fatalf("only-absent-field = %#v, want live %#v without as_of", onlyAbsentRes, wantTagsLive)
	}
	assertUnrefreshed("only-absent-field read")
}

type mergeTestTracer struct {
	onStart func(sql string, args []any)
}

func (t *mergeTestTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if t.onStart != nil {
		t.onStart(d.SQL, d.Args)
	}
	return ctx
}

func (*mergeTestTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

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

// Owns the collapsed bounded() BeginQuery setup and pipelined hashJoinsOnly
// batching on real PostgreSQL 17: wire round trips drop without changing
// results, isolation, or 55P03/57014 error classification on cold and warm
// connections.
func TestFacetsPipelinedAndBounded(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	pool := adapterPool(t, ctx)
	if err := postgres.EnsureIndexes(ctx, pool); err != nil {
		t.Fatal(err)
	}
	stores := contentStores(pool)
	svc := content.Service{Submissions: stores, Receipts: stores, Materialization: stores, Facets: postgres.RecordStore{Pool: pool}}
	cs := corpus.Service{Store: postgres.Store{Pool: pool}}
	scope := corpus.Scope{Organization: fmt.Sprintf("adapter-facets-rtt-%d", time.Now().UnixNano()), Actions: []string{"corpora:write", "content:write", "content:read"}, Corpora: []string{"*"}}
	c, _, err := cs.Create(ctx, scope, corpus.CreateInput{Key: "rtt", Name: "Facet RTT"})
	if err != nil {
		t.Fatal(err)
	}
	g, err := (postgres.ProjectionStore{Pool: pool}).Generation(ctx, scope.Organization, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	enRecord := publishFaceted(t, ctx, pool, svc, scope, g.ID, c.ID, "one", map[string]any{"metadata.language": "en", "metadata.tags": []string{"sea"}})
	publishFaceted(t, ctx, pool, svc, scope, g.ID, c.ID, "two", map[string]any{"metadata.language": "fr", "metadata.tags": []string{"wind"}})
	var enVersion string
	if err = pool.QueryRow(ctx, `SELECT current_version_id FROM records WHERE organization=$1 AND id=$2`, scope.Organization, enRecord).Scan(&enVersion); err != nil {
		t.Fatal(err)
	}
	// Seed 80 synthetic records in the 1/256 probe prefix so SampleFacets
	// selects a bounded ID range (below != "") and reads projection_metadata
	// without touching projection_metadata_filter_values.
	seedTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer seedTx.Rollback(ctx)
	if _, err = seedTx.Exec(ctx, `SET LOCAL session_replication_role=replica`); err != nil {
		t.Fatal(err)
	}
	if _, err = seedTx.Exec(ctx, `INSERT INTO records(organization,id,corpus_id,namespace,record_key,current_version_id,current_accepted_at)
 SELECT $1,'record_00'||lpad(i::text,62,'0'),$2,'source','probe-'||i,$3,'2026-10-01T00:00:00Z'
 FROM generate_series(1,80) i`, scope.Organization, c.ID, enVersion); err != nil {
		t.Fatal(err)
	}
	if err = seedTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	filteredQ := content.FacetQuery{
		Records: content.RecordQuery{
			CorpusIDs: []string{c.ID},
			FilterRoutes: []content.CatalogFilterRoute{{
				CorpusID:     c.ID,
				GenerationID: g.ID,
				Filters: []corpus.TypedFilter{{
					MetadataFilter: corpus.MetadataFilter{Field: "metadata.language", AnyOf: []any{"en"}},
					Type:           "string",
				}},
			}},
		},
		Fields: []content.FacetField{{Field: "metadata.language", Type: "string", Limit: 10}},
	}
	unfilteredQ := content.FacetQuery{
		Records: content.RecordQuery{
			CorpusIDs:    []string{c.ID},
			FilterRoutes: []content.CatalogFilterRoute{{CorpusID: c.ID, GenerationID: g.ID}},
		},
		Fields: []content.FacetField{{Field: "metadata.language", Type: "string", Limit: 10}},
	}

	var writes atomic.Int64
	tracer := &facetConfigTracer{}
	tracedCfg := pool.Config().Copy()
	tracedCfg.MaxConns = 1
	tracedCfg.ShouldPing = func(context.Context, pgxpool.ShouldPingParams) bool { return false }
	tracedCfg.ConnConfig.Tracer = tracer
	tracedCfg.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return facetWireConn{conn, &writes}, nil
	}
	tracedPool, err := pgxpool.NewWithConfig(ctx, tracedCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer tracedPool.Close()
	tracedStore := postgres.RecordStore{Pool: tracedPool}

	// Two warmup calls ensure both readiness cache and cached-readiness
	// prepared statements are warm before counting wire round trips.
	roundTrips := func(name string, fn func() error) int64 {
		t.Helper()
		for i := range 2 {
			if err := fn(); err != nil {
				t.Fatalf("%s warmup %d: %v", name, i+1, err)
			}
		}
		tracer.reset()
		before := writes.Load()
		if err := fn(); err != nil {
			t.Fatalf("%s measured: %v", name, err)
		}
		return writes.Load() - before
	}

	// Compact postings path: BeginQuery collapses bounded() setup/teardown.
	var wantExact []content.Facet
	if trips := roundTrips("compact CountFacets", func() (err error) {
		wantExact, err = tracedStore.CountFacets(ctx, scope.Organization, filteredQ)
		return err
	}); trips != 4 {
		t.Fatalf("compact CountFacets round trips = %d, want 4", trips)
	}
	var gotFast content.FacetCounts
	if trips := roundTrips("compact CountFacetsFast", func() (err error) {
		gotFast, err = tracedStore.CountFacetsFast(ctx, scope.Organization, filteredQ)
		return err
	}); trips != 5 || !reflect.DeepEqual(gotFast.Items, wantExact) {
		t.Fatalf("compact CountFacetsFast = %#v in %d round trips, want %#v in 5", gotFast.Items, trips, wantExact)
	}
	if !tracer.sawRepeatableReadRO || tracer.sawResetTx || !tracer.sawTxResetZero {
		t.Fatalf("bounded BeginQuery flags = (rr_ro=%t reset=%t zero=%t), want (true, false, true)",
			tracer.sawRepeatableReadRO, tracer.sawResetTx, tracer.sawTxResetZero)
	}
	// SampleFacets: facetSampleBound + BeginQuery + facetRowsSQL + ROLLBACK = 4 RTTs.
	var gotSample content.FacetCounts
	if trips := roundTrips("SampleFacets", func() (err error) {
		gotSample, err = tracedStore.SampleFacets(ctx, scope.Organization, unfilteredQ)
		return err
	}); trips != 4 || gotSample.SampleFraction <= 0 || gotSample.SampleFraction >= 1 {
		t.Fatalf("SampleFacets = %#v in %d round trips, want sampled in 4", gotSample, trips)
	}

	// Switch the generation to the legacy filter-values path (indexed=true) to
	// exercise pipelined hashJoinsOnly + scanFacetRows in one pgx.Batch.
	if _, err = pool.Exec(ctx, `UPDATE projection_metadata SET compact_indexed=false WHERE organization=$1`, scope.Organization); err != nil {
		t.Fatal(err)
	}
	var gotLegacyExact []content.Facet
	if trips := roundTrips("legacy CountFacets", func() (err error) {
		gotLegacyExact, err = tracedStore.CountFacets(ctx, scope.Organization, filteredQ)
		return err
	}); trips != 5 || !reflect.DeepEqual(gotLegacyExact, wantExact) {
		t.Fatalf("legacy CountFacets = %#v in %d round trips, want %#v in 5", gotLegacyExact, trips, wantExact)
	}
	if !tracer.sawHashJoinBatch() {
		t.Fatalf("legacy CountFacets did not pipeline hashJoinsOnly with facet query: batches=%v", tracer.batches)
	}

	var gotLegacyFast content.FacetCounts
	if trips := roundTrips("legacy CountFacetsFast", func() (err error) {
		gotLegacyFast, err = tracedStore.CountFacetsFast(ctx, scope.Organization, filteredQ)
		return err
	}); trips != 6 || !reflect.DeepEqual(gotLegacyFast.Items, wantExact) {
		t.Fatalf("legacy CountFacetsFast = %#v in %d round trips, want %#v in 6", gotLegacyFast.Items, trips, wantExact)
	}
	if !tracer.sawHashJoinBatch() || !tracer.sawRepeatableReadRO || tracer.sawResetTx {
		t.Fatalf("legacy CountFacetsFast trace = (batch=%t rr_ro=%t reset=%t batches=%v)",
			tracer.sawHashJoinBatch(), tracer.sawRepeatableReadRO, tracer.sawResetTx, tracer.batches)
	}

	lockFilterValues := func() func() {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, `LOCK TABLE projection_metadata_filter_values IN ACCESS EXCLUSIVE MODE`); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatal(err)
		}
		return func() {
			if err := tx.Rollback(context.WithoutCancel(ctx)); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Preserve 55P03 (lock_timeout) on both cold and warm connections, without
	// CountFacetsFast misclassifying it as 57014 and falling back to sampling.
	lockCfg := pool.Config().Copy()
	lockCfg.MaxConns = 1
	lockCfg.ShouldPing = func(context.Context, pgxpool.ShouldPingParams) bool { return false }
	lockCfg.ConnConfig.RuntimeParams["lock_timeout"] = "100"
	lockPool, err := pgxpool.NewWithConfig(ctx, lockCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer lockPool.Close()
	lockStore := postgres.RecordStore{Pool: lockPool}

	assertPGCode := func(label string, err error, wantCode string) {
		t.Helper()
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != wantCode {
			t.Fatalf("%s error = %v, want PostgreSQL %s", label, err, wantCode)
		}
	}

	unlock := lockFilterValues()
	_, err = lockStore.CountFacets(ctx, scope.Organization, filteredQ)
	assertPGCode("cold CountFacets lock_timeout", err, "55P03")
	_, err = lockStore.CountFacetsFast(ctx, scope.Organization, filteredQ)
	assertPGCode("cold CountFacetsFast lock_timeout", err, "55P03")
	unlock()

	// After the lock clears, the single pooled connection recovers cleanly and
	// warms its statement cache.
	if got, err := lockStore.CountFacets(ctx, scope.Organization, filteredQ); err != nil || !reflect.DeepEqual(got, wantExact) {
		t.Fatalf("post-lock CountFacets = %#v (%v), want %#v", got, err, wantExact)
	}
	if got, err := lockStore.CountFacetsFast(ctx, scope.Organization, filteredQ); err != nil || !reflect.DeepEqual(got.Items, wantExact) {
		t.Fatalf("post-lock CountFacetsFast = %#v (%v), want %#v", got.Items, err, wantExact)
	}

	unlock = lockFilterValues()
	_, err = lockStore.CountFacets(ctx, scope.Organization, filteredQ)
	assertPGCode("warm CountFacets lock_timeout", err, "55P03")
	_, err = lockStore.CountFacetsFast(ctx, scope.Organization, filteredQ)
	assertPGCode("warm CountFacetsFast lock_timeout", err, "55P03")
	unlock()

	if got, err := lockStore.CountFacets(ctx, scope.Organization, filteredQ); err != nil || !reflect.DeepEqual(got, wantExact) {
		t.Fatalf("post-warm-lock CountFacets = %#v (%v), want %#v", got, err, wantExact)
	}

	// Preserve 57014 (statement_timeout) on both cold and warm connections for
	// pipelined CountFacets.
	stmtCfg := pool.Config().Copy()
	stmtCfg.MaxConns = 1
	stmtCfg.ShouldPing = func(context.Context, pgxpool.ShouldPingParams) bool { return false }
	stmtCfg.ConnConfig.RuntimeParams["lock_timeout"] = "0"
	stmtCfg.ConnConfig.RuntimeParams["statement_timeout"] = "100"
	stmtPool, err := pgxpool.NewWithConfig(ctx, stmtCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer stmtPool.Close()
	stmtStore := postgres.RecordStore{Pool: stmtPool}

	unlock = lockFilterValues()
	_, err = stmtStore.CountFacets(ctx, scope.Organization, filteredQ)
	assertPGCode("cold CountFacets statement_timeout", err, "57014")
	unlock()

	if got, err := stmtStore.CountFacets(ctx, scope.Organization, filteredQ); err != nil || !reflect.DeepEqual(got, wantExact) {
		t.Fatalf("post-stmt-timeout CountFacets = %#v (%v), want %#v", got, err, wantExact)
	}

	unlock = lockFilterValues()
	_, err = stmtStore.CountFacets(ctx, scope.Organization, filteredQ)
	assertPGCode("warm CountFacets statement_timeout", err, "57014")
	unlock()

	if got, err := stmtStore.CountFacets(ctx, scope.Organization, filteredQ); err != nil || !reflect.DeepEqual(got, wantExact) {
		t.Fatalf("post-warm-stmt-timeout CountFacets = %#v (%v), want %#v", got, err, wantExact)
	}

	// Preserve bounded()'s 1s statement_timeout (57014) -> sample fallback on
	// both cold and warm connections even when the pool default is 30s.
	fastCfg := pool.Config().Copy()
	fastCfg.MaxConns = 1
	fastCfg.ShouldPing = func(context.Context, pgxpool.ShouldPingParams) bool { return false }
	fastCfg.ConnConfig.RuntimeParams["lock_timeout"] = "0"
	fastCfg.ConnConfig.RuntimeParams["statement_timeout"] = "30000"
	fastPool, err := pgxpool.NewWithConfig(ctx, fastCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer fastPool.Close()
	fastStore := postgres.RecordStore{Pool: fastPool}

	unlock = lockFilterValues()
	coldFallback, err := fastStore.CountFacetsFast(ctx, scope.Organization, filteredQ)
	unlock()
	if err != nil || coldFallback.SampleFraction <= 0 || coldFallback.SampleFraction >= 1 {
		t.Fatalf("cold CountFacetsFast 57014 fallback = %#v (%v), want sampled fallback", coldFallback, err)
	}
	// Warm up the connection cleanly while unlocked.
	if got, err := fastStore.CountFacetsFast(ctx, scope.Organization, filteredQ); err != nil || got.SampleFraction != 0 || !reflect.DeepEqual(got.Items, wantExact) {
		t.Fatalf("warm exact CountFacetsFast = %#v (%v), want exact %#v", got, err, wantExact)
	}
	unlock = lockFilterValues()
	warmFallback, err := fastStore.CountFacetsFast(ctx, scope.Organization, filteredQ)
	unlock()
	if err != nil || warmFallback.SampleFraction <= 0 || warmFallback.SampleFraction >= 1 {
		t.Fatalf("warm CountFacetsFast 57014 fallback = %#v (%v), want sampled fallback", warmFallback, err)
	}
}

type facetWireConn struct {
	net.Conn
	writes *atomic.Int64
}

func (c facetWireConn) Write(b []byte) (int, error) {
	c.writes.Add(1)
	return c.Conn.Write(b)
}

type facetConfigTracer struct {
	mu                  sync.Mutex
	sawTx               bool
	sawTxResetZero      bool
	sawResetTx          bool
	sawRepeatableReadRO bool
	sawStmt             bool
	stmtTimeout         string
	stmtTimeouts        []string
	txTimeout           string
	workMem             string
	batches             [][]string
}

func (t *facetConfigTracer) reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sawTx, t.sawTxResetZero, t.sawResetTx, t.sawRepeatableReadRO, t.sawStmt = false, false, false, false, false
	t.stmtTimeout, t.txTimeout, t.workMem = "", "", ""
	t.stmtTimeouts = nil
	t.batches = nil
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

func (t *facetConfigTracer) sawHashJoinBatch() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, batch := range t.batches {
		if len(batch) == 2 &&
			strings.Contains(batch[0], "enable_nestloop") &&
			strings.Contains(batch[1], "FROM projection_metadata_filter_values fv") {
			return true
		}
	}
	return false
}

func lastSetLocal(sql, key string) (string, bool) {
	prefix := "SET LOCAL " + key + "='"
	idx := strings.LastIndex(sql, prefix)
	if idx < 0 {
		return "", false
	}
	rest := sql[idx+len(prefix):]
	end := strings.IndexByte(rest, '\'')
	if end < 0 {
		return "", false
	}
	return rest[:end], true
}

func (t *facetConfigTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	t.mu.Lock()
	defer t.mu.Unlock()
	if strings.Contains(d.SQL, "RESET transaction_timeout") {
		t.sawResetTx = true
	}
	if strings.Contains(d.SQL, "BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY") {
		t.sawRepeatableReadRO = true
	}
	if strings.Contains(d.SQL, "SET LOCAL transaction_timeout='0'") {
		t.sawTxResetZero = true
	}
	if v, ok := lastSetLocal(d.SQL, "transaction_timeout"); ok {
		t.sawTx = true
		t.txTimeout = v
	}
	if v, ok := lastSetLocal(d.SQL, "statement_timeout"); ok {
		t.sawStmt = true
		t.stmtTimeout = v
		t.stmtTimeouts = append(t.stmtTimeouts, v)
		if wm, ok := lastSetLocal(d.SQL, "work_mem"); ok {
			t.workMem = wm
		} else {
			t.workMem = ""
		}
	}
	return ctx
}

func (*facetConfigTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (t *facetConfigTracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceBatchStartData) context.Context {
	t.mu.Lock()
	defer t.mu.Unlock()
	if d.Batch == nil {
		return ctx
	}
	sqls := make([]string, 0, len(d.Batch.QueuedQueries))
	for _, q := range d.Batch.QueuedQueries {
		sqls = append(sqls, q.SQL)
	}
	t.batches = append(t.batches, sqls)
	return ctx
}

func (*facetConfigTracer) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}

func (*facetConfigTracer) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

// Unit test for facetConfigTracer parsing of collapsed BeginQuery setup and
// pipelined hashJoinsOnly batch traces without requiring a live database.
func TestFacetConfigTracer(t *testing.T) {
	t.Parallel()
	tracer := &facetConfigTracer{}
	refreshSQL := "BEGIN ISOLATION LEVEL READ COMMITTED READ ONLY; SET LOCAL transaction_timeout='0'; SET LOCAL transaction_timeout='125000'; SET LOCAL statement_timeout='120000'; SET LOCAL plan_cache_mode='force_custom_plan'; SET LOCAL jit='off'; SET LOCAL work_mem='64MB'"
	tracer.TraceQueryStart(context.Background(), nil, pgx.TraceQueryStartData{SQL: refreshSQL})
	if !tracer.sawTx || !tracer.sawTxResetZero || tracer.sawResetTx || !tracer.sawStmt || tracer.txTimeout != "125000" || tracer.stmtTimeout != "120000" || tracer.workMem != "64MB" {
		t.Fatalf("refresh parse = (tx=%t zero=%t reset=%t stmt=%t txTimeout=%q stmtTimeout=%q workMem=%q)",
			tracer.sawTx, tracer.sawTxResetZero, tracer.sawResetTx, tracer.sawStmt, tracer.txTimeout, tracer.stmtTimeout, tracer.workMem)
	}

	sampleSQL := "BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY; SET LOCAL transaction_timeout='0'; SET LOCAL transaction_timeout='6000'; SET LOCAL statement_timeout='1000'; SET LOCAL plan_cache_mode='force_custom_plan'; SET LOCAL jit='off'"
	tracer.TraceQueryStart(context.Background(), nil, pgx.TraceQueryStartData{SQL: sampleSQL})
	if !tracer.sawRepeatableReadRO || !tracer.sawStmtTimeout("1000") || tracer.workMem != "" || tracer.txTimeout != "6000" {
		t.Fatalf("sample parse = (rr_ro=%t stmt1000=%t workMem=%q txTimeout=%q)",
			tracer.sawRepeatableReadRO, tracer.sawStmtTimeout("1000"), tracer.workMem, tracer.txTimeout)
	}

	b := &pgx.Batch{}
	b.Queue(`SELECT set_config('enable_nestloop','off',true)`)
	b.Queue(`SELECT 0::int AS idx,fv.value AS value,count(*)::bigint AS count FROM projection_metadata_filter_values fv`)
	tracer.TraceBatchStart(context.Background(), nil, pgx.TraceBatchStartData{Batch: b})
	if !tracer.sawHashJoinBatch() {
		t.Fatalf("expected hashJoinBatch match, got %v", tracer.batches)
	}
}

// Exercises bounded() BeginQuery setup, pipelined hashJoinsOnly batching, wire
// RTT counts, and cold/warm 55P03 & 57014 error classification through real
// pgxpool and pgx/v5 wire protocol without requiring an external PostgreSQL.
func TestFacetsBoundedAndBatchWire(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	const (
		oidBool      = 16
		oidInt8      = 20
		oidInt4      = 23
		oidText      = 25
		oidTextArray = 1009
		oidJSONB     = 3802
	)

	type injectedErr struct {
		code, msg string
	}
	var (
		mu            sync.Mutex
		parseErr      *injectedErr
		execErr       *injectedErr
		simpleQueries []string
		writes        atomic.Int64
	)
	setFaults := func(pErr, eErr *injectedErr) {
		mu.Lock()
		parseErr, execErr = pErr, eErr
		mu.Unlock()
	}

	paramOIDsFor := func(sql string) []uint32 {
		switch {
		case strings.Contains(sql, "set_config('enable_nestloop'"):
			return nil
		case strings.Contains(sql, "SUM(s.duration_ms)"):
			return []uint32{oidText, oidTextArray}
		case strings.Contains(sql, "facet_legacy_retirement"):
			return []uint32{oidText, oidTextArray, oidTextArray}
		case strings.Contains(sql, "FROM pg_index"), strings.Contains(sql, "NOT filter_indexed"):
			return []uint32{oidText, oidTextArray}
		case strings.Contains(sql, "SELECT count(*) FROM records"):
			return []uint32{oidText, oidTextArray, oidText, oidText}
		case strings.Contains(sql, "FROM projection_metadata_filter_values fv"):
			// $1 org, $2 corpora, $3 corpus, $4 gen, $5 filter field, $6 filter vals, $7 facet field, $8 idx(0), $9 limit
			return []uint32{oidText, oidTextArray, oidText, oidText, oidText, oidTextArray, oidText, oidInt4, oidInt4}
		case strings.Contains(sql, "JOIN projection_metadata pm"):
			// Sample fallback single string field with one AnyOf filter:
			// $1 org, $2 corpora, $3 belowMin, $4 belowMax, $5 corpus, $6 gen, $7 filterJSONB, $8 facetField, $9 idx(0), $10 limit, $11 dateFields
			return []uint32{oidText, oidTextArray, oidText, oidText, oidText, oidText, oidJSONB, oidText, oidInt4, oidInt4, 1007}
		default:
			return nil
		}
	}

	encodeCell := func(oid uint32, text []byte, format int16) []byte {
		if format == 0 {
			return text
		}
		switch oid {
		case oidBool:
			if string(text) == "t" {
				return []byte{1}
			}
			return []byte{0}
		case oidInt4:
			v, _ := strconv.ParseInt(string(text), 10, 32)
			var buf [4]byte
			binary.BigEndian.PutUint32(buf[:], uint32(int32(v)))
			return buf[:]
		case oidInt8:
			v, _ := strconv.ParseInt(string(text), 10, 64)
			var buf [8]byte
			binary.BigEndian.PutUint64(buf[:], uint64(v))
			return buf[:]
		case oidJSONB:
			return append([]byte{1}, text...)
		default:
			return text
		}
	}

	fieldsFor := func(sql string) []pgproto3.FieldDescription {
		col := func(name string, oid uint32) pgproto3.FieldDescription {
			return pgproto3.FieldDescription{Name: []byte(name), DataTypeOID: oid, Format: 0}
		}
		switch {
		case strings.Contains(sql, "set_config('enable_nestloop'"):
			return []pgproto3.FieldDescription{col("set_config", oidText)}
		case strings.Contains(sql, "SUM(s.duration_ms)"):
			return []pgproto3.FieldDescription{col("duration", oidInt8)}
		case strings.Contains(sql, "facet_legacy_retirement"):
			return []pgproto3.FieldDescription{col("ready", oidBool), col("retired", oidBool)}
		case strings.Contains(sql, "FROM pg_index"):
			return []pgproto3.FieldDescription{col("valid", oidBool), col("no_pending", oidBool)}
		case strings.Contains(sql, "NOT filter_indexed"):
			return []pgproto3.FieldDescription{col("no_pending", oidBool)}
		case strings.Contains(sql, "SELECT count(*) FROM records"):
			return []pgproto3.FieldDescription{col("count", oidInt8)}
		default:
			return []pgproto3.FieldDescription{col("idx", oidInt4), col("value", oidJSONB), col("count", oidInt8)}
		}
	}

	rowsFor := func(sql string) [][][]byte {
		switch {
		case strings.Contains(sql, "set_config('enable_nestloop'"):
			return [][][]byte{{[]byte("off")}}
		case strings.Contains(sql, "SUM(s.duration_ms)"):
			return [][][]byte{{[]byte("0")}}
		case strings.Contains(sql, "facet_legacy_retirement"):
			// compact ready=false, legacy retired=false -> routes to legacyPostings (indexed=true).
			return [][][]byte{{[]byte("f"), []byte("f")}}
		case strings.Contains(sql, "FROM pg_index"):
			return [][][]byte{{[]byte("t"), []byte("t")}}
		case strings.Contains(sql, "NOT filter_indexed"):
			return [][][]byte{{[]byte("t")}}
		case strings.Contains(sql, "SELECT count(*) FROM records"):
			// probe=80 -> bound=48000 < 65536 (below != "").
			return [][][]byte{{[]byte("80")}}
		default:
			return [][][]byte{{[]byte("0"), []byte(`"en"`), []byte("2")}}
		}
	}

	serveConn := func(server net.Conn) {
		defer server.Close()
		b := pgproto3.NewBackend(server, server)
		startup, err := b.ReceiveStartupMessage()
		if err != nil {
			return
		}
		if _, ok := startup.(*pgproto3.SSLRequest); ok {
			if _, err = server.Write([]byte{'N'}); err != nil {
				return
			}
			if _, err = b.ReceiveStartupMessage(); err != nil {
				return
			}
		}
		for _, m := range []pgproto3.BackendMessage{
			&pgproto3.AuthenticationOk{},
			&pgproto3.ParameterStatus{Name: "server_version", Value: "17.12"},
			&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"},
			&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"},
			&pgproto3.BackendKeyData{ProcessID: 1, SecretKey: []byte{0, 0, 0, 1}},
			&pgproto3.ReadyForQuery{TxStatus: 'I'},
		} {
			b.Send(m)
		}
		if err = b.Flush(); err != nil {
			return
		}

		stmts := map[string]string{}
		var boundSQL string
		var boundResultFormats []int16
		txStatus := byte('I')
		inPipelineErr := false
		for {
			msg, err := b.Receive()
			if err != nil {
				return
			}
			switch m := msg.(type) {
			case *pgproto3.Terminate:
				return
			case *pgproto3.Query:
				mu.Lock()
				simpleQueries = append(simpleQueries, m.String)
				mu.Unlock()
				parts := strings.Split(m.String, ";")
				for _, part := range parts {
					stmt := strings.TrimSpace(part)
					if stmt == "" {
						continue
					}
					upper := strings.ToUpper(stmt)
					switch {
					case strings.HasPrefix(upper, "BEGIN"):
						txStatus = 'T'
						b.Send(&pgproto3.CommandComplete{CommandTag: []byte("BEGIN")})
					case strings.HasPrefix(upper, "ROLLBACK"):
						txStatus = 'I'
						b.Send(&pgproto3.CommandComplete{CommandTag: []byte("ROLLBACK")})
					case strings.HasPrefix(upper, "SET "):
						b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SET")})
					case strings.HasPrefix(upper, "SELECT "):
						b.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{{Name: []byte("v"), DataTypeOID: oidText}}})
						b.Send(&pgproto3.DataRow{Values: [][]byte{[]byte("ok")}})
						b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
					default:
						b.Send(&pgproto3.CommandComplete{CommandTag: []byte("OK")})
					}
				}
				b.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
				if err = b.Flush(); err != nil {
					return
				}
			case *pgproto3.Parse:
				if inPipelineErr {
					continue
				}
				stmts[m.Name] = m.Query
				mu.Lock()
				fault := parseErr
				mu.Unlock()
				if fault != nil && strings.Contains(m.Query, "FROM projection_metadata_filter_values fv") {
					inPipelineErr = true
					if txStatus == 'T' {
						txStatus = 'E'
					}
					b.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Code: fault.code, Message: fault.msg})
					continue
				}
				b.Send(&pgproto3.ParseComplete{})
			case *pgproto3.Describe:
				if inPipelineErr {
					continue
				}
				sql := stmts[m.Name]
				b.Send(&pgproto3.ParameterDescription{ParameterOIDs: paramOIDsFor(sql)})
				b.Send(&pgproto3.RowDescription{Fields: fieldsFor(sql)})
			case *pgproto3.Bind:
				if inPipelineErr {
					continue
				}
				boundSQL = stmts[m.PreparedStatement]
				boundResultFormats = m.ResultFormatCodes
				b.Send(&pgproto3.BindComplete{})
			case *pgproto3.Execute:
				if inPipelineErr {
					continue
				}
				mu.Lock()
				fault := execErr
				mu.Unlock()
				if fault != nil && strings.Contains(boundSQL, "FROM projection_metadata_filter_values fv") {
					inPipelineErr = true
					if txStatus == 'T' {
						txStatus = 'E'
					}
					b.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Code: fault.code, Message: fault.msg})
					continue
				}
				cols := fieldsFor(boundSQL)
				for _, row := range rowsFor(boundSQL) {
					encoded := make([][]byte, len(row))
					for i, cell := range row {
						var fmtCode int16
						if len(boundResultFormats) == 1 {
							fmtCode = boundResultFormats[0]
						} else if i < len(boundResultFormats) {
							fmtCode = boundResultFormats[i]
						}
						encoded[i] = encodeCell(cols[i].DataTypeOID, cell, fmtCode)
					}
					b.Send(&pgproto3.DataRow{Values: encoded})
				}
				b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
			case *pgproto3.Close:
				if inPipelineErr {
					continue
				}
				b.Send(&pgproto3.CloseComplete{})
			case *pgproto3.Sync:
				inPipelineErr = false
				b.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
				if err = b.Flush(); err != nil {
					return
				}
			}
		}
	}

	newMockPool := func(tracer *facetConfigTracer) (*pgxpool.Pool, *atomic.Int64) {
		t.Helper()
		cfg, err := pgxpool.ParseConfig("postgres://user@127.0.0.1:5432/test?sslmode=disable")
		if err != nil {
			t.Fatal(err)
		}
		var opens atomic.Int64
		cfg.MaxConns = 1
		cfg.ShouldPing = func(context.Context, pgxpool.ShouldPingParams) bool { return false }
		cfg.ConnConfig.Tracer = tracer
		cfg.ConnConfig.DialFunc = func(context.Context, string, string) (net.Conn, error) {
			opens.Add(1)
			client, server := net.Pipe()
			go serveConn(server)
			return facetWireConn{client, &writes}, nil
		}
		p, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		return p, &opens
	}

	q := content.FacetQuery{
		Records: content.RecordQuery{
			CorpusIDs: []string{"corpus-1"},
			FilterRoutes: []content.CatalogFilterRoute{{
				CorpusID:     "corpus-1",
				GenerationID: "gen-1",
				Filters: []corpus.TypedFilter{{
					MetadataFilter: corpus.MetadataFilter{Field: "metadata.language", AnyOf: []any{"en"}},
					Type:           "string",
				}},
			}},
		},
		Fields: []content.FacetField{{Field: "metadata.language", Type: "string", Limit: 10}},
	}
	wantBuckets := []content.Facet{{Field: "metadata.language", Buckets: []content.FacetBucket{{Value: "en", Count: 2}}}}

	tracer := &facetConfigTracer{}
	pool, poolOpens := newMockPool(tracer)
	store := postgres.RecordStore{Pool: pool}

	// Warm wire RTTs for legacy CountFacets: BeginQuery + facetPostingStatus +
	// noPendingFilterValues + SendBatch([hashJoinsOnly, filterValuesSQL]) + ROLLBACK = 5.
	for range 2 {
		got, err := store.CountFacets(ctx, "org-wire", q)
		if err != nil || !reflect.DeepEqual(got, wantBuckets) {
			t.Fatalf("warmup CountFacets = %#v (%v), want %#v", got, err, wantBuckets)
		}
	}
	tracer.reset()
	before := writes.Load()
	gotExact, err := store.CountFacets(ctx, "org-wire", q)
	exactTrips := writes.Load() - before
	if err != nil || !reflect.DeepEqual(gotExact, wantBuckets) || exactTrips != 5 {
		t.Fatalf("warm legacy CountFacets = %#v in %d RTTs (%v), want %#v in 5", gotExact, exactTrips, err, wantBuckets)
	}
	if !tracer.sawHashJoinBatch() {
		t.Fatalf("CountFacets did not batch hashJoinsOnly with facet query: %v", tracer.batches)
	}

	// Warm wire RTTs for legacy CountFacetsFast: facetSnapshotDuration +
	// bounded BeginQuery + facetPostingStatus + noPendingFilterValues +
	// SendBatch([hashJoinsOnly, filterValuesSQL]) + ROLLBACK = 6.
	for range 2 {
		if _, err := store.CountFacetsFast(ctx, "org-wire", q); err != nil {
			t.Fatalf("warmup CountFacetsFast: %v", err)
		}
	}
	tracer.reset()
	mu.Lock()
	simpleQueries = nil
	mu.Unlock()
	before = writes.Load()
	gotFast, err := store.CountFacetsFast(ctx, "org-wire", q)
	fastTrips := writes.Load() - before
	if err != nil || !reflect.DeepEqual(gotFast.Items, wantBuckets) || fastTrips != 6 {
		t.Fatalf("warm legacy CountFacetsFast = %#v in %d RTTs (%v), want %#v in 6", gotFast, fastTrips, err, wantBuckets)
	}
	if !tracer.sawHashJoinBatch() || !tracer.sawRepeatableReadRO || !tracer.sawTxResetZero || tracer.sawResetTx || tracer.txTimeout != "6000" || tracer.stmtTimeout != "1000" || tracer.workMem != "" {
		t.Fatalf("bounded BeginQuery trace = (batch=%t rr_ro=%t zero=%t reset=%t tx=%q stmt=%q wm=%q)",
			tracer.sawHashJoinBatch(), tracer.sawRepeatableReadRO, tracer.sawTxResetZero, tracer.sawResetTx, tracer.txTimeout, tracer.stmtTimeout, tracer.workMem)
	}
	mu.Lock()
	gotSimple := append([]string(nil), simpleQueries...)
	mu.Unlock()
	if len(gotSimple) != 2 || !strings.HasPrefix(gotSimple[0], "BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY; SET LOCAL transaction_timeout='0'; SET LOCAL transaction_timeout='6000'; SET LOCAL statement_timeout='1000';") || strings.ToLower(gotSimple[1]) != "rollback" {
		t.Fatalf("bounded simple queries = %q, want [BeginQuery, rollback] with no RESET", gotSimple)
	}

	// Warm wire RTTs for SampleFacets: facetSampleBound + bounded BeginQuery +
	// facetRowsSQL + ROLLBACK = 4.
	for range 2 {
		if _, err := store.SampleFacets(ctx, "org-wire", q); err != nil {
			t.Fatalf("warmup SampleFacets: %v", err)
		}
	}
	before = writes.Load()
	gotSample, err := store.SampleFacets(ctx, "org-wire", q)
	sampleTrips := writes.Load() - before
	if err != nil || gotSample.SampleFraction <= 0 || gotSample.SampleFraction >= 1 || sampleTrips != 4 {
		t.Fatalf("warm SampleFacets = %#v in %d RTTs (%v), want sampled in 4", gotSample, sampleTrips, err)
	}
	if poolOpens.Load() != 1 {
		t.Fatalf("warm pool opened %d connections, want 1", poolOpens.Load())
	}

	assertPGCode := func(label string, err error, wantCode string) {
		t.Helper()
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != wantCode {
			t.Fatalf("%s error = %v, want PostgreSQL %s", label, err, wantCode)
		}
	}

	// Cold-connection 55P03 during batch Parse: preserved on both CountFacets
	// and CountFacetsFast (never misclassified as 57014/sampled), and pool recovers.
	coldPool, coldOpens := newMockPool(&facetConfigTracer{})
	coldStore := postgres.RecordStore{Pool: coldPool}
	setFaults(&injectedErr{code: "55P03", msg: "canceling statement due to lock timeout"}, nil)
	_, err = coldStore.CountFacets(ctx, "org-wire-cold-lock", q)
	assertPGCode("cold CountFacets 55P03", err, "55P03")
	_, err = coldStore.CountFacetsFast(ctx, "org-wire-cold-lock", q)
	assertPGCode("cold CountFacetsFast 55P03", err, "55P03")

	// Clear fault -> same 1-conn pool recovers and warms statement cache.
	setFaults(nil, nil)
	if got, err := coldStore.CountFacetsFast(ctx, "org-wire-cold-lock", q); err != nil || !reflect.DeepEqual(got.Items, wantBuckets) {
		t.Fatalf("post-cold-55P03 recovery = %#v (%v)", got, err)
	}

	// Warm-connection 55P03 during batch Execute: preserved and recovers cleanly.
	setFaults(nil, &injectedErr{code: "55P03", msg: "canceling statement due to lock timeout"})
	_, err = coldStore.CountFacets(ctx, "org-wire-cold-lock", q)
	assertPGCode("warm CountFacets 55P03", err, "55P03")
	_, err = coldStore.CountFacetsFast(ctx, "org-wire-cold-lock", q)
	assertPGCode("warm CountFacetsFast 55P03", err, "55P03")
	setFaults(nil, nil)
	if got, err := coldStore.CountFacets(ctx, "org-wire-cold-lock", q); err != nil || !reflect.DeepEqual(got, wantBuckets) {
		t.Fatalf("post-warm-55P03 recovery = %#v (%v)", got, err)
	}
	if coldOpens.Load() != 1 {
		t.Fatalf("lock-timeout pool opened %d connections across error recovery, want 1", coldOpens.Load())
	}

	// Cold-connection 57014 during batch Parse: CountFacets returns 57014 and
	// CountFacetsFast classifies it as queryCanceled and falls back to sampling.
	coldStmtPool, stmtOpens := newMockPool(&facetConfigTracer{})
	coldStmtStore := postgres.RecordStore{Pool: coldStmtPool}
	setFaults(&injectedErr{code: "57014", msg: "canceling statement due to statement timeout"}, nil)
	_, err = coldStmtStore.CountFacets(ctx, "org-wire-cold-stmt", q)
	assertPGCode("cold CountFacets 57014", err, "57014")
	gotFallback, err := coldStmtStore.CountFacetsFast(ctx, "org-wire-cold-stmt", q)
	if err != nil || gotFallback.SampleFraction <= 0 || gotFallback.SampleFraction >= 1 {
		t.Fatalf("cold CountFacetsFast 57014 fallback = %#v (%v), want sampled", gotFallback, err)
	}

	// Warm up, then inject warm-connection 57014 during batch Execute.
	setFaults(nil, nil)
	if got, err := coldStmtStore.CountFacetsFast(ctx, "org-wire-cold-stmt", q); err != nil || got.SampleFraction != 0 {
		t.Fatalf("warm exact after 57014 = %#v (%v)", got, err)
	}
	setFaults(nil, &injectedErr{code: "57014", msg: "canceling statement due to statement timeout"})
	_, err = coldStmtStore.CountFacets(ctx, "org-wire-cold-stmt", q)
	assertPGCode("warm CountFacets 57014", err, "57014")
	gotWarmFallback, err := coldStmtStore.CountFacetsFast(ctx, "org-wire-cold-stmt", q)
	if err != nil || gotWarmFallback.SampleFraction <= 0 || gotWarmFallback.SampleFraction >= 1 {
		t.Fatalf("warm CountFacetsFast 57014 fallback = %#v (%v), want sampled", gotWarmFallback, err)
	}
	setFaults(nil, nil)
	if got, err := coldStmtStore.CountFacets(ctx, "org-wire-cold-stmt", q); err != nil || !reflect.DeepEqual(got, wantBuckets) {
		t.Fatalf("post-warm-57014 recovery = %#v (%v)", got, err)
	}
	if stmtOpens.Load() != 1 {
		t.Fatalf("statement-timeout pool opened %d connections across error recovery, want 1", stmtOpens.Load())
	}
}
