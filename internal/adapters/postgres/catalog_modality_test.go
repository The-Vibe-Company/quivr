package postgres

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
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
	// The public metadata read has a fixed database budget. Keep its
	// large-corpus case clear of other fixtures' bulk loads.
	ctx := t.Context()
	pool := indexedAdapterPool(t, ctx)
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
		exec(`ANALYZE records, record_versions, segmentations, projection_coverage, projection_metadata`)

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

	t.Run("audio Blob Part adds the catalog bit to a text segmentation", func(t *testing.T) {
		installModalitySync(t)
		exec := func(sql string, args ...any) { execSQL(t, sql, args...) }
		exec(`UPDATE segmentations SET modality_mask=1 WHERE (organization,id)=($1,'v5')`, org)
		exec(`UPDATE records SET current_modality_mask=1 WHERE (organization,id)=($1,'r5')`, org)
		exec(`INSERT INTO version_blob_parts(organization,version_id,part_key,blob_id,role,media_type,byte_length,sha256)
 VALUES($1,'v5','source','audio-blob','source','Audio/X-Wav',64,'sha')`, org)
		t.Cleanup(func() {
			exec(`DELETE FROM version_blob_parts WHERE (organization,version_id,part_key)=($1,'v5','source')`, org)
		})
		q := content.RecordQuery{CorpusIDs: []string{second}, Modality: "audio", Limit: 10}
		records, err := store.Records(ctx, org, second, q)
		if err != nil || len(records) != 1 || records[0].ID != "r5" {
			t.Fatalf("audio with preexisting text mask: got %v, want r5: %v", records, err)
		}
		if n, err := store.CountRecords(ctx, org, second, q); err != nil || n != 1 {
			t.Fatalf("audio with preexisting text mask: count=%d, want 1: %v", n, err)
		}
		exec(`UPDATE records SET current_version_id=NULL WHERE (organization,id)=($1,'r5')`, org)
		exec(`UPDATE records SET current_version_id='v5' WHERE (organization,id)=($1,'r5')`, org)
		var mask int16
		err = pool.QueryRow(ctx, `SELECT current_modality_mask FROM records WHERE (organization,id)=($1,'r5')`, org).Scan(&mask)
		if err != nil || mask != 5 {
			t.Fatalf("synced text and audio bits: got %d, want 5: %v", mask, err)
		}
	})

	t.Run("coverage writer without database TEMP", func(t *testing.T) {
		installModalitySync(t)
		exec := func(sql string, args ...any) { execSQL(t, sql, args...) }
		var db string
		if err := pool.QueryRow(ctx, "SELECT current_database()").Scan(&db); err != nil {
			t.Fatal(err)
		}
		role := pgx.Identifier{db + "_coverage_writer"}.Sanitize()
		exec("CREATE ROLE " + role)
		t.Cleanup(func() {
			if _, err := pool.Exec(context.WithoutCancel(ctx), "DROP OWNED BY "+role+"; DROP ROLE "+role); err != nil {
				t.Errorf("drop coverage writer: %v", err)
			}
		})
		exec("REVOKE TEMP ON DATABASE " + pgx.Identifier{db}.Sanitize() + " FROM PUBLIC")
		exec("GRANT SELECT, INSERT, UPDATE, DELETE, TRUNCATE ON projection_coverage TO " + role)
		exec("GRANT SELECT ON segmentations TO " + role)
		exec(`INSERT INTO projection_generations(id,collection,profile_version) VALUES('writer-alternate','WriterAlternate','fixture')`)
		exec(`INSERT INTO segmentations(organization,id,version_id,recipe,digest,modality_mask)
 VALUES($1,'writer-text','v2','plugin:writer@1','text',1),
       ($1,'writer-image','v4','plugin:writer@1','image',2)`, org)
		exec(`UPDATE segmentations SET modality_mask=8 WHERE (organization,id)=($1,'v5')`, org)
		exec(`UPDATE records SET current_version_id=NULL WHERE organization=$1 AND id IN ('r2','r4','r5')`, org)
		exec(`UPDATE records SET current_version_id='v'||right(id,1) WHERE organization=$1 AND id IN ('r2','r4','r5')`, org)

		// Use fresh sessions so the restricted writer cannot inherit objects
		// created by setup on the administrator's pooled connections.
		writerPool, err := pgxpool.NewWithConfig(ctx, pool.Config())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(writerPool.Close)
		writerTx := func(ctx context.Context) pgx.Tx {
			t.Helper()
			tx, err := writerPool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
			if _, err := tx.Exec(ctx, "SET LOCAL ROLE "+role); err != nil {
				t.Fatal(err)
			}
			return tx
		}
		write := func(sql string, args ...any) {
			t.Helper()
			tx := writerTx(ctx)
			if _, err := tx.Exec(ctx, sql, args...); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
		}
		checkMask := func(id string, mask int16, conflicted bool) {
			t.Helper()
			var got pgtype.Int2
			var conflict bool
			err := pool.QueryRow(ctx, `SELECT current_modality_mask,EXISTS(
 SELECT FROM record_modality_conflicts c WHERE (c.organization,c.version_id)=(r.organization,r.current_version_id))
 FROM records r WHERE (organization,id)=($1,$2)`, org, id).Scan(&got, &conflict)
			if err != nil || !got.Valid || got.Int16 != mask || conflict != conflicted {
				t.Fatalf("%s mask=%v conflicted=%t, want %d / %t: %v", id, got, conflict, mask, conflicted, err)
			}
		}
		checkMembership := func(corpusID, id, modality string, want bool) {
			t.Helper()
			got, err := store.Records(ctx, org, corpusID, content.RecordQuery{Modality: modality, Limit: 10})
			if err != nil || slices.ContainsFunc(got, func(r content.Record) bool { return r.ID == id }) != want {
				t.Fatalf("%s in %s browse=%t, got %v: %v", id, modality, want, got, err)
			}
		}

		tx := writerTx(ctx)
		var temp, create bool
		if err := tx.QueryRow(ctx, `SELECT has_database_privilege(current_database(),'TEMP'),
 has_schema_privilege('public','CREATE')`).Scan(&temp, &create); err != nil || temp || create {
			t.Fatalf("coverage writer privileges: TEMP=%t CREATE=%t: %v", temp, create, err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		write(`INSERT INTO projection_coverage(organization,version_id,generation_id,segmentation_id)
 VALUES($1,'v2','writer-alternate','v2')`, org)
		checkMask("r2", 2, false)
		write(`UPDATE projection_coverage SET segmentation_id='writer-text'
 WHERE (organization,version_id,generation_id)=($1,'v2',$2)`, org, g.ID)
		checkMask("r2", 2, true)
		checkMembership(cid, "r2", "text", true)
		checkMembership(cid, "r2", "image", false)
		// Historical conflict keys switch browse to the ordered catalog seek.
		// The live conflict still uses serving coverage in both query paths.
		exec(`INSERT INTO record_modality_conflicts(organization,version_id)
 SELECT $1,'historical-'||i FROM generate_series(1,129) i`, org)
		checkMembership(cid, "r2", "text", true)
		checkMembership(cid, "r2", "image", false)
		write(`DELETE FROM projection_coverage WHERE (organization,version_id,generation_id)=($1,'v5',$2)`, org, g.ID)
		checkMask("r5", 8, true)
		checkMembership(second, "r5", "video", false)

		exec(`INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,
 source_position,provenance,text_blob_id,manifest_blob_id,baseline_ready)
 VALUES($1,'v6','r2','image','v6',2,'','{}','blob','blob',true)`, org)
		exec(`INSERT INTO segmentations(organization,id,version_id,recipe,digest,modality_mask)
 VALUES($1,'writer-first','v6','plugin:first@1','writer-first',1),
       ($1,'writer-second','v6','plugin:second@1','writer-second',2)`, org)
		// Two writers visit the same Versions in opposite statement order.
		// A gate on the smaller advisory key witnesses that the first writer
		// waits before holding the larger key, even though it wrote it first.
		deadline, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		var versions []string
		var keys []int64
		if err := pool.QueryRow(deadline, `SELECT array_agg(version ORDER BY key),array_agg(key ORDER BY key)
 FROM (SELECT version,hashtextextended(jsonb_build_array($1::text,version)::text,642015) AS key
 FROM unnest(ARRAY['v2','v6']) version) keyed`, org).Scan(&versions, &keys); err != nil {
			t.Fatal(err)
		}
		first, secondWriter := writerTx(deadline), writerTx(deadline)
		for _, change := range []struct {
			tx         pgx.Tx
			generation string
			order      []string
		}{{first, "writer-first", []string{versions[1], versions[0]}}, {secondWriter, "writer-second", versions}} {
			exec(`INSERT INTO projection_generations(id,collection,profile_version) VALUES($1,$1,'fixture')`, change.generation)
			for _, version := range change.order {
				if _, err := change.tx.Exec(deadline, `INSERT INTO projection_coverage(organization,version_id,generation_id,segmentation_id)
 VALUES($1,$2,$3,CASE WHEN $2='v6' THEN $3 ELSE $2 END)`, org, version, change.generation); err != nil {
					t.Fatal(err)
				}
			}
		}
		gate, err := pool.Begin(deadline)
		if err != nil {
			t.Fatal(err)
		}
		defer gate.Rollback(context.WithoutCancel(ctx))
		if _, err := gate.Exec(deadline, "SELECT pg_advisory_xact_lock($1)", keys[0]); err != nil {
			t.Fatal(err)
		}
		observer, err := pool.Acquire(deadline)
		if err != nil {
			t.Fatal(err)
		}
		defer observer.Release()
		pid := int32(first.Conn().PgConn().PID())
		committed := make(chan error, 2)
		inFlight := 1
		defer func() {
			cancel()
			for range inFlight {
				<-committed
			}
		}()
		go func() { committed <- first.Commit(deadline) }()
		if err := waitForPostgresBlock(deadline, observer, pid, int32(gate.Conn().PgConn().PID())); err != nil {
			t.Fatalf("first writer did not wait on the gate: %v", err)
		}
		var higherFree bool
		if err := gate.QueryRow(deadline, "SELECT pg_try_advisory_xact_lock($1)", keys[1]).Scan(&higherFree); err != nil || !higherFree {
			t.Fatalf("first writer acquired higher lock before lower: free=%t, %v", higherFree, err)
		}
		secondPID := int32(secondWriter.Conn().PgConn().PID())
		inFlight++
		go func() { committed <- secondWriter.Commit(deadline) }()
		if err := waitForPostgresBlock(deadline, observer, secondPID, int32(gate.Conn().PgConn().PID())); err != nil {
			t.Fatalf("second writer did not wait on the gate: %v", err)
		}
		if err := gate.Commit(deadline); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			err := <-committed
			inFlight--
			if err != nil {
				t.Fatalf("coverage writer could not commit: %v", err)
			}
		}

		var conflicted bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (
 SELECT FROM record_modality_conflicts WHERE (organization,version_id)=($1,'v6'))`, org).Scan(&conflicted); err != nil || !conflicted {
			t.Fatalf("after both writers commit, v6 must be conflicted: conflicted=%t, %v", conflicted, err)
		}
		checkMask("r4", 1, false)
		write("TRUNCATE projection_coverage")
		checkMask("r4", 1, true)
		write(`INSERT INTO projection_coverage(organization,version_id,generation_id,segmentation_id)
 VALUES($1,'v4',$2,'writer-image')`, org, g.ID)
		checkMembership(cid, "r4", "image", true)
		checkMembership(cid, "r4", "text", false)
	})

	t.Run("dead Version coverage deletes do not accumulate conflicts", func(t *testing.T) {
		installModalitySync(t)
		exec := func(sql string, args ...any) { execSQL(t, sql, args...) }
		var db string
		if err := pool.QueryRow(ctx, "SELECT current_database()").Scan(&db); err != nil {
			t.Fatal(err)
		}
		role := pgx.Identifier{db + "_purge_writer"}.Sanitize()
		exec("CREATE ROLE " + role)
		t.Cleanup(func() {
			if _, err := pool.Exec(context.WithoutCancel(ctx), "DROP OWNED BY "+role+"; DROP ROLE "+role); err != nil {
				t.Errorf("drop purge writer: %v", err)
			}
		})
		exec("GRANT SELECT, INSERT, UPDATE, DELETE ON projection_coverage TO " + role)
		exec("GRANT SELECT ON segmentations TO " + role)

		// Set up four records covering superseded, withdrawn, tombstoned, and
		// in-flight desired versions, plus a pre-existing stale conflict row.
		exec(`INSERT INTO records(organization,id,corpus_id,namespace,record_key,current_version_id,desired_version_id,withdrawn)
 VALUES($1,'dead-superseded',$2,'source','dead-superseded','v-sup-cur','v-sup-cur',false),
       ($1,'dead-withdrawn',$2,'source','dead-withdrawn','v-wd','v-wd',true),
       ($1,'dead-tombstoned',$2,'source','dead-tombstoned','v-tomb','v-tomb',false),
       ($1,'live-promoting',$2,'source','live-promoting','v-prom-cur','v-prom-next',false)`, org, cid)
		exec(`INSERT INTO tombstones(organization,record_id) VALUES($1,'dead-tombstoned')`, org)
		exec(`INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,source_position,provenance,text_blob_id,manifest_blob_id,baseline_ready)
 VALUES($1,'v-sup-old','dead-superseded','s1','d1',1,'','{}','blob','blob',true),
       ($1,'v-sup-prev-conflict','dead-superseded','s2','d2',2,'','{}','blob','blob',true),
       ($1,'v-sup-cur','dead-superseded','s3','d3',3,'','{}','blob','blob',true),
       ($1,'v-wd','dead-withdrawn','s1','d1',1,'','{}','blob','blob',true),
       ($1,'v-tomb','dead-tombstoned','s1','d1',1,'','{}','blob','blob',true),
       ($1,'v-prom-cur','live-promoting','s1','d1',1,'','{}','blob','blob',true),
       ($1,'v-prom-next','live-promoting','s2','d2',2,'','{}','blob','blob',true)`, org)
		exec(`INSERT INTO segmentations(organization,id,version_id,recipe,digest,modality_mask)
 SELECT organization,id,id,'fixture',id,1 FROM record_versions
 WHERE organization=$1 AND id IN ('v-sup-old','v-sup-prev-conflict','v-sup-cur','v-wd','v-tomb','v-prom-cur','v-prom-next')`, org)
		exec(`INSERT INTO projection_coverage(organization,version_id,generation_id,segmentation_id)
 SELECT organization,id,$2,id FROM record_versions
 WHERE organization=$1 AND id IN ('v-sup-old','v-sup-prev-conflict','v-sup-cur','v-wd','v-tomb','v-prom-cur','v-prom-next')`, org, g.ID)
		// Seed a previously-conflicted superseded version and an already-purged leaked conflict.
		exec(`INSERT INTO record_modality_conflicts(organization,version_id)
 VALUES($1,'v-sup-prev-conflict'),($1,'leaked-historical-dead') ON CONFLICT DO NOTHING`, org)

		hasConflict := func(versionID string) bool {
			t.Helper()
			var exists bool
			if err := pool.QueryRow(ctx, `SELECT EXISTS(
 SELECT FROM record_modality_conflicts WHERE (organization,version_id)=($1,$2))`, org, versionID).Scan(&exists); err != nil {
				t.Fatal(err)
			}
			return exists
		}
		deleteAsPurger := func(versionID string) {
			t.Helper()
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(context.WithoutCancel(ctx))
			if _, err := tx.Exec(ctx, "SET LOCAL ROLE "+role); err != nil {
				t.Fatal(err)
			}
			if tag, err := tx.Exec(ctx, `DELETE FROM projection_coverage WHERE (organization,version_id)=($1,$2)`, org, versionID); err != nil || tag.RowsAffected() != 1 {
				t.Fatalf("purge coverage %s rows=%d, want 1: %v", versionID, tag.RowsAffected(), err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
		}

		// Purging superseded, withdrawn, and tombstoned versions must not add conflicts,
		// and removing the last coverage of a previously-conflicted dead version reclaims it.
		for _, dead := range []string{"v-sup-old", "v-sup-prev-conflict", "v-wd", "v-tomb"} {
			deleteAsPurger(dead)
			if hasConflict(dead) {
				t.Fatalf("dead version %s must not remain in record_modality_conflicts after coverage purge", dead)
			}
		}
		// Deleting coverage of a still-desired version must still mark it conflicted.
		deleteAsPurger("v-prom-next")
		if !hasConflict("v-prom-next") {
			t.Fatalf("desired version v-prom-next must be marked conflicted after coverage delete")
		}
		// The bounded prepare cleanup block reclaims previously-leaked dead
		// conflicts while preserving live conflicts.
		prepareBytes, err := os.ReadFile("../../../scripts/prepare_record_modality_masks.sql")
		if err != nil {
			t.Fatal(err)
		}
		prepareSQL := string(prepareBytes)
		start := strings.Index(prepareSQL, "DO $$")
		if start < 0 {
			t.Fatal("prepare_record_modality_masks.sql missing bounded conflict reclamation DO block")
		}
		for range 2 {
			if _, err := pool.Exec(ctx, prepareSQL[start:]); err != nil {
				t.Fatal(err)
			}
		}
		if hasConflict("leaked-historical-dead") {
			t.Fatalf("prepare cleanup must reclaim leaked dead conflict entries")
		}
		if !hasConflict("v-prom-next") {
			t.Fatalf("prepare cleanup must preserve live conflict entries")
		}
	})

}
