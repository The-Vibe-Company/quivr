package postgres

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

var snapshotModalities = [...]string{"", content.ModalityText, content.ModalityImage, content.ModalityAudio, content.ModalityVideo}

// The route fence, membership and counts share one statement snapshot. In
// particular, publication cannot land between the unfiltered and modal counts.
func (s RecordStore) buildFacetSnapshot(ctx context.Context, tx pgx.Tx, org string, q content.FacetQuery) (facetSnapshot, error) {
	sql, args := facetSnapshotCountsSQL(ctx, org, q)
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return facetSnapshot{}, err
	}
	var counts [len(snapshotModalities)]int64
	var buckets [len(snapshotModalities)][][]rawBucket
	for i := range buckets {
		buckets[i] = make([][]rawBucket, len(q.Fields))
	}

	var routeOK bool
	var mode, field int
	var value []byte
	var count int64
	_, err = pgx.ForEachRow(rows, []any{&routeOK, &mode, &field, &value, &count}, func() error {
		if !routeOK {
			return errSnapshotRouteChanged
		}
		if field < 0 {
			counts[mode] = count
		} else {
			buckets[mode][field] = append(buckets[mode][field], rawBucket{Value: value, Count: count})
		}
		return nil
	})
	if err != nil {
		return facetSnapshot{}, err
	}
	for mode := range buckets {
		for i, values := range buckets[mode] {
			sort.Slice(values, func(a, b int) bool {
				if q.Fields[i].Type != "datetime" && values[a].Count != values[b].Count {
					return values[a].Count > values[b].Count
				}
				return string(values[a].Value) < string(values[b].Value)
			})
		}
	}
	snap := facetSnapshot{Fields: snapshotFields(q.Fields, buckets[0]), Modalities: make(map[string]snapshotModality, len(snapshotModalities)-1)}
	for i, mode := range snapshotModalities[1:] {
		snap.Modalities[mode] = snapshotModality{Count: counts[i+1], Fields: snapshotFields(q.Fields, buckets[i+1])}
	}
	return snap, nil
}

