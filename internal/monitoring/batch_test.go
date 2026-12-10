package monitoring_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/The-Vibe-Company/quivr/internal/plugins/devhost/fakeplugin"
	"log/slog"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/monitoring"
)

// phraseEvaluator stands for a pinned subscription plugin: it matches when
// the expression text appears in a Part, and records every call it answers.
type phraseEvaluator struct {
	max int
	// tooLarge refuses a request with more items than this before sending (0: never).
	tooLarge int
	err      error
	// poison fails every call carrying this expression text.
	poison string
	// notReady returns DecisionNotReady for items carrying this expression text.
	notReady string
	// failAll fails every call with this error.
	failAll error
	mu      sync.Mutex
	calls   []monitoring.Batch
}

func (p *phraseEvaluator) MaxBatch() int                                 { return p.max }
func (p *phraseEvaluator) Validate(map[string]any, map[string]any) error { return nil }
func (p *phraseEvaluator) Evaluate(_ context.Context, b monitoring.Batch) ([]monitoring.Outcome, error) {
	if p.tooLarge > 0 && len(b.Items) > p.tooLarge {
		return nil, monitoring.ErrRequestTooLarge
	}
	p.mu.Lock()
	p.calls = append(p.calls, b)
	p.mu.Unlock()
	if p.err != nil {
		return nil, p.err
	}
	if p.failAll != nil {
		return nil, p.failAll
	}
	for _, item := range b.Items {
		if p.poison != "" && item.Expression["text"] == p.poison {
			return nil, fmt.Errorf("%w: backend refused %s", monitoring.ErrEvaluation, p.poison)
		}
	}
	out := make([]monitoring.Outcome, len(b.Items))
	for i, item := range b.Items {
		text, _ := item.Expression["text"].(string)
		if p.notReady != "" && text == p.notReady {
			out[i] = monitoring.Outcome{Evaluation: monitoring.Evaluation{Decision: monitoring.DecisionNotReady}}
			continue
		}
		out[i] = monitoring.Outcome{Evaluation: monitoring.Evaluation{Decision: monitoring.DecisionNoMatch}}
		for _, part := range b.Article.Parts {
			if strings.Contains(part.Text, text) {
				out[i] = monitoring.Outcome{Evaluation: monitoring.Evaluation{Decision: monitoring.DecisionMatch, Explanation: text + " appears", PartKeys: []string{part.Key}}}
			}
		}
	}
	return out, nil
}

const alertsKey = "acme.alerts@0.1.0"

// batchScenario queues one claimed intent per Subscription (all on the same
// Record Version), each pinning the expression text of the same index.
func batchScenario(evaluator *phraseEvaluator, texts ...string) (*fakeEvaluation, monitoring.Engine, *monitoring.EvaluationMetrics) {
	store := &fakeEvaluation{targets: map[string]monitoring.Target{}}
	var intents []monitoring.Intent
	for i, text := range texts {
		sv := fmt.Sprintf("subv-%d", i)
		intents = append(intents, monitoring.Intent{Organization: "org", SubscriptionID: fmt.Sprintf("sub-%d", i), SubscriptionVersionID: sv, Sequence: 9, CorpusID: "c", RecordID: "r", VersionID: "v"})
		store.targets[sv] = monitoring.Target{Enabled: true, Definition: monitoring.Definition{Expression: map[string]any{"text": text}},
			Subscription: monitoring.SubscriptionVersion{Owner: fmt.Sprintf("user-%d", i), SavedQueryID: "q-" + text, SavedQueryVersionID: "qv-" + text, Evaluator: monitoring.Evaluator{PluginID: "acme.alerts", Version: "0.1.0", Configuration: map[string]any{}}}}
	}
	store.intents, store.related = intents[:1], intents[1:]
	metrics := &monitoring.EvaluationMetrics{}
	engine := monitoring.Engine{Store: store, Versions: parts{{Key: "title", Role: "title", Text: "Harbour strike"}, {Key: "body", Role: "body", Text: "Dock workers vote"}},
		Evaluators: monitoring.Evaluators{alertsKey: evaluator}, Metrics: metrics}
	return store, engine, metrics
}

func sorted(values []string) []string {
	out := append([]string(nil), values...)
	sort.Strings(out)
	return out
}

