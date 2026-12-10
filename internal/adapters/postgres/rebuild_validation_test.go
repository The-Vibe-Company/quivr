package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/operations"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// rebuildValidationRTTTracer counts database round trips (single queries and
// SendBatch exchanges) and SQL statements, separating the per-page validation
// preamble from transaction framing and page/cursor statements.
type rebuildValidationRTTTracer struct {
	mu           sync.Mutex
	totalRTTs    int64
	preambleRTTs int64
	stmts        int64
	inPreamble   bool
}

func (t *rebuildValidationRTTTracer) reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.totalRTTs = 0
	t.preambleRTTs = 0
	t.stmts = 0
	t.inPreamble = false
}

func (t *rebuildValidationRTTTracer) snapshot() (totalRTTs, preambleRTTs, stmts int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.totalRTTs, t.preambleRTTs, t.stmts
}

func isRebuildValidationPostPreambleSQL(sql string) bool {
	return strings.Contains(sql, "FROM records") ||
		strings.Contains(sql, "projection_rebuild_dirty_records") ||
		strings.Contains(sql, "scan_cursor=$4") ||
		strings.Contains(sql, "owner_gap=true")
}

func isRebuildValidationTxControlSQL(sql string) bool {
	trimmed := strings.TrimSpace(strings.ToLower(sql))
	return trimmed == "begin" || trimmed == "commit" || trimmed == "rollback"
}

func (t *rebuildValidationRTTTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.totalRTTs++
	t.stmts++
	if strings.Contains(d.SQL, "pg_try_advisory_xact_lock_shared") {
		t.inPreamble = true
	}
	if t.inPreamble {
		if isRebuildValidationTxControlSQL(d.SQL) || isRebuildValidationPostPreambleSQL(d.SQL) {
			t.inPreamble = false
		} else {
			t.preambleRTTs++
		}
	}
	return ctx
}

func (t *rebuildValidationRTTTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
}

func (t *rebuildValidationRTTTracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceBatchStartData) context.Context {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.totalRTTs++
	if d.Batch != nil {
		t.stmts += int64(d.Batch.Len())
		for _, item := range d.Batch.QueuedQueries {
			if strings.Contains(item.SQL, "pg_try_advisory_xact_lock_shared") {
				t.preambleRTTs++
				t.inPreamble = false
				break
			}
		}
	}
	return ctx
}

func (t *rebuildValidationRTTTracer) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {
}

func (t *rebuildValidationRTTTracer) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {
}

var (
	_ pgx.QueryTracer = (*rebuildValidationRTTTracer)(nil)
	_ pgx.BatchTracer = (*rebuildValidationRTTTracer)(nil)
)

type fakePreambleTx struct {
	pgx.Tx
	batches []*pgx.Batch
	results *fakePreambleBatchResults
}

func (tx *fakePreambleTx) SendBatch(_ context.Context, b *pgx.Batch) pgx.BatchResults {
	tx.batches = append(tx.batches, b)
	return tx.results
}

type fakePreambleRow struct {
	scan func(dest ...any) error
}

func (r fakePreambleRow) Scan(dest ...any) error {
	return r.scan(dest...)
}

type fakePreambleBatchResults struct {
	rows     []fakePreambleRow
	idx      int
	closed   bool
	closeErr error
}

func (r *fakePreambleBatchResults) Exec() (pgconn.CommandTag, error) { return pgconn.CommandTag{}, nil }
func (r *fakePreambleBatchResults) Query() (pgx.Rows, error)         { return nil, nil }
func (r *fakePreambleBatchResults) QueryRow() pgx.Row {
	if r.idx >= len(r.rows) {
		return fakePreambleRow{scan: func(...any) error { return fmt.Errorf("unexpected QueryRow call %d", r.idx) }}
	}
	row := r.rows[r.idx]
	r.idx++
	return row
}
func (r *fakePreambleBatchResults) Close() error {
	r.closed = true
	return r.closeErr
}

