package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/jackc/pgx/v5"
)

func (s RecordStore) SaveProjectionMetadata(ctx context.Context, org, versionID, generationID string, values map[string]any) error {
	return s.SaveProjectionMetadataBatch(ctx, org, generationID, []retrieval.VersionMetadata{{VersionID: versionID, Values: values}})
}

// projectionMetadataUpsertSQL records, of Versions $2 with values $4, those
// whose metadata generation $3 may still record. The writability fence and the
// upsert are one statement: it runs after the journal fence in the same
// exchange and reads a snapshot taken after that lock was granted.
// Cancellation, version retirement and route cutover share this fence. A
// publish delayed in the external projection cannot revive SQL metadata for an
// abandoned generation after its purge has become terminal. Prepared ingestion
// publishes before materialization, so its accepted revision, rather than
// record_versions, supplies the reserved identity.
// Each generation pins immutable mappings and Version input. Repeating a
// publish repeats exactly these values, including when a plugin adds vectors.
var projectionMetadataUpsertSQL = metadataUpsertSQL(
	`unnest($2::text[]) WITH ORDINALITY k(version_id,ord)`,
	`FROM accepted_revisions a JOIN records r ON(r.organization,r.id)=(a.organization,a.record_id)
 WHERE a.organization=$1 AND a.version_id=k.version_id AND`)

// A generic plan prepared before ANALYZE can scan all Records for each
// accepted revision. Order both point lookups as in versionPublicationBatch.
// Keep all matching revisions until the shared writability fence is applied.
var projectionMetadataOneSQL = metadataUpsertSQL(
	`(SELECT ($2::text[])[1] AS version_id,1::bigint AS ord OFFSET 0) k`,
	`FROM (SELECT organization,record_id,version_id FROM accepted_revisions
  WHERE organization=$1 AND version_id=ANY(ARRAY[k.version_id]) ORDER BY version_id) a
 CROSS JOIN `+revisionRecordSQL+`
 WHERE`)

func metadataUpsertSQL(source, revisions string) string {
	return `INSERT INTO projection_metadata(organization,version_id,generation_id,data)
 SELECT $1,k.version_id,$3,($4::text[])[k.ord]::jsonb FROM ` + source + `
 WHERE EXISTS(
 SELECT 1 ` + revisions + ` NOT ` + recordGoneSQL + `
 AND (a.version_id=r.current_version_id OR a.version_id=r.desired_version_id)
 AND ($3=` + routedGenerationSQL("r.organization", "r.corpus_id") + ` OR EXISTS(
  SELECT 1 FROM operations o WHERE o.organization=r.organization AND o.corpus_id=r.corpus_id
   AND o.target_generation_id=$3 AND o.state NOT IN ('succeeded','failed','canceled'))))
 ORDER BY k.version_id
 ON CONFLICT(organization,version_id,generation_id) DO UPDATE SET data=EXCLUDED.data
 WHERE projection_metadata.data IS DISTINCT FROM EXCLUDED.data OR NOT projection_metadata.compact_indexed
    OR (EXCLUDED.filter_indexed AND NOT projection_metadata.filter_indexed)`
}