// One call decides every due Subscription of a Record Version: identical
// expressions and configurations are sent once and their decision fans out.
func TestEngineBatchesAndDeduplicatesPerRecordVersion(t *testing.T) {
	evaluator := &phraseEvaluator{max: 32}
	store, engine, metrics := batchScenario(evaluator, "strike", "strike", "election", "strike", "election")
	if progressed, err := engine.Step(context.Background()); !progressed || err != nil {
		t.Fatal(progressed, err)
	}
	if len(evaluator.calls) != 1 {
		t.Fatalf("want one call, got %d", len(evaluator.calls))
	}
	call := evaluator.calls[0]
	if len(call.Items) != 2 || call.RecordID != "r" || call.VersionID != "v" || len(call.Article.Parts) != 2 {
		t.Fatalf("batch %+v", call)
	}
	subscriptions := map[string][]string{}
	for _, item := range call.Items {
		for _, ref := range item.Subscriptions {
			subscriptions[item.Expression["text"].(string)] = append(subscriptions[item.Expression["text"].(string)], ref.SubscriptionVersionID)
		}
	}
	if got := sorted(subscriptions["strike"]); fmt.Sprint(got) != "[subv-0 subv-1 subv-3]" {
		t.Fatalf("strike stands for %v", got)
	}
	// Each Subscription keeps its owner in the batch, whoever shares the evaluation.
	for _, item := range call.Items {
		for _, ref := range item.Subscriptions {
			if ref.Owner != "user-"+strings.TrimPrefix(ref.SubscriptionVersionID, "subv-") {
				t.Fatalf("owner %q for %s", ref.Owner, ref.SubscriptionVersionID)
			}
		}
	}
	if got := sorted(store.matched); fmt.Sprint(got) != "[subv-0 subv-1 subv-3]" {
		t.Fatalf("matched %v", got)
	}
	if got := sorted(store.negatives); fmt.Sprint(got) != "[subv-2 subv-4]" {
		t.Fatalf("negatives %v", got)
	}
	for _, ev := range store.committed {
		if ev.Evaluator.PluginID != "acme.alerts" || ev.Explanation != "strike appears" || len(ev.PartKeys) != 1 || ev.PartKeys[0] != "title" {
			t.Fatalf("evidence %+v", ev)
		}
	}
	var out bytes.Buffer
	metrics.Write(&out)
	for _, want := range []string{
		`quivr_evaluation_calls_per_record_version_bucket{le="1"} 1`,
		`quivr_evaluation_expressions_per_call_sum 2`,
		`quivr_evaluation_subscriptions_per_call_sum 5`,
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("metrics lack %q:\n%s", want, out.String())
		}
	}
}

// A batch larger than the plugin's max_batch_size is split into several calls.
func TestEngineSplitsAtTheEvaluatorBatchSize(t *testing.T) {
	evaluator := &phraseEvaluator{max: 2}
	store, engine, _ := batchScenario(evaluator, "q1", "q2", "q3", "q4", "q5")
	if _, err := engine.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if store.limit != 7 {
		t.Fatalf("related claim limit %d, want 4×2-1", store.limit)
	}
	sizes := []int{}
	for _, c := range evaluator.calls {
		sizes = append(sizes, len(c.Items))
	}
	sort.Ints(sizes)
	if fmt.Sprint(sizes) != "[1 2 2]" || len(store.negatives) != 5 {
		t.Fatalf("calls %v negatives %v", sizes, store.negatives)
	}
}

// A request over the protocol bound is halved until it fits; the refused
// request is not counted as a call.
func TestEngineHalvesOversizeRequests(t *testing.T) {
	evaluator := &phraseEvaluator{max: 8, tooLarge: 1}
	store, engine, metrics := batchScenario(evaluator, "q1", "q2", "q3", "strike")
	if _, err := engine.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(evaluator.calls) != 4 || len(store.matched) != 1 || len(store.negatives) != 3 {
		t.Fatalf("calls %d matched %v negatives %v", len(evaluator.calls), store.matched, store.negatives)
	}
	var out bytes.Buffer
	metrics.Write(&out)
	if !strings.Contains(out.String(), "quivr_evaluation_calls_per_record_version_sum 4") {
		t.Fatalf("calls metric:\n%s", out.String())
	}
}

