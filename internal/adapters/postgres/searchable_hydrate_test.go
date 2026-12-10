package postgres

import (
	"context"
	"errors"
	"net"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Owns the single-round-trip SQL merge and corpus scope fencing in Hydrate:
// packed source_ranges resolve inside hydrateSQL without a second statement,
// reuse the primary part's blob when part_key matches, and preserve ErrConflict
// on missing source parts.
func TestHydrateSQLMergesPackedSourcesAndScopeFence(t *testing.T) {
	t.Parallel()
	hydrateSQL := hydrateSQL("")
	for _, fragment := range []string{
		"WHERE $6::boolean OR corpus_id=ANY($7::text[])",
		"AND ($6::boolean OR r.corpus_id=ANY($7::text[]))",
		"jsonb_typeof(c.derivation->'source_ranges')='array'",
		"ORDER BY sr.ordinality",
		"WHERE sr.part_key<>c.part_key AND (vp.organization,vp.version_id,vp.part_key)>=(c.organization,c.version_id,sr.part_key)",
		"WHERE sr.part_key<>c.part_key AND sp.blob_id IS NOT NULL AND (cb.organization,cb.blob_id)>=(c.organization,sp.blob_id)",
		"WHERE (sr.part_key=c.part_key AND b.blob_id IS NOT NULL) OR sb.blob_id IS NOT NULL",
		"'ordinal',coalesce((c.derivation->>'ordinal')::integer,0)",
		"THEN v.extensions->'quivr.metadata'->'data' END AS common_metadata",
		"coalesce(c.title,'')",
		"FROM accepted_revisions ar",
		"FROM segmentations s",
		"coalesce(s.segment_count,0)",
	} {
		if !strings.Contains(hydrateSQL, fragment) {
			t.Fatalf("hydrateSQL missing expected clause %q", fragment)
		}
	}

	// One statement serves hits and leads: each hit's accepted revision is
	// sought once, for its title and its serving owner; its rollback gap is
	// one primary-key probe behind the batch's gap check; the served-space
	// scan runs once per generation; leads reuse the hits' fences.
	for fragment, want := range map[string]int{
		"FROM accepted_revisions ar":     1,
		"FROM routing_coverage_gaps gap": 2, // batch check, per-hit probe
		"jsonb_array_elements(":          2, // served spaces, packed source ranges
		"FROM projection_coverage pc":    1,
	} {
		if got := strings.Count(hydrateSQL, fragment); got != want {
			t.Fatalf("hydrateSQL has %d of %q, want %d", got, fragment, want)
		}
	}
	if !strings.Contains(hydrateSQL, "(gap.epoch,gap.organization,gap.record_id)=(gaps.epoch,c.organization,v.record_id)") ||
		!strings.Contains(hydrateSQL, "FROM hits h WHERE h.include_lead AND coalesce((h.derivation->>'ordinal')::integer,0)>0") ||
		!strings.Contains(hydrateSQL, "ORDER BY h.organization,h.version_id,h.segmentation_id,h.generation_id,h.evaluation_plugin,h.n) req") ||
		!strings.Contains(hydrateSQL, "WHERE NOT c.lead AND so.id IS NOT NULL AND sp.id IS NOT NULL AND (k.organization_id,k.segment_id)>=(so.id,c.segment_id)") ||
		!strings.Contains(hydrateSQL, "WHERE (ce.organization_id,ce.segment_id,ce.space_id)>=(k.organization_id,k.id,sp.id)") ||
		!strings.Contains(hydrateSQL, "WHERE (cc.organization_id,cc.file_id,cc.generation_id)>=(ce.organization_id,ce.file_id,c.generation_id)") {
		t.Fatal("hydrateSQL must probe gaps by primary key, deduplicate lead requests from authorized hits and use full-key embedding coverage seeks that skip leads and unembedded spaces")
	}
	// The upgrade test checks the query plan and eligibility of the shared
	// lookup on PostgreSQL. Require Hydrate to use it inside the lead CTE.
	_, leadsCTE, _ := strings.Cut(hydrateSQL, "), leads AS MATERIALIZED (")
	leadsCTE, _, _ = strings.Cut(leadsCTE, "), rows AS (")
	if !strings.Contains(leadsCTE, leadSegmentLookupSQL) {
		t.Fatal("hydrateSQL must use the shared indexed lookup for leads")
	}
	// The caller's access predicate fences hits, before leads are derived from
	// them, and binds after the per-candidate lead requests.
	acl, args := hydrationVisibility(visibility.WithPrincipals(context.Background(), []string{"reader"}), corpus.Scope{Organization: "org"}, []content.Candidate{{SegmentID: "s1", GenerationID: "g1", IncludeLead: true}}, true, false)
	if !strings.Contains(acl, "c.record_acl && $11::text[]") ||
		!strings.Contains(acl, "FROM visibility_grants vg") ||
		!strings.Contains(acl, "vg.allowed_principals && $11::text[]") || len(args) != 11 {
		t.Fatalf("access predicate %q with %d args; want Record ACL and source grants using principals at $11", acl, len(args))
	}
	withACL := hydrateHeadSQL + acl + hydrateTailSQL
	hits, at, leads := strings.Index(withACL, "hits AS MATERIALIZED ("), strings.Index(withACL, acl), strings.Index(withACL, "), leads AS MATERIALIZED (")
	if hits < 0 || at < hits || leads < at+len(acl) {
		t.Fatal("hydrateSQL must apply the access predicate inside hits, before leads")
	}
	if strings.Contains(recheckSQL, "$8") || !strings.Contains(hydrateSQL, "$8::boolean[]") {
		t.Fatal("only hydrateSQL binds per-candidate lead requests")
	}

	// hydrationArgs binds scope wildcard vs explicit corpus allowlist cleanly.
	cs := []content.Candidate{{SegmentID: "s1", GenerationID: "g1"}}
	allArgs := hydrationArgs(corpus.Scope{Organization: "org", Corpora: []string{"*"}}, cs)
	if len(allArgs) != 7 || allArgs[5] != true || len(allArgs[6].([]string)) != 0 {
		t.Fatalf("wildcard args = %#v; want allCorpora=true, empty corpora slice", allArgs)
	}
	scopedArgs := hydrationArgs(corpus.Scope{Organization: "org", Corpora: []string{"c1", "c2"}}, cs)
	if len(scopedArgs) != 7 || scopedArgs[5] != false || len(scopedArgs[6].([]string)) != 2 {
		t.Fatalf("scoped args = %#v; want allCorpora=false, 2 corpora", scopedArgs)
	}
	nilArgs := hydrationArgs(corpus.Scope{Organization: "org"}, cs)
	if nilArgs[5] != false || nilArgs[6].([]string) == nil {
		t.Fatalf("nil corpora args = %#v; want non-nil empty slice", nilArgs)
	}

	// decodeHydratedSources preserves ordering and rejects missing parts.
	if got, err := decodeHydratedSources(0, nil); err != nil || got != nil {
		t.Fatalf("non-packed decode = %v, %v; want nil, nil", got, err)
	}
	raw := []byte(`[{"part_key":"p1","start":0,"end":4,"key":"k1","sha256":"h1","size":10},{"part_key":"p2","start":2,"end":8,"key":"k2","sha256":"h2","size":20}]`)
	got, err := decodeHydratedSources(2, raw)
	if err != nil || len(got) != 2 || got[0].Range.PartKey != "p1" || got[0].Blob.Key != "k1" || got[1].Range.PartKey != "p2" || got[1].Blob.Size != 20 {
		t.Fatalf("packed decode = %+v, %v", got, err)
	}
	if _, err = decodeHydratedSources(3, raw); !errors.Is(err, content.ErrConflict) {
		t.Fatalf("missing source part err = %v; want ErrConflict", err)
	}
	if _, err = decodeHydratedSources(1, nil); !errors.Is(err, content.ErrConflict) {
		t.Fatalf("null sources on packed segment err = %v; want ErrConflict", err)
	}

	// Manifest coalescing runs before primary content_blobs lookup so coalesced
	// legacy multi-part candidates skip the primary blob seek.
	mbPos := strings.Index(hydrateSQL, "FROM content_blobs mb")
	bPos := strings.Index(hydrateSQL, "FROM content_blobs b")
	if mbPos < 0 || bPos < 0 || mbPos >= bPos || !strings.Contains(hydrateSQL, "AND mb.blob_id IS NULL AND p.blob_id IS NOT NULL") {
		t.Fatalf("hydrateSQL must resolve manifest_blob before gating primary content_blobs on mb.blob_id IS NULL")
	}

	// Shard sizing keeps small batches and tiny pools single-statement, gives
	// each shard at least hydrateShardMin (16) candidates, and caps fan-out at
	// hydrateMaxShards (6) shards and a quarter of MaxConns.
	for _, tc := range []struct {
		candidates int
		maxConns   int32
		want       int
	}{
		{candidates: 1, maxConns: 16, want: 1},
		{candidates: 12, maxConns: 16, want: 1},
		{candidates: 31, maxConns: 100, want: 1},
		{candidates: 32, maxConns: 100, want: 1},
		{candidates: 50, maxConns: 16, want: 1},
		{candidates: 127, maxConns: 100, want: 1},
		{candidates: 128, maxConns: 100, want: 6},
		{candidates: 128, maxConns: 16, want: 4},
		{candidates: 200, maxConns: 16, want: 4},
		{candidates: 200, maxConns: 100, want: 6},
		{candidates: 200, maxConns: 1, want: 1},
		{candidates: 200, maxConns: 7, want: 1},
		{candidates: 200, maxConns: 8, want: 2},
		{candidates: 200, maxConns: 12, want: 3},
		{candidates: 200, maxConns: 23, want: 5},
		{candidates: 200, maxConns: 24, want: 6},
		{candidates: 200, maxConns: 47, want: 6},
		{candidates: 200, maxConns: 48, want: 6},
		{candidates: 1000, maxConns: 100, want: 6},
	} {
		if got := hydrateShards(tc.candidates, tc.maxConns); got != tc.want {
			t.Fatalf("hydrateShards(%d, %d) = %d, want %d", tc.candidates, tc.maxConns, got, tc.want)
		}
	}
	// Whatever the batch and pool, a search holds at most a quarter of the
	// pool (one connection on a pool under four), at most hydrateMaxShards,
	// and never a shard under hydrateShardMin candidates.
	for candidates := 1; candidates <= 400; candidates++ {
		for maxConns := int32(1); maxConns <= 64; maxConns++ {
			got := hydrateShards(candidates, maxConns)
			if got < 1 || got > hydrateMaxShards || got > max(1, int(maxConns/4)) || got > 1 && candidates/got < hydrateShardMin {
				t.Fatalf("hydrateShards(%d, %d) = %d breaks the pool or shard-size bound", candidates, maxConns, got)
			}
		}
	}
}

// stallingProxy forwards TCP connections to a PostgreSQL server until
// stall is called, after which its open connections forward nothing more, as
// a backend or network path that stops answering, and new ones are refused.
type stallingProxy struct {
	listener net.Listener
	upstream string
	stalled  chan struct{}
	once     sync.Once
	mu       sync.Mutex
	conns    []net.Conn
}

func newStallingProxy(t *testing.T, upstream string) *stallingProxy {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &stallingProxy{listener: l, upstream: upstream, stalled: make(chan struct{})}
	t.Cleanup(func() { _ = l.Close(); p.closeAll() })
	go func() {
		for {
			client, err := l.Accept()
			if err != nil {
				return
			}
			select {
			case <-p.stalled:
				_ = client.Close()
				continue
			default:
			}
			server, err := net.Dial("tcp", upstream)
			if err != nil {
				_ = client.Close()
				continue
			}
			p.mu.Lock()
			p.conns = append(p.conns, client, server)
			p.mu.Unlock()
			go p.pipe(client, server)
			go p.pipe(server, client)
		}
	}()
	return p
}

// pipe copies from src to dst until either closes or the proxy stalls.
func (p *stallingProxy) pipe(src, dst net.Conn) {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		select {
		case <-p.stalled:
			return
		default:
		}
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (p *stallingProxy) stall() { p.once.Do(func() { close(p.stalled) }) }

// closeAll closes every proxied connection, so whatever still waits on a
// stalled one fails at once.
func (p *stallingProxy) closeAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		_ = c.Close()
	}
	p.conns = nil
}

