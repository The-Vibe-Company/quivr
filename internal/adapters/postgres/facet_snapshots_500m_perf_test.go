package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

var facetSample500mPerfPlaceholderRe = regexp.MustCompile(`\$([0-9]+)`)

func facetSample500mPerfAssertPlaceholders(t *testing.T, label, sql string, argCount int) {
	t.Helper()
	seen := make(map[int]bool, argCount)
	for _, match := range facetSample500mPerfPlaceholderRe.FindAllStringSubmatch(sql, -1) {
		idx, err := strconv.Atoi(match[1])
		if err != nil {
			t.Fatalf("%s: invalid placeholder %q: %v", label, match[0], err)
		}
		if idx < 1 || idx > argCount {
			t.Fatalf("%s: placeholder $%d out of range [1..%d] in SQL:\n%s", label, idx, argCount, sql)
		}
		seen[idx] = true
	}
	for i := 1; i <= argCount; i++ {
		if !seen[i] {
			t.Fatalf("%s: argument $%d unused in SQL:\n%s", label, i, sql)
		}
	}
}

func TestFacetSample500mPerfAdaptiveBoundsAndPrefixScaling(t *testing.T) {
	t.Parallel()

	// Exact-threshold and edge cases must not sample.
	for _, tc := range []struct {
		name           string
		probe, divisor int64
	}{
		{"zero_probe", 0, 256},
		{"negative_probe", -5, 256},
		{"zero_divisor", 100, 0},
		{"below_target", 58, 256}, // 14,848 <= 15,000
		{"exact_target", 15000, 1},
	} {
		bound := facetSampleBoundForProbe(tc.probe, tc.divisor)
		if bound != facetSampleSpan {
			t.Fatalf("%s: bound = %d, want facetSampleSpan (%d)", tc.name, bound, facetSampleSpan)
		}
		if prefix := facetSamplePrefix(bound); prefix != "" {
			t.Fatalf("%s: prefix = %q, want empty", tc.name, prefix)
		}
		if frac := facetSampleFraction(bound); frac != 1 {
			t.Fatalf("%s: fraction = %v, want 1", tc.name, frac)
		}
	}

	// Across 80k through 1B records, the 24-bit span keeps expected sampled rows
	// tightly bounded around facetSampleRecords (15,000), never overshooting due
	// to 16-bit granularity clamping at 500M–800M.
	scales := []struct {
		name      string
		total     int64
		wantMax   float64
		wantMin   float64
		wantExact string
	}{
		{"80k", 80_000, 15_100, 14_999, "record_3013b2"},
		{"1M", 1_000_000, 15_100, 14_999, "record_03d71b"},
		{"10M", 10_000_000, 15_100, 14_999, "record_00624f"},
		{"130M", 130_000_000, 15_100, 14_999, "record_000790"},
		{"500M", 500_000_000, 15_100, 14_999, "record_0001f8"},
		{"800M", 800_000_000, 15_100, 14_999, "record_00013b"},
		{"1B", 1_000_000_000, 15_100, 14_999, "record_0000fc"},
	}
	for _, tc := range scales {
		probe := tc.total / 256
		bound := facetSampleBoundForProbe(probe, 256)
		if bound <= 0 || bound >= facetSampleSpan {
			t.Fatalf("%s: bound = %d, want in (0, %d)", tc.name, bound, facetSampleSpan)
		}
		prefix := facetSamplePrefix(bound)
		if prefix != tc.wantExact {
			t.Fatalf("%s: prefix = %q, want %q", tc.name, prefix, tc.wantExact)
		}
		frac := facetSampleFraction(bound)
		expectedRows := float64(tc.total) * frac
		if expectedRows < tc.wantMin || expectedRows > tc.wantMax {
			t.Fatalf("%s: expected sampled rows = %.1f (fraction=%.9f, bound=%d), want in [%.0f, %.0f]",
				tc.name, expectedRows, frac, bound, tc.wantMin, tc.wantMax)
		}
		// Verify C-collation boundary exactness for 64-hex-char SHA-256 IDs:
		// highest ID strictly inside the prefix vs lowest ID outside.
		inside := recordIDPrefix + fmt.Sprintf("%06x", bound-1) + strings.Repeat("f", 58)
		outside := recordIDPrefix + fmt.Sprintf("%06x", bound) + strings.Repeat("0", 58)
		if !(inside >= recordIDPrefix && inside < prefix) {
			t.Fatalf("%s: inside ID %q not matched by [%q, %q)", tc.name, inside, recordIDPrefix, prefix)
		}
		if outside < prefix {
			t.Fatalf("%s: outside ID %q unexpectedly matched by < %q", tc.name, outside, prefix)
		}
	}

	// Adaptive ACL probe windows narrow 1/256 -> 1/4096 -> 1/65536 as
	// corpus_record_totals grows, bounding raw scanned probe rows <= ~15.6k
	// across 0..800M records.
	windowCases := []struct {
		name        string
		total       int64
		ready       bool
		wantUpper   string
		wantDivisor int64
	}{
		{"uninitialized_large", 130_000_000, false, "record_01", 256},
		{"small_1M", 1_000_000, true, "record_01", 256},
		{"boundary_4M", 4_000_000, true, "record_01", 256},
		{"medium_4M_plus_1", 4_000_001, true, "record_001", 4096},
		{"medium_20M", 20_000_000, true, "record_001", 4096},
		{"boundary_64M", 64_000_000, true, "record_001", 4096},
		{"large_64M_plus_1", 64_000_001, true, "record_0001", 65536},
		{"large_130M", 130_000_000, true, "record_0001", 65536},
		{"large_500M", 500_000_000, true, "record_0001", 65536},
		{"large_800M", 800_000_000, true, "record_0001", 65536},
	}
	for _, tc := range windowCases {
		upper, div := facetSampleProbeWindow(tc.total, tc.ready)
		if upper != tc.wantUpper || div != tc.wantDivisor {
			t.Fatalf("%s: got (%q, %d), want (%q, %d)", tc.name, upper, div, tc.wantUpper, tc.wantDivisor)
		}
		if tc.ready && tc.total <= 800_000_000 {
			rawRows := float64(tc.total) / float64(div)
			if rawRows > 15_625 {
				t.Fatalf("%s: raw probe rows = %.1f, exceeds 15,625 bound", tc.name, rawRows)
			}
		}
	}

	// Deterministic SHA-256 uniformity & scaling parity check: 200k synthetic
	// hashed record IDs (75% class A, 25% class B) sampled with our 24-bit bound
	// must recover both counts within 4% without bias.
	const totalDocs = 200_000
	bound := facetSampleBoundForProbe(totalDocs/256, 256)
	prefix := facetSamplePrefix(bound)
	frac := facetSampleFraction(bound)
	var sampledA, sampledB int64
	var hashInput [8]byte
	for i := range uint64(totalDocs) {
		binary.LittleEndian.PutUint64(hashInput[:], i)
		sum := sha256.Sum256(hashInput[:])
		id := recordIDPrefix + hex.EncodeToString(sum[:])
		if id >= recordIDPrefix && id < prefix {
			if i%4 == 0 {
				sampledB++
			} else {
				sampledA++
			}
		}
	}
	estA := int64(math.Round(float64(sampledA) / frac))
	estB := int64(math.Round(float64(sampledB) / frac))
	for _, check := range []struct {
		label string
		got   int64
		want  int64
	}{
		{"classA", estA, totalDocs * 3 / 4},
		{"classB", estB, totalDocs / 4},
	} {
		relErr := math.Abs(float64(check.got-check.want)) / float64(check.want)
		if relErr > 0.04 {
			t.Fatalf("%s: scaled estimate = %d, want %d within 4%% (relErr=%.4f, frac=%.6f)",
				check.label, check.got, check.want, relErr, frac)
		}
	}
}