// When the plugin is unavailable every intent of the batch stays pending with
// evaluator_unavailable; nothing becomes a negative decision.
func TestEngineUnavailablePluginRetriesTheWholeBatch(t *testing.T) {
	evaluator := &phraseEvaluator{max: 32, err: fmt.Errorf("%w: connection refused", monitoring.ErrEvaluatorUnavailable)}
	store, engine, _ := batchScenario(evaluator, "strike", "election", "strike")
	if _, err := engine.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(store.retried) != "[evaluator_unavailable evaluator_unavailable evaluator_unavailable]" || store.negative != 0 || len(store.committed) != 0 || len(store.completed) != 0 {
		t.Fatalf("%+v", store)
	}
	for code, err := range map[string]error{
		"evaluator_error":    monitoring.ErrEvaluation,
		"evaluation_invalid": monitoring.ErrEvaluationInvalid,
	} {
		evaluator := &phraseEvaluator{max: 32, err: err}
		store, engine, _ := batchScenario(evaluator, "strike")
		if _, err := engine.Step(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(store.retried) != 1 || store.retried[0] != code || store.negative != 0 {
			t.Fatalf("%s: %+v", code, store)
		}
	}
}

// A per-item failure retries only the intents of that item; the other
// decisions of the same batch commit.
func TestEngineItemFailureRetriesOnlyItsIntents(t *testing.T) {
	store := &fakeEvaluation{targets: map[string]monitoring.Target{}}
	fixture := func(decisions map[string]any) monitoring.Target {
		return monitoring.Target{Enabled: true, Subscription: monitoring.SubscriptionVersion{Evaluator: monitoring.Evaluator{PluginID: fakeplugin.FixtureEvaluator, Version: fakeplugin.FixtureEvaluatorVersion, Configuration: map[string]any{"decisions": decisions}}}}
	}
	store.targets["ok"] = fixture(map[string]any{"ALERTE": "match"})
	store.targets["fault"] = fixture(map[string]any{"ALERTE": "error"})
	store.targets["off"] = monitoring.Target{Enabled: false}
	intent := func(sv string) monitoring.Intent {
		return monitoring.Intent{Organization: "org", SubscriptionID: sv, SubscriptionVersionID: sv, CorpusID: "c", RecordID: "r", VersionID: "v"}
	}
	store.intents = []monitoring.Intent{intent("ok")}
	store.related = []monitoring.Intent{intent("fault"), intent("off")}
	engine := monitoring.Engine{Store: store, Versions: parts{{Key: "body", Role: "body", Text: "ALERTE"}}, Evaluators: fakeplugin.FixtureEvaluators()}
	if _, err := engine.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(store.matched) != "[ok]" || fmt.Sprint(store.retried) != "[evaluator_error]" || fmt.Sprint(store.completed) != "["+monitoring.OutcomeSubscriptionDisabled+"]" {
		t.Fatalf("%+v", store)
	}
}

// One evaluation the plugin cannot decide fails its whole call; the engine
// halves the call so only that evaluation's Subscriptions stay pending.
func TestEnginePluginErrorIsolatesTheFailingEvaluation(t *testing.T) {
	evaluator := &phraseEvaluator{max: 8, poison: "boom"}
	store, engine, _ := batchScenario(evaluator, "strike", "boom", "q3", "strike")
	if _, err := engine.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(store.retried) != "[evaluator_error]" || fmt.Sprint(sorted(store.matched)) != "[subv-0 subv-3]" || fmt.Sprint(store.negatives) != "[subv-2]" {
		t.Fatalf("retried %v matched %v negatives %v", store.retried, store.matched, store.negatives)
	}
}

// An error that fails every evaluation is not split without bound: a
// retryable plugin error (a backend down) is retried as one batch, and a
// terminal one spends a bounded number of calls.
func TestEngineErrorOnEveryCallIsBounded(t *testing.T) {
	texts := make([]string, 32)
	for i := range texts {
		texts[i] = fmt.Sprintf("q%d", i)
	}
	retryable := &phraseEvaluator{max: 32, failAll: fmt.Errorf("%w: %w: backend down", monitoring.ErrEvaluation, monitoring.ErrEvaluationRetryable)}
	store, engine, _ := batchScenario(retryable, texts...)
	if _, err := engine.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(retryable.calls) != 1 || len(store.retried) != 32 || store.negative != 0 {
		t.Fatalf("retryable: %d calls, %d retried", len(retryable.calls), len(store.retried))
	}
	terminal := &phraseEvaluator{max: 32, failAll: fmt.Errorf("%w: cannot decide", monitoring.ErrEvaluation)}
	store, engine, _ = batchScenario(terminal, texts...)
	if _, err := engine.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(terminal.calls) > 20 || len(store.retried) != 32 || store.negative != 0 {
		t.Fatalf("terminal: %d calls, %d retried", len(terminal.calls), len(store.retried))
	}
}

// An intent whose Subscription Version already decided the Record Version
// (the enrichment trigger after the searchable one) completes as a duplicate
// and is never sent to the evaluator.
func TestEngineDoesNotAskADecidedPairAgain(t *testing.T) {
	evaluator := &phraseEvaluator{max: 32}
	store, engine, _ := batchScenario(evaluator, "strike", "election")
	decided := store.targets["subv-1"]
	decided.Decided = true
	store.targets["subv-1"] = decided
	if progressed, err := engine.Step(context.Background()); !progressed || err != nil {
		t.Fatal(progressed, err)
	}
	if len(evaluator.calls) != 1 || len(evaluator.calls[0].Items) != 1 || evaluator.calls[0].Items[0].Expression["text"] != "strike" {
		t.Fatalf("the decided pair was sent again: %+v", evaluator.calls)
	}
	if fmt.Sprint(store.completed) != "[duplicate]" {
		t.Fatalf("completed %v", store.completed)
	}
}

type vectorCountingVersions struct {
	parts
	vectorCalls int
	vectors     *monitoring.ArticleVectors
}

func (v *vectorCountingVersions) ArticleVectors(context.Context, string, string, string) (*monitoring.ArticleVectors, error) {
	v.vectorCalls++
	return v.vectors, nil
}

type vectorAwareEvaluator struct {
	*phraseEvaluator
	partsOnly bool
}

func (vectorAwareEvaluator) WantsVectors() bool                   { return true }
func (v vectorAwareEvaluator) WantsPartVectorsWithoutQuery() bool { return v.partsOnly }

// Article vectors are loaded only when at least one BatchItem carries QueryVectors,
// or when the evaluator explicitly requests article part vectors without query vectors.
func TestEngineLoadsVectorsOnlyWhenBatchCarriesQueryVectors(t *testing.T) {
	articleVectors := &monitoring.ArticleVectors{SpaceID: "space-1", Ready: true, Parts: map[string][]monitoring.SegmentVector{"body": {{SegmentID: "s1", Vector: []float32{1, 0}}}}}

	t.Run("no query vectors skips ArticleVectors", func(t *testing.T) {
		base := &phraseEvaluator{max: 32}
		store, engine, _ := batchScenario(base, "strike", "election")
		versions := &vectorCountingVersions{parts: parts{{Key: "title", Role: "title", Text: "Harbour strike"}}, vectors: articleVectors}
		engine.Versions = versions
		engine.Evaluators = monitoring.Evaluators{alertsKey: vectorAwareEvaluator{phraseEvaluator: base}}
		if progressed, err := engine.Step(context.Background()); !progressed || err != nil {
			t.Fatal(progressed, err)
		}
		if versions.vectorCalls != 0 {
			t.Fatalf("ArticleVectors called %d times without QueryVectors, want 0", versions.vectorCalls)
		}
		if len(base.calls) != 1 || base.calls[0].Article.Vectors != nil {
			t.Fatalf("expected nil Article.Vectors, got %+v", base.calls)
		}
		if len(store.matched) != 1 || len(store.negatives) != 1 {
			t.Fatalf("matched=%v negatives=%v", store.matched, store.negatives)
		}
	})

	t.Run("present query vector loads ArticleVectors once", func(t *testing.T) {
		base := &phraseEvaluator{max: 32}
		store, engine, _ := batchScenario(base, "strike", "election")
		withVec := store.targets["subv-1"]
		withVec.QueryVectors = []monitoring.QueryVector{{SpaceID: "space-1", Vector: []float32{1, 0}}}
		store.targets["subv-1"] = withVec
		versions := &vectorCountingVersions{parts: parts{{Key: "title", Role: "title", Text: "Harbour strike"}}, vectors: articleVectors}
		engine.Versions = versions
		engine.Evaluators = monitoring.Evaluators{alertsKey: vectorAwareEvaluator{phraseEvaluator: base}}
		if progressed, err := engine.Step(context.Background()); !progressed || err != nil {
			t.Fatal(progressed, err)
		}
		if versions.vectorCalls != 1 {
			t.Fatalf("ArticleVectors called %d times, want 1", versions.vectorCalls)
		}
		if len(base.calls) != 1 || base.calls[0].Article.Vectors != articleVectors {
			t.Fatalf("expected Article.Vectors populated, got %+v", base.calls)
		}
	})

	t.Run("parts-only evaluator loads ArticleVectors without QueryVectors", func(t *testing.T) {
		base := &phraseEvaluator{max: 32}
		_, engine, _ := batchScenario(base, "strike", "election")
		versions := &vectorCountingVersions{parts: parts{{Key: "title", Role: "title", Text: "Harbour strike"}}, vectors: articleVectors}
		engine.Versions = versions
		engine.Evaluators = monitoring.Evaluators{alertsKey: vectorAwareEvaluator{phraseEvaluator: base, partsOnly: true}}
		if progressed, err := engine.Step(context.Background()); !progressed || err != nil {
			t.Fatal(progressed, err)
		}
		if versions.vectorCalls != 1 {
			t.Fatalf("ArticleVectors called %d times for parts-only evaluator, want 1", versions.vectorCalls)
		}
		if len(base.calls) != 1 || base.calls[0].Article.Vectors != articleVectors {
			t.Fatalf("expected Article.Vectors populated for parts-only evaluator, got %+v", base.calls)
		}
	})
}

type batchedEvalStore struct {
	*fakeEvaluation
	mu                 sync.Mutex
	targetBatchCalls   int
	completeBatchCalls int
	noMatchBatchCalls  int
	matchBatchCalls    int
	failNoMatches      bool
	missing            map[string]bool
	batchCompletions   []monitoring.IntentCompletion
}

func (b *batchedEvalStore) Targets(_ context.Context, intents []monitoring.Intent) ([]monitoring.TargetResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.targetBatchCalls++
	out := make([]monitoring.TargetResult, len(intents))
	for i, in := range intents {
		if b.missing[in.SubscriptionVersionID] {
			continue
		}
		t, ok := b.targets[in.SubscriptionVersionID]
		if !ok {
			t = b.target
		}
		out[i] = monitoring.TargetResult{Target: t, Found: true}
	}
	return out, nil
}

func (b *batchedEvalStore) CompleteIntents(_ context.Context, items []monitoring.IntentCompletion) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.completeBatchCalls++
	b.batchCompletions = append(b.batchCompletions, items...)
	for _, item := range items {
		b.completed = append(b.completed, item.Outcome)
	}
	return nil
}

