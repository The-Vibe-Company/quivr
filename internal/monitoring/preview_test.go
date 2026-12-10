package monitoring_test

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/monitoring"
	"github.com/The-Vibe-Company/quivr/internal/plugins/devhost/fakeplugin"
)

// recentRecords lists articles newest first; each one's text is its record id.
type recentRecords struct {
	ids []string
	// asked records the Corpora and limit of the last listing.
	corpora []string
	limit   int
}

func (r *recentRecords) Recent(_ context.Context, _ string, corpora []string, _ time.Time, limit int) ([]monitoring.RecentVersion, error) {
	r.corpora, r.limit = corpora, limit
	var out []monitoring.RecentVersion
	for i, id := range r.ids {
		if i == limit {
			break
		}
		out = append(out, monitoring.RecentVersion{CorpusID: "corpus_a", RecordID: id, VersionID: "v_" + id, AcceptedAt: time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC).Add(-time.Duration(i) * time.Hour)})
	}
	return out, nil
}

type articleText struct{}

func (articleText) Article(_ context.Context, _, _, recordID, _ string) (monitoring.Article, error) {
	return monitoring.Article{Parts: []monitoring.Part{{Key: "body", Role: "body", Text: recordID}}}, nil
}

// blocking decides like the fixture, except that it answers nothing for a
// Record whose text says "slow" until the preview's budget runs out.
type blocking struct{ fakeplugin.Fixture }

func (b blocking) Evaluate(ctx context.Context, batch monitoring.Batch) ([]monitoring.Outcome, error) {
	if batch.Article.Parts[0].Text == "slow" {
		<-ctx.Done()
		return nil, fmt.Errorf("%w: %v", monitoring.ErrEvaluatorUnavailable, ctx.Err())
	}
	return b.Fixture.Evaluate(ctx, batch)
}

// sent records the batches a preview sends.
type sent struct {
	fakeplugin.Fixture
	batches chan monitoring.Batch
}

func (s sent) Evaluate(ctx context.Context, batch monitoring.Batch) ([]monitoring.Outcome, error) {
	s.batches <- batch
	return s.Fixture.Evaluate(ctx, batch)
}

func previewService(ids ...string) (monitoring.Service, *memoryStore, *recentRecords) {
	s, store := service()
	recent := &recentRecords{ids: ids}
	s.Recent, s.Versions = recent, articleText{}
	s.Evaluators.(monitoring.Evaluators)["test.blocking@1"] = blocking{}
	return s, store, recent
}

func decisions(d map[string]any) monitoring.Evaluator {
	e := fixture()
	e.Configuration = map[string]any{"decisions": d}
	return e
}

func inline(corpora ...string) *monitoring.Definition {
	d := query("preview", corpora...).Definition
	return &d
}

