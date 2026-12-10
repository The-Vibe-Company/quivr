package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// spaceExchanges counts the client/server exchanges of contexts marked with
// countExchanges: a statement or a whole pipelined batch is one.
type spaceExchanges struct{ n atomic.Int64 }

type countExchanges struct{}

func (c *spaceExchanges) count(ctx context.Context) {
	if ctx.Value(countExchanges{}) != nil {
		c.n.Add(1)
	}
}

func (c *spaceExchanges) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.count(ctx)
	return ctx
}
func (*spaceExchanges) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
func (c *spaceExchanges) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	c.count(ctx)
	return ctx
}
func (*spaceExchanges) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}
func (*spaceExchanges) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData)     {}

// reformatted is the same JSON document with other spacing and key order.
func reformatted(t *testing.T, raw json.RawMessage) json.RawMessage {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	out, err := json.MarshalIndent(doc, "", "    ")
	if err != nil {
		t.Fatal(err)
	}
	if string(out) == string(raw) {
		t.Fatalf("reformatting %s kept its bytes", raw)
	}
	return out
}

// Registration costs a fixed number of exchanges whatever the number of
// spaces, and keeps the per-space rules: the first refused space in the
// given order decides the error and nothing is written, manifests compare as
// jsonb, an undescribed row takes its first description, a repeated id meets
// what the earlier entry wrote, and every omitted space retires.
func TestSpaceRegistrationBatch(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	trace := &spaceExchanges{}
	cfg := postgres.AdapterPoolConfig(t, ctx)
	cfg.ConnConfig.Tracer = trace
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	restoreRegistry(t, ctx, pool)
	store := postgres.SpaceStore{Pool: pool}
	prefix := fmt.Sprintf("example.batch%d", time.Now().UnixNano())
	space := func(owner, name string, dimensions int, role string) content.RegisteredSpace {
		return pluginSpace(owner, prefix+"."+name, dimensions, role)
	}
	register := func(spaces ...content.RegisteredSpace) (int64, error) {
		trace.n.Store(0)
		err := store.RegisterSpaces(context.WithValue(ctx, countExchanges{}, true), spaces)
		return trace.n.Load(), err
	}
	row := func(id string) (role, version string, dimensions int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT role,owner_plugin_version,dimensions FROM vector_spaces WHERE id=$1`, id).Scan(&role, &version, &dimensions); err != nil {
			t.Fatalf("registry row %s: %v", id, err)
		}
		return role, version, dimensions
	}

	one := space("example.words", "one", 4, content.SpaceServed)
	single, err := register(one)
	if err != nil {
		t.Fatal(err)
	}
	many := []content.RegisteredSpace{one}
	for i := range 6 {
		many = append(many, space("example.words", fmt.Sprint("many", i), 4, content.SpaceEvaluation))
	}
	// Half of them are new and half already registered.
	if _, err = register(many[:4]...); err != nil {
		t.Fatal(err)
	}
	several, err := register(many...)
	if err != nil {
		t.Fatal(err)
	}
	// BEGIN, lock, promotions, lookup, writes and retirement, COMMIT.
	if single != 6 || several != single {
		t.Fatalf("registering 1 space took %d exchanges and %d spaces %d, want 6 each", single, len(many), several)
	}

	// The first refused space in the given order decides, and the earlier
	// accepted spaces stay unwritten.
	upgraded := many[1]
	upgraded.OwnerPluginVersion = "0.9.0"
	resized := space("example.words", "many2", 8, content.SpaceEvaluation)
	stolen := space("example.other", "many3", 4, content.SpaceEvaluation)
	for _, c := range []struct {
		order []content.RegisteredSpace
		want  error
		id    string
	}{
		{[]content.RegisteredSpace{upgraded, resized, stolen}, content.ErrSpaceChanged, resized.ID},
		{[]content.RegisteredSpace{upgraded, stolen, resized}, content.ErrSpaceOwner, stolen.ID},
	} {
		_, err = register(c.order...)
		var refused *content.SpaceError
		if !errors.As(err, &refused) || !errors.Is(err, c.want) || refused.Space != c.id {
			t.Fatalf("registering %s, %s, %s: %v, want %v for %s", c.order[0].ID, c.order[1].ID, c.order[2].ID, err, c.want, c.id)
		}
		if _, version, _ := row(upgraded.ID); version != many[1].OwnerPluginVersion {
			t.Fatalf("a refused registration wrote %s version %s", upgraded.ID, version)
		}
	}

	// Manifests compare as jsonb, not bytes.
	same := upgraded
	same.Manifest = reformatted(t, upgraded.Manifest)
	if _, err = register(one, same); err != nil {
		t.Fatalf("a reformatted manifest: %v", err)
	}
	if role, version, _ := row(same.ID); role != content.SpaceEvaluation || version != "0.9.0" {
		t.Fatalf("%s registered as %s version %s", same.ID, role, version)
	}
	described := same
	var doc map[string]any
	if err = json.Unmarshal(same.Manifest, &doc); err != nil {
		t.Fatal(err)
	}
	doc["description"] = "another"
	if described.Manifest, err = json.Marshal(doc); err != nil {
		t.Fatal(err)
	}
	if _, err = register(one, described); !errors.Is(err, content.ErrSpaceChanged) {
		t.Fatalf("another description under the same version: %v", err)
	}

	// An undescribed row (saved before the registry) takes any owner's first
	// description, but still only its own manifest.
	bare := space("example.other", "bare", 4, content.SpaceEvaluation)
	if _, err = pool.Exec(ctx, `INSERT INTO vector_spaces(id,manifest) VALUES($1,$2)`, bare.ID, reformatted(t, bare.Manifest)); err != nil {
		t.Fatal(err)
	}
	if _, err = register(one, bare); err != nil {
		t.Fatalf("describing a bare row: %v", err)
	}
	if role, _, dimensions := row(bare.ID); role != content.SpaceEvaluation || dimensions != 4 {
		t.Fatalf("bare row became %s with %d dimensions", role, dimensions)
	}

	// A repeated id meets the row its earlier entry wrote.
	fresh := space("example.words", "fresh", 4, content.SpaceEvaluation)
	if _, err = register(one, fresh, fresh); err != nil {
		t.Fatalf("a repeated new space: %v", err)
	}
	again := space("example.words", "again", 4, content.SpaceEvaluation)
	if _, err = register(one, again, space("example.words", "again", 6, content.SpaceEvaluation)); !errors.Is(err, content.ErrSpaceChanged) {
		t.Fatalf("a repeated new space with other dimensions: %v", err)
	}
	if err = pool.QueryRow(ctx, `SELECT 1 FROM vector_spaces WHERE id=$1`, again.ID).Scan(new(int)); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("a refused registration inserted %s: %v", again.ID, err)
	}

	// Every space the deployment omits retires; the declared ones keep
	// their role.
	if _, err = register(one, fresh); err != nil {
		t.Fatal(err)
	}
	rows, err := pool.Query(ctx, `SELECT id FROM vector_spaces WHERE role<>'retired' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	active, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if want := slices.Sorted(slices.Values([]string{one.ID, fresh.ID})); !slices.Equal(active, want) {
		t.Fatalf("active spaces %v, want %v", active, want)
	}
	if role, _, _ := row(one.ID); role != content.SpaceServed {
		t.Fatalf("%s became %s", one.ID, role)
	}
}
