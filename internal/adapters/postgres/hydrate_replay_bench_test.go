package postgres_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

type hydrationReplayTimer struct {
	rtt                                   time.Duration
	exchanges, exports, lookups, rechecks atomic.Int64
	snapshot, query, acquire, recheck     atomic.Int64
	gets, bytes, blob, excerpt, cut       atomic.Int64
}

type hydrationReplayQuery struct {
	start time.Time
	dest  *atomic.Int64
}

type hydrationReplayQueryKey struct{}
type hydrationReplayAcquireKey struct{}

func (m *hydrationReplayTimer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	m.exchanges.Add(1)
	var dest *atomic.Int64
	switch {
	case strings.Contains(d.SQL, "hits AS MATERIALIZED"):
		m.lookups.Add(1)
		dest = &m.query
	case strings.Contains(d.SQL, "SELECT c.n,r.corpus_id"):
		m.rechecks.Add(1)
		dest = &m.recheck
	case strings.Contains(d.SQL, "SET TRANSACTION SNAPSHOT"), d.SQL == "ROLLBACK":
		dest = &m.snapshot
	case strings.HasPrefix(d.SQL, "BEGIN"), strings.Contains(d.SQL, "pg_export_snapshot()"):
		m.exports.Add(1)
		dest = &m.snapshot
	}
	return m.startExchange(ctx, dest)
}

func (*hydrationReplayTimer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	if q := ctx.Value(hydrationReplayQueryKey{}).(hydrationReplayQuery); q.dest != nil {
		q.dest.Add(int64(time.Since(q.start)))
	}
}

func (m *hydrationReplayTimer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	m.exchanges.Add(1)
	m.exports.Add(1)
	return m.startExchange(ctx, &m.snapshot)
}

func (m *hydrationReplayTimer) startExchange(ctx context.Context, dest *atomic.Int64) context.Context {
	start := time.Now()
	if m.rtt > 0 {
		timer := time.NewTimer(m.rtt)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
		}
	}
	return context.WithValue(ctx, hydrationReplayQueryKey{}, hydrationReplayQuery{start, dest})
}
func (*hydrationReplayTimer) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}
func (m *hydrationReplayTimer) TraceBatchEnd(ctx context.Context, conn *pgx.Conn, _ pgx.TraceBatchEndData) {
	m.TraceQueryEnd(ctx, conn, pgx.TraceQueryEndData{})
}

func (*hydrationReplayTimer) TraceAcquireStart(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireStartData) context.Context {
	return context.WithValue(ctx, hydrationReplayAcquireKey{}, time.Now())
}
func (m *hydrationReplayTimer) TraceAcquireEnd(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireEndData) {
	m.acquire.Add(int64(time.Since(ctx.Value(hydrationReplayAcquireKey{}).(time.Time))))
}

func (*hydrationReplayTimer) OnStart(context.Context, sdktrace.ReadWriteSpan) {}
func (*hydrationReplayTimer) Shutdown(context.Context) error                  { return nil }
func (*hydrationReplayTimer) ForceFlush(context.Context) error                { return nil }
func (m *hydrationReplayTimer) OnEnd(span sdktrace.ReadOnlySpan) {
	if span.Name() != "content.hydrate.excerpts" {
		return
	}
	m.excerpt.Add(int64(span.EndTime().Sub(span.StartTime())))
	for _, attr := range span.Attributes() {
		if attr.Key == "quivr.excerpt.cut_ns" {
			m.cut.Add(attr.Value.AsInt64())
		}
	}
}

type hydrationReplayBlobs struct {
	content.Blobs
	url    string
	client *http.Client
	m      *hydrationReplayTimer
}

func (s hydrationReplayBlobs) Read(ctx context.Context, blob content.Blob) ([]byte, error) {
	start := time.Now()
	defer func() { s.m.blob.Add(int64(time.Since(start))) }()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.url+"/"+blob.Key, nil)
	if err != nil {
		return nil, err
	}
	s.m.gets.Add(1)
	res, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, content.ErrArtifactMissing
	}
	if res.ContentLength != blob.Size {
		return nil, content.ErrArtifactCorrupt
	}
	data := make([]byte, blob.Size)
	n, err := io.ReadFull(content.VerifiedReader(res.Body, blob), data)
	s.m.bytes.Add(int64(n))
	return data, err
}