func (b *batchedEvalStore) CommitNoMatches(_ context.Context, intents []monitoring.Intent) ([]string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.noMatchBatchCalls++
	if b.failNoMatches {
		return nil, fmt.Errorf("storage unavailable")
	}
	out := make([]string, len(intents))
	for i, in := range intents {
		b.negative++
		b.negatives = append(b.negatives, in.SubscriptionVersionID)
		out[i] = monitoring.OutcomeNoMatch
	}
	return out, nil
}

func (b *batchedEvalStore) CommitMatches(_ context.Context, matches []monitoring.MatchCommit) ([]string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.matchBatchCalls++
	out := make([]string, len(matches))
	for i, m := range matches {
		b.committed = append(b.committed, m.Evidence)
		b.matched = append(b.matched, m.Intent.SubscriptionVersionID)
		out[i] = monitoring.OutcomeMatched
	}
	return out, nil
}

// When the store implements TargetBatchStore, IntentBatchStore and MatchBatchStore,
// admission reads all related targets in one query, rejected intents complete together,
// and interleaved positive, negative and not_ready decisions across distinct
// Subscriptions each flush in one batch call.
func TestEngineUsesBatchedTargetAndIntentStores(t *testing.T) {
	base, engine, _ := batchScenario(&phraseEvaluator{max: 32, notReady: "wait"}, "strike", "miss-1", "wait", "strike", "miss-2", "wait", "disabled", "missing")
	disabled := base.targets["subv-6"]
	disabled.Enabled = false
	base.targets["subv-6"] = disabled
	store := &batchedEvalStore{fakeEvaluation: base, missing: map[string]bool{"subv-7": true}}
	engine.Store = store

	if progressed, err := engine.Step(context.Background()); !progressed || err != nil {
		t.Fatal(progressed, err)
	}
	// Only the first intent used single Target(); the 7 related intents used one Targets() batch.
	if store.targeted != 1 || store.targetBatchCalls != 1 {
		t.Fatalf("targeted=%d targetBatchCalls=%d, want 1 and 1", store.targeted, store.targetBatchCalls)
	}
	// CompleteIntents ran twice: once for the 2 admission rejections (disabled + missing)
	// and once for the 2 interleaved DecisionNotReady evaluations.
	if store.completeBatchCalls != 2 || len(store.batchCompletions) != 4 {
		t.Fatalf("completeBatchCalls=%d completions=%+v", store.completeBatchCalls, store.batchCompletions)
	}
	gotCompletions := make([]string, len(store.batchCompletions))
	for i, c := range store.batchCompletions {
		gotCompletions[i] = c.Intent.SubscriptionVersionID + ":" + c.Outcome
	}
	if fmt.Sprint(gotCompletions) != "[subv-6:subscription_disabled subv-7:ineligible subv-2:not_ready subv-5:not_ready]" {
		t.Fatalf("batchCompletions=%v", gotCompletions)
	}
	// Interleaved match/no_match across distinct Subscriptions flushed in 1 CommitMatches + 1 CommitNoMatches.
	if store.matchBatchCalls != 1 || store.noMatchBatchCalls != 1 {
		t.Fatalf("matchBatchCalls=%d noMatchBatchCalls=%d, want 1 and 1", store.matchBatchCalls, store.noMatchBatchCalls)
	}
	if got := sorted(store.matched); fmt.Sprint(got) != "[subv-0 subv-3]" {
		t.Fatalf("matched=%v", got)
	}
	if got := sorted(store.negatives); fmt.Sprint(got) != "[subv-1 subv-4]" {
		t.Fatalf("negatives=%v", got)
	}

	// A failed CommitNoMatches retries every intent in that batch with storage_unavailable.
	base2, engine2, _ := batchScenario(&phraseEvaluator{max: 32}, "miss-1", "miss-2")
	store2 := &batchedEvalStore{fakeEvaluation: base2, failNoMatches: true}
	engine2.Store = store2
	if progressed, err := engine2.Step(context.Background()); !progressed || err != nil {
		t.Fatal(progressed, err)
	}
	if store2.noMatchBatchCalls != 1 || fmt.Sprint(store2.retried) != "[storage_unavailable storage_unavailable]" {
		t.Fatalf("failed batch no-match: calls=%d retried=%v", store2.noMatchBatchCalls, store2.retried)
	}

	// Engine.Run wraps e.Store in matchCommitter; verify unwrapping still routes
	// related targets and negative decisions through TargetBatchStore and IntentBatchStore.
	base3, engine3, _ := batchScenario(&phraseEvaluator{max: 32}, "miss-1", "miss-2", "miss-3")
	store3 := &batchedEvalStore{fakeEvaluation: base3}
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	origNoMatch := store3.CommitNoMatches
	doneRun := make(chan struct{})
	wrapper := &cancelOnNoMatchStore{batchedEvalStore: store3, onNoMatch: func(ctx context.Context, intents []monitoring.Intent) ([]string, error) {
		defer cancel()
		return origNoMatch(ctx, intents)
	}}
	engine3.Store = wrapper
	engine3.Workers = 1
	go func() {
		engine3.Run(runCtx)
		close(doneRun)
	}()
	<-doneRun
	if store3.targetBatchCalls != 1 || store3.noMatchBatchCalls != 1 || len(store3.negatives) != 3 {
		t.Fatalf("Engine.Run bypassed batch store through matchCommitter: targetBatchCalls=%d noMatchBatchCalls=%d negatives=%v",
			store3.targetBatchCalls, store3.noMatchBatchCalls, store3.negatives)
	}
}