// SaveProjectionMetadataBatch records the catalog metadata of several
// Versions of one generation with one fenced, writability-guarded upsert sent
// in the journal fence's exchange. Versions that are no longer writable are
// skipped without error. A Version repeated in the batch keeps its last values,
// as sequential saves do.
func (s RecordStore) SaveProjectionMetadataBatch(ctx context.Context, org, generationID string, items []retrieval.VersionMetadata) error {
	if len(items) == 0 {
		return nil
	}
	ids := make([]string, 0, len(items))
	position := map[string]int{}
	values := make([]string, 0, len(items))
	for _, item := range items {
		raw, err := json.Marshal(item.Values)
		if err != nil {
			return err
		}
		if i, seen := position[item.VersionID]; seen {
			values[i] = string(raw)
			continue
		}
		position[item.VersionID] = len(ids)
		ids = append(ids, item.VersionID)
		values = append(values, string(raw))
	}
	tx, err := database(ctx, s.Pool).Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	query := projectionMetadataUpsertSQL
	if len(ids) == 1 {
		query = projectionMetadataOneSQL
	}
	if err = execJournal(ctx, tx, org, query, org, ids, generationID, values); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// execJournal sends the journal fence and one guarded write together, as
// readJournal does for a read. The write is a separate statement, so it gets a
// fresh snapshot after the lock has been acquired under READ COMMITTED.
func execJournal(ctx context.Context, tx pgx.Tx, org, query string, args ...any) error {
	if group := journalGroupOf(ctx); group != nil {
		if !group.locked || group.organization != org {
			return content.ErrInvalid
		}
		_, err := tx.Exec(ctx, query, args...)
		return err
	}
	batch := journalBatch(org)
	batch.Queue(query, args...)
	return tx.SendBatch(ctx, batch).Close()
}

var _ retrieval.BatchMetadataWriter = RecordStore{}

// catalogMetadata applies predicates before ORDER BY/LIMIT and uses the same
// normalized typed values the search projection received.
func catalogMetadata(q content.RecordQuery, args *[]any) string {
	return catalogMetadataDates(q, args, false)
}

func catalogMetadataDates(q content.RecordQuery, args *[]any, indexedDates bool) string {
	if len(q.Metadata) == 0 {
		return ""
	}
	conditions := metadataConditions(q, args, indexedDates)
	barrier := ""
	if indexedDates {
		// Keep catalog checks as point lookups. Without this boundary PostgreSQL
		// can decorrelate EXISTS and evaluate a whole generation before reading
		// even one bounded record window or candidate page.
		barrier = " OFFSET 0"
	}
	return " AND EXISTS(SELECT 1 FROM projection_metadata pm WHERE pm.organization=records.organization AND pm.version_id=records.current_version_id AND (" + conditions + ")" + barrier + ")"
}

// metadataRouteConditions also serves aggregations that already join the
// pinned projection, avoiding a second metadata lookup for every document.
func metadataRouteConditions(q content.RecordQuery, args *[]any) string {
	return metadataConditions(q, args, false)
}

func metadataConditions(q content.RecordQuery, args *[]any, indexedDates bool) string {
	bind := func(value any) string { *args = append(*args, value); return fmt.Sprintf("$%d", len(*args)) }
	branches := []string{}
	for _, route := range q.FilterRoutes {
		conditions := []string{"records.corpus_id=" + bind(route.CorpusID), "pm.generation_id=" + bind(route.GenerationID)}
		for _, f := range route.Filters {
			value := ""
			epoch := ""
			if f.Gte != "" || f.Lte != "" {
				key := bind(f.Field)
				value = "(pm.data -> " + key + "::text)"
				if indexedDates {
					// Publication already normalized scalar dates. Match the exact
					// source value so arrays and invalid/missing dates still yield NULL.
					// Unindexed sources retain the historical bootstrap read path.
					epoch = `CASE WHEN pm.filter_indexed THEN (SELECT mv.date_epoch_ms
 FROM projection_metadata_filter_values mv WHERE mv.organization=pm.organization
 AND mv.version_id=pm.version_id AND mv.generation_id=pm.generation_id
 AND mv.field=` + key + ` AND mv.value=` + value + `)
 ELSE projection_metadata_filter_epoch(` + value + ` #>> '{}') END`
				}
			}
			if len(f.AnyOf) > 0 {
				equalities := []string{}
				for _, v := range f.AnyOf {
					var needle any = v
					if f.Type == "string_array" {
						needle = []any{v}
					}
					raw, _ := json.Marshal(map[string]any{f.Field: needle})
					equalities = append(equalities, "pm.data @> "+bind(raw)+"::jsonb")
				}
				conditions = append(conditions, "("+strings.Join(equalities, " OR ")+")")
			}
			if f.Gte != "" {
				if indexedDates {
					conditions = append(conditions, epoch+" >= projection_metadata_filter_epoch("+bind(f.Gte)+")")
				} else {
					conditions = append(conditions, "("+value+" #>> '{}')::timestamptz >= "+bind(f.Gte)+"::timestamptz")
				}
			}
			if f.Lte != "" {
				if indexedDates {
					conditions = append(conditions, epoch+" <= projection_metadata_filter_epoch("+bind(f.Lte)+")")
				} else {
					conditions = append(conditions, "("+value+" #>> '{}')::timestamptz <= "+bind(f.Lte)+"::timestamptz")
				}
			}
		}
		branches = append(branches, "("+strings.Join(conditions, " AND ")+")")
	}
	if len(branches) == 0 {
		return "false"
	}
	return strings.Join(branches, " OR ")
}
