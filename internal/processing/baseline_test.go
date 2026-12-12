package processing_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/logging"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/processing"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
)

// Baseline owns the operator diagnostic and retry contract across routing,
// plugin derivation and indexing; dependency errors must survive its boundary.
func TestBaselineRetryPreservesFailureCause(t *testing.T) {
	provider := &plugins.PluginError{Status: 503, Code: "embedding_incomplete", Message: "private submitted error marker", Retryable: true}
	for _, tc := range []struct {
		step, kind string
		cause      error
	}{
		{"route", "database_error", baselineDatabaseError{}},
		{"derive", "plugin_error", provider},
		{"derive", "network_error", errors.Join(plugins.ErrUnavailable, &net.DNSError{Err: "private submitted error marker", IsTimeout: true})},
		{"derive", "context_deadline", errors.Join(plugins.ErrUnavailable, context.DeadlineExceeded)},
		{"index", "dependency_error", errors.New("private submitted error marker")},
	} {
		t.Run(tc.step, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logs bytes.Buffer
				previous := slog.Default()
				logger, err := logging.New(&logs, logging.Options{})
				if err != nil {
					t.Fatal(err)
				}
				slog.SetDefault(logger)
				t.Cleanup(func() { slog.SetDefault(previous) })
				store := &baselineVersion{}
				contents := content.Service{Materialization: store, Receipts: store, RecordStore: store, Versions: store, Blobs: store, Baseline: store}
				limiter := workqueue.NewBulkLimiter(workqueue.AIMDConfig{Initial: 12})
				owner := baselineOwner{}
				router := generationRoute{generation: content.Generation{ID: "generation", SpaceID: "example.baseline.text@1"}}
				index := baselineIndex{}
				dependencyErr := fmt.Errorf("dependency: %w", tc.cause)
				switch tc.step {
				case "route":
					router.err = dependencyErr
				case "derive":
					owner.err = dependencyErr
					owner.delay = 3 * time.Millisecond
					owner.observe = func(ctx context.Context) {
						limiter.RecordOutcome(workqueue.DependencyTimeout)
						timing := telemetry.DeriveTimingFrom(ctx)
						if timing == nil {
							t.Error("derive provided no timing context to its dependency")
							return
						}
						timing.Record(telemetry.DerivePoolAcquire, time.Millisecond)
						timing.RecordSQL(telemetry.DeriveSQLRead, 2*time.Millisecond, 42)
					}
				case "index":
					index.err = dependencyErr
				}
				service := processing.Service{Content: contents, Routing: router, Retrieval: index, Plugin: &processing.PluginDeriver{Content: contents, Plugin: owner}}
				err = service.Run(workqueue.WithBulkLimiter(t.Context(), limiter), "org", "receipt")
				if !errors.Is(err, tc.cause) || !strings.Contains(err.Error(), tc.step) {
					t.Fatalf("baseline lost %s cause: got %v, want wrapped %v", tc.step, err, tc.cause)
				}
				if got := store.progress[len(store.progress)-1]; got != "retrying baseline_unavailable" {
					t.Fatalf("baseline progress = %q; want retrying baseline_unavailable", got)
				}
				var outcome, diagnostic map[string]any
				decoder := json.NewDecoder(&logs)
				for {
					var record map[string]any
					if err := decoder.Decode(&record); err == io.EOF {
						break
					} else if err != nil {
						t.Fatalf("invalid log record: %v", err)
					}
					if strings.Contains(fmt.Sprint(record), "private submitted error marker") {
						t.Fatalf("dependency message leaked into log: %v", record)
					}
					if record["msg"] == "baseline derive timing" {
						if diagnostic != nil {
							t.Fatal("duplicate derive timing")
						}
						diagnostic = record
					}
					if record["msg"] == "processing outcome" && record["code"] == "baseline_unavailable" {
						if outcome != nil {
							t.Fatal("duplicate baseline retry outcome")
						}
						outcome = record
					}
				}
				if tc.step == "derive" {
					if diagnostic["failed"] != true || diagnostic["receipt_id"] != "receipt" || diagnostic["bulk_limit_at_start"] != float64(12) || diagnostic["elapsed_ms"] != float64(3) {
						t.Fatalf("missing derive measurement: %v", diagnostic)
					}
					substeps, _ := diagnostic["substeps"].(map[string]any)
					for group, elapsed := range map[string]float64{"pool_acquire": 1, "sql_read": 2} {
						stat, _ := substeps[group].(map[string]any)
						if stat["count"] != float64(1) || stat["elapsed_ms"] != elapsed {
							t.Errorf("%s = %v; want one observation totaling %g ms", group, stat, elapsed)
						}
					}
					pids, _ := diagnostic["postgres_backend_pids"].(map[string]any)
					if len(pids) != 1 || pids["pid_0"] != float64(42) || diagnostic["postgres_backend_pids_truncated"] != false {
						t.Errorf("unexpected backend correlation: %v", diagnostic)
					}
				} else if diagnostic != nil {
					t.Fatalf("unexpected derive measurement for %s failure: %v", tc.step, diagnostic)
				}
				if outcome["code"] != "baseline_unavailable" || outcome["stage"] != "baseline" || outcome["outcome"] != "retrying" || outcome["failure_step"] != tc.step || outcome["failure_kind"] != tc.kind || outcome["receipt_id"] != "receipt" || outcome["version_id"] != "version" {
					t.Fatalf("missing correlated failure diagnostic: %v", outcome)
				}
				if tc.kind == "database_error" && outcome["sqlstate"] != "08006" {
					t.Fatalf("missing database connection failure: %v", outcome)
				}
				if tc.kind == "network_error" && outcome["network_timeout"] != true {
					t.Fatalf("missing network timeout: %v", outcome)
				}
				if tc.kind == "plugin_error" {
					var got *plugins.PluginError
					if !errors.As(err, &got) || got != provider || outcome["plugin_code"] != "embedding_incomplete" || outcome["plugin_http_status"] != float64(503) || outcome["plugin_retryable"] != true {
						t.Fatalf("missing plugin error diagnostic: err=%v log=%v", err, outcome)
					}
				}
			})
		})
	}
}

