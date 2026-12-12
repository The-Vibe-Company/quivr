package postgres_test

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// leadStatementCounter counts the statements a pool sends, one per round-trip,
// and among them the hydration lookups and post-read rechecks.
type leadStatementCounter struct{ n, lookups, rechecks, exports atomic.Int64 }

func (c *leadStatementCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	c.n.Add(1)
	switch {
	case strings.Contains(data.SQL, "hits AS MATERIALIZED"):
		c.lookups.Add(1)
	case strings.Contains(data.SQL, "SELECT c.n,r.corpus_id"):
		c.rechecks.Add(1)
	case strings.Contains(data.SQL, "pg_export_snapshot()"),
		strings.HasPrefix(data.SQL, "BEGIN") && !strings.Contains(data.SQL, "SET TRANSACTION SNAPSHOT"):
		c.exports.Add(1)
	}
	return ctx
}

func (c *leadStatementCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (c *leadStatementCounter) TraceBatchStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchStartData) context.Context {
	c.n.Add(1)
	for _, q := range data.Batch.QueuedQueries {
		if strings.Contains(q.SQL, "pg_export_snapshot()") {
			c.exports.Add(1)
			break
		}
	}
	return ctx
}

func (*leadStatementCounter) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}
func (*leadStatementCounter) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData)     {}

// reset zeroes every count.
func (c *leadStatementCounter) reset() {
	c.n.Store(0)
	c.lookups.Store(0)
	c.rechecks.Store(0)
	c.exports.Store(0)
}

// leadCountedPool is a pool on the adapter database whose statements are counted.
// Sixteen connections let a search page's hydration shard four ways.
func leadCountedPool(tb testing.TB, ctx context.Context, pool *pgxpool.Pool) (*pgxpool.Pool, *leadStatementCounter) {
	tb.Helper()
	cfg := pool.Config().Copy()
	cfg.MaxConns = 16
	counter := &leadStatementCounter{}
	cfg.ConnConfig.Tracer = counter
	counted, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(counted.Close)
	return counted, counter
}

// leadRecord is one published Record of leadFixture: its segments in ordinal
// order, segments[0] being its lead.
type leadRecord struct {
	id, segmentationID string
	segments           []content.Segment
}

type leadFixture struct {
	org        string
	scope      corpus.Scope
	generation string
	objects    content.Blobs
	records    []leadRecord
	// publish adds a Record with the given Parts and segment inputs.
	publish func(key string, manifest content.Manifest, in []content.SegmentInput) leadRecord
}

