package backfill_test

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/backfill"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/operations"
	"github.com/The-Vibe-Company/quivr/internal/processing"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
)

const served, target = "p.small@1", "p.large@1"

// runStore records what a step committed.
type runStore struct {
	mu         sync.Mutex
	state      string
	registered string
	candidates []backfill.Candidate
	covered    map[string][]content.Embedding
	effectErr  error
	events     []string
}

func (s *runStore) BeginBackfill(_ context.Context, org, id, plan string) (backfill.Target, error) {
	spec := &operations.Backfill{RegistrationID: s.registered, Spaces: []string{target}, PlanID: plan}
	g := content.Generation{ID: "gen", SpaceID: served, SpacesProjected: true, Spaces: []content.GenerationSpace{{ID: served}, {ID: target}}}
	return backfill.Target{Operation: operations.Operation{ID: id, Organization: org, Kind: operations.KindBackfill, CorpusID: "corpus_a", State: s.state, Backfill: spec}, Generation: g}, nil
}
func (s *runStore) CarryBackfillSpaces(context.Context, string, string) (content.Generation, error) {
	return content.Generation{ID: "gen", SpaceID: served, SpacesProjected: true, Spaces: []content.GenerationSpace{{ID: served}, {ID: target}}}, nil
}
func (s *runStore) BackfillCandidates(_ context.Context, _, _ string, _ content.Generation, limit int) ([]backfill.Candidate, string, error) {
	s.events = append(s.events, "candidates")
	return s.candidates[:min(limit, len(s.candidates))], "", nil
}
func (s *runStore) AdvanceBackfillCheckpoint(context.Context, string, string, content.Generation, string) error {
	panic("unexpected scan-only checkpoint")
}
func (s *runStore) CoveredEmbeddings(_ context.Context, _, _ string, seg content.Segmentation) ([]content.Embedding, error) {
	return s.covered[seg.VersionID], nil
}
func (s *runStore) CoverBackfill(_ context.Context, _, _ string, _ content.Generation, versionID string, artifacts []content.Embedding) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.effectErr != nil {
		return s.effectErr
	}
	s.events = append(s.events, "cover "+versionID+" "+spacesOf(artifacts))
	return nil
}
func (s *runStore) CoverBackfillEvaluation(_ context.Context, _, _ string, _ content.Generation, versionID string, _ content.Segmentation, artifacts []content.Embedding) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.effectErr != nil {
		return s.effectErr
	}
	s.events = append(s.events, "cover-evaluation "+versionID+" "+spacesOf(artifacts))
	return nil
}
func (s *runStore) SkipBackfill(_ context.Context, _, _, versionID, code string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, "skip "+versionID+" "+code)
	return nil
}
func (s *runStore) CompleteBackfill(context.Context, string, string, string) error {
	s.events = append(s.events, "complete")
	return nil
}
func (s *runStore) FailBackfill(_ context.Context, _, _ string, failure operations.Error) error {
	if s.effectErr != nil {
		return s.effectErr
	}
	s.events = append(s.events, "fail "+failure.Code)
	return nil
}
func (s *runStore) ConfirmCancel(context.Context, string, string) error {
	s.events = append(s.events, "canceled")
	return nil
}

func spacesOf(artifacts []content.Embedding) string {
	var ids []string
	for _, a := range artifacts {
		ids = append(ids, a.SpaceID)
	}
	sort.Strings(ids)
	out := ""
	for _, id := range ids {
		out += "[" + id + "]"
	}
	return out
}

type runContent struct{}

func (runContent) TrustedVersion(_ context.Context, _, _ string, recordID, versionID string) (content.Version, error) {
	return content.Version{RecordID: recordID, ID: versionID}, nil
}
func (runContent) PluginSegmentationOf(_ context.Context, _ string, v content.Version, recipe string) (content.Segmentation, error) {
	return content.Segmentation{ID: "seg_" + v.ID, VersionID: v.ID, Recipe: recipe, Segments: []content.Segment{{ID: "s_" + v.ID}}}, nil
}
func (runContent) LoadEmbeddingData(_ context.Context, artifacts []content.Embedding) ([]content.EmbeddingData, error) {
	data := make([]content.EmbeddingData, len(artifacts))
	for i, e := range artifacts {
		data[i] = content.EmbeddingData{Artifact: e, Vector: []float32{1}}
	}
	return data, nil
}

// runPlugin answers per Version: an error, or a vector in the target space.
type runPlugin struct {
	errs map[string]error
	gone *content.Diagnostic
}

