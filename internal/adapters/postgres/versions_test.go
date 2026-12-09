package postgres_test

import (
	"context"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// statementCounter counts the SQL statements a pool sends, batch members
// included and transaction control excluded.
type statementCounter struct{ n atomic.Int64 }

func (c *statementCounter) count(sql string) {
	switch strings.ToLower(strings.TrimSpace(sql)) {
	case "begin", "commit", "rollback":
	default:
		c.n.Add(1)
	}
}
func (c *statementCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	c.count(d.SQL)
	return ctx
}
func (*statementCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
func (*statementCounter) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	return ctx
}
func (c *statementCounter) TraceBatchQuery(_ context.Context, _ *pgx.Conn, d pgx.TraceBatchQueryData) {
	c.count(d.SQL)
}
func (*statementCounter) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

// countedPool connects to the suite's bootstrapped database, counting statements.
func countedPool(tb testing.TB, ctx context.Context) (*pgxpool.Pool, *statementCounter) {
	tb.Helper()
	config := postgres.AdapterPoolConfig(tb, ctx)
	counter := &statementCounter{}
	config.ConnConfig.Tracer = counter
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(pool.Close)
	return pool, counter
}

// readCounter counts verified object reads.
type readCounter struct {
	content.Blobs
	reads atomic.Int64
}

func (r *readCounter) Read(ctx context.Context, b content.Blob) ([]byte, error) {
	r.reads.Add(1)
	return r.Blobs.Read(ctx, b)
}

type canonicalFixture struct {
	stores   fixtureContentStores
	service  content.Service
	objects  *readCounter
	org      string
	corpusID string
	versions []content.Version // in acceptance order
}

// seedCanonicalVersions publishes n Versions through the real acceptance and
// materialization path. Every third one is a second revision of the previous
// Record, and Records alternate an ACL and Provenance.
func seedCanonicalVersions(tb testing.TB, ctx context.Context, pool *pgxpool.Pool, n int) canonicalFixture {
	tb.Helper()
	org := fmt.Sprintf("canonical-versions-%d", time.Now().UnixNano())
	scope := corpus.Scope{Organization: org, Actions: []string{"corpora:write", "content:write", "content:read"}, Corpora: []string{"*"}}
	c, _, err := (corpus.Service{Store: postgres.Store{Pool: pool}}).Create(ctx, scope, corpus.CreateInput{Key: "canonical", Name: "Canonical versions"})
	if err != nil {
		tb.Fatal(err)
	}
	stores := contentStores(pool)
	objects := &readCounter{Blobs: stores.objects}
	service := content.Service{Submissions: stores, Materialization: stores, Versions: stores, RecordStore: stores, Receipts: stores, Blobs: objects}
	f := canonicalFixture{stores: stores, service: service, objects: objects, org: org, corpusID: c.ID}
	for i := range n {
		record := i
		if i%3 == 2 {
			record = i - 1
		}
		cmd := content.Command{Key: "k" + strconv.Itoa(i), Source: content.Source{CorpusID: c.ID, Namespace: "example", RecordKey: "r" + strconv.Itoa(record)},
			Position: fmt.Sprintf("%08d", i), Content: content.Text{Kind: "text", Text: "Canonical body " + strconv.Itoa(i)}}
		if record%2 == 0 {
			cmd.ACL = []string{"group:even"}
			cmd.Provenance = map[string]any{"position": float64(i)}
		}
		receipt, err := service.Accept(ctx, scope, cmd)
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
		f.versions = append(f.versions, v)
	}
	return f
}

func (f canonicalFixture) ids() []string {
	ids := make([]string, len(f.versions))
	for i, v := range f.versions {
		ids[i] = v.ID
	}
	return ids
}

// CanonicalVersions reads many Versions' canonical columns in one statement,
// equal to Version's, and leaves the columns it skips zero. Duplicate and
// unknown IDs are harmless; invisible Versions are omitted as Version hides them.
func TestCanonicalVersionsMatchVersionInOneStatement(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	pool, statements := countedPool(t, ctx)
	f := seedCanonicalVersions(t, ctx, pool, 6)
	ids := append(f.ids(), f.versions[0].ID, "unknown-version")
	before := statements.n.Load()
	got, err := f.stores.CanonicalVersions(ctx, f.org, ids)
	if err != nil {
		t.Fatal(err)
	}
	if n := statements.n.Load() - before; n != 1 {
		t.Fatalf("CanonicalVersions sent %d statements, want 1", n)
	}
	if len(got) != len(f.versions) {
		t.Fatalf("got %d Versions, want %d", len(got), len(f.versions))
	}
	byID := map[string]content.StoredVersion{}
	for _, v := range got {
		byID[v.ID] = v
	}
	for _, v := range f.versions {
		want, err := f.stores.Version(ctx, f.org, v.RecordID, v.ID)
		if err != nil {
			t.Fatal(err)
		}
		if want.TextBlob.Key == "" || want.Availability.State == "" {
			t.Fatalf("%s: Version did not read the skipped columns: %+v", v.ID, want)
		}
		want.TextBlob, want.Availability, want.Processing, want.Diagnostics = content.Blob{}, content.Availability{}, content.Processing{}, nil
		if !reflect.DeepEqual(byID[v.ID], want) {
			t.Fatalf("%s:\n got %+v\nwant %+v", v.ID, byID[v.ID], want)
		}
	}
	if got, err := f.stores.CanonicalVersions(ctx, f.org, nil); err != nil || len(got) != 0 {
		t.Fatalf("no IDs: %v %v", got, err)
	}

	// Delegated visibility hides the ACL'd Versions, as Version does.
	visible := visibility.WithPrincipals(ctx, []string{"group:odd"})
	got, err = f.stores.CanonicalVersions(visible, f.org, ids)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) == len(f.versions) {
		t.Fatalf("visibility kept all %d Versions, want the ACL'd ones hidden", len(got))
	}
	for _, v := range got {
		if len(v.RecordACL) != 0 {
			t.Fatalf("%s visible without its principal", v.ID)
		}
	}
	for _, v := range f.versions {
		_, err := f.stores.Version(visible, f.org, v.RecordID, v.ID)
		found := false
		for _, g := range got {
			found = found || g.ID == v.ID
		}
		if (err == nil) != found {
			t.Fatalf("%s: Version err=%v, CanonicalVersions found=%v", v.ID, err, found)
		}
	}
}