type cancelOnNoMatchStore struct {
	*batchedEvalStore
	onNoMatch func(context.Context, []monitoring.Intent) ([]string, error)
}

func (c *cancelOnNoMatchStore) CommitNoMatches(ctx context.Context, intents []monitoring.Intent) ([]string, error) {
	return c.onNoMatch(ctx, intents)
}

// overlapStore runs claim before ClaimRelated answers: a failure is the
// claim's error and the fake then leases nothing.
type overlapStore struct {
	*fakeEvaluation
	claim func(context.Context) error
}

func (s *overlapStore) ClaimRelated(ctx context.Context, in monitoring.Intent, ev monitoring.Evaluator, limit int, lease time.Duration) ([]monitoring.Intent, error) {
	if s.claim != nil {
		if err := s.claim(ctx); err != nil {
			return nil, err
		}
	}
	return s.fakeEvaluation.ClaimRelated(ctx, in, ev, limit, lease)
}

// gatedVersions runs read before answering the Article.
type gatedVersions struct {
	parts
	read func(context.Context) error
}

func (g gatedVersions) Article(ctx context.Context, org, corpusID, recordID, versionID string) (monitoring.Article, error) {
	if err := g.read(ctx); err != nil {
		return monitoring.Article{}, err
	}
	return g.parts.Article(ctx, org, corpusID, recordID, versionID)
}