func (p runPlugin) Owns(_ context.Context, space string) bool {
	return space == served || space == target
}
func (p runPlugin) Fill(_ context.Context, org, _ string, v content.Version, seg content.Segmentation, spaces []string) ([]content.EmbeddingData, error) {
	if err := p.errs[v.ID]; err != nil {
		return nil, err
	}
	return []content.EmbeddingData{{Artifact: content.Embedding{Organization: org, VersionID: v.ID, SegmentID: seg.Segments[0].ID, SpaceID: spaces[0]}, Vector: []float32{2}}}, nil
}
func (p runPlugin) FillIndependent(_ context.Context, org, _ string, v content.Version, spaces []string) (content.Segmentation, []content.EmbeddingData, error) {
	if err := p.errs[v.ID]; err != nil {
		return content.Segmentation{}, nil, err
	}
	seg := content.Segmentation{ID: "independent_" + v.ID, VersionID: v.ID, Recipe: "plugin:p@1", Segments: []content.Segment{{ID: "independent_segment_" + v.ID}}}
	return seg, []content.EmbeddingData{{Artifact: content.Embedding{Organization: org, VersionID: v.ID, SegmentID: seg.Segments[0].ID, SpaceID: spaces[0]}, Vector: []float32{3}}}, nil
}
func (p runPlugin) Gone(context.Context, error) (*content.Diagnostic, error) { return p.gone, nil }

type runProjection struct {
	mu           sync.Mutex
	published    []string
	events       []string
	publishedIDs chan string
}

func (p *runProjection) Publish(_ context.Context, _ content.Generation, _, _, namespace string, v content.Version, _ content.Segmentation) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, "publish "+namespace)
	if p.publishedIDs != nil {
		p.publishedIDs <- v.ID
	}
	return nil
}

func (p *runProjection) PublishEmbeddings(_ context.Context, _ content.Generation, _ string, data []content.EmbeddingData) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	artifacts := make([]content.Embedding, len(data))
	for i, d := range data {
		artifacts[i] = d.Artifact
	}
	p.published = append(p.published, spacesOf(artifacts))
	p.events = append(p.events, "vectors")
	return nil
}

type pinnedPlan struct{ registration string }

func (p pinnedPlan) Ingestion(context.Context, string) (string, string, error) {
	return "plan_1", p.registration, nil
}