// A preview judges the newest Records with the proposed pair, as a
// Subscription would, and reports what it would have matched; it reaches no
// store command, so nothing is saved and nothing can be delivered.
func TestPreviewJudgesRecentRecordsAndWritesNothing(t *testing.T) {
	ctx := context.Background()
	s, store, recent := previewService("strike-new", "calm", "wait", "strike-old")
	got, err := s.Preview(ctx, writer, monitoring.PreviewInput{Definition: inline("corpus_a"),
		Evaluator: decisions(map[string]any{"strike": "match", "wait": "not_ready"})})
	if err != nil {
		t.Fatal(err)
	}
	if recent.limit != monitoring.DefaultPreviewRecords || len(recent.corpora) != 1 || recent.corpora[0] != "corpus_a" {
		t.Fatalf("a preview without limit lists %d Records of the Saved Query's Corpora, got %d of %v", monitoring.DefaultPreviewRecords, recent.limit, recent.corpora)
	}
	if got.Evaluated != 4 || got.NotReady != 1 || !got.Complete || len(got.Matches) != 2 ||
		got.Matches[0].RecordID != "strike-new" || got.Matches[1].RecordID != "strike-old" || !got.Oldest.Equal(time.Date(2026, 9, 30, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("want strike-new and strike-old matched, newest first, of 4 decided Records: %+v", got)
	}
	if ev := got.Matches[0].Evidence; ev.Evaluator.PluginID != fakeplugin.FixtureEvaluator || ev.Explanation == "" || len(ev.PartKeys) != 1 {
		t.Fatalf("a previewed match carries the evidence a Match would: %+v", ev)
	}
	if len(store.writes) != 0 || len(store.created) != 0 {
		t.Fatalf("a preview must write nothing, got writes %v and creations %v", store.writes, store.created)
	}

	// An existing Saved Query Version previews the same way, and the limit is capped.
	q, err := s.CreateSavedQuery(ctx, writer, query("existing", "corpus_a"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Preview(ctx, writer, monitoring.PreviewInput{SavedQueryID: q.ID, SavedQueryVersionID: q.Current.VersionID, Evaluator: fixture(), Limit: 500}); err != nil {
		t.Fatal(err)
	}
	if recent.limit != monitoring.MaxPreviewRecords {
		t.Fatalf("a preview judges at most %d Records, listed %d", monitoring.MaxPreviewRecords, recent.limit)
	}
}

// Each evaluation carries one synthetic Subscription reference, so the
// plugin sees a preview, never a real Subscription.
func TestPreviewSendsASyntheticSubscription(t *testing.T) {
	s, _, _ := previewService("only")
	batches := make(chan monitoring.Batch, 1)
	s.Evaluators.(monitoring.Evaluators)["test.sent@1"] = sent{batches: batches}
	evaluator := monitoring.Evaluator{PluginID: "test.sent", Version: "1", Configuration: map[string]any{}}
	if _, err := s.Preview(context.Background(), writer, monitoring.PreviewInput{Definition: inline("corpus_a"), Evaluator: evaluator}); err != nil {
		t.Fatal(err)
	}
	b := <-batches
	ref := b.Items[0].Subscriptions
	if len(b.Items) != 1 || len(ref) != 1 || ref[0].SubscriptionID != monitoring.PreviewID || ref[0].SavedQueryID != monitoring.PreviewID || b.Items[0].Expression["fixture"] != "match" {
		t.Fatalf("want one evaluation of the proposed expression for the synthetic preview Subscription, got %+v", b.Items)
	}
}

// A preview validates the proposed pair as a Subscription creation does.
func TestPreviewRefusesWhatASubscriptionWould(t *testing.T) {
	ctx := context.Background()
	s, _, _ := previewService("a")
	both := inline("corpus_a")
	for name, tc := range map[string]struct {
		scope corpus.Scope
		in    monitoring.PreviewInput
		want  error
	}{
		"read-only key":        {reader, monitoring.PreviewInput{Definition: inline("corpus_a"), Evaluator: fixture()}, monitoring.ErrForbidden},
		"Corpus not granted":   {narrow, monitoring.PreviewInput{Definition: inline("corpus_b"), Evaluator: fixture()}, monitoring.ErrForbidden},
		"no Saved Query":       {writer, monitoring.PreviewInput{Evaluator: fixture()}, monitoring.ErrUnknownSavedQuery},
		"two Saved Queries":    {writer, monitoring.PreviewInput{Definition: both, SavedQueryID: "sq", SavedQueryVersionID: "v", Evaluator: fixture()}, monitoring.ErrUnknownSavedQuery},
		"unknown Saved Query":  {writer, monitoring.PreviewInput{SavedQueryID: "sq", SavedQueryVersionID: "v", Evaluator: fixture()}, monitoring.ErrUnknownSavedQuery},
		"evaluator not pinned": {writer, monitoring.PreviewInput{Definition: inline("corpus_a"), Evaluator: monitoring.Evaluator{PluginID: "acme.other", Version: "1"}}, monitoring.ErrUnsupportedEvaluator},
		"expression refused by the plugin schema": {writer, monitoring.PreviewInput{Definition: inline("corpus_a"),
			Evaluator: monitoring.Evaluator{PluginID: "acme.alerts", Version: "0.1.0"}}, monitoring.ErrInvalidExpression},
	} {
		if _, err := s.Preview(ctx, tc.scope, tc.in); !errors.Is(err, tc.want) {
			t.Errorf("%s: want %v, got %v", name, tc.want, err)
		}
	}
}

// An evaluator error fails the whole preview, never a partial "no match";
// Records still undecided when the time budget runs out are left out.
func TestPreviewFailuresAndBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		s, _, _ := previewService("strike", "slow", "boom")
		s.PreviewBudget = 100 * time.Millisecond
		if _, err := s.Preview(ctx, writer, monitoring.PreviewInput{Definition: inline("corpus_a"), Evaluator: decisions(map[string]any{"boom": "error"})}); !errors.Is(err, monitoring.ErrPreviewFailed) {
			t.Fatalf("an evaluation the plugin cannot decide fails the preview with evaluator_error, got %v", err)
		}
		unavailable := monitoring.Evaluator{PluginID: "acme.alerts", Version: "0.1.0", Configuration: map[string]any{}}
		withText := inline("corpus_a")
		withText.Expression = map[string]any{"text": "x"}
		if _, err := s.Preview(ctx, writer, monitoring.PreviewInput{Definition: withText, Evaluator: unavailable}); !errors.Is(err, monitoring.ErrPreviewUnavailable) {
			t.Fatalf("an unreachable evaluator fails the preview with evaluator_unavailable, got %v", err)
		}
		slow := monitoring.Evaluator{PluginID: "test.blocking", Version: "1", Configuration: map[string]any{"decisions": map[string]any{"strike": "match"}}}
		failure := monitoring.Evaluator{PluginID: "test.blocking", Version: "1", Configuration: map[string]any{"decisions": map[string]any{"boom": "error"}}}
		if _, err := s.Preview(ctx, writer, monitoring.PreviewInput{Definition: inline("corpus_a"), Evaluator: failure}); !errors.Is(err, monitoring.ErrPreviewFailed) {
			t.Fatalf("an early evaluator failure must survive another evaluation exhausting the budget, got %v", err)
		}
		// The default service budget must leave time to answer within the HTTP
		// request's five-second deadline. Fake time exercises that ordering.
		s.PreviewBudget = 0
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		got, err := s.Preview(ctx, writer, monitoring.PreviewInput{Definition: inline("corpus_a"), Evaluator: slow})
		if err != nil || ctx.Err() != nil || got.Complete || got.Evaluated != 2 || len(got.Matches) != 1 || got.Matches[0].RecordID != "strike" {
			t.Fatalf("want the two Records decided in time, strike matched, and complete false; got %+v, %v", got, err)
		}
	})
}

