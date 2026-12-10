package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/jackc/pgx/v5"
)

func generationShardsInsert(t *testing.T, ctx context.Context, q querier, id, spaces string) {
	t.Helper()
	if _, err := q.Exec(ctx, `INSERT INTO projection_generations(id,collection,profile_version,active,space_id,organization,corpus_id,source_namespace_projected,spaces,spaces_projected,metadata_projected,item_keywords_projected,modality_projected)
 VALUES($1,'QuivrTextV5','profile',false,'space-a','org-shards','corpus-shards',true,$2::jsonb,true,true,true,true)`, id, spaces); err != nil {
		t.Fatal(err)
	}
}

// The resolver reads the count a generation records, sees a row its caller
// has not committed when the caller binds its transaction, and fails closed
// for a generation it cannot see, so the projection never remembers a
// guess.
func TestGenerationShardCountReadsRecordedCountAndFailsClosed(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := MigratedAdapterPool(t, ctx)
	store := ProjectionStore{Pool: pool}

	generationShardsInsert(t, ctx, pool, "generation-legacy", `[{"id":"space-a","metric":"cosine","index":{"quantization":"rq-8"}}]`)
	generationShardsInsert(t, ctx, pool, "generation-sharded", `[{"id":"space-a","metric":"cosine","index":{"quantization":"rq-8","shard_count":8}},{"id":"space-b","metric":"cosine"}]`)
	for id, want := range map[string]int{"generation-legacy": 1, "generation-sharded": 8} {
		if got, err := store.GenerationShardCount(ctx, id); err != nil || got != want {
			t.Fatalf("%s: %d, %v; want %d", id, got, err, want)
		}
	}
	if got, err := store.GenerationShardCount(ctx, "generation-absent"); !errors.Is(err, corpus.ErrNotFound) || got != 0 {
		t.Fatalf("absent generation: %d, %v; want a not-found error", got, err)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	generationShardsInsert(t, ctx, tx, "generation-uncommitted", `[{"id":"space-a","metric":"cosine","index":{"quantization":"rq-8","shard_count":4}}]`)
	if _, err := store.GenerationShardCount(ctx, "generation-uncommitted"); !errors.Is(err, corpus.ErrNotFound) {
		t.Fatalf("another connection saw an uncommitted generation: %v", err)
	}
	if got, err := store.GenerationShardCount(withProjectionTx(ctx, pool, tx), "generation-uncommitted"); err != nil || got != 4 {
		t.Fatalf("bound transaction: %d, %v; want 4", got, err)
	}
}

// Spaces carried into a built generation record its count, never the
// registry's current one.
func TestCarrySpacesKeepsTheGenerationShardCount(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := MigratedAdapterPool(t, ctx)
	if _, err := pool.Exec(ctx, `INSERT INTO vector_spaces(id,manifest,name,version,owner_plugin_id,owner_plugin_version,model,dimensions,metric,indexes,query_modalities,role,vector_index)
 VALUES('space-new','{}','space','1','','','model',3,'cosine','{text}','{text}','served','{"quantization":"rq-8","shard_count":16}'),
       ('space-bare','{}','space','1','','','model',3,'cosine','{text}','{text}','served',NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id, spaces string
		want       int
	}{
		{"generation-four", `[{"id":"space-a","metric":"cosine","index":{"quantization":"rq-8","shard_count":4}}]`, 4},
		{"generation-one", `[{"id":"space-a","metric":"cosine","index":{"quantization":"rq-8"}}]`, 1},
	} {
		generationShardsInsert(t, ctx, pool, tc.id, tc.spaces)
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		g, err := scanGeneration(ctx, tx, tc.id)
		if err != nil {
			t.Fatal(err)
		}
		g, err = carrySpaces(ctx, tx, g, []string{"space-new", "space-bare"})
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if len(g.Spaces) != 3 {
			t.Fatalf("%s: carried spaces %+v", tc.id, g.Spaces)
		}
		if got := g.ShardCount(); got != tc.want {
			t.Fatalf("%s: shard count after carry %d, want %d", tc.id, got, tc.want)
		}
		// The registry records 16; the generation's own count wins, and an
		// unsharded generation records none.
		wantRecorded := tc.want
		if tc.want == 1 {
			wantRecorded = 0
		}
		carried := g.Spaces[2]
		if carried.ID != "space-new" || carried.Index == nil || carried.Index.ShardCount != wantRecorded {
			t.Fatalf("%s: carried entry %+v, want shard_count %d", tc.id, carried.Index, wantRecorded)
		}
		if g.Spaces[1].ID != "space-bare" || g.Spaces[1].Index != nil {
			t.Fatalf("%s: index-less entry changed: %+v", tc.id, g.Spaces[1])
		}
		if got, err := (ProjectionStore{Pool: pool}).GenerationShardCount(ctx, tc.id); err != nil || got != tc.want {
			t.Fatalf("%s: resolver reads %d, %v after carry", tc.id, got, err)
		}
	}
}

func scanGeneration(ctx context.Context, tx pgx.Tx, id string) (content.Generation, error) {
	g := content.Generation{ID: id}
	var raw []byte
	if err := tx.QueryRow(ctx, `SELECT collection,spaces FROM `+effectiveGenerationsSQL+` g WHERE g.id=$1`, id).Scan(&g.Collection, &raw); err != nil {
		return g, err
	}
	spaces, err := scanSpaces(raw)
	g.Spaces = spaces
	return g, err
}