// TestRebuildValidationPreambleBatchContract verifies that
// loadRebuildValidationPreamble pipelines lock acquisition, validation row
// locking, and state computation in a single SendBatch round trip and preserves
// all contention, ErrNotRunning, and error-propagation paths.
func TestRebuildValidationPreambleBatchContract(t *testing.T) {
	t.Run("success_single_batch_3_statements", func(t *testing.T) {
		res := &fakePreambleBatchResults{
			rows: []fakePreambleRow{
				{scan: func(dest ...any) error {
					*(dest[0].(*bool)) = true
					return nil
				}},
				{scan: func(dest ...any) error {
					*(dest[0].(*[]byte)) = []byte(`{"epoch":"e1"}`)
					*(dest[1].(*string)) = "v_cur"
					*(dest[2].(*bool)) = false
					*(dest[3].(*string)) = "corpus_1"
					*(dest[4].(*string)) = "gen_2"
					return nil
				}},
				{scan: func(dest ...any) error {
					*(dest[0].(*[]byte)) = []byte(`{"epoch":"e2"}`)
					*(dest[1].(*[]byte)) = []byte(`{"default":"p1","routes":{}}`)
					*(dest[2].(*bool)) = true
					return nil
				}},
			},
		}
		tx := &fakePreambleTx{results: res}
		got, err := loadRebuildValidationPreamble(context.Background(), tx, "org_1", "op_1")
		if err != nil {
			t.Fatalf("loadRebuildValidationPreamble err = %v", err)
		}
		if !res.closed {
			t.Fatal("batch results were not closed")
		}
		if len(tx.batches) != 1 || tx.batches[0].Len() != 3 {
			t.Fatalf("batches = %d (len=%d), want 1 batch with 3 statements", len(tx.batches), tx.batches[0].Len())
		}
		q := tx.batches[0].QueuedQueries
		if !strings.Contains(q[0].SQL, "pg_try_advisory_xact_lock_shared") || len(q[0].Arguments) != 1 || q[0].Arguments[0] != projectionRoutingLock {
			t.Fatalf("stmt 0 = %q args=%v", q[0].SQL, q[0].Arguments)
		}
		if !strings.Contains(q[1].SQL, "FOR UPDATE OF s") || !strings.Contains(q[1].SQL, "current_setting('quivr.rebuild_validation_lock',true)='1'") {
			t.Fatalf("stmt 1 missing lock guard or FOR UPDATE OF s: %s", q[1].SQL)
		}
		if !strings.Contains(q[2].SQL, "active_pipeline_plan") || !strings.Contains(q[2].SQL, "pipeline_plan_roles") || !strings.Contains(q[2].SQL, "routing_switch_state") {
			t.Fatalf("stmt 2 missing combined preamble CTEs: %s", q[2].SQL)
		}
		if !got.shared || string(got.previous) != `{"epoch":"e1"}` || got.cursor != "v_cur" || got.scanned || got.corpusID != "corpus_1" || got.target != "gen_2" || string(got.fingerprint) != `{"epoch":"e2"}` || string(got.expected) != `{"default":"p1","routes":{}}` || !got.compatible {
			t.Fatalf("unexpected preamble result: %+v", got)
		}
	})

	t.Run("lock_contended_skips_reading_remaining_rows", func(t *testing.T) {
		res := &fakePreambleBatchResults{
			rows: []fakePreambleRow{
				{scan: func(dest ...any) error {
					*(dest[0].(*bool)) = false
					return nil
				}},
			},
		}
		tx := &fakePreambleTx{results: res}
		got, err := loadRebuildValidationPreamble(context.Background(), tx, "org_1", "op_1")
		if err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		if got.shared || !res.closed || res.idx != 1 {
			t.Fatalf("got=%+v closed=%v idx=%d, want shared=false closed=true idx=1", got, res.closed, res.idx)
		}
	})

	t.Run("missing_running_row_returns_ErrNotRunning", func(t *testing.T) {
		res := &fakePreambleBatchResults{
			rows: []fakePreambleRow{
				{scan: func(dest ...any) error { *(dest[0].(*bool)) = true; return nil }},
				{scan: func(dest ...any) error { return pgx.ErrNoRows }},
			},
		}
		tx := &fakePreambleTx{results: res}
		_, err := loadRebuildValidationPreamble(context.Background(), tx, "org_1", "op_1")
		if !errors.Is(err, operations.ErrNotRunning) {
			t.Fatalf("err = %v, want operations.ErrNotRunning", err)
		}
		if !res.closed {
			t.Fatal("batch results were not closed on ErrNotRunning")
		}
	})

	t.Run("missing_state_row_propagates_pgx_ErrNoRows", func(t *testing.T) {
		res := &fakePreambleBatchResults{
			rows: []fakePreambleRow{
				{scan: func(dest ...any) error { *(dest[0].(*bool)) = true; return nil }},
				{scan: func(dest ...any) error { return nil }},
				{scan: func(dest ...any) error { return pgx.ErrNoRows }},
			},
		}
		tx := &fakePreambleTx{results: res}
		_, err := loadRebuildValidationPreamble(context.Background(), tx, "org_1", "op_1")
		if !errors.Is(err, pgx.ErrNoRows) || errors.Is(err, operations.ErrNotRunning) {
			t.Fatalf("err = %v, want pgx.ErrNoRows (not ErrNotRunning)", err)
		}
		if !res.closed {
			t.Fatal("batch results were not closed on state ErrNoRows")
		}
	})

	t.Run("close_error_propagates", func(t *testing.T) {
		sentinel := errors.New("batch close boom")
		res := &fakePreambleBatchResults{
			rows: []fakePreambleRow{
				{scan: func(dest ...any) error { *(dest[0].(*bool)) = true; return nil }},
				{scan: func(dest ...any) error { return nil }},
				{scan: func(dest ...any) error { return nil }},
			},
			closeErr: sentinel,
		}
		tx := &fakePreambleTx{results: res}
		_, err := loadRebuildValidationPreamble(context.Background(), tx, "org_1", "op_1")
		if !errors.Is(err, sentinel) {
			t.Fatalf("err = %v, want %v", err, sentinel)
		}
	})
}

