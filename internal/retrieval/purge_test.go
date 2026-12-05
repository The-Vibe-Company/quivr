package retrieval_test

import (
	"bytes"
	"context"
	"errors"
	"github.com/The-Vibe-Company/quivr/internal/logging"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

type recorded struct {
	item     retrieval.PurgeItem
	deleted  int
	complete bool
	limit    int
}

type fakePurgeStore struct {
	noticeLimit, claimLimit int
	grace                   time.Duration
	budget, lease           time.Duration
	items                   []retrieval.PurgeItem
	records                 []recorded
	archived                map[string]bool
}

func (s *fakePurgeStore) NoticePurges(_ context.Context, limit int) (int, error) {
	s.noticeLimit = limit
	return 0, nil
}

func (s *fakePurgeStore) ClaimPurges(ctx context.Context, grace, lease time.Duration, limit int) ([]retrieval.PurgeItem, error) {
	s.grace, s.claimLimit = grace, limit
	s.lease = lease
	if deadline, ok := ctx.Deadline(); ok {
		s.budget = time.Until(deadline)
	}
	if len(s.items) > limit {
		return s.items[:limit], nil
	}
	return s.items, nil
}

func (s *fakePurgeStore) RecordPurge(ctx context.Context, item retrieval.PurgeItem, deleted int, complete bool, limit int) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	s.records = append(s.records, recorded{item, deleted, complete, limit})
	return complete, nil
}

func (p *fakePurgeStore) WithTenantVersionPurge(_ context.Context, org, corpusID string, purge func(bool) (retrieval.PurgeResult, error)) (retrieval.PurgeResult, error) {
	return purge(p.archived[org+"/"+corpusID])
}

type fakePurgeProjection struct {
	calls       []string
	results     map[string]retrieval.PurgeResult
	fail        string
	cancel      context.CancelFunc
	cancelAfter string
}

func (p *fakePurgeProjection) PurgeGeneration(_ context.Context, collection, org, corpusID, generationID string) (retrieval.PurgeResult, error) {
	return p.call("generation/" + collection + "/" + org + "/" + corpusID + "/" + generationID)
}

func (p *fakePurgeProjection) PurgeVersionInGeneration(_ context.Context, collection, org, corpusID, generationID, versionID string, archived bool) (retrieval.PurgeResult, error) {
	return p.call(strings.Join([]string{"tenant-version", collection, org, corpusID, generationID, versionID, strconv.FormatBool(archived)}, "/"))
}

func (p *fakePurgeProjection) PurgeVersion(_ context.Context, collection, org, versionID string) (retrieval.PurgeResult, error) {
	return p.call("version/" + collection + "/" + org + "/" + versionID)
}

func (p *fakePurgeProjection) call(key string) (retrieval.PurgeResult, error) {
	p.calls = append(p.calls, key)
	if key == p.cancelAfter {
		p.cancel()
	}
	if key == p.fail {
		if p.cancel != nil {
			p.cancel()
		}
		return retrieval.PurgeResult{}, errors.New("projection unavailable: context deadline exceeded; token=private-value")
	}
	if r, ok := p.results[key]; ok {
		return r, nil
	}
	return retrieval.PurgeResult{Deleted: 2, Complete: true}, nil
}

func TestPurgerContinuesWithTenantOnlyVersionAfterFailure(t *testing.T) {
	store := &fakePurgeStore{
		archived: map[string]bool{"org/corpus": true},
		items: []retrieval.PurgeItem{
			{Organization: "org", Kind: retrieval.PurgeVersion, VersionID: "failed", Collections: []string{"V4"}},
			{Organization: "org", Kind: retrieval.PurgeVersion, VersionID: "next", VersionRoutes: []retrieval.Route{
				{CorpusID: "corpus", Generation: content.Generation{Collection: "V5", ID: "generation"}},
			}},
		},
	}
	projection := &fakePurgeProjection{fail: "version/V4/org/failed"}
	done, err := (retrieval.Purger{Store: store, Projection: projection}).Sweep(t.Context())
	want := []string{projection.fail, "tenant-version/V5/org/corpus/generation/next/true"}
	if err == nil || done != 1 || !slices.Equal(projection.calls, want) {
		t.Fatalf("sweep completed %d (%v), calls %v, want %v", done, err, projection.calls, want)
	}
	if len(store.records) != 2 || store.records[0].complete || !store.records[1].complete || store.records[1].deleted != 2 {
		t.Fatalf("claim outcomes: %+v", store.records)
	}
}