// newLeadFixture publishes records Records of four text segments each on a
// plugin-routed generation, as a newsroom Corpus is, plus one Record whose
// lead is a packed segment spanning two Parts.
func newLeadFixture(tb testing.TB, ctx context.Context, pool *pgxpool.Pool, records int) leadFixture {
	tb.Helper()
	if err := postgres.EnsureIndexes(ctx, pool); err != nil {
		tb.Fatal(err)
	}
	org := "adapter-hydration-leads-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	scope := corpus.Scope{Organization: org, Actions: []string{"corpora:write", "content:write", "content:read", "search:query"}, Corpora: []string{"*"}}
	c, _, err := (corpus.Service{Store: postgres.Store{Pool: pool}}).Create(ctx, scope, corpus.CreateInput{Key: "leads", Name: "Leads"})
	if err != nil {
		tb.Fatal(err)
	}
	store := contentStores(pool)
	service := content.Service{Submissions: store, Receipts: store, RecordStore: store, Versions: store, Materialization: store, Baseline: store, Blobs: store.objects}
	g, err := store.Generation(ctx, org, c.ID)
	if err != nil {
		tb.Fatal(err)
	}
	generationID := "leads-" + org
	if _, err = pool.Exec(ctx, `INSERT INTO projection_generations(id,collection,profile_version,space_id,organization,corpus_id,spaces,spaces_projected,ingestion_routing,coverage_routed)
 SELECT $1,collection,profile_version,space_id,$2,$3,spaces,spaces_projected,'{"default":"adapter.fixture"}'::jsonb,true FROM projection_generations WHERE id=$4`, generationID, org, c.ID, g.ID); err != nil {
		tb.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO corpus_projection_routes(organization,corpus_id,generation_id) VALUES($1,$2,$3)`, org, c.ID, generationID); err != nil {
		tb.Fatal(err)
	}
	g.ID = generationID
	f := leadFixture{org: org, scope: scope, generation: generationID, objects: store.objects}
	publish := func(key string, manifest content.Manifest, in []content.SegmentInput) leadRecord {
		cmd := content.Command{Key: key, Source: content.Source{CorpusID: c.ID, Namespace: "adapter", RecordKey: key}, Content: content.Text{Kind: "manifest"}, Manifest: &manifest}
		r, err := service.Accept(ctx, scope, cmd)
		if err != nil {
			tb.Fatal(err)
		}
		work, _, err := store.Work(ctx, org, r.ID)
		if err != nil {
			tb.Fatal(err)
		}
		var parts []content.PartBlob
		for _, p := range manifest.Parts {
			blob, err := store.objects.Put(ctx, org, []byte(p.Content.Text))
			if err != nil {
				tb.Fatal(err)
			}
			parts = append(parts, content.PartBlob{Key: p.Key, Role: p.Role, Blob: blob})
		}
		raw, err := json.Marshal(manifest)
		if err != nil {
			tb.Fatal(err)
		}
		manifestBlob, err := store.objects.Put(ctx, org, raw)
		if err != nil {
			tb.Fatal(err)
		}
		if err = store.Publish(ctx, work, content.Publication{Normalized: parts[0].Blob, Manifest: manifestBlob, Parts: parts}); err != nil {
			tb.Fatal(err)
		}
		v := content.Version{ID: work.VersionID, RecordID: work.RecordID, Manifest: manifest}
		seg, err := content.PluginSegmentation(org, v, "plugin:adapter.fixture@1", json.RawMessage(`{"plugin_id":"adapter.fixture"}`), in)
		if err != nil {
			tb.Fatal(err)
		}
		if err = service.SaveSegmentation(ctx, org, v, seg); err != nil {
			tb.Fatal(err)
		}
		if err = service.Promote(ctx, org, seg, g); err != nil {
			tb.Fatal(err)
		}
		published := leadRecord{id: work.RecordID, segmentationID: seg.ID, segments: seg.Segments}
		f.records = append(f.records, published)
		return published
	}
	f.publish = publish
	for i := range records {
		var b strings.Builder
		var in []content.SegmentInput
		for k := range 4 {
			start := len([]rune(b.String()))
			fmt.Fprintf(&b, "Record %d paragraph %d: harbour crews ü stopped work at dawn and talks resumed. ", i, k)
			in = append(in, content.SegmentInput{PartKey: "body", Start: start, End: len([]rune(b.String()))})
		}
		publish("record-"+strconv.Itoa(i), content.Manifest{Kind: "manifest", Parts: []content.Part{{Key: "body", Role: "body", Content: content.Text{Kind: "text", Text: b.String()}}}}, in)
	}
	packed := content.Manifest{Kind: "manifest", Parts: []content.Part{
		{Key: "p1", Role: "body", Content: content.Text{Kind: "text", Text: "één 🌌 packed lead opening"}},
		{Key: "p2", Role: "body", Content: content.Text{Kind: "text", Text: "第二段 packed lead continued"}},
		{Key: "p3", Role: "body", Content: content.Text{Kind: "text", Text: "a later passage of the packed record"}},
	}}
	runes := func(k int) int { return len([]rune(packed.Parts[k].Content.Text)) }
	publish("packed-record", packed, []content.SegmentInput{
		{PartKey: "p1", End: runes(0), SourceRanges: []content.SourceRange{{PartKey: "p1", End: runes(0)}, {PartKey: "p2", End: runes(1)}}, SourceSeparator: "\n\n"},
		{PartKey: "p3", End: runes(2)},
	})
	return f
}

// candidates asks, for every Record, for each of its passages after the lead,
// and for the lead itself of every fourth Record.
func (f leadFixture) candidates(includeLead bool) []content.Candidate {
	var out []content.Candidate
	for i, r := range f.records {
		for k, s := range r.segments {
			if k == 0 && i%4 != 0 {
				continue
			}
			out = append(out, content.Candidate{SegmentID: s.ID, GenerationID: f.generation, IncludeLead: includeLead})
		}
	}
	return out
}

// legacyLeads is the former two-step lead path: LeadSegments, then a
// hydration of the lead segments as candidates of their own.
func legacyLeads(ctx context.Context, reader content.Hydrator, scope corpus.Scope, generation string, hits map[int]*content.Hydrated) (map[string]string, error) {
	var refs []content.LeadSegmentRef
	seen := map[string]bool{}
	for _, h := range hits {
		if h.Segment.Derivation.Ordinal > 0 && !seen[h.SegmentationID] {
			seen[h.SegmentationID] = true
			refs = append(refs, content.LeadSegmentRef{VersionID: h.VersionID, SegmentationID: h.SegmentationID})
		}
	}
	ids, err := reader.LeadSegments(ctx, scope, refs)
	if err != nil {
		return nil, err
	}
	var batch []content.Candidate
	for _, id := range ids {
		batch = append(batch, content.Candidate{SegmentID: id, GenerationID: generation})
	}
	leads, err := reader.Hydrate(ctx, scope, batch)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, l := range leads {
		out[l.SegmentationID] = l.Segment.Text
	}
	return out, nil
}

// TestWarmLeadHydrationIsOneAtomicSnapshot owns warm lead hydration: a search
// page of 200 IncludeLead candidates, every blob cached, is one lookup under
// one snapshot, sharded four ways, with no recheck (it was a sharded lookup, a
// recheck, a lead lookup, a sharded lead hydration and a second recheck).
// Inline leads are exactly the legacy path's leads, cut from the same cached
// blobs, and the lookup still enforces every withdrawal, Tombstone, Record ACL
// and Corpus fence on hits and leads alike. A cold read keeps its post-read
// recheck.
func TestWarmLeadHydrationIsOneAtomicSnapshot(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	pool := adapterPool(t, ctx)
	f := newLeadFixture(t, ctx, pool, 61)
	// Check that the write path records the lead even though an omitted ID
	// would still appear to work through the legacy lookup. Leave every other
	// header in its pre-migration state for both read paths below.
	for i, record := range f.records {
		var leadID *string
		if err := pool.QueryRow(ctx, `SELECT lead_segment_id FROM segmentations WHERE organization=$1 AND id=$2`, f.org, record.segmentationID).Scan(&leadID); err != nil {
			t.Fatal(err)
		}
		if leadID == nil || *leadID != record.segments[0].ID {
			t.Fatalf("segmentation %s did not store opening segment %s", record.segmentationID, record.segments[0].ID)
		}
		if i%2 == 0 {
			if _, err := pool.Exec(ctx, `UPDATE segmentations SET lead_segment_id=NULL WHERE organization=$1 AND id=$2`, f.org, record.segmentationID); err != nil {
				t.Fatal(err)
			}
		}
	}
	counted, statements := leadCountedPool(t, ctx, pool)
	store := postgres.ProjectionStore{Pool: counted}
	if !store.HydrateIsAtomic(ctx, 200) || !store.HydrateIsAtomic(ctx, 1000) {
		t.Fatal("sharded hydration must read one snapshot")
	}
	reader := content.Hydrator{Baseline: store, Blobs: f.objects, BlobCache: content.NewHydrationBlobCache(16 << 20)}
	batch := f.candidates(true)
	if len(batch) != 200 {
		t.Fatalf("fixture has %d candidates, want 200", len(batch))
	}
	leadOf := map[string]content.Segment{}
	for _, r := range f.records {
		for _, s := range r.segments {
			leadOf[s.ID] = r.segments[0]
		}
	}
	check := func(name string, got map[int]*content.Hydrated, cs []content.Candidate, absent map[string]bool) {
		t.Helper()
		for i, c := range cs {
			h, ok := got[i]
			lead := leadOf[c.SegmentID]
			if absent[c.SegmentID] || absent[lead.ID] {
				if ok {
					t.Fatalf("%s: fenced candidate %d hydrated: %+v", name, i, h)
				}
				continue
			}
			if !ok || h == nil {
				t.Fatalf("%s: candidate %d (%s) missing", name, i, c.SegmentID)
			}
			if h.Segment.ID != c.SegmentID {
				t.Fatalf("%s: candidate %d hydrated segment %s", name, i, h.Segment.ID)
			}
			switch {
			case !c.IncludeLead || h.Segment.Derivation.Ordinal == 0:
				if h.Lead != nil {
					t.Fatalf("%s: candidate %d has lead %+v; want none", name, i, h.Lead)
				}
			case h.Lead == nil || h.Lead.SegmentID != lead.ID || h.Lead.Text != lead.Text:
				t.Fatalf("%s: candidate %d lead = %+v; want %s %q", name, i, h.Lead, lead.ID, lead.Text)
			}
		}
		if want := len(cs) - countAbsent(cs, leadOf, absent); len(got) != want {
			t.Fatalf("%s: hydrated %d of %d candidates, want %d", name, len(got), len(cs), want)
		}
	}

	statements.reset()
	cold, err := reader.Hydrate(ctx, f.scope, batch)
	if err != nil {
		t.Fatal(err)
	}
	check("cold", cold, batch, nil)
	if l, r := statements.lookups.Load(), statements.rechecks.Load(); l != 4 || r != 1 {
		t.Fatalf("cold hydration sent %d lookups and %d rechecks, want four shards and one post-read recheck", l, r)
	}
	statements.reset()
	warm, err := reader.Hydrate(ctx, f.scope, batch)
	if err != nil {
		t.Fatal(err)
	}
	if l, r := statements.lookups.Load(), statements.rechecks.Load(); l != 4 || r != 0 {
		t.Fatalf("warm IncludeLead hydration sent %d lookups and %d rechecks, want four shards and none", l, r)
	}
	if exchanges := statements.exports.Load(); exchanges != 1 {
		t.Fatalf("warm hydration opened and exported its snapshot in %d exchanges, want one", exchanges)
	}
	if !reflect.DeepEqual(warm, cold) {
		t.Fatal("warm hydration differs from cold hydration")
	}

	// Inline leads and hits are exactly what the legacy path hydrates.
	plain, err := reader.Hydrate(ctx, f.scope, f.candidates(false))
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := legacyLeads(ctx, reader, f.scope, f.generation, plain)
	if err != nil {
		t.Fatal(err)
	}
	for i, h := range warm {
		p := plain[i]
		withoutLead := *h
		withoutLead.Lead = nil
		if !reflect.DeepEqual(&withoutLead, p) {
			t.Fatalf("candidate %d hydrated with its lead differs from its plain hydration:\n%+v\n%+v", i, withoutLead, p)
		}
		if h.Lead != nil && legacy[h.SegmentationID] != h.Lead.Text {
			t.Fatalf("candidate %d inline lead %q, legacy lead %q", i, h.Lead.Text, legacy[h.SegmentationID])
		}
	}

	// Repeated candidates, with and without IncludeLead, keep at each index
	// their own passage, excerpts and lead, the packed lead included.
	packed, plainRecord := f.records[len(f.records)-1], f.records[0]
	repeated := []content.Candidate{
		{SegmentID: packed.segments[1].ID, GenerationID: f.generation, IncludeLead: true},
		{SegmentID: packed.segments[1].ID, GenerationID: f.generation},
		{SegmentID: packed.segments[0].ID, GenerationID: f.generation, IncludeLead: true},
		{SegmentID: packed.segments[0].ID, GenerationID: f.generation},
		{SegmentID: packed.segments[1].ID, GenerationID: f.generation, IncludeLead: true},
		{SegmentID: plainRecord.segments[2].ID, GenerationID: f.generation, IncludeLead: true},
		{SegmentID: plainRecord.segments[2].ID, GenerationID: f.generation, IncludeLead: true},
		{SegmentID: plainRecord.segments[0].ID, GenerationID: f.generation, IncludeLead: true},
	}
	statements.reset()
	again, err := reader.Hydrate(ctx, f.scope, repeated)
	if err != nil {
		t.Fatal(err)
	}
	if n := statements.n.Load(); n != 1 || len(again) != len(repeated) {
		t.Fatalf("repeated candidates: %d statements, %d of %d hydrated; want 1 statement and every index", n, len(again), len(repeated))
	}
	for i, c := range repeated {
		h, lead := again[i], leadOf[c.SegmentID]
		if h == nil {
			t.Fatalf("repeated candidate %d (%s) missing", i, c.SegmentID)
		}
		var want *content.Segment
		for k := range packed.segments {
			if packed.segments[k].ID == c.SegmentID {
				want = &packed.segments[k]
			}
		}
		for k := range plainRecord.segments {
			if plainRecord.segments[k].ID == c.SegmentID {
				want = &plainRecord.segments[k]
			}
		}
		if h.Segment.ID != c.SegmentID || h.Segment.Text != want.Text || len(h.Segment.SourceExcerpts) != len(want.Derivation.SourceRanges) {
			t.Fatalf("repeated candidate %d = %+v; want %q with %d source excerpts", i, h.Segment, want.Text, len(want.Derivation.SourceRanges))
		}
		if wantLead := c.IncludeLead && want.Derivation.Ordinal > 0; (h.Lead != nil) != wantLead || wantLead && (h.Lead.SegmentID != lead.ID || h.Lead.Text != lead.Text) {
			t.Fatalf("repeated candidate %d lead = %+v; want lead %t %s %q", i, h.Lead, wantLead, lead.ID, lead.Text)
		}
	}

	// Warm fences: no blob read, so no recheck; the shared snapshot fences.
	withdrawn, tombstoned, hidden := f.records[1], f.records[2], f.records[3]
	if _, err = pool.Exec(ctx, `UPDATE records SET withdrawn=true WHERE organization=$1 AND id=$2`, f.org, withdrawn.id); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO tombstones(organization,record_id) VALUES($1,$2)`, f.org, tombstoned.id); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE records SET record_acl=CASE WHEN id=$2 THEN ARRAY['other'] ELSE ARRAY['reader'] END WHERE organization=$1`, f.org, hidden.id); err != nil {
		t.Fatal(err)
	}
	absent := map[string]bool{}
	for _, r := range []leadRecord{withdrawn, tombstoned, hidden} {
		for _, s := range r.segments {
			absent[s.ID] = true
		}
	}
	statements.reset()
	fenced, err := reader.Hydrate(visibility.WithPrincipals(ctx, []string{"reader"}), f.scope, batch)
	if err != nil {
		t.Fatal(err)
	}
	if r := statements.rechecks.Load(); r != 0 {
		t.Fatalf("warm fenced hydration sent %d rechecks, want none", r)
	}
	check("warm fenced", fenced, batch, absent)
	if denied, err := reader.Hydrate(visibility.WithPrincipals(ctx, []string{"nobody"}), f.scope, batch); err != nil || len(denied) != 0 {
		t.Fatalf("hydration without a granted principal = %d hits, %v; want none", len(denied), err)
	}
	ungranted := f.scope
	ungranted.Corpora = []string{"other-corpus"}
	if denied, err := reader.Hydrate(ctx, ungranted, batch); err != nil || len(denied) != 0 {
		t.Fatalf("hydration outside the caller's Corpora = %d hits, %v; want none", len(denied), err)
	}

	// Cold: a Record withdrawn while its blob is read is dropped, lead and
	// all, by the recheck that follows the read.
	late := f.records[5]
	absent[late.segments[0].ID] = true
	for _, s := range late.segments {
		absent[s.ID] = true
	}
	coldReader := reader
	coldReader.BlobCache = content.NewHydrationBlobCache(16 << 20)
	var once sync.Once
	coldReader.Blobs = withdrawOnRead{Blobs: f.objects, withdraw: func() {
		once.Do(func() {
			if _, err := pool.Exec(ctx, `UPDATE records SET withdrawn=true WHERE organization=$1 AND id=$2`, f.org, late.id); err != nil {
				t.Error(err)
			}
		})
	}}
	statements.reset()
	rechecked, err := coldReader.Hydrate(visibility.WithPrincipals(ctx, []string{"reader"}), f.scope, batch)
	if err != nil {
		t.Fatal(err)
	}
	if r := statements.rechecks.Load(); r != 1 {
		t.Fatalf("cold fenced hydration sent %d rechecks, want one post-read recheck", r)
	}
	check("cold rechecked", rechecked, batch, absent)
}

// snapshotProbe holds the first hydration lookup until every shard's lookup
// has started, withdrawing a Record meanwhile, and records each lookup's
// backend.
type snapshotProbe struct {
	shards   int
	withdraw func()
	mu       sync.Mutex
	started  int
	backends map[uint32]bool
	all      chan struct{}
}

func (p *snapshotProbe) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if !strings.Contains(data.SQL, "hits AS MATERIALIZED") {
		return ctx
	}
	p.mu.Lock()
	p.started++
	first := p.started == 1
	p.backends[conn.PgConn().PID()] = true
	if p.started == p.shards {
		close(p.all)
	}
	p.mu.Unlock()
	if first {
		p.withdraw()
		select {
		case <-p.all:
		case <-ctx.Done():
		}
	}
	return ctx
}

func (*snapshotProbe) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// TestHydrationShardsShareOneSnapshot owns sharded hydration's consistency and
// fan-out: a search page's shards run concurrently on distinct backends, and
// a Record withdrawn after the first shard started is still read by every
// shard, as a single statement would read it, since the shards share the
// leader's exported snapshot. Hydration that starts after the withdrawal
// fences it.
func TestHydrationShardsShareOneSnapshot(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	pool := adapterPool(t, ctx)
	f := newLeadFixture(t, ctx, pool, 61)
	batch := f.candidates(true)
	// The next-to-last Record's candidates fall in the last shard.
	late := f.records[len(f.records)-2]
	probe := &snapshotProbe{shards: 4, backends: map[uint32]bool{}, all: make(chan struct{}), withdraw: func() {
		if _, err := pool.Exec(ctx, `UPDATE records SET withdrawn=true WHERE organization=$1 AND id=$2`, f.org, late.id); err != nil {
			t.Error(err)
		}
	}}
	cfg := pool.Config().Copy()
	cfg.MaxConns = 16
	cfg.ConnConfig.Tracer = probe
	probed, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer probed.Close()
	store := postgres.ProjectionStore{Pool: probed}
	found, err := store.Hydrate(ctx, f.scope, batch)
	if err != nil {
		t.Fatal(err)
	}
	if probe.started != probe.shards || len(probe.backends) < 2 {
		t.Fatalf("%d lookups on %d backends, want %d shards on concurrent backends", probe.started, len(probe.backends), probe.shards)
	}
	lateSegments := map[string]bool{}
	for _, s := range late.segments {
		lateSegments[s.ID] = true
	}
	lateHits := 0
	for i, c := range batch {
		l, ok := found[i]
		if !ok || l.Segment.ID != c.SegmentID {
			t.Fatalf("candidate %d (%s) missing from the shared snapshot", i, c.SegmentID)
		}
		if lateSegments[c.SegmentID] {
			lateHits++
		}
	}
	if lateHits == 0 || len(found) != len(batch) {
		t.Fatalf("hydrated %d of %d, %d of the withdrawn Record; want all", len(found), len(batch), lateHits)
	}
	after, err := postgres.ProjectionStore{Pool: pool}.Hydrate(ctx, f.scope, batch)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(batch)-lateHits {
		t.Fatalf("after the withdrawal hydrated %d of %d, want %d", len(after), len(batch), len(batch)-lateHits)
	}
}

func countAbsent(cs []content.Candidate, leadOf map[string]content.Segment, absent map[string]bool) int {
	n := 0
	for _, c := range cs {
		if absent[c.SegmentID] || absent[leadOf[c.SegmentID].ID] {
			n++
		}
	}
	return n
}

// withdrawOnRead withdraws a Record while canonical bytes are being read.
type withdrawOnRead struct {
	content.Blobs
	withdraw func()
}

func (b withdrawOnRead) Read(ctx context.Context, blob content.Blob) ([]byte, error) {
	b.withdraw()
	return b.Blobs.Read(ctx, blob)
}

// BenchmarkHydrateWarmLeads measures a warm newsroom-style search page: 200
// IncludeLead candidates whose blobs are all cached. inline is one Hydrate
// resolving leads in its lookup; two_step is the former path, a Hydrate
// without leads, LeadSegments and a Hydrate of the lead segments. statements/op
// counts PostgreSQL round-trips.
func BenchmarkHydrateWarmLeads(b *testing.B) {
	ctx := context.Background()
	pool := adapterPool(b, ctx)
	f := newLeadFixture(b, ctx, pool, 61)
	counted, statements := leadCountedPool(b, ctx, pool)
	reader := content.Hydrator{Baseline: postgres.ProjectionStore{Pool: counted}, Blobs: f.objects, BlobCache: content.NewHydrationBlobCache(16 << 20)}
	for _, mode := range []string{"inline", "two_step"} {
		b.Run(mode, func(b *testing.B) {
			batch := f.candidates(mode == "inline")
			run := func() {
				hits, err := reader.Hydrate(ctx, f.scope, batch)
				if err != nil || len(hits) != len(batch) {
					b.Fatalf("hydrated %d of %d: %v", len(hits), len(batch), err)
				}
				if mode == "two_step" {
					if _, err = legacyLeads(ctx, reader, f.scope, f.generation, hits); err != nil {
						b.Fatal(err)
					}
				}
			}
			run()
			statements.n.Store(0)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				run()
			}
			b.StopTimer()
			b.ReportMetric(float64(statements.n.Load())/float64(b.N), "statements/op")
		})
	}
}

// TestHydrationStreamsShardsAsTheyComplete owns HydrateStreaming: a search
// page on a pool of 64 shards six ways, each shard reports its hits at
// their batch indexes exactly as the result holds them, and Service.Hydrate
// still rechecks after cold prefetched reads but not when every blob is warm.
func TestHydrationStreamsShardsAsTheyComplete(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	pool := adapterPool(t, ctx)
	f := newLeadFixture(t, ctx, pool, 61)
	counted, statements := leadCountedPool(t, ctx, pool)
	cfg := counted.Config().Copy()
	cfg.MaxConns = 64
	wide, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer wide.Close()
	store := postgres.ProjectionStore{Pool: wide}
	batch := f.candidates(true)
	var mu sync.Mutex
	streamed := map[int]content.Located{}
	parts := 0
	statements.reset()
	found, err := store.HydrateStreaming(ctx, f.scope, batch, func(part map[int]content.Located) {
		mu.Lock()
		defer mu.Unlock()
		parts++
		for i, l := range part {
			if _, dup := streamed[i]; dup {
				t.Errorf("candidate %d streamed twice", i)
			}
			streamed[i] = l
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if l := statements.lookups.Load(); l != 6 || parts != 6 {
		t.Fatalf("%d lookups streamed in %d parts, want six shards", l, parts)
	}
	if len(found) != len(batch) || !reflect.DeepEqual(streamed, found) {
		t.Fatalf("streamed %d candidates, hydrated %d of %d; want every candidate streamed as hydrated", len(streamed), len(found), len(batch))
	}

	reader := content.Hydrator{Baseline: store, Blobs: f.objects, BlobCache: content.NewHydrationBlobCache(16 << 20)}
	var want map[int]*content.Hydrated
	for _, run := range []struct {
		name     string
		rechecks int64
	}{{"cold", 1}, {"warm", 0}} {
		statements.reset()
		hits, err := reader.Hydrate(ctx, f.scope, batch)
		if err != nil || len(hits) != len(batch) {
			t.Fatalf("%s: hydrated %d of %d: %v", run.name, len(hits), len(batch), err)
		}
		if l, r := statements.lookups.Load(), statements.rechecks.Load(); l != 6 || r != run.rechecks {
			t.Fatalf("%s hydration sent %d lookups and %d rechecks, want six shards and %d", run.name, l, r, run.rechecks)
		}
		want = hits
	}

	// Keep enough canonical candidates to shard, with one verified passage
	// whose fence must share the canonical shards' exported snapshot.
	if want[0] == nil || want[0].Segment.ID != batch[0].SegmentID {
		t.Fatal("first canonical hit missing or misidentified")
	}
	batch[0] = projectedPassages(batch[:1], map[int]content.Hydrated{0: *want[0]})[0]
	statements.reset()
	got, err := reader.Hydrate(ctx, f.scope, batch)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("mixed sharded hydration returned %d/%d canonical hits: %v", len(got), len(want), err)
	}
	if l, r := statements.lookups.Load(), statements.rechecks.Load(); l != 7 || r != 0 {
		t.Fatalf("mixed warm hydration sent %d lookups and %d rechecks, want one hot lookup, six shards and no separate recheck", l, r)
	}
}