type rebuildValidationFixture struct {
	pool     *pgxpool.Pool
	traced   *pgxpool.Pool
	tracer   *rebuildValidationRTTTracer
	store    RebuildStore
	org      string
	corpusID string
	op       operations.Operation
	seedVer  string
}

func newRebuildValidationFixture(tb testing.TB, ctx context.Context, cloneCount int) *rebuildValidationFixture {
	tb.Helper()
	poolCfg := AdapterPoolConfig(tb, ctx)
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(pool.Close)

	tracer := &rebuildValidationRTTTracer{}
	tracedCfg := poolCfg.Copy()
	tracedCfg.ConnConfig.Tracer = tracer
	traced, err := pgxpool.NewWithConfig(ctx, tracedCfg)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(traced.Close)

	org := fmt.Sprintf("rebuild-val-%d", time.Now().UnixNano())
	// When running benchmarks against the shared database, remove fixture rows
	// on cleanup so repeated runs measure identical table sizes.
	if _, isBench := tb.(*testing.B); isBench {
		tb.Cleanup(func() {
			cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			for _, sql := range []string{
				`DELETE FROM projection_rebuild_dirty_records WHERE organization=$1`,
				`DELETE FROM projection_rebuild_validation WHERE organization=$1`,
				`DELETE FROM projection_coverage WHERE organization=$1`,
				`DELETE FROM segments WHERE organization=$1`,
				`DELETE FROM segmentations WHERE organization=$1`,
				`DELETE FROM version_parts WHERE organization=$1`,
				`DELETE FROM accepted_revisions WHERE organization=$1`,
				`DELETE FROM record_versions WHERE organization=$1`,
				`DELETE FROM records WHERE organization=$1`,
				`DELETE FROM corpus_projection_routes WHERE organization=$1`,
				`DELETE FROM operations WHERE organization=$1`,
				`DELETE FROM projection_generations WHERE organization=$1`,
				`DELETE FROM corpora WHERE organization=$1`,
			} {
				_, _ = pool.Exec(cleanCtx, sql, org)
			}
			_, _ = pool.Exec(cleanCtx, `VACUUM ANALYZE records, record_versions, accepted_revisions, segmentations, segments, projection_coverage`)
		})
	}

	c, _, err := (Store{Pool: pool}).Create(ctx, org, corpus.CreateInput{Key: "val", Name: "Validation"})
	if err != nil {
		tb.Fatal(err)
	}
	var seedSeg content.Segmentation
	if cloneCount >= 0 {
		seedSeg = seedCoveredRebuildRecord(tb, ctx, pool, org, c.ID, "seed")
	}
	op, err := (OperationStore{Pool: pool}).AcceptRebuild(ctx, org, c.ID, "rebuild-val", []byte(`{"idempotency_key":"rebuild-val"}`))
	if err != nil {
		tb.Fatal(err)
	}
	rs := RebuildStore{Pool: pool}
	if _, err := rs.BeginRebuild(ctx, org, op.ID); err != nil {
		tb.Fatal(err)
	}
	if seedSeg.VersionID != "" {
		if _, err := rs.CoverRebuild(ctx, org, op.ID, seedSeg, nil); err != nil {
			tb.Fatal(err)
		}
		if cloneCount > 0 {
			cloneRebuildValidationRecords(tb, ctx, pool, org, seedSeg.VersionID, cloneCount)
			if _, err := pool.Exec(ctx, `ANALYZE records, record_versions, accepted_revisions, segmentations, segments, projection_coverage`); err != nil {
				tb.Fatal(err)
			}
		}
	}
	if initialized, err := rs.initializeRebuildValidation(ctx, org, op.ID); err != nil || !initialized {
		tb.Fatalf("initializeRebuildValidation = %v err=%v", initialized, err)
	}
	return &rebuildValidationFixture{
		pool:     pool,
		traced:   traced,
		tracer:   tracer,
		store:    RebuildStore{Pool: traced},
		org:      org,
		corpusID: c.ID,
		op:       op,
		seedVer:  seedSeg.VersionID,
	}
}