// readStarted waits until the Article read started; a sequential step never
// starts it before claiming related intents.
func readStarted(ctx context.Context, started <-chan struct{}) error {
	select {
	case <-started:
		return nil
	case <-ctx.Done():
		return errors.New("the Article read did not start while claiming related intents")
	}
}

// The Record Version is read while related intents are claimed and admitted.
// A failed or canceled read retries every admitted intent of the group, and
// the read never outlives the step.
func TestEngineReadsTheArticleWhileClaimingRelatedIntents(t *testing.T) {
	errDown := errors.New("content store down")
	for _, tc := range []struct {
		name string
		// read and claim get a channel closed once the Article read started.
		read      func(ctx context.Context, started chan struct{}) error
		claim     func(ctx context.Context, started <-chan struct{}, cancel context.CancelFunc) error
		evaluated int
		retried   string
		completed string
	}{
		{
			name: "claim waits for the read to start",
			read: func(_ context.Context, started chan struct{}) error { close(started); return nil },
			claim: func(ctx context.Context, started <-chan struct{}, _ context.CancelFunc) error {
				return readStarted(ctx, started)
			},
			evaluated: 3, retried: "[]", completed: "[subscription_disabled]",
		},
		{
			name: "failed read retries every admitted intent",
			read: func(_ context.Context, started chan struct{}) error { close(started); return errDown },
			claim: func(ctx context.Context, started <-chan struct{}, _ context.CancelFunc) error {
				return readStarted(ctx, started)
			},
			retried:   "[content_unavailable content_unavailable content_unavailable]",
			completed: "[subscription_disabled]",
		},
		{
			name: "canceled read retries every admitted intent",
			read: func(ctx context.Context, started chan struct{}) error {
				close(started)
				<-ctx.Done()
				return ctx.Err()
			},
			claim: func(ctx context.Context, started <-chan struct{}, cancel context.CancelFunc) error {
				defer cancel()
				return readStarted(ctx, started)
			},
			retried:   "[content_unavailable content_unavailable content_unavailable]",
			completed: "[subscription_disabled]",
		},
		{
			name: "failed claim with a failed read retries the first intent",
			read: func(_ context.Context, started chan struct{}) error { close(started); return errDown },
			claim: func(ctx context.Context, started <-chan struct{}, _ context.CancelFunc) error {
				return errors.Join(readStarted(ctx, started), errDown)
			},
			retried:   "[content_unavailable]",
			completed: "[]",
		},
		{
			name: "failed claim still evaluates the first intent",
			read: func(_ context.Context, started chan struct{}) error { close(started); return nil },
			claim: func(ctx context.Context, started <-chan struct{}, _ context.CancelFunc) error {
				return errors.Join(readStarted(ctx, started), errDown)
			},
			evaluated: 1, retried: "[]", completed: "[]",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evaluator := &phraseEvaluator{max: 32}
			base, engine, _ := batchScenario(evaluator, "strike", "election", "disabled", "strike")
			disabled := base.targets["subv-2"]
			disabled.Enabled = false
			base.targets["subv-2"] = disabled
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			started := make(chan struct{})
			var returned atomic.Bool
			engine.Store = &overlapStore{fakeEvaluation: base, claim: func(ctx context.Context) error { return tc.claim(ctx, started, cancel) }}
			engine.Versions = gatedVersions{parts: parts{{Key: "title", Role: "title", Text: "Harbour strike"}}, read: func(ctx context.Context) error {
				defer returned.Store(true)
				return tc.read(ctx, started)
			}}
			if progressed, _ := engine.Step(ctx); !progressed {
				t.Fatal("step made no progress")
			}
			if !returned.Load() {
				t.Fatal("the Article read outlived the step")
			}
			subscriptions := 0
			for _, call := range evaluator.calls {
				for _, item := range call.Items {
					subscriptions += len(item.Subscriptions)
				}
			}
			if subscriptions != tc.evaluated {
				t.Fatalf("evaluated %d intents, want %d: %+v", subscriptions, tc.evaluated, evaluator.calls)
			}
			if got := fmt.Sprint(base.retried); got != tc.retried {
				t.Fatalf("retried %s, want %s", got, tc.retried)
			}
			if got := fmt.Sprint(base.completed); got != tc.completed {
				t.Fatalf("completed %s, want %s", got, tc.completed)
			}
		})
	}
}