func TestPurgerSweepIsBoundedAndRecordsOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		timeout, budget                  time.Duration
		coverageBatch, wantCoverageLimit int
	}{
		{"default", 0, 135 * time.Second, 0, 3},
		{"maximum", 2 * time.Minute, 255 * time.Second, 128, 128},
		{"clamped", 5 * time.Minute, 255 * time.Second, -1, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakePurgeStore{items: []retrieval.PurgeItem{
				{Organization: "o", Kind: retrieval.PurgeGeneration, CorpusID: "c", GenerationID: "g", Collections: []string{"C1"}},
				{Organization: "o", Kind: retrieval.PurgeVersion, VersionID: "v", Collections: []string{"C1", "C2"}},
				{Organization: "o", Kind: retrieval.PurgeVersion, VersionID: "big", Collections: []string{"C1"}},
				{Organization: "o", Kind: retrieval.PurgeVersion, VersionID: "beyond-batch", Collections: []string{"C1"}},
			}}
			projection := &fakePurgeProjection{results: map[string]retrieval.PurgeResult{"version/C1/o/big": {Deleted: 10000, Complete: false}}}
			metrics := retrieval.NewPurgeMetrics()
			done, err := retrieval.Purger{Store: store, Projection: projection, Batch: 3, CoverageBatch: tc.coverageBatch, RequestTimeout: tc.timeout, Grace: 2 * time.Hour, Metrics: metrics}.Sweep(context.Background())
			if err != nil || done != 2 {
				t.Fatalf("sweep completed %d %v", done, err)
			}
			if store.noticeLimit != 3 || store.claimLimit != 3 || store.grace != 2*time.Hour {
				t.Fatalf("bounds notice %d claim %d grace %s", store.noticeLimit, store.claimLimit, store.grace)
			}
			if store.budget < tc.budget-time.Second || store.budget > tc.budget || store.lease != 5*time.Minute {
				t.Fatalf("claim-wide budget %s lease %s, want %s budget below 5m lease", store.budget, store.lease, tc.budget)
			}
			wantCalls := []string{"generation/C1/o/c/g", "version/C1/o/v", "version/C2/o/v", "version/C1/o/big"}
			if len(projection.calls) != len(wantCalls) {
				t.Fatalf("calls %v", projection.calls)
			}
			for i := range wantCalls {
				if projection.calls[i] != wantCalls[i] {
					t.Fatalf("calls %v, want %v", projection.calls, wantCalls)
				}
			}
			want := []recorded{
				{store.items[0], 2, true, tc.wantCoverageLimit},
				{store.items[1], 4, true, tc.wantCoverageLimit},
				{store.items[2], 10000, false, tc.wantCoverageLimit},
			}
			if len(store.records) != len(want) {
				t.Fatalf("records %+v", store.records)
			}
			for i := range want {
				got := store.records[i]
				if got.item.VersionID != want[i].item.VersionID || got.deleted != want[i].deleted || got.complete != want[i].complete || got.limit != want[i].limit {
					t.Fatalf("record %d = %+v, want %+v", i, got, want[i])
				}
			}
			if metrics.Purges[retrieval.PurgeGeneration].Load() != 1 || metrics.Purges[retrieval.PurgeVersion].Load() != 1 ||
				metrics.Objects[retrieval.PurgeGeneration].Load() != 2 || metrics.Objects[retrieval.PurgeVersion].Load() != 10004 {
				t.Fatalf("metrics purges %d/%d objects %d/%d", metrics.Purges[retrieval.PurgeGeneration].Load(), metrics.Purges[retrieval.PurgeVersion].Load(), metrics.Objects[retrieval.PurgeGeneration].Load(), metrics.Objects[retrieval.PurgeVersion].Load())
			}
		})
	}
}

