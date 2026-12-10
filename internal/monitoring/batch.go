package monitoring

import (
	"context"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
	"go.opentelemetry.io/otel/trace"

	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/The-Vibe-Company/quivr/internal/lifecycle"
	"hash"
	"log/slog"
	"math"
	"sort"
	"sync"
	"time"
)

// VersionReader reads the evaluated Record Version: its canonical text Parts
// and the metadata a rule may test.
type VersionReader interface {
	Article(ctx context.Context, org, corpusID, recordID, versionID string) (Article, error)
}

// Engine runs evaluation with bounded concurrency. Durable state lives in the
// store; a crash loses at most a lease, after which work is reclaimed and
// converges on the same Match identity.
type Engine struct {
	Store      EvaluationStore
	Versions   VersionReader
	Evaluators EvaluatorSet
	Workers    int
	Lease      time.Duration
	Poll       time.Duration
	// Group bounds how many intents of one Record Version and evaluator one
	// step evaluates together: default 64, and at most maxConcurrentCalls
	// times the evaluator's batch size.
	Group int
	// Metrics observes calls per Record Version and evaluations per call; nil ignores them.
	Metrics *EvaluationMetrics
	// Matched observes each committed Match by Organization and evaluator
	// plugin id (THE-798); nil observes nothing.
	Matched func(organization, evaluator string)
}

// EvaluatorKey identifies an installed evaluator implementation.
func EvaluatorKey(e Evaluator) string { return e.PluginID + "@" + e.Version }

const (
	maxExplanation = 4096
	maxPartKeys    = 100
	maxBackoff     = 5 * time.Minute
	defaultGroup   = 64
	// defaultWorkers is used when Engine.Workers is unset (<= 0).
	defaultWorkers = 8
	// maxConcurrentCalls bounds the evaluator calls one step runs at once.
	maxConcurrentCalls = 4
	// splitCallsPerChunk bounds the calls spent isolating a failing
	// evaluation: enough to halve a 256-item chunk down to one item.
	splitCallsPerChunk = 18
)

// Run dispatches and evaluates until ctx ends.
func (e Engine) Run(ctx context.Context) {
	var stop func()
	e.Store, stop = startMatchCommitter(ctx, e.Store)
	defer stop()
	workers, poll := e.Workers, e.Poll
	if workers <= 0 {
		workers = defaultWorkers
	}
	if poll <= 0 {
		poll = 200 * time.Millisecond
	}
	var wg sync.WaitGroup
	wg.Add(workers + 1)
	go func() {
		defer wg.Done()
		e.loop(ctx, poll, func(ctx context.Context) (bool, error) {
			n, err := e.Store.FanOut(ctx)
			return n > 0, err
		}, "evaluation dispatch unavailable")
	}()
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			e.loop(ctx, poll, e.Step, "evaluation worker unavailable")
		}()
	}
	e.report(ctx)
	wg.Wait()
}

func (e Engine) loop(ctx context.Context, poll time.Duration, step func(context.Context) (bool, error), warning string) {
	for ctx.Err() == nil {
		// A step never outlives the lease of the work it claimed.
		work, admitted := lifecycle.Admit(ctx)
		if !admitted {
			return
		}
		attempt, cancel := context.WithTimeout(work, e.lease())
		progressed, err := step(attempt)
		cancel()
		if err != nil && ctx.Err() == nil {
			slog.Warn(warning, "error", boundedError(err))
		}
		if progressed && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
		case <-time.After(poll):
		}
	}
}

// report logs bounded backlog diagnostics periodically.
func (e Engine) report(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		read, cancel := context.WithTimeout(ctx, 5*time.Second)
		b, err := e.Store.Backlog(read)
		cancel()
		if err == nil {
			slog.Info("evaluation backlog", "pending_intents", b.Pending, "erroring_intents", b.Erroring)
		}
	}
}

// pending is one claimed evaluation intent, its pinned target and the index
// of the distinct batch item that decides it.
type pending struct {
	in     Intent
	target Target
	item   int
}