// One step fills each candidate in the target space and republishes its
// segment with the vectors of the other spaces it already has; Versions it
// cannot fill are skipped with their reason; a stopped plugin, a changed
// plan, a pause and a cancellation end the step without effects.
func TestStepFillsSkipsAndStops(t *testing.T) {
	candidates := []backfill.Candidate{{RecordID: "r1", VersionID: "v1", Recipe: "plugin:p@1"}, {RecordID: "r2", VersionID: "v2", Recipe: "plugin:p@1"}}
	unavailable := errors.New("plugin unreachable")
	for _, tc := range []struct {
		name         string
		state        string
		registration string
		candidates   []backfill.Candidate
		errs         map[string]error
		gone         *content.Diagnostic
		effectErr    error
		done         bool
		events       []string
		published    []string
	}{
		{"fills and keeps the other spaces", operations.StateRunning, "reg", candidates, nil, nil, nil, false,
			[]string{"candidates", "cover v1 [p.large@1]", "cover v2 [p.large@1]"}, []string{"[p.large@1][p.small@1]", "[p.large@1][p.small@1]"}},
		{"skips what only a rebuild can fill", operations.StateRunning, "reg", candidates, map[string]error{"v1": processing.ErrSegmentsDiffer, "v2": content.ErrIngestionRefused}, nil, nil, false,
			[]string{"candidates", "skip v1 segmentation_differs", "skip v2 ingestion_refused"}, nil},
		{"skips a Version the plugin cannot embed in time", operations.StateRunning, "reg", candidates[:1], map[string]error{"v1": processing.ErrPluginDeadline}, nil, nil, false,
			[]string{"candidates", "skip v1 plugin_deadline"}, nil},
		{"skips a stored vector no retry can read", operations.StateRunning, "reg", candidates[:1], map[string]error{"v1": content.ErrConflict}, nil, nil, false,
			[]string{"candidates", "skip v1 artifact_unavailable"}, nil},
		{"completes when nothing is left", operations.StateRunning, "reg", nil, nil, nil, nil, true, []string{"candidates", "complete"}, nil},
		{"fails when the pinned plugin is gone", operations.StateRunning, "reg", candidates, map[string]error{"v1": unavailable}, &content.Diagnostic{Code: "pinned_plugin_unavailable"}, nil, true,
			[]string{"candidates", "fail pinned_plugin_unavailable"}, nil},
		{"keeps a terminal failure resumable after a pause", operations.StateRunning, "reg", candidates, map[string]error{"v1": unavailable}, &content.Diagnostic{Code: "pinned_plugin_unavailable"}, operations.ErrNotRunning, false, []string{"candidates"}, nil},
		{"fails when the plan names another plugin", operations.StateRunning, "reg_other", candidates, nil, nil, nil, true, []string{"fail plan_changed"}, nil},
		{"stops at a pause taken meanwhile", operations.StateRunning, "reg", candidates, nil, nil, operations.ErrNotRunning, false, []string{"candidates"}, []string{"[p.large@1][p.small@1]", "[p.large@1][p.small@1]"}},
		{"waits while paused", operations.StatePaused, "reg", candidates, nil, nil, nil, false, nil, nil},
		{"settles a cancellation", operations.StateCancelRequested, "reg", candidates, nil, nil, nil, true, []string{"canceled"}, nil},
	} {
		store := &runStore{state: tc.state, registered: "reg", candidates: tc.candidates, effectErr: tc.effectErr, covered: map[string][]content.Embedding{
			// v1 already holds a stale target vector, which is replaced.
			"v1": {{SpaceID: served, DerivationID: "d1"}, {SpaceID: target, DerivationID: "d1_old"}},
			"v2": {{SpaceID: served, DerivationID: "d2"}},
		}}
		projection := &runProjection{}
		b := backfill.Backfiller{Store: store, Cancellation: store, Content: runContent{}, Plugin: runPlugin{errs: tc.errs, gone: tc.gone}, Projection: projection, Pinned: pinnedPlan{tc.registration}, Settings: backfill.Settings{Rate: 100, Concurrency: 1, Poll: 3 * time.Second}}
		progress, err := b.Step(context.Background(), "org", "op")
		if err != nil || progress.Done != tc.done {
			t.Errorf("%s: progress %+v %v", tc.name, progress, err)
		}
		if tc.state == operations.StatePaused && progress.Wait != 3*time.Second {
			t.Errorf("%s: waits %v, want the poll interval", tc.name, progress.Wait)
		}
		if !equal(store.events, tc.events) || !equal(projection.published, tc.published) {
			t.Errorf("%s: events %v published %v, want %v %v", tc.name, store.events, projection.published, tc.events, tc.published)
		}
	}
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// A step never outpaces the rate: after a batch it waits for the rest of the
// time the batch's Versions are allowed.
func TestStepPacesTheNextBatch(t *testing.T) {
	store := &runStore{state: operations.StateRunning, registered: "reg", candidates: []backfill.Candidate{{RecordID: "r1", VersionID: "v1"}, {RecordID: "r2", VersionID: "v2"}}, covered: map[string][]content.Embedding{}}
	b := backfill.Backfiller{Store: store, Cancellation: store, Content: runContent{}, Plugin: runPlugin{}, Projection: &runProjection{}, Pinned: pinnedPlan{"reg"}, Settings: backfill.Settings{Rate: 0.5}}
	progress, err := b.Step(context.Background(), "org", "op")
	// One Version per step at 0.5 per second: up to two seconds before the next.
	if err != nil || progress.Done || progress.Wait < time.Second || progress.Wait > 2*time.Second {
		t.Fatalf("progress %+v %v", progress, err)
	}
}

// An absent owner projection derives its own cuts, publishes the lexical
// anchor before vectors, and records the independent coverage seam.
func TestStepFillsIndependentOwnerInPublicationOrder(t *testing.T) {
	store := &runStore{
		state:      operations.StateRunning,
		registered: "reg",
		candidates: []backfill.Candidate{{RecordID: "r1", VersionID: "v1", Namespace: "docs", Independent: true}},
		covered:    map[string][]content.Embedding{},
	}
	projection := &runProjection{}
	b := backfill.Backfiller{
		Store: store, Cancellation: store,
		Content:    runContent{},
		Plugin:     runPlugin{},
		Projection: projection,
		Pinned:     pinnedPlan{"reg"},
		Settings:   backfill.Settings{Rate: 100},
	}
	progress, err := b.Step(context.Background(), "org", "op")
	if err != nil || progress.Done {
		t.Fatalf("progress %+v %v", progress, err)
	}
	if !equal(projection.events, []string{"publish docs", "vectors"}) {
		t.Fatalf("publication order %v", projection.events)
	}
	if !equal(store.events, []string{"candidates", "cover-evaluation v1 [p.large@1]"}) {
		t.Fatalf("store events %v", store.events)
	}
}

// Independent Versions overlap within the configured cap. A failed attempt
// cancels and joins in-flight work before the caller can retry the checkpoint.
type gatedPlugin struct {
	runPlugin
	entered      chan string
	release      chan struct{}
	firstRelease chan struct{}
	exited       chan string
	err          error
}

func (p gatedPlugin) FillIndependent(ctx context.Context, org, corpus string, v content.Version, spaces []string) (content.Segmentation, []content.EmbeddingData, error) {
	p.entered <- v.ID
	defer func() { p.exited <- v.ID }()
	release := p.release
	if v.ID == "0" {
		release = p.firstRelease
	}
	select {
	case <-ctx.Done():
		return content.Segmentation{}, nil, ctx.Err()
	case <-release:
	}
	if p.err != nil && v.ID == "0" {
		return content.Segmentation{}, nil, p.err
	}
	return p.runPlugin.FillIndependent(ctx, org, corpus, v, spaces)
}
func TestStepBoundsConcurrentVersionsAndJoinsFailures(t *testing.T) {
	for _, failure := range []error{nil, errors.New("dependency down")} {
		t.Run(fmt.Sprint(failure), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			candidates := []backfill.Candidate{}
			for i := 0; i < 5; i++ {
				candidates = append(candidates, backfill.Candidate{RecordID: fmt.Sprint(i), VersionID: fmt.Sprint(i), Independent: true})
			}
			store := &runStore{state: operations.StateRunning, registered: "reg", candidates: candidates}
			plugin := gatedPlugin{entered: make(chan string, 5), release: make(chan struct{}), firstRelease: make(chan struct{}), exited: make(chan string, 5), err: failure}
			projection := &runProjection{publishedIDs: make(chan string, 5)}
			b := backfill.Backfiller{Store: store, Cancellation: store, Content: runContent{}, Plugin: plugin, Projection: projection, Pinned: pinnedPlan{"reg"}, Settings: backfill.Settings{Rate: 100, Concurrency: 2}}
			result := make(chan error, 1)
			go func() { _, err := b.Step(ctx, "org", "op"); result <- err }()
			for i := 0; i < 2; i++ {
				select {
				case <-plugin.entered:
				case <-ctx.Done():
					t.Fatal("second Version never entered while the first was in flight")
				}
			}
			select {
			case id := <-plugin.entered:
				t.Fatalf("Version %s exceeded concurrency cap", id)
			default:
			}
			close(plugin.release)
			// Version 1 derives while Version 0 still holds its slot.
			select {
			case id := <-plugin.exited:
				if id != "1" {
					t.Fatalf("derived %s before releasing the first Version", id)
				}
			case <-ctx.Done():
				t.Fatal("second Version did not derive")
			}
			if len(projection.publishedIDs) != 0 {
				t.Fatal("published a lexical anchor before the batch joined")
			}
			store.mu.Lock()
			committed := len(store.events) != 1
			store.mu.Unlock()
			if committed {
				t.Fatal("checkpoint passed the unfinished first Version")
			}
			close(plugin.firstRelease)
			var err error
			select {
			case err = <-result:
			case <-ctx.Done():
				t.Fatal("step did not settle")
			}
			if !errors.Is(err, failure) {
				t.Fatalf("step error %v, want %v", err, failure)
			}
			if len(plugin.entered) != len(plugin.exited)-1 {
				t.Fatalf("returned with in-flight work: entered after first two %d, exited %d", len(plugin.entered), len(plugin.exited))
			}
			want := []string{"candidates"}
			if failure == nil {
				for i := 0; i < 5; i++ {
					want = append(want, fmt.Sprintf("cover-evaluation %d [p.large@1]", i))
				}
			}
			if !equal(store.events, want) {
				t.Fatalf("committed %v, want ordered checkpoints %v", store.events, want)
			}
		})
	}
}

