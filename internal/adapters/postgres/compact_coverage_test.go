package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestCompactCoverageUpsertSQLDistinctGuard(t *testing.T) {
	t.Parallel()
	checks := []struct {
		name      string
		sql       string
		fragments []string
	}{
		{
			name: "lockCompactCoverageFilesSQL",
			sql:  lockCompactCoverageFilesSQL,
			fragments: []string{
				"FROM embedding_files",
				"WHERE id=ANY($1::bigint[])",
				"ORDER BY id",
				"FOR UPDATE",
			},
		},
		{
			name: "upsertCompactCoverageBatchSQL",
			sql:  upsertCompactCoverageBatchSQL,
			fragments: []string{
				"INSERT INTO compact_embedding_coverage(organization_id,file_id,generation_id,covered)",
				"FROM unnest($1::bigint[],$2::bigint[],$4::bytea[]) AS x(organization_id,file_id,covered)",
				"ORDER BY x.organization_id,x.file_id",
				"ON CONFLICT(organization_id,file_id,generation_id) DO UPDATE SET covered=EXCLUDED.covered",
				"WHERE compact_embedding_coverage.covered IS DISTINCT FROM EXCLUDED.covered",
			},
		},
		{
			name: "upsertCompactCoverageSingleSQL",
			sql:  upsertCompactCoverageSingleSQL,
			fragments: []string{
				"INSERT INTO compact_embedding_coverage(organization_id,file_id,generation_id,covered)",
				"SELECT organization_id,id,$2,$3 FROM embedding_files WHERE id=$1",
				"ON CONFLICT(organization_id,file_id,generation_id) DO UPDATE SET covered=EXCLUDED.covered",
				"WHERE compact_embedding_coverage.covered IS DISTINCT FROM EXCLUDED.covered",
			},
		},
	}
	for _, tc := range checks {
		for _, frag := range tc.fragments {
			if !strings.Contains(tc.sql, frag) {
				t.Errorf("%s missing expected clause %q", tc.name, frag)
			}
		}
	}
}

func refMergeCoverageBitmap(mask, previous []byte, rows int) ([]byte, int64, error) {
	if len(previous) != 0 && len(previous) != len(mask) {
		return nil, 0, content.ErrConflict
	}
	merged := make([]byte, len(mask))
	for i := range merged {
		merged[i] = mask[i]
		if len(previous) > 0 {
			merged[i] |= previous[i]
		}
	}
	var inserted int64
	for i := 0; i < rows; i++ {
		if content.Present(mask, i) && !content.Present(previous, i) {
			inserted++
		}
	}
	return merged, inserted, nil
}

