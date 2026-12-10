package postgres_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/app"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/processing"
	"github.com/The-Vibe-Company/quivr/migrations"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPackedVectorsReuseCanonicalPartialOutput(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool := postgres.MigratedAdapterPool(t, ctx)
	if err := app.BootstrapDatabase(ctx, pool, app.Config{}.DeploymentSpaces(nil)); err != nil {
		t.Fatal(err)
	}
	contract, err := migrations.Files.ReadFile("20261008T1710Z_compact_storage_only.sql")
	if err != nil {
		t.Fatal(err)
	}
	var retiredTables []string
	for _, line := range strings.Split(string(contract), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[0] == "DROP" && fields[1] == "TABLE" {
			retiredTables = append(retiredTables, strings.TrimSuffix(fields[2], ";"))
		}
	}
	if len(retiredTables) != 4 {
		t.Fatalf("contract retires %d tables, want 4", len(retiredTables))
	}
	countTables := func() int {
		t.Helper()
		var count int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM unnest($1::text[]) AS t(name) WHERE to_regclass(t.name) IS NOT NULL`, retiredTables).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	if got := countTables(); got != 4 {
		t.Fatalf("expand schema has %d contract targets, want 4", got)
	}
	if err := postgres.MigrateContracts(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if got := countTables(); got != 0 {
		t.Fatalf("contract left %d retired tables", got)
	}
	org := fmt.Sprintf("compact-vectors-%d-<>&\u2028\u2029", time.Now().UnixNano())
	scope := corpus.Scope{Organization: org, Actions: []string{"corpora:write", "content:write", "content:read"}, Corpora: []string{"*"}}
	c, _, err := (corpus.Service{Store: postgres.Store{Pool: pool}}).Create(ctx, scope, corpus.CreateInput{Key: "files", Name: "Vector files"})
	if err != nil {
		t.Fatal(err)
	}
	objects := &objectMemory{objects: map[string][]byte{}}
	stores := contentStores(pool)
	service := content.Service{Submissions: stores, Materialization: stores, Versions: stores, RecordStore: stores, Receipts: stores, Baseline: stores, Embeddings: stores, Blobs: objects}
	for _, scenario := range []struct {
		name          string
		partial, race bool
	}{{name: "fresh"}, {name: "partial", partial: true}, {name: "concurrent", race: true}} {
		partial := scenario.partial
		cmd := content.Command{Key: scenario.name, Source: content.Source{CorpusID: c.ID, Namespace: "example", RecordKey: scenario.name}, Content: content.Text{Kind: "text", Text: "First second"}}
		receipt, err := service.Accept(ctx, scope, cmd)
		if err != nil {
			t.Fatal(err)
		}
		if err = service.Materialize(ctx, org, receipt.ID); err != nil {
			t.Fatal(err)
		}
		v, err := service.ProcessingVersion(ctx, org, receipt.ID)
		if err != nil {
			t.Fatal(err)
		}
		seg, err := content.PluginSegmentation(org, v, "plugin:core.ingest@1.0.0", json.RawMessage(`{"producer":"example"}`), []content.SegmentInput{{PartKey: "body", Start: 0, End: 5, Provenance: json.RawMessage(`null`)}, {PartKey: "body", Start: 6, End: 12}})
		if err != nil {
			t.Fatal(err)
		}
		if err = service.SaveSegmentation(ctx, org, v, seg); err != nil {
			t.Fatal(err)
		}
		g, err := stores.Generation(ctx, org, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		space := content.VectorSpace{ID: g.SpaceID, Dimensions: 2}
		if err = pool.QueryRow(ctx, `SELECT manifest FROM vector_spaces WHERE id=$1`, space.ID).Scan(&space.Manifest); err != nil {
			t.Fatal(err)
		}
		data := []content.EmbeddingData{}
		for i, p := range seg.Segments {
			data = append(data, content.EmbeddingData{Artifact: content.EmbeddingInput(org, c.ID, v, seg, p, space, "plugin:core.ingest@1.0.0"), Vector: []float32{float32(1 + 2*i), float32(2 + 2*i)}})
		}
		originalID := ""
		if partial {
			original, err := service.SaveEmbeddingGroup(ctx, seg, space, data[:1])
			if err != nil {
				t.Fatal(err)
			}
			originalID = original[0].Artifact.ID
			data[0].Vector = []float32{9, 9}
		}
		before := len(objects.objects)
		var packed []content.EmbeddingData
		expectedVectors, expectedObjects := [][]float32{{1, 2}, {3, 4}}, 1
		if scenario.race {
			gated := &concurrentVectorBlobs{Blobs: objects, arrived: make(chan struct{}, 2), release: make(chan struct{})}
			service.Blobs = gated
			alternative := []content.EmbeddingData{{Artifact: data[0].Artifact, Vector: []float32{7, 8}}, {Artifact: data[1].Artifact, Vector: []float32{5, 6}}}
			type result struct {
				data []content.EmbeddingData
				err  error
			}
			results := make(chan result, 2)
			for _, candidate := range [][]content.EmbeddingData{data, alternative} {
				go func(candidate []content.EmbeddingData) {
					d, err := service.SaveEmbeddingGroup(ctx, seg, space, candidate)
					results <- result{d, err}
				}(candidate)
			}
			for range 2 {
				select {
				case <-gated.arrived:
				case <-ctx.Done():
					close(gated.release)
					t.Fatal(ctx.Err())
				}
			}
			close(gated.release)
			first, second := <-results, <-results
			if first.err != nil || second.err != nil {
				t.Fatalf("concurrent adoption %v %v", first.err, second.err)
			}
			packed = first.data
			if len(packed) != 2 || len(second.data) != 2 {
				t.Fatal("incomplete concurrent winner")
			}
			if packed[0].Vector[0] == 7 {
				expectedVectors = [][]float32{{7, 8}, {5, 6}}
			}
			for i := range packed {
				if packed[i].Artifact.ID != second.data[i].Artifact.ID || !slices.Equal(packed[i].Vector, second.data[i].Vector) {
					t.Fatal("concurrent writers did not adopt one canonical file")
				}
			}
			expectedObjects = 2 // The losing immutable upload is retained for guarded cleanup.
		} else {
			packed, err = service.SaveEmbeddingGroup(ctx, seg, space, data)
			if err != nil {
				t.Fatal(err)
			}
		}
		service.Blobs = objects
		var files int
		if err = pool.QueryRow(ctx, `SELECT count(*) FROM embedding_files f JOIN storage_organizations o ON o.id=f.organization_id WHERE o.organization=$1 AND f.segmentation_id=$2`, org, seg.ID).Scan(&files); err != nil {
			t.Fatal(err)
		}
		if files != 1 || len(objects.objects) != before+expectedObjects {
			t.Fatalf("files=%d additional objects=%d; want one current descriptor and bounded candidate uploads", files, len(objects.objects)-before)
		}
		if len(packed) != 2 || !slices.Equal(packed[0].Vector, expectedVectors[0]) || !slices.Equal(packed[1].Vector, expectedVectors[1]) {
			t.Fatalf("canonical partial output changed: %+v", packed)
		}
		if partial && packed[0].Artifact.ID != originalID {
			t.Fatal("conversion changed public artifact ID")
		}
		inputs := []content.Embedding{data[0].Artifact, data[1].Artifact}
		recovered, complete, err := service.LoadEmbeddingGroup(ctx, inputs)
		if err != nil || !complete || len(recovered) != 2 || !slices.Equal(recovered[0].Vector, expectedVectors[0]) || !slices.Equal(recovered[1].Vector, expectedVectors[1]) {
			t.Fatalf("stored group reuse: %+v complete=%v err=%v", recovered, complete, err)
		}
		// A new generation must recover the same float32s with the provider disabled.
		rebuildGeneration := g
		rebuildGeneration.ID = "rebuilt-generation"
		deriver := processing.PluginDeriver{Content: service, Plugin: storedVectorProvider{space: space, recipe: seg.Recipe}}
		_, reused, err := deriver.Derive(ctx, org, c.ID, v, rebuildGeneration)
		if err != nil || len(reused) != 2 || !slices.Equal(reused[0].Vector, expectedVectors[0]) || !slices.Equal(reused[1].Vector, expectedVectors[1]) || reused[0].Artifact.ID != packed[0].Artifact.ID {
			t.Fatalf("rebuild called disabled provider or changed vectors: %v %+v", err, reused)
		}

		if err = service.Promote(ctx, org, seg, g); err != nil {
			t.Fatal(err)
		}
		if err = service.CommitEnrichment(ctx, org, seg, g, packed); err != nil {
			t.Fatal(err)
		}
		if err = service.CommitEnrichment(ctx, org, seg, g, packed); err != nil {
			t.Fatal(err)
		}
		located, err := stores.Hydrate(ctx, scope, []content.Candidate{{SegmentID: seg.Segments[0].ID, GenerationID: g.ID}})
		if err != nil || located[0].EmbeddingID != packed[0].Artifact.ID {
			t.Fatalf("search hydration lost compact identity: %v %+v", err, located)
		}

		for _, reader := range []struct {
			name string
			load func() ([]content.Embedding, error)
		}{
			{"backfill", func() ([]content.Embedding, error) { return stores.CoveredEmbeddings(ctx, org, g.ID, seg) }},
			{"subscriptions", func() ([]content.Embedding, error) {
				_, artifacts, _, err := stores.SubscriptionEmbeddings(ctx, org, c.ID, v.ID)
				return artifacts, err
			}},
		} {
			artifacts, err := reader.load()
			if err != nil || len(artifacts) != 2 {
				t.Fatalf("%s metadata: %v %+v", reader.name, err, artifacts)
			}
			loaded, err := service.LoadEmbeddingData(ctx, artifacts)
			if err != nil {
				t.Fatalf("%s integrity: %v", reader.name, err)
			}
			for _, d := range loaded {
				i := slices.IndexFunc(packed, func(want content.EmbeddingData) bool { return want.Artifact.ID == d.Artifact.ID })
				if i < 0 || d.Artifact.DerivationID != packed[i].Artifact.DerivationID || !slices.Equal(d.Vector, packed[i].Vector) {
					t.Fatalf("%s identity/vector: %+v", reader.name, d)
				}
			}
		}

		var covered []byte
		if err = pool.QueryRow(ctx, `SELECT covered FROM compact_embedding_coverage WHERE file_id=$1 AND generation_id=$2`, packed[0].Artifact.File.ID, g.ID).Scan(&covered); err != nil {
			t.Fatal(err)
		}
		if !content.Present(covered, 0) || !content.Present(covered, 1) {
			t.Fatalf("coverage %v", covered)
		}
		if scenario.name == "fresh" {
			// Bitmap coverage counts passages, even though there is one file and
			// one Version. Replaying it must not count the file's bits twice.
			op, err := stores.AcceptRebuild(ctx, org, c.ID, "packed-rebuild", []byte(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			if _, err = stores.BeginRebuild(ctx, org, op.ID); err != nil {
				t.Fatal(err)
			}
			artifacts := []content.Embedding{packed[0].Artifact, packed[1].Artifact}
			for range 2 {
				if _, err = stores.CoverRebuild(ctx, org, op.ID, seg, artifacts); err != nil {
					t.Fatal(err)
				}
			}
			progress, err := stores.Operation(ctx, org, op.ID)
			if err != nil || progress.Counters["versions_covered"] != 1 || progress.Counters["passages_covered"] != 2 {
				t.Fatalf("compact rebuild counters: %+v %v", progress.Counters, err)
			}
		}

	}
}

// Only the external embedding boundary is disabled; storage/reuse is real.
type storedVectorProvider struct {
	space  content.VectorSpace
	recipe string
}

func (p storedVectorProvider) Descriptor() processing.IngestionDescriptor {
	return processing.IngestionDescriptor{Recipe: p.recipe, Producer: p.recipe, Spaces: []string{p.space.ID}, VectorSpaces: map[string]content.VectorSpace{p.space.ID: p.space}}
}
func (storedVectorProvider) SegmentAndEmbed(context.Context, string, string, content.Version, []string) ([]processing.PluginSegment, error) {
	return nil, errors.New("embedding provider disabled")
}

// The external object-store boundary holds both candidate uploads before SQL
// arbitration. This forces the race without sleeps or a production test seam.
type concurrentVectorBlobs struct {
	content.Blobs
	arrived chan struct{}
	release chan struct{}
}

func (b *concurrentVectorBlobs) Put(ctx context.Context, org string, raw []byte) (content.Blob, error) {
	blob, err := b.Blobs.Put(ctx, org, raw)
	if err == nil && bytes.HasPrefix(raw, []byte("QVEC")) {
		select {
		case b.arrived <- struct{}{}:
		default:
		}
		select {
		case <-b.release:
		case <-ctx.Done():
			return content.Blob{}, ctx.Err()
		}
	}
	return blob, err
}

// countedEmbeddingGroups counts group reads of the real store, which still
// reports the saved file ID.
type countedEmbeddingGroups struct {
	postgres.EmbeddingStore
	groupReads *atomic.Int64
}

func (c countedEmbeddingGroups) EmbeddingGroup(ctx context.Context, org, segmentation, space string) (content.EmbeddingFile, []content.Embedding, error) {
	c.groupReads.Add(1)
	return c.EmbeddingStore.EmbeddingGroup(ctx, org, segmentation, space)
}

// readbackEmbeddings hides SaveEmbeddingGroupID, as before it existed.
type readbackEmbeddings struct{ content.EmbeddingRepository }

type embeddingGroupFixture struct {
	org     string
	corpus  string
	stores  fixtureContentStores
	service content.Service
	space   content.VectorSpace
	version content.Version
}

// newEmbeddingGroupFixture publishes one Version of the given number of words.
func newEmbeddingGroupFixture(tb testing.TB, ctx context.Context, pool *pgxpool.Pool, words int) embeddingGroupFixture {
	tb.Helper()
	org := fmt.Sprintf("zero-readback-%d", time.Now().UnixNano())
	scope := corpus.Scope{Organization: org, Actions: []string{"corpora:write", "content:write", "content:read"}, Corpora: []string{"*"}}
	c, _, err := (corpus.Service{Store: postgres.Store{Pool: pool}}).Create(ctx, scope, corpus.CreateInput{Key: "vectors", Name: "Vectors"})
	if err != nil {
		tb.Fatal(err)
	}
	stores := contentStores(pool)
	service := content.Service{Submissions: stores, Materialization: stores, Versions: stores, RecordStore: stores, Receipts: stores, Baseline: stores, Embeddings: stores, Blobs: stores.objects}
	text := make([]string, words)
	for i := range text {
		text[i] = "w" + strconv.Itoa(i)
	}
	receipt, err := service.Accept(ctx, scope, content.Command{Key: "v", Source: content.Source{CorpusID: c.ID, Namespace: "example", RecordKey: "v"}, Content: content.Text{Kind: "text", Text: strings.Join(text, " ")}})
	if err != nil {
		tb.Fatal(err)
	}
	if err = service.Materialize(ctx, org, receipt.ID); err != nil {
		tb.Fatal(err)
	}
	v, err := service.ProcessingVersion(ctx, org, receipt.ID)
	if err != nil {
		tb.Fatal(err)
	}
	g, err := stores.Generation(ctx, org, c.ID)
	if err != nil {
		tb.Fatal(err)
	}
	space := content.VectorSpace{ID: g.SpaceID, Dimensions: 2}
	if err = pool.QueryRow(ctx, `SELECT manifest FROM vector_spaces WHERE id=$1`, space.ID).Scan(&space.Manifest); err != nil {
		tb.Fatal(err)
	}
	return embeddingGroupFixture{org: org, corpus: c.ID, stores: stores, service: service, space: space, version: v}
}

// segment saves one segmentation of every word under a recipe and returns
// its vectors.
func (f embeddingGroupFixture) segment(tb testing.TB, ctx context.Context, recipe string) (content.Segmentation, []content.EmbeddingData) {
	tb.Helper()
	text := f.version.Manifest.Parts[0].Content.Text
	var inputs []content.SegmentInput
	for start := 0; start < len(text); {
		end := strings.IndexByte(text[start:], ' ')
		if end < 0 {
			end = len(text) - start
		}
		inputs = append(inputs, content.SegmentInput{PartKey: "body", Start: start, End: start + end})
		start += end + 1
	}
	seg, err := content.PluginSegmentation(f.org, f.version, recipe, json.RawMessage(`{"producer":"example"}`), inputs)
	if err != nil {
		tb.Fatal(err)
	}
	if err = f.service.SaveSegmentation(ctx, f.org, f.version, seg); err != nil {
		tb.Fatal(err)
	}
	data := make([]content.EmbeddingData, len(seg.Segments))
	for i, p := range seg.Segments {
		data[i] = content.EmbeddingData{Artifact: content.EmbeddingInput(f.org, f.corpus, f.version, seg, p, f.space, recipe), Vector: []float32{float32(i) + 0.5, -float32(i)}}
	}
	return seg, data
}

// SaveEmbeddingGroup no longer reads the group or its vector file back after
// committing: what it returns equals the stored group as EmbeddingGroup and
// LoadEmbeddingData read it, including the durable file ID, and it sends the
// readback statement fewer.
func TestSaveEmbeddingGroupZeroReadbackMatchesStoredGroup(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	pool, statements := countedPool(t, ctx)
	f := newEmbeddingGroupFixture(t, ctx, pool, 5)
	var groupReads atomic.Int64
	objects := &readCounter{Blobs: f.stores.objects}
	fast := content.Service{Embeddings: countedEmbeddingGroups{f.stores.EmbeddingStore, &groupReads}, Blobs: objects}
	seg, data := f.segment(t, ctx, "plugin:core.ingest@1.0.0")
	for _, tc := range []struct {
		name  string
		data  []content.EmbeddingData
		reads int64 // reads of the stored group being adopted
	}{{"fresh", data[1:3], 0}, {"adopting a partial group", data, 1}} {
		groups, reads := groupReads.Load(), objects.reads.Load()
		got, err := fast.SaveEmbeddingGroup(ctx, seg, f.space, tc.data)
		if err != nil {
			t.Fatal(err)
		}
		if g, r := groupReads.Load()-groups, objects.reads.Load()-reads; g != 1 || r != tc.reads {
			t.Fatalf("%s: %d group reads and %d object reads, want 1 and %d", tc.name, g, r, tc.reads)
		}
		_, stored, err := f.stores.EmbeddingGroup(ctx, f.org, seg.ID, f.space.ID)
		if err != nil {
			t.Fatal(err)
		}
		want, err := f.service.LoadEmbeddingData(ctx, stored)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: returned rows differ from the stored group:\n got %+v\nwant %+v", tc.name, got, want)
		}
		var fileID int64
		if err = pool.QueryRow(ctx, `SELECT f.id FROM embedding_files f JOIN storage_organizations o ON o.id=f.organization_id WHERE o.organization=$1 AND f.segmentation_id=$2`, f.org, seg.ID).Scan(&fileID); err != nil {
			t.Fatal(err)
		}
		if fileID == 0 || got[0].Artifact.File.ID != fileID {
			t.Fatalf("%s: file ID %d, want %d", tc.name, got[0].Artifact.File.ID, fileID)
		}
	}

	// A stale expected digest saves nothing and reports no ID.
	file, artifacts, err := f.stores.EmbeddingGroup(ctx, f.org, seg.ID, f.space.ID)
	if err != nil {
		t.Fatal(err)
	}
	if id, saved, err := f.stores.SaveEmbeddingGroupID(ctx, file, f.space, artifacts, "stale"); id != 0 || saved || err != nil {
		t.Fatalf("stale save: id=%d saved=%v err=%v", id, saved, err)
	}

	rowTuple := func() string {
		t.Helper()
		var tuple string
		if err := pool.QueryRow(ctx, `SELECT ctid::text FROM embedding_files WHERE id=$1`, file.ID).Scan(&tuple); err != nil {
			t.Fatal(err)
		}
		return tuple
	}
	beforeReplay := rowTuple()
	if id, saved, err := f.stores.SaveEmbeddingGroupID(ctx, file, f.space, artifacts, file.Blob.SHA256); id != file.ID || !saved || err != nil {
		t.Fatalf("idempotent replay: id=%d saved=%v err=%v, want id=%d and saved", id, saved, err, file.ID)
	}
	if afterReplay := rowTuple(); afterReplay != beforeReplay {
		t.Fatalf("idempotent replay rewrote the file tuple: %s → %s", beforeReplay, afterReplay)
	}

	// The same fresh save through the readback sends one statement more: EmbeddingGroup.
	cost := func(svc content.Service, recipe string) int64 {
		seg, data := f.segment(t, ctx, recipe)
		before := statements.n.Load()
		if _, err := svc.SaveEmbeddingGroup(ctx, seg, f.space, data); err != nil {
			t.Fatal(err)
		}
		return statements.n.Load() - before
	}
	zero := cost(fast, "plugin:core.ingest@1.0.1")
	readback := cost(content.Service{Embeddings: readbackEmbeddings{f.stores}, Blobs: objects}, "plugin:core.ingest@1.0.2")
	if readback-zero != 1 {
		t.Fatalf("readback save sent %d statements, zero-readback %d; want 1 fewer", readback, zero)
	}
}

func TestSaveEmbeddingGroupRollsBackAfterCallerCancellation(t *testing.T) {
	parallelAdapterTest(t)
	ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	pool, _ := countedPool(t, ctx)
	f := newEmbeddingGroupFixture(t, ctx, pool, 2)
	seg, _ := f.segment(t, ctx, "plugin:core.ingest@1.0.0")

	caller, cancel := context.WithCancel(ctx)
	defer cancel()
	trace := &cancelEmbeddingSetup{cancel: cancel}
	cfg := pool.Config()
	cfg.MaxConns = 1
	cfg.ConnConfig.Tracer = trace
	writer, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()

	file := content.EmbeddingFile{
		Organization: f.org, CorpusID: f.corpus, VersionID: f.version.ID,
		SegmentationID: seg.ID, SpaceID: f.space.ID,
	}
	store := postgres.EmbeddingStore{Pool: writer}
	if id, saved, err := store.SaveEmbeddingGroupID(caller, file, f.space, nil, "stale"); id != 0 || saved || err != nil {
		t.Fatalf("stale save: id=%d saved=%v err=%v", id, saved, err)
	}
	if trace.pid == 0 || !errors.Is(caller.Err(), context.Canceled) {
		t.Fatal("setup did not cancel the caller with an open transaction")
	}
	var reused uint32
	if err := writer.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&reused); err != nil {
		t.Fatal(err)
	}
	if reused != trace.pid {
		t.Fatalf("pool replaced backend %d with %d instead of rolling back", trace.pid, reused)
	}
}

type cancelEmbeddingSetup struct {
	statementCounter
	cancel context.CancelFunc
	pid    uint32
}

func (s *cancelEmbeddingSetup) TraceBatchEnd(_ context.Context, conn *pgx.Conn, data pgx.TraceBatchEndData) {
	// Cancel after the setup batch has finished communicating, with the
	// transaction still open and the stale-digest check about to refuse.
	if data.Err == nil && conn.PgConn().TxStatus() == 'T' {
		s.pid = conn.PgConn().PID()
		s.cancel()
	}
}

func TestSaveEmbeddingGroupReinternsResetDictionaryKeys(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	pool := postgres.MigratedAdapterPool(t, ctx)
	if err := app.BootstrapDatabase(ctx, pool, app.Config{}.DeploymentSpaces(nil)); err != nil {
		t.Fatal(err)
	}
	f := newEmbeddingGroupFixture(t, ctx, pool, 2)
	svc := content.Service{Embeddings: f.stores.EmbeddingStore, Blobs: f.stores.objects}
	seg, data := f.segment(t, ctx, "plugin:bench.before-reset@1.0.0")
	if _, err := svc.SaveEmbeddingGroup(ctx, seg, f.space, data); err != nil {
		t.Fatal(err)
	}
	var oldOrg, oldSpace int64
	if err := pool.QueryRow(ctx, `SELECT organization_id,space_id FROM embedding_files WHERE segmentation_id=$1`, seg.ID).Scan(&oldOrg, &oldSpace); err != nil {
		t.Fatal(err)
	}
	// Keep the same pool and advance both sequences so the previous cache
	// entry has different numeric identities from the rebuilt dictionaries.
	if _, err := pool.Exec(ctx, `TRUNCATE embedding_files, compact_embeddings, storage_segments, storage_organizations, storage_spaces`); err != nil {
		t.Fatal(err)
	}
	seg, data = f.segment(t, ctx, "plugin:bench.after-reset@1.0.0")
	got, err := svc.SaveEmbeddingGroup(ctx, seg, f.space, data)
	if err != nil {
		t.Fatal(err)
	}
	var newOrg, newSpace int64
	if err := pool.QueryRow(ctx, `SELECT organization_id,space_id FROM embedding_files WHERE id=$1`, got[0].Artifact.File.ID).Scan(&newOrg, &newSpace); err != nil {
		t.Fatal(err)
	}
	_, stored, err := f.stores.EmbeddingGroup(ctx, f.org, seg.ID, f.space.ID)
	if err != nil || newOrg == oldOrg || newSpace == oldSpace || len(stored) != len(got) {
		t.Fatalf("reset dictionary org/space %d/%d → %d/%d, read %d of %d artifacts: %v", oldOrg, oldSpace, newOrg, newSpace, len(stored), len(got), err)
	}
	for i, row := range stored {
		if row.ID != got[i].Artifact.ID {
			t.Fatalf("ordinal %d has artifact %q, want %q", i, row.ID, got[i].Artifact.ID)
		}
	}
}

func TestSaveEmbeddingGroupRejectsIncompleteDictionaries(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	pool := postgres.MigratedAdapterPool(t, ctx)
	if err := app.BootstrapDatabase(ctx, pool, app.Config{}.DeploymentSpaces(nil)); err != nil {
		t.Fatal(err)
	}
	// PostgreSQL normally reports invisible unique conflicts itself. Suppress
	// one allocation in the writer session to exercise the missing-row guards.
	if _, err := pool.Exec(ctx, `CREATE FUNCTION skip_embedding_dictionary_insert() RETURNS trigger
 LANGUAGE plpgsql AS $$
 BEGIN
   IF current_setting('application_name') = TG_TABLE_NAME THEN RETURN NULL; END IF;
   RETURN NEW;
 END $$;
 CREATE TRIGGER skip_org BEFORE INSERT ON storage_organizations
 FOR EACH ROW EXECUTE FUNCTION skip_embedding_dictionary_insert();
 CREATE TRIGGER skip_segment BEFORE INSERT ON storage_segments
 FOR EACH ROW EXECUTE FUNCTION skip_embedding_dictionary_insert();`); err != nil {
		t.Fatal(err)
	}
	for _, isolation := range []string{"repeatable read", "serializable"} {
		for _, dictionary := range []struct {
			table, message string
		}{
			{"storage_organizations", "embedding dictionary keys missing from transaction snapshot"},
			{"storage_segments", "embedding segment keys missing from transaction snapshot"},
		} {
			t.Run(isolation+"/"+dictionary.table, func(t *testing.T) {
				f := newEmbeddingGroupFixture(t, ctx, pool, 2)
				seg, data := f.segment(t, ctx, "plugin:bench.guard@1.0.0")
				// Use independent pools so the test does not change the default
				// isolation or trigger behavior of the fixture connections.
				cfg := pool.Config()
				cfg.ConnConfig.RuntimeParams["default_transaction_isolation"] = isolation
				cfg.ConnConfig.RuntimeParams["application_name"] = dictionary.table
				writer, err := pgxpool.NewWithConfig(ctx, cfg)
				if err != nil {
					t.Fatal(err)
				}
				defer writer.Close()
				if dictionary.table == "storage_organizations" {
					if _, err := pool.Exec(ctx, `DELETE FROM storage_organizations WHERE organization=$1`, f.org); err != nil {
						t.Fatal(err)
					}
				}
				svc := content.Service{Embeddings: postgres.EmbeddingStore{Pool: writer}, Blobs: f.stores.objects}
				_, err = svc.SaveEmbeddingGroup(ctx, seg, f.space, data)
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Code != "40001" || pgErr.Message != dictionary.message {
					t.Fatalf("incomplete %s in %s: got %v, want SQLSTATE 40001 (%s)", dictionary.table, isolation, err, dictionary.message)
				}
				var committed int
				if err := pool.QueryRow(ctx, `SELECT count(*) FROM embedding_files WHERE segmentation_id=$1`, seg.ID).Scan(&committed); err != nil || committed != 0 {
					t.Fatalf("failed save left %d file descriptors: %v", committed, err)
				}
			})
		}
	}
}

// BenchmarkSaveEmbeddingGroup saves fresh 32-row groups through the readback a
// repository without SaveEmbeddingGroupID needs and through the zero-readback
// save. Objects are in memory: each object read saved is an object storage GET
// saved on top of the measured time.
func BenchmarkSaveEmbeddingGroup(b *testing.B) {
	ctx := context.Background()
	pool, statements := countedPool(b, ctx)
	f := newEmbeddingGroupFixture(b, ctx, pool, 32)
	objects := &readCounter{Blobs: f.stores.objects}
	var recipes atomic.Int64 // every save is of a fresh group
	for _, mode := range []string{"readback", "zero-readback"} {
		b.Run(mode+"/rows=32", func(b *testing.B) {
			var repo content.EmbeddingRepository = f.stores.EmbeddingStore
			if mode == "readback" {
				repo = readbackEmbeddings{repo}
			}
			svc := content.Service{Embeddings: repo, Blobs: objects}
			segs := make([]content.Segmentation, b.N)
			data := make([][]content.EmbeddingData, b.N)
			for i := range b.N {
				segs[i], data[i] = f.segment(b, ctx, fmt.Sprintf("plugin:bench.%d@1.0.0", recipes.Add(1)))
			}
			b.ReportAllocs()
			before, reads := statements.n.Load(), objects.reads.Load()
			b.ResetTimer()
			for i := range b.N {
				if _, err := svc.SaveEmbeddingGroup(ctx, segs[i], f.space, data[i]); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(statements.n.Load()-before)/float64(b.N), "pg-stmts/op")
			b.ReportMetric(float64(objects.reads.Load()-reads)/float64(b.N), "object-reads/op")
		})
	}
}

// TestEmbeddingGroupReadsMatchBatchReads owns the single-file read contract:
// EmbeddingGroup returns what EmbeddingGroups returns for the same
// Segmentation, a file without compact rows yields the file and no
// artifacts, an absent file is corpus.ErrNotFound, and a derivation that does
// not decode fails both reads.
func TestEmbeddingGroupReadsMatchBatchReads(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	pool, statements := countedPool(t, ctx)
	f := newEmbeddingGroupFixture(t, ctx, pool, 4)
	save := func(recipe string) content.Segmentation {
		t.Helper()
		seg, data := f.segment(t, ctx, recipe)
		if _, err := f.service.SaveEmbeddingGroup(ctx, seg, f.space, data); err != nil {
			t.Fatal(err)
		}
		return seg
	}
	single := func(id string) (content.EmbeddingFile, []content.Embedding, error) {
		t.Helper()
		before := statements.n.Load()
		file, artifacts, err := f.stores.EmbeddingGroup(ctx, f.org, id, f.space.ID)
		if n := statements.n.Load() - before; n != 1 {
			t.Fatalf("EmbeddingGroup sent %d statements, want 1", n)
		}
		return file, artifacts, err
	}
	parity := func(name, id string, want int) {
		t.Helper()
		file, artifacts, err := single(id)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		groups, err := f.stores.EmbeddingGroups(ctx, f.org, []string{id}, f.space.ID)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		g, ok := groups[id]
		if !ok || len(artifacts) != want || file.ID == 0 || file.Blob.SHA256 == "" {
			t.Fatalf("%s: file %+v with %d artifacts (batch found=%v), want %d", name, file, len(artifacts), ok, want)
		}
		if !reflect.DeepEqual(file, g.File) || !reflect.DeepEqual(artifacts, g.Artifacts) {
			t.Fatalf("%s: single read differs from batch read:\n got %+v %+v\nwant %+v %+v", name, file, artifacts, g.File, g.Artifacts)
		}
		// The derivation fields come from the stored JSON keys.
		for i, e := range artifacts {
			var source, input string
			var inputBytes int
			if err := pool.QueryRow(ctx, `SELECT derivation->>'normalized_content_sha256',derivation->>'model_input_sha256',
 COALESCE(octet_length(derivation->>'model_input'),0) FROM segments WHERE organization=$1 AND id=$2`, f.org, e.SegmentID).Scan(&source, &input, &inputBytes); err != nil {
				t.Fatal(err)
			}
			if e.Ordinal != i || e.File == nil || e.File.ID != file.ID || source == "" || input == "" ||
				e.SourceSHA != source || e.InputSHA != input || e.InputBytes != inputBytes {
				t.Fatalf("%s: artifact %d = %+v, want derivation %s %s %d", name, i, e, source, input, inputBytes)
			}
		}
	}

	full := save("plugin:core.ingest@1.0.0")
	if _, err := pool.Exec(ctx, `UPDATE segments SET derivation=jsonb_set(derivation,'{model_input}','"query: w1"')
 WHERE organization=$1 AND id=$2`, f.org, full.Segments[1].ID); err != nil {
		t.Fatal(err)
	}
	parity("full group", full.ID, 4)

	empty := save("plugin:core.ingest@1.0.1")
	if _, err := pool.Exec(ctx, `DELETE FROM compact_embeddings e USING embedding_files f, storage_organizations o
 WHERE e.file_id=f.id AND o.id=f.organization_id AND o.organization=$1 AND f.segmentation_id=$2`, f.org, empty.ID); err != nil {
		t.Fatal(err)
	}
	parity("file without compact rows", empty.ID, 0)
	if _, artifacts, _ := single(empty.ID); artifacts != nil {
		t.Fatalf("file without compact rows returned non-nil artifacts %#v", artifacts)
	}

	if _, artifacts, err := single("absent-segmentation"); !errors.Is(err, corpus.ErrNotFound) || artifacts != nil {
		t.Fatalf("absent file: artifacts %v, err %v; want corpus.ErrNotFound", artifacts, err)
	}
	if groups, err := f.stores.EmbeddingGroups(ctx, f.org, []string{"absent-segmentation"}, f.space.ID); err != nil || len(groups) != 0 {
		t.Fatalf("absent batch: %v, %v", groups, err)
	}

	// jsonb only stores well-formed JSON; a derivation field of the wrong
	// type is the malformed document a read can meet.
	if _, err := pool.Exec(ctx, `UPDATE segments SET derivation=jsonb_set(derivation,'{model_input}','5')
 WHERE organization=$1 AND id=$2`, f.org, full.Segments[2].ID); err != nil {
		t.Fatal(err)
	}
	var typeErr *json.UnmarshalTypeError
	if _, artifacts, err := single(full.ID); !errors.As(err, &typeErr) || artifacts != nil {
		t.Fatalf("malformed derivation: artifacts %v, err %v; want a JSON type error", artifacts, err)
	}
	if groups, err := f.stores.EmbeddingGroups(ctx, f.org, []string{full.ID}, f.space.ID); !errors.As(err, &typeErr) || groups != nil {
		t.Fatalf("malformed derivation in batch: %v, %v; want a JSON type error", groups, err)
	}
}

// BenchmarkEmbeddingGroupRead reads one stored group through the single-file
// read and the batch read. Compare against the parent commit with
// -benchmem; pg-stmts/op counts round trips that loopback timing hides.
func BenchmarkEmbeddingGroupRead(b *testing.B) {
	ctx := context.Background()
	pool, statements := countedPool(b, ctx)
	for _, rows := range []int{32, 256} {
		f := newEmbeddingGroupFixture(b, ctx, pool, rows)
		seg, data := f.segment(b, ctx, "plugin:core.ingest@1.0.0")
		if _, err := f.service.SaveEmbeddingGroup(ctx, seg, f.space, data); err != nil {
			b.Fatal(err)
		}
		reads := map[string]func() error{
			"EmbeddingGroup": func() error {
				_, artifacts, err := f.stores.EmbeddingGroup(ctx, f.org, seg.ID, f.space.ID)
				if err == nil && len(artifacts) != rows {
					err = fmt.Errorf("%d artifacts, want %d", len(artifacts), rows)
				}
				return err
			},
			"EmbeddingGroups": func() error {
				groups, err := f.stores.EmbeddingGroups(ctx, f.org, []string{seg.ID}, f.space.ID)
				if err == nil && len(groups[seg.ID].Artifacts) != rows {
					err = fmt.Errorf("%d artifacts, want %d", len(groups[seg.ID].Artifacts), rows)
				}
				return err
			},
		}
		for _, name := range []string{"EmbeddingGroup", "EmbeddingGroups"} {
			read := reads[name]
			b.Run(fmt.Sprintf("%s/rows=%d", name, rows), func(b *testing.B) {
				b.ReportAllocs()
				before := statements.n.Load()
				for b.Loop() {
					if err := read(); err != nil {
						b.Fatal(err)
					}
				}
				b.ReportMetric(float64(statements.n.Load()-before)/float64(b.N), "pg-stmts/op")
			})
		}
	}
}