type blockedRecent struct{}

func (blockedRecent) Recent(ctx context.Context, _ string, _ []string, _ time.Time, _ int) ([]monitoring.RecentVersion, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// Preparation uses the same service budget as evaluation, rather than
// spending the entire caller deadline before the evaluator budget starts.
func TestPreviewPreparationSharesBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, _ := previewService()
		s.Recent = blockedRecent{}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := s.Preview(ctx, writer, monitoring.PreviewInput{Definition: inline("corpus_a"), Evaluator: fixture()})
		if !errors.Is(err, monitoring.ErrPreviewTimeout) || ctx.Err() != nil {
			t.Fatalf("preparation must report its timeout before the caller deadline, got %v, caller %v", err, ctx.Err())
		}
		s, _, _ = previewService()
		ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err = s.Preview(ctx, writer, monitoring.PreviewInput{}, func(ctx context.Context) (monitoring.PreviewInput, error) {
			<-ctx.Done()
			return monitoring.PreviewInput{}, ctx.Err()
		})
		if !errors.Is(err, monitoring.ErrPreviewTimeout) || ctx.Err() != nil {
			t.Fatalf("input preparation must share the budget, got %v, caller %v", err, ctx.Err())
		}
	})
}

type countingArticles struct {
	calls atomic.Int64
}