// TrustedVersionsContent returns what TrustedVersion returns for each Version
// (except the fields it does not read) with one statement and one Manifest
// read per Version, where TrustedVersion needs several statements and reads
// the normalized text too.
func TestTrustedVersionsContentMatchesTrustedVersion(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	pool, statements := countedPool(t, ctx)
	f := seedCanonicalVersions(t, ctx, pool, 6)
	before, reads := statements.n.Load(), f.objects.reads.Load()
	got, err := f.service.TrustedVersionsContent(ctx, f.org, f.corpusID, f.ids())
	if err != nil {
		t.Fatal(err)
	}
	if n, r := statements.n.Load()-before, f.objects.reads.Load()-reads; n != 1 || r != int64(len(f.versions)) {
		t.Fatalf("%d statements and %d object reads, want 1 and %d", n, r, len(f.versions))
	}
	for _, v := range f.versions {
		want, err := f.service.TrustedVersion(ctx, f.org, f.corpusID, v.RecordID, v.ID)
		if err != nil {
			t.Fatal(err)
		}
		want.Availability, want.Processing, want.Diagnostics, want.Relations = content.Availability{}, content.Processing{}, nil, nil
		if !reflect.DeepEqual(got[v.ID], want) {
			t.Fatalf("%s:\n got %+v\nwant %+v", v.ID, got[v.ID], want)
		}
	}
	if got, err := f.service.TrustedVersionsContent(ctx, f.org, "another-corpus", f.ids()); err != nil || len(got) != 0 {
		t.Fatalf("read Versions outside the Corpus: %d %v", len(got), err)
	}
}

// BenchmarkCanonicalVersionsBatch reads N=32 Versions' canonical content
// serially through TrustedVersion and in one batch through
// TrustedVersionsContent. Objects are in memory: each object read saved is an
// object storage GET saved on top of the measured time.
func BenchmarkCanonicalVersionsBatch(b *testing.B) {
	ctx := context.Background()
	pool, statements := countedPool(b, ctx)
	f := seedCanonicalVersions(b, ctx, pool, 32)
	ids := f.ids()
	for _, mode := range []string{"serial", "batched"} {
		b.Run(mode+"/N=32", func(b *testing.B) {
			b.ReportAllocs()
			before, reads := statements.n.Load(), f.objects.reads.Load()
			for range b.N {
				if mode == "serial" {
					for _, v := range f.versions {
						if _, err := f.service.TrustedVersion(ctx, f.org, f.corpusID, v.RecordID, v.ID); err != nil {
							b.Fatal(err)
						}
					}
					continue
				}
				got, err := f.service.TrustedVersionsContent(ctx, f.org, f.corpusID, ids)
				if err != nil || len(got) != len(ids) {
					b.Fatal(len(got), err)
				}
			}
			b.ReportMetric(float64(statements.n.Load()-before)/float64(b.N), "pg-stmts/op")
			b.ReportMetric(float64(f.objects.reads.Load()-reads)/float64(b.N), "object-reads/op")
		})
	}
}
