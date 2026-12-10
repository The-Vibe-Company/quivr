package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/plugins/devhost/fakeplugin"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/changes"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/monitoring"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestSavedQueryVectorsAreFrozenAndReplayDoesNotEncode(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := adapterPool(t, ctx)
	config := pool.Config()
	config.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	store := contentStores(pool)
	org := fmt.Sprintf("adapter-query-vectors-%d", time.Now().UnixNano())
	scope := corpus.Scope{Organization: org, Actions: []string{"corpora:write"}, Corpora: []string{"*"}}
	created, _, err := (corpus.Service{Store: postgres.Store{Pool: pool}}).Create(ctx, scope, corpus.CreateInput{Key: "corpus", Name: "Neutral news"})
	if err != nil {
		t.Fatal(err)
	}
	first := []monitoring.QueryVector{{SpaceID: "space-one", Vector: []float32{1, 0}}}
	second := []monitoring.QueryVector{{SpaceID: "space-two", Vector: []float32{0, 1}}}
	definition := monitoring.Definition{CorpusIDs: []string{created.ID}, Expression: map[string]any{"description": "Port strikes"}, RetrievalProfile: "default", TemporalPolicy: "from_activation"}
	prepare := func(vectors []monitoring.QueryVector) func(context.Context) ([]monitoring.QueryVector, error) {
		return func(ctx context.Context) ([]monitoring.QueryVector, error) {
			if _, err := store.Generation(ctx, org, created.ID); err != nil {
				return nil, err
			}
			return vectors, nil
		}
	}
	input := monitoring.SavedQueryInput{Key: "query", Name: "Ports", Definition: definition, PrepareVectors: prepare(first)}
	query, err := store.CreateSavedQuery(ctx, org, input)
	if err != nil || !reflect.DeepEqual(query.Current.QueryVectors, first) {
		t.Fatalf("initial vectors: %+v, %v", query, err)
	}
	input.PrepareVectors = func(context.Context) ([]monitoring.QueryVector, error) {
		return nil, errors.New("encoder unavailable during replay")
	}
	replayed, err := store.CreateSavedQuery(ctx, org, input)
	if err != nil || replayed.Current.VersionID != query.Current.VersionID || !reflect.DeepEqual(replayed.Current.QueryVectors, first) {
		t.Fatalf("replay should use stored vectors: %+v, %v", replayed, err)
	}
	edit := monitoring.SavedQueryVersionInput{Key: "edit", Definition: definition, PrepareVectors: prepare(second)}
	version, err := store.CreateSavedQueryVersion(ctx, org, query.ID, edit)
	if err != nil || !reflect.DeepEqual(version.QueryVectors, second) {
		t.Fatalf("new version vectors: %+v, %v", version, err)
	}
	edit.PrepareVectors = input.PrepareVectors
	if _, err := store.CreateSavedQueryVersion(ctx, org, query.ID, edit); err != nil {
		t.Fatalf("edit replay called encoder: %v", err)
	}
	old, err := store.SavedQueryVersion(ctx, org, query.ID, query.Current.VersionID)
	if err != nil || !reflect.DeepEqual(old.QueryVectors, first) {
		t.Fatalf("historical vectors changed: %+v, %v", old, err)
	}
}