// Owns the end of a hydration shard's snapshot transaction: it rolls back
// even after the search's context ended and returns the clean connection to
// the pool, and a ROLLBACK that stalls gives up after snapshotRollbackTimeout
// and closes its connection, never holding it or pooling it in an unknown
// transaction state.
func TestSnapshotRollbackNeverPoolsAPoisonedConnection(t *testing.T) {
	// This test replaces the process-wide snapshot rollback timeout.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	poolCfg := AdapterPoolConfig(t, ctx)
	proxy := newStallingProxy(t, net.JoinHostPort(poolCfg.ConnConfig.Host, strconv.Itoa(int(poolCfg.ConnConfig.Port))))
	poolCfg.ConnConfig.Host, poolCfg.ConnConfig.Port = "127.0.0.1", uint16(proxy.listener.Addr().(*net.TCPAddr).Port)
	poolCfg.ConnConfig.Fallbacks = nil
	newPool := func() *pgxpool.Pool {
		t.Helper()
		pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		return pool
	}
	snapshotConn := func(pool *pgxpool.Pool) *pgxpool.Conn {
		t.Helper()
		conn, err := pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = exportSnapshot(ctx, conn); err != nil {
			t.Fatal(err)
		}
		return conn
	}

	// The search's context has ended: the rollback still runs, and the idle
	// connection goes back to the pool.
	pool := newPool()
	conn := snapshotConn(pool)
	pid := conn.Conn().PgConn().PID()
	ended, end := context.WithCancel(ctx)
	end()
	endSnapshot(ended, conn)
	reused, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if reused.Conn().PgConn().PID() != pid || reused.Conn().PgConn().TxStatus() != 'I' {
		t.Fatalf("after a rolled-back snapshot the pool handed out backend %d in transaction state %q; want backend %d idle", reused.Conn().PgConn().PID(), reused.Conn().PgConn().TxStatus(), pid)
	}
	reused.Release()
	pool.Close()

	// The backend stops answering inside the snapshot: ROLLBACK gives up
	// after its timeout and the connection is closed, not pooled.
	defer func(timeout time.Duration) { snapshotRollbackTimeout = timeout }(snapshotRollbackTimeout)
	snapshotRollbackTimeout = 100 * time.Millisecond
	pool = newPool()
	conn = snapshotConn(pool)
	raw := conn.Conn()
	proxy.stall()
	done := make(chan struct{})
	go func() {
		defer close(done)
		endSnapshot(ctx, conn)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		// Unblock the ROLLBACK, so the pool can close.
		proxy.closeAll()
		<-done
		t.Fatal("ROLLBACK on a stalled backend did not give up")
	}
	if !raw.IsClosed() {
		t.Fatal("a connection whose ROLLBACK failed stayed open")
	}
	if idle := pool.Stat().IdleConns(); idle != 0 {
		t.Fatalf("pool holds %d idle connections; want the failed one never pooled", idle)
	}
	// The closed connection's goodbye waits on the stalled socket otherwise.
	proxy.closeAll()
}

