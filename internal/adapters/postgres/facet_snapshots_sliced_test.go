package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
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
// accumulator exactness & memory/cardinality budgets, and backoff decay/reset.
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

type slicedWireMockState struct {
	mu                 sync.Mutex
	estimatedRecords   int64
	leaseDuration      time.Duration // default facetSnapshotLease when 0
	storedTakenAt      *time.Time
	failSliceAt        int // 1-based slice call index that returns failErrCode, 0 = disabled
	failErrCode        string
	routeChangeAtSlice int // 1-based slice call index that returns routeOK=false, 0 = disabled
	leaseLostOnRenew   bool
	sliceSQLs          []string
	beginQueries       []string
	rollbackCount      int
	backoffSeconds     []float64
	clearedLeaseCount  int
	publishedCount     int
	snapshotCallCount  int
	renewCallCount     int
}

func newSlicedWireMockPool(t *testing.T, state *slicedWireMockState) *pgxpool.Pool {
	t.Helper()

	const (
		oidBool        = 16
		oidInt8        = 20
		oidInt4        = 23
		oidText        = 25
		oidFloat8      = 701
		oidBoolArray   = 1000
		oidInt4Array   = 1007
		oidTextArray   = 1009
		oidTimestamptz = 1184
		oidJSONB       = 3802
	)

	paramOIDsFor := func(sql string) []uint32 {
		switch {
		case strings.Contains(sql, "INSERT INTO facet_snapshots"):
			return []uint32{oidText, oidText, oidText, oidFloat8, oidFloat8, oidFloat8}
		case strings.Contains(sql, "corpus_record_totals"):
			return []uint32{oidText, oidText, oidText, oidText}
		case strings.Contains(sql, "SET refreshing_until=NULL"):
			return []uint32{oidText, oidText, oidTimestamptz}
		case strings.Contains(sql, "SET refreshing_until=now()+"):
			return []uint32{oidText, oidText, oidFloat8, oidTimestamptz}
		case strings.Contains(sql, "SET generation_id=$3"):
			return []uint32{oidText, oidText, oidText, oidJSONB, oidTimestamptz, oidInt8, oidTimestamptz}
		case strings.Contains(sql, "/* facet snapshot */"):
			maxIdx := 0
			for _, m := range facetSample500mPerfPlaceholderRe.FindAllStringSubmatch(sql, -1) {
				if idx, err := strconv.Atoi(m[1]); err == nil && idx > maxIdx {
					maxIdx = idx
				}
			}
			oids := make([]uint32, maxIdx)
			for i := range oids {
				oids[i] = oidText
			}
			if strings.Contains(sql, "slice_totals") && maxIdx >= 3 {
				oids[maxIdx-3], oids[maxIdx-2], oids[maxIdx-1] = oidTextArray, oidBoolArray, oidBoolArray
			} else if strings.Contains(sql, "WITH ORDINALITY AS f(field,is_date,lim,legacy,ordinal)") && maxIdx >= 4 {
				oids[maxIdx-4], oids[maxIdx-3], oids[maxIdx-2], oids[maxIdx-1] = oidTextArray, oidBoolArray, oidInt4Array, oidBoolArray
			}
			return oids
		default:
			return nil
		}
	}

	fieldsFor := func(sql string) []pgproto3.FieldDescription {
		col := func(name string, oid uint32) pgproto3.FieldDescription {
			return pgproto3.FieldDescription{Name: []byte(name), DataTypeOID: oid, Format: 0}
		}
		switch {
		case strings.Contains(sql, "INSERT INTO facet_snapshots"):
			return []pgproto3.FieldDescription{
				col("clock_timestamp", oidTimestamptz),
				col("refreshing_until", oidTimestamptz),
				col("taken_at", oidTimestamptz),
			}
		case strings.Contains(sql, "RETURNING refreshing_until"):
			return []pgproto3.FieldDescription{col("refreshing_until", oidTimestamptz)}
		case strings.Contains(sql, "corpus_record_totals"):
			return []pgproto3.FieldDescription{col("total", oidInt8)}
		case strings.Contains(sql, "/* facet snapshot */"):
			return []pgproto3.FieldDescription{
				col("ok", oidBool), col("mask", oidInt4), col("idx", oidInt4), col("value", oidJSONB), col("count", oidInt8),
			}
		default:
			return nil
		}
	}

	encodeCell := func(oid uint32, text []byte, format int16) []byte {
		if text == nil || format == 0 {
			return text
		}
		switch oid {
		case oidBool:
			if string(text) == "t" {
				return []byte{1}
			}
			return []byte{0}
		case oidInt4:
			v, _ := strconv.ParseInt(string(text), 10, 32)
			var buf [4]byte
			binary.BigEndian.PutUint32(buf[:], uint32(int32(v)))
			return buf[:]
		case oidInt8:
			v, _ := strconv.ParseInt(string(text), 10, 64)
			var buf [8]byte
			binary.BigEndian.PutUint64(buf[:], uint64(v))
			return buf[:]
		case oidTimestamptz:
			ts, _ := time.Parse(time.RFC3339Nano, string(text))
			micros := ts.UTC().Sub(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)).Microseconds()
			var buf [8]byte
			binary.BigEndian.PutUint64(buf[:], uint64(micros))
			return buf[:]
		case oidJSONB:
			return append([]byte{1}, text...)
		default:
			return text
		}
	}

	serveConn := func(server net.Conn) {
		defer server.Close()
		b := pgproto3.NewBackend(server, server)
		startup, err := b.ReceiveStartupMessage()
		if err != nil {
			return
		}
		if _, ok := startup.(*pgproto3.SSLRequest); ok {
			if _, err = server.Write([]byte{'N'}); err != nil {
				return
			}
			if _, err = b.ReceiveStartupMessage(); err != nil {
				return
			}
		}
		for _, m := range []pgproto3.BackendMessage{
			&pgproto3.AuthenticationOk{},
			&pgproto3.ParameterStatus{Name: "server_version", Value: "17.12"},
			&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"},
			&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"},
			&pgproto3.BackendKeyData{ProcessID: 1, SecretKey: []byte{0, 0, 0, 1}},
			&pgproto3.ReadyForQuery{TxStatus: 'I'},
		} {
			b.Send(m)
		}
		if err = b.Flush(); err != nil {
			return
		}

		stmts := map[string]string{}
		var boundSQL string
		var boundParams [][]byte
		var boundParamFormats, boundResultFormats []int16
		txStatus := byte('I')
		for {
			msg, err := b.Receive()
			if err != nil {
				return
			}
			switch m := msg.(type) {
			case *pgproto3.Terminate:
				return
			case *pgproto3.Query:
				for _, part := range strings.Split(m.String, ";") {
					stmt := strings.TrimSpace(part)
					if stmt == "" {
						continue
					}
					upper := strings.ToUpper(stmt)
					switch {
					case strings.HasPrefix(upper, "BEGIN"):
						txStatus = 'T'
						state.mu.Lock()
						state.beginQueries = append(state.beginQueries, m.String)
						state.mu.Unlock()
						b.Send(&pgproto3.CommandComplete{CommandTag: []byte("BEGIN")})
					case strings.HasPrefix(upper, "ROLLBACK"):
						txStatus = 'I'
						state.mu.Lock()
						state.rollbackCount++
						state.mu.Unlock()
						b.Send(&pgproto3.CommandComplete{CommandTag: []byte("ROLLBACK")})
					case strings.HasPrefix(upper, "SET "):
						b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SET")})
					default:
						b.Send(&pgproto3.CommandComplete{CommandTag: []byte("OK")})
					}
				}
				b.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
				if err = b.Flush(); err != nil {
					return
				}
			case *pgproto3.Parse:
				stmts[m.Name] = m.Query
				b.Send(&pgproto3.ParseComplete{})
			case *pgproto3.Describe:
				sql := stmts[m.Name]
				b.Send(&pgproto3.ParameterDescription{ParameterOIDs: paramOIDsFor(sql)})
				if cols := fieldsFor(sql); len(cols) > 0 {
					b.Send(&pgproto3.RowDescription{Fields: cols})
				} else {
					b.Send(&pgproto3.NoData{})
				}
			case *pgproto3.Bind:
				boundSQL = stmts[m.PreparedStatement]
				boundParams = append([][]byte(nil), m.Parameters...)
				boundParamFormats = append([]int16(nil), m.ParameterFormatCodes...)
				boundResultFormats = append([]int16(nil), m.ResultFormatCodes...)
				b.Send(&pgproto3.BindComplete{})
			case *pgproto3.Execute:
				cols := fieldsFor(boundSQL)
				var rows [][][]byte
				tag := "SELECT 1"
				var pgErr *pgproto3.ErrorResponse

				paramFmt := func(i int) int16 {
					if len(boundParamFormats) == 1 {
						return boundParamFormats[0]
					}
					if i < len(boundParamFormats) {
						return boundParamFormats[i]
					}
					return 0
				}

				state.mu.Lock()
				switch {
				case strings.Contains(boundSQL, "INSERT INTO facet_snapshots"):
					now := time.Now().UTC().Truncate(time.Microsecond)
					dur := state.leaseDuration
					if dur == 0 && !state.leaseLostOnRenew {
						dur = facetSnapshotLease
					}
					var takenBytes []byte
					if state.storedTakenAt != nil {
						takenBytes = []byte(state.storedTakenAt.UTC().Format(time.RFC3339Nano))
					}
					rows = [][][]byte{{
						[]byte(now.Format(time.RFC3339Nano)),
						[]byte(now.Add(dur).Format(time.RFC3339Nano)),
						takenBytes,
					}}
				case strings.Contains(boundSQL, "RETURNING refreshing_until"):
					state.renewCallCount++
					if state.leaseLostOnRenew {
						tag = "UPDATE 0"
					} else {
						renewed := time.Now().UTC().Add(facetSnapshotLease).Truncate(time.Microsecond)
						rows = [][][]byte{{[]byte(renewed.Format(time.RFC3339Nano))}}
						tag = "UPDATE 1"
					}
				case strings.Contains(boundSQL, "corpus_record_totals"):
					rows = [][][]byte{{[]byte(strconv.FormatInt(state.estimatedRecords, 10))}}
				case strings.Contains(boundSQL, "SET refreshing_until=NULL"):
					state.clearedLeaseCount++
					tag = "UPDATE 1"
				case strings.Contains(boundSQL, "SET refreshing_until=now()+"):
					if len(boundParams) >= 3 {
						raw := boundParams[2]
						var sec float64
						if paramFmt(2) == 1 && len(raw) == 8 {
							sec = math.Float64frombits(binary.BigEndian.Uint64(raw))
						} else {
							sec, _ = strconv.ParseFloat(string(raw), 64)
						}
						state.backoffSeconds = append(state.backoffSeconds, sec)
					}
					tag = "UPDATE 1"
				case strings.Contains(boundSQL, "SET generation_id=$3"):
					state.publishedCount++
					tag = "UPDATE 1"
				case strings.Contains(boundSQL, "/* facet snapshot */"):
					state.snapshotCallCount++
					callIdx := state.snapshotCallCount
					state.sliceSQLs = append(state.sliceSQLs, boundSQL)
					switch {
					case state.failSliceAt > 0 && callIdx == state.failSliceAt:
						code := state.failErrCode
						if code == "" {
							code = queryCanceled
						}
						pgErr = &pgproto3.ErrorResponse{
							Severity: "ERROR",
							Code:     code,
							Message:  "canceling statement due to statement timeout",
						}
						txStatus = 'E'
					case state.routeChangeAtSlice > 0 && callIdx == state.routeChangeAtSlice:
						rows = [][][]byte{{[]byte("f"), []byte("0"), []byte("-1"), nil, []byte("0")}}
					default:
						rows = [][][]byte{
							{[]byte("t"), []byte("0"), []byte("-1"), nil, []byte("0")},
							{[]byte("t"), []byte("1"), []byte("0"), []byte(`"en"`), []byte("1")},
						}
					}
					tag = fmt.Sprintf("SELECT %d", len(rows))
				}
				state.mu.Unlock()

				if pgErr != nil {
					b.Send(pgErr)
					continue
				}
				for _, row := range rows {
					encoded := make([][]byte, len(row))
					for i, cell := range row {
						var fmtCode int16
						if len(boundResultFormats) == 1 {
							fmtCode = boundResultFormats[0]
						} else if i < len(boundResultFormats) {
							fmtCode = boundResultFormats[i]
						}
						encoded[i] = encodeCell(cols[i].DataTypeOID, cell, fmtCode)
					}
					b.Send(&pgproto3.DataRow{Values: encoded})
				}
				b.Send(&pgproto3.CommandComplete{CommandTag: []byte(tag)})
			case *pgproto3.Close:
				b.Send(&pgproto3.CloseComplete{})
			case *pgproto3.Sync:
				b.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
				if err = b.Flush(); err != nil {
					return
				}
			}
		}
	}

	cfg, err := pgxpool.ParseConfig("postgres://user@127.0.0.1:5432/test?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 4
	cfg.ShouldPing = func(context.Context, pgxpool.ShouldPingParams) bool { return false }
	cfg.ConnConfig.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		go serveConn(server)
		return client, nil
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// Owns refreshFacetSnapshot wire-level lifecycle contracts that require
// deterministic mid-flight fault injection: single-shot vs short-lived sliced
// transaction boundaries, mid-refresh route abort, lease-loss abort without
// clobbering, and exponential failure backoff escalation + reset.
func TestFacetSnapshotSlicedWireLifecycleFencingAndBackoff(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	fields := []content.FacetField{
		{Field: "metadata.language", Type: "string"},
		{Field: "metadata.published_at", Type: "datetime"},
	}

	t.Run("small_uses_single_shot_and_large_uses_short_lived_slices", func(t *testing.T) {
		smallState := &slicedWireMockState{estimatedRecords: 80_000}
		smallStore := RecordStore{Pool: newSlicedWireMockPool(t, smallState)}
		if err := smallStore.refreshFacetSnapshot(ctx, "org-p", "cid-small", "gen-1", fields); err != nil {
			t.Fatalf("small refresh: %v", err)
		}
		if smallState.snapshotCallCount != 1 || smallState.publishedCount != 1 {
			t.Fatalf("small refresh calls=%d published=%d, want 1/1", smallState.snapshotCallCount, smallState.publishedCount)
		}
		if len(smallState.beginQueries) != 1 || !strings.Contains(smallState.beginQueries[0], "statement_timeout='120000'") {
			t.Fatalf("small refresh begin = %v, want single 120000ms tx", smallState.beginQueries)
		}
		if strings.Contains(smallState.sliceSQLs[0], "slice_totals") {
			t.Fatal("small corpus unexpectedly used sliced SQL")
		}

		largeState := &slicedWireMockState{estimatedRecords: 500_000}
		largeStore := RecordStore{Pool: newSlicedWireMockPool(t, largeState)}
		if err := largeStore.refreshFacetSnapshot(ctx, "org-p", "cid-large", "gen-1", fields); err != nil {
			t.Fatalf("large refresh: %v", err)
		}
		if largeState.snapshotCallCount != 4 || largeState.publishedCount != 1 {
			t.Fatalf("large refresh calls=%d published=%d, want 4/1", largeState.snapshotCallCount, largeState.publishedCount)
		}
		if len(largeState.beginQueries) != 4 || largeState.rollbackCount != 4 {
			t.Fatalf("large refresh tx lifecycle begins=%d rollbacks=%d, want 4 short-lived txs", len(largeState.beginQueries), largeState.rollbackCount)
		}
		for i, bq := range largeState.beginQueries {
			if !strings.Contains(bq, "ISOLATION LEVEL READ COMMITTED READ ONLY") || !strings.Contains(bq, "statement_timeout='30000'") {
				t.Fatalf("slice %d begin = %q, want READ COMMITTED READ ONLY with 30000ms timeout", i, bq)
			}
			if !strings.Contains(largeState.sliceSQLs[i], "slice_totals") {
				t.Fatalf("slice %d SQL missing slice_totals", i)
			}
		}
	})

	t.Run("route_change_mid_refresh_aborts_cleanly", func(t *testing.T) {
		state := &slicedWireMockState{
			estimatedRecords:   500_000,
			routeChangeAtSlice: 2, // slice 1 succeeds, slice 2 detects route switch
		}
		store := RecordStore{Pool: newSlicedWireMockPool(t, state)}
		if err := store.refreshFacetSnapshot(ctx, "org-r", "cid-route", "gen-1", fields); err != nil {
			t.Fatalf("route-changed refresh returned error %v, want nil clean abort", err)
		}
		if state.snapshotCallCount != 2 {
			t.Fatalf("executed %d slices after route change on slice 2, want immediate stop at 2", state.snapshotCallCount)
		}
		if state.publishedCount != 0 {
			t.Fatalf("published %d snapshots after route change, want 0", state.publishedCount)
		}
		if state.clearedLeaseCount != 1 {
			t.Fatalf("cleared lease %d times, want 1", state.clearedLeaseCount)
		}
		if len(state.backoffSeconds) != 0 {
			t.Fatalf("route change recorded failure backoff %v, want none", state.backoffSeconds)
		}
	})

	t.Run("exponential_failure_backoff_and_reset", func(t *testing.T) {
		state := &slicedWireMockState{
			estimatedRecords: 500_000,
			failSliceAt:      1,
			failErrCode:      queryCanceled,
		}
		store := RecordStore{Pool: newSlicedWireMockPool(t, state)}

		for attempt := 1; attempt <= 6; attempt++ {
			state.mu.Lock()
			state.snapshotCallCount = 0
			state.mu.Unlock()
			err := store.refreshFacetSnapshot(ctx, "org-b", "cid-backoff", "gen-1", fields)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != queryCanceled {
				t.Fatalf("attempt %d: err = %v, want SQLSTATE 57014", attempt, err)
			}
		}
		wantSeq := []float64{30, 60, 120, 300, 900, 900}
		if !reflect.DeepEqual(state.backoffSeconds, wantSeq) {
			t.Fatalf("consecutive backoff seconds = %v, want %v", state.backoffSeconds, wantSeq)
		}

		// Peer replica recovery (taken_at populated/advanced) resets backoff to 30s.
		peerTaken := time.Now().UTC()
		state.mu.Lock()
		state.storedTakenAt = &peerTaken
		state.snapshotCallCount = 0
		state.backoffSeconds = nil
		state.mu.Unlock()
		if err := store.refreshFacetSnapshot(ctx, "org-b", "cid-backoff", "gen-1", fields); err == nil {
			t.Fatal("post-peer-recovery failure: got nil error, want 57014")
		}
		if !reflect.DeepEqual(state.backoffSeconds, []float64{30}) {
			t.Fatalf("post-peer-recovery backoff = %v, want [30]", state.backoffSeconds)
		}

		// Generation change also resets backoff to 30s, then escalates to 60s.
		state.mu.Lock()
		state.snapshotCallCount = 0
		state.backoffSeconds = nil
		state.mu.Unlock()
		for range 2 {
			state.mu.Lock()
			state.snapshotCallCount = 0
			state.mu.Unlock()
			if err := store.refreshFacetSnapshot(ctx, "org-b", "cid-backoff", "gen-2", fields); err == nil {
				t.Fatal("gen-2 failure: got nil error, want 57014")
			}
		}
		if !reflect.DeepEqual(state.backoffSeconds, []float64{30, 60}) {
			t.Fatalf("gen-2 escalated backoff = %v, want [30 60]", state.backoffSeconds)
		}

		// Successful refresh resets backoff so a later failure starts back at 30s.
		state.mu.Lock()
		state.failSliceAt = 0
		state.snapshotCallCount = 0
		state.mu.Unlock()
		if err := store.refreshFacetSnapshot(ctx, "org-b", "cid-backoff", "gen-2", fields); err != nil {
			t.Fatalf("recovery refresh: %v", err)
		}
		if state.publishedCount != 1 {
			t.Fatalf("recovery published = %d, want 1", state.publishedCount)
		}
		state.mu.Lock()
		state.failSliceAt = 1
		state.snapshotCallCount = 0
		state.backoffSeconds = nil
		state.mu.Unlock()
		if err := store.refreshFacetSnapshot(ctx, "org-b", "cid-backoff", "gen-2", fields); err == nil {
			t.Fatal("post-recovery failure: got nil error, want 57014")
		}
		if !reflect.DeepEqual(state.backoffSeconds, []float64{30}) {
			t.Fatalf("post-recovery backoff = %v, want [30]", state.backoffSeconds)
		}
	})

	t.Run("lease_lost_on_renewal_aborts_without_clobbering", func(t *testing.T) {
		state := &slicedWireMockState{
			estimatedRecords: 500_000,
			leaseLostOnRenew: true, // leaseDuration=0 triggers immediate renewal inside refreshFacetSnapshot
		}
		store := RecordStore{Pool: newSlicedWireMockPool(t, state)}
		err := store.refreshFacetSnapshot(ctx, "org-l", "cid-lost", "gen-1", fields)
		if !errors.Is(err, errSnapshotLeaseLost) {
			t.Fatalf("refreshFacetSnapshot err = %v, want errSnapshotLeaseLost", err)
		}
		if state.renewCallCount != 1 {
			t.Fatalf("renewCallCount = %d, want 1", state.renewCallCount)
		}
		if state.snapshotCallCount != 0 || state.publishedCount != 0 || state.clearedLeaseCount != 0 || len(state.backoffSeconds) != 0 {
			t.Fatalf("lease-lost side effects = (slices=%d, pub=%d, clear=%d, backoff=%v), want all zero",
				state.snapshotCallCount, state.publishedCount, state.clearedLeaseCount, state.backoffSeconds)
		}
	})
}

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
// mid-refresh route changes, and exponential failure backoff.
func TestFacetSnapshotSlicedPostgresParityAndBackoff(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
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

	// Build single-shot reference directly on the exact same corpus.
	q := content.FacetQuery{
		Records: content.RecordQuery{
			CorpusIDs:    []string{cid},
			FilterRoutes: []content.CatalogFilterRoute{{CorpusID: cid, GenerationID: gen}},
		},
		Fields: fields,
	}
	var wantSnap facetSnapshot
	if err := (RecordStore{Pool: pool}).bounded(ctx, facetSnapshotDeadline, facetSnapshotDeadline, facetSnapshotWorkMem, pgx.ReadCommitted, func(tx pgx.Tx) error {
		var err error
		wantSnap, err = (RecordStore{Pool: pool}).buildFacetSnapshot(ctx, tx, org, q)
		return err
	}); err != nil {
		t.Fatalf("single-shot buildFacetSnapshot: %v", err)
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

	tracer := &facetSQLTracer{}
	cfg := pool.Config().Copy()
	cfg.ConnConfig.Tracer = tracer
	tracedPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer tracedPool.Close()

	store := RecordStore{Pool: tracedPool}
	if err := store.refreshFacetSnapshot(ctx, org, cid, gen, fields); err != nil {
		t.Fatalf("sliced refreshFacetSnapshot: %v", err)
	}
	if n := tracer.count(`records.id COLLATE "C"`); n != 4 {
		t.Fatalf("sliced refresh executed %d sliced statements, want 4", n)
	}
	var gotSnap facetSnapshot
	if err := pool.QueryRow(ctx, `SELECT data FROM facet_snapshots WHERE organization=$1 AND corpus_id=$2`, org, cid).Scan(&gotSnap); err != nil {
		t.Fatalf("load stored snapshot: %v", err)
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

	// Route change aborts sliced refresh cleanly without overwriting the stored snapshot.
	exec(`INSERT INTO corpus_projection_routes(organization,corpus_id,generation_id) VALUES($1,$2,$3)`, org, cid, nextGen)
	exec(`UPDATE facet_snapshots SET taken_at=taken_at-interval '1 hour',refreshing_until=NULL WHERE organization=$1 AND corpus_id=$2`, org, cid)
	tracer.reset()
	if err := store.refreshFacetSnapshot(ctx, org, cid, gen, fields); err != nil {
		t.Fatalf("stale-route sliced refresh: %v", err)
	}
	if n := tracer.count(`records.id COLLATE "C"`); n != 1 {
		t.Fatalf("stale-route sliced refresh executed %d slices, want stop on slice 1", n)
	}
	var leaseCleared bool
	if err := pool.QueryRow(ctx, `SELECT refreshing_until IS NULL FROM facet_snapshots WHERE organization=$1 AND corpus_id=$2`, org, cid).Scan(&leaseCleared); err != nil || !leaseCleared {
		t.Fatalf("stale-route lease cleared = %t (%v), want true", leaseCleared, err)
	}

	// Exponential failure backoff on real PostgreSQL: consecutive failures
	// escalate refreshing_until (30s -> 1m), and a successful refresh resets it
	// back to 30s on a subsequent failure.
	const badCID = "corpus-backoff"
	exec(`INSERT INTO corpora(organization,id,request_key,canonical_request,name,retrieval)
 VALUES($1,$2,$2,'\x'::bytea,$2,'{}'::jsonb)`, org, badCID)
	exec(`INSERT INTO records(organization,id,corpus_id,namespace,record_key,current_version_id,current_accepted_at)
 VALUES($1,'bad-1',$2,'pub','bad-1','v_bad','2026-10-01T00:00:00Z')`, org, badCID)
	exec(`INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,source_position,provenance,text_blob_id,manifest_blob_id,baseline_ready,quarantined)
 VALUES($1,'v_bad','bad-1','text','v_bad',1,'','{}'::jsonb,'b1','b1',true,false)`, org)
	exec(`INSERT INTO projection_metadata(organization,version_id,generation_id,data)
 VALUES($1,'v_bad',$2,'{"metadata.published_at":"not-a-date"}'::jsonb)`, org, gen)
	// Leave the row unindexed so the count reads projection_metadata.data and hits 22007.
	exec(`UPDATE projection_metadata SET filter_indexed=false,compact_indexed=false
 WHERE organization=$1 AND version_id='v_bad'`, org)

	badFields := []content.FacetField{{Field: "metadata.published_at", Type: "datetime"}}
	leaseDelaySec := func() float64 {
		t.Helper()
		var sec float64
		if err := pool.QueryRow(ctx, `SELECT EXTRACT(EPOCH FROM (refreshing_until - now())) FROM facet_snapshots WHERE organization=$1 AND corpus_id=$2`, org, badCID).Scan(&sec); err != nil {
			t.Fatalf("read refreshing_until: %v", err)
		}
		return sec
	}

	if err := store.refreshFacetSnapshot(ctx, org, badCID, gen, badFields); err == nil {
		t.Fatal("first malformed refresh: got nil, want error")
	}
	firstDelay := leaseDelaySec()
	if firstDelay <= 10 || firstDelay > 45 {
		t.Fatalf("first failure backoff = %.1fs, want ~30s", firstDelay)
	}

	// Expire lease in SQL (zero wall-clock sleep) and fail a second time.
	exec(`UPDATE facet_snapshots SET refreshing_until=now()-interval '1 second' WHERE organization=$1 AND corpus_id=$2`, org, badCID)
	if err := store.refreshFacetSnapshot(ctx, org, badCID, gen, badFields); err == nil {
		t.Fatal("second malformed refresh: got nil, want error")
	}
	secondDelay := leaseDelaySec()
	if secondDelay <= 45 || secondDelay > 75 {
		t.Fatalf("second failure backoff = %.1fs, want ~60s (> first %.1fs)", secondDelay, firstDelay)
	}

	// Fix the record, succeed, then break again -> backoff resets to ~30s.
	exec(`UPDATE projection_metadata SET data='{"metadata.published_at":"2026-10-01T00:00:00Z"}'::jsonb WHERE organization=$1 AND version_id='v_bad'`, org)
	exec(`UPDATE facet_snapshots SET refreshing_until=now()-interval '1 second' WHERE organization=$1 AND corpus_id=$2`, org, badCID)
	if err := store.refreshFacetSnapshot(ctx, org, badCID, gen, badFields); err != nil {
		t.Fatalf("recovery refresh: %v", err)
	}
	exec(`UPDATE projection_metadata SET data='{"metadata.published_at":"still-bad"}'::jsonb WHERE organization=$1 AND version_id='v_bad'`, org)
	exec(`UPDATE projection_metadata SET filter_indexed=false,compact_indexed=false WHERE organization=$1 AND version_id='v_bad'`, org)
	exec(`UPDATE facet_snapshots SET taken_at=taken_at-interval '1 hour' WHERE organization=$1 AND corpus_id=$2`, org, badCID)
	if err := store.refreshFacetSnapshot(ctx, org, badCID, gen, badFields); err == nil {
		t.Fatal("post-recovery failure: got nil, want error")
	}
	resetDelay := leaseDelaySec()
	if resetDelay <= 10 || resetDelay > 45 {
		t.Fatalf("post-recovery backoff = %.1fs, want reset to ~30s", resetDelay)
	}
}