// BenchmarkHydrateMultiLegReplay replays two batches from four ranked legs
// with shared candidates, inline leads, and an enforced ACL. It uses real SQL
// with four pool connections available for sharding and a loopback canonical
// object server. Cold and warm refer to Quivr's blob cache. Dependency timing
// sums work across concurrent shards/reads, while p50/p95 are wall time.
// QUIVR_HYDRATION_REPLAY_RTT optionally adds a fixed delay to each traced SQL
// execution or batch, to distinguish savings on a remote connection from
// loopback CPU. Counts exclude connection setup and statement preparation.
func BenchmarkHydrateMultiLegReplay(b *testing.B) {
	var rtt time.Duration
	if raw := os.Getenv("QUIVR_HYDRATION_REPLAY_RTT"); raw != "" {
		var err error
		rtt, err = time.ParseDuration(raw)
		if err != nil || rtt < 0 {
			b.Fatalf("invalid QUIVR_HYDRATION_REPLAY_RTT %q", raw)
		}
	}
	ctx := visibility.WithPrincipals(b.Context(), []string{"reader"})
	pool := adapterPool(b, ctx)
	f := newLeadFixture(b, ctx, pool, 30)
	if _, err := pool.Exec(ctx, `UPDATE records SET record_acl=CASE WHEN id=$2
		THEN ARRAY['other'] ELSE ARRAY['reader'] END WHERE organization=$1`, f.org, f.records[0].id); err != nil {
		b.Fatal(err)
	}
	all := f.candidates(true)
	var waves [][]content.Candidate
	for _, start := range []int{0, 36} {
		seen := map[string]bool{}
		var wave []content.Candidate
		for leg := range 4 {
			offset := start + 9*leg
			for _, c := range all[offset : offset+10] {
				if !seen[c.SegmentID] {
					seen[c.SegmentID] = true
					wave = append(wave, c)
				}
			}
		}
		waves = append(waves, wave)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := f.objects.Read(r.Context(), content.Blob{Key: strings.TrimPrefix(r.URL.Path, "/")})
		if err != nil {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	}))
	defer server.Close()
	server.Client().Transport.(*http.Transport).MaxIdleConnsPerHost = 16

	// A single PostgreSQL statement provides the parity reference (sharding
	// requires at least eight pool slots). The comparison is outside timing.
	cfg := pool.Config().Copy()
	cfg.MaxConns = 4
	single, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		b.Fatal(err)
	}
	defer single.Close()
	ref := content.Service{Baseline: postgres.ProjectionStore{Pool: single}, Blobs: f.objects}
	want := make([]map[int]content.Hydrated, len(waves))
	for i, cs := range waves {
		want[i], err = ref.Hydrate(ctx, f.scope, cs)
		if err != nil {
			b.Fatal(err)
		}
	}
	if len(want[0]) != len(waves[0])-len(f.records[0].segments) || len(want[1]) != len(waves[1]) {
		b.Fatal("fixture must exclude exactly one record by ACL")
	}

	for _, mode := range []string{"cold", "warm"} {
		b.Run(mode, func(b *testing.B) {
			metrics := &hydrationReplayTimer{rtt: rtt}
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(metrics))
			ctx, span := provider.Tracer("quivr").Start(ctx, "hydrate.replay")
			defer span.End()

			cfg := pool.Config().Copy()
			cfg.MaxConns = 16
			cfg.ConnConfig.Tracer = metrics
			observed, err := pgxpool.NewWithConfig(ctx, cfg)
			if err != nil {
				b.Fatal(err)
			}
			defer observed.Close()
			reader := content.Service{
				Baseline: postgres.ProjectionStore{Pool: observed},
				Blobs:    hydrationReplayBlobs{f.objects, server.URL, server.Client(), metrics},
			}
			const cacheBytes = 4 << 20
			reader.BlobCache = content.NewHydrationBlobCache(cacheBytes)
			run := func(check bool) {
				for i, cs := range waves {
					got, err := reader.Hydrate(ctx, f.scope, cs)
					if err != nil || len(got) != len(want[i]) || (check && !reflect.DeepEqual(got, want[i])) {
						b.Fatalf("wave %d: got %d candidates, want %d with exact hydration parity: %v", i, len(got), len(want[i]), err)
					}
				}
			}
			run(true)
			*metrics = hydrationReplayTimer{rtt: rtt}
			samples := make([]time.Duration, b.N)
			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				if mode == "cold" {
					b.StopTimer()
					reader.BlobCache = content.NewHydrationBlobCache(cacheBytes)
					b.StartTimer()
				}
				start := time.Now()
				run(false)
				samples[i] = time.Since(start)
			}
			b.StopTimer()
			slices.Sort(samples)
			b.ReportMetric(float64(samples[(len(samples)+1)/2-1].Nanoseconds())/1000, "p50_us")
			b.ReportMetric(float64(samples[(95*len(samples)+99)/100-1].Nanoseconds())/1000, "p95_us")
			for _, m := range []struct {
				unit  string
				value *atomic.Int64
				scale float64
			}{
				{"pg_exchange/op", &metrics.exchanges, 1}, {"export_exchange/op", &metrics.exports, 1},
				{"lookup/op", &metrics.lookups, 1}, {"recheck/op", &metrics.rechecks, 1},
				{"pg_lookup_us/op", &metrics.query, 1000}, {"pg_snapshot_us/op", &metrics.snapshot, 1000},
				{"pool_acquire_us/op", &metrics.acquire, 1000}, {"recheck_us/op", &metrics.recheck, 1000},
				{"blob_get/op", &metrics.gets, 1}, {"blob_B/op", &metrics.bytes, 1}, {"blob_us/op", &metrics.blob, 1000},
				{"excerpt_us/op", &metrics.excerpt, 1000}, {"slice_us/op", &metrics.cut, 1000},
			} {
				b.ReportMetric(float64(m.value.Load())/float64(b.N)/m.scale, m.unit)
			}
		})
	}
}

