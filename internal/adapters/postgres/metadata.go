package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

func (s RecordStore) SaveProjectionMetadata(ctx context.Context, org, versionID, generationID string, values map[string]any) error {
	return s.SaveProjectionMetadataBatch(ctx, org, generationID, []retrieval.VersionMetadata{{VersionID: versionID, Values: values}})
}

// projectionMetadataWritableSQL keeps, of Versions $2, those whose metadata
// generation $3 may still record, in input order.
var projectionMetadataWritableSQL = `SELECT COALESCE(array_agg(k.version_id ORDER BY k.ord),'{}') FROM unnest($2::text[]) WITH ORDINALITY k(version_id,ord)
 WHERE EXISTS(
 SELECT 1 FROM accepted_revisions a JOIN records r ON(r.organization,r.id)=(a.organization,a.record_id)
 WHERE a.organization=$1 AND a.version_id=k.version_id AND NOT ` + recordGoneSQL + `
 AND (a.version_id=r.current_version_id OR a.version_id=r.desired_version_id)
 AND ($3=` + routedGenerationSQL("r.organization", "r.corpus_id") + ` OR EXISTS(
  SELECT 1 FROM operations o WHERE o.organization=r.organization AND o.corpus_id=r.corpus_id
   AND o.target_generation_id=$3 AND o.state NOT IN ('succeeded','failed','canceled'))))`

// SaveProjectionMetadataBatch records the catalog metadata of several
// Versions of one generation with one fenced writability read and one upsert.
// A Version repeated in the batch keeps its last values, as sequential saves do.
func (s RecordStore) SaveProjectionMetadataBatch(ctx context.Context, org, generationID string, items []retrieval.VersionMetadata) error {
	if len(items) == 0 {
		return nil
	}
	ids := make([]string, 0, len(items))
	data := map[string]string{}
	for _, item := range items {
		raw, err := json.Marshal(item.Values)
		if err != nil {
			return err
		}
		if _, seen := data[item.VersionID]; !seen {
			ids = append(ids, item.VersionID)
		}
		data[item.VersionID] = string(raw)
	}
	tx, err := database(ctx, s.Pool).Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// Cancellation, version retirement and route cutover share this fence.
	// A publish delayed in the external projection cannot revive SQL metadata
	// for an abandoned generation after its purge has become terminal.
	// Prepared ingestion publishes before materialization, so its accepted
	// revision, rather than record_versions, supplies the reserved identity.
	var writable []string
	if err = readJournal(ctx, tx, org, projectionMetadataWritableSQL, []any{org, ids, generationID}, &writable); err != nil {
		return err
	}
	if len(writable) == 0 {
		return tx.Commit(ctx)
	}
	values := make([]string, len(writable))
	for i, id := range writable {
		values[i] = data[id]
	}
	// Each generation pins immutable mappings and Version input. Repeating a
	// publish repeats exactly these values, including when a plugin adds vectors.
	_, err = tx.Exec(ctx, `INSERT INTO projection_metadata(organization,version_id,generation_id,data)
 SELECT $1,k.version_id,$2,k.data::jsonb FROM unnest($3::text[],$4::text[]) k(version_id,data) ORDER BY k.version_id
 ON CONFLICT(organization,version_id,generation_id) DO UPDATE SET data=EXCLUDED.data
 WHERE projection_metadata.data IS DISTINCT FROM EXCLUDED.data OR NOT projection_metadata.compact_indexed
    OR (EXCLUDED.filter_indexed AND NOT projection_metadata.filter_indexed)`, org, generationID, writable, values)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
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