type baselineVersion struct {
	oneVersion
	content.MaterializationStore
	content.BaselineRepository
}

func (*baselineVersion) Work(context.Context, string, string) (content.Work, bool, error) {
	return content.Work{}, true, nil
}
func (s *baselineVersion) Version(ctx context.Context, org, record, version string) (content.StoredVersion, error) {
	v, err := s.oneVersion.Version(ctx, org, record, version)
	v.Availability = content.Availability{State: "processing"}
	return v, err
}
func (s *baselineVersion) BaselineProgress(_ context.Context, _, _, state, code string, _ bool) error {
	s.progress = append(s.progress, state+" "+code)
	return nil
}
func (*baselineVersion) SaveSegmentation(context.Context, string, content.Segmentation) error {
	return nil
}

type baselineOwner struct {
	err     error
	delay   time.Duration
	before  func()
	observe func(context.Context)
}

func (baselineOwner) Descriptor() processing.IngestionDescriptor {
	return processing.IngestionDescriptor{Recipe: "plugin:example.baseline@1", SegmentsOnly: true, VectorSpaces: map[string]content.VectorSpace{"example.baseline.text@1": {ID: "example.baseline.text@1"}}}
}
func (p baselineOwner) SegmentAndEmbed(ctx context.Context, _ string, _ string, _ content.Version, _ []string) ([]processing.PluginSegment, error) {
	if p.before != nil {
		p.before()
	}
	if p.observe != nil {
		p.observe(ctx)
	}
	time.Sleep(p.delay)
	return []processing.PluginSegment{{SegmentInput: content.SegmentInput{PartKey: "body", End: 14}}}, p.err
}

type baselineIndex struct{ err error }

func (i baselineIndex) Index(context.Context, string, content.Version, content.Segmentation) error {
	return i.err
}