func TestFacetSample500mPerfSQLPlaceholdersAndStructure(t *testing.T) {
	t.Parallel()

	facetSample500mPerfAssertPlaceholders(t, "facetSampleUnrestrictedSQL", facetSampleUnrestrictedSQL, 4)
	facetSample500mPerfAssertPlaceholders(t, "facetSampleTotalsSQL", facetSampleTotalsSQL, 2)

	for _, want := range []string{
		"corpus_record_totals",
		"corpus_record_bootstrap",
		"OFFSET 0",
		"NOT c.archived",
		"SELECT count(*) FROM records",
	} {
		if !strings.Contains(facetSampleUnrestrictedSQL, want) {
			t.Fatalf("facetSampleUnrestrictedSQL missing %q:\n%s", want, facetSampleUnrestrictedSQL)
		}
	}
	if strings.Contains(facetSampleTotalsSQL, "FROM records") {
		t.Fatalf("facetSampleTotalsSQL must not touch records:\n%s", facetSampleTotalsSQL)
	}
}

type facetSample500mPerfWireConn struct {
	net.Conn
	writes *atomic.Int64
}

func (c facetSample500mPerfWireConn) Write(p []byte) (int, error) {
	c.writes.Add(1)
	return c.Conn.Write(p)
}

type facetSample500mPerfMockState struct {
	mu             sync.Mutex
	ready          bool
	corpusTotal    int64
	fallbackProbe  int64
	aclProbes      map[string]int64
	sampleRawCount int64
	seenProbes     []string
	seenSampleMax  []string
	seenTotalsSQL  int
	seenUnrestSQL  int
}