func TestCompactCoverageMergeBitmapPopcount(t *testing.T) {
	t.Parallel()

	// Length mismatch always yields content.ErrConflict.
	for _, tc := range []struct {
		name     string
		mask     []byte
		previous []byte
		rows     int
	}{
		{name: "shorter_previous", mask: []byte{0x01, 0x02}, previous: []byte{0x01}, rows: 10},
		{name: "longer_previous", mask: []byte{0x01}, previous: []byte{0x01, 0x00}, rows: 8},
		{name: "non_empty_previous_for_empty_mask", mask: nil, previous: []byte{0x01}, rows: 0},
	} {
		if _, _, err := mergeCoverageBitmap(tc.mask, tc.previous, tc.rows); !errors.Is(err, content.ErrConflict) {
			t.Fatalf("%s: err = %v, want content.ErrConflict", tc.name, err)
		}
	}

	// Trailing unused bits on the final byte must never be counted when rows % 8 != 0.
	for rem := 1; rem < 8; rem++ {
		for _, baseBytes := range []int{0, 1, 3} {
			rows := baseBytes*8 + rem
			nBytes := baseBytes + 1
			mask := bytes.Repeat([]byte{0xff}, nBytes)
			prevZero := make([]byte, nBytes)
			prevTailOnly := make([]byte, nBytes)
			prevTailOnly[nBytes-1] = byte(0xff << uint(rem))

			for _, prev := range [][]byte{nil, {}, prevZero, prevTailOnly} {
				got, gotDelta, err := mergeCoverageBitmap(mask, prev, rows)
				want, wantDelta, wantErr := refMergeCoverageBitmap(mask, prev, rows)
				if err != nil || wantErr != nil {
					t.Fatalf("rows=%d prev=%x: err=%v wantErr=%v", rows, prev, err, wantErr)
				}
				if gotDelta != int64(rows) || gotDelta != wantDelta || !bytes.Equal(got, want) {
					t.Fatalf("rows=%d prev=%x: got=(%x,%d), want=(%x,%d)", rows, prev, got, gotDelta, want, wantDelta)
				}
			}

			// If only unused trailing bits differ in mask, inserted delta must be 0.
			validMask := byte((1 << uint(rem)) - 1)
			prevAllValid := bytes.Repeat([]byte{0xff}, nBytes)
			prevAllValid[nBytes-1] = validMask
			got, gotDelta, err := mergeCoverageBitmap(mask, prevAllValid, rows)
			want, wantDelta, _ := refMergeCoverageBitmap(mask, prevAllValid, rows)
			if err != nil || gotDelta != 0 || gotDelta != wantDelta || !bytes.Equal(got, want) {
				t.Fatalf("trailing-only diff rows=%d: got=(%x,%d,err=%v), want=(%x,%d)", rows, got, gotDelta, err, want, wantDelta)
			}
		}
	}

	// Differential check against the reference bit-by-bit implementation across
	// every remainder, boundary size, and overlap pattern.
	rowSizes := []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 15, 16, 17, 23, 24, 25, 31, 32, 33, 63, 64, 65, 1021, 1024}
	patterns := [][2]byte{
		{0x00, 0x00},
		{0xff, 0x00},
		{0x00, 0xff},
		{0xff, 0xff},
		{0xaa, 0x55},
		{0x55, 0xaa},
		{0x0f, 0x3c},
		{0x93, 0x69},
	}
	for _, rows := range rowSizes {
		nBytes := (rows + 7) / 8
		for _, pat := range patterns {
			mask := make([]byte, nBytes)
			prev := make([]byte, nBytes)
			for i := range nBytes {
				mask[i] = pat[0] ^ byte(i*17)
				prev[i] = pat[1] ^ byte(i*31)
			}
			maskOrig := slices.Clone(mask)
			prevOrig := slices.Clone(prev)

			for _, candidatePrev := range [][]byte{nil, {}, prev} {
				got, gotDelta, err := mergeCoverageBitmap(mask, candidatePrev, rows)
				want, wantDelta, wantErr := refMergeCoverageBitmap(mask, candidatePrev, rows)
				if !errors.Is(err, wantErr) || gotDelta != wantDelta || !bytes.Equal(got, want) {
					t.Fatalf("rows=%d pat=%x prevLen=%d: got=(%x,%d,%v), want=(%x,%d,%v)",
						rows, pat, len(candidatePrev), got, gotDelta, err, want, wantDelta, wantErr)
				}
			}
			if !bytes.Equal(mask, maskOrig) || !bytes.Equal(prev, prevOrig) {
				t.Fatalf("mergeCoverageBitmap mutated caller slices for rows=%d", rows)
			}
		}
	}

	// Edge safety when rows disagrees with len(mask) (direct caller).
	for _, tc := range []struct {
		name string
		mask []byte
		prev []byte
		rows int
	}{
		{name: "negative_rows", mask: []byte{0xff}, prev: []byte{0x00}, rows: -5},
		{name: "zero_rows_nonempty_mask", mask: []byte{0xff, 0xaa}, prev: []byte{0x0f, 0x00}, rows: 0},
		{name: "rows_shorter_than_mask", mask: []byte{0xff, 0xff, 0xff}, prev: []byte{0x01, 0x02, 0x03}, rows: 10},
		{name: "rows_longer_than_mask", mask: []byte{0xaa}, prev: []byte{0x55}, rows: 32},
		{name: "rows_longer_than_mask_fresh", mask: []byte{0xaa}, prev: nil, rows: 32},
	} {
		got, gotDelta, err := mergeCoverageBitmap(tc.mask, tc.prev, tc.rows)
		want, wantDelta, wantErr := refMergeCoverageBitmap(tc.mask, tc.prev, tc.rows)
		if !errors.Is(err, wantErr) || gotDelta != wantDelta || !bytes.Equal(got, want) {
			t.Fatalf("%s: got=(%x,%d,%v), want=(%x,%d,%v)", tc.name, got, gotDelta, err, want, wantDelta, wantErr)
		}
	}
}

