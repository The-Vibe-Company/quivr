package postgres

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

// catalogModality uses the segmentation of the serving projection. Legacy
// derivations use the same region-or-text inference as InferredModality.
func catalogModality(modality string, args *[]any) string {
	if modality == "" {
		return ""
	}
	*args = append(*args, modality)
	return " AND EXISTS (SELECT 1" + catalogModalityMembershipSQL(routedGenerationSQL("records.organization", "records.corpus_id")) +
		" AND " + segmentModalitySQL + "=" + fmt.Sprintf("$%d", len(*args)) + ")"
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

func catalogModalityMembershipSQL(generation string) string {
	return ` FROM projection_coverage pc JOIN segments sg
   ON (sg.organization,sg.segmentation_id)=(pc.organization,pc.segmentation_id)
 JOIN record_versions v ON (v.organization,v.id)=(pc.organization,pc.version_id)
 WHERE pc.organization=records.organization AND pc.version_id=records.current_version_id
 AND pc.generation_id=` + generation + `
 AND ` + effectiveCoverageSQL("pc") + `
 AND ` + strings.ReplaceAll(eligibleVersionPointSQL, "r.", "records.")
}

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