// A failure after one collection checkpoints its confirmed successes as
// incomplete; other items proceed, and a later sweep can resume.
func TestPurgerLeavesFailedItemsForALaterSweep(t *testing.T) {
	for _, scenario := range []string{"provider failure", "interrupted sweep", "interrupted successful response"} {
		t.Run(scenario, func(t *testing.T) {
			interrupted := scenario != "provider failure"
			cancelledSuccess := scenario == "interrupted successful response"
			var output bytes.Buffer
			logger, err := logging.New(&output, logging.Options{})
			if err != nil {
				t.Fatal(err)
			}
			previous := slog.Default()
			slog.SetDefault(logger)
			t.Cleanup(func() { slog.SetDefault(previous) })
			store := &fakePurgeStore{items: []retrieval.PurgeItem{
				{Organization: "o", Kind: retrieval.PurgeVersion, VersionID: "v", Collections: []string{"C1", "C2"}, NoticedAt: time.Now().Add(-2 * time.Hour)},
				{Organization: "o", Kind: retrieval.PurgeVersion, VersionID: "w", Collections: []string{"C1"}},
			}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			projection := &fakePurgeProjection{fail: "version/C2/o/v", results: map[string]retrieval.PurgeResult{"version/C1/o/v": {Deleted: 2, RemainingAtLeast: 3}}}
			if interrupted {
				projection.cancel = cancel
				if cancelledSuccess {
					projection.cancelAfter = "version/C1/o/v"
				}
			}
			metrics := retrieval.NewPurgeMetrics()
			done, err := retrieval.Purger{Store: store, Projection: projection, Metrics: metrics}.Sweep(ctx)
			wantDone, wantRecords, wantObjects := 1, 2, int64(4)
			if interrupted {
				wantDone, wantRecords, wantObjects = 0, 1, 2
			}
			if err == nil || done != wantDone || len(store.records) != wantRecords || store.records[0].item.VersionID != "v" || store.records[0].deleted != 2 || store.records[0].complete || (!interrupted && store.records[1].item.VersionID != "w") {
				t.Fatalf("sweep %d %v, records %+v", done, err, store.records)
			}
			if metrics.Objects[retrieval.PurgeVersion].Load() != wantObjects || metrics.Purges[retrieval.PurgeVersion].Load() != int64(wantDone) {
				t.Fatalf("metrics objects %d purges %d", metrics.Objects[retrieval.PurgeVersion].Load(), metrics.Purges[retrieval.PurgeVersion].Load())
			}
			wantCalls, reason := 3, "context deadline exceeded"
			if interrupted {
				wantCalls = 2
			}
			if cancelledSuccess {
				wantCalls, reason = 1, "context canceled"
			}
			if len(projection.calls) != wantCalls {
				t.Fatalf("contacts after cancellation: %v, want %d", projection.calls, wantCalls)
			}
			var exposition bytes.Buffer
			metrics.Write(&exposition)
			if !strings.Contains(output.String(), reason) || strings.Contains(output.String(), "private-value") ||
				!strings.Contains(exposition.String(), `quivr_projection_purge_failures_total{kind="version"} 1`) ||
				!strings.Contains(exposition.String(), `quivr_projection_purge_remaining_objects_lower_bound{kind="version"} 3`) || metrics.Oldest[retrieval.PurgeVersion].Load() < 7200 {
				t.Fatalf("purge diagnostics: logs %s metrics %s", output.String(), exposition.String())
			}
			if store.grace != retrieval.DefaultPurgeGrace || store.claimLimit != 100 {
				t.Fatalf("defaults grace %s batch %d", store.grace, store.claimLimit)
			}
		})
	}
}