type fakeCompactFile struct {
	id       int64
	orgID    int64
	rowCount int
	previous []byte
}

type capturedCompactUpsert struct {
	sql          string
	orgIDs       []int64
	fileIDs      []int64
	generationID string
	masks        [][]byte
	singleFileID int64
	singleMask   []byte
}

type fakeCompactCoverageTx struct {
	pgx.Tx

	files        map[int64]fakeCompactFile
	lockOrder    []int64
	lockQueries  int
	loadQueries  int
	singleLocks  int
	singleLoads  int
	execCalls    []capturedCompactUpsert
	queryHistory []string
}

func (tx *fakeCompactCoverageTx) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	tx.queryHistory = append(tx.queryHistory, sql)
	switch {
	case sql == lockCompactCoverageFilesSQL:
		tx.lockQueries++
		ids, ok := args[0].([]int64)
		if !ok {
			return nil, fmt.Errorf("unexpected lock args[0] type %T", args[0])
		}
		tx.lockOrder = slices.Clone(ids)
		sorted := slices.Clone(ids)
		slices.Sort(sorted)
		rows := make([]fakeCompactFile, 0, len(sorted))
		for _, id := range sorted {
			if f, exists := tx.files[id]; exists {
				rows = append(rows, f)
			}
		}
		return &fakeLockRows{rows: rows, idx: -1}, nil
	case sql == loadCompactCoverageBatchSQL:
		tx.loadQueries++
		fileIDs, ok := args[1].([]int64)
		if !ok {
			return nil, fmt.Errorf("unexpected load args[1] type %T", args[1])
		}
		var rows []fakeCovRow
		for _, id := range fileIDs {
			if f, exists := tx.files[id]; exists && f.previous != nil {
				rows = append(rows, fakeCovRow{fileID: id, covered: slices.Clone(f.previous)})
			}
		}
		return &fakeCovRows{rows: rows, idx: -1}, nil
	default:
		return nil, fmt.Errorf("unexpected Query SQL: %s", sql)
	}
}

func (tx *fakeCompactCoverageTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	tx.queryHistory = append(tx.queryHistory, sql)
	switch {
	case strings.Contains(sql, "FROM embedding_files WHERE id=$1 FOR UPDATE"):
		tx.singleLocks++
		fileID := args[0].(int64)
		f, exists := tx.files[fileID]
		if !exists {
			return fakeCompactRow{err: pgx.ErrNoRows}
		}
		return fakeCompactRow{vals: []any{f.orgID, f.rowCount}}
	case strings.Contains(sql, "SELECT covered FROM compact_embedding_coverage"):
		tx.singleLoads++
		fileID := args[1].(int64)
		f, exists := tx.files[fileID]
		if !exists || f.previous == nil {
			return fakeCompactRow{err: pgx.ErrNoRows}
		}
		return fakeCompactRow{vals: []any{slices.Clone(f.previous)}}
	default:
		return fakeCompactRow{err: fmt.Errorf("unexpected QueryRow SQL: %s", sql)}
	}
}