// projectedPassages carries the immutable fixture bytes and their identities
// as the projection would. Canonical hydration supplies only the baseline for
// measuring parity and identifying each fixture Version.
func projectedPassages(candidates []content.Candidate, canonical map[int]content.Hydrated) []content.Candidate {
	out := slices.Clone(candidates)
	for i, c := range out {
		h, ok := canonical[i]
		if !ok {
			continue
		}
		p := h.Segment
		d := &content.DisplayPayload{
			GenerationID: c.GenerationID, VersionID: h.VersionID, SegmentationID: h.SegmentationID,
			RecordID: h.RecordID, SegmentID: p.ID, Title: h.Title, CommonMetadata: h.CommonMetadata,
			Ordinal: p.Derivation.Ordinal, TotalPassages: h.TotalPassages,
			PartKey: p.PartKey, Start: p.Start, End: p.End, Region: p.Derivation.Region,
		}
		if h.Lead != nil {
			d.LeadSegmentID, d.LeadText = h.Lead.SegmentID, h.Lead.Text
		}
		c.VersionID, c.Text, c.DisplayPayload = h.VersionID, p.Text, d
		out[i] = c
	}
	return out
}

// BenchmarkHybridLeanHydration compares complete hydration on the same
// admitted 198 passages, with cold Quivr blob reads through a loopback HTTP
// endpoint. The 48-slot pool permits all twelve canonical hydration shards.
func BenchmarkHybridLeanHydration(b *testing.B) {
	ctx := visibility.WithPrincipals(b.Context(), []string{"reader"})
	pool := adapterPool(b, ctx)
	f := newLeadFixture(b, ctx, pool, 61)
	if _, err := pool.Exec(ctx, `UPDATE records SET record_acl=ARRAY['reader'] WHERE organization=$1`, f.org); err != nil {
		b.Fatal(err)
	}
	for _, table := range []string{"segments", "segmentations", "record_versions", "records"} {
		if _, err := pool.Exec(ctx, "VACUUM (ANALYZE) "+table); err != nil {
			b.Fatal(err)
		}
	}
	canonical := f.candidates(true)
	canonical = canonical[:len(canonical)-2] // exclude the packed multipart fixture
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := f.objects.Read(r.Context(), content.Blob{Key: strings.TrimPrefix(r.URL.Path, "/")})
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		_, _ = w.Write(data)
	}))
	defer server.Close()
	server.Client().Transport.(*http.Transport).MaxIdleConnsPerHost = 128
	metrics := &hydrationReplayTimer{}
	cfg := pool.Config().Copy()
	cfg.MaxConns = 48
	cfg.ConnConfig.Tracer = metrics
	observed, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		b.Fatal(err)
	}
	defer observed.Close()
	reader := content.Service{
		Baseline: postgres.ProjectionStore{Pool: observed},
		Blobs:    hydrationReplayBlobs{f.objects, server.URL, server.Client(), metrics},
	}
	want, err := reader.Hydrate(ctx, f.scope, canonical)
	if err != nil || len(want) != len(canonical) {
		b.Fatalf("canonical fixture hydrated %d/%d: %v", len(want), len(canonical), err)
	}
	projected := projectedPassages(canonical, want)
	for _, op := range []struct {
		name       string
		candidates []content.Candidate
	}{{"canonical", canonical}, {"hot", projected}} {
		b.Run(op.name, func(b *testing.B) {
			got, err := reader.Hydrate(ctx, f.scope, op.candidates)
			if err != nil || !reflect.DeepEqual(got, want) {
				b.Fatalf("hydration parity returned %d/%d candidates: %v", len(got), len(want), err)
			}
			metrics.exchanges.Store(0)
			metrics.gets.Store(0)
			b.ReportAllocs()
			for b.Loop() {
				got, err := reader.Hydrate(ctx, f.scope, op.candidates)
				if err != nil || len(got) != len(want) {
					b.Fatalf("hydrated %d/%d candidates: %v", len(got), len(want), err)
				}
			}
			b.ReportMetric(float64(metrics.exchanges.Load())/float64(b.N), "queries/op")
			b.ReportMetric(float64(metrics.gets.Load())/float64(b.N), "blob_gets/op")
		})
	}
}

