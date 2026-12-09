package postgres_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Concurrent same-key creation owns Corpus idempotency on both unique keys.
// The Corpus ID derives from the request key, so a competitor can pass the
// request-key check and then meet an in-flight row on the primary key
// (OpenBoard #8131). The open transaction below holds that row under a
// provisional request key: the state a racing INSERT sees between the two
// index entries of its competitor. Identical requests must converge on one
// Corpus and a changed payload must stay an idempotency conflict.
func TestConcurrentCorpusCreationConverges(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool := adapterPool(t, ctx)
	org := fmt.Sprintf("adapter-corpus-create-%d", time.Now().UnixNano())
	same := corpus.CreateInput{Key: "same", Name: "Same"}
	first, _, err := (postgres.Store{Pool: pool}).Create(ctx, org, same)
	if err != nil {
		t.Fatal(err)
	}
	var canonical, retrieval []byte
	var name string
	if err = pool.QueryRow(ctx, `DELETE FROM corpora WHERE organization=$1 AND id=$2 RETURNING canonical_request,name,retrieval`, org, first.ID).Scan(&canonical, &name, &retrieval); err != nil {
		t.Fatal(err)
	}
	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(context.Background())
	if _, err = holder.Exec(ctx, `INSERT INTO corpora(organization,id,request_key,canonical_request,name,retrieval) VALUES($1,$2,'provisional',$3,$4,$5)`, org, first.ID, canonical, name, retrieval); err != nil {
		t.Fatal(err)
	}

	cfg := pool.Config()
	cfg.MaxConns = 9
	cfg.ConnConfig.RuntimeParams["application_name"] = org
	competing, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer competing.Close()
	type result struct {
		c        corpus.Corpus
		conflict bool
		err      error
	}
	identical := make(chan result, 8)
	for range cap(identical) {
		go func() {
			c, conflict, err := (postgres.Store{Pool: competing}).Create(ctx, org, same)
			identical <- result{c, conflict, err}
		}()
	}
	changed := make(chan result, 1)
	go func() {
		c, conflict, err := (postgres.Store{Pool: competing}).Create(ctx, org, corpus.CreateInput{Key: same.Key, Name: "Changed"})
		changed <- result{c, conflict, err}
	}()
	// Observe every competitor blocked on the open row, not elapsed time.
	for {
		var waiting int
		if err = pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND application_name=$1 AND wait_event_type='Lock'`, org).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting == cap(identical)+1 {
			break
		}
		select {
		case r := <-identical:
			t.Fatalf("identical request escaped the open row: %+v", r)
		case r := <-changed:
			t.Fatalf("changed request escaped the open row: %+v", r)
		default:
		}
	}
	if _, err = holder.Exec(ctx, `UPDATE corpora SET request_key=$3 WHERE organization=$1 AND id=$2`, org, first.ID, same.Key); err != nil {
		t.Fatal(err)
	}
	if err = holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for range cap(identical) {
		r := <-identical
		if r.err != nil || r.conflict || r.c.ID != first.ID || r.c.Name != same.Name {
			t.Fatalf("identical concurrent creation: got %+v conflict=%v err=%v, want Corpus %s %q", r.c, r.conflict, r.err, first.ID, same.Name)
		}
	}
	if r := <-changed; r.err != nil || !r.conflict || r.c.ID != first.ID {
		t.Fatalf("changed payload under the same key: got %+v conflict=%v err=%v, want idempotency conflict on %s", r.c, r.conflict, r.err, first.ID)
	}
	var rows int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM corpora WHERE organization=$1`, org).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("Corpora for %s: %d %v, want 1", org, rows, err)
	}
}
