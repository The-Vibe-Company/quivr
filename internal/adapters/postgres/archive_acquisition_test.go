package postgres_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	blobs "github.com/The-Vibe-Company/quivr/internal/adapters/s3"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/uploads"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type acquisitionWork struct{ Statements, Exchanges, Begins, Commits, Rollbacks int }

type acquisitionTrace struct {
	mu             sync.Mutex
	work           acquisitionWork
	cancelAfterSQL context.CancelFunc
}

func (p *acquisitionTrace) record(sqls []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.work.Exchanges++
	p.work.Statements += len(sqls)
	for _, sql := range sqls {
		first, rest, _ := strings.Cut(sql, ";")
		switch strings.ToLower(strings.TrimSpace(first)) {
		case "begin":
			p.work.Begins++
			// A public group sets its lock budget in the BEGIN exchange.
			if strings.TrimSpace(rest) != "" {
				p.work.Statements++
			}
		case "commit":
			p.work.Commits++
		case "rollback":
			p.work.Rollbacks++
		}
	}
}
func (p *acquisitionTrace) reset() { p.mu.Lock(); defer p.mu.Unlock(); p.work = acquisitionWork{} }
func (p *acquisitionTrace) snapshot() acquisitionWork {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.work
}
func (p *acquisitionTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	p.record([]string{d.SQL})
	return ctx
}
func (*acquisitionTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
func (p *acquisitionTrace) TraceBatchStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceBatchStartData) context.Context {
	sqls := make([]string, 0, d.Batch.Len())
	for _, q := range d.Batch.QueuedQueries {
		sqls = append(sqls, q.SQL)
	}
	p.record(sqls)
	return ctx
}
func (*acquisitionTrace) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}
func (p *acquisitionTrace) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {
	if p.cancelAfterSQL != nil {
		p.cancelAfterSQL()
	}
}

type archiveBlobRoutes struct{}

func (archiveBlobRoutes) Routed(context.Context, string) bool { return true }