// Equal query vectors share one evaluation whatever their float sign of
// zero, distinct ones (another space, value, length or nil) do not, and the
// batch is the same whatever order the intents were claimed in.
func TestEngineGroupsQueryVectorsByValue(t *testing.T) {
	negZero := float32(math.Copysign(0, -1))
	vectors := []struct {
		text    string
		vectors []monitoring.QueryVector
	}{
		{"strike", []monitoring.QueryVector{{SpaceID: "s1", Vector: []float32{0, 1}}}},
		{"strike", []monitoring.QueryVector{{SpaceID: "s1", Vector: []float32{negZero, 1}}}},
		{"strike", []monitoring.QueryVector{{SpaceID: "s2", Vector: []float32{0, 1}}}},
		{"strike", []monitoring.QueryVector{{SpaceID: "s1", Vector: []float32{1, 0}}}},
		{"strike", []monitoring.QueryVector{{SpaceID: "s1", Vector: []float32{0, 1, 0}}}},
		{"strike", []monitoring.QueryVector{{SpaceID: "s1"}}},
		{"strike", []monitoring.QueryVector{{SpaceID: "s1", Vector: []float32{}}}},
		{"strike", []monitoring.QueryVector{}},
		{"strike", nil},
		{"strike", nil},
		{"election", []monitoring.QueryVector{{SpaceID: "s1", Vector: []float32{0, 1}}}},
	}
	batchFor := func(order []int) []string {
		texts := make([]string, len(order))
		for i, j := range order {
			texts[i] = vectors[j].text
		}
		evaluator := &phraseEvaluator{max: 32}
		store, engine, _ := batchScenario(evaluator, texts...)
		for i, j := range order {
			sv := fmt.Sprintf("subv-%d", i)
			target := store.targets[sv]
			target.QueryVectors = vectors[j].vectors
			// Name the vector, not the claim position, so orders compare.
			target.Subscription.Owner = fmt.Sprintf("v%d", j)
			store.targets[sv] = target
		}
		if progressed, err := engine.Step(context.Background()); !progressed || err != nil {
			t.Fatal(progressed, err)
		}
		if len(evaluator.calls) != 1 {
			t.Fatalf("want one call, got %d", len(evaluator.calls))
		}
		var items []string
		for _, item := range evaluator.calls[0].Items {
			var owners []string
			for _, ref := range item.Subscriptions {
				owners = append(owners, ref.Owner)
			}
			items = append(items, item.ID+":"+fmt.Sprint(item.Expression["text"])+fmt.Sprint(sorted(owners)))
		}
		return items
	}
	forward := make([]int, len(vectors))
	backward := make([]int, len(vectors))
	for i := range vectors {
		forward[i], backward[len(vectors)-1-i] = i, i
	}
	got := batchFor(forward)
	if len(got) != 9 {
		t.Fatalf("want 9 distinct evaluations, got %v", got)
	}
	shared := map[string]bool{}
	for _, item := range got {
		shared[item[strings.Index(item, ":")+1:]] = true
	}
	if !shared["strike[v0 v1]"] || !shared["strike[v8 v9]"] {
		t.Fatalf("equal vectors were not shared: %v", got)
	}
	if again := batchFor(backward); fmt.Sprint(again) != fmt.Sprint(got) {
		t.Fatalf("claim order changed the batch:\n%v\n%v", got, again)
	}
}

