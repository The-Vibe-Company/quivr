package postgres

import (
	"context"
	"math/bits"
	"slices"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/jackc/pgx/v5"
)

func compactCoverageValidationSQL(unnestClause, orgJoin, fileJoin string) string {
	return `SELECT req.ord,
 encode(e.artifact_sha256,'hex'),
 f.producer,
 coalesce(sg.derivation->>'model_input_sha256','')
` + unnestClause + `
` + orgJoin + `
JOIN storage_segments k ON k.organization_id=o.id AND k.segment_id=req.segment_id
JOIN storage_spaces sp ON sp.space_id=req.space_id
JOIN compact_embeddings e ON e.organization_id=o.id AND e.file_id=req.file_id AND e.ordinal=req.ordinal AND e.segment_id=k.id AND e.space_id=sp.id
` + fileJoin + `
JOIN segments sg ON (sg.organization,sg.id)=(o.organization,k.segment_id)
ORDER BY req.ord`
}

// validateCompactCoverageSQL checks every artifact's stored identity for one
// Segmentation in one unnest statement while preserving caller ordinality so
// missing rows report pgx.ErrNoRows and mismatches report content.ErrConflict
// in deterministic order.
var validateCompactCoverageSQL = compactCoverageValidationSQL(
	`FROM unnest($1::bigint[],$2::integer[],$3::text[],$4::text[])
 WITH ORDINALITY AS req(file_id,ordinal,segment_id,space_id,ord)`,
	`JOIN storage_organizations o ON o.organization=$5`,
	`JOIN embedding_files f ON f.id=e.file_id AND f.version_id=$6 AND f.segmentation_id=$7`,
)

// validateCompactCoverageBatchSQL shares the exact validation joins of
// validateCompactCoverageSQL across multiple Versions and Segmentations.
var validateCompactCoverageBatchSQL = compactCoverageValidationSQL(
	`FROM unnest($1::bigint[],$2::integer[],$3::text[],$4::text[],$5::text[],$6::text[])
 WITH ORDINALITY AS req(file_id,ordinal,segment_id,space_id,version_id,segmentation_id,ord)`,
	`JOIN storage_organizations o ON o.organization=$7`,
	`JOIN embedding_files f ON f.id=e.file_id AND f.version_id=req.version_id AND f.segmentation_id=req.segmentation_id`,
)

const lockCompactCoverageFilesSQL = `SELECT id,organization_id,row_count
FROM embedding_files
WHERE id=ANY($1::bigint[])
ORDER BY id
FOR UPDATE`

const loadCompactCoverageBatchSQL = `SELECT c.file_id,c.covered
FROM unnest($1::bigint[],$2::bigint[]) AS req(organization_id,file_id)
JOIN compact_embedding_coverage c ON c.organization_id=req.organization_id AND c.file_id=req.file_id AND c.generation_id=$3`

const upsertCompactCoverageBatchSQL = `INSERT INTO compact_embedding_coverage(organization_id,file_id,generation_id,covered)
SELECT x.organization_id,x.file_id,$3,x.covered
FROM unnest($1::bigint[],$2::bigint[],$4::bytea[]) AS x(organization_id,file_id,covered)
ORDER BY x.organization_id,x.file_id
ON CONFLICT(organization_id,file_id,generation_id) DO UPDATE SET covered=EXCLUDED.covered
WHERE compact_embedding_coverage.covered IS DISTINCT FROM EXCLUDED.covered`

const upsertCompactCoverageSingleSQL = `INSERT INTO compact_embedding_coverage(organization_id,file_id,generation_id,covered)
 SELECT organization_id,id,$2,$3 FROM embedding_files WHERE id=$1
 ON CONFLICT(organization_id,file_id,generation_id) DO UPDATE SET covered=EXCLUDED.covered
 WHERE compact_embedding_coverage.covered IS DISTINCT FROM EXCLUDED.covered`

