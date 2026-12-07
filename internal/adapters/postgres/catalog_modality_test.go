package postgres

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/transport/httpapi"
	"github.com/The-Vibe-Company/quivr/internal/uploads"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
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
	execSQL := func(t *testing.T, sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(sql string, args ...any) { execSQL(t, sql, args...) }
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

	exec(`INSERT INTO visibility_grants(organization,corpus_id,source_namespace,visibility,allowed_principals)
 VALUES ($1,$2,'source','public','{}'),($1,$3,'source','public','{}')`, org, cid, second)
	exec(`UPDATE records SET record_acl=ARRAY['another-reader'] WHERE organization=$1 AND id='r2'`, org)
	// Give v1 a stored text mask over image segments to distinguish the
	// header from segment derivation. v2 still infers image from its region.
	exec(`UPDATE segmentations SET modality_mask=1 WHERE organization=$1 AND id='v1'`, org)

	t.Run("snapshot membership and caller isolation", func(t *testing.T) {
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

	installModalitySync := func(t *testing.T) {
		t.Helper()
		syncSQL, err := os.ReadFile("../../../scripts/record_catalog_modality_sync.sql")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, string(syncSQL)); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("multi-corpus pages with an image-only corpus", func(t *testing.T) {
		exec := func(sql string, args ...any) { execSQL(t, sql, args...) }
		// This corpus alone exceeds the adaptive metadata scan's row limit.
		exec(`INSERT INTO records(organization,id,corpus_id,namespace,record_key,current_version_id)
 SELECT $1,'noise-'||i,$2,'source','noise-'||i,'noise-version-'||i
 FROM generate_series(1,16400) i
 UNION ALL SELECT $1,key,$3,'source',key,key FROM unnest(ARRAY['denied','gone','withdrawn']) key`, org, second, cid)
		exec(`INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,source_position,provenance,text_blob_id,manifest_blob_id,baseline_ready)
 SELECT organization,current_version_id,id,'text',current_version_id,1,'','{}','blob','blob',true
 FROM records WHERE organization=$1 AND (id LIKE 'noise-%' OR id IN ('denied','gone','withdrawn'))`, org)
		exec(`INSERT INTO segmentations(organization,id,version_id,recipe,digest,modality_mask)
 SELECT organization,id,id,'fixture',id,CASE WHEN id LIKE 'noise-%' THEN 2 ELSE 1 END
 FROM record_versions WHERE organization=$1 AND (id LIKE 'noise-%' OR id IN ('denied','gone','withdrawn'))`, org)
		exec(`INSERT INTO projection_coverage(organization,version_id,generation_id,segmentation_id)
 SELECT organization,id,$2,id FROM segmentations
 WHERE organization=$1 AND (id LIKE 'noise-%' OR id IN ('denied','gone','withdrawn'))`, org, g.ID)
		exec(`UPDATE records SET record_acl=ARRAY['user:other'] WHERE organization=$1 AND id='denied'`, org)
		exec(`UPDATE records SET withdrawn=true WHERE organization=$1 AND id='withdrawn'`, org)
		exec(`INSERT INTO tombstones(organization,record_id) VALUES($1,'gone')`, org)
		exec(`ANALYZE records`)

		const token = "fixture-modality-reader"
		scope := corpus.Scope{Organization: org, Corpora: []string{cid, second}, Actions: []string{"content:read"}, VisibilityMode: visibility.Enforce}
		handler, err := httpapi.New(Store{Pool: pool}, content.Service{Catalog: store},
			retrieval.Service{Routing: routes}, uploads.Service{}, map[string]corpus.Scope{token: scope},
			[]byte("fixture-modality-secret-for-cursors"))
		if err != nil {
			t.Fatal(err)
		}
		filter := corpus.MetadataFilter{Field: "metadata.language", AnyOf: []any{"en"}}
		encodedFilter, err := json.Marshal([]corpus.MetadataFilter{filter})
		if err != nil {
			t.Fatal(err)
		}
		checkPages := func(t *testing.T, metadata bool) {
			t.Helper()
			query := url.Values{"corpus_ids": {cid + "," + second}, "modality": {"text"}, "limit": {"1"}}
			if metadata {
				query.Set("metadata", string(encodedFilter))
			}
			for _, want := range []string{"r1", "r3"} {
				req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/v0/records?"+query.Encode(), nil)
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("X-Quivr-Actor", "38e61a6d8a6f4849aca7b0f7dd7880d6")
				req.Header.Set("X-Quivr-Principals", "user:reader")
				res := httptest.NewRecorder()
				handler.ServeHTTP(res, req)
				var page struct {
					Items []struct {
						ID string `json:"record_id"`
					} `json:"items"`
					Cursor string `json:"next_page_cursor"`
				}
				err := json.Unmarshal(res.Body.Bytes(), &page)
				if err != nil || res.Code != http.StatusOK || len(page.Items) != 1 || page.Items[0].ID != want {
					t.Fatalf("metadata=%t: want only %s, got HTTP %d %s (%v)", metadata, want, res.Code, res.Body, err)
				}
				if (want == "r1") != (page.Cursor != "") {
					t.Fatalf("record %s returned cursor %q", want, page.Cursor)
				}
				query.Set("page_cursor", page.Cursor)
			}
		}
		checkPages(t, false)
		checkPages(t, true)

		installModalitySync(t)
		exec(`UPDATE records SET current_modality_mask=record_catalog_modality_mask(organization,current_version_id)
 WHERE organization=$1`, org)
		checkPages(t, false)
		checkPages(t, true)

		q := content.FacetQuery{
			Fields: []content.FacetField{{Field: "metadata.language", Type: "string", Limit: 10}}, Modality: "text",
			Records: content.RecordQuery{CorpusIDs: []string{cid, second}, Metadata: []corpus.MetadataFilter{filter}},
		}
		for _, id := range q.Records.CorpusIDs {
			q.Records.FilterRoutes = append(q.Records.FilterRoutes, content.CatalogFilterRoute{
				CorpusID: id, GenerationID: g.ID, Filters: []corpus.TypedFilter{{MetadataFilter: filter, Type: "string"}},
			})
		}
		checkFacet := func() {
			t.Helper()
			qctx := visibility.WithPrincipals(ctx, []string{"user:reader"})
			exact, err := store.CountFacets(qctx, org, q)
			want := []content.FacetBucket{{Value: "en", Count: 2}}
			if err != nil || len(exact) != 1 || !slices.Equal(exact[0].Buckets, want) {
				t.Fatalf("exact filtered modality count = %v, want %v: %v", exact, want, err)
			}
			fast, err := store.CountFacetsFast(qctx, org, q)
			if err != nil || len(fast.Items) != 1 || !slices.Equal(fast.Items[0].Buckets, want) || fast.SampleFraction != 0 {
				t.Fatalf("fast filtered modality count = %#v, want %v: %v", fast, want, err)
			}
		}
		snapshot := content.FacetQuery{Modality: "text", Fields: q.Fields, Records: content.RecordQuery{
			CorpusIDs: []string{cid}, FilterRoutes: []content.CatalogFilterRoute{{CorpusID: cid, GenerationID: g.ID}},
		}}
		exec(`DELETE FROM facet_snapshots WHERE (organization,corpus_id)=($1,$2)`, org, cid)
		if err := store.refreshFacetSnapshot(ctx, org, cid, g.ID, q.Fields); err != nil {
			t.Fatal(err)
		}
		got, err := store.CountFacetsFast(ctx, org, snapshot)
		want := []content.FacetBucket{{Value: "en", Count: 2}}
		if err != nil || got.AsOf == nil || len(got.Items) != 1 || !slices.Equal(got.Items[0].Buckets, want) {
			t.Fatalf("snapshot with populated masks = %#v, want %v: %v", got, want, err)
		}

		checkFacet()
		exec(`UPDATE records SET current_modality_mask=NULL WHERE organization=$1 AND corpus_id=$2`, org, cid)
		checkFacet()
	})

	t.Run("current Version and coverage changes maintain masks", func(t *testing.T) {
		exec := func(sql string, args ...any) { execSQL(t, sql, args...) }
		installModalitySync(t)
		check := func(id string, want pgtype.Int2) {
			t.Helper()
			var got pgtype.Int2
			err := pool.QueryRow(ctx, `SELECT current_modality_mask FROM records WHERE (organization,id)=($1,$2)`, org, id).Scan(&got)
			if err != nil || got != want {
				t.Fatalf("record %s mask = %v, want %v: %v", id, got, want, err)
			}
		}
		text := pgtype.Int2{Int16: 1, Valid: true}
		exec(`UPDATE records SET current_version_id=NULL WHERE (organization,id)=($1,'r3')`, org)
		check("r3", pgtype.Int2{})
		exec(`UPDATE records SET current_version_id='v3' WHERE (organization,id)=($1,'r3')`, org)
		check("r3", text)
		exec(`INSERT INTO segmentations(organization,id,version_id,recipe,digest,modality_mask)
 VALUES($1,'alternate','v3','plugin:alternate@1','alternate',2),
 ($1,'other-alternate','v3','plugin:other@1','other-alternate',2),
 ($1,'unrelated','v1','plugin:alternate@1','unrelated',2)`, org)
		// Independent backfills keep shared Record locks through commit.
		// Neither coverage publication may need to upgrade either lock.
		deadline, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		insertCoverage := func(record, version, segmentation string) pgx.Tx {
			t.Helper()
			tx, err := pool.Begin(deadline)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
			if _, err = tx.Exec(deadline, `SELECT id FROM records WHERE (organization,id)=($1,$2) FOR SHARE`, org, record); err != nil {
				t.Fatal(err)
			}
			if _, err = tx.Exec(deadline, `INSERT INTO projection_coverage(organization,version_id,generation_id,segmentation_id,role)
 VALUES($1,$2,$3,$4,'evaluation')`, org, version, g.ID, segmentation); err != nil {
				t.Fatal(err)
			}
			return tx
		}
		first := insertCoverage("r3", "v3", "alternate")
		next := insertCoverage("r3", "v3", "other-alternate")
		if _, err := first.Exec(deadline, "SET CONSTRAINTS record_catalog_modality_coverage IMMEDIATE"); err != nil {
			t.Fatal(err)
		}
		// The first transaction now holds its Version lock. A different
		// Version in the same Organization must still publish and commit.
		unrelated := insertCoverage("r1", "v1", "unrelated")
		if err := unrelated.Commit(deadline); err != nil {
			t.Fatalf("unrelated coverage could not commit: %v", err)
		}
		if err := first.Commit(deadline); err != nil {
			t.Fatal(err)
		}
		if err := next.Commit(deadline); err != nil {
			t.Fatal(err)
		}
		exec(`UPDATE projection_coverage SET role='evaluation' WHERE (organization,version_id,generation_id,plugin_id)=($1,'v3',$2,'')`, org, g.ID)
		exec(`UPDATE projection_coverage SET role='served' WHERE (organization,version_id,generation_id,plugin_id)=($1,'v3',$2,'alternate')`, org, g.ID)
		check("r3", text)
		q := content.RecordQuery{CorpusIDs: []string{cid}, Modality: "text", Limit: 10}
		got, err := store.Records(visibility.WithPrincipals(ctx, []string{"user:reader"}), org, cid, q)
		if err != nil || len(got) != 1 || got[0].ID != "r1" {
			t.Fatalf("text records after coverage switch = %v: %v", got, err)
		}
		q.Modality = "image"
		got, err = store.Records(visibility.WithPrincipals(ctx, []string{"user:reader"}), org, cid, q)
		if err != nil || len(got) != 1 || got[0].ID != "r3" {
			t.Fatalf("image records after coverage switch = %v: %v", got, err)
		}
	})

	t.Run("populated audio and video masks", func(t *testing.T) {
		for _, tc := range []struct {
			modality string
			mask     int16
		}{{"audio", 4}, {"video", 8}} {
			execSQL(t, `UPDATE segmentations SET modality_mask=$2 WHERE (organization,id)=($1,'v5')`, org, tc.mask)
			execSQL(t, `UPDATE records SET current_modality_mask=$2 WHERE (organization,id)=($1,'r5')`, org, tc.mask)
			q := content.RecordQuery{CorpusIDs: []string{second}, Modality: tc.modality, Limit: 1}
			for _, acceptedOrder := range []bool{false, true} {
				if acceptedOrder {
					q.Order = content.AcceptedAtDesc
				}
				got, err := store.Records(ctx, org, second, q)
				if err != nil || len(got) != 1 || got[0].ID != "r5" {
					t.Fatalf("%s accepted order=%t: got %v, want r5: %v", tc.modality, acceptedOrder, got, err)
				}
			}
		}
	})

}
