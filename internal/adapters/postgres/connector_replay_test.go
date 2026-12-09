package postgres_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/connectors"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/plugins/devhost/fakeplugin"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Real PostgreSQL owns reservation concurrency, multi-key rollback, instance
// isolation, expiry, and token-scoped release. Explicit times avoid waits.
func TestConnectorReplayReservationsAreAtomicAndExpire(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	recorder := &statementRecorder{}
	cfg := postgres.AdapterPoolConfig(t, ctx)
	cfg.ConnConfig.Tracer = recorder
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	scope := corpus.Scope{Organization: fmt.Sprintf("adapter-replay-%d", time.Now().UnixNano()), Actions: []string{"corpora:write", "connectors:write"}, Corpora: []string{"*"}}
	c, _, err := (corpus.Service{Store: postgres.Store{Pool: pool}}).Create(ctx, scope, corpus.CreateInput{Key: "c", Name: "Replay"})
	if err != nil {
		t.Fatal(err)
	}
	store := postgres.ConnectorStore{Pool: pool}
	registry, _ := connectors.NewRegistry(fakeplugin.FixtureConnector{})
	sealer, _ := connectors.NewSealer("adapter-test-credential-key-0123456789")
	svc := connectors.Service{Store: store, Registry: registry, Sealer: sealer}
	ids := []string{}
	for _, key := range []string{"a", "b"} {
		created, err := svc.Create(ctx, scope, connectors.CreateInput{Key: key, CorpusID: c.ID, Namespace: key, Kind: "fixture", Config: json.RawMessage(`{"script":[]}`)})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, created.ID)
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	until := now.Add(5 * time.Minute)
	reserve := func(id, token string, keys []string, at time.Time, want bool) {
		t.Helper()
		ok, err := store.ReserveReplay(ctx, scope.Organization, id, token, keys, at, at.Add(5*time.Minute))
		if err != nil || ok != want {
			t.Fatalf("reserve %s/%s at %s: %v %v want %v", id, token, at, ok, err, want)
		}
	}
	var wg sync.WaitGroup
	winners := make(chan string, 8)
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			token := fmt.Sprintf("token-%d", i)
			ok, err := store.ReserveReplay(ctx, scope.Organization, ids[0], token, []string{"signature-1", "idempotency-1"}, now, until)
			if err != nil {
				errs <- err
			} else if ok {
				winners <- token
			}
		}(i)
	}
	wg.Wait()
	close(winners)
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	winner := ""
	n := 0
	for token := range winners {
		winner = token
		n++
	}
	if n != 1 {
		t.Fatalf("concurrent winners=%d want 1", n)
	}
	reserve(ids[0], "blocked", []string{"fresh-signature", "idempotency-1"}, now, false)
	// Failed second-key reservation must not retain its fresh first key.
	reserve(ids[0], "fresh", []string{"fresh-signature"}, now, true)
	reserve(ids[1], "other", []string{"signature-1", "idempotency-1"}, now, true)
	if err := store.ReleaseReplay(ctx, scope.Organization, ids[0], "non-owner"); err != nil {
		t.Fatal(err)
	}
	reserve(ids[0], "still-blocked", []string{"signature-1"}, now, false)
	if err := store.ReleaseReplay(ctx, scope.Organization, ids[0], winner); err != nil {
		t.Fatal(err)
	}
	reserve(ids[0], "replacement", []string{"signature-1", "idempotency-1"}, now, true)
	reserve(ids[0], "expired-replacement", []string{"signature-1", "idempotency-1"}, until, true)
	// An old delivery cannot release the replacement after expiry.
	if err := store.ReleaseReplay(ctx, scope.Organization, ids[0], "replacement"); err != nil {
		t.Fatal(err)
	}
	reserve(ids[0], "kept", []string{"signature-1"}, until, false)

	// The reservation folds the expired sweep, the key-set conflict check and
	// the multi-row insert into one statement, after the instance FOR UPDATE
	// that serializes replicas and gives the statement a fresh snapshot.
	recorder.reset()
	if ok, err := store.ReserveReplay(ctx, scope.Organization, ids[0], "query-shape", []string{"shape-1", "shape-2"}, now, until); err != nil || !ok {
		t.Fatalf("query-shape reservation: %v %v", ok, err)
	}
	lockAt, mutationAt, mentions := -1, -1, 0
	for i, s := range recorder.snapshot() {
		sql := normalizedSQL(s)
		if strings.Contains(sql, "from connector_instances") && strings.Contains(sql, "for update") {
			lockAt = i
		}
		if strings.Contains(sql, "connector_signature_replays") {
			mentions++
			if strings.Contains(sql, "delete from connector_signature_replays") &&
				strings.Contains(sql, "insert into connector_signature_replays") {
				if mutationAt >= 0 {
					t.Fatalf("reservation issued more than one folded statement: %v", recorder.snapshot())
				}
				mutationAt = i
				if !strings.Contains(sql, "unnest") || !strings.Contains(sql, "exists") {
					t.Fatalf("folded reservation is not one unnest conflict statement: %s", sql)
				}
			}
		}
	}
	if lockAt < 0 || mutationAt < 0 || lockAt > mutationAt {
		t.Fatalf("reservation did not take FOR UPDATE before its folded statement: %v", recorder.snapshot())
	}
	if mentions != 1 {
		t.Fatalf("reservation mentioned connector_signature_replays in %d statements, want one: %v", mentions, recorder.snapshot())
	}
	// Any live key blocks the whole set: the fresh sibling must not persist.
	recorder.reset()
	if ok, err := store.ReserveReplay(ctx, scope.Organization, ids[0], "conflict-shape", []string{"shape-1", "shape-3"}, now, until); err != nil || ok {
		t.Fatalf("conflicting multi-key reservation: %v %v", ok, err)
	}
	mentions = 0
	for _, s := range recorder.snapshot() {
		if strings.Contains(normalizedSQL(s), "connector_signature_replays") {
			mentions++
		}
	}
	if mentions != 1 {
		t.Fatalf("conflicting reservation issued %d statements over the replay table, want one: %v", mentions, recorder.snapshot())
	}
	var retained int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM connector_signature_replays WHERE organization=$1 AND connector_id=$2 AND fingerprint=$3`, scope.Organization, ids[0], "shape-3").Scan(&retained); err != nil || retained != 0 {
		t.Fatalf("blocked reservation retained its fresh key: retained=%d err=%v", retained, err)
	}
	reserve(ids[0], "shape-3-free", []string{"shape-3"}, now, true)
}
