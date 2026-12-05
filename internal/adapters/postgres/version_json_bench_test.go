package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/jackc/pgx/v5/pgxpool"
)

// BenchmarkVersionMetadata compares inline and offloaded Versions in the same
// disposable database. Run with -benchtime=1x and QUIVR_ADAPTER_CONFIG pointing
// at a PostgreSQL 17.12 user with CREATEDB. The S3 client uses a loopback fixture
// so this isolates the layout and excludes a deployed object's network latency.
func BenchmarkVersionMetadata(b *testing.B) {
	const n = 8000
	ctx := b.Context()
	pool := queueWorkPool(b, ctx)
	blobs, objects := newVersionObjectStore(b)
	var pg string
	if err := pool.QueryRow(ctx, "SHOW server_version").Scan(&pg); err != nil {
		b.Fatal(err)
	}
	b.Logf("PostgreSQL %s, %d Versions, 6 text-packed Parts per Version", pg, n)
	if err := Migrate(ctx, pool); err != nil {
		b.Fatal(err)
	}
	if err := EnsureIndexes(ctx, pool); err != nil {
		b.Fatal(err)
	}
	const org = "version-storage-measurement"
	seedQueueCorpus(b, ctx, pool, org)
	exec := func(sql string, args ...any) {
		b.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			b.Fatal(err)
		}
	}
	manifest := content.Manifest{Kind: "manifest"}
	for i := range 6 {
		part := content.Part{Key: fmt.Sprintf("section-%d", i+1), Role: "body",
			Content: content.Text{Kind: "text", Text: fmt.Sprintf("Section %d. %s", i+1, strings.Repeat("The ferry sailed at high tide. ", 6+i))}}
		manifest.Parts = append(manifest.Parts, part)
	}
	manifestRaw, err := json.Marshal(manifest)
	if err != nil {
		b.Fatal(err)
	}
	text := content.NormalizedText(manifest)
	textBlob, err := blobs.Put(ctx, org, []byte(text))
	if err != nil {
		b.Fatal(err)
	}
	manifestBlob, err := blobs.Put(ctx, org, manifestRaw)
	if err != nil {
		b.Fatal(err)
	}
	register := func(blob content.Blob) string {
		id := content.StableID("blob", org, blob.SHA256)
		exec("INSERT INTO content_blobs VALUES($1,$2,$3,$4,$5)", org, id, blob.Key, blob.SHA256, blob.Size)
		return id
	}
	textID, manifestID := register(textBlob), register(manifestBlob)
	exec(`INSERT INTO records(organization,id,corpus_id,namespace,record_key,current_version_id)
 SELECT $1,'record_'||encode(sha256(convert_to('record'||i,'UTF8')),'hex'),
 'corpus','articles',i::text,'version_'||encode(sha256(convert_to('version'||i,'UTF8')),'hex')
 FROM generate_series(1,$2::int) i`, org, n)
	exec(`WITH metadata AS MATERIALIZED (
 SELECT i, jsonb_build_object(
   'quivr.metadata',jsonb_build_object('schema_version','1','data',jsonb_build_object(
      'language','en','source_type','article','source','Harbor reports','published_at','2026-10-22T10:00:00Z','tags',
      (SELECT jsonb_agg('subject-'||encode(sha256(convert_to(i::text||':'||j,'UTF8')),'hex') ORDER BY j) FROM generate_series(1,49) j))),
   'example.editorial',jsonb_build_object('schema_version','1','data',jsonb_build_object('headline','Harbor traffic report','flags',jsonb_build_object('reviewed',true)))) AS extensions
 FROM generate_series(0,99) i
), provenance AS MATERIALIZED (
 SELECT i,jsonb_build_object('producer','fixture.importer','producer_version','1.0.0',
  'steps',(SELECT jsonb_agg(jsonb_build_object('step','source verification','sha256',encode(sha256(convert_to(i::text||':'||j,'UTF8')),'hex')) ORDER BY j) FROM generate_series(1,14) j)) AS data
 FROM generate_series(0,15) i
)
 INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,source_position,text_blob_id,manifest_blob_id,provenance,extensions,materialized_at,baseline_ready,processing)
 SELECT r.organization,r.current_version_id,r.id,'text',substr(r.current_version_id,9),1,'',$2,$3,p.data,m.extensions,now(),true,'idle'
 FROM records r JOIN metadata m ON m.i=(r.record_key::int%100) JOIN provenance p ON p.i=(r.record_key::int%16)
 WHERE r.organization=$1`, org, textID, manifestID)
	for _, part := range manifest.Parts {
		offset := strings.Index(text, part.Content.Text)
		if offset < 0 {
			b.Fatal("fixture Part absent from text pack")
		}
		exec(`INSERT INTO version_parts(organization,version_id,part_key,role,blob_id,pack_offset,pack_length)
 SELECT organization,id,$2,$3,$4,$5,$6 FROM record_versions WHERE organization=$1`,
			org, part.Key, part.Role, textID, offset, len(part.Content.Text))
	}
	var extensionsSize, provenanceSize int
	if err := pool.QueryRow(ctx, `SELECT avg(octet_length(extensions::text))::int,avg(octet_length(provenance::text))::int FROM record_versions`).Scan(&extensionsSize, &provenanceSize); err != nil {
		b.Fatal(err)
	}
	b.Logf("mean JSONB text bytes: extensions=%d provenance=%d", extensionsSize, provenanceSize)
	scope := corpus.Scope{Organization: org, Actions: []string{"content:read"}, Corpora: []string{"*"}}
	logger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer slog.SetDefault(logger)
	measure := func(phase string) {
		b.Helper()
		for _, table := range []string{"record_versions", "version_parts", "content_blobs"} {
			exec("VACUUM FULL " + table)
			exec("VACUUM ANALYZE " + table)
			var heapTOAST, indexes, total int64
			if err := pool.QueryRow(ctx, `SELECT pg_table_size($1::regclass), pg_indexes_size($1::regclass), pg_total_relation_size($1::regclass)`, table).Scan(&heapTOAST, &indexes, &total); err != nil {
				b.Fatal(err)
			}
			b.Logf("%s %s: heap/TOAST=%d indexes=%d total=%d bytes/Version=%.4f", phase, table, heapTOAST, indexes, total, float64(total)/n)
		}
		for _, cached := range []bool{false, true} {
			var cache *content.HydrationBlobCache
			if cached {
				cache = content.NewHydrationBlobCache(32 << 20)
			}
			contents := content.Service{Corpora: Store{Pool: pool}, RecordStore: RecordStore{Pool: pool},
				Versions: VersionStore{Pool: pool}, Blobs: blobs, BlobCache: cache}
			h := versionHTTP(b, pool, contents, scope)
			name := "uncached"
			if cached {
				name = "warm"
			}
			measureVersionHTTP(b, pool, h, objects, org, phase+" "+name)
		}
	}
	measure("inline")
	exec("INSERT INTO version_metadata_compaction(enabled) VALUES(true)")
	compactor := VersionMetadataCompactor{Pool: pool, Blobs: blobs}
	for scanned := 0; ; {
		visited, err := compactor.CompactBatch(ctx, 64)
		if err != nil {
			b.Fatal(err)
		}
		if visited == 0 {
			if scanned != n {
				b.Fatalf("compaction visited %d Versions, want %d", scanned, n)
			}
			break
		}
		scanned += visited
	}
	var offloaded int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM record_versions WHERE provenance='{}' AND extensions='{}'
 AND provenance_blob_id IS NOT NULL AND extensions_blob_id IS NOT NULL`).Scan(&offloaded); err != nil || offloaded != n {
		b.Fatalf("offloaded %d/%d Versions: %v", offloaded, n, err)
	}
	measure("offloaded")
}

func measureVersionHTTP(b *testing.B, pool *pgxpool.Pool, handler http.Handler, objects *versionObjectServer, org, label string) {
	b.Helper()
	ctx := context.Background()
	rows, err := pool.Query(ctx, `SELECT id,current_version_id FROM records WHERE organization=$1 AND record_key::int<=100 ORDER BY record_key::int`, org)
	if err != nil {
		b.Fatal(err)
	}
	var versions [][2]string
	for rows.Next() {
		var id [2]string
		if err := rows.Scan(&id[0], &id[1]); err != nil {
			rows.Close()
			b.Fatal(err)
		}
		versions = append(versions, id)
	}
	if err = rows.Err(); err != nil {
		b.Fatal(err)
	}
	request := func(id [2]string) time.Duration {
		r := versionHTTPRequest(ctx, id[0], id[1])
		w := httptest.NewRecorder()
		start := time.Now()
		handler.ServeHTTP(w, r)
		elapsed := time.Since(start)
		if w.Code != http.StatusOK {
			b.Fatalf("%s GET %s: %d %s", label, id[1], w.Code, w.Body)
		}
		return elapsed
	}
	for _, id := range versions {
		request(id)
	}
	firstGET := objects.gets.Load()
	var times []time.Duration
	for range 3 {
		for _, id := range versions {
			times = append(times, request(id))
		}
	}
	slices.Sort(times)
	b.Logf("%s GET Version: p50=%v p95=%v S3 GET/op=%.2f (n=%d)", label, times[len(times)/2], times[len(times)*95/100],
		float64(objects.gets.Load()-firstGET)/float64(len(times)), len(times))
}