func seedCoveredRebuildRecord(tb testing.TB, ctx context.Context, pool *pgxpool.Pool, org, corpusID, key string) content.Segmentation {
	tb.Helper()
	scope := corpus.Scope{Organization: org, Actions: []string{"content:write", "content:read"}, Corpora: []string{"*"}}
	body := "Rebuild " + key
	receipt, err := (SubmissionStore{Pool: pool}).Accept(ctx, scope, content.Command{
		Key:      key,
		Source:   content.Source{CorpusID: corpusID, Namespace: "ns", RecordKey: key},
		Revision: "r1",
		Content:  content.Text{Kind: "text", Text: body},
	})
	if err != nil {
		tb.Fatal(err)
	}
	mat := MaterializationStore{Pool: pool}
	work, _, err := mat.Work(ctx, org, receipt.ID)
	if err != nil {
		tb.Fatal(err)
	}
	textBlob := content.Blob{Key: "fixture/" + key, SHA256: "rebuild-text-" + key, Size: int64(len(body))}
	manifestBlob := content.Blob{Key: "fixture/m-" + key, SHA256: "rebuild-manifest-" + key, Size: 2}
	pub := content.Publication{Normalized: textBlob, Manifest: manifestBlob, Parts: []content.PartBlob{{Key: "body", Role: "body", Blob: textBlob}}}
	if err := mat.Publish(ctx, work, pub); err != nil {
		tb.Fatal(err)
	}
	proj := ProjectionStore{Pool: pool}
	seg := content.Segmentation{
		ID:         content.StableID("segmentation", org, work.VersionID, "fixture"),
		VersionID:  work.VersionID,
		Recipe:     "fixture",
		Provenance: json.RawMessage(`{}`),
		Segments: []content.Segment{{
			ID:      content.StableID("segment", work.VersionID),
			PartKey: "body",
			Start:   0,
			End:     len([]rune(body)),
			Text:    body,
		}},
	}
	if err := proj.SaveSegmentation(ctx, org, seg); err != nil {
		tb.Fatal(err)
	}
	g, err := proj.Generation(ctx, org, corpusID)
	if err != nil {
		tb.Fatal(err)
	}
	if err := proj.Promote(ctx, org, seg, g); err != nil {
		tb.Fatal(err)
	}
	return seg
}

func cloneRebuildValidationRecords(tb testing.TB, ctx context.Context, pool *pgxpool.Pool, org, version string, count int) {
	tb.Helper()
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
		if _, err := pool.Exec(ctx, sql, org, version, count); err != nil {
			tb.Fatalf("clone covered rebuild records: %v", err)
		}
	}
}