func facetSnapshotCountsSQL(ctx context.Context, org string, q content.FacetQuery) (string, []any) {
	route := q.Records.FilterRoutes[0]
	args := []any{org, route.CorpusID, route.GenerationID}
	bind := func(value any) string {
		args = append(args, value)
		return fmt.Sprintf("$%d", len(args))
	}
	fieldNames := make([]string, len(q.Fields))
	limits := make([]int, len(q.Fields))
	dates := make([]bool, len(q.Fields))
	legacyFields := make([]bool, len(q.Fields))
	for i, f := range q.Fields {
		fieldNames[i], limits[i], dates[i] = f.Field, f.Limit, f.Type == "datetime"
		legacyFields[i] = f.Type == "string" || f.Type == "string_array" || dates[i]
	}
	columns := make([]string, len(q.Fields))
	groups := make([]string, len(q.Fields))
	arms := make([]string, len(q.Fields))
	for i, f := range q.Fields {
		col := fmt.Sprintf("f%d", i)
		raw := "pm.data->" + bind(f.Field) + "::text"
		expr := "NULLIF(" + raw + ",'null'::jsonb)"
		if f.Type == "datetime" {
			expr = "to_jsonb(to_char(date_trunc('day',(" + raw + " #>> '{}')::timestamptz AT TIME ZONE 'UTC'),'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"'))"
		}
		if legacyFields[i] {
			expr = "CASE WHEN NOT (SELECT legacy FROM source) THEN " + expr + " END"
		}
		columns[i] = expr + " AS " + col
		groups[i] = "(mask," + col + ")"
		value, expand := "g."+col, ""
		if f.Type == "string_array" {
			value = "member.value"
			expand = " CROSS JOIN LATERAL (SELECT DISTINCT value FROM jsonb_array_elements(g." + col + ")) member"
		}
		arms[i] = fmt.Sprintf("SELECT %d AS idx,g.mask,%s AS value,g.documents FROM json_groups g%s WHERE g.%s IS NOT NULL",
			i, value, expand, col)
	}

	// Filter the generation and the corpus before aggregating one mask per
	// Version. Only the NULL branch opens the legacy segment index.
	acl := visibilityPredicate(ctx, &args, "records")
	sql := `/* facet snapshot */ WITH route AS MATERIALIZED (
 SELECT COALESCE(` + routedGenerationSQL("$1", "$2") + `=$3,false) AS ok
 ), eligible AS MATERIALIZED (
 SELECT records.current_version_id AS version_id,CASE WHEN conflict.version_id IS NULL THEN records.current_modality_mask END AS current_modality_mask FROM records
 LEFT JOIN record_modality_conflicts conflict ON (conflict.organization,conflict.version_id)=(records.organization,records.current_version_id)
 JOIN record_versions v ON (v.organization,v.id)=(records.organization,records.current_version_id)
 WHERE (records.organization,records.corpus_id)=($1,$2) AND (SELECT ok FROM route)
 AND NOT COALESCE((SELECT c.archived FROM corpora c WHERE (c.organization,c.id)=($1,$2)),false)
 AND ` + strings.ReplaceAll(eligibleVersionSQL, "r.", "records.") + acl + `
 ), covered AS (
 SELECT pc.version_id,bit_or(COALESCE(e.current_modality_mask,` + coverageModalityMaskSQL + `,0) |
  (CASE WHEN ` + coverageAudioPartSQL + ` THEN 4 ELSE 0 END)) AS mask
 FROM projection_coverage pc JOIN eligible e USING (version_id)
 JOIN ` + effectiveGenerationsSQL + ` g ON g.id=pc.generation_id
 WHERE pc.organization=$1 AND pc.generation_id=$3 AND ` + effectiveServingSQL("pc", "g") + `
 GROUP BY pc.version_id
 ), members AS MATERIALIZED (
 SELECT e.version_id,COALESCE(c.mask,0) AS mask FROM eligible e LEFT JOIN covered c USING (version_id)
 ), modes(mode,bit) AS (VALUES (0,0),(1,1),(2,2),(3,4),(4,8)),
 membership AS (
 SELECT mask,count(*) AS documents FROM members GROUP BY mask
 )`
	if len(q.Fields) == 0 {
		sql += `, buckets AS (
 SELECT NULL::integer AS mode,NULL::integer AS idx,NULL::jsonb AS value,NULL::bigint AS count
 WHERE false
 )`
	} else {
		// The legacy index omits dates it cannot parse. Use it for the
		// fields it supports while compact postings are being backfilled.
		// Gate the JSON expression itself so that an indexed malformed
		// date cannot cause the raw projection's cast to fail.
		sql += `, status(ready,retired) AS (` + compactFacetStatusSelectSQL + `
 FROM (VALUES ($2::text,$3::text)) route(corpus_id,generation_id)` + compactFacetStatusScopeSQL + `
 ), source AS MATERIALIZED (
 SELECT ready, CASE WHEN ready OR retired THEN false ELSE ` + filterIndexesValidSQL + `
 AND NOT EXISTS(SELECT FROM projection_metadata WHERE organization=$1 AND generation_id=$3 AND NOT filter_indexed) END AS legacy
 FROM status
 ), specification AS (
 SELECT (f.ordinal-1)::integer AS idx,f.field,f.is_date,f.lim,f.legacy
 FROM unnest(` + bind(fieldNames) + `::text[],` + bind(dates) + `::boolean[],` + bind(limits) + `::integer[],` + bind(legacyFields) + `::boolean[])
 WITH ORDINALITY AS f(field,is_date,lim,legacy,ordinal)
 ), compact_counts AS (
 SELECT spec.idx,m.mask,p.scope_id,p.field_id,p.val_id,count(*) AS documents
 FROM facet_scopes s JOIN facet_versions v USING (scope_id)
 JOIN members m USING (version_id)
 JOIN facet_postings p USING (scope_id,version_int)
 JOIN facet_fields f USING (scope_id,field_id)
 JOIN specification spec USING (field)
 WHERE (s.organization,s.corpus_id,s.generation_id)=($1,$2,$3) AND (SELECT ready FROM source)
 GROUP BY spec.idx,m.mask,p.scope_id,p.field_id,p.val_id
 ), legacy_counts AS (
 SELECT spec.idx,m.mask,CASE WHEN spec.is_date THEN NULL ELSE fv.value END AS value,
   CASE WHEN spec.is_date THEN ` + filterDaySQL + ` END AS day,count(*) AS documents
 FROM projection_metadata_filter_values fv JOIN members m USING (version_id)
 JOIN specification spec USING (field)
 WHERE (fv.organization,fv.corpus_id,fv.generation_id)=($1,$2,$3)
 AND (SELECT legacy FROM source) AND spec.legacy AND (NOT spec.is_date OR (` + filterDatesSQL + `))
 GROUP BY 1,2,3,4
 ), json_groups AS (
 SELECT mask,` + strings.Join(columns, ",") + `,count(*) AS documents
 FROM members JOIN projection_metadata pm USING (version_id)
 WHERE pm.organization=$1 AND pm.generation_id=$3 AND NOT (SELECT ready FROM source)
 AND (NOT (SELECT legacy FROM source) OR EXISTS(SELECT FROM specification WHERE NOT legacy))
 GROUP BY GROUPING SETS (` + strings.Join(groups, ",") + `)
 ), values_by_mask AS (
 SELECT c.idx,c.mask,CASE WHEN NOT spec.is_date THEN d.value
  WHEN d.date_epoch_ms BETWEEN ` + fmt.Sprint(minFacetEpochMS) + ` AND ` + fmt.Sprint(maxFacetEpochMS) + `
  THEN to_jsonb(to_char(date '0001-01-01'+((d.date_epoch_ms+` + fmt.Sprint(-minFacetEpochMS) + `)/86400000)::integer,'YYYY-MM-DD"T"HH24:MI:SS"Z"'))
 END AS value,c.documents
 FROM compact_counts c JOIN facet_values d USING (scope_id,field_id,val_id)
 JOIN specification spec USING (idx)
 UNION ALL
 SELECT idx,mask,CASE WHEN day IS NULL THEN value
   ELSE to_jsonb(to_char(date '0001-01-01'+day::integer,'YYYY-MM-DD"T"HH24:MI:SS"Z"')) END,documents
 FROM legacy_counts
 UNION ALL ` + strings.Join(arms, " UNION ALL ") + `
 ), totals AS (
 SELECT mode,idx,value,sum(documents)::bigint AS count
 FROM values_by_mask v JOIN modes ON bit=0 OR (mask & bit)<>0
 WHERE value IS NOT NULL GROUP BY mode,idx,value
 ), buckets AS (
 SELECT mode,idx,value,count FROM (
  SELECT mode,idx,value,count,lim,row_number() OVER (
    PARTITION BY mode,idx ORDER BY count DESC,value::text COLLATE "C"
  ) AS rank FROM totals JOIN specification USING (idx)
 ) ranked WHERE rank<=lim

 )`
	}
	// The negative index encodes each modality's total, independent of how
	// many of its Versions have projected metadata or declared facet fields.
	return sql + `
 SELECT ok,0,-1,NULL::jsonb,0::bigint FROM route
 UNION ALL
 SELECT true,mode,-1,NULL::jsonb,sum(documents)::bigint FROM modes
 JOIN membership ON (mask & bit)<>0 GROUP BY mode
 UNION ALL
 SELECT true,mode,idx,value,count FROM buckets`, args
}