func (a *countingArticles) Article(ctx context.Context, _, _, recordID, _ string) (monitoring.Article, error) {
	a.calls.Add(1)
	if err := ctx.Err(); err != nil {
		return monitoring.Article{}, err
	}
	return monitoring.Article{Parts: []monitoring.Part{{Key: "body", Role: "body", Text: recordID}}}, nil
}

// scriptedEvaluator controls per-record behavior for concurrency, cancellation,
// and benchmark measurements without depending on wall-clock sleeps in tests.
type scriptedEvaluator struct {
	fakeplugin.Fixture
	inFlight    atomic.Int64
	maxInFlight atomic.Int64
	started     atomic.Int64
	completed   atomic.Int64
	cancelled   atomic.Int64
	fn          func(ctx context.Context, batch monitoring.Batch) ([]monitoring.Outcome, error)
}

func (e *scriptedEvaluator) Evaluate(ctx context.Context, batch monitoring.Batch) ([]monitoring.Outcome, error) {
	e.started.Add(1)
	cur := e.inFlight.Add(1)
	for {
		prev := e.maxInFlight.Load()
		if cur <= prev || e.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer e.inFlight.Add(-1)

	out, err := e.fn(ctx, batch)
	if err != nil {
		if ctx.Err() != nil {
			e.cancelled.Add(1)
		}
		return nil, err
	}
	e.completed.Add(1)
	return out, nil
}

func previewRecordIDs(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("rec-%02d", i)
	}
	return ids
}

// A fatal evaluator error cancels in-flight sibling evaluations immediately,
// stops queued Records from starting, and returns the fatal error even when
// earlier-indexed siblings were cancelled by it.
func TestPreviewCancelsSiblingsOnFirstError(t *testing.T) {
	for _, tc := range []struct {
		name      string
		failErr   error
		wantErr   error
		failIndex int
	}{
		{name: "evaluator error at index 4 cancels earlier and later siblings", failErr: monitoring.ErrEvaluation, wantErr: monitoring.ErrPreviewFailed, failIndex: 4},
		{name: "evaluator unavailable at index 0 cancels siblings", failErr: monitoring.ErrEvaluatorUnavailable, wantErr: monitoring.ErrPreviewUnavailable, failIndex: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ids := previewRecordIDs(monitoring.MaxPreviewRecords)
				failID := ids[tc.failIndex]
				s, _, _ := previewService(ids...)
				articles := &countingArticles{}
				s.Versions = articles
				s.PreviewBudget = 4 * time.Second

				eval := &scriptedEvaluator{
					fn: func(ctx context.Context, batch monitoring.Batch) ([]monitoring.Outcome, error) {
						if batch.RecordID == failID {
							return nil, tc.failErr
						}
						<-ctx.Done()
						return nil, fmt.Errorf("%w: %v", monitoring.ErrEvaluatorUnavailable, ctx.Err())
					},
				}
				s.Evaluators.(monitoring.Evaluators)["test.scripted@1"] = eval

				start := time.Now()
				_, err := s.Preview(context.Background(), writer, monitoring.PreviewInput{
					Definition: inline("corpus_a"),
					Evaluator:  monitoring.Evaluator{PluginID: "test.scripted", Version: "1", Configuration: map[string]any{}},
					Limit:      monitoring.MaxPreviewRecords,
				})
				elapsed := time.Since(start)
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("want %v, got %v", tc.wantErr, err)
				}
				if elapsed != 0 {
					t.Fatalf("siblings must cancel immediately without waiting for budget, elapsed %v", elapsed)
				}
				const maxWorkers = 8
				if started := eval.started.Load(); started > maxWorkers {
					t.Fatalf("want at most %d started evaluator calls after immediate error, got %d", maxWorkers, started)
				}
				if readCalls := articles.calls.Load(); readCalls > maxWorkers {
					t.Fatalf("want at most %d article reads after immediate error, got %d", maxWorkers, readCalls)
				}
				if eval.inFlight.Load() != 0 {
					t.Fatalf("leaked in-flight evaluator calls: %d", eval.inFlight.Load())
				}
				if got, want := eval.cancelled.Load(), eval.started.Load()-1; got != want {
					t.Fatalf("every started sibling must observe cancellation: cancelled %d, started siblings %d", got, want)
				}
			})
		})
	}
}