func legacyRebuildValidationPreamble(t *testing.T, ctx context.Context, tx pgx.Tx, org, id string) (fingerprint, expected []byte, compatible bool) {
	t.Helper()
	var target string
	if err := tx.QueryRow(ctx, `SELECT o.target_generation_id FROM projection_rebuild_validation s JOIN operations o ON (o.organization,o.id)=(s.organization,s.operation_id) WHERE s.organization=$1 AND s.operation_id=$2 AND o.state='running'`, org, id).Scan(&target); err != nil {
		t.Fatal(err)
	}
	var err error
	fingerprint, err = rebuildFingerprint(ctx, tx, org, id)
	if err != nil {
		t.Fatal(err)
	}
	var activePlan string
	if err = tx.QueryRow(ctx, `SELECT COALESCE((SELECT plan_id FROM active_pipeline_plan),'')`).Scan(&activePlan); err != nil {
		t.Fatal(err)
	}
	routing, err := planIngestionRouting(ctx, tx, activePlan)
	if err != nil {
		t.Fatal(err)
	}
	expected, err = json.Marshal(routing)
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `SELECT t.ingestion_routing IS NOT NULL AND ($2::jsonb->>'default'='' OR (COALESCE(t.ingestion_routing->>'default','')=COALESCE($2::jsonb->>'default','') AND COALESCE(t.ingestion_routing->'routes','{}'::jsonb)=COALESCE($2::jsonb->'routes','{}'::jsonb))) FROM `+effectiveGenerationsSQL+` t WHERE t.id=$1`, target, expected).Scan(&compatible); err != nil {
		t.Fatal(err)
	}
	return fingerprint, expected, compatible
}

