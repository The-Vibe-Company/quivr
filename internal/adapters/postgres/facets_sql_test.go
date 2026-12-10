package postgres

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

var sqlPlaceholderPattern = regexp.MustCompile(`\$([0-9]+)`)

func assertAllPlaceholdersBound(t *testing.T, label, sql string, args []any) {
	t.Helper()
	seen := map[int]bool{}
	for _, m := range sqlPlaceholderPattern.FindAllStringSubmatch(sql, -1) {
		n, err := strconv.Atoi(m[1])
		if err != nil {
			t.Fatalf("%s: invalid placeholder %q: %v", label, m[0], err)
		}
		if n < 1 || n > len(args) {
			t.Fatalf("%s: placeholder $%d out of range [1..%d] in SQL: %s", label, n, len(args), sql)
		}
		seen[n] = true
	}
	for i := 1; i <= len(args); i++ {
		if !seen[i] {
			t.Fatalf("%s: bound argument $%d (%#v) is unused in SQL (len(args)=%d): %s", label, i, args[i-1], len(args), sql)
		}
	}
}

// Owns placeholder parity between SQL text and bound arguments for both facet
// SQL builders, catching orphaned parameters (SQLSTATE 42P18) without a database.
func TestFacetSQLPlaceholderBindings(t *testing.T) {
	t.Parallel()
	after := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	before := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	singleFieldTypes := []content.FacetField{
		{Field: "metadata.language", Type: "string", Limit: 20},
		{Field: "metadata.subjects", Type: "string_array", Limit: 20},
		{Field: "rating", Type: "number", Limit: 10},
		{Field: "flag", Type: "boolean", Limit: 10},
		{Field: "metadata.published_at", Type: "datetime", Interval: "day", Limit: 30},
		{Field: "metadata.published_at", Type: "datetime", Interval: "month", Limit: 12},
		{Field: "metadata.published_at", Type: "datetime", Interval: "year", Limit: 5},
	}
	anyOfFilters := []corpus.TypedFilter{
		{MetadataFilter: corpus.MetadataFilter{Field: "metadata.language", AnyOf: []any{"en", "fr"}}, Type: "string"},
		{MetadataFilter: corpus.MetadataFilter{Field: "metadata.subjects", AnyOf: []any{"sea"}}, Type: "string_array"},
	}
	allFilters := append(append([]corpus.TypedFilter(nil), anyOfFilters...),
		corpus.TypedFilter{MetadataFilter: corpus.MetadataFilter{Field: "metadata.published_at", Gte: "2026-01-01T00:00:00Z", Lte: "2026-12-31T23:59:59.999Z"}, Type: "datetime"},
	)

	contexts := []struct {
		name string
		ctx  context.Context
	}{
		{"unrestricted", context.Background()},
		{"delegated", visibility.WithPrincipals(context.Background(), []string{"user:alice"})},
	}

	makeQuery := func(fields []content.FacetField, multiCorpus bool, filters []corpus.TypedFilter, withExtras bool) content.FacetQuery {
		q := content.FacetQuery{
			Records: content.RecordQuery{
				CorpusIDs:    []string{"corpus_a"},
				FilterRoutes: []content.CatalogFilterRoute{{CorpusID: "corpus_a", GenerationID: "gen_a", Filters: filters}},
			},
			Fields: fields,
		}
		if multiCorpus {
			q.Records.CorpusIDs = []string{"corpus_a", "corpus_b"}
			q.Records.FilterRoutes = append(q.Records.FilterRoutes, content.CatalogFilterRoute{CorpusID: "corpus_b", GenerationID: "gen_b", Filters: filters})
		}
		if withExtras {
			q.SourceNamespaces = []string{"src_a", "src_b"}
			q.Records.AcceptedAfter = &after
			q.Records.AcceptedBefore = &before
		}
		return q
	}

	for _, c := range contexts {
		for _, below := range []string{"", "record_0800"} {
			for _, multiCorpus := range []bool{false, true} {
				for _, withExtras := range []bool{false, true} {
					for _, f := range singleFieldTypes {
						q := makeQuery([]content.FacetField{f}, multiCorpus, allFilters, withExtras)
						label := fmt.Sprintf("pm/single/%s/%s/below=%t/multi=%t/extras=%t", f.Type, c.name, below != "", multiCorpus, withExtras)
						sql, args := facetRowsSQL(c.ctx, "org_a", q, below)
						assertAllPlaceholdersBound(t, label, sql, args)

						if f.Type == "string" || f.Type == "string_array" || f.Type == "datetime" {
							for _, filters := range [][]corpus.TypedFilter{nil, anyOfFilters} {
								fvq := makeQuery([]content.FacetField{f}, multiCorpus, filters, withExtras)
								if !canUseFilterValuesFacets(fvq) {
									t.Fatalf("expected canUseFilterValuesFacets=true for %s", label)
								}
								fvLabel := fmt.Sprintf("fv/single/%s/%s/filters=%d/below=%t/multi=%t/extras=%t", f.Type, c.name, len(filters), below != "", multiCorpus, withExtras)
								fvSQL, fvArgs := filterValuesFacetRowsSQL(c.ctx, "org_a", fvq, below)
								assertAllPlaceholdersBound(t, fvLabel, fvSQL, fvArgs)
							}
						}
					}
					// Several fields share one filter-values statement: values only,
					// dates only, both, and a field counted twice.
					for _, fields := range [][]content.FacetField{
						{singleFieldTypes[0], singleFieldTypes[1]},
						{singleFieldTypes[4], singleFieldTypes[6]},
						{singleFieldTypes[0], singleFieldTypes[1], singleFieldTypes[4], singleFieldTypes[5], singleFieldTypes[1]},
					} {
						for _, filters := range [][]corpus.TypedFilter{nil, anyOfFilters} {
							fvq := makeQuery(fields, multiCorpus, filters, withExtras)
							fvLabel := fmt.Sprintf("fv/multi=%d/%s/filters=%d/below=%t/multi=%t/extras=%t", len(fields), c.name, len(filters), below != "", multiCorpus, withExtras)
							fvSQL, fvArgs := filterValuesFacetRowsSQL(c.ctx, "org_a", fvq, below)
							assertAllPlaceholdersBound(t, fvLabel, fvSQL, fvArgs)
						}
					}
					multi := makeQuery(singleFieldTypes[:5], multiCorpus, allFilters, withExtras)
					label := fmt.Sprintf("pm/multi/%s/below=%t/multi=%t/extras=%t", c.name, below != "", multiCorpus, withExtras)
					sql, args := facetRowsSQL(c.ctx, "org_a", multi, below)
					assertAllPlaceholdersBound(t, label, sql, args)
				}
			}
		}
	}
	assertAllPlaceholdersBound(t, "facetSnapshotReadSQL", facetSnapshotReadSQL, []any{
		"org_a",
		[]string{"corpus_a", "corpus_b"},
		facetSnapshotMinAge.Seconds(),
		float64(facetSnapshotCost),
		"",
		[]string{"metadata.language", "metadata.subjects"},
	})
}