type batchTestStore struct {
	runStore
	lastLimit  int
	batchCalls int
	batchItems [][]backfill.BatchCoverItem
	batchErr   error
}

func (s *batchTestStore) BackfillCandidates(ctx context.Context, org, id string, g content.Generation, limit int) ([]backfill.Candidate, string, error) {
	s.lastLimit = limit
	return s.runStore.BackfillCandidates(ctx, org, id, g, limit)
}

func (s *batchTestStore) CoverBackfillBatch(_ context.Context, _, _ string, _ content.Generation, items []backfill.BatchCoverItem, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.batchCalls++
	if s.batchErr != nil {
		return s.batchErr
	}
	copied := make([]backfill.BatchCoverItem, len(items))
	copy(copied, items)
	s.batchItems = append(s.batchItems, copied)
	return nil
}

type prefetchContent struct {
	runContent
	mu          sync.Mutex
	batchCalls  int
	batchIDs    []string
	singleCalls []string
	omitted     map[string]error
}

func (c *prefetchContent) TrustedVersionsContent(_ context.Context, _, _ string, ids []string) (map[string]content.Version, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.batchCalls++
	c.batchIDs = append([]string(nil), ids...)
	out := make(map[string]content.Version, len(ids))
	for _, id := range ids {
		if _, omit := c.omitted[id]; omit {
			continue
		}
		out[id] = content.Version{RecordID: "r_" + id, ID: id}
	}
	return out, nil
}

func (c *prefetchContent) TrustedVersion(_ context.Context, _, _ string, recordID, versionID string) (content.Version, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.singleCalls = append(c.singleCalls, versionID)
	if err, ok := c.omitted[versionID]; ok {
		return content.Version{}, err
	}
	return content.Version{RecordID: recordID, ID: versionID}, nil
}

type batchProjection struct {
	runProjection
	batchCalls int
	batchSizes []int
	errByID    map[string]error
}

func (p *batchProjection) PublishEmbeddingsBatch(_ context.Context, _ content.Generation, _ string, docs [][]content.EmbeddingData) []error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.batchCalls++
	p.batchSizes = append(p.batchSizes, len(docs))
	errs := make([]error, len(docs))
	for i, d := range docs {
		if len(d) == 0 {
			continue
		}
		vid := d[0].Artifact.VersionID
		if err, ok := p.errByID[vid]; ok {
			errs[i] = err
			continue
		}
		artifacts := make([]content.Embedding, len(d))
		for j, item := range d {
			artifacts[j] = item.Artifact
		}
		p.published = append(p.published, spacesOf(artifacts))
	}
	return errs
}