type compactCoverageBatch struct {
	FileIDs         []int64
	Ordinals        []int
	SegmentIDs      []string
	SpaceIDs        []string
	VersionIDs      []string
	SegmentationIDs []string
	ByFile          map[int64][]byte
	SortedFileIDs   []int64
}

func prepareCompactCoverageBatch(org string, seg content.Segmentation, g content.Generation, artifacts []content.Embedding) (compactCoverageBatch, error) {
	return prepareCompactCoverage(org, &seg, g, artifacts)
}

func prepareCompactCoverage(org string, seg *content.Segmentation, g content.Generation, artifacts []content.Embedding) (compactCoverageBatch, error) {
	n := len(artifacts)
	batch := compactCoverageBatch{
		FileIDs:         make([]int64, n),
		Ordinals:        make([]int, n),
		SegmentIDs:      make([]string, n),
		SpaceIDs:        make([]string, n),
		VersionIDs:      make([]string, n),
		SegmentationIDs: make([]string, n),
		ByFile:          make(map[int64][]byte),
	}
	rowCounts := make(map[int64]int)
	for i, e := range artifacts {
		if e.File == nil || e.File.ID == 0 || e.Organization != org || !g.Carries(e.SpaceID) || e.Ordinal < 0 || e.Ordinal >= e.File.RowCount {
			return compactCoverageBatch{}, content.ErrInvalid
		}
		if seg != nil {
			if e.VersionID != seg.VersionID || e.SegmentationID != seg.ID {
				return compactCoverageBatch{}, content.ErrInvalid
			}
		} else if e.VersionID == "" || e.SegmentationID == "" {
			return compactCoverageBatch{}, content.ErrInvalid
		}
		if prev, ok := rowCounts[e.File.ID]; ok && prev != e.File.RowCount {
			return compactCoverageBatch{}, content.ErrInvalid
		}
		rowCounts[e.File.ID] = e.File.RowCount
		mask := batch.ByFile[e.File.ID]
		if mask == nil {
			mask = make([]byte, (e.File.RowCount+7)/8)
			batch.ByFile[e.File.ID] = mask
		}
		content.MarkPresent(mask, e.Ordinal)
		batch.FileIDs[i] = e.File.ID
		batch.Ordinals[i] = e.Ordinal
		batch.SegmentIDs[i] = e.SegmentID
		batch.SpaceIDs[i] = e.SpaceID
		batch.VersionIDs[i] = e.VersionID
		batch.SegmentationIDs[i] = e.SegmentationID
	}
	batch.SortedFileIDs = sortedFileIDs(batch.ByFile)
	return batch, nil
}

// insertCompactCoverage validates the fixed-width tuple at the file/ordinal
// index and merges generation coverage once per file. Its caller owns the
// pre-journal savepoint and final routing/currentness fence.
func insertCompactCoverage(ctx context.Context, tx pgx.Tx, org string, seg content.Segmentation, g content.Generation, artifacts []content.Embedding) (int64, error) {
	return insertCompactCoverageArtifacts(ctx, tx, org, &seg, g, artifacts)
}

// insertCompactCoverageBatch validates and merges generation coverage across
// multiple Versions and Segmentations in one batched pass, sharing all
// validation, mask-building and merge rules with insertCompactCoverage.
func insertCompactCoverageBatch(ctx context.Context, tx pgx.Tx, org string, g content.Generation, artifacts []content.Embedding) (int64, error) {
	return insertCompactCoverageArtifacts(ctx, tx, org, nil, g, artifacts)
}