// TestRebuildValidationPreambleParityAndRTTReduction verifies exact result
// parity against the legacy separate queries across routing configurations and
// proves the coalesced preamble executes in 1 RTT per page.
func TestRebuildValidationPreambleParityAndRTTReduction(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	f := newRebuildValidationFixture(t, ctx, -1)

	assertPreambleParity := func(label string, wantCompatible bool) {
		t.Helper()
		tx, err := f.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		got, err := loadRebuildValidationPreamble(ctx, tx, f.org, f.op.ID)
		if err != nil {
			t.Fatalf("%s: loadRebuildValidationPreamble err = %v", label, err)
		}
		wantFP, wantExp, wantComp := legacyRebuildValidationPreamble(t, ctx, tx, f.org, f.op.ID)
		if !got.shared {
			t.Fatalf("%s: shared = false, want true", label)
		}
		if !bytes.Equal(got.fingerprint, wantFP) {
			t.Fatalf("%s: fingerprint mismatch:\ngot:  %s\nwant: %s", label, got.fingerprint, wantFP)
		}
		if got.compatible != wantComp || got.compatible != wantCompatible {
			t.Fatalf("%s: compatible = %v, legacy = %v, want %v", label, got.compatible, wantComp, wantCompatible)
		}
		var gotRouting, wantRouting content.IngestionRouting
		if err := json.Unmarshal(got.expected, &gotRouting); err != nil {
			t.Fatalf("%s: unmarshal got.expected %q: %v", label, got.expected, err)
		}
		if err := json.Unmarshal(wantExp, &wantRouting); err != nil {
			t.Fatalf("%s: unmarshal wantExp %q: %v", label, wantExp, err)
		}
		if gotRouting.Default != wantRouting.Default || len(gotRouting.Routes) != len(wantRouting.Routes) {
			t.Fatalf("%s: expected routing = %+v, legacy = %+v", label, gotRouting, wantRouting)
		}
		for k, v := range wantRouting.Routes {
			if gotRouting.Routes[k] != v {
				t.Fatalf("%s: route[%q] = %q, want %q", label, k, gotRouting.Routes[k], v)
			}
		}
	}

	// Case 1: Empty active_pipeline_plan, target has default ingestion_routing.
	assertPreambleParity("no_active_plan", true)

	// Case 2: Active plan with default + media-type route matching target.
	const planID = "plan_rebuild_val_parity"
	if _, err := f.pool.Exec(ctx, `INSERT INTO plugin_registrations(id,plugin_id,version,endpoint,manifest_digest,contributions,roles,state) VALUES
 ('reg_default','ingest.default','1','http://127.0.0.1:1','d1','{}','{}','active'),
 ('reg_pdf','ingest.pdf','1','http://127.0.0.1:2','d2','{}','{}','active')
 ON CONFLICT DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO pipeline_plans(id) VALUES($1) ON CONFLICT DO NOTHING`, planID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO pipeline_plan_roles(plan_id,role,registration_id) VALUES($1,'ingestion-default','reg_default'),($1,'ingestion-route:application/pdf','reg_pdf') ON CONFLICT DO NOTHING`, planID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO active_pipeline_plan(singleton,plan_id) VALUES(true,$1) ON CONFLICT(singleton) DO UPDATE SET plan_id=EXCLUDED.plan_id`, planID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE projection_generations SET ingestion_routing=$2::jsonb WHERE id=$1`, f.op.TargetGenerationID, `{"default":"ingest.default","routes":{"application/pdf":"ingest.pdf"}}`); err != nil {
		t.Fatal(err)
	}
	assertPreambleParity("matching_active_plan_with_routes", true)

	// Case 3: Active plan mismatches target generation routes.
	if _, err := f.pool.Exec(ctx, `UPDATE projection_generations SET ingestion_routing=$2::jsonb WHERE id=$1`, f.op.TargetGenerationID, `{"default":"ingest.default","routes":{"application/pdf":"ingest.other"}}`); err != nil {
		t.Fatal(err)
	}
	assertPreambleParity("mismatched_route", false)

	// Case 4: Target generation has NULL ingestion_routing.
	if _, err := f.pool.Exec(ctx, `UPDATE projection_generations SET ingestion_routing=NULL WHERE id=$1`, f.op.TargetGenerationID); err != nil {
		t.Fatal(err)
	}
	assertPreambleParity("null_target_routing", false)

	// Restore compatible routing and verify RTT counts across empty page,
	// already-scanned page, and fingerprint-drift page.
	if _, err := f.pool.Exec(ctx, `UPDATE projection_generations SET ingestion_routing=$2::jsonb WHERE id=$1`, f.op.TargetGenerationID, `{"default":"ingest.default","routes":{"application/pdf":"ingest.pdf"}}`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE projection_rebuild_validation SET scan_cursor='',scanned=false,owner_gap=false WHERE organization=$1 AND operation_id=$2`, f.org, f.op.ID); err != nil {
		t.Fatal(err)
	}

	// Page 1: fingerprint drifted (plan/routing changed above) -> 1 preamble RTT,
	// 6 total RTTs (BEGIN + preamble batch + page scan + unchecked dirty + update + COMMIT),
	// and owner_gap stays false.
	f.tracer.reset()
	more, err := f.store.advanceRebuildValidationPage(ctx, f.org, f.op.ID, false)
	if err != nil || more {
		t.Fatalf("empty page drift: more=%v err=%v, want false, nil", more, err)
	}
	total, preamble, stmts := f.tracer.snapshot()
	if preamble != 1 || total != 6 || stmts != 8 {
		t.Fatalf("empty page drift RTTs: preamble=%d total=%d stmts=%d, want 1, 6, 8", preamble, total, stmts)
	}

	// Page 2: already scanned, steady fingerprint -> 1 preamble RTT, 5 total RTTs.
	f.tracer.reset()
	more, err = f.store.advanceRebuildValidationPage(ctx, f.org, f.op.ID, false)
	if err != nil || more {
		t.Fatalf("already scanned page: more=%v err=%v, want false, nil", more, err)
	}
	total, preamble, stmts = f.tracer.snapshot()
	if preamble != 1 || total != 5 || stmts != 7 {
		t.Fatalf("already scanned RTTs: preamble=%d total=%d stmts=%d, want 1, 5, 7", preamble, total, stmts)
	}

	// Page 3: explicit fingerprint drift with prior owner_gap=true -> clears
	// owner_gap in final UPDATE with 1 preamble RTT and 6 total RTTs.
	if _, err := f.pool.Exec(ctx, `UPDATE projection_rebuild_validation SET fingerprint='{"epoch":"old"}'::jsonb,scan_cursor='v_prev',scanned=true,owner_gap=true WHERE organization=$1 AND operation_id=$2`, f.org, f.op.ID); err != nil {
		t.Fatal(err)
	}
	f.tracer.reset()
	more, err = f.store.advanceRebuildValidationPage(ctx, f.org, f.op.ID, false)
	if err != nil || more {
		t.Fatalf("fingerprint drift reset: more=%v err=%v, want false, nil", more, err)
	}
	total, preamble, stmts = f.tracer.snapshot()
	if preamble != 1 || total != 6 || stmts != 8 {
		t.Fatalf("fingerprint drift RTTs: preamble=%d total=%d stmts=%d, want 1, 6, 8", preamble, total, stmts)
	}
	var scanned, ownerGap bool
	var cursor string
	if err := f.pool.QueryRow(ctx, `SELECT scan_cursor,scanned,owner_gap FROM projection_rebuild_validation WHERE organization=$1 AND operation_id=$2`, f.org, f.op.ID).Scan(&cursor, &scanned, &ownerGap); err != nil {
		t.Fatal(err)
	}
	if cursor != "" || !scanned || ownerGap {
		t.Fatalf("after fingerprint drift: cursor=%q scanned=%v owner_gap=%v, want '', true, false", cursor, scanned, ownerGap)
	}
}