// Owns maxBatch=200 ceiling with caller rate overrides respected,
// TrustedVersionsContent batch prefetch with single-version fallback ONLY for
// omitted IDs, PublishEmbeddingsBatch per-document error isolation, and single
// CoverBackfillBatch commit per batch.
func TestStepBatchesPrefetchPublishAndCoverWithErrorIsolation(t *testing.T) {
	t.Run("maxBatch ceiling is 200 and respects lower explicit rate", func(t *testing.T) {
		var many []backfill.Candidate
		for i := 0; i < 250; i++ {
			id := fmt.Sprintf("v%03d", i)
			many = append(many, backfill.Candidate{RecordID: "r_" + id, VersionID: id, Recipe: "plugin:p@1"})
		}
		for _, tc := range []struct {
			rate      float64
			wantLimit int
		}{
			{50, 50},
			{200, 200},
			{500, 200},
		} {
			store := &batchTestStore{runStore: runStore{state: operations.StateRunning, registered: "reg", candidates: many, covered: map[string][]content.Embedding{}}}
			contentReader := &prefetchContent{}
			proj := &batchProjection{}
			b := backfill.Backfiller{
				Store: store, Cancellation: store, Content: contentReader, Plugin: runPlugin{}, Projection: proj,
				Pinned: pinnedPlan{"reg"}, Settings: backfill.Settings{Rate: tc.rate, Concurrency: 4},
			}
			if _, err := b.Step(context.Background(), "org", "op"); err != nil {
				t.Fatalf("rate=%v: %v", tc.rate, err)
			}
			if store.lastLimit != tc.wantLimit {
				t.Fatalf("rate=%v: BackfillCandidates limit = %d, want %d", tc.rate, store.lastLimit, tc.wantLimit)
			}
			if contentReader.batchCalls != 1 || len(contentReader.singleCalls) != 0 {
				t.Fatalf("rate=%v: prefetch calls=%d single fallback=%v, want 1 and empty", tc.rate, contentReader.batchCalls, contentReader.singleCalls)
			}
			if proj.batchCalls != 1 || proj.batchSizes[0] != tc.wantLimit {
				t.Fatalf("rate=%v: PublishEmbeddingsBatch calls=%d sizes=%v, want 1 of %d", tc.rate, proj.batchCalls, proj.batchSizes, tc.wantLimit)
			}
			if store.batchCalls != 1 || len(store.batchItems[0]) != tc.wantLimit {
				t.Fatalf("rate=%v: CoverBackfillBatch calls=%d items=%d, want 1 of %d", tc.rate, store.batchCalls, len(store.batchItems[0]), tc.wantLimit)
			}
		}
	})

	t.Run("prefetch falls back only for omitted IDs and isolates per-doc publish errors", func(t *testing.T) {
		candidates := []backfill.Candidate{
			{RecordID: "r_v1", VersionID: "v1", Recipe: "plugin:p@1"},
			{RecordID: "r_v2", VersionID: "v2", Recipe: "plugin:p@1"},   // omitted corrupt -> SkipUnavailable via TrustedVersion fallback
			{RecordID: "r_v2b", VersionID: "v2b", Recipe: "plugin:p@1"}, // omitted out-of-scope -> SkipUnavailable via TrustedVersion fallback
			{RecordID: "r_v3", VersionID: "v3", Recipe: "plugin:p@1"},   // ErrProjectionMissing in PublishEmbeddingsBatch -> SkipUnavailable
			{RecordID: "r_v4", VersionID: "v4", Recipe: "plugin:p@1"},   // healthy after bad doc -> MUST still commit!
			{RecordID: "r_v5", VersionID: "v5", Namespace: "docs", Independent: true},
		}
		store := &batchTestStore{runStore: runStore{state: operations.StateRunning, registered: "reg", candidates: candidates, covered: map[string][]content.Embedding{}}}
		contentReader := &prefetchContent{omitted: map[string]error{"v2": content.ErrArtifactCorrupt, "v2b": corpus.ErrNotFound}}
		proj := &batchProjection{errByID: map[string]error{"v3": retrieval.ErrProjectionMissing}}
		b := backfill.Backfiller{
			Store: store, Cancellation: store, Content: contentReader, Plugin: runPlugin{}, Projection: proj,
			Pinned: pinnedPlan{"reg"}, Settings: backfill.Settings{Rate: 100, Concurrency: 4},
		}
		progress, err := b.Step(context.Background(), "org", "op")
		if err != nil || progress.Done {
			t.Fatalf("Step: progress=%+v err=%v", progress, err)
		}
		sort.Strings(contentReader.singleCalls)
		if contentReader.batchCalls != 1 || !equal(contentReader.singleCalls, []string{"v2", "v2b"}) {
			t.Fatalf("prefetch calls=%d singleCalls=%v, want 1 and [v2 v2b]", contentReader.batchCalls, contentReader.singleCalls)
		}
		if proj.batchCalls != 1 || proj.batchSizes[0] != 4 {
			t.Fatalf("PublishEmbeddingsBatch calls=%d sizes=%v, want 1 batch of 4 (excluding skipped v2, v2b)", proj.batchCalls, proj.batchSizes)
		}
		if store.batchCalls != 1 || len(store.batchItems[0]) != 6 {
			t.Fatalf("CoverBackfillBatch calls=%d len=%d, want 1 batch of 6", store.batchCalls, len(store.batchItems[0]))
		}
		got := store.batchItems[0]
		if got[0].VersionID != "v1" || got[0].SkipCode != "" || len(got[0].Artifacts) != 1 {
			t.Fatalf("item 0 = %+v, want covered v1", got[0])
		}
		if got[1].VersionID != "v2" || got[1].SkipCode != backfill.SkipUnavailable {
			t.Fatalf("item 1 = %+v, want skipped v2", got[1])
		}
		if got[2].VersionID != "v2b" || got[2].SkipCode != backfill.SkipUnavailable {
			t.Fatalf("item 2 = %+v, want skipped v2b", got[2])
		}
		if got[3].VersionID != "v3" || got[3].SkipCode != backfill.SkipUnavailable {
			t.Fatalf("item 3 = %+v, want skipped v3", got[3])
		}
		if got[4].VersionID != "v4" || got[4].SkipCode != "" || len(got[4].Artifacts) != 1 {
			t.Fatalf("item 4 = %+v, want covered v4 after v3 skip", got[4])
		}
		if got[5].VersionID != "v5" || !got[5].Independent || got[5].SkipCode != "" || len(got[5].Artifacts) != 1 {
			t.Fatalf("item 5 = %+v, want independent covered v5", got[5])
		}
	})

	t.Run("transient per-doc publish error commits healthy prefix and retries failed doc", func(t *testing.T) {
		transient := errors.New("weaviate node overloaded")
		candidates := []backfill.Candidate{
			{RecordID: "r_v1", VersionID: "v1", Recipe: "plugin:p@1"},
			{RecordID: "r_v2", VersionID: "v2", Recipe: "plugin:p@1"},
			{RecordID: "r_v3", VersionID: "v3", Recipe: "plugin:p@1"},
		}
		store := &batchTestStore{runStore: runStore{state: operations.StateRunning, registered: "reg", candidates: candidates, covered: map[string][]content.Embedding{}}}
		proj := &batchProjection{errByID: map[string]error{"v2": transient}}
		b := backfill.Backfiller{
			Store: store, Cancellation: store, Content: &prefetchContent{}, Plugin: runPlugin{}, Projection: proj,
			Pinned: pinnedPlan{"reg"}, Settings: backfill.Settings{Rate: 100, Concurrency: 4},
		}
		_, err := b.Step(context.Background(), "org", "op")
		if !errors.Is(err, transient) {
			t.Fatalf("Step error = %v, want %v", err, transient)
		}
		if store.batchCalls != 1 || len(store.batchItems[0]) != 1 || store.batchItems[0][0].VersionID != "v1" {
			t.Fatalf("committed prefix = %+v (calls=%d), want only healthy prefix [v1]", store.batchItems, store.batchCalls)
		}
	})

	t.Run("bulk backfill yields to active live traffic via BulkLimiter", func(t *testing.T) {
		lim := workqueue.NewBulkLimiter(workqueue.AIMDConfig{Min: 1, Initial: 2, Max: 4, RecoveryWindow: 4})
		lim.EnterLive()
		ctx := workqueue.WithClass(workqueue.WithBulkLimiter(context.Background(), lim), workqueue.Bulk)
		candidates := []backfill.Candidate{{RecordID: "r_v1", VersionID: "v1", Recipe: "plugin:p@1"}}
		store := &batchTestStore{runStore: runStore{state: operations.StateRunning, registered: "reg", candidates: candidates, covered: map[string][]content.Embedding{}}}
		proj := &batchProjection{}
		b := backfill.Backfiller{
			Store: store, Cancellation: store, Content: &prefetchContent{}, Plugin: runPlugin{}, Projection: proj,
			Pinned: pinnedPlan{"reg"}, Settings: backfill.Settings{Rate: 100, Concurrency: 2},
		}
		done := make(chan error, 1)
		go func() {
			_, err := b.Step(ctx, "org", "op")
			done <- err
		}()
		deadline := time.Now().Add(5 * time.Second)
		for lim.Stats().BulkWaiting != 1 {
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for bulk backfill to queue behind live traffic")
			}
			runtime.Gosched()
		}
		select {
		case err := <-done:
			t.Fatalf("bulk backfill finished while live was active: %v", err)
		default:
		}
		lim.LeaveLive()
		if err := <-done; err != nil {
			t.Fatalf("Step after LeaveLive: %v", err)
		}
		if store.batchCalls != 1 || len(store.batchItems[0]) != 1 {
			t.Fatalf("expected 1 batch commit after LeaveLive, got calls=%d items=%+v", store.batchCalls, store.batchItems)
		}
	})

	t.Run("bulk publish saturation triggers BulkLimiter AIMD backoff", func(t *testing.T) {
		lim := workqueue.NewBulkLimiter(workqueue.AIMDConfig{Min: 1, Initial: 8, Max: 16, RecoveryWindow: 4})
		ctx := workqueue.WithClass(workqueue.WithBulkLimiter(context.Background(), lim), workqueue.Bulk)
		satErr := fmt.Errorf("projection overloaded: %w", workqueue.QueueSaturated)
		candidates := []backfill.Candidate{
			{RecordID: "r_v1", VersionID: "v1", Recipe: "plugin:p@1"},
			{RecordID: "r_v2", VersionID: "v2", Recipe: "plugin:p@1"},
		}
		store := &batchTestStore{runStore: runStore{state: operations.StateRunning, registered: "reg", candidates: candidates, covered: map[string][]content.Embedding{}}}
		proj := &batchProjection{errByID: map[string]error{"v1": satErr, "v2": satErr}}
		b := backfill.Backfiller{
			Store: store, Cancellation: store, Content: &prefetchContent{}, Plugin: runPlugin{}, Projection: proj,
			Pinned: pinnedPlan{"reg"}, Settings: backfill.Settings{Rate: 100, Concurrency: 2},
		}
		_, err := b.Step(ctx, "org", "op")
		if !errors.Is(err, satErr) {
			t.Fatalf("Step error = %v, want %v", err, satErr)
		}
		if got := lim.Limit(); got != 4 {
			t.Fatalf("BulkLimiter limit after publish saturation = %d, want 4", got)
		}
		if st := lim.Stats(); st.BulkInUse != 0 || st.BulkWaiting != 0 {
			t.Fatalf("leaked BulkLimiter accounting after publish saturation: %+v", st)
		}
	})
}

