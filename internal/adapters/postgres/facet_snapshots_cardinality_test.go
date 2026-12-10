package postgres

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

// Owns the contract that a Corpus whose fields hold more distinct values than
// a snapshot can count (here, more bytes of them than a refresh may hold: the
// ceiling a fixture reaches without a million rows) still gets a snapshot, so a default Explorer request
// across several Corpora is answered from stored snapshots (as_of set, no
// sampling) instead of from a sample. Before this contract a single
// high-cardinality field made the whole refresh fail and back off, leaving
// the Corpus without a snapshot and every multi-Corpus read on a sample.
func TestFastFacetsServeSnapshotsOfHighCardinalityCorpora(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	// Facet values are counted from the stored metadata: a fixture without the
	// filter indexes does not pay to index a million values on insert.
	pool := MigratedAdapterPool(t, ctx)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("exec %q: %v", sql, err)
		}
	}

	const org, gen = "snapshot-cardinality", "gen-cardinality"
	// The first document of the first Corpus carries more distinct subjects
	// than a refresh may hold, as an author or subject field does on a large
	// Corpus.
	const wideBytes, wide = 20_000, 3_500
	if int64(wideBytes)*wide <= facetSnapshotMaxAccumulatorBytes {
		t.Fatalf("%d subjects of %d bytes fit the %d-byte refresh ceiling", wide, wideBytes, facetSnapshotMaxAccumulatorBytes)
	}
	exec(`INSERT INTO projection_generations(id,collection,profile_version,active,metadata_projected)
 VALUES($1,'Cardinality1','fixture',true,true)`, gen)
	exec(`INSERT INTO content_blobs(organization,blob_id,object_key,sha256,byte_length) VALUES($1,'b1','k1','s1',1)`, org)

	corpora := []string{"corpus-large", "corpus-b", "corpus-c"}
	for _, id := range corpora {
		exec(`INSERT INTO corpora(organization,id,request_key,canonical_request,name,retrieval)
 VALUES($1,$2,$2,'\x'::bytea,$2,'{}'::jsonb)`, org, id)
		exec(`INSERT INTO visibility_grants(organization,corpus_id,source_namespace,visibility,allowed_principals)
 VALUES($1,$2,'pub','public','{}')`, org, id)
	}
	// Ten documents per Corpus; only that one document is wide.
	for _, id := range corpora {
		for n := range 10 {
			record, version := fmt.Sprintf("record_%s_%02d", id, n), fmt.Sprintf("v-%s-%02d", id, n)
			exec(`INSERT INTO records(organization,id,corpus_id,namespace,record_key,current_version_id,current_accepted_at)
 VALUES($1,$2,$3,'pub',$2,$4,'2026-10-01T00:00:00Z')`, org, record, id, version)
			exec(`INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,source_position,provenance,text_blob_id,manifest_blob_id,baseline_ready,quarantined)
 VALUES($1,$2,$3,'text',$2,1,'','{}'::jsonb,'b1','b1',true,false)`, org, version, record)
			subjects, extra := `jsonb_build_array('common', 'topic-`+id+`')`, []any{}
			if id == corpora[0] && n == 0 {
				subjects = `jsonb_build_array('common') || (SELECT jsonb_agg(repeat('x', $5::int) || lpad(g::text, 6, '0')) FROM generate_series(1, $6::int) g)`
				extra = []any{wideBytes - 6, wide}
			}
			exec(`INSERT INTO projection_metadata(organization,version_id,generation_id,data)
 VALUES($1,$2,$3,jsonb_build_object('metadata.language',$4::text,'metadata.country',jsonb_build_array('FR'),'metadata.subjects',`+subjects+`))`,
				append([]any{org, version, gen, []string{"en", "fr"}[n%2]}, extra...)...)
		}
	}
	// The large Corpus is big enough, as its bootstrapped totals say, to be
	// refreshed in record-id slices.
	exec(`INSERT INTO corpus_record_totals(organization,corpus_id,shard,eligible,catalog) VALUES($1,$2,0,300000,300000)`, org, corpora[0])
	exec(`INSERT INTO corpus_record_bootstrap(organization,corpus_id,complete) VALUES($1,$2,true)`, org, corpora[0])

	declared := []content.FacetField{}
	for _, f := range corpus.FilterFields(nil) {
		declared = append(declared, content.FacetField{Field: f.Name, Type: f.Type})
	}
	store := RecordStore{Pool: pool}
	// A fast read refreshes the Corpora it finds without a snapshot one after
	// another; do the same here, without the process-wide background slot.
	for _, id := range corpora {
		if err := store.refreshFacetSnapshot(ctx, org, id, gen, declared); err != nil {
			t.Fatalf("refresh %s: %v", id, err)
		}
	}

	// The default request of the Explorer: three common fields, 100 values.
	q := content.FacetQuery{
		Records: content.RecordQuery{CorpusIDs: corpora},
		Fields: []content.FacetField{
			{Field: "metadata.language", Type: "string", Limit: 100},
			{Field: "metadata.subjects", Type: "string_array", Limit: 100},
			{Field: "metadata.country", Type: "string_array", Limit: 100},
		},
		Fast:     true,
		Declared: map[string][]content.FacetField{},
	}
	for _, id := range corpora {
		q.Records.FilterRoutes = append(q.Records.FilterRoutes, content.CatalogFilterRoute{CorpusID: id, GenerationID: gen})
		q.Declared[id] = declared
	}
	got, err := store.CountFacetsFast(ctx, org, q)
	if err != nil {
		t.Fatalf("CountFacetsFast: %v", err)
	}
	if got.AsOf == nil || got.SampleFraction != 0 {
		t.Fatalf("default facets = as_of %v, sample fraction %v; want a stored snapshot (as_of set, no sampling)", got.AsOf, got.SampleFraction)
	}
	// Counts that no pruning can disturb: the language split and the country
	// come from fields of a few values, and the most frequent subject is on
	// every document.
	wantHead := map[string]content.FacetBucket{
		"metadata.language": {Value: "en", Count: 15},
		"metadata.country":  {Value: "FR", Count: 30},
		"metadata.subjects": {Value: "common", Count: 30},
	}
	for _, item := range got.Items {
		want, ok := wantHead[item.Field]
		if !ok {
			t.Fatalf("unexpected or duplicate facet %q", item.Field)
		}
		if len(item.Buckets) == 0 || item.Buckets[0] != want {
			t.Fatalf("%s buckets = %v, want first %v", item.Field, item.Buckets, want)
		}
		delete(wantHead, item.Field)
	}
	if len(wantHead) != 0 {
		t.Fatalf("missing snapshot facets: %v", wantHead)
	}
	// The subjects of the large Corpus were counted from the values the
	// refresh could hold, and the answer says so.
	if !got.Approximate {
		t.Fatal("default facets are exact, want the subjects of the large Corpus marked approximate")
	}
}