// Concurrent preview evaluations stay bounded to the worker pool size and
// produce Matches in deterministic newest-first order regardless of completion order.
func TestPreviewBoundsConcurrencyAndPreservesOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ids := previewRecordIDs(monitoring.MaxPreviewRecords)
		s, _, _ := previewService(ids...)
		s.PreviewBudget = 10 * time.Second

		delayByID := make(map[string]time.Duration, len(ids))
		decisionByID := make(map[string]monitoring.Decision, len(ids))
		var wantMatches []string
		wantNotReady := 0
		for i, id := range ids {
			// Finish older Records before newer ones to expose ordering bugs.
			delayByID[id] = time.Duration(len(ids)-i) * time.Millisecond
			switch i % 3 {
			case 0:
				decisionByID[id] = monitoring.DecisionMatch
				wantMatches = append(wantMatches, id)
			case 1:
				decisionByID[id] = monitoring.DecisionNotReady
				wantNotReady++
			default:
				decisionByID[id] = monitoring.DecisionNoMatch
			}
		}

		eval := &scriptedEvaluator{
			fn: func(ctx context.Context, batch monitoring.Batch) ([]monitoring.Outcome, error) {
				timer := time.NewTimer(delayByID[batch.RecordID])
				defer timer.Stop()
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-timer.C:
				}
				d := decisionByID[batch.RecordID]
				ev := monitoring.Evaluation{Decision: d}
				if d == monitoring.DecisionMatch {
					ev.Explanation = "matched " + batch.RecordID
					ev.PartKeys = []string{"body"}
				}
				return []monitoring.Outcome{{Evaluation: ev}}, nil
			},
		}
		s.Evaluators.(monitoring.Evaluators)["test.scripted@1"] = eval

		got, err := s.Preview(context.Background(), writer, monitoring.PreviewInput{
			Definition: inline("corpus_a"),
			Evaluator:  monitoring.Evaluator{PluginID: "test.scripted", Version: "1", Configuration: map[string]any{}},
			Limit:      monitoring.MaxPreviewRecords,
		})
		if err != nil {
			t.Fatal(err)
		}
		const maxWorkers = 8
		if peak := eval.maxInFlight.Load(); peak < 2 || peak > maxWorkers {
			t.Fatalf("want peak concurrency in [2, %d], got %d", maxWorkers, peak)
		}
		if !got.Complete || got.Evaluated != len(ids) || got.NotReady != wantNotReady {
			t.Fatalf("want complete=true evaluated=%d not_ready=%d, got %+v", len(ids), wantNotReady, got)
		}
		if len(got.Matches) != len(wantMatches) {
			t.Fatalf("want %d matches, got %d", len(wantMatches), len(got.Matches))
		}
		for i, wantID := range wantMatches {
			if got.Matches[i].RecordID != wantID {
				t.Fatalf("match[%d]: want %s (newest first), got %s", i, wantID, got.Matches[i].RecordID)
			}
		}
	})
}