// rttCounter counts the round trips one backfill step makes to PostgreSQL and
// to the search projection, each optionally held for a simulated latency.
type rttCounter struct {
	pg, projection atomic.Int64
	latency        time.Duration
}

func (c *rttCounter) trip(n *atomic.Int64) {
	n.Add(1)
	if c.latency > 0 {
		time.Sleep(c.latency)
	}
}

// rttStore is a RunStore and BatchRunStore that answers every read in one
// round trip; covered vectors exist in the served space only.
type rttStore struct {
	runStore
	c       *rttCounter
	mu      sync.Mutex
	commits [][]backfill.BatchCoverItem
}

func (s *rttStore) BeginBackfill(ctx context.Context, org, id, plan string) (backfill.Target, error) {
	s.c.trip(&s.c.pg)
	return s.runStore.BeginBackfill(ctx, org, id, plan)
}
func (s *rttStore) CarryBackfillSpaces(ctx context.Context, org, id string) (content.Generation, error) {
	s.c.trip(&s.c.pg)
	return s.runStore.CarryBackfillSpaces(ctx, org, id)
}
func (s *rttStore) BackfillCandidates(ctx context.Context, org, id string, g content.Generation, limit int) ([]backfill.Candidate, string, error) {
	s.c.trip(&s.c.pg)
	return s.candidates[:min(limit, len(s.candidates))], "", nil
}
func (s *rttStore) CoveredEmbeddings(_ context.Context, org, _ string, seg content.Segmentation) ([]content.Embedding, error) {
	s.c.trip(&s.c.pg)
	return rttCovered(org, seg), nil
}
func (s *rttStore) CoverBackfillBatch(_ context.Context, _, _ string, _ content.Generation, items []backfill.BatchCoverItem, _ string) error {
	s.c.trip(&s.c.pg)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commits = append(s.commits, append([]backfill.BatchCoverItem(nil), items...))
	return nil
}