// The database owns serving state and the digest. The test submits the same
// stale projection payload after changing each authority, then forces a
// grant revocation while a mixed batch is waiting on canonical object bytes.
func TestHotFenceHydration(t *testing.T) {
	parallelAdapterTest(t)
	ctx := visibility.WithPrincipals(t.Context(), []string{"reader"})
	pool := adapterPool(t, ctx)
	f := newLeadFixture(t, ctx, pool, 1)
	r := f.records[0]
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	var corpusID, versionID string
	if err := pool.QueryRow(ctx, `SELECT corpus_id,current_version_id FROM records WHERE organization=$1 AND id=$2`, f.org, r.id).Scan(&corpusID, &versionID); err != nil {
		t.Fatal(err)
	}
	acceptedAt := time.Date(2026, 10, 2, 3, 4, 5, 0, time.UTC)
	exec(`UPDATE accepted_revisions SET accepted_at=$3 WHERE organization=$1 AND record_id=$2`, f.org, r.id, acceptedAt)
	exec(`UPDATE record_versions SET extensions=jsonb_set(coalesce(extensions,'{}'::jsonb),
	 '{quivr.metadata}', '{"data":{"language":"en"}}') WHERE organization=$1 AND id=$2`, f.org, versionID)
	grants := postgres.VisibilityStore{Pool: pool}
	setGrant := func(access string) {
		t.Helper()
		if err := grants.SetGrant(ctx, f.org, corpusID, "adapter", visibility.Grant{Visibility: access}); err != nil {
			t.Fatal(err)
		}
	}
	setGrant("public")
	trace := &leadStatementCounter{}
	cfg := pool.Config().Copy()
	cfg.ConnConfig.Tracer = trace
	observed, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer observed.Close()

	metrics := &hydrationReplayTimer{}
	var onGet atomic.Pointer[func()]
	var corrupt atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if hook := onGet.Load(); hook != nil {
			(*hook)()
		}
		b, err := f.objects.Read(req.Context(), content.Blob{Key: strings.TrimPrefix(req.URL.Path, "/")})
		if err != nil {
			http.NotFound(w, req)
			return
		}
		if corrupt.Load() {
			b = slices.Clone(b)
			b[0] ^= 1
		}
		_, _ = w.Write(b)
	}))
	defer server.Close()
	reader := content.Service{Baseline: postgres.ProjectionStore{Pool: observed},
		Blobs: hydrationReplayBlobs{f.objects, server.URL, server.Client(), metrics}}
	legacy := []content.Candidate{{SegmentID: r.segments[1].ID, VersionID: versionID, GenerationID: f.generation, IncludeLead: true},
		{SegmentID: f.records[1].segments[0].ID, GenerationID: f.generation}}
	want, err := reader.Hydrate(ctx, f.scope, legacy)
	if err != nil || len(want) != len(legacy) {
		t.Fatalf("canonical fixture hydrated %d/%d: %v", len(want), len(legacy), err)
	}
	if h := want[0]; h.CorpusID != corpusID || h.Namespace != "adapter" || h.RecordKey != "record-0" || !h.AcceptedAt.Equal(acceptedAt) {
		t.Fatalf("canonical hit source = (%q, %q, %q), accepted_at = %v, want (%q, adapter, record-0) at %v",
			h.CorpusID, h.Namespace, h.RecordKey, h.AcceptedAt, corpusID, acceptedAt)
	}
	projected := projectedPassages(legacy, want)
	hydrate := func(cs []content.Candidate) (map[int]content.Hydrated, error) {
		t.Helper()
		trace.reset()
		metrics.gets.Store(0)
		return reader.Hydrate(ctx, f.scope, cs)
	}
	check := func(cs []content.Candidate, expected map[int]content.Hydrated, gets int64) {
		t.Helper()
		got, err := hydrate(cs)
		if err != nil || !reflect.DeepEqual(got, expected) || metrics.gets.Load() != gets {
			t.Fatalf("hydrated %d hits, want %d with exact hydration parity, Blob GETs=%d want %d: %v", len(got), len(expected), metrics.gets.Load(), gets, err)
		}
	}
	top := map[int]content.Hydrated{0: want[0]}
	check(projected[:1], top, 0)
	if trace.n.Load() != 1 {
		t.Fatalf("hot hydration used %d PG queries, want 1", trace.n.Load())
	}

	check(legacy[:1], top, 1)
	tampered := slices.Clone(projected[:1])
	tampered[0].Text = "unverified projection text"
	check(tampered, top, 1)
	corrupt.Store(true)
	if got, err := hydrate(tampered); !errors.Is(err, content.ErrArtifactCorrupt) || len(got) != 0 {
		t.Fatalf("corrupt canonical fallback returned %d hits, error=%v", len(got), err)
	}
	corrupt.Store(false)
	forgedLead := slices.Clone(projected[:1])
	display := *forgedLead[0].DisplayPayload
	display.LeadText = "unverified projection lead"
	forgedLead[0].DisplayPayload = &display
	check(forgedLead, top, 1)

	compact := slices.Clone(projected[:1])
	compact[0].DisplayPayload = &content.DisplayPayload{
		Compact: true, VersionID: versionID, LeadSegmentID: display.LeadSegmentID, LeadText: projected[0].DisplayPayload.LeadText,
	}
	check(compact, top, 0)
	if trace.n.Load() != 1 {
		t.Fatalf("compact hot hydration used %d PG queries, want 1", trace.n.Load())
	}
	setMetadata := func(data string) {
		exec(`UPDATE record_versions SET extensions=jsonb_set(extensions,'{quivr.metadata,data}',$3::jsonb)
		 WHERE organization=$1 AND id=$2`, f.org, versionID, data)
	}
	for _, data := range []string{`{}`, `[]`} {
		setMetadata(data)
		got, err := hydrate(compact)
		if err != nil || len(got) != 1 || len(got[0].CommonMetadata) != 0 || metrics.gets.Load() != 0 {
			t.Fatalf("hot hydration with inline metadata %s returned %d hits, metadata %s, Blob GETs=%d: %v", data, len(got), got[0].CommonMetadata, metrics.gets.Load(), err)
		}
	}
	setMetadata(`{"language":"en"}`)
	unversioned := slices.Clone(compact)
	unversioned[0].VersionID = ""
	check(unversioned, top, 0)
	tamperedCompact := slices.Clone(compact)
	tamperedCompact[0].Text = "unverified compact passage"
	check(tamperedCompact, top, 1)
	forgedCompactLead := slices.Clone(compact)
	forgedCompactLead[0].DisplayPayload = &content.DisplayPayload{
		Compact: true, LeadSegmentID: display.LeadSegmentID, LeadText: "unverified compact lead",
	}
	check(forgedCompactLead, top, 1)
	forgedCompactLead[0].DisplayPayload.LeadSegmentID = r.segments[2].ID
	check(forgedCompactLead, top, 1)
	check(projected, want, 0) // the multi-range passage verifies inline, without its Manifest
	if trace.n.Load() != 1 {
		t.Fatalf("hot multi-range hydration used %d PG queries, want 1", trace.n.Load())
	}
	// An unverified multi-range passage still reads its canonical Manifest.
	mixed := slices.Clone(projected)
	mixed[1].Text = "unverified multipart projection"
	check(mixed, want, 1)

	setGrant("restricted")
	check(projected[:1], map[int]content.Hydrated{}, 0)
	exec(`UPDATE records SET record_acl=ARRAY['reader'] WHERE organization=$1 AND id=$2`, f.org, r.id)
	check(projected[:1], top, 0)
	setGrant("public")
	exec(`UPDATE records SET record_acl=ARRAY['other'] WHERE organization=$1 AND id=$2`, f.org, r.id)
	check(projected[:1], map[int]content.Hydrated{}, 0)
	exec(`UPDATE records SET record_acl=NULL WHERE organization=$1 AND id=$2`, f.org, r.id)
	check(projected[:1], top, 0)

	var revoke sync.Once
	revokeOnGet := func() {
		revoke.Do(func() {
			if err := grants.DeleteGrant(ctx, f.org, corpusID, "adapter"); err != nil {
				t.Error(err)
			}
		})
	}
	onGet.Store(&revokeOnGet)
	if got, err := hydrate(mixed); err != nil || len(got) != 0 || metrics.gets.Load() == 0 {
		t.Fatalf("mixed batch after mid-flight source revocation returned %d hits, did %d GETs: %v", len(got), metrics.gets.Load(), err)
	}
	onGet.Store(nil)
	setGrant("public")

	var changeACL sync.Once
	revokeRecordOnGet := func() {
		changeACL.Do(func() {
			if _, err := pool.Exec(ctx, `UPDATE records SET record_acl=ARRAY['other'] WHERE organization=$1 AND id=$2`, f.org, r.id); err != nil {
				t.Error(err)
			}
		})
	}
	onGet.Store(&revokeRecordOnGet)
	check(mixed, map[int]content.Hydrated{1: want[1]}, 1)
	onGet.Store(nil)
	exec(`UPDATE records SET record_acl=NULL WHERE organization=$1 AND id=$2`, f.org, r.id)
	check(projected[:1], top, 0)

	exec(`INSERT INTO record_versions (organization,id,record_id,slot,digest,acceptance_order,source_position,text_blob_id,manifest_blob_id,provenance,baseline_ready)
 SELECT organization,'replacement-version',record_id,'replacement',digest,acceptance_order+1,source_position,text_blob_id,manifest_blob_id,provenance,true
 FROM record_versions WHERE organization=$1 AND id=$2`, f.org, versionID)
	for _, change := range []struct{ name, apply, undo string }{
		{"withdrawn", `UPDATE records SET withdrawn=true WHERE organization=$1 AND id=$2`, `UPDATE records SET withdrawn=false WHERE organization=$1 AND id=$2`},
		{"tombstoned", `INSERT INTO tombstones(organization,record_id) VALUES($1,$2)`, `DELETE FROM tombstones WHERE organization=$1 AND record_id=$2`},
		{"stale", `UPDATE records SET current_version_id='replacement-version' WHERE organization=$1 AND id=$2`, `UPDATE records SET current_version_id=$3 WHERE organization=$1 AND id=$2`},
		{"quarantined", `UPDATE record_versions SET quarantined=true WHERE organization=$1 AND record_id=$2`, `UPDATE record_versions SET quarantined=false WHERE organization=$1 AND record_id=$2`},
		{"unready", `UPDATE record_versions SET baseline_ready=false WHERE organization=$1 AND record_id=$2`, `UPDATE record_versions SET baseline_ready=true WHERE organization=$1 AND record_id=$2`},
	} {
		t.Run(change.name, func(t *testing.T) {
			exec(change.apply, f.org, r.id)
			check(projected[:1], map[int]content.Hydrated{}, 0)
			check(compact, map[int]content.Hydrated{}, 0)
			args := []any{f.org, r.id}
			if change.name == "stale" {
				args = append(args, versionID)
			}
			exec(change.undo, args...)
			check(projected[:1], top, 0)
		})
	}

	// Legacy segmentation writers can name the lead without caching its digest.
	exec(`UPDATE segmentations SET lead_text_sha256=NULL WHERE organization=$1 AND id=$2`, f.org, r.segmentationID)
	check(projected[:1], top, 0)
	check(forgedLead, top, 1)

	// A previous writer's media replacement advances materialized_at without
	// touching the cached image flag. The final Version must still serve media.
	var hasCurrentNoImageHint bool
	if err := pool.QueryRow(ctx, `SELECT COALESCE(has_image_parts IS FALSE AND image_parts_materialized_at=materialized_at,false)
 FROM record_versions WHERE organization=$1 AND id=$2`, f.org, versionID).Scan(&hasCurrentNoImageHint); err != nil || !hasCurrentNoImageHint {
		t.Fatalf("Version %s needs a current no-image hint before republishing: %t, err=%v", versionID, hasCurrentNoImageHint, err)
	}
	exec(`INSERT INTO version_blob_parts(organization,version_id,part_key,blob_id,role,media_type,byte_length,sha256)
 VALUES($1,$2,'image','image-blob','image','image/png',1,$3)`, f.org, versionID, content.Hash([]byte{1}))
	exec(`UPDATE record_versions SET materialized_at=materialized_at + interval '1 microsecond' WHERE organization=$1 AND id=$2`, f.org, versionID)
	withImage, err := reader.Hydrate(ctx, f.scope, legacy[:1])
	hit, ok := withImage[0]
	if err != nil || len(withImage) != 1 || !ok || hit.Media == nil || hit.Media.BlobID != "image-blob" {
		t.Fatalf("Version %s: canonical hydration lost republished image: %+v, err=%v", versionID, withImage, err)
	}
	check(projected[:1], withImage, 0)
	if trace.n.Load() != 1 {
		t.Fatalf("text hit with a republished image used %d PG queries, want 1", trace.n.Load())
	}
}