// Budget exhaustion returns decided Records as a partial result without
// dispatching queued Records after the deadline, while caller cancellation
// or a shorter caller deadline still fails the preview immediately.
func TestPreviewBudgetPartialResultAndCallerCancel(t *testing.T) {
	t.Run("budget expiry returns partial ordered result", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ids := previewRecordIDs(20)
			s, _, _ := previewService(ids...)
			articles := &countingArticles{}
			s.Versions = articles
			s.PreviewBudget = 100 * time.Millisecond

			eval := &scriptedEvaluator{
				fn: func(ctx context.Context, batch monitoring.Batch) ([]monitoring.Outcome, error) {
					// First 4 Records finish quickly; remaining Records wait for budget expiry.
					switch batch.RecordID {
					case "rec-00", "rec-02":
						return []monitoring.Outcome{{Evaluation: monitoring.Evaluation{
							Decision: monitoring.DecisionMatch, Explanation: "ok", PartKeys: []string{"body"},
						}}}, nil
					case "rec-01":
						return []monitoring.Outcome{{Evaluation: monitoring.Evaluation{Decision: monitoring.DecisionNotReady}}}, nil
					case "rec-03":
						return []monitoring.Outcome{{Evaluation: monitoring.Evaluation{Decision: monitoring.DecisionNoMatch}}}, nil
					default:
						<-ctx.Done()
						return nil, fmt.Errorf("%w: %v", monitoring.ErrEvaluatorUnavailable, ctx.Err())
					}
				},
			}
			s.Evaluators.(monitoring.Evaluators)["test.scripted@1"] = eval

			parentCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			got, err := s.Preview(parentCtx, writer, monitoring.PreviewInput{
				Definition: inline("corpus_a"),
				Evaluator:  monitoring.Evaluator{PluginID: "test.scripted", Version: "1", Configuration: map[string]any{}},
				Limit:      20,
			})
			if err != nil {
				t.Fatalf("budget exhaustion must return partial result, got err %v", err)
			}
			if got.Complete || got.Evaluated != 4 || got.NotReady != 1 || len(got.Matches) != 2 ||
				got.Matches[0].RecordID != "rec-00" || got.Matches[1].RecordID != "rec-02" {
				t.Fatalf("unexpected partial preview result: %+v", got)
			}
			if started := eval.started.Load(); started > 12 {
				t.Fatalf("queued Records should not start after budget expiry: started %d of 20", started)
			}
		})
	})

	t.Run("caller cancellation aborts siblings immediately", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ids := previewRecordIDs(monitoring.MaxPreviewRecords)
			s, _, _ := previewService(ids...)
			s.PreviewBudget = 4 * time.Second

			started := make(chan struct{}, monitoring.MaxPreviewRecords)
			eval := &scriptedEvaluator{
				fn: func(ctx context.Context, batch monitoring.Batch) ([]monitoring.Outcome, error) {
					started <- struct{}{}
					<-ctx.Done()
					return nil, ctx.Err()
				},
			}
			s.Evaluators.(monitoring.Evaluators)["test.scripted@1"] = eval

			parentCtx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() {
				_, err := s.Preview(parentCtx, writer, monitoring.PreviewInput{
					Definition: inline("corpus_a"),
					Evaluator:  monitoring.Evaluator{PluginID: "test.scripted", Version: "1", Configuration: map[string]any{}},
					Limit:      monitoring.MaxPreviewRecords,
				})
				done <- err
			}()
			<-started
			cancel()
			err := <-done
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("want context.Canceled, got %v", err)
			}
			if eval.started.Load() > 8 {
				t.Fatalf("want at most 8 started calls on caller cancel, got %d", eval.started.Load())
			}
		})
	})

	t.Run("caller deadline shorter than budget returns ErrPreviewTimeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ids := previewRecordIDs(10)
			s, _, _ := previewService(ids...)
			s.PreviewBudget = 4 * time.Second

			eval := &scriptedEvaluator{
				fn: func(ctx context.Context, batch monitoring.Batch) ([]monitoring.Outcome, error) {
					<-ctx.Done()
					return nil, ctx.Err()
				},
			}
			s.Evaluators.(monitoring.Evaluators)["test.scripted@1"] = eval

			parentCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			start := time.Now()
			_, err := s.Preview(parentCtx, writer, monitoring.PreviewInput{
				Definition: inline("corpus_a"),
				Evaluator:  monitoring.Evaluator{PluginID: "test.scripted", Version: "1", Configuration: map[string]any{}},
				Limit:      10,
			})
			if !errors.Is(err, monitoring.ErrPreviewTimeout) {
				t.Fatalf("want ErrPreviewTimeout, got %v", err)
			}
			if elapsed := time.Since(start); elapsed != 50*time.Millisecond {
				t.Fatalf("want timeout at caller deadline 50ms, got %v", elapsed)
			}
		})
	})
}