func (tx *fakeCompactCoverageTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	tx.queryHistory = append(tx.queryHistory, sql)
	switch sql {
	case upsertCompactCoverageBatchSQL:
		orgIDs := slices.Clone(args[0].([]int64))
		fileIDs := slices.Clone(args[1].([]int64))
		genID := args[2].(string)
		inMasks := args[3].([][]byte)
		masks := make([][]byte, len(inMasks))
		for i, m := range inMasks {
			masks[i] = slices.Clone(m)
		}
		tx.execCalls = append(tx.execCalls, capturedCompactUpsert{
			sql:          sql,
			orgIDs:       orgIDs,
			fileIDs:      fileIDs,
			generationID: genID,
			masks:        masks,
		})
		return pgconn.NewCommandTag(fmt.Sprintf("INSERT 0 %d", len(fileIDs))), nil
	case upsertCompactCoverageSingleSQL:
		fileID := args[0].(int64)
		genID := args[1].(string)
		mask := slices.Clone(args[2].([]byte))
		tx.execCalls = append(tx.execCalls, capturedCompactUpsert{
			sql:          sql,
			generationID: genID,
			singleFileID: fileID,
			singleMask:   mask,
		})
		return pgconn.NewCommandTag("INSERT 0 1"), nil
	default:
		return pgconn.CommandTag{}, fmt.Errorf("unexpected Exec SQL: %s", sql)
	}
}

type fakeCompactRow struct {
	vals []any
	err  error
}

func (r fakeCompactRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	for i := range dest {
		switch d := dest[i].(type) {
		case *int64:
			*d = r.vals[i].(int64)
		case *int:
			*d = r.vals[i].(int)
		case *[]byte:
			*d = r.vals[i].([]byte)
		default:
			return fmt.Errorf("unsupported scan target %T", dest[i])
		}
	}
	return nil
}

type fakeLockRows struct {
	pgx.Rows
	rows []fakeCompactFile
	idx  int
}

func (r *fakeLockRows) Next() bool {
	r.idx++
	return r.idx < len(r.rows)
}

func (r *fakeLockRows) Scan(dest ...any) error {
	row := r.rows[r.idx]
	*(dest[0].(*int64)) = row.id
	*(dest[1].(*int64)) = row.orgID
	*(dest[2].(*int)) = row.rowCount
	return nil
}

func (r *fakeLockRows) Err() error { return nil }
func (r *fakeLockRows) Close()     {}

type fakeCovRow struct {
	fileID  int64
	covered []byte
}

type fakeCovRows struct {
	pgx.Rows
	rows []fakeCovRow
	idx  int
}

func (r *fakeCovRows) Next() bool {
	r.idx++
	return r.idx < len(r.rows)
}

func (r *fakeCovRows) Scan(dest ...any) error {
	row := r.rows[r.idx]
	*(dest[0].(*int64)) = row.fileID
	*(dest[1].(*[]byte)) = row.covered
	return nil
}

func (r *fakeCovRows) Err() error { return nil }
func (r *fakeCovRows) Close()     {}

