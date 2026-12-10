package postgres_test

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/app"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestSubscriptionEmbeddingsReadsOneSnapshotInOneQuery owns the
// SubscriptionEmbeddings contract: a missing Corpus or generation is
// corpus.ErrNotFound, an uncovered Version has no artifacts and a zero total,
// a partially covered Version counts every segment but returns only covered
// artifacts, and a fully covered Version returns its artifacts in segment
// order. Each read is exactly one PostgreSQL statement.
func TestSubscriptionEmbeddingsReadsOneSnapshotInOneQuery(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool := postgres.MigratedAdapterPool(t, ctx)
	counter := &subscriptionQueryCounter{}
	cfg := pool.Config().Copy()
	cfg.ConnConfig.Tracer = counter
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)
	projections := postgres.ProjectionStore{Pool: traced}
	organization := fmt.Sprintf("subscription-vectors-%d", time.Now().UnixNano())
	read := func(t *testing.T, corpusID, versionID string) (content.Generation, []content.Embedding, int, error) {
		t.Helper()
		before := counter.queries.Load()
		g, artifacts, total, err := projections.SubscriptionEmbeddings(ctx, organization, corpusID, versionID)
		if queries := counter.queries.Load() - before; queries != 1 {
			t.Fatalf("SubscriptionEmbeddings ran %d queries, want 1", queries)
		}
		return g, artifacts, total, err
	}
	notFound := func(t *testing.T, corpusID string) {
		t.Helper()
		g, artifacts, total, err := read(t, corpusID, "missing-version")
		if !errors.Is(err, corpus.ErrNotFound) || !errors.Is(err, pgx.ErrNoRows) || artifacts != nil || total != 0 || g.ID != "" {
			t.Fatalf("missing route = %+v %+v %d %v, want corpus.ErrNotFound", g, artifacts, total, err)
		}
	}

	scope := corpus.Scope{Organization: organization, Actions: []string{"corpora:write", "content:write", "content:read"}, Corpora: []string{"*"}}
	var generations int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM projection_generations`).Scan(&generations); err != nil {
		t.Fatal(err)
	}
	c, _, err := (corpus.Service{Store: postgres.Store{Pool: pool}}).Create(ctx, scope, corpus.CreateInput{Key: "articles", Name: "Articles"})
	if err != nil {
		t.Fatal(err)
	}
	if generations == 0 {
		t.Run("missing generation", func(t *testing.T) { notFound(t, c.ID) })
	}
	if err := app.BootstrapDatabase(ctx, pool, app.Config{}.DeploymentSpaces(nil)); err != nil {
		t.Fatal(err)
	}
	t.Run("missing corpus", func(t *testing.T) { notFound(t, "missing-corpus") })

	stores := contentStores(pool)
	service := content.Service{Submissions: stores, Materialization: stores, Versions: stores, RecordStore: stores, Receipts: stores, Baseline: stores, Embeddings: stores, Blobs: &objectMemory{objects: map[string][]byte{}}}
	routed, err := stores.Generation(ctx, scope.Organization, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	space := content.VectorSpace{ID: routed.SpaceID, Dimensions: 2}
	if err := pool.QueryRow(ctx, `SELECT manifest FROM vector_spaces WHERE id=$1`, space.ID).Scan(&space.Manifest); err != nil {
		t.Fatal(err)
	}
	// Segments are submitted out of segment order so the read must sort them.
	version := func(key string) (content.Version, content.Segmentation) {
		t.Helper()
		receipt, err := service.Accept(ctx, scope, content.Command{Key: key, Source: content.Source{CorpusID: c.ID, Namespace: "example", RecordKey: key}, Content: content.Text{Kind: "text", Text: "First second third"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := service.Materialize(ctx, scope.Organization, receipt.ID); err != nil {
			t.Fatal(err)
		}
		v, err := service.ProcessingVersion(ctx, scope.Organization, receipt.ID)
		if err != nil {
			t.Fatal(err)
		}
		seg, err := content.PluginSegmentation(scope.Organization, v, "plugin:core.ingest@1.0.0", json.RawMessage(`{"producer":"example"}`),
			[]content.SegmentInput{{PartKey: "body", Start: 13, End: 18}, {PartKey: "body", Start: 0, End: 5}, {PartKey: "body", Start: 6, End: 12}})
		if err != nil {
			t.Fatal(err)
		}
		if err := service.SaveSegmentation(ctx, scope.Organization, v, seg); err != nil {
			t.Fatal(err)
		}
		return v, seg
	}

	t.Run("uncovered version", func(t *testing.T) {
		v, _ := version("uncovered")
		g, artifacts, total, err := read(t, c.ID, v.ID)
		if err != nil || artifacts != nil || total != 0 || g.ID != routed.ID || g.SpaceID != routed.SpaceID {
			t.Fatalf("uncovered = %+v %+v %d %v, want routed generation, no artifacts and zero total", g, artifacts, total, err)
		}
	})

	v, seg := version("covered")
	data := make([]content.EmbeddingData, len(seg.Segments))
	for i, p := range seg.Segments {
		data[i] = content.EmbeddingData{Artifact: content.EmbeddingInput(scope.Organization, c.ID, v, seg, p, space, "plugin:core.ingest@1.0.0"), Vector: []float32{float32(i + 1), 1}}
	}
	packed, err := service.SaveEmbeddingGroup(ctx, seg, space, data)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Promote(ctx, scope.Organization, seg, routed); err != nil {
		t.Fatal(err)
	}
	if err := service.CommitEnrichment(ctx, scope.Organization, seg, routed, packed); err != nil {
		t.Fatal(err)
	}
	ordered := slices.Clone(seg.Segments)
	slices.SortFunc(ordered, func(a, b content.Segment) int {
		return cmp.Or(cmp.Compare(a.PartKey, b.PartKey), cmp.Compare(a.Start, b.Start), cmp.Compare(a.ID, b.ID))
	})
	artifactOf := func(segmentID string) content.Embedding {
		i := slices.IndexFunc(packed, func(d content.EmbeddingData) bool { return d.Artifact.SegmentID == segmentID })
		if i < 0 {
			t.Fatalf("no artifact for segment %s", segmentID)
		}
		return packed[i].Artifact
	}
	check := func(t *testing.T, want []content.Segment) {
		t.Helper()
		g, artifacts, total, err := read(t, c.ID, v.ID)
		if err != nil || g.ID != routed.ID || g.SpaceID != space.ID || total != len(ordered) || len(artifacts) != len(want) {
			t.Fatalf("covered = %+v total=%d artifacts=%d %v, want %d of %d", g, total, len(artifacts), err, len(want), len(ordered))
		}
		for i, s := range want {
			got, expected := artifacts[i], artifactOf(s.ID)
			if got.SegmentID != s.ID || got.ID != expected.ID || got.DerivationID != expected.DerivationID || got.SpaceID != space.ID || got.VersionID != v.ID || got.CorpusID != c.ID {
				t.Fatalf("artifact %d = %+v, want segment %s artifact %s", i, got, s.ID, expected.ID)
			}
		}
	}
	t.Run("full coverage in segment order", func(t *testing.T) { check(t, ordered) })
	t.Run("partial coverage counts every segment", func(t *testing.T) {
		dropped := artifactOf(ordered[1].ID)
		if _, err := pool.Exec(ctx, `UPDATE compact_embedding_coverage SET covered=set_bit(covered,$3,0) WHERE file_id=$1 AND generation_id=$2`, dropped.File.ID, routed.ID, dropped.Ordinal); err != nil {
			t.Fatal(err)
		}
		check(t, []content.Segment{ordered[0], ordered[2]})
	})
}

// subscriptionQueryCounter counts pgx statements, one per round trip here.
type subscriptionQueryCounter struct{ queries atomic.Int64 }

func (c *subscriptionQueryCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.queries.Add(1)
	return ctx
}

func (*subscriptionQueryCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