// TestRebuildValidationPreambleSemanticsEdgeCases verifies lock contention
// non-blocking behavior, READ COMMITTED snapshot visibility after lock release,
// incompatible-routing persistence, and ErrNotRunning on terminal operations.
func TestRebuildValidationPreambleSemanticsEdgeCases(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	f := newRebuildValidationFixture(t, ctx, 0)

	// 1. Contended exclusive routing lock AND held FOR UPDATE row lock on
	// projection_rebuild_validation: the coalesced batch must return (false, nil)
	// immediately without blocking on FOR UPDATE OF s.
	holder, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, projectionRoutingLock); err != nil {
		_ = holder.Rollback(ctx)
		t.Fatal(err)
	}
	var lockedCursor string
	if err := holder.QueryRow(ctx, `SELECT scan_cursor FROM projection_rebuild_validation WHERE organization=$1 AND operation_id=$2 FOR UPDATE`, f.org, f.op.ID).Scan(&lockedCursor); err != nil {
		_ = holder.Rollback(ctx)
		t.Fatal(err)
	}

	contendedCtx, contendedCancel := context.WithTimeout(ctx, 2*time.Second)
	defer contendedCancel()
	f.tracer.reset()
	more, err := f.store.advanceRebuildValidationPage(contendedCtx, f.org, f.op.ID, false)
	if err != nil || more {
		_ = holder.Rollback(ctx)
		t.Fatalf("contended page = (%v, %v), want (false, nil)", more, err)
	}
	_, preambleRTTs, _ := f.tracer.snapshot()
	if preambleRTTs != 1 {
		_ = holder.Rollback(ctx)
		t.Fatalf("contended preambleRTTs = %d, want 1", preambleRTTs)
	}

	// 2. Snapshot visibility after exclusive holder commits a cursor update:
	// statement 2 of the batch must observe the newly committed scan_cursor.
	if _, err := holder.Exec(ctx, `UPDATE projection_rebuild_validation SET scan_cursor='v_after_lock',scanned=true WHERE organization=$1 AND operation_id=$2`, f.org, f.op.ID); err != nil {
		_ = holder.Rollback(ctx)
		t.Fatal(err)
	}
	if err := holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p, err := loadRebuildValidationPreamble(ctx, tx, f.org, f.op.ID)
	_ = tx.Rollback(ctx)
	if err != nil || !p.shared || p.cursor != "v_after_lock" || !p.scanned {
		t.Fatalf("post-commit preamble = %+v err=%v, want shared=true cursor=v_after_lock scanned=true", p, err)
	}

	// 3. Incompatible routing sets owner_gap=true and updates fingerprint
	// without overwriting scan_cursor or scanned, even when fingerprint changed.
	if _, err := f.pool.Exec(ctx, `UPDATE projection_rebuild_validation SET fingerprint='{"epoch":"stale"}'::jsonb,scan_cursor='keep_cursor',scanned=true,owner_gap=false WHERE organization=$1 AND operation_id=$2`, f.org, f.op.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE projection_generations SET ingestion_routing=NULL WHERE id=$1`, f.op.TargetGenerationID); err != nil {
		t.Fatal(err)
	}
	more, err = f.store.advanceRebuildValidationPage(ctx, f.org, f.op.ID, false)
	if err != nil || more {
		t.Fatalf("incompatible page = (%v, %v), want (false, nil)", more, err)
	}
	var cursor string
	var scanned, ownerGap bool
	var storedFP []byte
	if err := f.pool.QueryRow(ctx, `SELECT scan_cursor,scanned,owner_gap,fingerprint FROM projection_rebuild_validation WHERE organization=$1 AND operation_id=$2`, f.org, f.op.ID).Scan(&cursor, &scanned, &ownerGap, &storedFP); err != nil {
		t.Fatal(err)
	}
	if cursor != "keep_cursor" || !scanned || !ownerGap || string(storedFP) == `{"epoch":"stale"}` {
		t.Fatalf("incompatible state = cursor=%q scanned=%v owner_gap=%v fp=%s", cursor, scanned, ownerGap, storedFP)
	}

	// 4. Non-running operation returns operations.ErrNotRunning.
	if _, err := f.pool.Exec(ctx, `UPDATE operations SET state='canceled' WHERE organization=$1 AND id=$2`, f.org, f.op.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.advanceRebuildValidationPage(ctx, f.org, f.op.ID, false); !errors.Is(err, operations.ErrNotRunning) {
		t.Fatalf("canceled operation err = %v, want operations.ErrNotRunning", err)
	}
}

func BenchmarkRebuildValidationPage(b *testing.B) {
	ctx := b.Context()

	b.Run("empty_page", func(b *testing.B) {
		f := newRebuildValidationFixture(b, ctx, -1)
		f.tracer.reset()
		b.ResetTimer()
		for range b.N {
			b.StopTimer()
			if _, err := f.pool.Exec(ctx, `UPDATE projection_rebuild_validation SET scan_cursor='',scanned=false WHERE organization=$1 AND operation_id=$2`, f.org, f.op.ID); err != nil {
				b.Fatal(err)
			}
			b.StartTimer()
			if _, err := f.store.advanceRebuildValidationPage(ctx, f.org, f.op.ID, false); err != nil {
				b.Fatal(err)
			}
		}
		b.StopTimer()
		total, preamble, stmts := f.tracer.snapshot()
		b.ReportMetric(float64(total)/float64(b.N), "rtts/op")
		b.ReportMetric(float64(preamble)/float64(b.N), "preamble_rtts/op")
		b.ReportMetric(float64(stmts)/float64(b.N), "stmts/op")
	})

	b.Run("already_scanned", func(b *testing.B) {
		f := newRebuildValidationFixture(b, ctx, -1)
		if _, err := f.store.advanceRebuildValidationPage(ctx, f.org, f.op.ID, false); err != nil {
			b.Fatal(err)
		}
		f.tracer.reset()
		b.ResetTimer()
		for range b.N {
			if _, err := f.store.advanceRebuildValidationPage(ctx, f.org, f.op.ID, false); err != nil {
				b.Fatal(err)
			}
		}
		b.StopTimer()
		total, preamble, stmts := f.tracer.snapshot()
		b.ReportMetric(float64(total)/float64(b.N), "rtts/op")
		b.ReportMetric(float64(preamble)/float64(b.N), "preamble_rtts/op")
		b.ReportMetric(float64(stmts)/float64(b.N), "stmts/op")
	})

	b.Run("fingerprint_drift", func(b *testing.B) {
		f := newRebuildValidationFixture(b, ctx, -1)
		staleFP, _ := json.Marshal(map[string]string{"epoch": "stale"})
		f.tracer.reset()
		b.ResetTimer()
		for range b.N {
			b.StopTimer()
			if _, err := f.pool.Exec(ctx, `UPDATE projection_rebuild_validation SET fingerprint=$3,scan_cursor='v1',scanned=true,owner_gap=true WHERE organization=$1 AND operation_id=$2`, f.org, f.op.ID, staleFP); err != nil {
				b.Fatal(err)
			}
			b.StartTimer()
			if _, err := f.store.advanceRebuildValidationPage(ctx, f.org, f.op.ID, false); err != nil {
				b.Fatal(err)
			}
		}
		b.StopTimer()
		total, preamble, stmts := f.tracer.snapshot()
		b.ReportMetric(float64(total)/float64(b.N), "rtts/op")
		b.ReportMetric(float64(preamble)/float64(b.N), "preamble_rtts/op")
		b.ReportMetric(float64(stmts)/float64(b.N), "stmts/op")
	})

	b.Run("clean_page_2048", func(b *testing.B) {
		f := newRebuildValidationFixture(b, ctx, rebuildValidationBatch-1)
		f.tracer.reset()
		b.ResetTimer()
		for range b.N {
			b.StopTimer()
			if _, err := f.pool.Exec(ctx, `UPDATE projection_rebuild_validation SET scan_cursor='',scanned=false WHERE organization=$1 AND operation_id=$2`, f.org, f.op.ID); err != nil {
				b.Fatal(err)
			}
			b.StartTimer()
			if _, err := f.store.advanceRebuildValidationPage(ctx, f.org, f.op.ID, false); err != nil {
				b.Fatal(err)
			}
		}
		b.StopTimer()
		total, preamble, stmts := f.tracer.snapshot()
		b.ReportMetric(float64(total)/float64(b.N), "rtts/op")
		b.ReportMetric(float64(preamble)/float64(b.N), "preamble_rtts/op")
		b.ReportMetric(float64(stmts)/float64(b.N), "stmts/op")
	})
}