func TestCompactCoverageMultiFileSkipsUnchangedAndPreservesOrdering(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("all_unchanged_skips_exec", func(t *testing.T) {
		t.Parallel()
		tx := &fakeCompactCoverageTx{
			files: map[int64]fakeCompactFile{
				10: {id: 10, orgID: 1, rowCount: 10, previous: []byte{0x07, 0x03}},
				20: {id: 20, orgID: 1, rowCount: 8, previous: []byte{0x0f}},
				30: {id: 30, orgID: 1, rowCount: 12, previous: []byte{0xff, 0x0f}},
				40: {id: 40, orgID: 1, rowCount: 5, previous: []byte{0x1f}},
			},
		}
		fileIDs := []int64{10, 20, 30, 40}
		byFile := map[int64][]byte{
			10: {0x05, 0x01},
			20: {0x03},
			30: {0xaa, 0x05},
			40: {0x11},
		}
		inserted, err := mergeMultiFileCompactCoverage(ctx, tx, fileIDs, "gen-1", byFile)
		if err != nil {
			t.Fatalf("mergeMultiFileCompactCoverage err = %v", err)
		}
		if inserted != 0 {
			t.Fatalf("inserted = %d, want 0", inserted)
		}
		if tx.lockQueries != 1 || !slices.Equal(tx.lockOrder, fileIDs) {
			t.Fatalf("lock queries=%d order=%v, want 1 with %v", tx.lockQueries, tx.lockOrder, fileIDs)
		}
		if tx.loadQueries != 1 {
			t.Fatalf("load queries = %d, want 1", tx.loadQueries)
		}
		if len(tx.execCalls) != 0 {
			t.Fatalf("expected tx.Exec to be skipped when all files are unchanged, got %d exec calls", len(tx.execCalls))
		}
	})

	t.Run("mixed_skips_only_unchanged", func(t *testing.T) {
		t.Parallel()
		tx := &fakeCompactCoverageTx{
			files: map[int64]fakeCompactFile{
				10: {id: 10, orgID: 7, rowCount: 8, previous: []byte{0x03}},
				20: {id: 20, orgID: 7, rowCount: 8, previous: []byte{0x01}},
				30: {id: 30, orgID: 7, rowCount: 8, previous: nil},
				40: {id: 40, orgID: 7, rowCount: 8, previous: []byte{0x0f}},
				50: {id: 50, orgID: 7, rowCount: 10, previous: nil},
			},
		}
		fileIDs := []int64{10, 20, 30, 40, 50}
		byFile := map[int64][]byte{
			10: {0x01},       // unchanged (delta=0, len(prev)>0) -> skipped
			20: {0x05},       // changed (delta=1) -> upserted with 0x05
			30: {0x00},       // brand new row (delta=0, len(prev)==0) -> upserted with 0x00
			40: {0x0f},       // unchanged (delta=0, len(prev)>0) -> skipped
			50: {0x07, 0x02}, // brand new row (delta=4, rows=10) -> upserted with {0x07, 0x02}
		}
		inserted, err := mergeMultiFileCompactCoverage(ctx, tx, fileIDs, "gen-2", byFile)
		if err != nil {
			t.Fatalf("mergeMultiFileCompactCoverage err = %v", err)
		}
		if inserted != 5 {
			t.Fatalf("inserted = %d, want 5", inserted)
		}
		if !slices.Equal(tx.lockOrder, fileIDs) {
			t.Fatalf("lockOrder = %v, want %v", tx.lockOrder, fileIDs)
		}
		if len(tx.execCalls) != 1 {
			t.Fatalf("execCalls = %d, want 1", len(tx.execCalls))
		}
		got := tx.execCalls[0]
		if got.generationID != "gen-2" {
			t.Fatalf("generationID = %q, want gen-2", got.generationID)
		}
		if !slices.Equal(got.orgIDs, []int64{7, 7, 7}) || !slices.Equal(got.fileIDs, []int64{20, 30, 50}) {
			t.Fatalf("upserted orgs=%v files=%v, want [7 7 7] [20 30 50]", got.orgIDs, got.fileIDs)
		}
		wantMasks := [][]byte{{0x05}, {0x00}, {0x07, 0x02}}
		if len(got.masks) != len(wantMasks) {
			t.Fatalf("masks len = %d, want %d", len(got.masks), len(wantMasks))
		}
		for i := range wantMasks {
			if !bytes.Equal(got.masks[i], wantMasks[i]) {
				t.Fatalf("mask[%d] = %x, want %x", i, got.masks[i], wantMasks[i])
			}
		}
	})

	t.Run("conflict_aborts_before_exec", func(t *testing.T) {
		t.Parallel()
		tx := &fakeCompactCoverageTx{
			files: map[int64]fakeCompactFile{
				10: {id: 10, orgID: 1, rowCount: 8, previous: []byte{0x01}},
				20: {id: 20, orgID: 1, rowCount: 10, previous: []byte{0x01}}, // length 1 != (10+7)/8 = 2
			},
		}
		fileIDs := []int64{10, 20}
		byFile := map[int64][]byte{
			10: {0x03},
			20: {0x01, 0x00},
		}
		if _, err := mergeMultiFileCompactCoverage(ctx, tx, fileIDs, "gen-1", byFile); !errors.Is(err, content.ErrConflict) {
			t.Fatalf("err = %v, want content.ErrConflict", err)
		}
		if len(tx.execCalls) != 0 {
			t.Fatalf("expected 0 exec calls on conflict, got %d", len(tx.execCalls))
		}
	})

	t.Run("paired_batch_upsert_row_reduction", func(t *testing.T) {
		t.Parallel()
		const batchSize = 64
		files := make(map[int64]fakeCompactFile, batchSize)
		fileIDs := make([]int64, batchSize)
		byFileReplay := make(map[int64][]byte, batchSize)
		byFilePartial := make(map[int64][]byte, batchSize)
		for i := range batchSize {
			id := int64(100 + i)
			fileIDs[i] = id
			files[id] = fakeCompactFile{id: id, orgID: 1, rowCount: 10, previous: []byte{0x0f, 0x01}}
			byFileReplay[id] = []byte{0x0f, 0x01}
			if i < 4 {
				byFilePartial[id] = []byte{0x1f, 0x03}
			} else {
				byFilePartial[id] = []byte{0x0f, 0x01}
			}
		}

		replayTx := &fakeCompactCoverageTx{files: files}
		if delta, err := mergeMultiFileCompactCoverage(ctx, replayTx, fileIDs, "gen-replay", byFileReplay); err != nil || delta != 0 {
			t.Fatalf("replay merge: delta=%d err=%v, want 0 nil", delta, err)
		}
		if len(replayTx.execCalls) != 0 {
			t.Fatalf("64-file replay exec calls = %d, want 0 (down from 1 with 64 rows)", len(replayTx.execCalls))
		}

		partialTx := &fakeCompactCoverageTx{files: files}
		if delta, err := mergeMultiFileCompactCoverage(ctx, partialTx, fileIDs, "gen-partial", byFilePartial); err != nil || delta != 8 {
			t.Fatalf("partial merge: delta=%d err=%v, want 8 nil", delta, err)
		}
		if len(partialTx.execCalls) != 1 || len(partialTx.execCalls[0].fileIDs) != 4 {
			t.Fatalf("64-file partial merge exec calls=%d rows=%d, want 1 call with 4 rows (down from 64 rows)",
				len(partialTx.execCalls), len(partialTx.execCalls[0].fileIDs))
		}
	})
}