func insertCompactCoverageArtifacts(ctx context.Context, tx pgx.Tx, org string, seg *content.Segmentation, g content.Generation, artifacts []content.Embedding) (int64, error) {
	if len(artifacts) == 0 {
		return 0, nil
	}
	batch, err := prepareCompactCoverage(org, seg, g, artifacts)
	if err != nil {
		return 0, err
	}
	var rows pgx.Rows
	if seg != nil {
		rows, err = tx.Query(ctx, validateCompactCoverageSQL, batch.FileIDs, batch.Ordinals, batch.SegmentIDs, batch.SpaceIDs, org, seg.VersionID, seg.ID)
	} else {
		rows, err = tx.Query(ctx, validateCompactCoverageBatchSQL, batch.FileIDs, batch.Ordinals, batch.SegmentIDs, batch.SpaceIDs, batch.VersionIDs, batch.SegmentationIDs, org)
	}
	if err != nil {
		return 0, err
	}
	expectedOrd := 1
	for rows.Next() {
		var ord int
		var id, producer, inputSHA string
		if err = rows.Scan(&ord, &id, &producer, &inputSHA); err != nil {
			rows.Close()
			return 0, err
		}
		if ord != expectedOrd {
			rows.Close()
			return 0, pgx.ErrNoRows
		}
		e := artifacts[ord-1]
		if id != e.ID || producer != e.Producer || inputSHA != e.InputSHA || e.DerivationID != content.StableID("embedding-derivation", org, e.SegmentID, e.SpaceID, inputSHA, producer) {
			rows.Close()
			return 0, content.ErrConflict
		}
		expectedOrd++
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()
	if expectedOrd != len(artifacts)+1 {
		return 0, pgx.ErrNoRows
	}
	if len(batch.SortedFileIDs) == 1 {
		return mergeSingleFileCompactCoverage(ctx, tx, batch.SortedFileIDs[0], g.ID, batch.ByFile[batch.SortedFileIDs[0]])
	}
	return mergeMultiFileCompactCoverage(ctx, tx, batch.SortedFileIDs, g.ID, batch.ByFile)
}

func mergeSingleFileCompactCoverage(ctx context.Context, tx pgx.Tx, fileID int64, generationID string, mask []byte) (int64, error) {
	// Serialize per-file bitmap updates before reading the old mask, so
	// counter deltas also remain correct under concurrent backfills.
	var rows int
	var organizationID int64
	if err := tx.QueryRow(ctx, `SELECT organization_id,row_count FROM embedding_files WHERE id=$1 FOR UPDATE`, fileID).Scan(&organizationID, &rows); err != nil {
		return 0, err
	}
	if len(mask) != (rows+7)/8 {
		return 0, content.ErrInvalid
	}
	var previous []byte
	err := tx.QueryRow(ctx, `SELECT covered FROM compact_embedding_coverage WHERE organization_id=$1 AND file_id=$2 AND generation_id=$3`, organizationID, fileID, generationID).Scan(&previous)
	if err != nil && err != pgx.ErrNoRows {
		return 0, err
	}
	merged, inserted, err := mergeCoverageBitmap(mask, previous, rows)
	if err != nil {
		return 0, err
	}
	if inserted == 0 && len(previous) > 0 {
		return 0, nil
	}
	_, err = tx.Exec(ctx, upsertCompactCoverageSingleSQL, fileID, generationID, merged)
	if err != nil {
		return 0, err
	}
	return inserted, nil
}

func mergeMultiFileCompactCoverage(ctx context.Context, tx pgx.Tx, fileIDs []int64, generationID string, byFile map[int64][]byte) (int64, error) {
	// Lock every touched embedding_files row in ascending ID order before
	// reading compact_embedding_coverage in a fresh READ COMMITTED snapshot.
	lockRows, err := tx.Query(ctx, lockCompactCoverageFilesSQL, fileIDs)
	if err != nil {
		return 0, err
	}
	orgIDs := make([]int64, 0, len(fileIDs))
	rowCounts := make([]int, 0, len(fileIDs))
	idx := 0
	for lockRows.Next() {
		var id, organizationID int64
		var rows int
		if err = lockRows.Scan(&id, &organizationID, &rows); err != nil {
			lockRows.Close()
			return 0, err
		}
		if idx >= len(fileIDs) || id != fileIDs[idx] {
			lockRows.Close()
			return 0, pgx.ErrNoRows
		}
		if len(byFile[id]) != (rows+7)/8 {
			lockRows.Close()
			return 0, content.ErrInvalid
		}
		orgIDs = append(orgIDs, organizationID)
		rowCounts = append(rowCounts, rows)
		idx++
	}
	if err = lockRows.Err(); err != nil {
		lockRows.Close()
		return 0, err
	}
	lockRows.Close()
	if idx != len(fileIDs) {
		return 0, pgx.ErrNoRows
	}

	covRows, err := tx.Query(ctx, loadCompactCoverageBatchSQL, orgIDs, fileIDs, generationID)
	if err != nil {
		return 0, err
	}
	prevByFile := make(map[int64][]byte, len(fileIDs))
	for covRows.Next() {
		var fileID int64
		var covered []byte
		if err = covRows.Scan(&fileID, &covered); err != nil {
			covRows.Close()
			return 0, err
		}
		prevByFile[fileID] = covered
	}
	if err = covRows.Err(); err != nil {
		covRows.Close()
		return 0, err
	}
	covRows.Close()

	var inserted int64
	upsertOrgIDs := make([]int64, 0, len(fileIDs))
	upsertFileIDs := make([]int64, 0, len(fileIDs))
	mergedMasks := make([][]byte, 0, len(fileIDs))
	for i, fileID := range fileIDs {
		prev := prevByFile[fileID]
		merged, delta, err := mergeCoverageBitmap(byFile[fileID], prev, rowCounts[i])
		if err != nil {
			return 0, err
		}
		inserted += delta
		if delta == 0 && len(prev) > 0 {
			continue
		}
		upsertOrgIDs = append(upsertOrgIDs, orgIDs[i])
		upsertFileIDs = append(upsertFileIDs, fileID)
		mergedMasks = append(mergedMasks, merged)
	}
	if len(upsertFileIDs) == 0 {
		return inserted, nil
	}
	if _, err = tx.Exec(ctx, upsertCompactCoverageBatchSQL, upsertOrgIDs, upsertFileIDs, generationID, mergedMasks); err != nil {
		return 0, err
	}
	return inserted, nil
}

func mergeCoverageBitmap(mask, previous []byte, rows int) ([]byte, int64, error) {
	if len(previous) != 0 && len(previous) != len(mask) {
		return nil, 0, content.ErrConflict
	}
	merged := make([]byte, len(mask))
	var inserted int64
	limit := len(mask)
	fullBytes := 0
	var tailMask byte
	if rows > 0 {
		fullBytes = min(rows/8, limit)
		if rem := rows % 8; rem != 0 && fullBytes < limit {
			tailMask = byte((1 << uint(rem)) - 1)
		}
	}
	if len(previous) == 0 {
		copy(merged, mask)
		for _, m := range mask[:fullBytes] {
			inserted += int64(bits.OnesCount8(m))
		}
		if tailMask != 0 {
			inserted += int64(bits.OnesCount8(mask[fullBytes] & tailMask))
		}
		return merged, inserted, nil
	}
	prevHead := previous[:fullBytes]
	mergedHead := merged[:fullBytes]
	for i, m := range mask[:fullBytes] {
		prev := prevHead[i]
		mergedHead[i] = m | prev
		inserted += int64(bits.OnesCount8(m &^ prev))
	}
	if tailMask != 0 {
		m, prev := mask[fullBytes], previous[fullBytes]
		merged[fullBytes] = m | prev
		inserted += int64(bits.OnesCount8((m &^ prev) & tailMask))
		for i := fullBytes + 1; i < limit; i++ {
			merged[i] = mask[i] | previous[i]
		}
	} else {
		for i := fullBytes; i < limit; i++ {
			merged[i] = mask[i] | previous[i]
		}
	}
	return merged, inserted, nil
}

func sortedFileIDs(m map[int64][]byte) []int64 {
	ids := make([]int64, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}