// Owns deterministic acquisition work budgets at the real upload/accept stores.
// The remote object store deliberately omits checksums: actual S3 verification
// must HEAD then hash the uploaded bytes through the legacy GET fallback. SQL
// executes on PostgreSQL, with no time threshold or delay.
// A regression to per-write database exchanges or repeated acceptance
// transactions fails this test even on a fast machine.
func TestArchiveAcquisitionWorkBudget(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pool := adapterPool(t, ctx)
	org := fmt.Sprintf("adapter-archive-acquisition-%d", time.Now().UnixNano())
	c, _, err := (postgres.Store{Pool: pool}).Create(ctx, org, corpus.CreateInput{Key: "archive", Name: "Archive acquisition", Resolved: corpus.Retrieval{}})
	if err != nil {
		t.Fatal(err)
	}
	probe := &acquisitionTrace{}
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = probe
	// Count application Query/SendBatch exchanges, including BEGIN/COMMIT.
	// Connection setup and first-use prepared-statement descriptions are outside
	// this budget; no wall-clock measurement is asserted.
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer traced.Close()
	if err := traced.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	objects := map[string][]byte{}
	gets, heads, puts := 0, 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case "PUT":
			puts++
			data, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(500)
				return
			}
			objects[r.URL.Path] = data
		case "GET", "HEAD":
			if r.Method == "GET" {
				gets++
			} else {
				heads++
			}
			data, ok := objects[r.URL.Path]
			if !ok {
				w.WriteHeader(404)
				return
			}
			w.Header().Set("Content-Length", fmt.Sprint(len(data)))
			if r.Method == "GET" {
				_, _ = w.Write(data)
			}
		default:
			w.WriteHeader(405)
		}
	}))
	defer srv.Close()
	storage := blobs.New(blobs.Config{Endpoint: srv.URL, Bucket: "archive-acquisition", AccessKey: "fixture-access", SecretKey: "fixture-secret"})
	uploadStore := postgres.UploadStore{Pool: traced}
	uploader := uploads.Service{Store: uploadStore, Transfer: storage}
	ingest := content.Service{Submissions: postgres.SubmissionStore{Pool: traced}, BlobSource: uploadStore, Routes: archiveBlobRoutes{}}
	receipts := postgres.ReceiptStore{Pool: traced}
	ctx = workqueue.WithClass(ctx, workqueue.Bulk)
	const pageItems = 31
	// Numeric source position, rather than archive arrival order, owns currentness.
	// Queue and document totals each add six ordered statements to the existing observation
	// batch; they add no exchange or acceptance transaction. Keep those budgets
	// literal so a new per-write round trip still fails this owner.
	for _, page := range []struct {
		name, position string
		accept         acquisitionWork
	}{
		// Non-rewriting claim locks (DO NOTHING + SELECT FOR UPDATE) and single-batch
		// first revision keep new-records at 5 exchanges; corrections skip the
		// speculative first-revision batch and drop from 7 to 6 exchanges.
		{"new-records", "12", acquisitionWork{28, 5, 1, 1, 0}},
		{"corrections", "13", acquisitionWork{34, 6, 1, 1, 0}},
		{"older-position", "3", acquisitionWork{33, 6, 1, 1, 0}},
	} {
		t.Run(page.name, func(t *testing.T) {
			totals := map[string]acquisitionWork{}
			for i := 0; i < pageItems; i++ {
				data := []byte(fmt.Sprintf("Archive member %d position %s. ", i, page.position) + strings.Repeat("Harbour report. ", 2048))
				key := fmt.Sprintf("member-%d-position-%s", i, page.position)
				measure := func(stage string, want acquisitionWork, action func() error) {
					t.Helper()
					probe.reset()
					if err := action(); err != nil {
						t.Fatal(stage, err)
					}
					got := probe.snapshot()
					sum := totals[stage]
					sum.Statements += got.Statements
					sum.Exchanges += got.Exchanges
					sum.Begins += got.Begins
					sum.Commits += got.Commits
					sum.Rollbacks += got.Rollbacks
					totals[stage] = sum
					if got != want {
						t.Errorf("%s item %d work=%+v want=%+v", stage, i, got, want)
					}
				}
				measure("receipt", acquisitionWork{1, 1, 0, 0, 0}, func() error {
					known, err := receipts.HasReceipt(ctx, org, key)
					if known {
						return fmt.Errorf("fresh command unexpectedly already accepted")
					}
					return err
				})
				var grant uploads.Session
				measure("grant", acquisitionWork{2, 2, 0, 0, 0}, func() error {
					var err error
					grant, err = uploader.Grant(ctx, org, uploads.Request{Key: key, SizeBytes: int64(len(data)), SHA256: content.Hash(data), MediaType: "application/xml"})
					return err
				})
				req, err := http.NewRequestWithContext(ctx, "PUT", grant.UploadURL, bytes.NewReader(data))
				if err != nil {
					t.Fatal(err)
				}
				for k, v := range grant.UploadHeaders {
					req.Header.Set(k, v)
				}
				response, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				response.Body.Close()
				if response.StatusCode != 200 {
					t.Fatalf("PUT: %d", response.StatusCode)
				}
				var verified uploads.Session
				measure("confirm", acquisitionWork{2, 2, 0, 0, 0}, func() error { var err error; verified, err = uploader.ConfirmGrant(ctx, org, grant.ID); return err })
				if verified.State != "verified" {
					t.Fatalf("verification: %+v", verified)
				}
				command := content.Command{Key: key, Source: content.Source{CorpusID: c.ID, Namespace: "archive-acquisition", RecordKey: fmt.Sprintf("member-%d", i)}, Revision: page.position, Position: page.position, Content: content.Text{Kind: "blob", BlobID: verified.BlobID, MediaType: "application/xml"}}
				measure("accept", page.accept, func() error {
					r, err := ingest.TrustedAccept(ctx, org, c.ID, command)
					if err == nil && !r.NewRevision {
						return fmt.Errorf("expected new revision")
					}
					return err
				})
				measure("replay-probe", acquisitionWork{1, 1, 0, 0, 0}, func() error {
					known, err := receipts.HasReceipt(ctx, org, key)
					if err == nil && !known {
						return fmt.Errorf("accepted receipt missing")
					}
					return err
				})
			}
			for stage, sum := range totals {
				t.Logf("page %s %s (%d members): %+v", page.name, stage, pageItems, sum)
			}
		})
	}
	mu.Lock()
	defer mu.Unlock()
	if gets != 93 || puts != 93 || heads != 93 {
		t.Fatalf("storage work PUT=%d verification GET=%d HEAD=%d; want 93/93/93 (checksum-less fallback)", puts, gets, heads)
	}
	var n, events int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM ingestion_receipts WHERE organization=$1", org).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM change_events WHERE organization=$1", org).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if n != 93 || events != 186 {
		t.Fatalf("receipts/events %d/%d, want 93/186", n, events)
	}
	var position string
	if err := pool.QueryRow(ctx, "SELECT desired_position FROM records WHERE organization=$1 AND record_key='member-0'", org).Scan(&position); err != nil {
		t.Fatal(err)
	}
	if position != "13" {
		t.Fatalf("older archive member replaced current position: %s", position)
	}
}