func BenchmarkPreview(b *testing.B) {
	b.Run("ErrorOnFirstRecord_50Records", func(b *testing.B) {
		ids := previewRecordIDs(monitoring.MaxPreviewRecords)
		s, _, _ := previewService(ids...)
		articles := &countingArticles{}
		s.Versions = articles
		s.PreviewBudget = 4 * time.Second

		eval := &scriptedEvaluator{
			fn: func(ctx context.Context, batch monitoring.Batch) ([]monitoring.Outcome, error) {
				if batch.RecordID == "rec-00" {
					return nil, monitoring.ErrEvaluation
				}
				timer := time.NewTimer(1 * time.Millisecond)
				defer timer.Stop()
				select {
				case <-ctx.Done():
					return nil, fmt.Errorf("%w: %v", monitoring.ErrEvaluatorUnavailable, ctx.Err())
				case <-timer.C:
				}
				return []monitoring.Outcome{{Evaluation: monitoring.Evaluation{
					Decision: monitoring.DecisionMatch, Explanation: "match", PartKeys: []string{"body"},
				}}}, nil
			},
		}
		s.Evaluators.(monitoring.Evaluators)["test.scripted@1"] = eval

		in := monitoring.PreviewInput{
			Definition: inline("corpus_a"),
			Evaluator:  monitoring.Evaluator{PluginID: "test.scripted", Version: "1", Configuration: map[string]any{}},
			Limit:      monitoring.MaxPreviewRecords,
		}
		ctx := context.Background()

		b.ResetTimer()
		for range b.N {
			_, err := s.Preview(ctx, writer, in)
			if !errors.Is(err, monitoring.ErrPreviewFailed) {
				b.Fatalf("want ErrPreviewFailed, got %v", err)
			}
		}
		b.StopTimer()

		n := float64(b.N)
		b.ReportMetric(float64(eval.started.Load())/n, "eval-calls/op")
		b.ReportMetric(float64(eval.completed.Load())/n, "wasted-completed/op")
		b.ReportMetric(float64(articles.calls.Load())/n, "article-reads/op")
	})

	b.Run("Success_50Records", func(b *testing.B) {
		ids := previewRecordIDs(monitoring.MaxPreviewRecords)
		s, _, _ := previewService(ids...)
		articles := &countingArticles{}
		s.Versions = articles
		s.PreviewBudget = 4 * time.Second

		eval := &scriptedEvaluator{
			fn: func(ctx context.Context, batch monitoring.Batch) ([]monitoring.Outcome, error) {
				return []monitoring.Outcome{{Evaluation: monitoring.Evaluation{
					Decision: monitoring.DecisionMatch, Explanation: "match", PartKeys: []string{"body"},
				}}}, nil
			},
		}
		s.Evaluators.(monitoring.Evaluators)["test.scripted@1"] = eval

		in := monitoring.PreviewInput{
			Definition: inline("corpus_a"),
			Evaluator:  monitoring.Evaluator{PluginID: "test.scripted", Version: "1", Configuration: map[string]any{}},
			Limit:      monitoring.MaxPreviewRecords,
		}
		ctx := context.Background()

		b.ResetTimer()
		for range b.N {
			res, err := s.Preview(ctx, writer, in)
			if err != nil || !res.Complete || res.Evaluated != monitoring.MaxPreviewRecords {
				b.Fatalf("unexpected result: %+v, err=%v", res, err)
			}
		}
		b.StopTimer()

		n := float64(b.N)
		b.ReportMetric(float64(eval.started.Load())/n, "eval-calls/op")
		b.ReportMetric(float64(articles.calls.Load())/n, "article-reads/op")
	})
}
