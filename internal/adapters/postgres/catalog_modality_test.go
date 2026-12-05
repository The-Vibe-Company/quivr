package postgres

import (
	"slices"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

func TestCatalogAndFacetsFilterByServingModality(t *testing.T) {
	ctx := t.Context()
	pool := queueWorkPool(t, ctx)
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	const org, cid = "modality-fixture", "corpus"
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
	exec(`INSERT INTO records(organization,id,corpus_id,namespace,record_key,current_version_id)
 SELECT $1,'r'||i,$2,'source',i::text,'v'||i FROM generate_series(1,4) i`, org, cid)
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
   ELSE '{}' END::jsonb
 FROM record_versions WHERE organization=$1`, org)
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
}