func facetSample500mPerfNewMockPool(t *testing.T, state *facetSample500mPerfMockState) (*pgxpool.Pool, *atomic.Int64) {
	t.Helper()

	const (
		oidBool      = 16
		oidInt8      = 20
		oidInt4      = 23
		oidText      = 25
		oidTextArray = 1009
		oidJSONB     = 3802
	)

	var writes atomic.Int64

	paramOIDsFor := func(sql string) []uint32 {
		switch {
		case strings.Contains(sql, "SELECT status.ready, CASE WHEN status.ready"):
			return []uint32{oidText, oidTextArray}
		case strings.Contains(sql, "facet_legacy_retirement"):
			return []uint32{oidText, oidTextArray, oidTextArray}
		case strings.Contains(sql, "SELECT CASE WHEN status.ready THEN"):
			return []uint32{oidText, oidTextArray, oidText, oidText}
		case strings.Contains(sql, "SELECT count(*) FROM records"):
			if strings.Contains(sql, "$5") {
				return []uint32{oidText, oidTextArray, oidText, oidText, oidTextArray}
			}
			return []uint32{oidText, oidTextArray, oidText, oidText}
		case strings.Contains(sql, "JOIN projection_metadata pm"):
			// Build exact OID list based on max placeholder in facetRowsSQL.
			maxIdx := 0
			for _, m := range facetSample500mPerfPlaceholderRe.FindAllStringSubmatch(sql, -1) {
				if idx, err := strconv.Atoi(m[1]); err == nil && idx > maxIdx {
					maxIdx = idx
				}
			}
			// Defaults to text; override known non-text slots.
			oids := make([]uint32, maxIdx)
			for i := range oids {
				oids[i] = oidText
			}
			if maxIdx >= 2 {
				oids[1] = oidTextArray // $2 corpus IDs
			}
			// Check for ACL principals array ($3 when ACL is enforced before below).
			if strings.Contains(sql, "record_acl && $3") || strings.Contains(sql, "allowed_principals && $3") {
				oids[2] = oidTextArray
			}
			// Tail of single-field string facetRowsSQL: ..., idx(int4), limit(int4), dateFields(int4[])
			if maxIdx >= 3 {
				oids[maxIdx-3] = oidInt4
				oids[maxIdx-2] = oidInt4
				oids[maxIdx-1] = 1007 // int4[]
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
		case strings.Contains(sql, "SELECT status.ready, CASE WHEN status.ready"):
			return []pgproto3.FieldDescription{col("ready", oidBool), col("total", oidInt8)}
		case strings.Contains(sql, "facet_legacy_retirement"):
			return []pgproto3.FieldDescription{col("ready", oidBool), col("retired", oidBool)}
		case strings.Contains(sql, "SELECT CASE WHEN status.ready THEN"), strings.Contains(sql, "SELECT count(*) FROM records"):
			return []pgproto3.FieldDescription{col("count", oidInt8)}
		default:
			return []pgproto3.FieldDescription{col("idx", oidInt4), col("value", oidJSONB), col("count", oidInt8)}
		}
	}

	encodeCell := func(oid uint32, text []byte, format int16) []byte {
		if format == 0 {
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
				b.Send(&pgproto3.RowDescription{Fields: fieldsFor(sql)})
			case *pgproto3.Bind:
				boundSQL = stmts[m.PreparedStatement]
				boundParams = append([][]byte(nil), m.Parameters...)
				boundResultFormats = m.ResultFormatCodes
				b.Send(&pgproto3.BindComplete{})
			case *pgproto3.Execute:
				cols := fieldsFor(boundSQL)
				var rows [][][]byte
				state.mu.Lock()
				switch {
				case strings.Contains(boundSQL, "SELECT status.ready, CASE WHEN status.ready"):
					state.seenTotalsSQL++
					readyFlag := "f"
					total := int64(0)
					if state.ready {
						readyFlag = "t"
						total = state.corpusTotal
					}
					rows = [][][]byte{{[]byte(readyFlag), []byte(strconv.FormatInt(total, 10))}}
				case strings.Contains(boundSQL, "facet_legacy_retirement"):
					rows = [][][]byte{{[]byte("f"), []byte("t")}}
				case strings.Contains(boundSQL, "SELECT CASE WHEN status.ready THEN"):
					state.seenUnrestSQL++
					var probe int64
					if state.ready {
						probe = state.corpusTotal / 256
					} else {
						probe = state.fallbackProbe
						if len(boundParams) >= 4 {
							state.seenProbes = append(state.seenProbes, string(boundParams[3]))
						}
					}
					rows = [][][]byte{{[]byte(strconv.FormatInt(probe, 10))}}
				case strings.Contains(boundSQL, "SELECT count(*) FROM records"):
					upper := ""
					if len(boundParams) >= 4 {
						upper = string(boundParams[3])
					}
					state.seenProbes = append(state.seenProbes, upper)
					probe := state.aclProbes[upper]
					rows = [][][]byte{{[]byte(strconv.FormatInt(probe, 10))}}
				default:
					// Record the upper prefix parameter passed to facetRowsSQL (if sampled).
					for i, p := range boundParams {
						s := string(p)
						if i > 0 && strings.HasPrefix(s, recordIDPrefix) && s != recordIDPrefix {
							state.seenSampleMax = append(state.seenSampleMax, s)
							break
						}
					}
					rows = [][][]byte{{[]byte("0"), []byte(`"en"`), []byte(strconv.FormatInt(state.sampleRawCount, 10))}}
				}
				state.mu.Unlock()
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
				b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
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
		return facetSample500mPerfWireConn{client, &writes}, nil
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool, &writes
}

func facetSample500mPerfQuery() content.FacetQuery {
	return content.FacetQuery{
		Records: content.RecordQuery{
			CorpusIDs:    []string{"corpus-scale"},
			FilterRoutes: []content.CatalogFilterRoute{{CorpusID: "corpus-scale", GenerationID: "gen-1"}},
		},
		Fields: []content.FacetField{{Field: "metadata.language", Type: "string", Limit: 10}},
	}
}

func TestFacetSample500mPerfWireProtocolAndConcurrency(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	q := facetSample500mPerfQuery()

	t.Run("unrestricted_bootstrapped_130M_and_800M", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			total      int64
			wantPrefix string
			rawBucket  int64
		}{
			{"130M", 130_000_000, "record_000790", 11250},
			{"800M", 800_000_000, "record_00013b", 11250},
		} {
			state := &facetSample500mPerfMockState{
				ready:          true,
				corpusTotal:    tc.total,
				sampleRawCount: tc.rawBucket,
			}
			pool, writes := facetSample500mPerfNewMockPool(t, state)
			store := RecordStore{Pool: pool}

			// Warm prepared statement cache so wire RTT count measures steady-state.
			if _, err := store.sampleFacets(ctx, "org-perf", q); err != nil {
				t.Fatalf("%s warmup: %v", tc.name, err)
			}
			state.mu.Lock()
			state.seenSampleMax = nil
			state.seenProbes = nil
			state.seenUnrestSQL = 0
			state.mu.Unlock()

			before := writes.Load()
			got, err := store.sampleFacets(ctx, "org-perf", q)
			trips := writes.Load() - before
			if err != nil {
				t.Fatalf("%s sampleFacets: %v", tc.name, err)
			}
			if trips != 4 {
				t.Fatalf("%s wire RTTs = %d, want 4", tc.name, trips)
			}
			state.mu.Lock()
			gotUnrest := state.seenUnrestSQL
			gotProbes := append([]string(nil), state.seenProbes...)
			gotSampleMax := append([]string(nil), state.seenSampleMax...)
			state.mu.Unlock()
			if gotUnrest != 1 || len(gotProbes) != 0 {
				t.Fatalf("%s queries = (unrest=%d, probes=%v), want (1, [])", tc.name, gotUnrest, gotProbes)
			}
			if len(gotSampleMax) != 1 || gotSampleMax[0] != tc.wantPrefix {
				t.Fatalf("%s sample upper bound = %v, want [%s]", tc.name, gotSampleMax, tc.wantPrefix)
			}
			wantBound := facetSampleBoundForProbe(tc.total/256, 256)
			wantFrac := facetSampleFraction(wantBound)
			if got.SampleFraction != wantFrac {
				t.Fatalf("%s SampleFraction = %.12f, want %.12f", tc.name, got.SampleFraction, wantFrac)
			}
			wantScaled := int64(math.Round(float64(tc.rawBucket) / wantFrac))
			if len(got.Items) != 1 || len(got.Items[0].Buckets) != 1 || got.Items[0].Buckets[0].Count != wantScaled {
				t.Fatalf("%s scaled buckets = %#v, want count %d", tc.name, got.Items, wantScaled)
			}
		}
	})

	t.Run("acl_restricted_adaptive_narrowing_and_sparse_widening", func(t *testing.T) {
		aclCtx := visibility.WithPrincipals(ctx, []string{"user:reader"})

		// 1. 130M corpus with broad ACL visibility -> probes 1/65536 ("record_0001") once.
		broadState := &facetSample500mPerfMockState{
			ready:          true,
			corpusTotal:    130_000_000,
			aclProbes:      map[string]int64{"record_0001": 1000},
			sampleRawCount: 7500,
		}
		broadPool, _ := facetSample500mPerfNewMockPool(t, broadState)
		broadGot, err := (RecordStore{Pool: broadPool}).sampleFacets(aclCtx, "org-acl", q)
		if err != nil {
			t.Fatalf("broad ACL 130M: %v", err)
		}
		broadState.mu.Lock()
		probes := append([]string(nil), broadState.seenProbes...)
		broadState.mu.Unlock()
		if len(probes) != 1 || probes[0] != "record_0001" {
			t.Fatalf("broad ACL 130M probes = %v, want [record_0001]", probes)
		}
		wantBroadFrac := facetSampleFraction(facetSampleBoundForProbe(1000, 65536))
		if broadGot.SampleFraction != wantBroadFrac {
			t.Fatalf("broad ACL 130M SampleFraction = %.12f, want %.12f", broadGot.SampleFraction, wantBroadFrac)
		}

		// 2. 130M corpus with sparse ACL visibility -> 1/65536 returns 0, widens
		//    one step to 1/4096 ("record_001") and never touches 1/256 ("record_01").
		sparseState := &facetSample500mPerfMockState{
			ready:          true,
			corpusTotal:    130_000_000,
			aclProbes:      map[string]int64{"record_0001": 0, "record_001": 25},
			sampleRawCount: 3000,
		}
		sparsePool, _ := facetSample500mPerfNewMockPool(t, sparseState)
		sparseGot, err := (RecordStore{Pool: sparsePool}).sampleFacets(aclCtx, "org-acl", q)
		if err != nil {
			t.Fatalf("sparse ACL 130M: %v", err)
		}
		sparseState.mu.Lock()
		probes = append([]string(nil), sparseState.seenProbes...)
		sparseState.mu.Unlock()
		if len(probes) != 2 || probes[0] != "record_0001" || probes[1] != "record_001" {
			t.Fatalf("sparse ACL 130M probes = %v, want [record_0001 record_001]", probes)
		}
		wantSparseFrac := facetSampleFraction(facetSampleBoundForProbe(25, 4096))
		if sparseGot.SampleFraction != wantSparseFrac {
			t.Fatalf("sparse ACL 130M SampleFraction = %.12f, want %.12f", sparseGot.SampleFraction, wantSparseFrac)
		}

		// 3. Empty bootstrapped corpus -> skips records probe completely.
		emptyState := &facetSample500mPerfMockState{
			ready:          true,
			corpusTotal:    0,
			aclProbes:      map[string]int64{},
			sampleRawCount: 0,
		}
		emptyPool, _ := facetSample500mPerfNewMockPool(t, emptyState)
		emptyGot, err := (RecordStore{Pool: emptyPool}).sampleFacets(aclCtx, "org-acl", q)
		if err != nil {
			t.Fatalf("empty ACL corpus: %v", err)
		}
		emptyState.mu.Lock()
		probes = append([]string(nil), emptyState.seenProbes...)
		emptyState.mu.Unlock()
		if len(probes) != 0 || emptyGot.SampleFraction != 0 {
			t.Fatalf("empty ACL corpus = (probes=%v, frac=%v), want ([], 0)", probes, emptyGot.SampleFraction)
		}

		// 4. Uninitialized corpus with ACL -> falls back to 1/256 ("record_01").
		uninitState := &facetSample500mPerfMockState{
			ready:          false,
			aclProbes:      map[string]int64{"record_01": 100},
			sampleRawCount: 4000,
		}
		uninitPool, _ := facetSample500mPerfNewMockPool(t, uninitState)
		uninitGot, err := (RecordStore{Pool: uninitPool}).sampleFacets(aclCtx, "org-acl", q)
		if err != nil {
			t.Fatalf("uninit ACL corpus: %v", err)
		}
		uninitState.mu.Lock()
		probes = append([]string(nil), uninitState.seenProbes...)
		uninitState.mu.Unlock()
		if len(probes) != 1 || probes[0] != "record_01" {
			t.Fatalf("uninit ACL corpus probes = %v, want [record_01]", probes)
		}
		wantUninitFrac := facetSampleFraction(facetSampleBoundForProbe(100, 256))
		if uninitGot.SampleFraction != wantUninitFrac {
			t.Fatalf("uninit ACL corpus SampleFraction = %.12f, want %.12f", uninitGot.SampleFraction, wantUninitFrac)
		}
	})

	t.Run("concurrent_race_safety", func(t *testing.T) {
		state := &facetSample500mPerfMockState{
			ready:          true,
			corpusTotal:    500_000_000,
			aclProbes:      map[string]int64{"record_0001": 2000},
			sampleRawCount: 9000,
		}
		pool, _ := facetSample500mPerfNewMockPool(t, state)
		store := RecordStore{Pool: pool}

		var wg sync.WaitGroup
		errCh := make(chan error, 16)
		for i := range 16 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				callCtx := ctx
				if idx%2 == 1 {
					callCtx = visibility.WithPrincipals(ctx, []string{"user:concurrent"})
				}
				got, err := store.sampleFacets(callCtx, "org-race", q)
				if err != nil {
					errCh <- err
					return
				}
				if got.SampleFraction <= 0 || got.SampleFraction >= 1 {
					errCh <- fmt.Errorf("worker %d: unexpected SampleFraction=%v", idx, got.SampleFraction)
				}
			}(i)
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}
	})
}

