package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

func sliceContainsID(s snapshotSlice, id string) bool {
	if s.hasLower && id < s.lower {
		return false
	}
	if s.hasUpper && id >= s.upper {
		return false
	}
	return true
}

// Owns keyspace partitioning invariants, SQL placeholder completeness,
// accumulator exactness & memory/cardinality budgets, and backoff decay and peer recovery.
func TestFacetSnapshotSlicedPartitioningAndAccumulatorParity(t *testing.T) {
	t.Parallel()

	t.Run("slice_count_scaling", func(t *testing.T) {
		for _, tc := range []struct {
			est  int64
			want int
		}{
			{0, 1},
			{80_000, 1},
			{facetSnapshotSliceThreshold, 1},
			{facetSnapshotSliceThreshold + 1, 4},
			{800_000, 4},
			{800_001, 8},
			{10_000_000, 64},
			{90_000_000, 512},
			{130_000_000, 1024},
			{500_000_000, 4096},
			{1_000_000_000, 4096},
		} {
			if got := facetSnapshotSliceCount(tc.est); got != tc.want {
				t.Fatalf("facetSnapshotSliceCount(%d) = %d, want %d", tc.est, got, tc.want)
			}
		}
	})

	t.Run("disjoint_complete_keyspace_coverage", func(t *testing.T) {
		adversarialIDs := []string{
			"",
			"\x01",
			"000",
			"AAA",
			"alpha-doc",
			"doc_0001",
			"record_",
			"record_0",
			"record_00",
			"record_000",
			"record_0000",
			"record_001",
			"record_00ff",
			"record_10",
			"record_3fff",
			"record_4",
			"record_400",
			"record_4000",
			"record_7fff",
			"record_800",
			"record_9999",
			"record_AAAA",
			"record_c00",
			"record_ffe",
			"record_fff",
			"record_ffff",
			"record_g",
			"record_zzz",
			"zzz",
			"record_🔥",
		}
		var hashIn [8]byte
		for i := range uint64(2048) {
			binary.LittleEndian.PutUint64(hashIn[:], i)
			sum := sha256.Sum256(hashIn[:])
			adversarialIDs = append(adversarialIDs, recordIDPrefix+hex.EncodeToString(sum[:]))
		}

		for _, count := range []int{1, 2, 4, 16, 256, 512, 1024, 4096} {
			slices := facetSnapshotSlices(count)
			if len(slices) != count {
				t.Fatalf("count=%d: len(slices)=%d", count, len(slices))
			}
			if slices[0].hasLower {
				t.Fatalf("count=%d: first slice must be unbounded below, got %+v", count, slices[0])
			}
			if slices[len(slices)-1].hasUpper {
				t.Fatalf("count=%d: last slice must be unbounded above, got %+v", count, slices[len(slices)-1])
			}
			for i := range slices {
				if i > 0 {
					if !slices[i].hasLower || !slices[i-1].hasUpper || slices[i].lower != slices[i-1].upper {
						t.Fatalf("count=%d: non-contiguous boundary between slice %d (%+v) and %d (%+v)", count, i-1, slices[i-1], i, slices[i])
					}
					if slices[i].hasUpper && slices[i].lower >= slices[i].upper {
						t.Fatalf("count=%d: non-monotonic slice %d (%+v)", count, i, slices[i])
					}
				}
			}
			for _, id := range adversarialIDs {
				matches := 0
				for _, sl := range slices {
					if sliceContainsID(sl, id) {
						matches++
					}
				}
				if matches != 1 {
					t.Fatalf("count=%d: id %q matched %d slices, want exactly 1", count, id, matches)
				}
			}
		}
	})

	t.Run("sql_placeholder_bindings", func(t *testing.T) {
		assertAllPlaceholdersBound(t, "facetSnapshotEstimateSQL", facetSnapshotEstimateSQL, []any{"org", "cid", recordIDPrefix, recordIDPrefix + "004"})

		allFields := []content.FacetField{
			{Field: "metadata.language", Type: "string", Limit: 1000},
			{Field: "metadata.subjects", Type: "string_array", Limit: 1000},
			{Field: "metadata.published_at", Type: "datetime", Interval: "day", Limit: 100000},
			{Field: "metadata.rating", Type: "number", Limit: 1000},
			{Field: "metadata.verified", Type: "boolean", Limit: 1000},
		}
		sliceVariants := []struct {
			name  string
			slice *snapshotSlice
		}{
			{"single_shot", nil},
			{"first_slice", &snapshotSlice{upper: "record_400", hasUpper: true}},
			{"middle_slice", &snapshotSlice{lower: "record_400", upper: "record_800", hasLower: true, hasUpper: true}},
			{"last_slice", &snapshotSlice{lower: "record_c00", hasLower: true}},
		}
		contexts := []struct {
			name string
			ctx  context.Context
		}{
			{"unrestricted", context.Background()},
			{"delegated", visibility.WithPrincipals(context.Background(), []string{"user:alice"})},
		}
		for _, c := range contexts {
			for _, sv := range sliceVariants {
				for _, fields := range [][]content.FacetField{nil, allFields} {
					q := content.FacetQuery{
						Records: content.RecordQuery{
							CorpusIDs:    []string{"cid"},
							FilterRoutes: []content.CatalogFilterRoute{{CorpusID: "cid", GenerationID: "gen-1"}},
						},
						Fields: fields,
					}
					sql, args := facetSnapshotCountsSQLForSlice(c.ctx, "org", q, sv.slice)
					label := fmt.Sprintf("%s/%s/fields=%d", c.name, sv.name, len(fields))
					assertAllPlaceholdersBound(t, label, sql, args)
					if sv.slice != nil {
						if !strings.Contains(sql, `records.id COLLATE "C"`) {
							t.Fatalf("%s: sliced SQL missing COLLATE C id bound:\n%s", label, sql)
						}
						if strings.Contains(sql, "row_number()") {
							t.Fatalf("%s: sliced SQL must not truncate per slice with row_number():\n%s", label, sql)
						}
					}
				}
			}
		}
	})

	t.Run("accumulator_top_k_ties_modalities_and_dates", func(t *testing.T) {
		fields := []content.FacetField{
			{Field: "metadata.language", Type: "string", Limit: 3},
			{Field: "metadata.published_at", Type: "datetime", Interval: "day", Limit: 2},
			{Field: "metadata.empty", Type: "string", Limit: 5},
		}
		acc := newFacetSnapshotAccumulator(fields)
		mustAdd := func(mask, field int, val string, count int64) {
			t.Helper()
			acc.addValue(mask, field, []byte(val), count)
		}
		// Slice 0: mixed modalities (text=1, image=2, text|image=3, uncovered=0).
		acc.addMembership(0, 2)
		acc.addMembership(1, 3)
		acc.addMembership(3, 4)
		mustAdd(0, 0, `"de"`, 2)
		mustAdd(1, 0, `"en"`, 2)
		mustAdd(1, 0, `"fr"`, 1)
		mustAdd(3, 0, `"en"`, 1)
		mustAdd(3, 0, `"es"`, 3)
		mustAdd(1, 1, `"2026-03-01T00:00:00Z"`, 5)
		mustAdd(3, 1, `"2026-01-01T00:00:00Z"`, 1)
		// Slice 1: empty (contributes nothing).
		acc.addMembership(0, 0)
		// Slice 2: audio=4, video=8; pushes "2026-01-01" above "2026-02-01" and creates tie on language.
		acc.addMembership(4, 2)
		acc.addMembership(8, 1)
		mustAdd(4, 0, `"de"`, 1) // de=3, en=3, es=3 -> C-order tie: de, en, es; fr=1 dropped by limit=3.
		mustAdd(4, 1, `"2026-02-01T00:00:00Z"`, 2)
		mustAdd(8, 1, `"2026-01-01T00:00:00Z"`, 3) // 2026-01-01=4, 2026-03-01=5, 2026-02-01=2 dropped.

		got := acc.build()
		wantLang := snapshotField{
			Type:     "string",
			Complete: false, // 3 == limit 3 (fr dropped)
			Buckets: []rawBucket{
				{Value: json.RawMessage(`"de"`), Count: 3},
				{Value: json.RawMessage(`"en"`), Count: 3},
				{Value: json.RawMessage(`"es"`), Count: 3},
			},
		}
		if !reflect.DeepEqual(got.Fields["metadata.language"], wantLang) {
			t.Fatalf("language = %#v, want %#v", got.Fields["metadata.language"], wantLang)
		}
		wantDate := snapshotField{
			Type:     "datetime",
			Complete: false,
			Buckets: []rawBucket{
				{Value: json.RawMessage(`"2026-01-01T00:00:00Z"`), Count: 4},
				{Value: json.RawMessage(`"2026-03-01T00:00:00Z"`), Count: 5},
			},
		}
		if !reflect.DeepEqual(got.Fields["metadata.published_at"], wantDate) {
			t.Fatalf("published_at = %#v, want %#v", got.Fields["metadata.published_at"], wantDate)
		}
		if empty := got.Fields["metadata.empty"]; !empty.Complete || len(empty.Buckets) != 0 {
			t.Fatalf("empty field = %#v, want complete with 0 buckets", empty)
		}
		wantCounts := map[string]int64{
			content.ModalityText:  7,
			content.ModalityImage: 4,
			content.ModalityAudio: 2,
			content.ModalityVideo: 1,
		}
		for mod, wantN := range wantCounts {
			if gotN := got.Modalities[mod].Count; gotN != wantN {
				t.Fatalf("modality %s count = %d, want %d", mod, gotN, wantN)
			}
		}
		wantImgLang := snapshotField{
			Type:     "string",
			Complete: true,
			Buckets: []rawBucket{
				{Value: json.RawMessage(`"es"`), Count: 3},
				{Value: json.RawMessage(`"en"`), Count: 1},
			},
		}
		if !reflect.DeepEqual(got.Modalities[content.ModalityImage].Fields["metadata.language"], wantImgLang) {
			t.Fatalf("image language = %#v, want %#v", got.Modalities[content.ModalityImage].Fields["metadata.language"], wantImgLang)
		}
	})

	t.Run("accumulator_budget_drops_least_frequent_values_of_one_field", func(t *testing.T) {
		fields := []content.FacetField{
			{Field: "metadata.author", Type: "string", Limit: 2},
			{Field: "metadata.url", Type: "string", Limit: 3},
		}
		bucket := func(value string, count int64) rawBucket {
			return rawBucket{Value: json.RawMessage(value), Count: count}
		}
		// A budget of 16 entries over 2 fields lets each hold 8 values. The
		// ninth distinct value of a field drops its least frequent half to
		// make room, while repeated hits on a held value drop nothing.
		acc := newFacetSnapshotAccumulatorWithBudget(fields, 16, 1<<20)
		for i := range 8 {
			acc.addValue(1, 0, []byte(fmt.Sprintf(`"v%d"`, i+1)), int64(8-i))
		}
		acc.addValue(2, 0, []byte(`"v1"`), 10)
		acc.addValue(1, 1, []byte(`"u1"`), 2)
		acc.addValue(1, 1, []byte(`"u2"`), 1)
		if acc.approximate[0] || acc.approximate[1] {
			t.Fatal("fields within their budget are marked approximate")
		}
		acc.addValue(1, 0, []byte(`"e"`), 1) // drops v5..v8
		if want := 4 + 1; len(acc.buckets[0]) != want {
			t.Fatalf("author holds %d values after the drop, want the 4 most frequent and the new one", len(acc.buckets[0]))
		}
		got := acc.build()
		wantAuthor := snapshotField{Type: "string", Approximate: true, Buckets: []rawBucket{bucket(`"v1"`, 18), bucket(`"v2"`, 7)}}
		if !reflect.DeepEqual(got.Fields["metadata.author"], wantAuthor) {
			t.Fatalf("author = %#v, want %#v", got.Fields["metadata.author"], wantAuthor)
		}
		if wantURL := (snapshotField{Type: "string", Complete: true, Buckets: []rawBucket{bucket(`"u1"`, 2), bucket(`"u2"`, 1)}}); !reflect.DeepEqual(got.Fields["metadata.url"], wantURL) {
			t.Fatalf("url = %#v, want exact %#v", got.Fields["metadata.url"], wantURL)
		}
		if text := got.Modalities[content.ModalityText].Fields["metadata.author"]; !text.Approximate || text.Complete {
			t.Fatalf("text modality author = %#v, want approximate and incomplete", text)
		}

		// Memory stays bounded however many distinct values arrive.
		for i := range 1000 {
			acc.addValue(1, 0, []byte(fmt.Sprintf(`"w%04d"`, i)), 1)
		}
		if len(acc.entryCounts) > 16 {
			t.Fatalf("accumulator allocated %d entries for a budget of 16", len(acc.entryCounts))
		}

		// A field always holds twice what its snapshot keeps before it drops
		// a value, so a date field with a long range of days stays exact
		// whatever share of the budget is left for it.
		days := newFacetSnapshotAccumulatorWithBudget([]content.FacetField{
			{Field: "metadata.published_at", Type: "datetime", Interval: "day", Limit: 100},
			{Field: "metadata.author", Type: "string", Limit: 10},
		}, 8, 1<<20)
		for i := range 200 {
			days.addValue(1, 0, []byte(fmt.Sprintf(`"2026-%03d"`, i)), 1)
		}
		if days.approximate[0] || len(days.buckets[0]) != 200 {
			t.Fatalf("date field holding its 200 days: approximate=%v held=%d, want exact and all 200", days.approximate[0], len(days.buckets[0]))
		}

		// The byte budget drops values the same way, with room for two fields
		// of 16 bytes each.
		byteCap := newFacetSnapshotAccumulatorWithBudget(fields, 1000, 32)
		byteCap.addValue(1, 0, []byte(`"1234567890"`), 1) // 12 bytes
		byteCap.addValue(1, 0, []byte(`"1234567890"`), 4) // held already
		if byteCap.approximate[0] {
			t.Fatal("a repeated value within the byte budget is marked approximate")
		}
		byteCap.addValue(1, 0, []byte(`"abcdef"`), 1) // 12+8 > 16
		if wantAuthor := (snapshotField{Type: "string", Approximate: true, Buckets: []rawBucket{bucket(`"abcdef"`, 1)}}); !reflect.DeepEqual(byteCap.build().Fields["metadata.author"], wantAuthor) {
			t.Fatalf("byte-budget author = %#v, want %#v", byteCap.build().Fields["metadata.author"], wantAuthor)
		}
	})

	t.Run("backoff_time_decay_and_cross_replica_recovery", func(t *testing.T) {
		tracker := &snapshotBackoffTracker{}
		t0 := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
		taken1 := t0.Add(-5 * time.Minute)
		taken2 := t0.Add(2 * time.Minute)

		if d := tracker.recordFailureAt(nil, "org", "cid", "gen-1", &taken1, t0); d != 30*time.Second {
			t.Fatalf("failure 1 = %v, want 30s", d)
		}
		if d := tracker.recordFailureAt(nil, "org", "cid", "gen-1", &taken1, t0.Add(1*time.Minute)); d != 1*time.Minute {
			t.Fatalf("failure 2 = %v, want 1m", d)
		}
		// Another replica succeeded and advanced taken_at -> resets immediately to 30s.
		if d := tracker.recordFailureAt(nil, "org", "cid", "gen-1", &taken2, t0.Add(3*time.Minute)); d != 30*time.Second {
			t.Fatalf("after peer taken_at advance = %v, want 30s", d)
		}
		// Escalate again, then verify > 2*facetSnapshotMaxFailBackoff quiet time decays back to 30s.
		if d := tracker.recordFailureAt(nil, "org", "cid", "gen-1", &taken2, t0.Add(4*time.Minute)); d != 1*time.Minute {
			t.Fatalf("re-escalated failure 2 = %v, want 1m", d)
		}
		if d := tracker.recordFailureAt(nil, "org", "cid", "gen-1", &taken2, t0.Add(4*time.Minute+2*facetSnapshotMaxFailBackoff+time.Second)); d != 30*time.Second {
			t.Fatalf("after 2*maxBackoff quiet time = %v, want 30s", d)
		}
	})
}