func rttCovered(org string, seg content.Segmentation) []content.Embedding {
	out := make([]content.Embedding, len(seg.Segments))
	for i, p := range seg.Segments {
		out[i] = content.Embedding{Organization: org, VersionID: seg.VersionID, SegmentID: p.ID, SpaceID: served}
	}
	return out
}

// rttBatchStore adds the batched covered-vector read.
type rttBatchStore struct{ *rttStore }

func (s rttBatchStore) CoveredEmbeddingsBatch(_ context.Context, org, _ string, segs []content.Segmentation) ([][]content.Embedding, error) {
	s.c.trip(&s.c.pg)
	out := make([][]content.Embedding, len(segs))
	for i, seg := range segs {
		out[i] = rttCovered(org, seg)
	}
	return out, nil
}

type rttPrefetched struct{}

// rttContent reads Versions in one batch and a stored segmentation in one
// round trip, unless a derivation prefetch snapshot already holds it.
type rttContent struct {
	runContent
	c *rttCounter
}

func (r rttContent) TrustedVersionsContent(_ context.Context, _, _ string, ids []string) (map[string]content.Version, error) {
	r.c.trip(&r.c.pg)
	out := make(map[string]content.Version, len(ids))
	for _, id := range ids {
		out[id] = content.Version{RecordID: "r_" + id, ID: id}
	}
	return out, nil
}
func (r rttContent) PluginSegmentationOf(ctx context.Context, org string, v content.Version, recipe string) (content.Segmentation, error) {
	if ctx.Value(rttPrefetched{}) == nil {
		r.c.trip(&r.c.pg)
	}
	return r.runContent.PluginSegmentationOf(ctx, org, v, recipe)
}

// rttPrefetchPlugin loads the batch's stored derivations in one round trip.
type rttPrefetchPlugin struct {
	runPlugin
	c *rttCounter
}

func (p rttPrefetchPlugin) PrefetchDerivation(context.Context, string, []content.Version, content.Generation) func(context.Context) context.Context {
	p.c.trip(&p.c.pg)
	return func(ctx context.Context) context.Context { return context.WithValue(ctx, rttPrefetched{}, true) }
}

type rttProjection struct {
	c       *rttCounter
	mu      sync.Mutex
	anchors []string
}