func TestCompactCoverageSingleFileDistinctGuardAndReplaySkip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("fresh_insert", func(t *testing.T) {
		t.Parallel()
		tx := &fakeCompactCoverageTx{
			files: map[int64]fakeCompactFile{
				10: {id: 10, orgID: 3, rowCount: 10, previous: nil},
			},
		}
		delta, err := mergeSingleFileCompactCoverage(ctx, tx, 10, "gen-1", []byte{0x05, 0x02})
		if err != nil || delta != 3 {
			t.Fatalf("delta=%d err=%v, want 3 nil", delta, err)
		}
		if tx.singleLocks != 1 || tx.singleLoads != 1 || len(tx.execCalls) != 1 {
			t.Fatalf("locks=%d loads=%d execs=%d, want 1/1/1", tx.singleLocks, tx.singleLoads, len(tx.execCalls))
		}
		if !bytes.Equal(tx.execCalls[0].singleMask, []byte{0x05, 0x02}) {
			t.Fatalf("singleMask = %x, want 0502", tx.execCalls[0].singleMask)
		}
	})

	t.Run("partial_update", func(t *testing.T) {
		t.Parallel()
		tx := &fakeCompactCoverageTx{
			files: map[int64]fakeCompactFile{
				10: {id: 10, orgID: 3, rowCount: 10, previous: []byte{0x01, 0x00}},
			},
		}
		delta, err := mergeSingleFileCompactCoverage(ctx, tx, 10, "gen-1", []byte{0x03, 0x02})
		if err != nil || delta != 2 {
			t.Fatalf("delta=%d err=%v, want 2 nil", delta, err)
		}
		if len(tx.execCalls) != 1 || !bytes.Equal(tx.execCalls[0].singleMask, []byte{0x03, 0x02}) {
			t.Fatalf("execCalls = %+v, want 1 call with mask 0302", tx.execCalls)
		}
	})

	t.Run("idempotent_replay_skips_exec", func(t *testing.T) {
		t.Parallel()
		tx := &fakeCompactCoverageTx{
			files: map[int64]fakeCompactFile{
				10: {id: 10, orgID: 3, rowCount: 10, previous: []byte{0x03, 0x02}},
			},
		}
		delta, err := mergeSingleFileCompactCoverage(ctx, tx, 10, "gen-1", []byte{0x01, 0x02})
		if err != nil || delta != 0 {
			t.Fatalf("delta=%d err=%v, want 0 nil", delta, err)
		}
		if tx.singleLocks != 1 || tx.singleLoads != 1 || len(tx.execCalls) != 0 {
			t.Fatalf("locks=%d loads=%d execs=%d, want 1/1/0", tx.singleLocks, tx.singleLoads, len(tx.execCalls))
		}
	})

	t.Run("conflict_aborts_before_exec", func(t *testing.T) {
		t.Parallel()
		tx := &fakeCompactCoverageTx{
			files: map[int64]fakeCompactFile{
				10: {id: 10, orgID: 3, rowCount: 10, previous: []byte{0x01}},
			},
		}
		if _, err := mergeSingleFileCompactCoverage(ctx, tx, 10, "gen-1", []byte{0x01, 0x00}); !errors.Is(err, content.ErrConflict) {
			t.Fatalf("err = %v, want content.ErrConflict", err)
		}
		if len(tx.execCalls) != 0 {
			t.Fatalf("expected 0 exec calls on conflict, got %d", len(tx.execCalls))
		}
	})
}