// Step claims and processes due work: one withdrawal intent, or the due
// evaluation intents of one Record Version pinned to one evaluator (up to the
// group bound), decided in batches of distinct evaluations. It returns false
// when no work was due.
func (e Engine) Step(ctx context.Context) (worked bool, stepErr error) {
	in, err := e.Store.Claim(ctx, e.lease())
	if errors.Is(err, ErrNoWork) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if in.VersionID == "" {
		return e.processIntent(ctx, in)
	}
	err = workqueue.Track(ctx, in.Organization, "alert", fmt.Sprintf("%s:%d", in.SubscriptionVersionID, in.Sequence), in.VersionID, func(ctx context.Context) error { var err error; worked, err = e.processIntent(ctx, in); return err })
	return worked, err
}

func (e Engine) processIntent(ctx context.Context, in Intent) (worked bool, stepErr error) {
	ctx = telemetry.Restore(ctx, in.TraceContext)
	ctx, span := telemetry.Start(ctx, "monitoring.evaluate")
	defer func() { telemetry.Fail(span, stepErr); span.End() }()
	if in.Kind == IntentWithdrawal {
		outcome, err := e.Store.CommitWithdrawal(ctx, in)
		if err != nil {
			return true, e.retry(ctx, in, "storage_unavailable")
		}
		slog.InfoContext(ctx, "withdrawal notification committed", "organization", in.Organization, "subscription_id", in.SubscriptionID, "record_id", in.RecordID, "outcome", outcome)
		return true, nil
	}
	first, ok, err := e.admit(ctx, in)
	if !ok {
		return true, err
	}
	key := EvaluatorKey(first.target.Subscription.Evaluator)
	evaluator, installed := e.Evaluators.Evaluator(key)
	if !installed {
		return true, e.retry(ctx, in, "evaluator_unavailable")
	}
	group := []pending{first}
	var article Article
	var articleErr error
	readArticle := func() {
		article, articleErr = e.Versions.Article(ctx, in.Organization, in.CorpusID, in.RecordID, in.VersionID)
	}
	if limit := e.groupLimit(evaluator); limit > 1 {
		// The Record Version is the same whichever related intents are
		// admitted: read it while they are claimed and admitted. The read
		// never outlives this step, even if claiming panics.
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			readArticle()
		}()
		func() {
			defer wg.Wait()
			related, err := e.Store.ClaimRelated(ctx, in, first.target.Subscription.Evaluator, limit-1, e.lease())
			if err != nil {
				// The first intent alone still makes progress.
				slog.WarnContext(ctx, "related evaluation claim unavailable", "error", boundedError(err))
			}
			if len(related) > 0 {
				group = append(group, e.admitRelated(ctx, related, key)...)
			}
		}()
	} else {
		readArticle()
	}
	if articleErr != nil {
		return true, e.retryAll(ctx, group, "content_unavailable")
	}
	items := distinctItems(group)
	if err := loadVectors(ctx, evaluator, e.Versions, in.Organization, in.CorpusID, in.VersionID, &article, items); err != nil {
		return true, e.retryAll(ctx, group, "content_unavailable")
	}
	batch := Batch{Organization: in.Organization, CorpusID: in.CorpusID, RecordID: in.RecordID, VersionID: in.VersionID, Enriched: first.target.Enriched, Article: article, Items: items}
	outcomes, calls := e.evaluate(ctx, evaluator, batch)
	e.Metrics.observeRecordVersion(calls)
	for _, p := range group {
		telemetry.Fail(span, outcomes[p.item].Err)
	}
	return true, e.applyGroup(ctx, group, article.Parts, outcomes)
}