// A SQLSTATE-bearing dependency exercises the database diagnostic without
// coupling this processing contract to an adapter or live database.
type baselineDatabaseError struct{}

func (baselineDatabaseError) Error() string    { return "private submitted error marker" }
func (baselineDatabaseError) SQLState() string { return "08006" }

// Failing publication must leave readiness uncommitted. A retry projects the
// same durable vectors and can promote the Version without another plugin call.
func TestBaselinePublishesStoredVectorsBeforePromotion(t *testing.T) {
	photo := content.Manifest{Kind: "manifest", Parts: append(slices.Clone(manifest.Parts),
		content.Part{Key: "image", Role: "image", Content: content.Text{
			Kind: "blob", BlobID: "image", MediaType: "image/jpeg", BlobSHA256: strings.Repeat("a", 64),
		}})}
	for _, tc := range []struct {
		name           string
		source         content.Manifest
		owner          *imageItemOwner
		vectors, calls int
		recoveryPage   bool
	}{
		{name: "paged text", source: manifest, owner: &imageItemOwner{}, vectors: 1, calls: 1},
		{name: "whole image needs vectors first", source: photo, owner: &imageItemOwner{images: true, maxResponse: 1}, vectors: 2, calls: 2, recoveryPage: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store := &vectorBaseline{
				pagedSegmentationStore: pagedSegmentationStore{
					lexicalMemoryBaseline: &lexicalMemoryBaseline{stored: map[string]content.Segmentation{}},
					pages:                 map[int]content.IngestionPage{},
				},
			}
			artifacts := &memoryArtifacts{byDerivation: map[string]content.Embedding{}, blobs: map[string][]byte{}}
			contents := content.Service{
				Materialization: &store.version, Receipts: &store.version, RecordStore: &store.version, Versions: &store.version,
				Baseline: store, Embeddings: artifacts, Blobs: baselineBlobs{tc.source, artifacts},
			}
			route := baselineRouting{generationRoute{generation: content.Generation{
				ID: "generation", SpaceID: photoSpace, ItemKeywordsProjected: true,
			}}}
			unavailable := errors.New("index unavailable")
			projection := &baselineProjection{nextErr: unavailable}
			service := processing.Service{
				Content: contents, Routing: route, Plugin: &processing.PluginDeriver{Content: contents, Plugin: tc.owner},
				Retrieval: retrieval.Indexer{Content: contents, Routing: route, Projection: projection},
			}

			if err := service.Run(ctx, "org", "receipt"); !errors.Is(err, unavailable) {
				t.Fatalf("first attempt: got %v, want index unavailable", err)
			}
			if store.promotions != 0 || len(artifacts.byDerivation) != tc.vectors {
				t.Fatalf("failed publication: promotions=%d stored vectors=%d, want 0 and %d", store.promotions, len(artifacts.byDerivation), tc.vectors)
			}
			if tc.recoveryPage {
				// Model a prior attempt that stopped after storing vectors and
				// before retiring the recovery page for the same input.
				store.pages[0] = content.IngestionPage{}
			}
			if err := service.Run(ctx, "org", "receipt"); err != nil {
				t.Fatalf("retry: %v", err)
			}
			calls := len(tc.owner.calls) + tc.owner.pageCalls
			if store.promotions != 1 || calls != tc.calls || len(projection.docs) != 2 || len(store.pages) > 0 {
				t.Fatalf("after retry: promotions=%d plugin calls=%d publications=%d recovery pages=%d, want 1, %d, 2 and 0", store.promotions, calls, len(projection.docs), len(store.pages), tc.calls)
			}
			for _, doc := range projection.docs {
				if len(doc.Embeddings) != tc.vectors || content.CheckCoverage(doc.Segmentation, route.generation, doc.Embeddings) != nil {
					t.Fatalf("publication carried %d vectors, want %d verified Stage-1 vectors covering the segments", len(doc.Embeddings), tc.vectors)
				}
				for _, vector := range doc.Embeddings {
					if !slices.Equal(vector.Vector, []float32{1, 0}) {
						t.Fatalf("published vector %v, want [1 0]", vector.Vector)
					}
				}
			}
		})
	}
}

