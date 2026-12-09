package postgres

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

// Once a Version has changed or conflicting coverage, the routed
// segmentation is authoritative. The conflict is permanent for that Version.
const catalogModalityConflictSQL = `EXISTS (SELECT 1 FROM record_modality_conflicts conflict
 WHERE (conflict.organization,conflict.version_id)=(records.organization,records.current_version_id))`

func catalogModality(modality string, versionJoined bool) string {
	bit := catalogModalityBit(modality)
	if bit == 0 {
		return ""
	}
	if bit == catalogModalityBit(content.ModalityAudio) {
		// Older populated masks can predate Blob Part membership.
		return catalogServedModality(versionJoined, catalogModalityMembership(bit, true))
	}
	return " AND (" + recordModalityBitSQL(bit) + " OR records.current_modality_mask IS NULL OR " + catalogModalityConflictSQL + ")" +
		catalogServedModality(versionJoined, catalogModalityMembership(bit, true))
}

func catalogModalityBit(modality string) int {
	switch modality {
	case content.ModalityText:
		return 1
	case content.ModalityImage:
		return 2
	case content.ModalityAudio:
		return 4
	case content.ModalityVideo:
		return 8
	default:
		return 0
	}
}

func recordModalityBitSQL(bit int) string {
	// Literals let PostgreSQL prove the partial-index predicate even when
	// the connection uses a generic plan.
	return fmt.Sprintf("(records.current_modality_mask & %d) <> 0", bit)
}

func catalogModalityMembership(bit int, useRecordMask bool) string {
	// An individual filter needs only the first matching legacy segment.
	match := fmt.Sprintf(`(SELECT COALESCE((header.modality_mask & %[1]d) <> 0,EXISTS(
 SELECT 1 FROM segments sg WHERE (sg.organization,sg.segmentation_id)=(header.organization,header.id)
 AND (%[2]s & %[1]d) <> 0))
 FROM segmentations header WHERE (header.organization,header.id)=(pc.organization,pc.segmentation_id))`, bit, segmentModalityBitSQL)
	if useRecordMask {
		cached := fmt.Sprintf("CASE WHEN NOT %s THEN (records.current_modality_mask & %d) <> 0 END", catalogModalityConflictSQL, bit)
		match = "COALESCE(" + cached + "," + match + ")"
	}
	if bit == catalogModalityBit(content.ModalityAudio) {
		match = "(" + match + " OR " + coverageAudioPartSQL + ")"
	}
	return " AND " + match
}

// The audio source belongs to the Version and applies to every serving route.
const coverageAudioPartSQL = `EXISTS (SELECT 1 FROM version_blob_parts bp
 WHERE (bp.organization,bp.version_id)=(pc.organization,pc.version_id) AND lower(bp.media_type) LIKE 'audio/%')`

const recordAudioPartSQL = `EXISTS (SELECT 1 FROM version_blob_parts bp
 WHERE (bp.organization,bp.version_id)=(records.organization,records.current_version_id) AND lower(bp.media_type) LIKE 'audio/%')`

func catalogServedModality(versionJoined bool, membership string) string {
	join, eligible := "", ""
	if !versionJoined {
		join = " JOIN record_versions v ON (v.organization,v.id)=(pc.organization,pc.version_id)"
		eligible = " AND " + strings.ReplaceAll(eligibleVersionPointSQL, "r.", "records.")
	}
	return ` AND EXISTS (SELECT 1 FROM projection_coverage pc` + join +
		` WHERE pc.organization=records.organization AND pc.version_id=records.current_version_id
 AND pc.generation_id=` + routedGenerationSQL("records.organization", "records.corpus_id") +
		` AND ` + effectiveCoverageSQL("pc") + eligible + membership + " OFFSET 0)"
}

const segmentModalitySQL = `COALESCE(NULLIF(sg.derivation->>'modality',''),
 CASE WHEN sg.derivation->'region' IS NOT NULL AND sg.derivation->'region'<>'null'::jsonb THEN 'image' ELSE 'text' END)`

// The bit assignments match the snapshot modes and the operator backfill.
const segmentModalityBitSQL = `(CASE ` + segmentModalitySQL + `
 WHEN 'text' THEN 1 WHEN 'image' THEN 2 WHEN 'audio' THEN 4 WHEN 'video' THEN 8 ELSE 0 END)::smallint`

// sg is scoped to one segmentation by its immutable header. Lexical
// enrichment changes only lexical text, leaving this summary valid.
const segmentationModalityMaskSQL = `SELECT bit_or(` + segmentModalityBitSQL + `)
 FROM segments sg WHERE (sg.organization,sg.segmentation_id)`

// A populated Record mask bypasses this coverage header lookup. Only
// legacy headers need to open the segments index.
const coverageModalityMaskSQL = `(
 SELECT COALESCE(header.modality_mask,(` + segmentationModalityMaskSQL + `=(header.organization,header.id)))
 FROM segmentations header WHERE (header.organization,header.id)=(pc.organization,pc.segmentation_id)
)`

// FenceCatalog checks the route, identity, timestamp, visibility and canonical
// eligibility together. Candidates select only point lookups in one snapshot.
func (s RecordStore) FenceCatalog(ctx context.Context, org string, candidates []content.CatalogCandidate) (map[int]content.Record, error) {
	out := make(map[int]content.Record, len(candidates))
	if len(candidates) == 0 {
		return out, nil
	}
	ids := make([]string, len(candidates))
	versions := make([]string, len(candidates))
	corpora := make([]string, len(candidates))
	generations := make([]string, len(candidates))
	dates := make([]*time.Time, len(candidates))
	for i, hit := range candidates {
		ids[i], versions[i], corpora[i], generations[i], dates[i] = hit.RecordID, hit.VersionID, hit.CorpusID, hit.GenerationID, hit.AcceptedAt
	}
	args := []any{org, ids, versions, corpora, generations, dates}
	acl := visibilityPredicate(ctx, &args, "r")
	sql := `SELECT hit.ordinal,r.id,r.corpus_id,r.namespace,r.record_key,r.current_version_id,r.current_accepted_at
 FROM unnest($2::text[],$3::text[],$4::text[],$5::text[],$6::timestamptz[]) WITH ORDINALITY
   AS hit(record_id,version_id,corpus_id,generation_id,accepted_at,ordinal)
 JOIN records r ON (r.organization,r.id) = ($1,hit.record_id)
 JOIN corpora c ON (c.organization,c.id) = (r.organization,hit.corpus_id)
 JOIN record_versions v ON (v.organization,v.id) = (r.organization,hit.version_id)
 WHERE r.corpus_id=c.id AND r.current_version_id=v.id AND v.record_id=r.id
 AND r.current_accepted_at IS NOT DISTINCT FROM hit.accepted_at AND NOT c.archived
 AND hit.generation_id=` + routedGenerationSQL("r.organization", "r.corpus_id") + `
 AND ` + eligibleVersionPointSQL + acl
	rows, err := database(ctx, s.Pool).Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r content.Record
		var ordinal int
		if err = rows.Scan(&ordinal, &r.ID, &r.Source.CorpusID, &r.Source.Namespace, &r.Source.RecordKey, &r.CurrentVersionID, &r.CurrentAcceptedAt); err != nil {
			return nil, err
		}
		out[ordinal-1] = r
	}
	return out, rows.Err()
}