// Compacted or empty extensions are never de-TOASTed. The media seek is
// skipped only for a current no-image Version with no audio evidence, and a
// compacted Version counts as having none only when it carries its stub.
func TestHydrateSQLSkipsCompactedExtensionsAndAbsentMedia(t *testing.T) {
	t.Parallel()
	hot := hotHydrateHeadSQL + hotHydrateTailSQL
	for name, query := range map[string]string{"canonical": hydrateSQL(""), "mixed": hydrateMixedSQL("", 12), "hot": hot} {
		for _, fragment := range []string{
			"CASE WHEN v.extensions_blob_id IS NULL AND v.extensions<>'{}'::jsonb THEN v.extensions->'audio-transcribe.transcript'->'data' END AS transcript",
			"coalesce(v.has_image_parts IS FALSE AND v.image_parts_materialized_at=v.materialized_at,false) AS no_image_parts",
			"WHERE NOT c.lead AND NOT (c.no_image_parts AND c.transcript IS NULL AND (c.extensions_blob_id IS NULL OR c.extensions_stub)",
			"AND c.temporal IS NULL AND c.modality<>'audio' AND lower(coalesce(c.source_media_type,'')) NOT LIKE 'audio/%'",
			"AND lower(coalesce(c.source_media_type,'')) NOT LIKE 'video/%')",
		} {
			if !strings.Contains(query, fragment) {
				t.Fatalf("%s hydration SQL missing %q", name, fragment)
			}
		}
		// Every inline extension read sits behind a gate that skips '{}'.
		n := strings.Count(query, "v.extensions->")
		gated := strings.Count(query, "v.extensions<>'{}'::jsonb THEN v.extensions->") + strings.Count(query, "v.extensions ? 'quivr.metadata' THEN v.extensions->")
		if n != gated || n != 2 {
			t.Fatalf("%s hydration SQL reads inline extensions %d times, %d gated; want 2 gated", name, n, gated)
		}
	}
	if !strings.Contains(hot, "jsonb_array_length(sg.derivation->'source_ranges')>1 THEN sg.derivation->'source_ranges' END AS source_ranges_json") ||
		!strings.Contains(hot, "c.ordinal,c.source_ranges,c.source_ranges_json,c.source_separator") {
		t.Fatal("hot hydration must project multi-range source_ranges for inline verification")
	}
	// A hot hit's lead row keeps its n but never pairs with its fence row.
	mixed := hydrateMixedSQL("", 12)
	if !strings.Contains(mixed, "FROM eligible_hits h WHERE h.include_lead") ||
		!strings.Contains(mixed, "FULL JOIN fenced f ON (h.n,h.lead)=(f.n,f.lead)") ||
		!strings.Contains(hydrateSQL(""), "FROM hits h WHERE h.include_lead") {
		t.Fatal("mixed hydration must derive leads from every eligible hit that asked and keep lead rows apart from fences")
	}
}