// multiRangeFixture adds, to the lead fixture's two-range packed Record, a
// Record whose lead joins three multibyte ranges, and returns IncludeLead
// candidates for both leads, both later passages and a plain text passage.
func multiRangeFixture(tb testing.TB, ctx context.Context, pool *pgxpool.Pool, f leadFixture) []content.Candidate {
	tb.Helper()
	parts := []string{"Ωmega ✓ opening of the triple", "第三 middle ⁂ part", "closing 🎧 range", "an ordinary later passage"}
	manifest := content.Manifest{Kind: "manifest"}
	for k, text := range parts {
		manifest.Parts = append(manifest.Parts, content.Part{Key: "q" + strconv.Itoa(k+1), Role: "body", Content: content.Text{Kind: "text", Text: text}})
	}
	runes := func(k int) int { return len([]rune(parts[k])) }
	triple := f.publish("triple-record", manifest, []content.SegmentInput{
		{PartKey: "q1", Start: 6, End: runes(0), SourceRanges: []content.SourceRange{
			{PartKey: "q1", Start: 6, End: runes(0)}, {PartKey: "q2", Start: 0, End: runes(1)}, {PartKey: "q3", Start: 8, End: runes(2)},
		}, SourceSeparator: " ⁂ "},
		{PartKey: "q4", End: runes(3)},
	})
	packed := f.records[1]
	var cs []content.Candidate
	for _, id := range []string{packed.segments[0].ID, triple.segments[0].ID, packed.segments[1].ID, triple.segments[1].ID, f.records[0].segments[1].ID} {
		cs = append(cs, content.Candidate{SegmentID: id, GenerationID: f.generation, IncludeLead: true})
	}
	if _, err := pool.Exec(ctx, `UPDATE records SET record_acl=ARRAY['reader'] WHERE organization=$1`, f.org); err != nil {
		tb.Fatal(err)
	}
	return cs
}