// admitRelated reads targets for all related intents in one batch query when
// the store supports TargetBatchStore, and batch-completes any rejected
// intents when the store supports IntentBatchStore.
func (e Engine) admitRelated(ctx context.Context, related []Intent, key string) []pending {
	targetStore, batched := unwrapEvaluationStore(e.Store).(TargetBatchStore)
	if !batched {
		var admitted []pending
		for _, r := range related {
			p, ok, err := e.admit(ctx, r)
			if err != nil {
				slog.WarnContext(ctx, "evaluation admission unavailable", "error", boundedError(err))
			}
			if !ok {
				continue
			}
			if EvaluatorKey(p.target.Subscription.Evaluator) != key {
				_ = e.retry(ctx, r, "evaluator_unavailable")
				continue
			}
			admitted = append(admitted, p)
		}
		return admitted
	}
	results, err := targetStore.Targets(ctx, related)
	if err != nil || len(results) != len(related) {
		if err != nil {
			slog.WarnContext(ctx, "evaluation admission unavailable", "error", boundedError(err))
		}
		for _, r := range related {
			if retryErr := e.retry(ctx, r, "storage_unavailable"); retryErr != nil {
				slog.WarnContext(ctx, "evaluation admission unavailable", "error", boundedError(retryErr))
			}
		}
		return nil
	}
	var admitted []pending
	var completions []IntentCompletion
	for i, r := range related {
		res := results[i]
		if !res.Found {
			completions = append(completions, IntentCompletion{Intent: r, Outcome: OutcomeIneligible})
			continue
		}
		if outcome, rejected := rejectedOutcome(res.Target); rejected {
			completions = append(completions, IntentCompletion{Intent: r, Outcome: outcome})
			continue
		}
		if EvaluatorKey(res.Target.Subscription.Evaluator) != key {
			_ = e.retry(ctx, r, "evaluator_unavailable")
			continue
		}
		admitted = append(admitted, pending{in: r, target: res.Target})
	}
	if len(completions) > 0 {
		if err := e.completeIntents(ctx, completions); err != nil {
			slog.WarnContext(ctx, "evaluation admission unavailable", "error", boundedError(err))
		}
	}
	return admitted
}

func rejectedOutcome(target Target) (string, bool) {
	if !target.Enabled {
		return OutcomeSubscriptionDisabled, true
	}
	if target.Superseded {
		return OutcomeVersionSuperseded, true
	}
	if target.Decided {
		// Another trigger of the same Version (enrichment after searchable)
		// found the pair already decided: do not ask the evaluator again.
		return OutcomeDuplicate, true
	}
	return "", false
}