type vectorBaseline struct {
	version baselineVersion
	pagedSegmentationStore
	promotions int
}

func (s *vectorBaseline) BaselineProgress(ctx context.Context, org, version, state, code string, quarantined bool) error {
	return s.version.BaselineProgress(ctx, org, version, state, code, quarantined)
}

func (s *vectorBaseline) Promote(context.Context, string, content.Segmentation, content.Generation) error {
	s.promotions++
	return nil
}

type baselineBlobs struct {
	source    content.Manifest
	artifacts *memoryArtifacts
}

func (b baselineBlobs) Put(ctx context.Context, org string, data []byte) (content.Blob, error) {
	return b.artifacts.Put(ctx, org, data)
}

func (b baselineBlobs) Read(ctx context.Context, blob content.Blob) ([]byte, error) {
	switch blob.Key {
	case "manifest":
		return json.Marshal(b.source)
	case "text":
		return []byte(content.NormalizedText(b.source)), nil
	}
	return b.artifacts.Read(ctx, blob)
}

type baselineRouting struct{ generationRoute }

func (baselineRouting) Authorize(context.Context, corpus.Scope, []string) error { return nil }

type baselineProjection struct {
	content.ProjectionWriter
	nextErr error
	docs    []retrieval.DocumentProjection
}

func (p *baselineProjection) Publish(context.Context, content.Generation, string, string, string, content.Version, content.Segmentation) error {
	return errors.New("baseline sent a lexical seed after deriving vectors")
}

func (p *baselineProjection) PublishDocuments(_ context.Context, _ content.Generation, _, _ string, docs []retrieval.DocumentProjection) error {
	p.docs = append(p.docs, docs...)
	err := p.nextErr
	p.nextErr = nil
	return err
}

// Slow successful work reports diagnostics even though it needs no retry.
func TestBaselineDeriveLogsOnlySlowSuccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		previous := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
		t.Cleanup(func() { slog.SetDefault(previous) })
		for _, delay := range []time.Duration{time.Second, 5 * time.Second} {
			store := &baselineVersion{}
			contents := content.Service{Materialization: store, Receipts: store, RecordStore: store, Versions: store, Blobs: store, Baseline: store}
			limiter := workqueue.NewBulkLimiter(workqueue.AIMDConfig{Initial: 12})
			owner := baselineOwner{delay: delay, before: func() { limiter.RecordOutcome(workqueue.DependencyTimeout) }}
			router := generationRoute{generation: content.Generation{ID: "generation", SpaceID: "example.baseline.text@1"}}
			s := processing.Service{Content: contents, Routing: router, Retrieval: baselineIndex{}, Plugin: &processing.PluginDeriver{Content: contents, Plugin: owner}}
			if err := s.Run(workqueue.WithBulkLimiter(t.Context(), limiter), "org", "receipt"); err != nil {
				t.Fatal(err)
			}
			got := strings.Count(logs.String(), "baseline derive timing")
			want := 0
			if delay == 5*time.Second {
				want = 1
			}
			if got != want {
				t.Fatalf("derive timing records after %v = %d, want %d: %s", delay, got, want, &logs)
			}
			if want == 1 {
				var event struct {
					Elapsed int `json:"elapsed_ms"`
					Limit   int `json:"bulk_limit_at_start"`
				}
				for line := range strings.SplitSeq(logs.String(), "\n") {
					if strings.Contains(line, "baseline derive timing") {
						if err := json.Unmarshal([]byte(line), &event); err != nil {
							t.Fatal(err)
						}
					}
				}
				if event.Elapsed != 5000 || event.Limit != 12 {
					t.Fatalf("derive timing = %+v, want 5000 ms and starting limit 12", event)
				}
			}
		}
	})
}