// Owns request-path orchestration of CountFacetsFast across field-scoped JSONB
// snapshot reads, multi-corpus Fagin/threshold merging, per-field fallback
// without discarding resolved fields, and non-spurious refresh when a requested
// field is absent from an existing snapshot.
func TestCountFacetsFastSnapshotPerFieldAndFieldScopedRead(t *testing.T) {
	t.Parallel()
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
	type snapRow struct {
		corpusID   string
		archived   bool
		generation string
		data       []byte // nil represents SQL NULL
		takenAt    time.Time
		old        bool
		durationMS int64
	}
	type tracedQuery struct {
		sql  string
		args []any
	}
	type wireState struct {
		mu           sync.Mutex
		snapRows     []snapRow
		fallbackRows [][][]byte
		queries      []tracedQuery
		refreshCalls int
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
	newPool := func(st *wireState) *pgxpool.Pool {
		t.Helper()
		paramOIDsFor := func(sql string) []uint32 {
			switch {
			case strings.Contains(sql, "CROSS JOIN LATERAL"):
				return []uint32{oidText, oidTextArray, oidFloat8, oidFloat8, oidText, oidTextArray}
			case strings.Contains(sql, "INSERT INTO facet_snapshots"):
				return []uint32{oidText, oidText, oidText, oidFloat8, oidFloat8, oidFloat8}
			case strings.Contains(sql, "facet_legacy_retirement"):
				return []uint32{oidText, oidTextArray, oidTextArray}
			case strings.Contains(sql, "FROM pg_index"):
				return nil
			case strings.Contains(sql, "NOT filter_indexed"):
				return []uint32{oidText, oidTextArray, oidTextArray}
			default:
				maxIdx := 0
				for _, m := range sqlPlaceholderPattern.FindAllStringSubmatch(sql, -1) {
					if idx, err := strconv.Atoi(m[1]); err == nil && idx > maxIdx {
						maxIdx = idx
					}
				}
				oids := make([]uint32, maxIdx)
				for i := range oids {
					oids[i] = oidText
				}
				for i := 1; i <= maxIdx; i++ {
					p := "$" + strconv.Itoa(i)
					switch {
					case strings.Contains(sql, p+"::text[]"):
						oids[i-1] = oidTextArray
					case strings.Contains(sql, p+"::bool[]"):
						oids[i-1] = oidBoolArray
					case strings.Contains(sql, p+"::int[]") || strings.Contains(sql, p+"::int4[]"):
						oids[i-1] = oidInt4Array
					case strings.Contains(sql, "LIMIT "+p) || strings.Contains(sql, p+"::int"):
						oids[i-1] = oidInt4
					case strings.Contains(sql, p+"::float8"):
						oids[i-1] = oidFloat8
					}
				}
				return oids
			}
		}
		fieldsFor := func(sql string) []pgproto3.FieldDescription {
			col := func(name string, oid uint32) pgproto3.FieldDescription {
				return pgproto3.FieldDescription{Name: []byte(name), DataTypeOID: oid}
			}
			switch {
			case strings.Contains(sql, "CROSS JOIN LATERAL"):
				return []pgproto3.FieldDescription{
					col("id", oidText),
					col("archived", oidBool),
					col("generation_id", oidText),
					col("fields", oidJSONB),
					col("taken_at", oidTimestamptz),
					col("old", oidBool),
					col("duration_ms", oidInt8),
				}
			case strings.Contains(sql, "facet_legacy_retirement"):
				return []pgproto3.FieldDescription{col("ready", oidBool), col("retired", oidBool)}
			case strings.Contains(sql, "FROM pg_index"):
				return []pgproto3.FieldDescription{col("idx1", oidBool), col("idx2", oidBool)}
			case strings.Contains(sql, "NOT filter_indexed"):
				return []pgproto3.FieldDescription{col("ok", oidBool)}
			default:
				return []pgproto3.FieldDescription{col("idx", oidInt4), col("value", oidJSONB), col("count", oidInt8)}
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
			var boundResultFormats []int16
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
							b.Send(&pgproto3.CommandComplete{CommandTag: []byte("BEGIN")})
						case strings.HasPrefix(upper, "ROLLBACK"):
							txStatus = 'I'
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
					boundResultFormats = append([]int16(nil), m.ResultFormatCodes...)
					b.Send(&pgproto3.BindComplete{})
				case *pgproto3.Execute:
					cols := fieldsFor(boundSQL)
					var rows [][][]byte
					switch {
					case strings.Contains(boundSQL, "CROSS JOIN LATERAL"):
						st.mu.Lock()
						for _, r := range st.snapRows {
							arch := []byte("f")
							if r.archived {
								arch = []byte("t")
							}
							old := []byte("f")
							if r.old {
								old = []byte("t")
							}
							rows = append(rows, [][]byte{
								[]byte(r.corpusID),
								arch,
								[]byte(r.generation),
								r.data,
								[]byte(r.takenAt.UTC().Format(time.RFC3339Nano)),
								old,
								[]byte(strconv.FormatInt(r.durationMS, 10)),
							})
						}
						st.mu.Unlock()
					case strings.Contains(boundSQL, "INSERT INTO facet_snapshots"):
						st.mu.Lock()
						st.refreshCalls++
						st.mu.Unlock()
					case strings.Contains(boundSQL, "facet_legacy_retirement"):
						// compact ready=false, legacy retired=true -> projection_metadata fallback
						rows = [][][]byte{{[]byte("f"), []byte("t")}}
					case strings.Contains(boundSQL, "FROM pg_index"):
						rows = [][][]byte{{[]byte("f"), []byte("f")}}
					case strings.Contains(boundSQL, "NOT filter_indexed"):
						rows = [][][]byte{{[]byte("t")}}
					default:
						st.mu.Lock()
						rows = append(rows, st.fallbackRows...)
						st.mu.Unlock()
					}
					for _, row := range rows {
						encoded := make([][]byte, len(row))
						for i, cell := range row {
							fmtCode := int16(0)
							if len(boundResultFormats) == 1 {
								fmtCode = boundResultFormats[0]
							} else if i < len(boundResultFormats) {
								fmtCode = boundResultFormats[i]
							}
							encoded[i] = encodeCell(cols[i].DataTypeOID, cell, fmtCode)
						}
						b.Send(&pgproto3.DataRow{Values: encoded})
					}
					b.Send(&pgproto3.CommandComplete{CommandTag: []byte(fmt.Sprintf("SELECT %d", len(rows)))})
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
		cfg.MaxConns = 1
		cfg.ShouldPing = func(context.Context, pgxpool.ShouldPingParams) bool { return false }
		cfg.ConnConfig.Tracer = &queryArgsTracer{onQuery: func(sql string, args []any) {
			st.mu.Lock()
			st.queries = append(st.queries, tracedQuery{sql: sql, args: append([]any(nil), args...)})
			st.mu.Unlock()
		}}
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

	mustJSON := func(m map[string]snapshotField) []byte {
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	t1 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 6, 1, 10, 5, 0, 0, time.UTC)
	routes := []content.CatalogFilterRoute{
		{CorpusID: "ca", GenerationID: "g1"},
		{CorpusID: "cb", GenerationID: "g2"},
	}

	t.Run("field-scoped read and per-field fallback preserve snapshot fields and as_of", func(t *testing.T) {
		st := &wireState{
			snapRows: []snapRow{
				{
					corpusID:   "ca",
					generation: "g1",
					data: mustJSON(map[string]snapshotField{
						"metadata.language":     {Type: "string", Complete: true, Buckets: []rawBucket{mergeBucket("en", 40)}},
						"metadata.published_at": {Type: "datetime", Complete: false, Buckets: []rawBucket{mergeBucket("2026-01-01T00:00:00Z", 40)}},
						"metadata.country":      {Type: "string", Complete: true, Buckets: []rawBucket{mergeBucket("US", 30)}},
					}),
					takenAt:    t1,
					durationMS: 50,
				},
				{
					corpusID:   "cb",
					generation: "g2",
					data: mustJSON(map[string]snapshotField{
						"metadata.language":     {Type: "string", Complete: true, Buckets: []rawBucket{mergeBucket("en", 10), mergeBucket("fr", 5)}},
						"metadata.published_at": {Type: "datetime", Complete: true, Buckets: []rawBucket{mergeBucket("2026-01-01T00:00:00Z", 15)}},
						"metadata.country":      {Type: "string", Complete: true, Buckets: []rawBucket{mergeBucket("FR", 15)}},
					}),
					takenAt:    t2,
					durationMS: 30,
				},
			},
			// Fallback returns ONLY index 0 (metadata.published_at).
			fallbackRows: [][][]byte{
				{[]byte("0"), []byte(`"2026-01-01T00:00:00Z"`), []byte("55")},
			},
		}
		store := RecordStore{Pool: newPool(st)}
		q := content.FacetQuery{
			Records: content.RecordQuery{CorpusIDs: []string{"ca", "cb"}, FilterRoutes: routes},
			Fields: []content.FacetField{
				{Field: "metadata.language", Type: "string", Limit: 10},
				{Field: "metadata.published_at", Type: "datetime", Interval: "month", Limit: 10},
				{Field: "metadata.country", Type: "string", Limit: 10},
			},
		}
		got, err := store.CountFacetsFast(context.Background(), "org_a", q)
		if err != nil {
			t.Fatalf("CountFacetsFast: %v", err)
		}
		if got.AsOf == nil || !got.AsOf.Equal(t1) || got.Approximate || got.SampleFraction != 0 {
			t.Fatalf("markers = (asOf=%v approx=%t sample=%v), want asOf=%v exact", got.AsOf, got.Approximate, got.SampleFraction, t1)
		}
		want := []content.Facet{
			{Field: "metadata.language", Buckets: []content.FacetBucket{{Value: "en", Count: 50}, {Value: "fr", Count: 5}}},
			{Field: "metadata.published_at", Buckets: []content.FacetBucket{{Value: "2026-01-01T00:00:00Z", Count: 55}}},
			{Field: "metadata.country", Buckets: []content.FacetBucket{{Value: "US", Count: 30}, {Value: "FR", Count: 15}}},
		}
		if !reflect.DeepEqual(got.Items, want) {
			t.Fatalf("items = %#v, want %#v", got.Items, want)
		}
		// Verify $6 passed the requested fields to facetSnapshotReadSQL and the
		// fallback query only queried metadata.published_at (not language or country).
		st.mu.Lock()
		queries := append([]tracedQuery(nil), st.queries...)
		st.mu.Unlock()
		if len(queries) < 2 {
			t.Fatalf("expected snapshot + fallback queries, got %d", len(queries))
		}
		wantFieldArg := []string{"metadata.language", "metadata.published_at", "metadata.country"}
		if len(queries[0].args) != 6 || !reflect.DeepEqual(queries[0].args[5], wantFieldArg) {
			t.Fatalf("snapshot read $6 = %#v, want %#v", queries[0].args, wantFieldArg)
		}
		sawFallback := false
		for _, tq := range queries[1:] {
			if strings.Contains(tq.sql, "projection_metadata") {
				sawFallback = true
				for _, arg := range tq.args {
					if s, ok := arg.(string); ok && (s == "metadata.language" || s == "metadata.country") {
						t.Fatalf("fallback query re-scanned snapshot-resolved field %q: args=%#v", s, tq.args)
					}
				}
			}
		}
		if !sawFallback {
			t.Fatalf("expected projection_metadata fallback query for metadata.published_at")
		}
	})

	t.Run("multi-corpus incomplete Fagin merge answers in 1 RTT without fallback", func(t *testing.T) {
		full := topBuckets(facetSnapshotValues)
		st := &wireState{
			snapRows: []snapRow{
				{
					corpusID:   "ca",
					generation: "g1",
					data: mustJSON(map[string]snapshotField{
						"metadata.subjects": {Type: "string", Complete: false, Buckets: full},
					}),
					takenAt:    t1,
					durationMS: 5000,
				},
				{
					corpusID:   "cb",
					generation: "g2",
					data: mustJSON(map[string]snapshotField{
						"metadata.subjects": {Type: "string", Complete: true, Buckets: []rawBucket{mergeBucket("omitted", 5000)}},
					}),
					takenAt:    t2,
					durationMS: 100,
				},
			},
		}
		store := RecordStore{Pool: newPool(st)}
		q := content.FacetQuery{
			Records: content.RecordQuery{CorpusIDs: []string{"ca", "cb"}, FilterRoutes: routes},
			Fields:  []content.FacetField{{Field: "metadata.subjects", Type: "string", Limit: 5}},
		}
		got, err := store.CountFacetsFast(context.Background(), "org_a", q)
		if err != nil {
			t.Fatalf("CountFacetsFast: %v", err)
		}
		if got.AsOf == nil || !got.AsOf.Equal(t1) || !got.Approximate || got.SampleFraction != 0 {
			t.Fatalf("markers = (asOf=%v approx=%t sample=%v), want asOf=%v approx=true sample=0", got.AsOf, got.Approximate, got.SampleFraction, t1)
		}
		if len(got.Items) != 1 || len(got.Items[0].Buckets) != 5 || got.Items[0].Buckets[0] != (content.FacetBucket{Value: "omitted", Count: 5000}) {
			t.Fatalf("items = %#v", got.Items)
		}
		st.mu.Lock()
		nQueries := len(st.queries)
		st.mu.Unlock()
		if nQueries != 1 {
			t.Fatalf("expected 1 SQL query (zero fallback), ran %d", nQueries)
		}
	})

	t.Run("absent requested field returns empty object and triggers no refresh", func(t *testing.T) {
		st := &wireState{
			snapRows: []snapRow{
				{
					corpusID:   "ca",
					generation: "g1",
					data:       []byte(`{}`),
					takenAt:    t1,
					durationMS: 10,
				},
				{
					corpusID:   "cb",
					generation: "g2",
					data:       []byte(`{}`),
					takenAt:    t2,
					durationMS: 10,
				},
			},
			fallbackRows: [][][]byte{
				{[]byte("0"), []byte(`"custom_val"`), []byte("7")},
			},
		}
		store := RecordStore{Pool: newPool(st)}
		q := content.FacetQuery{
			Records: content.RecordQuery{CorpusIDs: []string{"ca", "cb"}, FilterRoutes: routes},
			Fields:  []content.FacetField{{Field: "custom_unstored", Type: "string", Limit: 10}},
			Declared: map[string][]content.FacetField{
				"ca": {{Field: "metadata.language", Type: "string"}},
				"cb": {{Field: "metadata.language", Type: "string"}},
			},
		}
		got, err := store.CountFacetsFast(context.Background(), "org_a", q)
		if err != nil {
			t.Fatalf("CountFacetsFast: %v", err)
		}
		if got.AsOf != nil || got.Approximate || len(got.Items) != 1 || !reflect.DeepEqual(got.Items[0].Buckets, []content.FacetBucket{{Value: "custom_val", Count: 7}}) {
			t.Fatalf("got = %#v, want live fallback without as_of", got)
		}
		st.mu.Lock()
		refreshes := st.refreshCalls
		st.mu.Unlock()
		if refreshes != 0 {
			t.Fatalf("spurious refresh triggered (%d calls) for absent field on existing snapshot", refreshes)
		}
	})
}

type queryArgsTracer struct {
	onQuery func(sql string, args []any)
}

func (t *queryArgsTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if t.onQuery != nil {
		t.onQuery(d.SQL, d.Args)
	}
	return ctx
}

func (*queryArgsTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

type facetSQLTracer struct {
	mu   sync.Mutex
	sqls []string
}

func (t *facetSQLTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	t.mu.Lock()
	t.sqls = append(t.sqls, d.SQL)
	t.mu.Unlock()
	return ctx
}

func (*facetSQLTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (t *facetSQLTracer) reset() {
	t.mu.Lock()
	t.sqls = nil
	t.mu.Unlock()
}

func (t *facetSQLTracer) saw(substr string) bool {
	return t.count(substr) > 0
}

func (t *facetSQLTracer) count(substr string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for _, s := range t.sqls {
		if strings.Contains(s, substr) {
			n++
		}
	}
	return n
}

// Owns bucket parity for compact and legacy postings against the canonical
// JSON projection on PostgreSQL 17,
// including tie-breaking, duplicate/empty/null arrays, eligibility fences, ACLs,
// metadata AnyOf filters, sampling (below), and fallback when filter_indexed=false.
func TestFacetPostingParity(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := indexedAdapterPool(t, ctx)

	const org = "fv-parity"
	const gen = "gen-parity"
	exec := func(t *testing.T, sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		id       string
		archived bool
	}{{"ca", false}, {"cb", false}, {"cc", true}, {"empty", false}} {
		exec(t, `INSERT INTO corpora(organization,id,request_key,canonical_request,name,retrieval,archived) VALUES($1,$2,$2,'\x'::bytea,$2,'{}'::jsonb,$3)`, org, c.id, c.archived)
	}
	exec(t, `INSERT INTO content_blobs(organization,blob_id,object_key,sha256,byte_length) VALUES($1,'b1','k1','s1',1)`, org)
	exec(t, `INSERT INTO visibility_grants(organization,corpus_id,source_namespace,visibility,allowed_principals) VALUES
		($1,'ca','pub','public','{}'),
		($1,'cb','pub','public','{}'),
		($1,'ca','priv','restricted',ARRAY['user:alice']),
		($1,'cb','priv','restricted',ARRAY['user:bob'])`, org)

	seedDoc := func(corpusID, recordID, ns, versionID string, acceptedAt string, acl []string, withdrawn, ready, quarantined, tombstoned bool, meta map[string]any) {
		t.Helper()
		exec(t, `INSERT INTO records(organization,id,corpus_id,namespace,record_key,current_version_id,current_accepted_at,withdrawn,record_acl)
			VALUES($1,$2,$3,$4,$2,$5,$6::timestamptz,$7,$8)`, org, recordID, corpusID, ns, versionID, acceptedAt, withdrawn, acl)
		exec(t, `INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,source_position,provenance,text_blob_id,manifest_blob_id,baseline_ready,quarantined)
			VALUES($1,$2,$3,'text',$2,1,'','{}'::jsonb,'b1','b1',$4,$5)`, org, versionID, recordID, ready, quarantined)
		if tombstoned {
			exec(t, `INSERT INTO tombstones(organization,record_id) VALUES($1,$2)`, org, recordID)
		}
		raw, err := json.Marshal(meta)
		if err != nil {
			t.Fatal(err)
		}
		exec(t, `INSERT INTO projection_metadata(organization,version_id,generation_id,data) VALUES($1,$2,$3,$4::jsonb)`, org, versionID, gen, string(raw))
	}

	// Eligible documents covering duplicate array members, ties in C byte order,
	// empty array, explicit null, missing field, and ACL overrides.
	seedDoc("ca", "record_10", "pub", "v1", "2026-10-01T00:00:00Z", nil, false, true, false, false, map[string]any{
		"metadata.language": "en",
		"metadata.subjects": []string{"sea", "sea", "wind", "alpha"},
		"metadata.rating":   4,
		// Milliseconds and the last instant of a UTC day.
		"metadata.published_at": "2026-10-01T23:59:59.999Z",
	})
	seedDoc("ca", "record_20", "priv", "v2", "2026-10-02T00:00:00Z", nil, false, true, false, false, map[string]any{
		"metadata.language": "fr",
		"metadata.subjects": []string{"wind", "beta"},
		// An offset that lands on the previous UTC day.
		"metadata.published_at": "2026-10-02T01:30:00.000+02:00",
	})
	seedDoc("cb", "record_30", "pub", "v3", "2026-10-03T00:00:00Z", nil, false, true, false, false, map[string]any{
		"metadata.language":     "en",
		"metadata.subjects":     []string{"sea", "beta"},
		"metadata.published_at": "2026-10-01T00:00:00.000Z",
	})
	// Record-level ACL override granting alice access on bob's restricted source.
	seedDoc("cb", "record_90", "priv", "v4", "2026-10-04T00:00:00Z", []string{"user:alice"}, false, true, false, false, map[string]any{
		"metadata.language": "fr",
		"metadata.subjects": []string{"alpha", "zeta"},
		// A year and a month boundary.
		"metadata.published_at": "2027-01-01T00:00:00.000Z",
	})
	// Empty array and null/missing values must not produce buckets.
	seedDoc("ca", "record_a0", "pub", "v5", "2026-10-05T00:00:00Z", nil, false, true, false, false, map[string]any{
		"metadata.language":     nil,
		"metadata.subjects":     []string{},
		"metadata.published_at": nil,
	})
	seedDoc("cb", "record_b0", "pub", "v6", "2026-10-06T00:00:00Z", nil, false, true, false, false, map[string]any{})
	// Archived corpus must be excluded.
	seedDoc("cc", "record_40", "pub", "v7", "2026-10-01T00:00:00Z", nil, false, true, false, false, map[string]any{
		"metadata.language":     "archived",
		"metadata.subjects":     []string{"archived"},
		"metadata.published_at": "2031-01-01T00:00:00.000Z",
	})
	// Ineligible documents: withdrawn, quarantined, unready, tombstoned.
	seedDoc("ca", "record_50", "pub", "v8", "2026-10-01T00:00:00Z", nil, true, true, false, false, map[string]any{"metadata.language": "hidden", "metadata.subjects": []string{"hidden"}, "metadata.published_at": "2020-01-01T00:00:00.000Z"})
	seedDoc("ca", "record_60", "pub", "v9", "2026-10-01T00:00:00Z", nil, false, true, true, false, map[string]any{"metadata.language": "hidden", "metadata.subjects": []string{"hidden"}, "metadata.published_at": "2020-01-01T00:00:00.000Z"})
	seedDoc("cb", "record_70", "pub", "v10", "2026-10-01T00:00:00Z", nil, false, false, false, false, map[string]any{"metadata.language": "hidden", "metadata.subjects": []string{"hidden"}, "metadata.published_at": "2020-01-01T00:00:00.000Z"})
	seedDoc("cb", "record_80", "pub", "v11", "2026-10-01T00:00:00Z", nil, false, true, false, true, map[string]any{"metadata.language": "hidden", "metadata.subjects": []string{"hidden"}, "metadata.published_at": "2020-01-01T00:00:00.000Z"})
	// Superseded non-current version must not be counted.
	exec(t, `INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,source_position,provenance,text_blob_id,manifest_blob_id,baseline_ready,quarantined)
		VALUES($1,'v1_old','record_10','old','v1_old',0,'','{}'::jsonb,'b1','b1',true,false)`, org)
	exec(t, `INSERT INTO projection_metadata(organization,version_id,generation_id,data) VALUES($1,'v1_old',$2,'{"metadata.language":"stale","metadata.subjects":["stale"],"metadata.published_at":"1999-01-01T00:00:00.000Z"}'::jsonb)`, org, gen)

	tracer := &facetSQLTracer{}
	cfg := pool.Config().Copy()
	cfg.ConnConfig.Tracer = tracer
	tracedPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer tracedPool.Close()

	// runSQL reads the buckets of a statement counting that many fields, with
	// hash joins only when it reads the filter values, as the store does.
	runSQL := func(t *testing.T, qCtx context.Context, fields int, sql string, args []any) [][]rawBucket {
		t.Helper()
		tx, err := tracedPool.BeginTx(qCtx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(context.WithoutCancel(qCtx))
		if strings.Contains(sql, "FROM projection_metadata_filter_values fv") {
			if err = hashJoinsOnly(qCtx, tx); err != nil {
				t.Fatal(err)
			}
		}
		out, err := scanFacetRows(qCtx, tx, fields, sql, args)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	routes := []content.CatalogFilterRoute{
		{CorpusID: "ca", GenerationID: gen},
		{CorpusID: "cb", GenerationID: gen},
		{CorpusID: "cc", GenerationID: gen},
	}
	after := time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC)
	before := time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC)
	filteredRoutes := []content.CatalogFilterRoute{
		{CorpusID: "ca", GenerationID: gen, Filters: []corpus.TypedFilter{{MetadataFilter: corpus.MetadataFilter{Field: "metadata.subjects", AnyOf: []any{"wind", "alpha"}}, Type: "string_array"}}},
		{CorpusID: "cb", GenerationID: gen, Filters: []corpus.TypedFilter{{MetadataFilter: corpus.MetadataFilter{Field: "metadata.subjects", AnyOf: []any{"wind", "alpha"}}, Type: "string_array"}}},
	}

	cases := []struct {
		name  string
		ctx   context.Context
		q     content.FacetQuery
		below string
	}{
		{
			name: "string_unfiltered",
			ctx:  ctx,
			q:    content.FacetQuery{Records: content.RecordQuery{CorpusIDs: []string{"ca", "cb", "cc"}, FilterRoutes: routes}, Fields: []content.FacetField{{Field: "metadata.language", Type: "string", Limit: 10}}},
		},
		{
			name: "string_array_unfiltered",
			ctx:  ctx,
			q:    content.FacetQuery{Records: content.RecordQuery{CorpusIDs: []string{"ca", "cb", "cc"}, FilterRoutes: routes}, Fields: []content.FacetField{{Field: "metadata.subjects", Type: "string_array", Limit: 10}}},
		},
		{
			name: "string_array_tie_limit",
			ctx:  ctx,
			q:    content.FacetQuery{Records: content.RecordQuery{CorpusIDs: []string{"ca", "cb"}, FilterRoutes: routes[:2]}, Fields: []content.FacetField{{Field: "metadata.subjects", Type: "string_array", Limit: 3}}},
		},
		{
			name: "string_array_acl_alice",
			ctx:  visibility.WithPrincipals(ctx, []string{"user:alice"}),
			q:    content.FacetQuery{Records: content.RecordQuery{CorpusIDs: []string{"ca", "cb"}, FilterRoutes: routes[:2]}, Fields: []content.FacetField{{Field: "metadata.subjects", Type: "string_array", Limit: 10}}},
		},
		{
			name: "string_array_anyof_filter",
			ctx:  ctx,
			q:    content.FacetQuery{Records: content.RecordQuery{CorpusIDs: []string{"ca", "cb"}, FilterRoutes: filteredRoutes}, Fields: []content.FacetField{{Field: "metadata.subjects", Type: "string_array", Limit: 10}}},
		},
		{
			name: "string_anyof_and_namespace_and_time",
			ctx:  ctx,
			q:    content.FacetQuery{Records: content.RecordQuery{CorpusIDs: []string{"ca", "cb"}, FilterRoutes: filteredRoutes, AcceptedAfter: &after, AcceptedBefore: &before}, SourceNamespaces: []string{"priv"}, Fields: []content.FacetField{{Field: "metadata.language", Type: "string", Limit: 10}}},
		},
		{
			name: "datetime_day",
			ctx:  ctx,
			q:    content.FacetQuery{Records: content.RecordQuery{CorpusIDs: []string{"ca", "cb", "cc"}, FilterRoutes: routes}, Fields: []content.FacetField{{Field: "metadata.published_at", Type: "datetime", Interval: "day", Limit: 10}}},
		},
		{
			name: "datetime_month",
			ctx:  ctx,
			q:    content.FacetQuery{Records: content.RecordQuery{CorpusIDs: []string{"ca", "cb", "cc"}, FilterRoutes: routes}, Fields: []content.FacetField{{Field: "metadata.published_at", Type: "datetime", Interval: "month", Limit: 10}}},
		},
		{
			name: "datetime_year_acl_alice",
			ctx:  visibility.WithPrincipals(ctx, []string{"user:alice"}),
			q:    content.FacetQuery{Records: content.RecordQuery{CorpusIDs: []string{"ca", "cb"}, FilterRoutes: routes[:2]}, Fields: []content.FacetField{{Field: "metadata.published_at", Type: "datetime", Interval: "year", Limit: 10}}},
		},
		{
			name: "datetime_day_limit_keeps_chronological_order",
			ctx:  ctx,
			q:    content.FacetQuery{Records: content.RecordQuery{CorpusIDs: []string{"ca", "cb"}, FilterRoutes: routes[:2]}, Fields: []content.FacetField{{Field: "metadata.published_at", Type: "datetime", Interval: "day", Limit: 2}}},
		},
		{
			name: "datetime_anyof_and_namespace",
			ctx:  ctx,
			q:    content.FacetQuery{Records: content.RecordQuery{CorpusIDs: []string{"ca", "cb"}, FilterRoutes: filteredRoutes}, SourceNamespaces: []string{"priv"}, Fields: []content.FacetField{{Field: "metadata.published_at", Type: "datetime", Interval: "month", Limit: 10}}},
		},
		{
			name: "mixed_fields_exact_anyof",
			ctx:  visibility.WithPrincipals(ctx, []string{"user:alice"}),
			q: content.FacetQuery{
				Records: content.RecordQuery{CorpusIDs: []string{"ca", "cb"}, FilterRoutes: filteredRoutes},
				Fields: []content.FacetField{
					{Field: "metadata.language", Type: "string", Limit: 2},
					{Field: "metadata.subjects", Type: "string_array", Limit: 3},
					{Field: "metadata.published_at", Type: "datetime", Interval: "day", Limit: 2},
				},
			},
		},
		{
			name:  "string_array_sampled_below",
			ctx:   ctx,
			q:     content.FacetQuery{Records: content.RecordQuery{CorpusIDs: []string{"ca", "cb"}, FilterRoutes: routes[:2]}, Fields: []content.FacetField{{Field: "metadata.subjects", Type: "string_array", Limit: 10}}},
			below: "record_80",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tracer.reset()
			got, err := facetRows(tc.ctx, tracedPool, org, tc.q, tc.below)
			if err != nil {
				t.Fatal(err)
			}
			if tc.below == "" {
				if !tracer.saw("JOIN facet_postings p") || tracer.saw("FROM projection_metadata_filter_values fv") {
					t.Fatal("ready scope did not count from compact postings")
				}
				if tracer.saw("JOIN projection_metadata pm") {
					t.Fatalf("unexpected join on projection_metadata when filter_indexed=true")
				}
			} else if tracer.saw("FROM projection_metadata_filter_values fv") || !tracer.saw("JOIN projection_metadata pm") {
				// A sample reads its few thousand Records' metadata rows; finding
				// them in the filter values costs an index probe per field each.
				t.Fatalf("expected a sample to read projection_metadata")
			}
			pmSQL, pmArgs := facetRowsSQL(tc.ctx, org, tc.q, tc.below)
			want := runSQL(t, tc.ctx, len(tc.q.Fields), pmSQL, pmArgs)
			if strings.HasPrefix(tc.name, "datetime") && len(want[0]) < 2 {
				t.Fatalf("pm buckets = %#v; a date case needs several buckets to compare", want)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("buckets = %#v, want exact pm parity %#v", got, want)
			}
			if tc.below != "" {
				return
			}
			// The public count reaches the same buckets, with hash joins only
			// for the transaction that reads the index.
			tracer.reset()
			facets, err := RecordStore{Pool: tracedPool}.CountFacets(tc.ctx, org, tc.q)
			if err != nil {
				t.Fatal(err)
			}
			wantFacets, err := decodeFacets(tc.q.Fields, want)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(facets, wantFacets) {
				t.Fatalf("CountFacets = %#v, want %#v", facets, wantFacets)
			}
			if tracer.saw("FROM pg_index") {
				t.Fatal("warm facet count checked pg_index")
			}
			if calls := tracer.count(""); calls > 4 {
				t.Fatalf("exact compact count used %d database calls, want at most 4", calls)
			}

		})
	}

	// Several fields count in one statement over the filter values, with each
	// field's buckets, ties, limits and date periods exactly those of the
	// projection_metadata statement that counts them all together.
	multiFields := []content.FacetField{
		{Field: "metadata.language", Type: "string", Limit: 10},
		{Field: "metadata.subjects", Type: "string_array", Limit: 3},
		{Field: "metadata.published_at", Type: "datetime", Interval: "month", Limit: 10},
		{Field: "metadata.published_at", Type: "datetime", Interval: "day", Limit: 2},
		{Field: "metadata.subjects", Type: "string_array", Limit: 10},
		// The same field counted as values and as dates keeps both sets.
		{Field: "metadata.published_at", Type: "string", Limit: 10},
	}
	multiCases := []struct {
		name string
		ctx  context.Context
		q    content.FacetQuery
	}{
		{"fields_unfiltered", ctx, content.FacetQuery{Records: content.RecordQuery{CorpusIDs: []string{"ca", "cb", "cc"}, FilterRoutes: routes}, Fields: multiFields}},
		{"fields_acl_alice", visibility.WithPrincipals(ctx, []string{"user:alice"}), content.FacetQuery{Records: content.RecordQuery{CorpusIDs: []string{"ca", "cb"}, FilterRoutes: routes[:2]}, Fields: multiFields}},
		{"fields_anyof_and_namespace_and_time", ctx, content.FacetQuery{Records: content.RecordQuery{CorpusIDs: []string{"ca", "cb"}, FilterRoutes: filteredRoutes, AcceptedAfter: &after}, SourceNamespaces: []string{"pub", "priv"}, Fields: multiFields}},
		{"dates_only", ctx, content.FacetQuery{Records: content.RecordQuery{CorpusIDs: []string{"ca", "cb"}, FilterRoutes: routes[:2]}, Fields: multiFields[2:4]}},
		{"values_only", ctx, content.FacetQuery{Records: content.RecordQuery{CorpusIDs: []string{"ca", "cb"}, FilterRoutes: routes[:2]}, Fields: multiFields[:2]}},
	}
	for _, tc := range multiCases {
		t.Run(tc.name, func(t *testing.T) {
			fvSQL, fvArgs := filterValuesFacetRowsSQL(tc.ctx, org, tc.q, "")
			got := runSQL(t, tc.ctx, len(tc.q.Fields), fvSQL, fvArgs)
			pmSQL, pmArgs := facetRowsSQL(tc.ctx, org, tc.q, "")
			want := runSQL(t, tc.ctx, len(tc.q.Fields), pmSQL, pmArgs)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("buckets = %#v, want exact pm parity %#v", got, want)
			}
		})
	}

	// Exercise the snapshot's own posting rollup, including the numeric
	// field and eligibility fences in this storage fixture.
	exec(t, `INSERT INTO projection_generations(id,collection,profile_version,active,metadata_projected)
 VALUES($1,'SnapshotFixture','fixture',true,true)`, gen)
	fields := []content.FacetField{
		{Field: "metadata.language", Type: "string", Limit: 10},
		{Field: "metadata.subjects", Type: "string_array", Limit: 10},
		{Field: "metadata.published_at", Type: "datetime", Interval: "day", Limit: 10},
		{Field: "metadata.rating", Type: "number", Limit: 10},
	}
	store := RecordStore{Pool: tracedPool}
	tracer.reset()
	if err := store.refreshFacetSnapshot(ctx, org, "ca", gen, fields); err != nil {
		t.Fatal(err)
	}
	if n := tracer.count("JOIN facet_postings p"); n != 1 {
		t.Fatalf("snapshot refresh used %d compact count statements, want one for all fields and modalities", n)
	}
	var snap facetSnapshot
	if err := pool.QueryRow(ctx, `SELECT data FROM facet_snapshots WHERE organization=$1 AND corpus_id='ca'`, org).Scan(&snap); err != nil {
		t.Fatal(err)
	}
	if buckets := snap.Fields["metadata.rating"].Buckets; len(buckets) != 1 || string(buckets[0].Value) != "4" || buckets[0].Count != 1 {
		t.Fatalf("snapshot numeric buckets = %v, want one eligible rating of 4", buckets)
	}
	snapshotQuery := content.FacetQuery{Records: content.RecordQuery{CorpusIDs: []string{"ca"}, FilterRoutes: routes[:1]}, Fields: fields}
	pmSQL, pmArgs := facetRowsSQL(ctx, org, snapshotQuery, "")
	wantBuckets := runSQL(t, ctx, len(fields), pmSQL, pmArgs)
	for i, field := range fields {
		got := snap.Fields[field.Field].Buckets
		if len(wantBuckets[i]) == 0 || !reflect.DeepEqual(got, wantBuckets[i]) {
			t.Fatalf("snapshot %s buckets = %#v, want nonempty JSON projection parity %#v", field.Field, got, wantBuckets[i])
		}
	}

	snapshotRecords := content.RecordQuery{CorpusIDs: []string{"ca", "cb", "cc"}, FilterRoutes: routes}
	// EXPLAIN shape: one scan of records and of record_versions for all the
	// fields, and fewer buffers than counting each field on its own.
	explainBuffers := func(q content.FacetQuery) (blocks int, scans map[string]int) {
		t.Helper()
		tx, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(context.WithoutCancel(ctx))
		if err = hashJoinsOnly(ctx, tx); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, customFacetPlansSQL); err != nil {
			t.Fatal(err)
		}
		sql, args := filterValuesFacetRowsSQL(ctx, org, q, "")
		var raw []byte
		if err = tx.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+sql, args...).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var plans []struct {
			Plan map[string]any `json:"Plan"`
		}
		if err = json.Unmarshal(raw, &plans); err != nil {
			t.Fatal(err)
		}
		scans = map[string]int{}
		var walk func(map[string]any)
		walk = func(node map[string]any) {
			if rel, ok := node["Relation Name"].(string); ok {
				scans[rel]++
			}
			children, _ := node["Plans"].([]any)
			for _, child := range children {
				walk(child.(map[string]any))
			}
		}
		walk(plans[0].Plan)
		hit, _ := plans[0].Plan["Shared Hit Blocks"].(float64)
		read, _ := plans[0].Plan["Shared Read Blocks"].(float64)
		return int(hit + read), scans
	}
	together, scans := explainBuffers(content.FacetQuery{Records: snapshotRecords, Fields: multiFields})
	if scans["records"] != 1 || scans["record_versions"] != 1 {
		t.Fatalf("multi-field plan scans = %v, want records and record_versions once each", scans)
	}
	apart := 0
	for _, f := range multiFields {
		blocks, _ := explainBuffers(content.FacetQuery{Records: snapshotRecords, Fields: []content.FacetField{f}})
		apart += blocks
	}
	if together >= apart {
		t.Fatalf("multi-field statement read %d buffers, want fewer than the %d of one statement per field", together, apart)
	}

	// A pending compact row keeps the whole generation on the legacy path.
	// If legacy is also pending, canonical JSON still yields identical counts.
	tc := cases[1]
	pmSQL, pmArgs = facetRowsSQL(tc.ctx, org, tc.q, "")
	want := runSQL(t, tc.ctx, len(tc.q.Fields), pmSQL, pmArgs)
	exec(t, `UPDATE projection_metadata SET compact_indexed=false WHERE organization=$1 AND version_id='v1'`, org)
	tracer.reset()
	got, err := facetRows(tc.ctx, tracedPool, org, tc.q, "")
	if err != nil || !reflect.DeepEqual(got, want) || !tracer.saw("FROM projection_metadata_filter_values fv") {
		t.Fatalf("legacy fallback = %#v, want %#v during compact backfill: %v", got, want, err)
	}
	exec(t, `UPDATE projection_metadata SET filter_indexed=false WHERE organization=$1 AND version_id='v1'`, org)
	tracer.reset()
	got, err = facetRows(tc.ctx, tracedPool, org, tc.q, "")
	if err != nil || !reflect.DeepEqual(got, want) || !tracer.saw("JOIN projection_metadata pm") {
		t.Fatalf("JSON fallback = %#v, want %#v during both backfills: %v", got, want, err)
	}
	tracer.reset()
	if _, err = (RecordStore{Pool: tracedPool}).CountFacets(tc.ctx, org, tc.q); err != nil {
		t.Fatal(err)
	}
	if tracer.saw("enable_nestloop") {
		t.Fatalf("a count that reads projection_metadata must keep the planner's join choice")
	}
	t.Run("resumable retirement while publishing", func(t *testing.T) {
		retire := func(corpus string) error {
			_, err := pool.Exec(ctx, `SELECT retire_legacy_facet_scope($1,$2,$3)`, org, corpus, gen)
			return err
		}
		if err := retire("ca"); err == nil {
			t.Fatal("retirement accepted a generation with pending rows")
		}
		if err := EnsureIndexes(ctx, pool); err != nil {
			t.Fatal(err)
		}
		exec(t, `DELETE FROM facet_postings p USING facet_scopes s, facet_versions fv WHERE
 (p.scope_id,p.version_int)=(fv.scope_id,fv.version_int) AND p.scope_id=s.scope_id
 AND s.organization=$1 AND fv.version_id='v1'`, org)
		if err := retire("ca"); err == nil {
			t.Fatal("retirement accepted a generation with missing postings")
		}
		exec(t, `UPDATE projection_metadata SET data=data WHERE organization=$1 AND version_id='v1'`, org)

		// An existing lock on a legacy row makes the first prune incomplete.
		// A new publication to the retired scope must still commit and count.
		lock, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Rollback(ctx)
		if _, err = lock.Exec(ctx, `SELECT FROM projection_metadata_filter_values
 WHERE organization=$1 AND corpus_id='ca' AND version_id='v1' FOR UPDATE`, org); err != nil {
			t.Fatal(err)
		}
		if err = retire("ca"); err != nil {
			t.Fatal(err)
		}
		if err = EnsureIndexes(ctx, pool); !errors.Is(err, ErrIndexBusy) {
			t.Fatalf("prune with locked rows: got %v, want resumable busy", err)
		}
		exec(t, `UPDATE projection_metadata SET data=jsonb_set(data,'{metadata.subjects}','["new","new"]')
 WHERE organization=$1 AND version_id='v1'`, org)
		var unique, shared bool
		if err = pool.QueryRow(ctx, `SELECT
 COALESCE(bool_or(d.value='"sea"'::jsonb),false), COALESCE(bool_or(d.value='"wind"'::jsonb),false)
 FROM facet_scopes s JOIN facet_fields f USING(scope_id) JOIN facet_values d USING(scope_id,field_id)
 WHERE (s.organization,s.corpus_id,s.generation_id,f.field)=($1,'ca',$2,'metadata.subjects')`, org, gen).Scan(&unique, &shared); err != nil || unique || !shared {
			t.Fatalf("replacing an array should remove its unused value and keep the shared one: unused=%t shared=%t err=%v", unique, shared, err)
		}
		if err = lock.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err = retire("cb"); err != nil {
			t.Fatal(err)
		}
		// An exhausted scope with live sources cannot retire. Once its old
		// Generation has been purged, the empty scope can finish retirement.
		exec(t, `INSERT INTO records(organization,id,corpus_id,namespace,record_key)
 VALUES ($1,'prepared','cc','pub','prepared')`, org)
		exec(t, `INSERT INTO accepted_revisions(organization,record_id,slot,digest,version_id,acceptance_order,source_position,command)
 VALUES ($1,'prepared','text','prepared','prepared-version',1,'','{}')`, org)
		exec(t, `INSERT INTO projection_metadata(organization,version_id,generation_id,data)
 VALUES ($1,'prepared-version',$2,'{"metadata.language":"en"}')`, org, gen)
		exec(t, `INSERT INTO facet_fields(scope_id,field_id,field) SELECT scope_id,2147483647,'last-field'
 FROM facet_scopes WHERE organization=$1 AND corpus_id='cc'`, org)
		exec(t, `UPDATE projection_metadata SET data=jsonb_set(data,'{metadata.extra}','"overflow"')
 WHERE organization=$1 AND version_id='v7'`, org)
		if err = retire("cc"); err == nil {
			t.Fatal("an exhausted scope retired before its source was purged")
		}
		exec(t, `INSERT INTO projection_purges(organization,kind,corpus_id,generation_id,version_id)
 VALUES ($1,'generation','cc',$2,'')`, org, gen)
		item := retrieval.PurgeItem{Kind: retrieval.PurgeGeneration, Organization: org, CorpusID: "cc", GenerationID: gen}
		if done, err := (PurgeStore{Pool: pool}).RecordPurge(ctx, item, 0, true, 100); err != nil || !done {
			t.Fatalf("purge abandoned generation: done=%t err=%v", done, err)
		}
		if err = retire("cc"); err != nil {
			t.Fatalf("empty scope blocked retirement after purge: %v", err)
		}
		if err = EnsureIndexes(ctx, pool); err != nil {
			t.Fatal(err)
		}
		exec(t, `SELECT finish_legacy_facet_retirement()`)
		if err = EnsureIndexes(ctx, pool); err != nil {
			t.Fatal(err)
		}
		exec(t, `UPDATE projection_metadata SET data=jsonb_set(data,'{metadata.subjects}','["new","new","later"]')
 WHERE organization=$1 AND version_id='v1'`, org)

		var legacyRows, legacyIndexes int
		if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM projection_metadata_filter_values),
 (SELECT count(*) FROM pg_index WHERE indrelid='projection_metadata_filter_values'::regclass)`).Scan(&legacyRows, &legacyIndexes); err != nil {
			t.Fatal(err)
		}
		if legacyRows != 0 || legacyIndexes != 0 {
			t.Fatalf("retired EAV has %d rows and %d indexes", legacyRows, legacyIndexes)
		}
		query := tc.q
		query.Records.CorpusIDs = append(slices.Clone(query.Records.CorpusIDs), "empty")
		query.Records.FilterRoutes = append(slices.Clone(query.Records.FilterRoutes), content.CatalogFilterRoute{CorpusID: "empty", GenerationID: gen})
		tracer.reset()
		got, err := (RecordStore{Pool: tracedPool}).CountFacets(ctx, org, query)
		if !tracer.saw("JOIN facet_postings p") || tracer.saw("JOIN projection_metadata pm") {
			t.Fatal("an empty corpus forced the retired generation back to JSON")
		}
		want, decodeErr := decodeFacets(tc.q.Fields, runSQL(t, ctx, len(tc.q.Fields), pmSQL, pmArgs))
		if err != nil || decodeErr != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("counts after retirement = %v, want %v: %v, %v", got, want, err, decodeErr)
		}

		// A scope can allocate a new field after the smallint boundary and
		// serve it from compact postings even after legacy retirement.
		exec(t, `INSERT INTO facet_fields(scope_id,field_id,field) SELECT scope_id,32767,'boundary-field'
 FROM facet_scopes WHERE organization=$1 AND corpus_id='ca'`, org)
		exec(t, `UPDATE projection_metadata SET data=jsonb_set(data,'{metadata.wide}','"wide-value"')
 WHERE organization=$1 AND version_id='v1'`, org)
		exec(t, `UPDATE projection_metadata SET data=jsonb_set(data,'{metadata.wide}','"replacement"')
 WHERE organization=$1 AND version_id='v1'`, org)
		query.Fields = []content.FacetField{{Field: "metadata.wide", Type: "string", Limit: 1}}
		tracer.reset()
		got, err = (RecordStore{Pool: tracedPool}).CountFacets(ctx, org, query)
		want = []content.Facet{{Field: "metadata.wide", Buckets: []content.FacetBucket{{Value: "replacement", Count: 1}}}}
		if err != nil || !reflect.DeepEqual(got, want) || !tracer.saw("JOIN facet_postings p") || tracer.saw("JOIN projection_metadata pm") {
			t.Fatalf("wide field = %v, want compact counts %v: %v", got, want, err)
		}

		// An exhausted dictionary must never reject publication or expose
		// stale compact results, even after the legacy index has retired.
		exec(t, `INSERT INTO facet_fields(scope_id,field_id,field) SELECT scope_id,2147483647,'last-field'
 FROM facet_scopes WHERE organization=$1 AND corpus_id='ca'`, org)
		exec(t, `UPDATE projection_metadata SET data=jsonb_set(data,'{metadata.extra}','"new-value"')
 WHERE organization=$1 AND version_id='v1'`, org)
		query.Fields = []content.FacetField{{Field: "metadata.extra", Type: "string", Limit: 1}}
		tracer.reset()
		got, err = (RecordStore{Pool: tracedPool}).CountFacets(ctx, org, query)
		want = []content.Facet{{Field: "metadata.extra", Buckets: []content.FacetBucket{{Value: "new-value", Count: 1}}}}
		if err != nil || !reflect.DeepEqual(got, want) || !tracer.saw("JOIN projection_metadata pm") {
			t.Fatalf("overflow fallback = %v, want canonical counts %v: %v", got, want, err)
		}
	})

}