func facetSample500mPerfExecutedRelation(t *testing.T, explainJSON []byte, relation string) bool {
	t.Helper()
	var plans []struct {
		Plan map[string]any `json:"Plan"`
	}
	if err := json.Unmarshal(explainJSON, &plans); err != nil {
		t.Fatalf("unmarshal explain: %v", err)
	}
	found := false
	var walk func(map[string]any)
	walk = func(node map[string]any) {
		if rel, _ := node["Relation Name"].(string); rel == relation {
			if loops, _ := node["Actual Loops"].(float64); loops > 0 {
				found = true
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
	if len(plans) > 0 {
		walk(plans[0].Plan)
	}
	return found
}

// Owns the real PostgreSQL 17 execution plan proof that bootstrapped corpora
// read corpus_record_totals without executing the records fallback scan, while
// uninitialized corpora cleanly execute the bounded prefix probe.
func TestFacetSample500mPerfPostgresPlanSkipsRecordsWhenBootstrapped(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool := indexedAdapterPool(t, ctx)
	const org = "facet-500m-plan"
	const corpusID = "corpus-bootstrapped"

	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("exec %q: %v", sql, err)
		}
	}
	exec(`INSERT INTO corpora(organization,id,request_key,canonical_request,name,retrieval)
 VALUES($1,$2,$2,'\x'::bytea,$2,'{}'::jsonb)`, org, corpusID)
	// Stripe 130M catalog count across all 16 shards in corpus_record_totals.
	for shard := range 16 {
		count := int64(130_000_000 / 16)
		if shard == 0 {
			count += 130_000_000 % 16
		}
		exec(`INSERT INTO corpus_record_totals(organization,corpus_id,shard,eligible,catalog)
 VALUES($1,$2,$3,$4,$4)`, org, corpusID, shard, count)
	}
	exec(`INSERT INTO corpus_record_bootstrap(organization,corpus_id,complete)
 VALUES($1,$2,true)`, org, corpusID)

	var explainRaw []byte
	if err := pool.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+facetSampleUnrestrictedSQL,
		org, []string{corpusID}, recordIDPrefix, recordIDPrefix+"01").Scan(&explainRaw); err != nil {
		t.Fatalf("explain bootstrapped: %v", err)
	}
	if facetSample500mPerfExecutedRelation(t, explainRaw, "records") {
		t.Fatalf("bootstrapped facetSampleUnrestrictedSQL executed records scan:\n%s", explainRaw)
	}
	if !facetSample500mPerfExecutedRelation(t, explainRaw, "corpus_record_totals") {
		t.Fatalf("bootstrapped facetSampleUnrestrictedSQL did not read corpus_record_totals:\n%s", explainRaw)
	}

	store := RecordStore{Pool: pool}
	q := content.FacetQuery{
		Records: content.RecordQuery{
			CorpusIDs:    []string{corpusID},
			FilterRoutes: []content.CatalogFilterRoute{{CorpusID: corpusID, GenerationID: "gen-1"}},
		},
	}
	bound, err := store.facetSampleBound(ctx, org, q)
	if err != nil {
		t.Fatalf("facetSampleBound bootstrapped: %v", err)
	}
	if prefix := facetSamplePrefix(bound); prefix != "record_000790" {
		t.Fatalf("bootstrapped 130M prefix = %q, want record_000790", prefix)
	}

	// Mark bootstrap incomplete -> fallback must execute the records prefix scan.
	exec(`UPDATE corpus_record_bootstrap SET complete=false WHERE organization=$1 AND corpus_id=$2`, org, corpusID)
	explainRaw = nil
	if err := pool.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+facetSampleUnrestrictedSQL,
		org, []string{corpusID}, recordIDPrefix, recordIDPrefix+"01").Scan(&explainRaw); err != nil {
		t.Fatalf("explain uninitialized: %v", err)
	}
	if !facetSample500mPerfExecutedRelation(t, explainRaw, "records") {
		t.Fatalf("uninitialized facetSampleUnrestrictedSQL did not fall back to records:\n%s", explainRaw)
	}
}
