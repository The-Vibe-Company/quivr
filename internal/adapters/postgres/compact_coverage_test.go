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
				"WHERE id=ANY($1::bigint[]) AND organization_id=(SELECT id FROM storage_organizations WHERE organization=$2)",
				"ORDER BY id",
				"FOR UPDATE",
			},
		},
		{
			name: "lockCompactCoverageSingleSQL",
			sql:  lockCompactCoverageSingleSQL,
			fragments: []string{
				"FROM embedding_files",
				"WHERE id=$1 AND organization_id=(SELECT id FROM storage_organizations WHERE organization=$2)",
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
	org      string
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
	artifacts    []content.Embedding
	lockOrder    []int64
	lockQueries  int
	loadQueries  int
	singleLocks  int
	singleLoads  int
	batchCalls   int
	batchClosed  int
	execCalls    []capturedCompactUpsert
	queryHistory []string
}

func (tx *fakeCompactCoverageTx) SendBatch(_ context.Context, b *pgx.Batch) pgx.BatchResults {
	tx.batchCalls++
	return &fakeCompactBatchResults{tx: tx, batch: b}
}

type fakeCompactBatchResults struct {
	tx     *fakeCompactCoverageTx
	batch  *pgx.Batch
	idx    int
	closed bool
}

func (br *fakeCompactBatchResults) Exec() (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, fmt.Errorf("unexpected batch Exec")
}

func (br *fakeCompactBatchResults) Query() (pgx.Rows, error) {
	if br.idx >= len(br.batch.QueuedQueries) {
		return nil, fmt.Errorf("batch query index %d out of range", br.idx)
	}
	q := br.batch.QueuedQueries[br.idx]
	br.idx++
	return br.tx.dispatchQuery(q.SQL, q.Arguments)
}

func (br *fakeCompactBatchResults) QueryRow() pgx.Row {
	if br.idx >= len(br.batch.QueuedQueries) {
		return fakeCompactRow{err: fmt.Errorf("batch queryRow index %d out of range", br.idx)}
	}
	q := br.batch.QueuedQueries[br.idx]
	br.idx++
	return br.tx.dispatchQueryRow(q.SQL, q.Arguments)
}

func (br *fakeCompactBatchResults) Close() error {
	if !br.closed {
		br.closed = true
		br.tx.batchClosed++
	}
	return nil
}

func (tx *fakeCompactCoverageTx) dispatchQuery(sql string, args []any) (pgx.Rows, error) {
	tx.queryHistory = append(tx.queryHistory, sql)
	switch sql {
	case validateCompactCoverageSQL, validateCompactCoverageBatchSQL:
		return &fakeValidateRows{artifacts: tx.artifacts, idx: -1}, nil
	case lockCompactCoverageFilesSQL:
		tx.lockQueries++
		ids, ok := args[0].([]int64)
		if !ok {
			return nil, fmt.Errorf("unexpected lock args[0] type %T", args[0])
		}
		org := args[1].(string)
		tx.lockOrder = slices.Clone(ids)
		sorted := slices.Clone(ids)
		slices.Sort(sorted)
		rows := make([]fakeCompactFile, 0, len(sorted))
		for _, id := range sorted {
			if f, exists := tx.files[id]; exists && (f.org == "" || f.org == org) {
				rows = append(rows, f)
			}
		}
		return &fakeLockRows{rows: rows, idx: -1}, nil
	case loadCompactCoverageByFilesSQL:
		tx.loadQueries++
		fileIDs, ok := args[0].([]int64)
		if !ok {
			return nil, fmt.Errorf("unexpected load args[0] type %T", args[0])
		}
		org := args[2].(string)
		var rows []fakeCovRow
		for _, id := range fileIDs {
			if f, exists := tx.files[id]; exists && (f.org == "" || f.org == org) && f.previous != nil {
				rows = append(rows, fakeCovRow{fileID: id, covered: slices.Clone(f.previous)})
			}
		}
		return &fakeCovRows{rows: rows, idx: -1}, nil
	default:
		return nil, fmt.Errorf("unexpected Query SQL: %s", sql)
	}
}

func (tx *fakeCompactCoverageTx) dispatchQueryRow(sql string, args []any) pgx.Row {
	tx.queryHistory = append(tx.queryHistory, sql)
	switch sql {
	case lockCompactCoverageSingleSQL:
		tx.singleLocks++
		fileID := args[0].(int64)
		org := args[1].(string)
		f, exists := tx.files[fileID]
		if !exists || (f.org != "" && f.org != org) {
			return fakeCompactRow{err: pgx.ErrNoRows}
		}
		return fakeCompactRow{vals: []any{f.orgID, f.rowCount}}
	case loadCompactCoverageSingleByFileSQL:
		tx.singleLoads++
		fileID := args[0].(int64)
		org := args[2].(string)
		f, exists := tx.files[fileID]
		if !exists || (f.org != "" && f.org != org) || f.previous == nil {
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

type fakeValidateRows struct {
	pgx.Rows
	artifacts []content.Embedding
	idx       int
}

func (r *fakeValidateRows) Next() bool {
	r.idx++
	return r.idx < len(r.artifacts)
}

func (r *fakeValidateRows) Scan(dest ...any) error {
	e := r.artifacts[r.idx]
	*(dest[0].(*int)) = r.idx + 1
	*(dest[1].(*string)) = e.ID
	*(dest[2].(*string)) = e.Producer
	*(dest[3].(*string)) = e.InputSHA
	return nil
}

func (r *fakeValidateRows) Err() error { return nil }
func (r *fakeValidateRows) Close()     {}

func artifactsForMasks(org string, files map[int64]fakeCompactFile, fileIDs []int64, byFile map[int64][]byte) []content.Embedding {
	var out []content.Embedding
	for _, fid := range fileIDs {
		f := files[fid]
		mask := byFile[fid]
		for ord := range f.rowCount {
			if !content.Present(mask, ord) {
				continue
			}
			segID := fmt.Sprintf("seg-%d-%d", fid, ord)
			inSHA := content.Hash([]byte(segID))
			producer := "plugin:example@1"
			out = append(out, content.Embedding{
				ID:             content.Hash([]byte(fmt.Sprintf("art-%d-%d", fid, ord))),
				Organization:   org,
				VersionID:      fmt.Sprintf("ver-%d", fid),
				SegmentationID: fmt.Sprintf("segmentation-%d", fid),
				SegmentID:      segID,
				SpaceID:        "space-1",
				Producer:       producer,
				InputSHA:       inSHA,
				DerivationID:   content.StableID("embedding-derivation", org, segID, "space-1", inSHA, producer),
				Ordinal:        ord,
				File:           &content.EmbeddingFile{ID: fid, RowCount: f.rowCount},
			})
		}
	}
	return out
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
	const org = "org-compact"
	gen := func(id string) content.Generation { return content.Generation{ID: id, SpaceID: "space-1"} }

	t.Run("all_unchanged_skips_exec", func(t *testing.T) {
		t.Parallel()
		files := map[int64]fakeCompactFile{
			10: {id: 10, org: org, orgID: 1, rowCount: 10, previous: []byte{0x07, 0x03}},
			20: {id: 20, org: org, orgID: 1, rowCount: 8, previous: []byte{0x0f}},
			30: {id: 30, org: org, orgID: 1, rowCount: 12, previous: []byte{0xff, 0x0f}},
			40: {id: 40, org: org, orgID: 1, rowCount: 5, previous: []byte{0x1f}},
		}
		fileIDs := []int64{40, 20, 10, 30}
		byFile := map[int64][]byte{
			10: {0x05, 0x01},
			20: {0x03},
			30: {0xaa, 0x05},
			40: {0x11},
		}
		artifacts := artifactsForMasks(org, files, fileIDs, byFile)
		tx := &fakeCompactCoverageTx{files: files, artifacts: artifacts}
		inserted, err := insertCompactCoverageBatch(ctx, tx, org, gen("gen-1"), artifacts)
		if err != nil {
			t.Fatalf("insertCompactCoverageBatch err = %v", err)
		}
		if inserted != 0 {
			t.Fatalf("inserted = %d, want 0", inserted)
		}
		wantOrder := []int64{10, 20, 30, 40}
		if tx.batchCalls != 1 || tx.batchClosed != 1 || tx.lockQueries != 1 || tx.loadQueries != 1 || !slices.Equal(tx.lockOrder, wantOrder) {
			t.Fatalf("batches=%d/%d locks=%d loads=%d order=%v, want 1/1/1/1 with %v",
				tx.batchCalls, tx.batchClosed, tx.lockQueries, tx.loadQueries, tx.lockOrder, wantOrder)
		}
		if len(tx.execCalls) != 0 {
			t.Fatalf("expected tx.Exec to be skipped when all files are unchanged, got %d exec calls", len(tx.execCalls))
		}
	})

	t.Run("mixed_skips_only_unchanged", func(t *testing.T) {
		t.Parallel()
		files := map[int64]fakeCompactFile{
			10: {id: 10, org: org, orgID: 7, rowCount: 8, previous: []byte{0x03}},
			20: {id: 20, org: org, orgID: 7, rowCount: 8, previous: []byte{0x01}},
			30: {id: 30, org: org, orgID: 7, rowCount: 8, previous: nil},
			40: {id: 40, org: org, orgID: 7, rowCount: 8, previous: []byte{0x0f}},
			50: {id: 50, org: org, orgID: 7, rowCount: 10, previous: nil},
		}
		fileIDs := []int64{10, 20, 30, 40, 50}
		byFile := map[int64][]byte{
			10: {0x01},       // unchanged (delta=0, len(prev)>0) -> skipped
			20: {0x05},       // changed (delta=1) -> upserted with 0x05
			30: {0x02},       // brand new row (delta=1, len(prev)==0) -> upserted with 0x02
			40: {0x0f},       // unchanged (delta=0, len(prev)>0) -> skipped
			50: {0x07, 0x02}, // brand new row (delta=4, rows=10) -> upserted with {0x07, 0x02}
		}
		artifacts := artifactsForMasks(org, files, fileIDs, byFile)
		tx := &fakeCompactCoverageTx{files: files, artifacts: artifacts}
		inserted, err := insertCompactCoverageBatch(ctx, tx, org, gen("gen-2"), artifacts)
		if err != nil {
			t.Fatalf("insertCompactCoverageBatch err = %v", err)
		}
		if inserted != 6 {
			t.Fatalf("inserted = %d, want 6", inserted)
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
		wantMasks := [][]byte{{0x05}, {0x02}, {0x07, 0x02}}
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
		files := map[int64]fakeCompactFile{
			10: {id: 10, org: org, orgID: 1, rowCount: 8, previous: []byte{0x01}},
			20: {id: 20, org: org, orgID: 1, rowCount: 10, previous: []byte{0x01}}, // length 1 != (10+7)/8 = 2
		}
		fileIDs := []int64{10, 20}
		byFile := map[int64][]byte{
			10: {0x03},
			20: {0x01, 0x00},
		}
		artifacts := artifactsForMasks(org, files, fileIDs, byFile)
		tx := &fakeCompactCoverageTx{files: files, artifacts: artifacts}
		if _, err := insertCompactCoverageBatch(ctx, tx, org, gen("gen-1"), artifacts); !errors.Is(err, content.ErrConflict) {
			t.Fatalf("err = %v, want content.ErrConflict", err)
		}
		if tx.batchClosed != 1 || len(tx.execCalls) != 0 {
			t.Fatalf("batchClosed=%d execs=%d, want 1 and 0", tx.batchClosed, len(tx.execCalls))
		}
	})

	t.Run("cross_org_file_rejected_by_org_scoped_lock", func(t *testing.T) {
		t.Parallel()
		files := map[int64]fakeCompactFile{
			10: {id: 10, org: org, orgID: 1, rowCount: 8},
			20: {id: 20, org: "other-org", orgID: 2, rowCount: 8},
		}
		fileIDs := []int64{10, 20}
		byFile := map[int64][]byte{10: {0x01}, 20: {0x01}}
		artifacts := artifactsForMasks(org, files, fileIDs, byFile)
		tx := &fakeCompactCoverageTx{files: files, artifacts: artifacts}
		if _, err := insertCompactCoverageBatch(ctx, tx, org, gen("gen-1"), artifacts); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("err = %v, want pgx.ErrNoRows", err)
		}
		if tx.batchClosed != 1 || len(tx.execCalls) != 0 {
			t.Fatalf("batchClosed=%d execs=%d, want 1 and 0", tx.batchClosed, len(tx.execCalls))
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
			files[id] = fakeCompactFile{id: id, org: org, orgID: 1, rowCount: 10, previous: []byte{0x0f, 0x01}}
			byFileReplay[id] = []byte{0x0f, 0x01}
			if i < 4 {
				byFilePartial[id] = []byte{0x1f, 0x03}
			} else {
				byFilePartial[id] = []byte{0x0f, 0x01}
			}
		}

		replayArtifacts := artifactsForMasks(org, files, fileIDs, byFileReplay)
		replayTx := &fakeCompactCoverageTx{files: files, artifacts: replayArtifacts}
		if delta, err := insertCompactCoverageBatch(ctx, replayTx, org, gen("gen-replay"), replayArtifacts); err != nil || delta != 0 {
			t.Fatalf("replay merge: delta=%d err=%v, want 0 nil", delta, err)
		}
		if len(replayTx.execCalls) != 0 {
			t.Fatalf("64-file replay exec calls = %d, want 0 (down from 1 with 64 rows)", len(replayTx.execCalls))
		}

		partialArtifacts := artifactsForMasks(org, files, fileIDs, byFilePartial)
		partialTx := &fakeCompactCoverageTx{files: files, artifacts: partialArtifacts}
		if delta, err := insertCompactCoverageBatch(ctx, partialTx, org, gen("gen-partial"), partialArtifacts); err != nil || delta != 8 {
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
	const org = "org-compact"
	g := content.Generation{ID: "gen-1", SpaceID: "space-1"}
	seg := content.Segmentation{ID: "segmentation-10", VersionID: "ver-10"}

	t.Run("fresh_insert", func(t *testing.T) {
		t.Parallel()
		files := map[int64]fakeCompactFile{
			10: {id: 10, org: org, orgID: 3, rowCount: 10, previous: nil},
		}
		artifacts := artifactsForMasks(org, files, []int64{10}, map[int64][]byte{10: {0x05, 0x02}})
		tx := &fakeCompactCoverageTx{files: files, artifacts: artifacts}
		delta, err := insertCompactCoverage(ctx, tx, org, seg, g, artifacts)
		if err != nil || delta != 3 {
			t.Fatalf("delta=%d err=%v, want 3 nil", delta, err)
		}
		if tx.batchCalls != 1 || tx.batchClosed != 1 || tx.singleLocks != 1 || tx.singleLoads != 1 || len(tx.execCalls) != 1 {
			t.Fatalf("batches=%d/%d locks=%d loads=%d execs=%d, want 1/1/1/1/1",
				tx.batchCalls, tx.batchClosed, tx.singleLocks, tx.singleLoads, len(tx.execCalls))
		}
		if !bytes.Equal(tx.execCalls[0].singleMask, []byte{0x05, 0x02}) {
			t.Fatalf("singleMask = %x, want 0502", tx.execCalls[0].singleMask)
		}
	})

	t.Run("partial_update", func(t *testing.T) {
		t.Parallel()
		files := map[int64]fakeCompactFile{
			10: {id: 10, org: org, orgID: 3, rowCount: 10, previous: []byte{0x01, 0x00}},
		}
		artifacts := artifactsForMasks(org, files, []int64{10}, map[int64][]byte{10: {0x03, 0x02}})
		tx := &fakeCompactCoverageTx{files: files, artifacts: artifacts}
		delta, err := insertCompactCoverage(ctx, tx, org, seg, g, artifacts)
		if err != nil || delta != 2 {
			t.Fatalf("delta=%d err=%v, want 2 nil", delta, err)
		}
		if len(tx.execCalls) != 1 || !bytes.Equal(tx.execCalls[0].singleMask, []byte{0x03, 0x02}) {
			t.Fatalf("execCalls = %+v, want 1 call with mask 0302", tx.execCalls)
		}
	})

	t.Run("idempotent_replay_skips_exec", func(t *testing.T) {
		t.Parallel()
		files := map[int64]fakeCompactFile{
			10: {id: 10, org: org, orgID: 3, rowCount: 10, previous: []byte{0x03, 0x02}},
		}
		artifacts := artifactsForMasks(org, files, []int64{10}, map[int64][]byte{10: {0x01, 0x02}})
		tx := &fakeCompactCoverageTx{files: files, artifacts: artifacts}
		delta, err := insertCompactCoverage(ctx, tx, org, seg, g, artifacts)
		if err != nil || delta != 0 {
			t.Fatalf("delta=%d err=%v, want 0 nil", delta, err)
		}
		if tx.singleLocks != 1 || tx.singleLoads != 1 || len(tx.execCalls) != 0 {
			t.Fatalf("locks=%d loads=%d execs=%d, want 1/1/0", tx.singleLocks, tx.singleLoads, len(tx.execCalls))
		}
	})

	t.Run("conflict_aborts_before_exec", func(t *testing.T) {
		t.Parallel()
		files := map[int64]fakeCompactFile{
			10: {id: 10, org: org, orgID: 3, rowCount: 10, previous: []byte{0x01}},
		}
		artifacts := artifactsForMasks(org, files, []int64{10}, map[int64][]byte{10: {0x01, 0x00}})
		tx := &fakeCompactCoverageTx{files: files, artifacts: artifacts}
		if _, err := insertCompactCoverage(ctx, tx, org, seg, g, artifacts); !errors.Is(err, content.ErrConflict) {
			t.Fatalf("err = %v, want content.ErrConflict", err)
		}
		if tx.batchClosed != 1 || len(tx.execCalls) != 0 {
			t.Fatalf("batchClosed=%d execs=%d, want 1 and 0", tx.batchClosed, len(tx.execCalls))
		}
	})
}

func TestCompactCoverageIdempotentReplayAvoidsDeadTuples(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := MigratedAdapterPool(t, ctx)

	const org = "compact-cov-replay"
	const corpusID = "corpus"
	space := content.VectorSpace{ID: "compact-cov-space", Dimensions: 4, Manifest: []byte(`{"id":"compact-cov-space","dimensions":4}`)}
	if _, err := pool.Exec(ctx, `INSERT INTO vector_spaces(id,owner_plugin_id,manifest) VALUES($1,'plugin:example',$2) ON CONFLICT DO NOTHING`, space.ID, space.Manifest); err != nil {
		t.Fatal(err)
	}
	proj := ProjectionStore{Pool: pool}
	emb := EmbeddingStore{Pool: pool}

	segs := make([]content.Segmentation, 3)
	storedArtifacts := make([][]content.Embedding, 3)
	fileIDs := make([]int64, 3)
	for i := range 3 {
		vid := fmt.Sprintf("ver-%d", i)
		seedSegmentWriteVersion(t, ctx, pool, org, corpusID, fmt.Sprintf("rec-%d", i), vid)
		segs[i] = buildTestSegmentation(org, vid, "recipe", 10)
		if err := proj.SaveSegmentation(ctx, org, segs[i]); err != nil {
			t.Fatal(err)
		}
		f, arts := buildTestEmbeddings(org, corpusID, segs[i], space, "producer")
		saved, err := emb.SaveEmbeddingGroup(ctx, f, space, arts, "")
		if err != nil || !saved {
			t.Fatalf("SaveEmbeddingGroup %d: saved=%v err=%v", i, saved, err)
		}
		gotFile, gotArts, err := emb.EmbeddingGroup(ctx, org, segs[i].ID, space.ID)
		if err != nil || len(gotArts) != 10 {
			t.Fatalf("EmbeddingGroup %d: len=%d err=%v", i, len(gotArts), err)
		}
		storedArtifacts[i] = gotArts
		fileIDs[i] = gotFile.ID
	}

	var orgID int64
	if err := pool.QueryRow(ctx, `SELECT id FROM storage_organizations WHERE organization=$1`, org).Scan(&orgID); err != nil {
		t.Fatal(err)
	}

	const genID = "gen-replay"
	g := content.Generation{ID: genID, SpaceID: space.ID, Spaces: []content.GenerationSpace{{ID: space.ID}}, SpacesProjected: true}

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

	pick := func(all []content.Embedding, ords ...int) []content.Embedding {
		out := make([]content.Embedding, len(ords))
		for i, o := range ords {
			out[i] = all[o]
		}
		return out
	}

	// 1. Single-file fresh insert (ordinals 0, 2 -> 0x05, 0x00), partial update (+ordinal 9 -> 0x05, 0x02), and replay.
	runTx(func(tx pgx.Tx) error {
		delta, err := insertCompactCoverage(ctx, tx, org, segs[0], g, pick(storedArtifacts[0], 0, 2))
		if err != nil || delta != 2 {
			return fmt.Errorf("single fresh: delta=%d err=%v, want 2 nil", delta, err)
		}
		return nil
	})
	runTx(func(tx pgx.Tx) error {
		delta, err := insertCompactCoverage(ctx, tx, org, segs[0], g, pick(storedArtifacts[0], 0, 2, 9))
		if err != nil || delta != 1 {
			return fmt.Errorf("single update: delta=%d err=%v, want 1 nil", delta, err)
		}
		return nil
	})
	runTx(func(tx pgx.Tx) error {
		delta, err := insertCompactCoverage(ctx, tx, org, segs[0], g, pick(storedArtifacts[0], 0, 2, 9))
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
	mixed := append(append(pick(storedArtifacts[0], 0, 2, 9), pick(storedArtifacts[1], 0, 1, 8)...), pick(storedArtifacts[2], 0)...)
	runTx(func(tx pgx.Tx) error {
		delta, err := insertCompactCoverageBatch(ctx, tx, org, g, mixed)
		if err != nil || delta != 4 {
			return fmt.Errorf("multi mixed: delta=%d err=%v, want 4 nil", delta, err)
		}
		return nil
	})

	sortedIDs := slices.Clone(fileIDs)
	slices.Sort(sortedIDs)
	wantCovered := map[int64][]byte{
		fileIDs[0]: {0x05, 0x02},
		fileIDs[1]: {0x03, 0x01},
		fileIDs[2]: {0x01, 0x00},
	}
	sortedMasks := make([][]byte, len(sortedIDs))
	for i, id := range sortedIDs {
		sortedMasks[i] = wantCovered[id]
	}
	tag, err = pool.Exec(ctx, upsertCompactCoverageBatchSQL,
		[]int64{orgID, orgID, orgID},
		sortedIDs,
		genID,
		sortedMasks,
	)
	if err != nil {
		t.Fatal(err)
	}
	if tag.RowsAffected() != 0 {
		t.Fatalf("upsertCompactCoverageBatchSQL identical replay RowsAffected = %d, want 0", tag.RowsAffected())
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
		delta, err := insertCompactCoverageBatch(ctx, tx, org, g, mixed)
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