// Multi-range passages verify inline against their fenced digest, and a
// verified passage whose projected lead is missing or forged keeps its text:
// only the canonical lead is hydrated, under the same fences and recheck.
func TestHotHydrateMultiRangeAndDecoupledLeads(t *testing.T) {
	parallelAdapterTest(t)
	ctx := visibility.WithPrincipals(t.Context(), []string{"reader"})
	pool := adapterPool(t, ctx)
	f := newLeadFixture(t, ctx, pool, 1)
	canonical := multiRangeFixture(t, ctx, pool, f)
	observed, trace := leadCountedPool(t, ctx, pool)
	metrics := &hydrationReplayTimer{}
	passageOnly := []byte("a later passage of the packed record") // packed.segments[1]'s own Part
	var hide, corrupt atomic.Bool
	var onGet atomic.Pointer[func()]
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if hook := onGet.Load(); hook != nil {
			(*hook)()
		}
		b, err := f.objects.Read(req.Context(), content.Blob{Key: strings.TrimPrefix(req.URL.Path, "/")})
		if err != nil || hide.Load() && string(b) == string(passageOnly) {
			http.NotFound(w, req)
			return
		}
		if corrupt.Load() {
			b = slices.Clone(b)
			b[0] ^= 1
		}
		_, _ = w.Write(b)
	}))
	defer server.Close()
	reader := content.Service{Baseline: postgres.ProjectionStore{Pool: observed},
		Blobs: hydrationReplayBlobs{f.objects, server.URL, server.Client(), metrics}}
	want, err := reader.Hydrate(ctx, f.scope, canonical)
	if err != nil || len(want) != len(canonical) {
		t.Fatalf("canonical fixture hydrated %d/%d: %v", len(want), len(canonical), err)
	}
	for at, ranges := range map[int]int{0: 2, 1: 3} {
		p := want[at].Segment
		if len(p.Derivation.SourceRanges) != ranges || len(p.SourceExcerpts) != ranges || p.AnchorText() != p.SourceExcerpts[0].Text ||
			!strings.HasPrefix(p.Text, p.AnchorText()) || want[at+2].Lead == nil || want[at+2].Lead.Text != p.Text {
			t.Fatalf("canonical %d-range passage %+v, lead of next passage %+v", ranges, p, want[at+2].Lead)
		}
	}
	projected := projectedPassages(canonical, want)
	type cost struct{ queries, lookups, rechecks, gets int64 }
	hydrate := func(t *testing.T, cs []content.Candidate) (map[int]content.Hydrated, cost, error) {
		t.Helper()
		trace.reset()
		metrics.gets.Store(0)
		got, err := reader.Hydrate(ctx, f.scope, cs)
		return got, cost{trace.n.Load(), trace.lookups.Load(), trace.rechecks.Load(), metrics.gets.Load()}, err
	}
	check := func(t *testing.T, cs []content.Candidate, expected map[int]content.Hydrated, want cost) {
		t.Helper()
		got, c, err := hydrate(t, cs)
		if err != nil || !reflect.DeepEqual(got, expected) {
			t.Fatalf("hydrated %d/%d hits without exact parity: %v", len(got), len(expected), err)
		}
		if c != want {
			t.Fatalf("hydration cost %+v, want %+v", c, want)
		}
	}
	t.Run("multi-range passages verify inline", func(t *testing.T) {
		check(t, projected, want, cost{1, 1, 0, 0})
	})
	t.Run("tampered multi-range text falls back", func(t *testing.T) {
		for at := range 2 {
			tampered := slices.Clone(projected)
			tampered[at].Text = strings.Replace(tampered[at].Text, " ", "  ", 1)
			// The canonical Manifest is read once for the tampered passage.
			check(t, tampered, want, cost{3, 2, 1, 1})
		}
	})
	forge := func(cs []content.Candidate, at int, id, text string) []content.Candidate {
		out := slices.Clone(cs)
		d := *out[at].DisplayPayload
		d.LeadSegmentID, d.LeadText = id, text
		out[at].DisplayPayload = &d
		return out
	}
	lead := projected[2].DisplayPayload
	for _, tc := range []struct {
		name     string
		id, text string
	}{
		{"forged lead text", lead.LeadSegmentID, "unverified projection lead"},
		{"missing lead", "", ""},
		{"foreign lead", f.records[0].segments[0].ID, lead.LeadText},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs := forge(projected, 2, tc.id, tc.text)
			// One lead lookup and one Manifest read for the lead alone. The
			// passage's own Part is never read, even when it is unavailable.
			hide.Store(true)
			defer hide.Store(false)
			check(t, cs, want, cost{3, 2, 1, 1})
		})
	}
	t.Run("lead fences and verification", func(t *testing.T) {
		cs := forge(projected, 2, "", "")
		corrupt.Store(true)
		if got, _, err := hydrate(t, cs); !errors.Is(err, content.ErrArtifactCorrupt) || len(got) != 0 {
			t.Fatalf("corrupt canonical lead returned %d hits, error=%v", len(got), err)
		}
		corrupt.Store(false)
		packed := f.records[1].id
		setACL := func(acl string) {
			t.Helper()
			if _, err := pool.Exec(ctx, `UPDATE records SET record_acl=`+acl+` WHERE organization=$1 AND id=$2`, f.org, packed); err != nil {
				t.Fatal(err)
			}
		}
		without := map[int]content.Hydrated{1: want[1], 3: want[3], 4: want[4]}
		setACL("ARRAY['other']")
		check(t, cs, without, cost{1, 1, 0, 0})
		setACL("ARRAY['reader']")
		var once sync.Once
		revoke := func() { once.Do(func() { setACL("ARRAY['other']") }) }
		onGet.Store(&revoke)
		defer onGet.Store(nil)
		check(t, cs, without, cost{3, 2, 1, 1})
		onGet.Store(nil)
		setACL("ARRAY['reader']")
		check(t, cs, want, cost{3, 2, 1, 1})
	})
	// A text-only Version skips its media seek. Audio evidence on the same
	// no-image Version (an audio-only publication also stores
	// has_image_parts=false) keeps the seek, so its audio Part still serves.
	t.Run("media seek gate", func(t *testing.T) {
		exec := func(sql string, args ...any) {
			t.Helper()
			if _, err := pool.Exec(ctx, sql, args...); err != nil {
				t.Fatal(err)
			}
		}
		at := 4
		versionID := want[at].VersionID
		var hint bool
		if err := pool.QueryRow(ctx, `SELECT has_image_parts IS FALSE AND image_parts_materialized_at=materialized_at
 FROM record_versions WHERE organization=$1 AND id=$2`, f.org, versionID).Scan(&hint); err != nil || !hint {
			t.Fatalf("text-only Version %s needs a current no-image hint: %t, %v", versionID, hint, err)
		}
		check(t, projected[at:at+1], map[int]content.Hydrated{0: want[at]}, cost{1, 1, 0, 0})
		exec(`INSERT INTO version_blob_parts(organization,version_id,part_key,blob_id,role,media_type,byte_length,sha256)
 VALUES($1,$2,'source','audio-blob','source','audio/mpeg',1,$3)`, f.org, versionID, content.Hash([]byte{1}))
		defer exec(`DELETE FROM version_blob_parts WHERE organization=$1 AND version_id=$2`, f.org, versionID)
		sourceMIME := func(mime string) {
			t.Helper()
			exec(`UPDATE accepted_revisions ar SET source_media_type=$3 FROM record_versions v
 WHERE (v.organization,v.id)=($1,$2) AND (ar.organization,ar.record_id,ar.slot)=(v.organization,v.record_id,v.slot)`, f.org, versionID, mime)
		}
		defer sourceMIME("text/plain")
		// A non-empty object is the Version's compacted extensions object.
		// Only an inline stub, which promises that it holds no transcript,
		// lets a compacted Version skip the seek.
		const transcript = `{"audio-transcribe.transcript":{"schema_version":"1","data":{"duration_ms":9000,"segments":[]}}}`
		const stub = `{"quivr.metadata":{"schema_version":"1","data":{"language":"en"}}}`
		for _, tc := range []struct {
			name, mime, extensions, object string
			skipped                        bool
		}{
			{name: "audio source", mime: "audio/mpeg", extensions: `{}`},
			{name: "video source", mime: "video/mp4", extensions: `{}`},
			{name: "inline transcript", mime: "text/plain", extensions: transcript},
			{name: "compacted transcript", mime: "text/plain", extensions: `{}`, object: transcript},
			{name: "compacted without a stub", mime: "text/plain", extensions: `{}`, object: stub},
			{name: "audio source beside a stub", mime: "audio/mpeg", extensions: stub, object: stub},
			{name: "text beside a stub", mime: "text/plain", extensions: stub, object: stub, skipped: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				sourceMIME(tc.mime)
				exec(`UPDATE record_versions SET extensions=$3::jsonb WHERE organization=$1 AND id=$2`, f.org, versionID, tc.extensions)
				defer exec(`UPDATE record_versions SET extensions='{}',extensions_blob_id=NULL WHERE organization=$1 AND id=$2`, f.org, versionID)
				if tc.object != "" {
					blob, err := f.objects.Put(ctx, f.org, []byte(tc.object))
					if err != nil {
						t.Fatal(err)
					}
					exec(`INSERT INTO content_blobs(organization,blob_id,object_key,sha256,byte_length) VALUES($1,'seek-gate',$2,$3,$4)`,
						f.org, blob.Key, blob.SHA256, blob.Size)
					defer exec(`DELETE FROM content_blobs WHERE organization=$1 AND blob_id='seek-gate'`, f.org)
					exec(`UPDATE record_versions SET extensions_blob_id='seek-gate' WHERE organization=$1 AND id=$2`, f.org, versionID)
				}
				for _, cs := range [][]content.Candidate{canonical[at : at+1], projected[at : at+1]} {
					got, _, err := hydrate(t, cs)
					media := got[0].Media
					if tc.skipped && (err != nil || media != nil) {
						t.Fatalf("seek on a Version with a stub and no audio evidence: %+v, %v", got[0], err)
					}
					if !tc.skipped && (err != nil || media == nil || media.PartKey != "source" || media.Modality != content.ModalityAudio) {
						t.Fatalf("audio Part on a no-image Version: %+v, %v", got[0], err)
					}
				}
			})
		}
	})
}