// A fresh group must commit once, with a reservation, receipt, dispatch intent
// and paired journal facts for each Record. Neither per-command transactions
// nor a speculative prefix left behind on replay satisfy this budget.
func TestTrustedAcceptBatchDurability(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	pool := adapterPool(t, ctx)
	// Only the disposable clone may change schema. Sequence increments
	// survive rollback, exposing work discarded by a speculative batch.
	isolated := postgres.IsolatedAdapterDatabases()
	if isolated {
		if _, err := pool.Exec(ctx, `CREATE SEQUENCE batch_writes;
 ALTER TABLE records ADD COLUMN write_attempt bigint DEFAULT nextval('batch_writes');
 ALTER TABLE accepted_revisions ADD COLUMN write_attempt bigint DEFAULT nextval('batch_writes');
 ALTER TABLE ingestion_receipts ADD COLUMN write_attempt bigint DEFAULT nextval('batch_writes')`); err != nil {
			t.Fatal(err)
		}
	}
	journal := postgres.JournalStore{Pool: pool}
	snapshots := postgres.QueueSnapshots{Pool: pool}
	for {
		more, err := snapshots.Maintain(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !more {
			break
		}
	}
	probe := &acquisitionTrace{}
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = probe
	cfg.MaxConns = 1
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer traced.Close()

	for _, mode := range []string{"legacy", "parallel"} {
		t.Run(mode, func(t *testing.T) {
			parallel := mode == "parallel"
			if parallel {
				if err := journal.SetParallel(ctx, true); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := journal.SetParallel(ctx, false); err != nil {
						t.Error(err)
					}
				})
			}
			org := fmt.Sprintf("adapter-accept-batch-%s-%d", mode, time.Now().UnixNano())
			c, _, err := (postgres.Store{Pool: pool}).Create(ctx, org, corpus.CreateInput{Key: "batch", Name: "Acceptance batch"})
			if err != nil {
				t.Fatal(err)
			}
			ingest := content.Service{Submissions: postgres.SubmissionStore{Pool: traced, RetainImportAuditDetail: parallel}}
			bulk := workqueue.WithClass(ctx, workqueue.Bulk)

			const fresh = 20
			commands := make([]content.Command, fresh)
			for i := range commands {
				commands[i] = content.Command{
					Key:      fmt.Sprintf("request-%d", i),
					Source:   content.Source{CorpusID: c.ID, Namespace: "archive", RecordKey: fmt.Sprintf("record-%d", i)},
					Revision: "first", Position: "10", Content: content.Text{Kind: "text", Text: fmt.Sprintf("Archive <été> & entry %d", i)},
				}
			}
			bad := commands[0]
			bad.Source.RecordKey, bad.Key, bad.Position = "invalid", "bad", "-1"
			probe.reset()
			accepted := ingest.TrustedAcceptBatch(bulk, org, c.ID, append(commands, bad), 4)
			work := probe.snapshot()
			if work.Begins != 1 || work.Commits != 1 || work.Rollbacks != 0 || work.Exchanges > 4 {
				t.Fatalf("%d first revisions took %+v, want one transaction and at most four exchanges", fresh, work)
			}
			if len(accepted) != fresh+1 || !errors.Is(accepted[fresh].Err, content.ErrInvalid) {
				t.Fatalf("invalid command must be refused independently: %+v", accepted)
			}
			assertDurable := func(cmd content.Command, r content.Receipt) {
				t.Helper()
				// The receipt and worker input must follow the same command,
				// even though reservations and receipts sort by different keys.
				canonical, err := json.Marshal(cmd)
				if err != nil {
					t.Fatal(err)
				}
				var durable bool
				err = pool.QueryRow(ctx, `SELECT EXISTS(
 SELECT FROM ingestion_receipts rc JOIN accepted_revisions a
 ON (a.organization,a.record_id,a.slot)=(rc.organization,rc.record_id,rc.slot)
 JOIN bulk_ingestion_outbox o ON (o.organization,o.receipt_id)=(rc.organization,rc.id)
 JOIN change_events p ON (p.organization,p.resource_id,p.event_type)=(rc.organization,rc.id,'receipt.pending')
 JOIN change_events e ON (e.organization,e.resource_id,e.event_type)=(rc.organization,rc.record_id,'record.accepted')
 WHERE rc.organization=$1 AND rc.id=$2 AND rc.record_id=$3 AND rc.request_key=$4
 AND a.source_position=$7 AND p.sequence<e.sequence
 AND rc.request_digest=sha256($6::bytea)
 AND CASE WHEN $5 THEN rc.canonical_request=$6 AND rc.command=convert_from($6,'UTF8')::jsonb AND a.command=rc.command
 ELSE rc.canonical_request=''::bytea AND rc.command='{}'::jsonb
 AND a.command=jsonb_build_object('source',convert_from($6,'UTF8')::jsonb->'source','content',convert_from($6,'UTF8')::jsonb->'content') END
 AND (p.writer_xid IS NOT NULL)=$5 AND p.writer_xid IS NOT DISTINCT FROM e.writer_xid)`,
					org, r.ID, r.RecordID, cmd.Key, parallel, canonical, cmd.Position).Scan(&durable)
				if err != nil || !durable {
					t.Fatalf("receipt %s missing durable facts: %t %v", r.ID, durable, err)
				}
			}
			for i, result := range accepted[:fresh] {
				r := result.Receipt
				if result.Err != nil || !r.NewRevision || r.State != "pending" || r.Source != commands[i].Source {
					t.Fatalf("command %d acceptance: %+v", i, result)
				}
				assertDurable(commands[i], r)
			}
			assertCatalog := func(want int) {
				t.Helper()
				var got int
				err := pool.QueryRow(ctx, `SELECT coalesce(sum(catalog),0) FROM corpus_record_totals WHERE organization=$1 AND corpus_id=$2`, org, c.ID).Scan(&got)
				if err != nil || got != want {
					t.Fatalf("observed catalog count=%d want=%d: %v", got, want, err)
				}
			}
			if parallel {
				assertCatalog(0)
				if _, err := snapshots.ReconcileParallelQueue(ctx, 100); err != nil {
					t.Fatal(err)
				}
			}
			assertCatalog(fresh)

			replay := commands[0]
			conflict := commands[1]
			conflict.Content.Text = "Different bytes under the same request key"
			older := commands[2]
			older.Key, older.Revision, older.Position = "late-request", "old", "8"
			// A correction between two runs of new Records must keep its
			// place in the journal without forcing one commit per peer.
			newRecord := func(key string) content.Command {
				cmd := commands[3]
				cmd.Key, cmd.Source.RecordKey = key, key
				return cmd
			}
			window := []content.Command{
				newRecord("b"), newRecord("a"), newRecord("c"), replay, conflict, older,
				newRecord("e"), newRecord("d"), newRecord("f"),
			}
			if isolated {
				if _, err := pool.Exec(ctx, `ALTER SEQUENCE batch_writes RESTART`); err != nil {
					t.Fatal(err)
				}
			}
			probe.reset()
			mixed := ingest.TrustedAcceptBatch(bulk, org, c.ID, window, 4)
			work = probe.snapshot()
			if len(mixed) != len(window) || mixed[3].Err != nil || mixed[3].Receipt.ID != accepted[0].Receipt.ID ||
				mixed[3].Receipt.NewRevision || !errors.Is(mixed[4].Err, content.ErrConflict) {
				t.Fatalf("mixed replay and conflict: %+v", mixed)
			}
			for _, i := range []int{0, 1, 2, 5, 6, 7, 8} {
				if r := mixed[i]; r.Err != nil || !r.Receipt.NewRevision || r.Receipt.Source != window[i].Source || r.Receipt.ID == "" {
					t.Fatalf("mixed command %d: %+v", i, r)
				}
				assertDurable(window[i], mixed[i].Receipt)
			}
			var desired string
			var receipts, events int
			var pending []string
			err = pool.QueryRow(ctx, `SELECT desired_position,
 (SELECT count(*) FROM ingestion_receipts WHERE organization=$1),
 (SELECT count(*) FROM change_events WHERE organization=$1 AND event_type IN ('receipt.pending','record.accepted')),
 ARRAY(SELECT rc.request_key FROM ingestion_receipts rc JOIN change_events e
 ON (e.organization,e.resource_id,e.event_type)=(rc.organization,rc.id,'receipt.pending')
 WHERE rc.organization=$1 AND rc.request_key NOT LIKE 'request-%' ORDER BY e.sequence)
 FROM records WHERE organization=$1 AND id=$2`, org, accepted[2].Receipt.RecordID).Scan(&desired, &receipts, &events, &pending)
			want := []string{"b", "a", "c", "late-request", "e", "d", "f"}
			if err != nil || desired != "10" || receipts != fresh+len(want) || events != 2*(fresh+len(want)) || !slices.Equal(pending, want) {
				t.Fatalf("mixed batch left position=%s, receipts=%d events=%d pending=%v, want %v: %v", desired, receipts, events, pending, want, err)
			}
			if work.Commits > 3 || work.Exchanges > 17 {
				t.Fatalf("two fresh runs around existing identities took %+v, want at most 3 commits and 17 exchanges", work)
			}
			if isolated {
				var writes int
				if err := pool.QueryRow(ctx, `SELECT last_value FROM batch_writes`).Scan(&writes); err != nil {
					t.Fatal(err)
				}
				if writes != 6+2*len(want) {
					t.Errorf("mixed batch attempted %d inserts, want six Records, seven revisions and seven receipts", writes)
				}
			}
			if parallel {
				if _, err := snapshots.ReconcileParallelQueue(ctx, 100); err != nil {
					t.Fatal(err)
				}
			}
			assertCatalog(fresh + 6)

			if !parallel {
				cancelledCtx, cancel := context.WithCancel(bulk)
				defer cancel()
				probe.cancelAfterSQL = cancel
				probe.reset()
				for i := range commands {
					commands[i].Key += "-cancelled"
					commands[i].Source.RecordKey += "-cancelled"
				}
				cancelled := ingest.TrustedAcceptBatch(cancelledCtx, org, c.ID, commands, 4)
				probe.cancelAfterSQL = nil
				if work := probe.snapshot(); work.Commits != 0 || work.Rollbacks != 1 {
					t.Fatalf("cancellation after SQL execution must roll back before commit: %+v", work)
				}
				for i, result := range cancelled {
					if !errors.Is(result.Err, context.Canceled) || result.Receipt.ID != "" {
						t.Fatalf("cancelled entry %d returned %+v", i, result)
					}
				}
			}
		})
	}
}