// The tracer observes real transactions and lets the test change database state
// at a query boundary. PostgreSQL executes every statement and returns its rows.
type snapshotRefreshTrace func(context.Context, *pgx.Conn, string)

func (trace snapshotRefreshTrace) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	trace(ctx, conn, data.SQL)
	return ctx
}

func (snapshotRefreshTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func assertExplainUsesIndex(t *testing.T, label string, explainJSON []byte, relation, wantIndex string) {
	t.Helper()
	var plans []struct {
		Plan map[string]any `json:"Plan"`
	}
	if err := json.Unmarshal(explainJSON, &plans); err != nil || len(plans) != 1 {
		t.Fatalf("%s: unmarshal explain: %v\n%s", label, err, explainJSON)
	}
	foundRelation, foundIndex := false, false
	var walk func(map[string]any)
	walk = func(node map[string]any) {
		if rel, _ := node["Relation Name"].(string); rel == relation {
			foundRelation = true
			if idx, _ := node["Index Name"].(string); idx == wantIndex {
				foundIndex = true
			}
		}
		if children, ok := node["Plans"].([]any); ok {
			for _, child := range children {
				if m, ok := child.(map[string]any); ok {
					walk(m)
				}
			}
		}
	}
	walk(plans[0].Plan)
	if !foundRelation || !foundIndex {
		t.Fatalf("%s: relation=%q found=%t index=%q found=%t in plan:\n%s", label, relation, foundRelation, wantIndex, foundIndex, explainJSON)
	}
}

// Owns real PostgreSQL 17 parity between sliced refreshFacetSnapshot and
// single-shot buildFacetSnapshot across non-hex record IDs, exact slice
// boundaries, empty slices, shared current_version_id, multiple modalities,
// all declared facet types, EXPLAIN plan proofs (records_catalog_order under
// custom & generic plans, and corpus_record_totals skipping records),
// transaction budgets, route and lease fencing, and failure backoff.
func TestFacetSnapshotSlicedPostgresParityAndBackoff(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool := indexedAdapterPool(t, ctx)

	const org = "sliced-snap-parity"
	const cid = "corpus-sliced"
	const gen = "gen-sliced-1"
	const nextGen = "gen-sliced-2"

	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("exec %q: %v", sql, err)
		}
	}

	exec(`INSERT INTO corpora(organization,id,request_key,canonical_request,name,retrieval)
 VALUES($1,$2,$2,'\x'::bytea,$2,'{}'::jsonb)`, org, cid)
	exec(`INSERT INTO projection_generations(id,collection,profile_version,active,metadata_projected)
 VALUES($1,'SlicedParity1','fixture',true,true),($2,'SlicedParity2','fixture',false,true)`, gen, nextGen)
	exec(`INSERT INTO content_blobs(organization,blob_id,object_key,sha256,byte_length)
 VALUES($1,'b1','k1','s1',1)`, org)
	exec(`INSERT INTO visibility_grants(organization,corpus_id,source_namespace,visibility,allowed_principals)
 VALUES($1,$2,'pub','public','{}')`, org, cid)

	seedDoc := func(recordID, versionID string, modalityMask int, withdrawn, ready, quarantined, tombstoned bool, meta map[string]any) {
		t.Helper()
		exec(`INSERT INTO records(organization,id,corpus_id,namespace,record_key,current_version_id,current_accepted_at,current_modality_mask,withdrawn)
 VALUES($1,$2,$3,'pub',$2,$4,'2026-10-01T00:00:00Z',$5,$6)`, org, recordID, cid, versionID, modalityMask, withdrawn)
		exec(`INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,source_position,provenance,text_blob_id,manifest_blob_id,baseline_ready,quarantined)
 VALUES($1,$2,$3,'text',$2,1,'','{}'::jsonb,'b1','b1',$4,$5)
 ON CONFLICT (organization,id) DO NOTHING`, org, versionID, recordID, ready, quarantined)
		if tombstoned {
			exec(`INSERT INTO tombstones(organization,record_id) VALUES($1,$2)`, org, recordID)
		}
		if modalityMask > 0 {
			exec(`INSERT INTO segmentations(organization,id,version_id,recipe,digest,modality_mask)
 VALUES($1,$2,$2,'fixture',$2,$3)
 ON CONFLICT (organization,id) DO NOTHING`, org, versionID, modalityMask)
			exec(`INSERT INTO projection_coverage(organization,version_id,generation_id,segmentation_id,role)
 VALUES($1,$2,$3,$2,'served')
 ON CONFLICT DO NOTHING`, org, versionID, gen)
		}
		if meta != nil {
			raw, err := json.Marshal(meta)
			if err != nil {
				t.Fatal(err)
			}
			exec(`INSERT INTO projection_metadata(organization,version_id,generation_id,data)
 VALUES($1,$2,$3,$4::jsonb)
 ON CONFLICT (organization,version_id,generation_id) DO NOTHING`, org, versionID, gen, string(raw))
		}
	}

	// Slice 0: (-inf, "record_400") — non-hex prefixes + hex IDs.
	seedDoc("000-before-prefix", "v1", 1, false, true, false, false, map[string]any{
		"metadata.language":     "en",
		"metadata.subjects":     []string{"sea", "sea", "alpha"},
		"metadata.published_at": "2026-10-01T23:59:59.999Z",
		"metadata.rating":       5,
		"metadata.verified":     true,
	})
	seedDoc("record_", "v2", 3, false, true, false, false, map[string]any{
		"metadata.language":     "fr",
		"metadata.subjects":     []string{"beta", "alpha"},
		"metadata.published_at": "2026-10-02T01:30:00.000+02:00", // previous UTC day: 2026-10-01
		"metadata.rating":       4,
		"metadata.verified":     false,
	})
	seedDoc("record_3fff9999", "v3", 0, false, true, false, false, map[string]any{
		"metadata.language":     "de",
		"metadata.subjects":     []string{"wind"},
		"metadata.published_at": "2026-10-05T12:00:00Z",
		"metadata.rating":       5,
	})
	// Slice 1: ["record_400", "record_800") — exact lower boundary + shared version with Slice 3.
	seedDoc("record_400", "v4", 2, false, true, false, false, map[string]any{
		"metadata.language":     "en",
		"metadata.subjects":     []string{"sea", "wind"},
		"metadata.published_at": "2027-01-01T00:00:00.000Z",
		"metadata.rating":       3,
		"metadata.verified":     true,
	})
	seedDoc("record_5555", "v_shared", 4, false, true, false, false, map[string]any{
		"metadata.language":     "es",
		"metadata.subjects":     []string{"gamma"},
		"metadata.published_at": "2026-11-15T08:00:00Z",
	})
	// Slice 2: ["record_800", "record_c00") — intentionally EMPTY!
	// Slice 3: ["record_c00", +inf) — exact boundary, shared version, non-hex tail, and ineligible rows.
	seedDoc("record_c00", "v_shared", 4, false, true, false, false, nil)
	seedDoc("record_zzzz", "v6", 8, false, true, false, false, map[string]any{
		"metadata.language":     "fr",
		"metadata.subjects":     []string{"beta"},
		"metadata.published_at": "2026-10-05T23:00:00Z",
		"metadata.rating":       4,
		"metadata.verified":     true,
	})
	seedDoc("zzz-after-all", "v7", 1|8, false, true, false, false, map[string]any{
		"metadata.language":     "en",
		"metadata.subjects":     []string{"alpha"},
		"metadata.published_at": "2026-10-01T00:00:00Z",
	})
	// Ineligible records across slices must be excluded in both single-shot and sliced builds.
	seedDoc("001-withdrawn", "v_w", 1, true, true, false, false, map[string]any{"metadata.language": "hidden"})
	seedDoc("record_600-quarantined", "v_q", 1, false, true, true, false, map[string]any{"metadata.language": "hidden"})
	seedDoc("record_d00-unready", "v_u", 1, false, false, false, false, map[string]any{"metadata.language": "hidden"})
	seedDoc("zzz-tombstoned", "v_t", 1, false, true, false, true, map[string]any{"metadata.language": "hidden"})

	fields := []content.FacetField{
		{Field: "metadata.language", Type: "string", Limit: facetSnapshotValues},
		{Field: "metadata.subjects", Type: "string_array", Limit: facetSnapshotValues},
		{Field: "metadata.published_at", Type: "datetime", Interval: "day", Limit: facetSnapshotDays},
		{Field: "metadata.rating", Type: "number", Limit: facetSnapshotValues},
		{Field: "metadata.verified", Type: "boolean", Limit: facetSnapshotValues},
	}

	loadSnapshot := func() (snap facetSnapshot, taken time.Time, lease *time.Time) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT data,taken_at,refreshing_until FROM facet_snapshots
 WHERE organization=$1 AND corpus_id=$2`, org, cid).Scan(&snap, &taken, &lease); err != nil {
			t.Fatalf("load stored snapshot: %v", err)
		}
		return snap, taken, lease
	}

	var countQueries int
	var onCount func(context.Context, *pgx.Conn)
	var beforeEstimate func()
	cfg := pool.Config().Copy()
	// Reuse one session so distinct virtual transaction IDs prove that slices
	// are separate transactions even when they use the same connection.
	cfg.MaxConns = 1
	cfg.ConnConfig.Tracer = snapshotRefreshTrace(func(ctx context.Context, conn *pgx.Conn, sql string) {
		if beforeEstimate != nil && sql == facetSnapshotEstimateSQL {
			beforeEstimate()
		}
		if strings.Contains(sql, "/* facet snapshot */") {
			countQueries++
			if onCount != nil {
				onCount(ctx, conn)
			}
		}
	})
	tracedPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer tracedPool.Close()
	store := RecordStore{Pool: tracedPool}

	assertCountTransactions := func(wantQueries int, wantTimeout string) {
		t.Helper()
		countQueries = 0
		transactions := make(map[string]bool)
		var backendPID uint32
		onCount = func(ctx context.Context, conn *pgx.Conn) {
			var id, isolation, readOnly, timeout string
			err := conn.QueryRow(ctx, `SELECT virtualtransaction, current_setting('transaction_isolation'),
 current_setting('transaction_read_only'), current_setting('statement_timeout')
 FROM pg_locks WHERE pid=pg_backend_pid() AND locktype='virtualxid' AND granted`).Scan(&id, &isolation, &readOnly, &timeout)
			if err != nil {
				t.Fatalf("inspect count transaction %d: %v", countQueries, err)
			}
			if isolation != "read committed" || readOnly != "on" || timeout != wantTimeout {
				t.Fatalf("count transaction %d: isolation=%q read_only=%q timeout=%q, want read committed, on, %s",
					countQueries, isolation, readOnly, timeout, wantTimeout)
			}
			if countQueries == 1 {
				backendPID = conn.PgConn().PID()
			}
			if pid := conn.PgConn().PID(); pid != backendPID {
				t.Fatalf("count transaction %d used backend %d, want reused backend %d", countQueries, pid, backendPID)
			}
			transactions[id] = true
		}
		defer func() { onCount = nil }()
		if err := store.refreshFacetSnapshot(ctx, org, cid, gen, fields); err != nil {
			t.Fatalf("refresh with %d count queries expected: %v", wantQueries, err)
		}
		if countQueries != wantQueries || len(transactions) != wantQueries {
			t.Fatalf("refresh used %d count queries in %d transactions, want %d of each", countQueries, len(transactions), wantQueries)
		}
		conn, err := tracedPool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
		pgConn := conn.Conn().PgConn()
		if pgConn.PID() != backendPID || pgConn.TxStatus() != 'I' {
			t.Fatalf("refresh left backend %d with status %q, want reused backend %d idle", pgConn.PID(), pgConn.TxStatus(), backendPID)
		}
	}

	// The same small Corpus supplies the single-shot reference.
	assertCountTransactions(1, "2min")
	wantSnap, _, lease := loadSnapshot()
	if lease != nil {
		t.Fatalf("single-shot refresh left lease %v", lease)
	}

	q := content.FacetQuery{
		Records: content.RecordQuery{
			CorpusIDs:    []string{cid},
			FilterRoutes: []content.CatalogFilterRoute{{CorpusID: cid, GenerationID: gen}},
		},
		Fields: fields,
	}
	// Seed bootstrapped corpus_record_totals above facetSnapshotSliceThreshold so
	// refreshFacetSnapshot naturally takes the 4-slice production path.
	exec(`INSERT INTO corpus_record_totals(organization,corpus_id,shard,eligible,catalog)
 VALUES($1,$2,0,300000,300000)`, org, cid)
	exec(`INSERT INTO corpus_record_bootstrap(organization,corpus_id,complete)
 VALUES($1,$2,true)`, org, cid)

	// EXPLAIN proofs:
	// 1) Bootstrapped facetSnapshotEstimateSQL reads corpus_record_totals without touching records.
	var estExplain []byte
	if err := pool.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+facetSnapshotEstimateSQL,
		org, cid, recordIDPrefix, recordIDPrefix+"004").Scan(&estExplain); err != nil {
		t.Fatalf("explain bootstrapped estimate: %v", err)
	}
	if facetSample500mPerfExecutedRelation(t, estExplain, "records") {
		t.Fatalf("bootstrapped facetSnapshotEstimateSQL executed records scan:\n%s", estExplain)
	}
	if !facetSample500mPerfExecutedRelation(t, estExplain, "corpus_record_totals") {
		t.Fatalf("bootstrapped facetSnapshotEstimateSQL did not read corpus_record_totals:\n%s", estExplain)
	}

	// 2) facetSnapshotCountsSQLForSlice uses records_catalog_order under both
	//    force_custom_plan and force_generic_plan (PostgreSQL 17 GENERIC_PLAN).
	exec(`ANALYZE records, record_versions, projection_coverage, projection_metadata`)
	midSlice := snapshotSlice{lower: "record_400", upper: "record_800", hasLower: true, hasUpper: true}
	sliceSQL, sliceArgs := facetSnapshotCountsSQLForSlice(ctx, org, q, &midSlice)
	for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
		tx, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
		if err != nil {
			t.Fatalf("begin %s explain: %v", mode, err)
		}
		if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan='off'`); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("disable seqscan %s: %v", mode, err)
		}
		if _, err := tx.Exec(ctx, `SET LOCAL plan_cache_mode='`+mode+`'`); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("set plan_cache_mode %s: %v", mode, err)
		}
		var planJSON []byte
		if mode == "force_generic_plan" {
			var results []*pgconn.Result
			results, err = tx.Conn().PgConn().Exec(ctx, "EXPLAIN (GENERIC_PLAN, FORMAT JSON) "+sliceSQL).ReadAll()
			if err == nil {
				if len(results) == 0 || len(results[0].Rows) == 0 || len(results[0].Rows[0]) == 0 {
					err = errors.New("empty EXPLAIN GENERIC_PLAN result")
				} else {
					planJSON = results[0].Rows[0][0]
				}
			}
		} else {
			err = tx.QueryRow(ctx, "EXPLAIN (FORMAT JSON) "+sliceSQL, sliceArgs...).Scan(&planJSON)
		}
		_ = tx.Rollback(ctx)
		if err != nil {
			t.Fatalf("explain %s: %v", mode, err)
		}
		assertExplainUsesIndex(t, "sliced/"+mode, planJSON, "records", "records_catalog_order")
	}

	expireSnapshot := func() {
		exec(`UPDATE facet_snapshots SET taken_at=now()-interval '1 hour',refreshing_until=NULL WHERE organization=$1 AND corpus_id=$2`, org, cid)
	}
	expireSnapshot()
	assertCountTransactions(4, "30s")
	gotSnap, _, lease := loadSnapshot()
	if lease != nil {
		t.Fatalf("sliced refresh left lease %v", lease)
	}
	if !reflect.DeepEqual(gotSnap, wantSnap) {
		t.Fatalf("sliced snapshot mismatch vs single-shot:\ngot=%#v\nwant=%#v", gotSnap, wantSnap)
	}
	// Verify every non-hex and shared-version record was counted (8 eligible docs total).
	var langTotal int64
	for _, b := range gotSnap.Fields["metadata.language"].Buckets {
		langTotal += b.Count
	}
	if langTotal != 8 {
		t.Fatalf("total counted language docs = %d, want 8 (including non-hex & shared version)", langTotal)
	}

	expireSnapshot()
	_, staleTaken, _ := loadSnapshot()
	assertSnapshotPreserved := func(wantLease *time.Time) {
		t.Helper()
		snap, taken, lease := loadSnapshot()
		if !reflect.DeepEqual(snap, wantSnap) || !taken.Equal(staleTaken) || !reflect.DeepEqual(lease, wantLease) {
			t.Fatalf("snapshot after aborted refresh: same data=%t, taken_at=%v, lease=%v; want original data, taken_at=%v, lease=%v",
				reflect.DeepEqual(snap, wantSnap), taken, lease, staleTaken, wantLease)
		}
	}

	countQueries = 0
	onCount = func(context.Context, *pgx.Conn) {
		if countQueries == 2 {
			exec(`INSERT INTO corpus_projection_routes(organization,corpus_id,generation_id) VALUES($1,$2,$3)`, org, cid, nextGen)
		}
	}
	if err := store.refreshFacetSnapshot(ctx, org, cid, gen, fields); err != nil {
		t.Fatalf("route changed during refresh: %v", err)
	}
	onCount = nil
	if countQueries != 2 {
		t.Fatalf("route changed before slice 2: executed %d count queries, want 2", countQueries)
	}
	assertSnapshotPreserved(nil)
	exec(`DELETE FROM corpus_projection_routes WHERE organization=$1 AND corpus_id=$2`, org, cid)

	// Give the acquired lease an already elapsed deadline so renewal is due
	// before the first slice. Replace it from another session after acquisition.
	exec(`CREATE FUNCTION expire_snapshot_test_lease() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN
  IF OLD.refreshing_until IS NULL THEN
   NEW.refreshing_until := clock_timestamp()-interval '1 second';
  END IF;
  RETURN NEW;
 END $$`)
	exec(`CREATE TRIGGER expire_snapshot_test_lease BEFORE UPDATE OF refreshing_until ON facet_snapshots
 FOR EACH ROW EXECUTE FUNCTION expire_snapshot_test_lease()`)
	countQueries = 0
	var replacement time.Time
	var replaceErr error
	beforeEstimate = func() {
		replaceErr = pool.QueryRow(ctx, `UPDATE facet_snapshots SET refreshing_until=now()+interval '1 hour'
 WHERE organization=$1 AND corpus_id=$2 RETURNING refreshing_until`, org, cid).Scan(&replacement)
	}
	err = store.refreshFacetSnapshot(ctx, org, cid, gen, fields)
	if replaceErr != nil {
		t.Fatalf("replace refresh lease: %v", replaceErr)
	}
	if !errors.Is(err, errSnapshotLeaseLost) {
		t.Fatalf("replaced lease: got %v, want %v", err, errSnapshotLeaseLost)
	}
	beforeEstimate = nil
	if countQueries != 0 {
		t.Fatalf("lost lease before first slice: executed %d count queries, want 0", countQueries)
	}
	assertSnapshotPreserved(&replacement)
	exec(`DROP TRIGGER expire_snapshot_test_lease ON facet_snapshots`)

	// PostgreSQL cancels the slice on its statement budget while another
	// transaction holds a conflicting lock. Shorten the budget after checking
	// the real settings above so the test can exercise expiry cheaply.
	failRefresh := func(generation string, wantDelay time.Duration) {
		t.Helper()
		exec(`UPDATE facet_snapshots SET refreshing_until=NULL WHERE organization=$1 AND corpus_id=$2`, org, cid)
		var before time.Time
		if err := pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&before); err != nil {
			t.Fatal(err)
		}
		blocker, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer blocker.Rollback(ctx)
		if _, err := blocker.Exec(ctx, `LOCK TABLE projection_metadata IN ACCESS EXCLUSIVE MODE`); err != nil {
			t.Fatalf("lock slice input: %v", err)
		}
		countQueries = 0
		onCount = func(ctx context.Context, conn *pgx.Conn) {
			if _, err := conn.Exec(ctx, `SET LOCAL statement_timeout='10ms'`); err != nil {
				t.Fatalf("shorten slice statement timeout: %v", err)
			}
		}
		defer func() { onCount = nil }()
		err = store.refreshFacetSnapshot(ctx, org, cid, generation, fields)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "57014" || countQueries != 1 {
			t.Fatalf("timed-out refresh: error=%v, count queries=%d, want PostgreSQL 57014 after one query", err, countQueries)
		}
		_, _, lease := loadSnapshot()
		var after time.Time
		if err := pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&after); err != nil {
			t.Fatal(err)
		}
		if lease == nil || lease.Before(before.Add(wantDelay)) || lease.After(after.Add(wantDelay)) {
			t.Fatalf("failure lease = %v, want %v after refresh failure between %v and %v", lease, wantDelay, before, after)
		}
		assertSnapshotPreserved(lease)
	}
	for _, delay := range []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 5 * time.Minute, 15 * time.Minute, 15 * time.Minute} {
		failRefresh(gen, delay)
	}

	exec(`UPDATE facet_snapshots SET refreshing_until=NULL WHERE organization=$1 AND corpus_id=$2`, org, cid)
	if err := store.refreshFacetSnapshot(ctx, org, cid, gen, fields); err != nil {
		t.Fatalf("recovery refresh: %v", err)
	}
	recovered, recoveredAt, lease := loadSnapshot()
	if !reflect.DeepEqual(recovered, wantSnap) || !recoveredAt.After(staleTaken) || lease != nil {
		t.Fatalf("recovery refresh: same data=%t, taken_at=%v, lease=%v; want original counts, newer timestamp and no lease",
			reflect.DeepEqual(recovered, wantSnap), recoveredAt, lease)
	}
	// Restore the old timestamp to make the next failure depend on the local
	// reset rather than the tracker's handling of a peer's newer snapshot.
	exec(`UPDATE facet_snapshots SET taken_at=$3 WHERE organization=$1 AND corpus_id=$2`, org, cid, staleTaken)
	failRefresh(gen, 30*time.Second)
	failRefresh(gen, time.Minute)

	// A peer advanced the published timestamp. Age it enough that a refresh
	// can start, while keeping it newer than our last observed timestamp.
	staleTaken = staleTaken.Add(time.Minute)
	exec(`UPDATE facet_snapshots SET taken_at=$3 WHERE organization=$1 AND corpus_id=$2`, org, cid, staleTaken)
	failRefresh(gen, 30*time.Second)
	failRefresh(gen, time.Minute)

	// A different routed generation resets the count with the same timestamp.
	exec(`INSERT INTO corpus_projection_routes(organization,corpus_id,generation_id) VALUES($1,$2,$3)`, org, cid, nextGen)
	failRefresh(nextGen, 30*time.Second)
	failRefresh(nextGen, time.Minute)
}