func adapterPool(t testing.TB, ctx context.Context) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.NewWithConfig(ctx, postgres.AdapterPoolConfig(t, ctx))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// TestSubscriptionActivationBoundaryAndDisable proves the monitoring commit
// boundaries against the real journal: activation position ordering, one
// public event per pinned Corpus, idempotent replay and disable, and that
// replaying creation never reenables a disabled Subscription.
func TestSubscriptionActivationBoundaryAndDisable(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := adapterPool(t, ctx)
	scope := corpus.Scope{Organization: fmt.Sprintf("adapter-monitoring-%d", time.Now().UnixNano()), Actions: []string{"corpora:write", "content:write", "monitoring:read", "monitoring:write"}, Corpora: []string{"*"}}
	corpora := corpus.Service{Store: postgres.Store{Pool: pool}}
	a, _, err := corpora.Create(ctx, scope, corpus.CreateInput{Key: "a", Name: "A"})
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := corpora.Create(ctx, scope, corpus.CreateInput{Key: "b", Name: "B"})
	if err != nil {
		t.Fatal(err)
	}
	store := contentStores(pool)
	contents := content.Service{Submissions: store, Receipts: store, RecordStore: store, Versions: store, Materialization: store}
	accept := func(key string) {
		t.Helper()
		if _, err := contents.Accept(ctx, scope, content.Command{Key: key, Source: content.Source{CorpusID: a.ID, Namespace: "monitoring", RecordKey: key}, Content: content.Text{Kind: "text", Text: "Monitoring " + key}}); err != nil {
			t.Fatal(err)
		}
	}
	events := func(corpusID string) []changes.Event {
		t.Helper()
		w, err := store.ReadChanges(ctx, scope.Organization, corpusID, 0, 100, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return w.Events
	}
	count := func(corpusID, kind, id string) int {
		n := 0
		for _, e := range events(corpusID) {
			if e.Type == kind && e.ResourceID == id {
				n++
			}
		}
		return n
	}
	position := func(corpusID, kind, id string) int64 {
		for _, e := range events(corpusID) {
			if e.Type == kind && e.ResourceID == id {
				return e.Position
			}
		}
		t.Fatalf("no %s for %s", kind, id)
		return 0
	}

	service := monitoring.Service{Evaluators: fakeplugin.FixtureEvaluators(), Store: store, Corpora: store, Destinations: map[string]monitoring.Destination{"receiver": {Organization: scope.Organization, URL: "http://127.0.0.1:9/hook", Secret: "whsec_test"}}}
	definition := monitoring.Definition{CorpusIDs: []string{a.ID, b.ID}, Expression: map[string]any{"fixture": map[string]any{"decision": "match"}}, RetrievalProfile: "default", TemporalPolicy: "from_activation"}
	query, err := service.CreateSavedQuery(ctx, scope, monitoring.SavedQueryInput{Key: "q", Name: "Q", Definition: definition})
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := service.CreateSavedQuery(ctx, scope, monitoring.SavedQueryInput{Key: "q", Name: "Q", Definition: definition})
	if err != nil || replayed.ID != query.ID || replayed.Current.VersionID != query.Current.VersionID {
		t.Fatal("saved query replay", replayed, err)
	}
	changed := definition
	changed.Expression = map[string]any{"fixture": "other"}
	if _, err = service.CreateSavedQuery(ctx, scope, monitoring.SavedQueryInput{Key: "q", Name: "Q", Definition: changed}); !errors.Is(err, monitoring.ErrConflict) {
		t.Fatal("changed saved query replay", err)
	}
	for _, c := range []string{a.ID, b.ID} {
		if n := count(c, "saved_query.created", query.ID); n != 1 {
			t.Fatalf("saved_query.created in %s: %d", c, n)
		}
	}

	accept("before")
	input := monitoring.SubscriptionInput{Key: "s", Name: "S", SavedQueryID: query.ID, SavedQueryVersionID: query.Current.VersionID, Evaluator: monitoring.Evaluator{PluginID: fakeplugin.FixtureEvaluator, Version: fakeplugin.FixtureEvaluatorVersion, Configuration: map[string]any{"mode": "fixture"}}, DestinationID: "receiver"}
	sub, err := service.CreateSubscription(ctx, scope, input)
	if err != nil {
		t.Fatal(err)
	}
	accept("after")
	before := position(a.ID, "record.accepted", content.StableID("record", scope.Organization, a.ID, "monitoring", "before"))
	after := position(a.ID, "record.accepted", content.StableID("record", scope.Organization, a.ID, "monitoring", "after"))
	activated := position(a.ID, "subscription.created", sub.ID)
	boundary := sub.Current.ActivationPosition
	if !(before < activated && activated <= boundary && boundary < after) {
		t.Fatalf("activation boundary not ordered: before=%d event=%d boundary=%d after=%d", before, activated, boundary, after)
	}
	if count(b.ID, "subscription.created", sub.ID) != 1 {
		t.Fatal("subscription.created must be visible once per pinned Corpus")
	}
	read, err := service.Subscription(ctx, scope, sub.ID)
	if err != nil || !read.Enabled || read.Current.ActivationPosition != boundary || read.Current.Evaluator.Configuration["mode"] != "fixture" || read.Current.DestinationID != "receiver" {
		t.Fatal("pinned subscription read", read, err)
	}

	disabled, err := service.DisableSubscription(ctx, scope, "d1", sub.ID)
	if err != nil || disabled.Enabled {
		t.Fatal("disable", disabled, err)
	}
	if again, err := service.DisableSubscription(ctx, scope, "d2", sub.ID); err != nil || again.Enabled {
		t.Fatal("repeat disable", again, err)
	}
	if again, err := service.DisableSubscription(ctx, scope, "d1", sub.ID); err != nil || again.Enabled {
		t.Fatal("replayed disable", again, err)
	}
	for _, c := range []string{a.ID, b.ID} {
		if n := count(c, "subscription.disabled", sub.ID); n != 1 {
			t.Fatalf("subscription.disabled in %s: %d", c, n)
		}
	}
	recreated, err := service.CreateSubscription(ctx, scope, input)
	if err != nil || recreated.ID != sub.ID || recreated.Enabled || recreated.Current.VersionID != sub.Current.VersionID {
		t.Fatal("creation replay reenabled or changed the Subscription", recreated, err)
	}
	if n := count(a.ID, "subscription.created", sub.ID); n != 1 {
		t.Fatalf("creation replay emitted another activation: %d", n)
	}
	changedInput := input
	changedInput.Name = "Renamed"
	if _, err = service.CreateSubscription(ctx, scope, changedInput); !errors.Is(err, monitoring.ErrConflict) {
		t.Fatal("changed subscription replay", err)
	}

	other, err := service.CreateSubscription(ctx, scope, monitoring.SubscriptionInput{Key: "s2", Name: "S2", SavedQueryID: query.ID, SavedQueryVersionID: query.Current.VersionID, Evaluator: input.Evaluator, DestinationID: "receiver"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = service.DisableSubscription(ctx, scope, "d1", other.ID); !errors.Is(err, monitoring.ErrConflict) {
		t.Fatal("disable key reused for another Subscription", err)
	}
	if still, err := service.Subscription(ctx, scope, other.ID); err != nil || !still.Enabled {
		t.Fatal("conflicting disable changed state", still, err)
	}
	if _, err = service.Subscription(ctx, corpus.Scope{Organization: "adapter-monitoring-other", Actions: scope.Actions, Corpora: []string{"*"}}, sub.ID); !errors.Is(err, monitoring.ErrNotFound) {
		t.Fatal("cross-Organization read", err)
	}
}

// TestConcurrentMonitoringReplaysConverge races identical commands under the
// same idempotency key: every caller observes one resource and the journal
// records each fact once.
func TestConcurrentMonitoringReplaysConverge(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := adapterPool(t, ctx)
	scope := corpus.Scope{Organization: fmt.Sprintf("adapter-monitoring-race-%d", time.Now().UnixNano()), Actions: []string{"corpora:write", "monitoring:read", "monitoring:write"}, Corpora: []string{"*"}}
	a, _, err := corpus.Service{Store: postgres.Store{Pool: pool}}.Create(ctx, scope, corpus.CreateInput{Key: "a", Name: "A"})
	if err != nil {
		t.Fatal(err)
	}
	store := contentStores(pool)
	service := monitoring.Service{Evaluators: fakeplugin.FixtureEvaluators(), Store: store, Corpora: store, Destinations: map[string]monitoring.Destination{"receiver": {Organization: scope.Organization, URL: "http://127.0.0.1:9/hook", Secret: "whsec_test"}}}
	race := func(n int, run func() (string, bool, error)) string {
		t.Helper()
		type outcome struct {
			id      string
			enabled bool
			err     error
		}
		results := make(chan outcome, n)
		start := make(chan struct{})
		for i := 0; i < n; i++ {
			go func() {
				<-start
				id, enabled, err := run()
				results <- outcome{id, enabled, err}
			}()
		}
		close(start)
		var first outcome
		for i := 0; i < n; i++ {
			r := <-results
			if r.err != nil {
				t.Fatal(r.err)
			}
			if i == 0 {
				first = r
			} else if r != first {
				t.Fatalf("concurrent replays diverged: %+v %+v", first, r)
			}
		}
		return first.id
	}
	definition := monitoring.Definition{CorpusIDs: []string{a.ID}, Expression: map[string]any{"fixture": "match"}, RetrievalProfile: "default", TemporalPolicy: "from_activation"}
	queryID := race(8, func() (string, bool, error) {
		q, err := service.CreateSavedQuery(ctx, scope, monitoring.SavedQueryInput{Key: "q", Name: "Q", Definition: definition})
		return q.ID, true, err
	})
	query, err := service.SavedQuery(ctx, scope, queryID)
	if err != nil {
		t.Fatal(err)
	}
	versionID := query.Current.VersionID
	input := monitoring.SubscriptionInput{Key: "s", Name: "S", SavedQueryID: queryID, SavedQueryVersionID: versionID, Evaluator: monitoring.Evaluator{PluginID: fakeplugin.FixtureEvaluator, Version: fakeplugin.FixtureEvaluatorVersion, Configuration: map[string]any{}}, DestinationID: "receiver"}
	subID := race(8, func() (string, bool, error) {
		s, err := service.CreateSubscription(ctx, scope, input)
		return s.ID, s.Enabled, err
	})
	race(8, func() (string, bool, error) {
		s, err := service.DisableSubscription(ctx, scope, "d", subID)
		return s.ID, s.Enabled, err
	})
	w, err := store.ReadChanges(ctx, scope.Organization, a.ID, 0, 100, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, e := range w.Events {
		counts[e.Type]++
	}
	if counts["saved_query.created"] != 1 || counts["subscription.created"] != 1 || counts["subscription.disabled"] != 1 {
		t.Fatalf("concurrent replays duplicated journal facts: %v", counts)
	}
}

// TestSavedQueryReadIsLockFreeAndMutatorsLock verifies that read-only
// SavedQuery takes no FOR UPDATE lock (so it works in read-only sessions and
// does not block behind row writers) while all mutators keep FOR UPDATE OF q.
func TestSavedQueryReadIsLockFreeAndMutatorsLock(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	pool := adapterPool(t, ctx)
	org := fmt.Sprintf("adapter-saved-query-lock-%d", time.Now().UnixNano())
	scope := corpus.Scope{Organization: org, Actions: []string{"corpora:write"}, Corpora: []string{"*"}}
	c, _, err := (corpus.Service{Store: postgres.Store{Pool: pool}}).Create(ctx, scope, corpus.CreateInput{Key: "c1", Name: "C1"})
	if err != nil {
		t.Fatal(err)
	}
	def := monitoring.Definition{CorpusIDs: []string{c.ID}, Expression: map[string]any{"text": "neutral"}, RetrievalProfile: "default", TemporalPolicy: "from_activation"}
	store := contentStores(pool)
	created, err := store.CreateSavedQuery(ctx, org, monitoring.SavedQueryInput{Key: "q1", Name: "Initial", Definition: def})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Read-only PostgreSQL session must succeed (SELECT ... FOR UPDATE fails with 25006).
	roCfg := pool.Config()
	roCfg.MaxConns = 2
	roCfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	roPool, err := pgxpool.NewWithConfig(ctx, roCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer roPool.Close()
	gotRO, err := (postgres.MonitoringStore{Pool: roPool}).SavedQuery(ctx, org, created.ID)
	if err != nil {
		t.Fatalf("SavedQuery failed in read-only session: %v", err)
	}
	if gotRO.ID != created.ID || gotRO.Current.VersionID != created.Current.VersionID || gotRO.Name != "Initial" {
		t.Fatalf("read-only SavedQuery mismatch: got %+v, want %+v", gotRO, created)
	}

	// 2. Concurrent FOR UPDATE row lock held by another transaction must not block SavedQuery.
	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(ctx)
	var lockedID string
	if err := holder.QueryRow(ctx, `SELECT id FROM saved_queries WHERE organization=$1 AND id=$2 FOR UPDATE`, org, created.ID).Scan(&lockedID); err != nil {
		t.Fatal(err)
	}
	readCtx, readCancel := context.WithTimeout(ctx, 2*time.Second)
	defer readCancel()
	gotUnlocked, err := (postgres.MonitoringStore{Pool: roPool}).SavedQuery(readCtx, org, created.ID)
	if err != nil {
		t.Fatalf("SavedQuery blocked behind concurrent FOR UPDATE lock: %v", err)
	}
	if gotUnlocked.ID != created.ID {
		t.Fatalf("SavedQuery while locked returned %+v", gotUnlocked)
	}
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	// 3. Verify SQL locking clauses: SavedQuery has no FOR UPDATE, while every mutator keeps FOR UPDATE OF q.
	tracer := &monitoringSQLTracer{}
	trCfg := pool.Config()
	trCfg.MaxConns = 2
	trCfg.ConnConfig.Tracer = tracer
	trPool, err := pgxpool.NewWithConfig(ctx, trCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer trPool.Close()
	trStore := postgres.MonitoringStore{Pool: trPool}

	hasSavedQueryForUpdate := func() bool {
		tracer.mu.Lock()
		defer tracer.mu.Unlock()
		for _, sql := range tracer.queries {
			if strings.Contains(sql, "FROM saved_queries q") && strings.Contains(sql, "FOR UPDATE OF q") {
				return true
			}
		}
		return false
	}

	tracer.reset()
	if _, err := trStore.SavedQuery(ctx, org, created.ID); err != nil {
		t.Fatal(err)
	}
	if hasSavedQueryForUpdate() {
		t.Fatal("read-only SavedQuery must not execute FOR UPDATE OF q")
	}

	tracer.reset()
	if _, err := trStore.CreateSavedQueryVersion(ctx, org, created.ID, monitoring.SavedQueryVersionInput{Key: "v2", Definition: def}); err != nil {
		t.Fatal(err)
	}
	if !hasSavedQueryForUpdate() {
		t.Fatal("CreateSavedQueryVersion lost explicit FOR UPDATE OF q")
	}

	tracer.reset()
	if _, err := trStore.RenameSavedQuery(ctx, org, "rename-1", created.ID, "Renamed"); err != nil {
		t.Fatal(err)
	}
	if !hasSavedQueryForUpdate() {
		t.Fatal("RenameSavedQuery lost explicit FOR UPDATE OF q")
	}

	tracer.reset()
	if _, err := trStore.DeleteSavedQuery(ctx, org, "delete-1", created.ID); err != nil {
		t.Fatal(err)
	}
	if !hasSavedQueryForUpdate() {
		t.Fatal("DeleteSavedQuery lost explicit FOR UPDATE OF q")
	}
}

// TestAppendScopedEventsBatchesOrderAndErrors verifies that multi-corpus event
// appends collapse N->1 pgx.Batch round trips, preserve exact ascending
// sequence order and boundary return value, and roll back atomically on mid-batch errors.
func TestAppendScopedEventsBatchesOrderAndErrors(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	pool := adapterPool(t, ctx)
	org := fmt.Sprintf("adapter-scoped-batch-%d", time.Now().UnixNano())
	scope := corpus.Scope{Organization: org, Actions: []string{"corpora:write"}, Corpora: []string{"*"}}
	corporaSvc := corpus.Service{Store: postgres.Store{Pool: pool}}
	const corpusCount = 6
	corpusIDs := make([]string, corpusCount)
	for i := range corpusCount {
		c, _, err := corporaSvc.Create(ctx, scope, corpus.CreateInput{Key: fmt.Sprintf("c-%d", i), Name: fmt.Sprintf("Corpus %d", i)})
		if err != nil {
			t.Fatal(err)
		}
		corpusIDs[i] = c.ID
	}

	tracer := &monitoringSQLTracer{}
	trCfg := pool.Config()
	trCfg.MaxConns = 2
	trCfg.ConnConfig.Tracer = tracer
	trPool, err := pgxpool.NewWithConfig(ctx, trCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer trPool.Close()
	store := contentStores(trPool)
	def := monitoring.Definition{CorpusIDs: corpusIDs, Expression: map[string]any{"text": "neutral"}, RetrievalProfile: "default", TemporalPolicy: "from_activation"}

	tracer.reset()
	query, err := store.CreateSavedQuery(ctx, org, monitoring.SavedQueryInput{Key: "q-multi", Name: "Multi", Definition: def})
	if err != nil {
		t.Fatal(err)
	}
	if got := tracer.eventBatches.Load(); got != 1 {
		t.Fatalf("CreateSavedQuery across %d corpora used %d event batches, want 1", corpusCount, got)
	}
	tracer.mu.Lock()
	eventBatchSizes := append([]int(nil), tracer.eventBatchSizes...)
	tracer.mu.Unlock()
	if len(eventBatchSizes) != 1 || eventBatchSizes[0] != corpusCount {
		t.Fatalf("CreateSavedQuery event batch sizes = %v, want [%d]", eventBatchSizes, corpusCount)
	}

	tracer.reset()
	sub, err := store.CreateSubscription(ctx, org, monitoring.SubscriptionInput{
		Key:                 "sub-multi",
		Name:                "Sub Multi",
		SavedQueryID:        query.ID,
		SavedQueryVersionID: query.Current.VersionID,
		Evaluator:           monitoring.Evaluator{PluginID: fakeplugin.FixtureEvaluator, Version: fakeplugin.FixtureEvaluatorVersion, Configuration: map[string]any{}},
		DestinationID:       "receiver",
	}, query.Current)
	if err != nil {
		t.Fatal(err)
	}
	if got := tracer.eventBatches.Load(); got != 1 {
		t.Fatalf("CreateSubscription across %d corpora used %d event batches, want 1", corpusCount, got)
	}

	var prevSavedPos, prevSubPos int64
	for i, corpusID := range corpusIDs {
		w, err := store.ReadChanges(ctx, org, corpusID, 0, 100, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		var savedPos, subPos int64
		var savedCount, subCount int
		for _, e := range w.Events {
			switch {
			case e.Type == "saved_query.created" && e.ResourceID == query.ID:
				savedCount++
				savedPos = e.Position
			case e.Type == "subscription.created" && e.ResourceID == sub.ID:
				subCount++
				subPos = e.Position
			}
		}
		if savedCount != 1 || subCount != 1 {
			t.Fatalf("corpus[%d]=%s counts: saved=%d sub=%d, want 1/1", i, corpusID, savedCount, subCount)
		}
		if savedPos <= prevSavedPos {
			t.Fatalf("saved_query.created positions not strictly increasing at corpus[%d]: prev=%d got=%d", i, prevSavedPos, savedPos)
		}
		if subPos <= prevSubPos {
			t.Fatalf("subscription.created positions not strictly increasing at corpus[%d]: prev=%d got=%d", i, prevSubPos, subPos)
		}
		prevSavedPos, prevSubPos = savedPos, subPos
	}
	if sub.Current.ActivationPosition != prevSubPos {
		t.Fatalf("ActivationPosition=%d, want last corpus position %d", sub.Current.ActivationPosition, prevSubPos)
	}

	// Mid-batch failure: duplicate corpus IDs collide on change_events unique event_id.
	dupDef := def
	dupDef.CorpusIDs = []string{corpusIDs[0], corpusIDs[1], corpusIDs[0]}
	if _, err := store.CreateSavedQuery(ctx, org, monitoring.SavedQueryInput{Key: "q-dup-err", Name: "Dup", Definition: dupDef}); err == nil {
		t.Fatal("expected duplicate scoped event batch to fail")
	}
	failedID := content.StableID("saved_query", org, "q-dup-err")
	for _, corpusID := range []string{corpusIDs[0], corpusIDs[1]} {
		w, err := store.ReadChanges(ctx, org, corpusID, 0, 100, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range w.Events {
			if e.ResourceID == failedID {
				t.Fatalf("rolled-back mid-batch failure leaked event %+v into corpus %s", e, corpusID)
			}
		}
	}
}

type monitoringSQLTracer struct {
	mu               sync.Mutex
	queries          []string
	eventBatchSizes  []int
	currentBatchSize int
	queryRTTs        atomic.Int64
	batchRTTs        atomic.Int64
	eventBatches     atomic.Int64
	inEventBatch     atomic.Bool
}

func (tr *monitoringSQLTracer) reset() {
	tr.mu.Lock()
	tr.queries = nil
	tr.eventBatchSizes = nil
	tr.currentBatchSize = 0
	tr.mu.Unlock()
	tr.queryRTTs.Store(0)
	tr.batchRTTs.Store(0)
	tr.eventBatches.Store(0)
}

func (tr *monitoringSQLTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	tr.queryRTTs.Add(1)
	tr.mu.Lock()
	tr.queries = append(tr.queries, d.SQL)
	tr.mu.Unlock()
	return ctx
}

func (*monitoringSQLTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (tr *monitoringSQLTracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceBatchStartData) context.Context {
	tr.batchRTTs.Add(1)
	tr.inEventBatch.Store(false)
	tr.mu.Lock()
	tr.currentBatchSize = d.Batch.Len()
	tr.mu.Unlock()
	return ctx
}

func (tr *monitoringSQLTracer) TraceBatchQuery(_ context.Context, _ *pgx.Conn, d pgx.TraceBatchQueryData) {
	tr.mu.Lock()
	if strings.Contains(d.SQL, "INSERT INTO change_events") && !tr.inEventBatch.Swap(true) {
		tr.eventBatches.Add(1)
		tr.eventBatchSizes = append(tr.eventBatchSizes, tr.currentBatchSize)
	}
	tr.queries = append(tr.queries, d.SQL)
	tr.mu.Unlock()
}

func (*monitoringSQLTracer) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

func BenchmarkMonitoringSavedQueryRead(b *testing.B) {
	ctx := context.Background()
	cfg := postgres.AdapterPoolConfig(b, ctx)
	cfg.MaxConns = 16
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(pool.Close)
	org := fmt.Sprintf("bench-saved-query-read-%d", time.Now().UnixNano())
	scope := corpus.Scope{Organization: org, Actions: []string{"corpora:write"}, Corpora: []string{"*"}}
	c, _, err := (corpus.Service{Store: postgres.Store{Pool: pool}}).Create(ctx, scope, corpus.CreateInput{Key: "c1", Name: "C1"})
	if err != nil {
		b.Fatal(err)
	}
	store := contentStores(pool)
	q, err := store.CreateSavedQuery(ctx, org, monitoring.SavedQueryInput{
		Key:  "bench-q",
		Name: "Bench Query",
		Definition: monitoring.Definition{
			CorpusIDs:        []string{c.ID},
			Expression:       map[string]any{"text": "neutral"},
			RetrievalProfile: "default",
			TemporalPolicy:   "from_activation",
		},
	})
	if err != nil {
		b.Fatal(err)
	}
	b.Run("serial", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			got, err := store.SavedQuery(ctx, org, q.ID)
			if err != nil || got.ID != q.ID {
				b.Fatalf("SavedQuery: %v, %v", got, err)
			}
		}
	})
	b.Run("parallel_8", func(b *testing.B) {
		b.ReportAllocs()
		b.SetParallelism(8)
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				got, err := store.SavedQuery(ctx, org, q.ID)
				if err != nil || got.ID != q.ID {
					b.Errorf("SavedQuery: %v, %v", got, err)
					return
				}
			}
		})
	})
}

func BenchmarkMonitoringAppendScopedEvents(b *testing.B) {
	for _, corpusCount := range []int{1, 4, 8, 16} {
		b.Run(fmt.Sprintf("corpora_%d", corpusCount), func(b *testing.B) {
			ctx := context.Background()
			tracer := &monitoringSQLTracer{}
			cfg := postgres.AdapterPoolConfig(b, ctx)
			cfg.MaxConns = 4
			cfg.ConnConfig.Tracer = tracer
			pool, err := pgxpool.NewWithConfig(ctx, cfg)
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(pool.Close)
			org := fmt.Sprintf("bench-scoped-events-%d-%d", corpusCount, time.Now().UnixNano())
			scope := corpus.Scope{Organization: org, Actions: []string{"corpora:write"}, Corpora: []string{"*"}}
			corporaSvc := corpus.Service{Store: postgres.Store{Pool: pool}}
			corpusIDs := make([]string, corpusCount)
			for i := range corpusCount {
				c, _, err := corporaSvc.Create(ctx, scope, corpus.CreateInput{Key: fmt.Sprintf("c-%d", i), Name: fmt.Sprintf("Corpus %d", i)})
				if err != nil {
					b.Fatal(err)
				}
				corpusIDs[i] = c.ID
			}
			store := contentStores(pool)
			def := monitoring.Definition{
				CorpusIDs:        corpusIDs,
				Expression:       map[string]any{"text": "neutral"},
				RetrievalProfile: "default",
				TemporalPolicy:   "from_activation",
			}
			// Warm prepared statements before timing.
			if _, err := store.CreateSavedQuery(ctx, org, monitoring.SavedQueryInput{Key: "warmup", Name: "Warmup", Definition: def}); err != nil {
				b.Fatal(err)
			}
			tracer.reset()
			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				_, err := store.CreateSavedQuery(ctx, org, monitoring.SavedQueryInput{
					Key:        fmt.Sprintf("q-%d", i),
					Name:       "Query",
					Definition: def,
				})
				if err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
			totalRTTs := tracer.queryRTTs.Load() + tracer.batchRTTs.Load()
			b.ReportMetric(float64(totalRTTs)/float64(b.N), "rtts/op")
			b.ReportMetric(float64(tracer.eventBatches.Load())/float64(b.N), "event-batches/op")
		})
	}
}
