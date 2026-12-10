package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/jackc/pgx/v5"
)

// errSubscriptionGenerationNotFound reports a Corpus, or its routed
// generation, that does not exist. It matches corpus.ErrNotFound and, as the
// former Generation read returned, pgx.ErrNoRows.
var errSubscriptionGenerationNotFound = fmt.Errorf("%w: %w", corpus.ErrNotFound, pgx.ErrNoRows)

// subscriptionEmbeddingsSQL resolves, in one statement and so one snapshot,
// the generation routed for Corpus $2 of Organization $1, the vector space
// selected by Version $3's effective coverage in it, and every covered segment
// with its artifact metadata in that space. Effective coverage is evaluated
// once. It returns one row per segment in segment order, or a single row with
// a NULL segment when the Version has no effective coverage or no segments.
// No row means the Corpus or its generation is absent.
var subscriptionEmbeddingsSQL = `WITH routed AS MATERIALIZED (` + routedGenerationQuerySQL + `),
coverage AS MATERIALIZED (SELECT pc.organization,pc.version_id,pc.generation_id,pc.segmentation_id,` + selectedVectorSpaceSQL("pc", "g") + ` AS space_id
 FROM projection_coverage pc JOIN routed ON routed.id=pc.generation_id JOIN ` + effectiveGenerationsSQL + ` g ON g.id=pc.generation_id
 WHERE pc.organization=$1 AND pc.version_id=$3 AND ` + effectiveCoverageSQL("pc") + `),
selected AS MATERIALIZED (SELECT space_id FROM coverage LIMIT 1),
segment_artifacts AS (SELECT sg.part_key,sg.start_offset,sg.id,ea.metadata
 FROM coverage pc
 CROSS JOIN selected
 JOIN records r ON r.organization=pc.organization AND r.corpus_id=$2
 JOIN record_versions v ON v.organization=r.organization AND v.record_id=r.id AND v.id=pc.version_id
 JOIN segments sg ON (sg.organization,sg.segmentation_id)=(pc.organization,pc.segmentation_id)
 LEFT JOIN LATERAL ` + embeddingCoverageForSegmentSQL("sg.organization", "sg.id") + ` ec ON ec.organization=sg.organization AND ec.segment_id=sg.id AND ec.generation_id=pc.generation_id AND ec.space_id=selected.space_id
 LEFT JOIN ` + embeddingArtifactsRelation + ` ea ON ea.organization=ec.organization AND ea.segment_id=ec.segment_id AND ea.space_id=ec.space_id AND ea.id=ec.artifact_id)
SELECT ` + routedColumnsSQL + `,EXISTS(SELECT FROM selected),(SELECT space_id FROM selected),sa.id,sa.metadata
FROM routed
LEFT JOIN segment_artifacts sa ON true
ORDER BY sa.part_key,sa.start_offset,sa.id`

// SubscriptionEmbeddings returns the routed generation of the Corpus, with
// SpaceID set to the space Version versionID is covered in, the artifacts of
// its covered segments in segment order, and its total segment count. A
// Version without effective coverage has no artifacts and a zero total.
func (s ProjectionStore) SubscriptionEmbeddings(ctx context.Context, org, corpusID, versionID string) (content.Generation, []content.Embedding, int, error) {
	rows, err := database(ctx, s.Pool).Query(ctx, subscriptionEmbeddingsSQL, org, corpusID, versionID)
	if err != nil {
		return content.Generation{}, nil, 0, err
	}
	defer rows.Close()
	var (
		row       generationRow
		present   bool
		spaceID   *string
		segmentID *string
		metadata  []byte
		artifacts []content.Embedding
		total     int
		seen      bool
	)
	targets := append(row.targets(), &present, &spaceID, &segmentID, &metadata)
	for rows.Next() {
		metadata = nil
		if err := rows.Scan(targets...); err != nil {
			return row.g, nil, 0, err
		}
		seen = true
		if segmentID == nil {
			continue
		}
		total++
		if len(metadata) == 0 {
			continue
		}
		artifact, err := decodeEmbedding(metadata)
		if err != nil {
			return row.g, nil, 0, err
		}
		artifacts = append(artifacts, artifact)
	}
	if err := rows.Err(); err != nil {
		return row.g, nil, 0, err
	}
	if !seen {
		return row.g, nil, 0, errSubscriptionGenerationNotFound
	}
	generation, err := row.decode()
	if err != nil || !present {
		return generation, nil, 0, err
	}
	if spaceID == nil {
		return generation, nil, 0, errors.New("postgres: selected vector space is NULL")
	}
	generation.SpaceID = *spaceID
	return generation, artifacts, total, nil
}