func (p *rttProjection) Publish(_ context.Context, _ content.Generation, _, _, _ string, v content.Version, _ content.Segmentation) error {
	p.c.trip(&p.c.projection)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.anchors = append(p.anchors, v.ID)
	return nil
}
func (p *rttProjection) PublishEmbeddings(context.Context, content.Generation, string, []content.EmbeddingData) error {
	p.c.trip(&p.c.projection)
	return nil
}
func (p *rttProjection) PublishEmbeddingsBatch(_ context.Context, _ content.Generation, _ string, docs [][]content.EmbeddingData) []error {
	p.c.trip(&p.c.projection)
	return make([]error, len(docs))
}

// rttBatchProjection adds the batched lexical publication.
type rttBatchProjection struct{ *rttProjection }

func (p rttBatchProjection) PublishDocuments(_ context.Context, _ content.Generation, _, _ string, docs []content.DocumentProjection) error {
	p.c.trip(&p.c.projection)
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, d := range docs {
		p.anchors = append(p.anchors, d.Version.ID)
	}
	return nil
}

// rttStep runs one full step of 200 candidates, every other one an
// independent owner, with or without the batch capabilities.
func rttStep(ctx context.Context, latency time.Duration, batched bool) (*rttCounter, *rttStore, *rttProjection, error) {
	c := &rttCounter{latency: latency}
	var candidates []backfill.Candidate
	for i := 0; i < 200; i++ {
		id := fmt.Sprintf("v%03d", i)
		candidates = append(candidates, backfill.Candidate{RecordID: "r_" + id, VersionID: id, Namespace: "docs", Recipe: "plugin:p@1", Independent: i%2 == 1})
	}
	store := &rttStore{runStore: runStore{state: operations.StateRunning, registered: "reg", candidates: candidates}, c: c}
	projection := &rttProjection{c: c}
	b := backfill.Backfiller{Cancellation: store, Content: rttContent{c: c}, Pinned: pinnedPlan{"reg"}, Settings: backfill.Settings{Rate: 200, Concurrency: 8}}
	if batched {
		b.Store, b.Plugin, b.Projection = rttBatchStore{store}, rttPrefetchPlugin{c: c}, rttBatchProjection{projection}
	} else {
		b.Store, b.Plugin, b.Projection = store, runPlugin{}, projection
	}
	_, err := b.Step(ctx, "org", "op")
	return c, store, projection, err
}

// One step derives its batch with one derivation prefetch, one covered-vector
// read and one lexical publication instead of one of each per Version, and
// commits exactly what the per-Version path commits.
func TestStepBatchesDerivationReadsAndLexicalPublication(t *testing.T) {
	type result struct {
		pg, projection int64
		commits        [][]backfill.BatchCoverItem
		anchors        []string
	}
	run := func(batched bool) result {
		c, store, projection, err := rttStep(context.Background(), 0, batched)
		if err != nil {
			t.Fatalf("batched=%v: %v", batched, err)
		}
		sort.Strings(projection.anchors)
		return result{c.pg.Load(), c.projection.Load(), store.commits, projection.anchors}
	}
	perVersion, batch := run(false), run(true)
	// Fixed: begin, carry, candidates, version read, commit. Per Version: a
	// covered read each, a segmentation read per standard owner, a lexical
	// publication per independent owner; plus one embeddings batch.
	if perVersion.pg != 5+200+100 || perVersion.projection != 100+1 {
		t.Fatalf("per-Version path: %d PostgreSQL and %d projection round trips, want 305 and 101", perVersion.pg, perVersion.projection)
	}
	if batch.pg != 5+1+1 || batch.projection != 1+1 {
		t.Fatalf("batched path: %d PostgreSQL and %d projection round trips, want 7 and 2", batch.pg, batch.projection)
	}
	if len(perVersion.commits) != 1 || len(batch.commits) != 1 || len(batch.commits[0]) != 200 {
		t.Fatalf("commits: per-Version %d, batched %d, want one batch of 200 each", len(perVersion.commits), len(batch.commits))
	}
	for i, want := range perVersion.commits[0] {
		got := batch.commits[0][i]
		if got.VersionID != want.VersionID || got.Independent != want.Independent || got.SkipCode != want.SkipCode || spacesOf(got.Artifacts) != spacesOf(want.Artifacts) || got.Segmentation.ID != want.Segmentation.ID {
			t.Fatalf("item %d: batched %+v, per-Version %+v", i, got, want)
		}
	}
	if !equal(batch.anchors, perVersion.anchors) || len(batch.anchors) != 100 {
		t.Fatalf("lexical anchors: batched %v, per-Version %v", batch.anchors, perVersion.anchors)
	}
}

// BenchmarkStepRoundTrips measures one 200-Version step at a simulated 1 ms
// round trip, per the performance guide. It reports PostgreSQL and projection
// round trips per step; compare -bench output with and without the change.
func BenchmarkStepRoundTrips(b *testing.B) {
	for _, batched := range []bool{false, true} {
		b.Run(fmt.Sprintf("batched=%v", batched), func(b *testing.B) {
			var pg, projection int64
			for i := 0; i < b.N; i++ {
				c, _, _, err := rttStep(context.Background(), time.Millisecond, batched)
				if err != nil {
					b.Fatal(err)
				}
				pg, projection = c.pg.Load(), c.projection.Load()
			}
			b.ReportMetric(float64(pg), "pg_rtt/op")
			b.ReportMetric(float64(projection), "projection_rtt/op")
		})
	}
}
