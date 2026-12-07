package postgres

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestCatalogModalityAndFacetsByServingCoverage(t *testing.T) {
	ctx := t.Context()
	pool := queueWorkPool(t, ctx)
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := EnsureIndexes(ctx, pool); err != nil {
		t.Fatal(err)
	}
	const org, cid, second = "modality-fixture", "corpus", "second"
	seedQueueCorpus(t, ctx, pool, org)
	routes := ProjectionStore{Pool: pool}
	if err := routes.BootstrapGeneration(ctx, "CatalogFixture", "space"); err != nil {
		t.Fatal(err)
	}
	g, err := routes.Generation(ctx, org, cid)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO corpora (organization,id,request_key,canonical_request,name,retrieval)
 VALUES($1,$2,$2,'','Other corpus','{}')`, org, second)
	exec(`INSERT INTO records(organization,id,corpus_id,namespace,record_key,current_version_id)
 SELECT $1,'r'||i,CASE WHEN i=5 THEN $3 ELSE $2 END,'source',i::text,'v'||i FROM generate_series(1,5) i`, org, cid, second)
	exec(`INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,source_position,provenance,text_blob_id,manifest_blob_id,baseline_ready)
 SELECT organization,current_version_id,id,'text',current_version_id,1,'','{}','blob','blob',true
 FROM records WHERE organization=$1`, org)
	exec(`INSERT INTO version_parts(organization,version_id,part_key,role,blob_id)
 SELECT organization,id,'body','text','blob' FROM record_versions WHERE organization=$1`, org)
	exec(`INSERT INTO segmentations(organization,id,version_id,recipe,digest)
 SELECT organization,id,id,'fixture',id FROM record_versions WHERE organization=$1`, org)
	exec(`INSERT INTO segments(organization,id,segmentation_id,version_id,part_key,start_offset,end_offset,text_sha256,derivation)
 SELECT organization,id,id,id,'body',0,1,id,CASE id
   WHEN 'v1' THEN '{"modality":"image"}'
   WHEN 'v2' THEN '{"region":{}}'
   WHEN 'v5' THEN '{"modality":"image"}'
   ELSE '{}' END::jsonb
 FROM record_versions WHERE organization=$1`, org)
	exec(`INSERT INTO segments(organization,id,segmentation_id,version_id,part_key,start_offset,end_offset,text_sha256,derivation)
 VALUES ($1,'additional-image','v1','v1','body',0,1,'other','{"modality":"image"}')`, org)
	exec(`INSERT INTO projection_coverage(organization,version_id,generation_id,segmentation_id,role)
 SELECT organization,id,$2,id,CASE WHEN id='v4' THEN 'evaluation' ELSE 'served' END
 FROM record_versions WHERE organization=$1`, org, g.ID)
	exec(`INSERT INTO projection_metadata(organization,version_id,generation_id,data)
 SELECT organization,id,$2,'{"metadata.language":"en"}' FROM record_versions WHERE organization=$1`, org, g.ID)

	store := RecordStore{Pool: pool}
	for modality, want := range map[string][]string{
		"image": {"r1", "r2"},
		"text":  {"r3"},
		"audio": {},
	} {
		q := content.RecordQuery{
			CorpusIDs: []string{cid}, Limit: 10, Modality: modality,
			FilterRoutes: []content.CatalogFilterRoute{{CorpusID: cid, GenerationID: g.ID}},
		}
		records, err := store.Records(ctx, org, cid, q)
		if err != nil {
			t.Fatal(err)
		}
		ids := make([]string, 0, len(records))
		for _, record := range records {
			ids = append(ids, record.ID)
		}
		if !slices.Equal(ids, want) {
			t.Fatalf("%s records %v, want %v", modality, ids, want)
		}
		facet := content.FacetQuery{
			Records: q, Modality: modality,
			Fields: []content.FacetField{{Field: "metadata.language", Type: "string", Limit: 10}},
		}
		for _, fast := range []bool{false, true} {
			var fields []content.Facet
			if fast {
				counted, err := store.CountFacetsFast(ctx, org, facet)
				if err != nil {
					t.Fatal(err)
				}
				fields = counted.Items
			} else {
				fields, err = store.CountFacets(ctx, org, facet)
				if err != nil {
					t.Fatal(err)
				}
			}
			var buckets []content.FacetBucket
			if len(want) != 0 {
				buckets = []content.FacetBucket{{Value: "en", Count: int64(len(want))}}
			}
			if len(fields) != 1 || !slices.Equal(fields[0].Buckets, buckets) {
				t.Fatalf("%s counts (fast=%v) %v, want %v", modality, fast, fields, buckets)
			}
		}
	}

	t.Run("snapshot membership and caller isolation", func(t *testing.T) {
		exec := func(sql string, args ...any) {
			t.Helper()
			if _, err := pool.Exec(ctx, sql, args...); err != nil {
				t.Fatal(err)
			}
		}
		exec(`INSERT INTO visibility_grants(organization,corpus_id,source_namespace,visibility,allowed_principals)
 VALUES ($1,$2,'source','public','{}'),($1,$3,'source','public','{}')`, org, cid, second)
		exec(`UPDATE records SET record_acl=ARRAY['another-reader'] WHERE organization=$1 AND id='r2'`, org)
		// Give v1 a stored text mask over image segments to distinguish the
		// header from segment derivation. v2 still infers image from its region.
		exec(`UPDATE segmentations SET modality_mask=1 WHERE organization=$1 AND id='v1'`, org)
		fields := []content.FacetField{{Field: "metadata.language", Type: "string", Limit: 10}}
		q := content.FacetQuery{Modality: "image", Fields: fields, Records: content.RecordQuery{
			CorpusIDs: []string{cid, second}, FilterRoutes: []content.CatalogFilterRoute{{CorpusID: cid, GenerationID: g.ID}, {CorpusID: second, GenerationID: g.ID}},
		}}
		if err := store.refreshFacetSnapshot(ctx, org, cid, g.ID, fields); err != nil {
			t.Fatal(err)
		}
		if err := store.refreshFacetSnapshot(ctx, org, second, g.ID, fields); err != nil {
			t.Fatal(err)
		}
		// Fix the relative snapshot times without relying on clock resolution.
		var oldest time.Time
		var nativeImages int
		if err := pool.QueryRow(ctx, `UPDATE facet_snapshots SET taken_at=taken_at-interval '10 seconds'
 WHERE organization=$1 AND corpus_id=$2 RETURNING taken_at,(data->'modalities'->'image'->>'count')::int`,
			org, cid).Scan(&oldest, &nativeImages); err != nil || nativeImages != 1 {
			t.Fatalf("native image count = %d, want one legacy Record: %v", nativeImages, err)
		}
		tracer := &facetSQLTracer{}
		cfg := pool.Config().Copy()
		cfg.ConnConfig.Tracer = tracer
		observed, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer observed.Close()
		store := RecordStore{Pool: observed}
		check := func(readContext context.Context, q content.FacetQuery, count int64, snapshot bool) {
			t.Helper()
			tracer.reset()
			got, err := store.CountFacetsFast(readContext, org, q)
			want := []content.FacetBucket{{Value: "en", Count: count}}
			if err != nil || len(got.Items) != 1 || !slices.Equal(got.Items[0].Buckets, want) ||
				(snapshot != (got.AsOf != nil)) || got.SampleFraction != 0 {
				t.Fatalf("%s facet snapshot=%t: got %#v, want %v: %v", q.Modality, snapshot, got, want, err)
			}
			if snapshot && (!got.AsOf.Equal(oldest) || tracer.count("") != 1) {
				t.Fatalf("snapshot as_of=%v with %d queries, want %v with one query", got.AsOf, tracer.count(""), oldest)
			}
		}
		check(ctx, q, 2, true)
		check(visibility.WithPrincipals(ctx, []string{"reader"}), q, 1, false)
		q.Modality = "text"
		check(ctx, q, 2, true)

		// A previous binary's payload still serves its unfiltered rollup. A
		// mode request scans until that payload has been refreshed.
		exec(`UPDATE facet_snapshots SET data=data-'modalities' WHERE organization=$1 AND corpus_id=$2`, org, cid)
		check(ctx, q, 2, false)
		q.Modality = ""
		check(ctx, q, 5, true)
	})

}