func (e Engine) completeIntents(ctx context.Context, items []IntentCompletion) error {
	if len(items) == 0 {
		return nil
	}
	if store, ok := unwrapEvaluationStore(e.Store).(IntentBatchStore); ok {
		return store.CompleteIntents(ctx, items)
	}
	var errs []error
	for _, item := range items {
		if err := e.Store.Complete(ctx, item.Intent, item.Outcome); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// admit reads an intent's target and completes or retries an intent that
// must not be evaluated. ok reports an intent to evaluate.
func (e Engine) admit(ctx context.Context, in Intent) (pending, bool, error) {
	target, err := e.Store.Target(ctx, in)
	if errors.Is(err, ErrNotFound) {
		return pending{}, false, e.Store.Complete(ctx, in, OutcomeIneligible)
	}
	if err != nil {
		return pending{}, false, e.retry(ctx, in, "storage_unavailable")
	}
	if outcome, rejected := rejectedOutcome(target); rejected {
		return pending{}, false, e.Store.Complete(ctx, in, outcome)
	}
	return pending{in: in, target: target}, true, nil
}

func (e Engine) groupLimit(evaluator EvaluationPort) int {
	limit := e.Group
	if limit <= 0 {
		limit = defaultGroup
	}
	return max(1, min(limit, maxConcurrentCalls*max(evaluator.MaxBatch(), 1)))
}

// distinctItems deduplicates the group's (expression, configuration) pairs:
// each distinct pair is evaluated once and its decision fans back out to
// every intent that pins it, whatever its Subscription or owner. Items are
// ordered by their canonical key, so the same group yields the same batch.
func distinctItems(group []pending) []BatchItem {
	type keyed struct {
		key  string
		item BatchItem
	}
	byKey := map[string]int{}
	var distinct []keyed
	keys := make([]string, len(group))
	var vectors queryVectorHasher
	for i, p := range group {
		expression, configuration := p.target.Definition.Expression, p.target.Subscription.Evaluator.Configuration
		if expression == nil {
			expression = map[string]any{}
		}
		if configuration == nil {
			configuration = map[string]any{}
		}
		// encoding/json sorts object keys: equal values have equal keys. The
		// marshaled array is self-delimiting, so the query vector suffix
		// cannot blur two pairs together.
		raw, _ := json.Marshal([]any{expression, configuration})
		keys[i] = string(vectors.appendKey(raw, p.target.QueryVectors))
		ref := SubscriptionRef{SubscriptionID: p.in.SubscriptionID, SubscriptionVersionID: p.in.SubscriptionVersionID, SavedQueryID: p.target.Subscription.SavedQueryID, SavedQueryVersionID: p.target.Subscription.SavedQueryVersionID, Owner: p.target.Subscription.Owner}
		if j, ok := byKey[keys[i]]; ok {
			distinct[j].item.Subscriptions = append(distinct[j].item.Subscriptions, ref)
			continue
		}
		byKey[keys[i]] = len(distinct)
		distinct = append(distinct, keyed{key: keys[i], item: BatchItem{Expression: expression, Configuration: configuration, QueryVectors: p.target.QueryVectors, Subscriptions: []SubscriptionRef{ref}}})
	}
	sort.Slice(distinct, func(a, b int) bool { return distinct[a].key < distinct[b].key })
	items := make([]BatchItem, len(distinct))
	for j := range distinct {
		items[j] = distinct[j].item
		items[j].ID = fmt.Sprintf("e%d", j+1)
		byKey[distinct[j].key] = j
	}
	for i := range group {
		group[i].item = byKey[keys[i]]
	}
	return items
}

// queryVectorHasher keys query vectors by a SHA-256 digest of their space
// ids and float32 bits instead of formatting every float as JSON. Equal
// float32 values have equal bits once -0 is folded into +0.
type queryVectorHasher struct {
	h       hash.Hash
	scratch []byte
}

// appendKey appends 'n' for nil vectors (marshaled as null, so they keep
// sorting after the others) or '[' and the digest of the vectors.
func (q *queryVectorHasher) appendKey(dst []byte, vectors []QueryVector) []byte {
	if vectors == nil {
		return append(dst, 'n')
	}
	if q.h == nil {
		q.h = sha256.New()
	} else {
		q.h.Reset()
	}
	buf := binary.LittleEndian.AppendUint64(q.scratch[:0], uint64(len(vectors)))
	for _, v := range vectors {
		buf = binary.LittleEndian.AppendUint64(buf, uint64(len(v.SpaceID)))
		buf = append(buf, v.SpaceID...)
		// A nil vector marshaled as null, an empty one as [].
		if v.Vector == nil {
			buf = append(buf, 0)
			continue
		}
		buf = append(buf, 1)
		buf = binary.LittleEndian.AppendUint64(buf, uint64(len(v.Vector)))
		for _, f := range v.Vector {
			bits := math.Float32bits(f)
			if bits == 1<<31 { // -0
				bits = 0
			}
			buf = binary.LittleEndian.AppendUint32(buf, bits)
		}
		if len(buf) >= 4096 {
			q.h.Write(buf)
			buf = buf[:0]
		}
	}
	q.h.Write(buf)
	q.scratch = buf[:0]
	return q.h.Sum(append(dst, '['))
}

type VectorReader interface {
	ArticleVectors(context.Context, string, string, string) (*ArticleVectors, error)
}

func itemsNeedVectors(items []BatchItem) bool {
	for _, item := range items {
		if len(item.QueryVectors) > 0 {
			return true
		}
	}
	return false
}

func loadVectors(ctx context.Context, evaluator EvaluationPort, reader VersionReader, org, corpusID, versionID string, article *Article, items []BatchItem) error {
	requester, ok := evaluator.(interface{ WantsVectors() bool })
	if !ok || !requester.WantsVectors() {
		return nil
	}
	needsVectors := itemsNeedVectors(items)
	if !needsVectors {
		// Plugins that declare vectors.parts without vectors.query need article
		// part vectors even when no BatchItem carries QueryVectors.
		if partsOnly, ok := evaluator.(interface{ WantsPartVectorsWithoutQuery() bool }); ok && partsOnly.WantsPartVectorsWithoutQuery() {
			needsVectors = true
		}
	}
	if !needsVectors {
		return nil
	}
	vectors, ok := reader.(VectorReader)
	if !ok {
		return nil
	}
	var err error
	article.Vectors, err = vectors.ArticleVectors(ctx, org, corpusID, versionID)
	return err
}

// evaluate decides every item in chunks of the evaluator's batch size, at
// most maxConcurrentCalls at once. A chunk whose request is too large, or
// whose call fails with a terminal plugin error or an invalid answer, is
// halved until the failing item fails alone, within a bounded number of
// calls per chunk. An unavailable plugin, or a retryable plugin error (a
// backend down), fails the whole chunk: it would fail every half alike. It
// returns one Outcome per item and the number of evaluator calls made.
func (e Engine) evaluate(ctx context.Context, evaluator EvaluationPort, b Batch) ([]Outcome, int) {
	outcomes := make([]Outcome, len(b.Items))
	size := max(evaluator.MaxBatch(), 1)
	var mu sync.Mutex
	calls := 0
	// Splits stop once the step has spent this many calls, so an error that
	// fails every evaluation costs a bounded number of calls per retry.
	budget := splitCallsPerChunk * ((len(b.Items) + size - 1) / size)
	var run func(lo, hi int)
	run = func(lo, hi int) {
		chunk := b
		chunk.Items = b.Items[lo:hi]
		got, err := evaluator.Evaluate(ctx, chunk)
		if err == nil && len(got) != len(chunk.Items) {
			err = fmt.Errorf("%w: %d outcomes for %d evaluations", ErrEvaluationInvalid, len(got), len(chunk.Items))
		}
		// A request refused before sending is not a call.
		if !errors.Is(err, ErrRequestTooLarge) {
			subscriptions := 0
			for _, item := range chunk.Items {
				subscriptions += len(item.Subscriptions)
			}
			mu.Lock()
			calls++
			e.Metrics.observeCall(len(chunk.Items), subscriptions)
			mu.Unlock()
		}
		mu.Lock()
		spent := calls
		mu.Unlock()
		// The protocol reports errors per call, not per evaluation: halve a
		// failed chunk so one evaluation the plugin cannot decide (an error
		// envelope or an invalid answer) keeps only itself pending. A plugin
		// that is unavailable fails every call alike, so it is not split.
		splittable := errors.Is(err, ErrRequestTooLarge) ||
			((errors.Is(err, ErrEvaluation) || errors.Is(err, ErrEvaluationInvalid)) && !errors.Is(err, ErrEvaluationRetryable) && spent < budget)
		if hi-lo > 1 && splittable {
			mid := lo + (hi-lo)/2
			run(lo, mid)
			run(mid, hi)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		for i := lo; i < hi; i++ {
			if err != nil {
				outcomes[i] = Outcome{Err: err}
			} else {
				outcomes[i] = got[i-lo]
			}
		}
	}
	var wg sync.WaitGroup
	slots := make(chan struct{}, maxConcurrentCalls)
	for lo := 0; lo < len(b.Items); lo += size {
		hi := min(lo+size, len(b.Items))
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			run(lo, hi)
		}()
	}
	wg.Wait()
	return outcomes, calls
}

func hasDuplicateSubscriptions(group []pending) bool {
	if len(group) <= 1 {
		return false
	}
	seen := make(map[string]struct{}, len(group))
	for _, p := range group {
		if _, exists := seen[p.in.SubscriptionID]; exists {
			return true
		}
		seen[p.in.SubscriptionID] = struct{}{}
	}
	return false
}

// applyGroup commits decisions in batches when the store supports it. When
// every intent in the group belongs to a distinct Subscription, independent
// positive, negative and not_ready decisions share one batch per TraceContext;
// if two intents share a Subscription, group order is preserved by flushing
// between different decision kinds.
func (e Engine) applyGroup(ctx context.Context, group []pending, parts []Part, outcomes []Outcome) error {
	matchStore, matchBatched := e.Store.(MatchBatchStore)
	intentStore, intentBatched := unwrapEvaluationStore(e.Store).(IntentBatchStore)
	if (matchBatched || intentBatched) && !hasDuplicateSubscriptions(group) {
		return e.applyIndependentGroup(ctx, group, parts, outcomes, matchStore, matchBatched, intentStore, intentBatched)
	}
	return e.applyOrderedGroup(ctx, group, parts, outcomes, matchStore, matchBatched, intentStore, intentBatched)
}

func (e Engine) flushMatches(ctx context.Context, parentTrace string, store MatchBatchStore, matches []MatchCommit) error {
	if len(matches) == 0 {
		return nil
	}
	commitCtx, commitSpan := commitContext(ctx, parentTrace, matches[0].Intent.TraceContext)
	if commitSpan != nil {
		defer commitSpan.End()
	}
	committed, err := store.CommitMatches(commitCtx, matches)
	if commitSpan != nil {
		telemetry.Fail(commitSpan, err)
	}
	if err != nil || len(committed) != len(matches) {
		var errs []error
		for _, match := range matches {
			if retryErr := e.retry(commitCtx, match.Intent, "storage_unavailable"); retryErr != nil {
				errs = append(errs, retryErr)
			}
		}
		return errors.Join(errs...)
	}
	for i, match := range matches {
		e.observeMatch(commitCtx, match.Intent, match.Evidence, committed[i])
	}
	return nil
}

func (e Engine) flushNoMatches(ctx context.Context, parentTrace string, store IntentBatchStore, intents []Intent) error {
	if len(intents) == 0 {
		return nil
	}
	commitCtx, commitSpan := commitContext(ctx, parentTrace, intents[0].TraceContext)
	if commitSpan != nil {
		defer commitSpan.End()
	}
	committed, err := store.CommitNoMatches(commitCtx, intents)
	if commitSpan != nil {
		telemetry.Fail(commitSpan, err)
	}
	if err != nil || len(committed) != len(intents) {
		var errs []error
		for _, in := range intents {
			if retryErr := e.retry(commitCtx, in, "storage_unavailable"); retryErr != nil {
				errs = append(errs, retryErr)
			}
		}
		return errors.Join(errs...)
	}
	for i, in := range intents {
		slog.InfoContext(commitCtx, "evaluation committed", "organization", in.Organization, "subscription_id", in.SubscriptionID, "record_version_id", in.VersionID, "outcome", committed[i])
	}
	return nil
}

func (e Engine) flushCompletions(ctx context.Context, parentTrace string, store IntentBatchStore, items []IntentCompletion) error {
	if len(items) == 0 {
		return nil
	}
	commitCtx, commitSpan := commitContext(ctx, parentTrace, items[0].Intent.TraceContext)
	if commitSpan != nil {
		defer commitSpan.End()
	}
	err := store.CompleteIntents(commitCtx, items)
	if commitSpan != nil {
		telemetry.Fail(commitSpan, err)
	}
	return err
}

func (e Engine) applyIndependentGroup(ctx context.Context, group []pending, parts []Part, outcomes []Outcome, matchStore MatchBatchStore, matchBatched bool, intentStore IntentBatchStore, intentBatched bool) error {
	type bucket struct {
		trace     string
		matches   []MatchCommit
		noMatches []Intent
		notReady  []IntentCompletion
		other     []pending
	}
	byTrace := make(map[string]int, 1)
	var buckets []*bucket
	bucketFor := func(traceCtx string) *bucket {
		if idx, ok := byTrace[traceCtx]; ok {
			return buckets[idx]
		}
		b := &bucket{trace: traceCtx}
		byTrace[traceCtx] = len(buckets)
		buckets = append(buckets, b)
		return b
	}
	for _, p := range group {
		b := bucketFor(p.in.TraceContext)
		result := outcomes[p.item]
		if result.Err == nil {
			switch result.Decision {
			case DecisionMatch:
				if matchBatched {
					evidence := MatchEvidence{Evaluator: p.target.Subscription.Evaluator, Explanation: result.Explanation, PartKeys: result.PartKeys, Details: result.Details}
					if validEvidence(evidence, parts) {
						b.matches = append(b.matches, MatchCommit{Intent: p.in, Evidence: evidence})
						continue
					}
				}
			case DecisionNoMatch:
				if intentBatched {
					b.noMatches = append(b.noMatches, p.in)
					continue
				}
			case DecisionNotReady:
				if intentBatched {
					b.notReady = append(b.notReady, IntentCompletion{Intent: p.in, Outcome: OutcomeNotReady})
					continue
				}
			}
		}
		b.other = append(b.other, p)
	}
	parentTrace := group[0].in.TraceContext
	var errs []error
	for _, b := range buckets {
		if err := e.flushCompletions(ctx, parentTrace, intentStore, b.notReady); err != nil {
			errs = append(errs, err)
		}
		if err := e.flushNoMatches(ctx, parentTrace, intentStore, b.noMatches); err != nil {
			errs = append(errs, err)
		}
		if err := e.flushMatches(ctx, parentTrace, matchStore, b.matches); err != nil {
			errs = append(errs, err)
		}
		for _, p := range b.other {
			commitCtx, commitSpan := commitContext(ctx, parentTrace, p.in.TraceContext)
			err := e.apply(commitCtx, p, parts, outcomes[p.item])
			if commitSpan != nil {
				telemetry.Fail(commitSpan, err)
				commitSpan.End()
			}
			if err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func (e Engine) applyOrderedGroup(ctx context.Context, group []pending, parts []Part, outcomes []Outcome, matchStore MatchBatchStore, matchBatched bool, intentStore IntentBatchStore, intentBatched bool) error {
	parentTrace := group[0].in.TraceContext
	var matches []MatchCommit
	var noMatches []Intent
	var notReady []IntentCompletion
	var errs []error
	flushAll := func() {
		if err := e.flushMatches(ctx, parentTrace, matchStore, matches); err != nil {
			errs = append(errs, err)
		}
		matches = nil
		if err := e.flushNoMatches(ctx, parentTrace, intentStore, noMatches); err != nil {
			errs = append(errs, err)
		}
		noMatches = nil
		if err := e.flushCompletions(ctx, parentTrace, intentStore, notReady); err != nil {
			errs = append(errs, err)
		}
		notReady = nil
	}
	for _, p := range group {
		result := outcomes[p.item]
		if result.Err == nil {
			switch result.Decision {
			case DecisionMatch:
				if matchBatched {
					evidence := MatchEvidence{Evaluator: p.target.Subscription.Evaluator, Explanation: result.Explanation, PartKeys: result.PartKeys, Details: result.Details}
					if validEvidence(evidence, parts) {
						if len(noMatches) > 0 || len(notReady) > 0 || (len(matches) > 0 && matches[0].Intent.TraceContext != p.in.TraceContext) {
							flushAll()
						}
						matches = append(matches, MatchCommit{Intent: p.in, Evidence: evidence})
						continue
					}
				}
			case DecisionNoMatch:
				if intentBatched {
					if len(matches) > 0 || len(notReady) > 0 || (len(noMatches) > 0 && noMatches[0].TraceContext != p.in.TraceContext) {
						flushAll()
					}
					noMatches = append(noMatches, p.in)
					continue
				}
			case DecisionNotReady:
				if intentBatched {
					if len(matches) > 0 || len(noMatches) > 0 || (len(notReady) > 0 && notReady[0].Intent.TraceContext != p.in.TraceContext) {
						flushAll()
					}
					notReady = append(notReady, IntentCompletion{Intent: p.in, Outcome: OutcomeNotReady})
					continue
				}
			}
		}
		flushAll()
		commitCtx, commitSpan := commitContext(ctx, parentTrace, p.in.TraceContext)
		err := e.apply(commitCtx, p, parts, result)
		if commitSpan != nil {
			telemetry.Fail(commitSpan, err)
			commitSpan.End()
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	flushAll()
	return errors.Join(errs...)
}

// apply commits one intent's decision exactly as a single evaluation would:
// errors retry and never become negative, and a Match stays unique per
// Subscription Version and Record Version.
func (e Engine) apply(ctx context.Context, p pending, parts []Part, result Outcome) error {
	in := p.in
	if result.Err != nil {
		return e.retry(ctx, in, errorCode(result.Err))
	}
	switch result.Decision {
	case DecisionNoMatch:
		outcome, err := e.Store.CommitNoMatch(ctx, in)
		if err != nil {
			return e.retry(ctx, in, "storage_unavailable")
		}
		slog.InfoContext(ctx, "evaluation committed", "organization", in.Organization, "subscription_id", in.SubscriptionID, "record_version_id", in.VersionID, "outcome", outcome)
		return nil
	case DecisionNotReady:
		// A later trigger (for example enrichment) creates a new intent.
		return e.Store.Complete(ctx, in, OutcomeNotReady)
	case DecisionMatch:
	default:
		return e.retry(ctx, in, "evaluation_invalid")
	}
	evidence := MatchEvidence{Evaluator: p.target.Subscription.Evaluator, Explanation: result.Explanation, PartKeys: result.PartKeys, Details: result.Details}
	if !validEvidence(evidence, parts) {
		return e.retry(ctx, in, "evaluation_invalid")
	}
	outcome, err := e.Store.CommitMatch(ctx, in, evidence)
	if err != nil {
		return e.retry(ctx, in, "storage_unavailable")
	}
	e.observeMatch(ctx, in, evidence, outcome)
	return nil
}

func (e Engine) observeMatch(ctx context.Context, in Intent, evidence MatchEvidence, outcome string) {
	if outcome == OutcomeMatched && e.Matched != nil {
		e.Matched(in.Organization, evidence.Evaluator.PluginID)
	}
	slog.InfoContext(ctx, "evaluation committed", "organization", in.Organization, "subscription_id", in.SubscriptionID, "record_version_id", in.VersionID, "outcome", outcome)
}

// errorCode is the bounded retry code of an evaluation error.
func errorCode(err error) string {
	switch {
	case errors.Is(err, ErrEvaluatorUnavailable):
		return "evaluator_unavailable"
	case errors.Is(err, ErrEvaluatorConfiguration):
		return "evaluator_configuration_invalid"
	case errors.Is(err, ErrEvaluationInvalid):
		return "evaluation_invalid"
	case errors.Is(err, ErrRequestTooLarge):
		return "evaluation_request_too_large"
	default:
		return "evaluator_error"
	}
}

func (e Engine) retryAll(ctx context.Context, group []pending, code string) error {
	var errs []error
	for _, p := range group {
		if err := e.retry(ctx, p.in, code); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Commits with another durable parent link back to their shared evaluation.
func commitContext(ctx context.Context, parent, stored string) (context.Context, trace.Span) {
	if stored == parent {
		return ctx, nil
	}
	return telemetry.Start(telemetry.Restore(ctx, stored), "monitoring.commit", trace.WithLinks(trace.Link{SpanContext: trace.SpanContextFromContext(ctx)}))
}