func TestCompactCoverageIdempotentReplayAvoidsDeadTuples(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := MigratedAdapterPool(t, ctx)

	var orgID int64
	if err := pool.QueryRow(ctx, `INSERT INTO storage_organizations(organization) VALUES('compact-cov-replay') RETURNING id`).Scan(&orgID); err != nil {
		t.Fatal(err)
	}
	var spaceID int
	if err := pool.QueryRow(ctx, `INSERT INTO storage_spaces(space_id) VALUES('compact-cov-space') RETURNING id`).Scan(&spaceID); err != nil {
		t.Fatal(err)
	}
	fileIDs := make([]int64, 3)
	for i := range fileIDs {
		err := pool.QueryRow(ctx, `INSERT INTO embedding_files(
 organization_id,version_id,segmentation_id,space_id,corpus_id,recipe,producer,object_key,sha256,byte_length,dimensions,row_count,presence
) VALUES($1,$2,$3,$4,'corpus','recipe','producer',$5,sha256('file'::bytea),128,4,10,$6) RETURNING id`,
			orgID, fmt.Sprintf("ver-%d", i), fmt.Sprintf("seg-%d", i), spaceID, fmt.Sprintf("obj-%d", i), []byte{0xff, 0x03}).Scan(&fileIDs[i])
		if err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(fileIDs)

	const genID = "gen-replay"

	// 1. Single-file fresh insert, partial update, and idempotent replay.
	runTx := func(fn func(tx pgx.Tx) error) {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if err := fn(tx); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}

	runTx(func(tx pgx.Tx) error {
		delta, err := mergeSingleFileCompactCoverage(ctx, tx, fileIDs[0], genID, []byte{0x05, 0x00})
		if err != nil || delta != 2 {
			return fmt.Errorf("single fresh: delta=%d err=%v, want 2 nil", delta, err)
		}
		return nil
	})
	runTx(func(tx pgx.Tx) error {
		delta, err := mergeSingleFileCompactCoverage(ctx, tx, fileIDs[0], genID, []byte{0x05, 0x02})
		if err != nil || delta != 1 {
			return fmt.Errorf("single update: delta=%d err=%v, want 1 nil", delta, err)
		}
		return nil
	})
	runTx(func(tx pgx.Tx) error {
		delta, err := mergeSingleFileCompactCoverage(ctx, tx, fileIDs[0], genID, []byte{0x05, 0x02})
		if err != nil || delta != 0 {
			return fmt.Errorf("single replay: delta=%d err=%v, want 0 nil", delta, err)
		}
		return nil
	})

	// 2. Direct SQL execution of the IS DISTINCT FROM guarded upserts with
	// unchanged coverage must affect 0 rows (preventing dead tuples & WAL).
	tag, err := pool.Exec(ctx, upsertCompactCoverageSingleSQL, fileIDs[0], genID, []byte{0x05, 0x02})
	if err != nil {
		t.Fatal(err)
	}
	if tag.RowsAffected() != 0 {
		t.Fatalf("upsertCompactCoverageSingleSQL identical replay RowsAffected = %d, want 0", tag.RowsAffected())
	}

	// 3. Multi-file fresh + mixed + full replay.
	runTx(func(tx pgx.Tx) error {
		delta, err := mergeMultiFileCompactCoverage(ctx, tx, fileIDs, genID, map[int64][]byte{
			fileIDs[0]: {0x05, 0x02}, // unchanged
			fileIDs[1]: {0x03, 0x01}, // fresh (+3)
			fileIDs[2]: {0x01, 0x00}, // fresh (+1)
		})
		if err != nil || delta != 4 {
			return fmt.Errorf("multi mixed: delta=%d err=%v, want 4 nil", delta, err)
		}
		return nil
	})

	tag, err = pool.Exec(ctx, upsertCompactCoverageBatchSQL,
		[]int64{orgID, orgID, orgID},
		fileIDs,
		genID,
		[][]byte{{0x05, 0x02}, {0x03, 0x01}, {0x01, 0x00}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if tag.RowsAffected() != 0 {
		t.Fatalf("upsertCompactCoverageBatchSQL identical replay RowsAffected = %d, want 0", tag.RowsAffected())
	}

	// Verify stored bitmaps match expected merges.
	wantCovered := map[int64][]byte{
		fileIDs[0]: {0x05, 0x02},
		fileIDs[1]: {0x03, 0x01},
		fileIDs[2]: {0x01, 0x00},
	}
	for id, want := range wantCovered {
		var got []byte
		if err := pool.QueryRow(ctx, `SELECT covered FROM compact_embedding_coverage WHERE organization_id=$1 AND file_id=$2 AND generation_id=$3`, orgID, id, genID).Scan(&got); err != nil {
			t.Fatalf("read file %d: %v", id, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("file %d covered = %x, want %x", id, got, want)
		}
	}

	// 4. Multi-file replay returns 0 delta and preserves stored rows.
	runTx(func(tx pgx.Tx) error {
		delta, err := mergeMultiFileCompactCoverage(ctx, tx, fileIDs, genID, wantCovered)
		if err != nil || delta != 0 {
			return fmt.Errorf("multi full replay: delta=%d err=%v, want 0 nil", delta, err)
		}
		return nil
	})
}

func BenchmarkMergeCoverageBitmap(b *testing.B) {
	cases := []struct {
		name string
		rows int
		mode string
	}{
		{name: "rows=64/fresh", rows: 64, mode: "fresh"},
		{name: "rows=64/merge", rows: 64, mode: "merge"},
		{name: "rows=1021/fresh", rows: 1021, mode: "fresh"},
		{name: "rows=1021/merge", rows: 1021, mode: "merge"},
		{name: "rows=8192/fresh", rows: 8192, mode: "fresh"},
		{name: "rows=8192/merge", rows: 8192, mode: "merge"},
		{name: "rows=65536/fresh", rows: 65536, mode: "fresh"},
		{name: "rows=65536/merge", rows: 65536, mode: "merge"},
	}
	for _, tc := range cases {
		nBytes := (tc.rows + 7) / 8
		mask := make([]byte, nBytes)
		var prev []byte
		if tc.mode == "merge" {
			prev = make([]byte, nBytes)
		}
		for i := range nBytes {
			mask[i] = 0xAA
			if prev != nil {
				prev[i] = 0x55
			}
		}
		if rem := tc.rows % 8; rem != 0 {
			tail := byte((1 << uint(rem)) - 1)
			mask[nBytes-1] &= tail
			if prev != nil {
				prev[nBytes-1] &= tail
			}
		}
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			var total int64
			for b.Loop() {
				merged, delta, err := mergeCoverageBitmap(mask, prev, tc.rows)
				if err != nil {
					b.Fatal(err)
				}
				total += delta + int64(len(merged))
			}
			if total == 0 {
				b.Fatal("unexpected zero work")
			}
		})
	}
}