// splitSourceExcerpts reproduces the canonical excerpts of a verified
// multi-range passage, or reports a mismatch so the hit falls back.
func TestSplitSourceExcerpts(t *testing.T) {
	t.Parallel()
	runes := utf8.RuneCountInString
	p1, p2, p3 := "één 🌌 packed lead opening", "第二段 packed lead continued", "tail ü"
	two := []content.SourceRange{{PartKey: "p1", Start: 0, End: runes(p1)}, {PartKey: "p2", Start: 0, End: runes(p2)}}
	three := []content.SourceRange{{PartKey: "p1", Start: 4, End: runes(p1)}, {PartKey: "p2", Start: 0, End: 3}, {PartKey: "p3", Start: 2, End: 2 + runes(p3)}}
	for _, tc := range []struct {
		name, text, sep string
		ranges          []content.SourceRange
		want            []string
	}{
		{"two ranges", p1 + "\n\n" + p2, "\n\n", two, []string{p1, p2}},
		{"three ranges", "🌌 packed lead opening" + " … " + "第二段" + " … " + p3, " … ", three, []string{"🌌 packed lead opening", "第二段", p3}},
		{"empty separator", p1 + p2, "", two, []string{p1, p2}},
		{"separator inside an excerpt", "a\n\nb" + "\n\n" + "c", "\n\n", []content.SourceRange{{PartKey: "x", End: 4}, {PartKey: "y", End: 1}}, []string{"a\n\nb", "c"}},
	} {
		start, end := tc.ranges[0].Start, tc.ranges[0].End
		got, ok := splitSourceExcerpts(tc.text, tc.sep, tc.ranges[0].PartKey, start, end, tc.ranges)
		if !ok || len(got) != len(tc.want) {
			t.Fatalf("%s: split = %+v, %t", tc.name, got, ok)
		}
		for k, e := range got {
			if e.Text != tc.want[k] || !reflect.DeepEqual(e.SourceRange, tc.ranges[k]) {
				t.Fatalf("%s: excerpt %d = %+v, want %q at %+v", tc.name, k, e, tc.want[k], tc.ranges[k])
			}
		}
	}
	for _, tc := range []struct {
		name, text, sep string
		ranges          []content.SourceRange
		partKey         string
	}{
		{"wrong separator", p1 + "\n" + p2, "\n\n", two, "p1"},
		{"tampered separator byte", p1 + "\n\r" + p2, "\n\n", two, "p1"},
		{"too short", p1 + "\n\n" + p2[:len(p2)-1], "\n\n", two, "p1"},
		{"too long", p1 + "\n\n" + p2 + "!", "\n\n", two, "p1"},
		{"invalid UTF-8", p1 + "\n\n" + p2[:len(p2)-1] + "\xff", "\n\n", two, "p1"},
		{"first range is not the segment", p1 + "\n\n" + p2, "\n\n", two, "p2"},
		{"empty range", p1 + "\n\n", "\n\n", []content.SourceRange{two[0], {PartKey: "p2", Start: 3, End: 3}}, "p1"},
		{"negative range", p1 + "\n\n" + p2, "\n\n", []content.SourceRange{two[0], {PartKey: "p2", Start: -1, End: runes(p2) - 1}}, "p1"},
		{"single range", p1, "\n\n", two[:1], "p1"},
	} {
		if got, ok := splitSourceExcerpts(tc.text, tc.sep, tc.partKey, tc.ranges[0].Start, tc.ranges[0].End, tc.ranges); ok {
			t.Fatalf("%s: split = %+v, want a mismatch", tc.name, got)
		}
	}
}