// quietLogs discards engine logs for the benchmark so they neither cost time
// nor interleave with its results.
func quietLogs(b *testing.B) {
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	b.Cleanup(func() { slog.SetDefault(previous) })
}

// benchmarkQueryVector is an embedding-sized query vector with realistic values.
func benchmarkQueryVector(seed int) []monitoring.QueryVector {
	v := make([]float32, 768)
	for i := range v {
		v[i] = float32(math.Sin(float64(seed*7919+i))) * 0.12345678
	}
	return []monitoring.QueryVector{{SpaceID: "space-1", Vector: v}}
}

// BenchmarkEngineStepQueryVectors steps one Record Version with 64 due
// Subscriptions carrying 16 distinct 768-dimension query vectors.
func BenchmarkEngineStepQueryVectors(b *testing.B) {
	queries := make([][]monitoring.QueryVector, 16)
	for i := range queries {
		queries[i] = benchmarkQueryVector(i)
	}
	texts := make([]string, 64)
	for i := range texts {
		texts[i] = "strike"
	}
	quietLogs(b)
	b.ReportAllocs()
	for b.Loop() {
		evaluator := &phraseEvaluator{max: 64}
		store, engine, _ := batchScenario(evaluator, texts...)
		for i := range texts {
			sv := fmt.Sprintf("subv-%d", i)
			target := store.targets[sv]
			target.QueryVectors = queries[i%len(queries)]
			store.targets[sv] = target
		}
		if _, err := engine.Step(context.Background()); err != nil || len(evaluator.calls) != 1 || len(evaluator.calls[0].Items) != len(queries) {
			b.Fatal(err, evaluator.calls)
		}
	}
}

// BenchmarkEngineStepSlowReads steps one Record Version whose Article read
// and related claim each take a store round trip.
func BenchmarkEngineStepSlowReads(b *testing.B) {
	const roundTrip = 200 * time.Microsecond
	quietLogs(b)
	b.ReportAllocs()
	for b.Loop() {
		evaluator := &phraseEvaluator{max: 32}
		base, engine, _ := batchScenario(evaluator, "strike", "election", "strike", "election")
		engine.Store = &overlapStore{fakeEvaluation: base, claim: func(context.Context) error { time.Sleep(roundTrip); return nil }}
		engine.Versions = gatedVersions{parts: parts{{Key: "title", Role: "title", Text: "Harbour strike"}}, read: func(context.Context) error { time.Sleep(roundTrip); return nil }}
		if _, err := engine.Step(context.Background()); err != nil || len(evaluator.calls) != 1 {
			b.Fatal(err, evaluator.calls)
		}
	}
}
