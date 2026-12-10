package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/history"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// historyRetentionPerfTracer records client/server exchanges (each standalone
// query or pipelined batch counts as one exchange) and tracks how many
// exchanges occur while a stage holds its organization journal lock or table
// lock.
type historyRetentionPerfTracer struct {
	mu          sync.Mutex
	exchanges   [][]string
	activeCount atomic.Bool
}

func (tr *historyRetentionPerfTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if !tr.activeCount.Load() {
		return ctx
	}
	tr.mu.Lock()
	tr.exchanges = append(tr.exchanges, []string{strings.TrimSpace(d.SQL)})
	tr.mu.Unlock()
	return ctx
}

func (*historyRetentionPerfTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (tr *historyRetentionPerfTracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceBatchStartData) context.Context {
	if !tr.activeCount.Load() {
		return ctx
	}
	tr.mu.Lock()
	stmts := make([]string, 0, d.Batch.Len())
	for _, q := range d.Batch.QueuedQueries {
		stmts = append(stmts, strings.TrimSpace(q.SQL))
	}
	tr.exchanges = append(tr.exchanges, stmts)
	tr.mu.Unlock()
	return ctx
}

func (*historyRetentionPerfTracer) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {
}
func (*historyRetentionPerfTracer) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

func (tr *historyRetentionPerfTracer) reset() {
	tr.mu.Lock()
	tr.exchanges = nil
	tr.mu.Unlock()
	tr.activeCount.Store(true)
}

func (tr *historyRetentionPerfTracer) snapshot() [][]string {
	tr.activeCount.Store(false)
	tr.mu.Lock()
	defer tr.mu.Unlock()
	out := tr.exchanges
	tr.exchanges = nil
	return out
}

// historyRetentionPerfLockHeldExchanges counts how many subsequent network
// exchanges occur AFTER a journal or table lock is acquired before COMMIT or
// ROLLBACK ends the transaction.
func historyRetentionPerfLockHeldExchanges(exchanges [][]string) int {
	holding := false
	held := 0
	for _, ex := range exchanges {
		acquires := false
		ends := false
		for _, sql := range ex {
			upper := strings.ToUpper(strings.TrimSpace(sql))
			if strings.HasPrefix(upper, "LOCK TABLE ") ||
				strings.Contains(upper, "FROM ORGANIZATION_JOURNALS WHERE") {
				acquires = true
			}
			if upper == "COMMIT" || upper == "ROLLBACK" {
				ends = true
			}
		}
		if holding {
			held++
		}
		if acquires && !ends {
			holding = true
		} else if ends {
			holding = false
		}
	}
	return held
}

// historyRetentionPerfRTTProxy injects fixed turn-based network RTT between a
// pgxpool and PostgreSQL and counts actual TCP request/response turns.
type historyRetentionPerfRTTProxy struct {
	ln       net.Listener
	upstream string
	halfRTT  time.Duration
	turns    atomic.Int64
	counting atomic.Bool
	wg       sync.WaitGroup
}

func historyRetentionPerfNewRTTProxy(tb testing.TB, host string, port uint16, rtt time.Duration) *historyRetentionPerfRTTProxy {
	tb.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	p := &historyRetentionPerfRTTProxy{
		ln:       ln,
		upstream: net.JoinHostPort(host, strconv.Itoa(int(port))),
		halfRTT:  rtt / 2,
	}
	p.wg.Add(1)
	go p.acceptLoop()
	tb.Cleanup(func() {
		_ = ln.Close()
		p.wg.Wait()
	})
	return p
}

func (p *historyRetentionPerfRTTProxy) hostPort() (string, uint16) {
	addr := p.ln.Addr().(*net.TCPAddr)
	return addr.IP.String(), uint16(addr.Port)
}

func (p *historyRetentionPerfRTTProxy) acceptLoop() {
	defer p.wg.Done()
	for {
		client, err := p.ln.Accept()
		if err != nil {
			return
		}
		if tc, ok := client.(*net.TCPConn); ok {
			_ = tc.SetNoDelay(true)
		}
		server, err := net.Dial("tcp", p.upstream)
		if err != nil {
			_ = client.Close()
			continue
		}
		if tc, ok := server.(*net.TCPConn); ok {
			_ = tc.SetNoDelay(true)
		}
		p.wg.Add(1)
		go p.bridge(client, server)
	}
}

func (p *historyRetentionPerfRTTProxy) bridge(client, server net.Conn) {
	defer p.wg.Done()
	defer client.Close()
	defer server.Close()
	var turn atomic.Int32 // 0 = idle/server-spoke, 1 = client-spoke
	var done sync.WaitGroup
	done.Add(2)
	go func() {
		defer done.Done()
		buf := make([]byte, 32*1024)
		for {
			n, err := client.Read(buf)
			if n > 0 {
				if turn.Swap(1) == 0 {
					if p.counting.Load() {
						p.turns.Add(1)
					}
					if p.halfRTT > 0 {
						time.Sleep(p.halfRTT)
					}
				}
				if _, werr := server.Write(buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				if err != io.EOF {
					return
				}
				return
			}
		}
	}()
	go func() {
		defer done.Done()
		buf := make([]byte, 32*1024)
		for {
			n, err := server.Read(buf)
			if n > 0 {
				if turn.Swap(0) == 1 && p.halfRTT > 0 {
					time.Sleep(p.halfRTT)
				}
				if _, werr := client.Write(buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	done.Wait()
}

func historyRetentionPerfTracedPool(tb testing.TB, ctx context.Context, base *pgxpool.Pool, maxConns int32, rtt time.Duration) (*pgxpool.Pool, *historyRetentionPerfTracer, *historyRetentionPerfRTTProxy) {
	tb.Helper()
	cfg := base.Config().Copy()
	cfg.MaxConns = maxConns
	cfg.MinConns = 0
	tracer := &historyRetentionPerfTracer{}
	cfg.ConnConfig.Tracer = tracer
	var proxy *historyRetentionPerfRTTProxy
	if rtt > 0 {
		proxy = historyRetentionPerfNewRTTProxy(tb, cfg.ConnConfig.Host, cfg.ConnConfig.Port, rtt)
		cfg.ConnConfig.Host, cfg.ConnConfig.Port = proxy.hostPort()
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(pool.Close)
	if err := pool.Ping(ctx); err != nil {
		tb.Fatal(err)
	}
	return pool, tracer, proxy
}

func historyRetentionPerfAssertCleanPool(tb testing.TB, ctx context.Context, pool *pgxpool.Pool) {
	tb.Helper()
	if n := pool.Stat().AcquiredConns(); n != 0 {
		tb.Fatalf("pool leaked %d acquired connections", n)
	}
	for _, conn := range pool.AcquireAllIdle(ctx) {
		status := conn.Conn().PgConn().TxStatus()
		conn.Release()
		if status != 'I' {
			tb.Fatalf("pooled connection left in tx status %q, want 'I'", status)
		}
	}
}

func historyRetentionPerfStageByKind(tb testing.TB, kind string) historyStage {
	tb.Helper()
	for _, st := range historyStages {
		if st.kind == kind {
			return st
		}
	}
	tb.Fatalf("unknown history stage %q", kind)
	return historyStage{}
}

func historyRetentionPerfCursor(tb testing.TB, ctx context.Context, pool *pgxpool.Pool, kind string) string {
	tb.Helper()
	var cursor json.RawMessage
	if err := pool.QueryRow(ctx, `SELECT cursor FROM history_retention_progress WHERE kind=$1`, kind).Scan(&cursor); err != nil {
		tb.Fatalf("read cursor for %s: %v", kind, err)
	}
	return string(cursor)
}

// historyRetentionPerfSeedAllStages populates deterministic rows across all 7
// retention stages for the given organizations. Each org receives rowsPerOrg
// rows per stage.
func historyRetentionPerfSeedAllStages(tb testing.TB, ctx context.Context, pool *pgxpool.Pool, orgs []string, rowsPerOrg int, expired bool) {
	tb.Helper()
	ageExpr := "now() - interval '90 days'"
	if !expired {
		ageExpr = "now()"
	}
	for oi, org := range orgs {
		corpusID := fmt.Sprintf("corpus-%d", oi)
		recordID := fmt.Sprintf("rec-%d", oi)
		blobID := fmt.Sprintf("blob-%d", oi)
		liveVerID := fmt.Sprintf("ver-live-%d", oi)
		deadVerID := fmt.Sprintf("ver-dead-%d", oi)
		sqID := fmt.Sprintf("sq-%d", oi)
		sqVerID := fmt.Sprintf("sqv-%d", oi)
		subID := fmt.Sprintf("sub-%d", oi)
		subVerID := fmt.Sprintf("subv-%d", oi)

		batch := &pgx.Batch{}
		batch.Queue(`INSERT INTO organization_journals(organization, last_sequence) VALUES ($1, 100000) ON CONFLICT DO NOTHING`, org)
		batch.Queue(`INSERT INTO monitoring_checkpoints(organization, position) VALUES ($1, 100000) ON CONFLICT DO NOTHING`, org)
		batch.Queue(`INSERT INTO change_journal_prunes(organization, pruned_through) VALUES ($1, 100000) ON CONFLICT DO NOTHING`, org)
		batch.Queue(`INSERT INTO corpora(organization, id, request_key, canonical_request, name, retrieval) VALUES ($1, $2, $2, '{}'::bytea, 'Bench', '{}'::jsonb)`, org, corpusID)
		batch.Queue(`INSERT INTO content_blobs(organization, blob_id, object_key, sha256, byte_length) VALUES ($1, $2, 'obj/'||$2, repeat('a', 64), 16)`, org, blobID)
		batch.Queue(`INSERT INTO records(organization, id, corpus_id, namespace, record_key, acceptance_order, desired_order, desired_version_id, current_version_id) VALUES ($1, $2, $3, 'ns', 'rk', 2, 2, $4, $4)`, org, recordID, corpusID, liveVerID)
		batch.Queue(`INSERT INTO record_versions(organization, id, record_id, slot, digest, acceptance_order, source_position, text_blob_id, manifest_blob_id, provenance, processing, quarantined) VALUES ($1, $2, $3, 'slot-live', 'dig-live', 2, 'pos-2', $4, $4, '{}'::jsonb, 'idle', false), ($1, $5, $3, 'slot-dead', 'dig-dead', 1, 'pos-1', $4, $4, '{}'::jsonb, 'idle', false)`, org, liveVerID, recordID, blobID, deadVerID)
		batch.Queue(`INSERT INTO saved_queries(organization, id, name, current_version_id) VALUES ($1, $2, 'Q', $3)`, org, sqID, sqVerID)
		batch.Queue(`INSERT INTO saved_query_versions(organization, saved_query_id, id, definition, corpus_ids) VALUES ($1, $2, $3, '{}'::jsonb, ARRAY[$4])`, org, sqID, sqVerID, corpusID)
		batch.Queue(`INSERT INTO subscriptions(organization, id, name, current_version_id) VALUES ($1, $2, 'S', $3)`, org, subID, subVerID)
		batch.Queue(`INSERT INTO subscription_versions(organization, subscription_id, id, saved_query_id, saved_query_version_id, evaluator, destination_id, activation_position) VALUES ($1, $2, $3, $4, $5, '{}'::jsonb, 'dest', 0)`, org, subID, subVerID, sqID, sqVerID)
		batch.Queue(fmt.Sprintf(`INSERT INTO ingestion_receipts(organization, id, request_key, canonical_request, command, corpus_id, record_id, acceptance_order, slot, digest, version_id, state, outcome, accepted_at, request_digest)
SELECT $1, format('rcpt-%%05s', n), format('rk-%%05s', n), 'audit-payload'::bytea, '{"detail":"x"}'::jsonb, $2, $3, n, 'slot-dead', 'dig-dead', $4, 'resolved', 'created', %s, decode(repeat('ab', 32), 'hex')
FROM generate_series(1, $5) n`, ageExpr), org, corpusID, recordID, deadVerID, rowsPerOrg)
		batch.Queue(fmt.Sprintf(`INSERT INTO accepted_revisions(organization, record_id, slot, digest, version_id, acceptance_order, source_position, command, accepted_at)
SELECT $1, $2, format('rev-%%05s', n), 'dig-dead', $3, n, 'pos', '{"detail":"rev"}'::jsonb, %s
FROM generate_series(1, $4) n`, ageExpr), org, recordID, deadVerID, rowsPerOrg)
		batch.Queue(fmt.Sprintf(`INSERT INTO evaluation_intents(organization, subscription_version_id, sequence, subscription_id, corpus_id, record_id, record_version_id, state, outcome, retention_started_at)
SELECT $1, $2, n, $3, $4, $5, $6, 'done', CASE WHEN n = 1 THEN 'no_match' ELSE 'ineligible' END, %s
FROM generate_series(1, $7) n`, ageExpr), org, subVerID, subID, corpusID, recordID, deadVerID, rowsPerOrg)
		batch.Queue(`INSERT INTO record_versions(organization, id, record_id, slot, digest, acceptance_order, source_position, text_blob_id, manifest_blob_id, provenance, processing, quarantined)
SELECT $1, format('ver-m-%05s', n), $2, format('slot-m-%05s', n), 'dig-m', n+10, 'pos', $3, $3, '{}'::jsonb, 'idle', false
FROM generate_series(1, $4) n`, org, recordID, blobID, rowsPerOrg)
		batch.Queue(fmt.Sprintf(`INSERT INTO matches(organization, id, subscription_id, subscription_version_id, saved_query_id, saved_query_version_id, corpus_id, record_id, record_version_id, evidence, position, retention_started_at)
SELECT $1, format('match-%%05s', n), $2, $3, $4, $5, $6, $7, format('ver-m-%%05s', n), '{"explanation":"bench"}'::jsonb, 10, %s
FROM generate_series(1, $8) n`, ageExpr), org, subID, subVerID, sqID, sqVerID, corpusID, recordID, rowsPerOrg)
		batch.Queue(fmt.Sprintf(`INSERT INTO monitoring_notices(organization, event_id, kind, match_id, record_id, record_version_id, subscription_id, subscription_version_id, delivery_id, body, position, retention_started_at)
SELECT $1, format('ev-%%05s', n), 'match', format('match-%%05s', n), $2, format('ver-m-%%05s', n), $3, $4, NULL, 'notice-body'::bytea, 10, %s
FROM generate_series(1, $5) n`, ageExpr), org, recordID, subID, subVerID, rowsPerOrg)
		batch.Queue(fmt.Sprintf(`INSERT INTO parallel_queue_observations(organization, record_id, revision, applied_revision, changed_at)
SELECT $1, format('qobs-%%05s', n), 2, 2, %s
FROM generate_series(1, $2) n`, ageExpr), org, rowsPerOrg)
		batch.Queue(fmt.Sprintf(`INSERT INTO journal_request_claims(organization, family, request_key, retention_started_at)
SELECT $1, 'ingestion', format('claim-%%05s', n), %s
FROM generate_series(1, $2) n`, ageExpr), org, rowsPerOrg)

		if err := pool.SendBatch(ctx, batch).Close(); err != nil {
			tb.Fatalf("seed org %s: %v", org, err)
		}
	}
}

func historyRetentionPerfPercentile(samples []time.Duration, pct float64) time.Duration {
	if len(samples) == 0 {
		return 0
	}
	sorted := slices.Clone(samples)
	slices.Sort(sorted)
	idx := int(float64(len(sorted)-1) * pct)
	return sorted[idx]
}

// TestHistoryRetentionPerfPreparedSQL verifies every stage precomputes its
// checkpoint/next-org query, folded cursor-update mutation query, and table
// lock statement with intact parameter bindings and cursor semantics.
func TestHistoryRetentionPerfPreparedSQL(t *testing.T) {
	t.Parallel()
	if len(historyStages) != 7 {
		t.Fatalf("historyStages len=%d, want 7", len(historyStages))
	}
	for _, st := range historyStages {
		if st.nextOrgSQL == "" || st.mutationSQL == "" {
			t.Fatalf("stage %s missing precomputed SQL", st.kind)
		}
		if !strings.Contains(st.nextOrgSQL, "FOR UPDATE SKIP LOCKED") ||
			!strings.Contains(st.nextOrgSQL, "UPDATE history_retention_progress h SET cursor='[]'::jsonb") {
			t.Fatalf("stage %s nextOrgSQL missing checkpoint lock or reset CTE:\n%s", st.kind, st.nextOrgSQL)
		}
		if !strings.Contains(st.mutationSQL, "UPDATE history_retention_progress h SET cursor=n.cursor FROM next_cursor n WHERE h.kind=$5") {
			t.Fatalf("stage %s mutationSQL missing folded cursor update CTE:\n%s", st.kind, st.mutationSQL)
		}
		if st.clock != strings.Contains(st.mutationSQL, "clocked AS (UPDATE ") {
			t.Fatalf("stage %s clock=%v mismatch in mutationSQL", st.kind, st.clock)
		}
		if (st.tableLock != "") != (st.lockSQL != "") {
			t.Fatalf("stage %s tableLock=%q lockSQL=%q mismatch", st.kind, st.tableLock, st.lockSQL)
		}
		if st.kind == "evaluations" {
			if !strings.Contains(st.nextOrgSQL, "::bigint,0)") || !strings.Contains(st.mutationSQL, "::bigint,0)") {
				t.Fatalf("evaluations stage lost bigint sequence cursor cast")
			}
		}
	}
}

// TestHistoryRetentionPerfRoundTripsAndZeroLockHeldRTTs proves the exact
// client/server exchange count (and zero exchanges while holding journal or
// table locks) across active, wrap-around, empty, and contended paths on a
// single-connection pool.
func TestHistoryRetentionPerfRoundTripsAndZeroLockHeldRTTs(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	base := MigratedAdapterPool(t, ctx)
	historyRetentionPerfSeedAllStages(t, ctx, base, []string{"org-a", "org-b"}, 4, true)

	// Single connection proves every batch is drained and no tx is ever leaked.
	pool, tracer, _ := historyRetentionPerfTracedPool(t, ctx, base, 1, 0)
	store := HistoryStore{Pool: pool}
	policy := history.Policy{ImportDetail: 30 * 24 * time.Hour, AlertDetail: 30 * 24 * time.Hour}

	// Pass 1 (active, batch=2): every stage does exactly 3 exchanges:
	// (1) BEGIN + SET LOCAL, (2) setup batch, (3) lock + mutation+progress CTE + COMMIT.
	// Total across all 7 stages = 21 exchanges (was 65: -67.7%), 0 lock-held exchanges (was 23).
	tracer.reset()
	reclaimed, err := store.PruneHistory(ctx, policy, 2)
	if err != nil {
		t.Fatalf("active pass 1: %v", err)
	}
	ex := tracer.snapshot()
	if len(ex) != 21 {
		t.Fatalf("active pass 1 took %d exchanges, want 21: %q", len(ex), ex)
	}
	if held := historyRetentionPerfLockHeldExchanges(ex); held != 0 {
		t.Fatalf("active pass 1 held locks across %d network exchanges, want 0", held)
	}
	// Stage-level reclamation check on pass 1 (org-a, first 2 rows per stage):
	// receipts: 2, revisions: 2, evaluations: 1 (seq=1 is earliest decided no_match, seq=2 is ineligible),
	// notices: 2, matches: 2, queue_observations: 2, request_claims: 2 => 13 total.
	if reclaimed != 13 {
		t.Fatalf("active pass 1 reclaimed %d rows, want 13", reclaimed)
	}
	historyRetentionPerfAssertCleanPool(t, ctx, pool)

	// Drain remaining pages across org-a and org-b until every stage wraps to [].
	total := reclaimed
	for range 6 {
		n, err := store.PruneHistory(ctx, policy, 2)
		if err != nil {
			t.Fatalf("drain pass: %v", err)
		}
		total += n
	}
	// Total across 2 orgs x 4 rows per stage:
	// receipts: 8, revisions: 8, evaluations: 6 (seq=1 kept per org),
	// notices: 8, matches: 8, queue_observations: 8, request_claims: 8 => 54.
	if total != 54 {
		t.Fatalf("total reclaimed across multi-org drain = %d, want 54", total)
	}

	// Verify empty/idle pass on table-locked (now empty) tables does 3 exchanges
	// per stage (was 7: -57.1%) and creates zero dead tuple churn when cursor is
	// already '[]'.
	for _, kind := range []string{"queue_observations", "request_claims"} {
		st := historyRetentionPerfStageByKind(t, kind)
		// Ensure cursor is at '[]'.
		if historyRetentionPerfCursor(t, ctx, base, kind) != "[]" {
			if _, err := store.historyBatch(ctx, policy, st, 10); err != nil {
				t.Fatalf("wrap %s: %v", kind, err)
			}
		}
		if got := historyRetentionPerfCursor(t, ctx, base, kind); got != "[]" {
			t.Fatalf("%s cursor after wrap = %s, want []", kind, got)
		}
		var xminBefore string
		if err := base.QueryRow(ctx, `SELECT xmin::text FROM history_retention_progress WHERE kind=$1`, kind).Scan(&xminBefore); err != nil {
			t.Fatal(err)
		}
		tracer.reset()
		n, err := store.historyBatch(ctx, policy, st, 10)
		if err != nil || n != 0 {
			t.Fatalf("idle %s: n=%d err=%v", kind, n, err)
		}
		ex := tracer.snapshot()
		if len(ex) != 3 {
			t.Fatalf("idle %s took %d exchanges, want 3: %q", kind, len(ex), ex)
		}
		var xminAfter string
		if err := base.QueryRow(ctx, `SELECT xmin::text FROM history_retention_progress WHERE kind=$1`, kind).Scan(&xminAfter); err != nil {
			t.Fatal(err)
		}
		if xminBefore != xminAfter {
			t.Fatalf("idle %s rewrote unchanged cursor row (xmin %s -> %s)", kind, xminBefore, xminAfter)
		}
	}
	historyRetentionPerfAssertCleanPool(t, ctx, pool)
}

// TestHistoryRetentionPerfEvaluationBigintCursorOrder verifies numeric bigint
// ordering for evaluation_intents.sequence across cursor pagination boundaries
// (sequence 1, 2, 9, 10, 11 must paginate in numeric order, not lexicographic).
func TestHistoryRetentionPerfEvaluationBigintCursorOrder(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	pool := MigratedAdapterPool(t, ctx)
	historyRetentionPerfSeedAllStages(t, ctx, pool, []string{"org-seq"}, 12, true)

	store := HistoryStore{Pool: pool}
	policy := history.Policy{ImportDetail: 30 * 24 * time.Hour, AlertDetail: 30 * 24 * time.Hour}
	stage := historyRetentionPerfStageByKind(t, "evaluations")

	// With batch=2 over sequences 1..12:
	// page 1: [1,2] -> cursor [..., 2], deletes seq 2 (1 row)
	// page 2: [3,4] -> cursor [..., 4], deletes seq 3,4 (2 rows)
	// page 3: [5,6] -> cursor [..., 6], deletes seq 5,6 (2 rows)
	// page 4: [7,8] -> cursor [..., 8], deletes seq 7,8 (2 rows)
	// page 5: [9,10] -> cursor [..., 10], deletes seq 9,10 (2 rows)
	// page 6: [11,12] -> cursor [..., 12], deletes seq 11,12 (2 rows)
	// page 7: empty -> resets cursor to [] (0 rows)
	wantSeqs := []int64{2, 4, 6, 8, 10, 12}
	wantRemoved := []int{1, 2, 2, 2, 2, 2}
	for i, wantSeq := range wantSeqs {
		n, err := store.historyBatch(ctx, policy, stage, 2)
		if err != nil || n != wantRemoved[i] {
			t.Fatalf("page %d: removed=%d err=%v, want %d", i+1, n, err, wantRemoved[i])
		}
		var cur []any
		if err := json.Unmarshal([]byte(historyRetentionPerfCursor(t, ctx, pool, "evaluations")), &cur); err != nil {
			t.Fatal(err)
		}
		if len(cur) != 3 || int64(cur[2].(float64)) != wantSeq {
			t.Fatalf("page %d cursor=%v, want sequence=%d", i+1, cur, wantSeq)
		}
	}
	n, err := store.historyBatch(ctx, policy, stage, 2)
	if err != nil || n != 0 {
		t.Fatalf("wrap page: removed=%d err=%v", n, err)
	}
	if got := historyRetentionPerfCursor(t, ctx, pool, "evaluations"); got != "[]" {
		t.Fatalf("cursor after wrap = %s, want []", got)
	}
	var remaining int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM evaluation_intents WHERE organization='org-seq'`).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 1 {
		t.Fatalf("remaining evaluation_intents = %d, want 1 (earliest decided)", remaining)
	}
}

// TestHistoryRetentionPerfContentionAndErrorHandling proves exact parity on:
// - SKIP LOCKED checkpoint contention (skips cleanly with 0 error)
// - Concurrent deletion race between nextOrg and candidates (resets cursor to [])
// - Table-lock NOWAIT 55P03 contention (skips cleanly without advancing cursor)
// - Journal-locked 55P03 contention (propagates error, never swallowed)
// - Policy validation and canceled context handling
// All verified on a single-connection pool to guarantee zero leaked txs.
func TestHistoryRetentionPerfContentionAndErrorHandling(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	base := MigratedAdapterPool(t, ctx)
	historyRetentionPerfSeedAllStages(t, ctx, base, []string{"org-c"}, 3, true)

	pool, tracer, _ := historyRetentionPerfTracedPool(t, ctx, base, 1, 0)
	store := HistoryStore{Pool: pool}
	policy := history.Policy{ImportDetail: 30 * 24 * time.Hour, AlertDetail: 30 * 24 * time.Hour}

	// Policy validation edge cases.
	if n, err := store.PruneHistory(ctx, history.Policy{Disabled: true}, 0); err != nil || n != 0 {
		t.Fatalf("disabled policy: n=%d err=%v", n, err)
	}
	for _, bad := range []struct {
		p history.Policy
		b int
	}{
		{policy, 0},
		{policy, 1001},
		{history.Policy{ImportDetail: 0, AlertDetail: time.Hour}, 10},
		{history.Policy{ImportDetail: time.Hour, AlertDetail: 0}, 10},
	} {
		if _, err := store.PruneHistory(ctx, bad.p, bad.b); err == nil {
			t.Fatalf("invalid policy %+v batch %d succeeded", bad.p, bad.b)
		}
	}
	canceledCtx, cancelNow := context.WithCancel(ctx)
	cancelNow()
	if _, err := store.PruneHistory(canceledCtx, policy, 10); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx err=%v, want context.Canceled", err)
	}

	// 1. Contended checkpoint row (SKIP LOCKED): stage is skipped cleanly in 3 exchanges
	// (BEGIN+SET LOCAL, setup batch, ROLLBACK), without touching rows or failing.
	if _, err := base.Exec(ctx, `INSERT INTO history_retention_progress(kind) VALUES('receipts') ON CONFLICT DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	holder, err := base.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(context.WithoutCancel(ctx))
	if _, err := holder.Exec(ctx, `SELECT cursor FROM history_retention_progress WHERE kind='receipts' FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	receiptsStage := historyRetentionPerfStageByKind(t, "receipts")
	tracer.reset()
	if n, err := store.historyBatch(ctx, policy, receiptsStage, 10); err != nil || n != 0 {
		t.Fatalf("contended checkpoint: n=%d err=%v", n, err)
	}
	if ex := tracer.snapshot(); len(ex) != 3 {
		t.Fatalf("contended checkpoint took %d exchanges, want 3: %q", len(ex), ex)
	}
	historyRetentionPerfAssertCleanPool(t, ctx, pool)
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	// 2. Table-lock NOWAIT contention (55P03): skips cleanly, cursor untouched,
	// connection cleanly rolled back.
	reader, err := base.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Rollback(context.WithoutCancel(ctx))
	if _, err := reader.Exec(ctx, `SELECT 1 FROM parallel_queue_observations LIMIT 1`); err != nil {
		t.Fatal(err)
	}
	queueStage := historyRetentionPerfStageByKind(t, "queue_observations")
	if n, err := store.historyBatch(ctx, policy, queueStage, 10); err != nil || n != 0 {
		t.Fatalf("table-lock 55P03: n=%d err=%v", n, err)
	}
	historyRetentionPerfAssertCleanPool(t, ctx, pool)
	if err := reader.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	// 3. Journal-locked 55P03 contention MUST propagate to caller (not swallowed).
	jHolder, err := base.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer jHolder.Rollback(context.WithoutCancel(ctx))
	if _, err := jHolder.Exec(ctx, `SELECT last_sequence FROM organization_journals WHERE organization='org-c' FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	_, err = store.historyBatch(ctx, policy, receiptsStage, 10)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Fatalf("journal-locked contention err=%v, want SQLSTATE 55P03", err)
	}
	historyRetentionPerfAssertCleanPool(t, ctx, pool)
	if err := jHolder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	// 4. Concurrent deletion race: if org's rows vanish between Phase 1 nextOrg
	// and Phase 2 candidates, the folded progress CTE resets cursor to '[]'
	// (matching original COALESCE(..., '[]'::jsonb) semantics).
	if _, err := base.Exec(ctx, `
INSERT INTO history_retention_progress(kind, cursor)
VALUES ('queue_observations', '["org-c","qobs-00001"]'::jsonb)
ON CONFLICT (kind) DO UPDATE SET cursor = EXCLUDED.cursor`); err != nil {
		t.Fatal(err)
	}
	// Pause queue_observations after Phase 1 while deleting the remaining rows.
	// We simulate the exact SQL behavior directly by executing mutationSQL with
	// a cursor past all existing rows of org-c.
	tx, err := base.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var removed int
	if err := tx.QueryRow(ctx, queueStage.mutationSQL, json.RawMessage(`["org-c","qobs-99999"]`), "org-c", 10, policy.ImportDetail.Seconds(), queueStage.kind).Scan(&removed); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if removed != 0 {
		t.Fatalf("empty candidates removed=%d, want 0", removed)
	}
	if got := historyRetentionPerfCursor(t, ctx, base, "queue_observations"); got != "[]" {
		t.Fatalf("empty candidates cursor = %s, want []", got)
	}
}

// TestHistoryRetentionPerfQueryPlansUsePrimaryKey verifies PostgreSQL 17 uses
// indexed scans (not Seq Scan) for nextOrgSQL across all 7 retention tables
// when populated.
func TestHistoryRetentionPerfQueryPlansUsePrimaryKey(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	pool := MigratedAdapterPool(t, ctx)
	historyRetentionPerfSeedAllStages(t, ctx, pool, []string{"org-plan-a", "org-plan-b"}, 200, false)

	for _, st := range historyStages {
		if _, err := pool.Exec(ctx, `ANALYZE `+st.table); err != nil {
			t.Fatalf("ANALYZE %s: %v", st.table, err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO history_retention_progress(kind) VALUES($1) ON CONFLICT DO NOTHING`, st.kind); err != nil {
			t.Fatal(err)
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := tx.Query(ctx, `EXPLAIN (FORMAT TEXT) `+st.nextOrgSQL, st.kind)
		if err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("EXPLAIN %s: %v", st.kind, err)
		}
		lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
		_ = tx.Rollback(ctx)
		if err != nil {
			t.Fatal(err)
		}
		plan := strings.Join(lines, "\n")
		if strings.Contains(plan, "Seq Scan on "+st.table) {
			t.Fatalf("stage %s nextOrgSQL regressed to Seq Scan on %s:\n%s", st.kind, st.table, plan)
		}
	}
}

// TestHistoryRetentionPerfConcurrentWorkersRace exercises concurrent PruneHistory
// workers under -race and verifies exact reclamation totals and clean pools.
func TestHistoryRetentionPerfConcurrentWorkersRace(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	pool := MigratedAdapterPool(t, ctx)
	historyRetentionPerfSeedAllStages(t, ctx, pool, []string{"org-w1", "org-w2", "org-w3"}, 10, true)

	store := HistoryStore{Pool: pool}
	policy := history.Policy{ImportDetail: 30 * 24 * time.Hour, AlertDetail: 30 * 24 * time.Hour}

	const workers = 4
	var total atomic.Int64
	var wg sync.WaitGroup
	errs := make([]error, workers)
	for i := range workers {
		wg.Go(func() {
			for range 12 {
				n, err := store.PruneHistory(ctx, policy, 5)
				total.Add(int64(n))
				if err != nil {
					// On a heavily loaded runner, concurrent workers locking the
					// same organization_journals row can hit lock_timeout (55P03);
					// any other error is unexpected.
					var pgErr *pgconn.PgError
					if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
						errs[i] = err
						return
					}
				}
			}
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d: %v", i, err)
		}
	}
	// Finish any trailing wrap-around deterministically on a single worker.
	for range 6 {
		n, err := store.PruneHistory(ctx, policy, 50)
		if err != nil {
			t.Fatal(err)
		}
		total.Add(int64(n))
	}
	// 3 orgs x 10 rows per stage: 6 stages reclaim all 30 = 180; evaluations keeps
	// 1 earliest decided row per org => 27; total = 207.
	if got := total.Load(); got != 207 {
		t.Fatalf("concurrent workers reclaimed %d rows, want 207", got)
	}
	historyRetentionPerfAssertCleanPool(t, ctx, pool)
}

func historyRetentionPerfRunBench(b *testing.B, active bool, rtt time.Duration) {
	ctx := b.Context()
	base := MigratedAdapterPool(b, ctx)
	if active {
		// Seed non-expired rows so every PruneHistory call scans a real
		// candidate page and advances the cursor across all 7 stages cleanly.
		historyRetentionPerfSeedAllStages(b, ctx, base, []string{"bench-org-a", "bench-org-b"}, 250, false)
	}
	pool, tracer, proxy := historyRetentionPerfTracedPool(b, ctx, base, 1, rtt)
	store := HistoryStore{Pool: pool}
	policy := history.Policy{ImportDetail: 30 * 24 * time.Hour, AlertDetail: 30 * 24 * time.Hour}

	// Warm statement cache on the single pooled connection.
	for range 3 {
		if _, err := store.PruneHistory(ctx, policy, 10); err != nil {
			b.Fatal(err)
		}
	}

	samples := make([]time.Duration, 0, b.N)
	var totalExchanges int64
	var totalLockHeld int64
	var totalWireRTT int64

	b.ResetTimer()
	for range b.N {
		tracer.reset()
		if proxy != nil {
			proxy.turns.Store(0)
			proxy.counting.Store(true)
		}
		start := time.Now()
		if _, err := store.PruneHistory(ctx, policy, 10); err != nil {
			b.Fatal(err)
		}
		elapsed := time.Since(start)
		if proxy != nil {
			proxy.counting.Store(false)
			totalWireRTT += proxy.turns.Load()
		}
		ex := tracer.snapshot()
		totalExchanges += int64(len(ex))
		totalLockHeld += int64(historyRetentionPerfLockHeldExchanges(ex))
		samples = append(samples, elapsed)
	}
	b.StopTimer()

	p50 := historyRetentionPerfPercentile(samples, 0.50)
	p95 := historyRetentionPerfPercentile(samples, 0.95)
	b.ReportMetric(float64(totalExchanges)/float64(b.N), "exchanges/op")
	b.ReportMetric(float64(totalLockHeld)/float64(b.N), "lock_held_exch/op")
	if proxy != nil {
		b.ReportMetric(float64(totalWireRTT)/float64(b.N), "wire_rtts/op")
		b.ReportMetric(float64(p50)/float64(time.Millisecond), "p50_ms")
		b.ReportMetric(float64(p95)/float64(time.Millisecond), "p95_ms")
	} else {
		b.ReportMetric(float64(p50)/float64(time.Microsecond), "p50_us")
		b.ReportMetric(float64(p95)/float64(time.Microsecond), "p95_us")
	}
	historyRetentionPerfAssertCleanPool(b, ctx, pool)
}

func BenchmarkHistoryRetentionPruneActiveLoopback(b *testing.B) {
	historyRetentionPerfRunBench(b, true, 0)
}

func BenchmarkHistoryRetentionPruneEmptyLoopback(b *testing.B) {
	historyRetentionPerfRunBench(b, false, 0)
}

func BenchmarkHistoryRetentionPruneActive1msRTT(b *testing.B) {
	historyRetentionPerfRunBench(b, true, time.Millisecond)
}

func BenchmarkHistoryRetentionPruneEmpty1msRTT(b *testing.B) {
	historyRetentionPerfRunBench(b, false, time.Millisecond)
}