// BenchmarkHotHydrateMultiRangeLead measures the paths this change moved off
// canonical hydration: multi-range passages and a verified passage whose
// projected lead is missing. Blob GETs go to a loopback object server
// without a Quivr blob cache.
func BenchmarkHotHydrateMultiRangeLead(b *testing.B) {
	ctx := visibility.WithPrincipals(b.Context(), []string{"reader"})
	pool := adapterPool(b, ctx)
	f := newLeadFixture(b, ctx, pool, 1)
	canonical := multiRangeFixture(b, ctx, pool, f)
	observed, trace := leadCountedPool(b, ctx, pool)
	metrics := &hydrationReplayTimer{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := f.objects.Read(r.Context(), content.Blob{Key: strings.TrimPrefix(r.URL.Path, "/")})
		if err != nil {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	}))
	defer server.Close()
	reader := content.Service{Baseline: postgres.ProjectionStore{Pool: observed},
		Blobs: hydrationReplayBlobs{f.objects, server.URL, server.Client(), metrics}}
	want, err := reader.Hydrate(ctx, f.scope, canonical)
	if err != nil || len(want) != len(canonical) {
		b.Fatalf("canonical fixture hydrated %d/%d: %v", len(want), len(canonical), err)
	}
	projected := projectedPassages(canonical, want)
	missingLead := slices.Clone(projected)
	d := *missingLead[2].DisplayPayload
	d.LeadSegmentID, d.LeadText = "", ""
	missingLead[2].DisplayPayload = &d
	for _, op := range []struct {
		name string
		cs   []content.Candidate
	}{{"multi_range", projected[:2]}, {"missing_lead", missingLead[2:3]}, {"page", missingLead}} {
		b.Run(op.name, func(b *testing.B) {
			trace.reset()
			metrics.gets.Store(0)
			b.ReportAllocs()
			for b.Loop() {
				got, err := reader.Hydrate(ctx, f.scope, op.cs)
				if err != nil || len(got) != len(op.cs) {
					b.Fatalf("hydrated %d/%d: %v", len(got), len(op.cs), err)
				}
			}
			b.ReportMetric(float64(trace.n.Load())/float64(b.N), "queries/op")
			b.ReportMetric(float64(trace.rechecks.Load())/float64(b.N), "rechecks/op")
			b.ReportMetric(float64(metrics.gets.Load())/float64(b.N), "blob_gets/op")
		})
	}
}
