package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/transport/httpapi"
	"github.com/The-Vibe-Company/quivr/internal/uploads"
	"github.com/jackc/pgx/v5/pgxpool"
)

// BenchmarkFacetHTTP uses the public handler, real routing and warm PostgreSQL
// connections. To compare revisions, run the same fixture against each revision.
func BenchmarkFacetHTTP(b *testing.B) {
	const records = 12000
	const org = "facet-benchmark"
	const key = "facet-benchmark-key-0123456789abcdef"
	const cid = "corpus_050df891154a62d11debda21e9834339e6bf275a1b6a708022bcbc17ae69eb26"
	const generation = "generation_57dfd592a7f60aab437497e9979c27a2f62728851f44df3a3b8ac21afab92ce6"

	logger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	b.Cleanup(func() { slog.SetDefault(logger) })
	ctx := b.Context()
	pool := queueWorkPool(b, ctx)
	if err := Migrate(ctx, pool); err != nil {
		b.Fatal(err)
	}
	if err := EnsureIndexes(ctx, pool); err != nil {
		b.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		b.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			b.Fatal(err)
		}
	}
	seedQueueCorpus(b, ctx, pool, org)
	exec(`UPDATE corpora SET id=$2 WHERE organization=$1`, org, cid)
	exec(`INSERT INTO projection_generations(id,collection,profile_version,active,metadata_projected)
 VALUES($1,'FacetBenchmark','benchmark',true,true)`, generation)
	exec(`INSERT INTO records(organization,id,corpus_id,namespace,record_key,current_version_id)
 SELECT $1,'record_'||encode(sha256(convert_to('record'||i,'UTF8')),'hex'),
        $2,'articles',i::text,'version_'||encode(sha256(convert_to('version'||i,'UTF8')),'hex')
 FROM generate_series(1,$3::int) i`, org, cid, records)
	exec(`INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,source_position,provenance,text_blob_id,manifest_blob_id,baseline_ready)
 SELECT organization,current_version_id,id,'text',current_version_id,1,'','{}','blob','blob',true FROM records WHERE organization=$1`, org)
	exec(`INSERT INTO version_parts(organization,version_id,part_key,role,blob_id)
 SELECT organization,id,'body','text','blob' FROM record_versions WHERE organization=$1`, org)
	exec(`INSERT INTO segmentations(organization,id,version_id,recipe,digest)
 SELECT organization,id,id,'benchmark',id FROM record_versions WHERE organization=$1`, org)
	exec(`INSERT INTO segments(organization,id,segmentation_id,version_id,part_key,start_offset,end_offset,text_sha256,derivation)
 SELECT organization,current_version_id,current_version_id,current_version_id,'body',0,1,current_version_id,
 jsonb_build_object('modality',CASE WHEN record_key::int%4=0 THEN 'image' ELSE 'text' END) FROM records WHERE organization=$1`, org)
	exec(`INSERT INTO projection_coverage(organization,version_id,generation_id,segmentation_id,role)
 SELECT organization,id,$2,id,'served' FROM record_versions WHERE organization=$1`, org, generation)
	// Spread publication over realistic batches. Subjects have 16 repeated
	// dictionary entries per Record, including one duplicate array member and
	// an additional selective tag on 1% of the Records.
	for first := 1; first <= records; first += 500 {
		exec(`INSERT INTO projection_metadata(organization,version_id,generation_id,data)
 SELECT organization,current_version_id,$2,jsonb_build_object(
   'metadata.language',CASE WHEN record_key::int%3=0 THEN 'fr' ELSE 'en' END,
   'metadata.published_at',to_char(timestamp '2026-01-01'+(record_key::int%90)*interval '1 day','YYYY-MM-DD"T"HH24:MI:SS"Z"'),
   'metadata.subjects',(SELECT jsonb_agg('subject-'||((record_key::int+i)%160)) FROM generate_series(0,15) i)
     || to_jsonb('subject-'||(record_key::int%160))
     || CASE WHEN record_key::int%100=0 THEN '["exceptional"]'::jsonb ELSE '[]'::jsonb END)
 FROM records WHERE organization=$1 AND record_key::int BETWEEN $3 AND $4`, org, generation, first, first+499)
	}
	exec("VACUUM ANALYZE")
	var version string
	if err := pool.QueryRow(ctx, "SHOW server_version").Scan(&version); err != nil {
		b.Fatal(err)
	}
	b.Logf("PostgreSQL %s, %d Records", version, records)
	var hasCompactPostings bool
	if err := pool.QueryRow(ctx, "SELECT to_regclass('facet_postings') IS NOT NULL").Scan(&hasCompactPostings); err != nil {
		b.Fatal(err)
	}
	for _, relations := range [][]string{
		{"projection_metadata_filter_values"},
		{"facet_scopes", "facet_fields", "facet_values", "facet_versions", "facet_postings", "facet_legacy_retirement"},
	} {
		var relation, indexes, total int64
		err := pool.QueryRow(ctx, `SELECT coalesce(sum(pg_table_size(oid)),0),coalesce(sum(pg_indexes_size(oid)),0),
 coalesce(sum(pg_total_relation_size(oid)),0) FROM pg_class WHERE oid IN
 (SELECT to_regclass(name) FROM unnest($1::text[]) AS tbl(name))`, relations).Scan(&relation, &indexes, &total)
		if err != nil {
			b.Fatal(err)
		}
		if total != 0 {
			b.Logf("%v: heap/TOAST=%d indexes=%d total=%d bytes/Record=%.4f", relations, relation, indexes, total, float64(total)/records)
		}
	}
	counter := &hybridLeanQueryCounter{}
	cfg := pool.Config().Copy()
	cfg.ConnConfig.Tracer = counter
	observed, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		b.Fatal(err)
	}
	defer observed.Close()

	store := RecordStore{Pool: observed}
	fields := []content.FacetField{}
	for _, field := range corpus.CommonFilterFields() {
		fields = append(fields, content.FacetField{Field: field.Name, Type: field.Type})
	}
	if err = store.refreshFacetSnapshot(ctx, org, cid, generation, fields); err != nil {
		b.Fatal(err)
	}
	handler, err := httpapi.New(Store{Pool: observed}, content.Service{Facets: store},
		retrieval.Service{Routing: ProjectionStore{Pool: observed}}, uploads.Service{},
		map[string]corpus.Scope{key: {Organization: org, Actions: []string{"content:read"}, Corpora: []string{"*"}}},
		[]byte("benchmark-cursor-key-0123456789abcdef"))
	if err != nil {
		b.Fatal(err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()

	const fieldRequest = `"fields":[{"field":"metadata.language"},{"field":"metadata.subjects"},{"field":"metadata.published_at","interval":"month"}]`
	const selectMetadata = `"filter":{"metadata":[{"field":"metadata.subjects","any_of":["exceptional"]}]}`
	for _, tc := range []struct {
		name, params string
		total        int64
		snapshot     bool
	}{
		{"unfiltered-fast", `"accuracy":"fast"`, records, true},
		{"image-fast", `"accuracy":"fast","modality":"image"`, records / 4, hasCompactPostings},
		{"image-exact", `"accuracy":"exact","modality":"image"`, records / 4, false},
		{"filtered-exact", `"accuracy":"exact",` + selectMetadata, records / 100, false},
	} {
		b.Run(tc.name, func(b *testing.B) {
			body := fmt.Sprintf(`{"corpus_ids":[%q],%s,%s}`, cid, fieldRequest, tc.params)
			run := func(ctx context.Context) []byte {
				b.Helper()
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/v0/facets", strings.NewReader(body))
				if err != nil {
					b.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer "+key)
				req.Header.Set("Content-Type", "application/json")
				res, err := server.Client().Do(req)
				if err != nil {
					b.Fatal(err)
				}
				data, err := io.ReadAll(res.Body)
				res.Body.Close()
				if err != nil || res.StatusCode != http.StatusOK {
					b.Fatalf("status=%d body=%s error=%v", res.StatusCode, data, err)
				}
				return data
			}
			var warm struct {
				Items []content.Facet
				AsOf  string `json:"as_of"`
			}
			if err := json.Unmarshal(run(b.Context()), &warm); err != nil || len(warm.Items) != 3 {
				b.Fatalf("invalid warmup: %#v (%v)", warm, err)
			}
			var total int64
			for _, bucket := range warm.Items[0].Buckets {
				total += bucket.Count
			}
			if total != tc.total {
				b.Fatalf("warmup total=%d, want %d", total, tc.total)
			}
			if actual := warm.AsOf != ""; actual != tc.snapshot {
				b.Fatalf("snapshot=%t, want %t for %s", actual, tc.snapshot, tc.name)
			}
			b.Logf("snapshot=%t", tc.snapshot)
			counter.queries.Store(0)
			for b.Loop() {
				run(b.Context())
			}
			b.ReportMetric(float64(counter.queries.Load())/float64(b.N), "pg_queries/op")
		})
	}
}
