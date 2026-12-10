package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

var snapshotModalities = [...]string{"", content.ModalityText, content.ModalityImage, content.ModalityAudio, content.ModalityVideo}

// Hard memory ceilings for in-process sliced snapshot accumulation, shared
// equally by the fields of a Corpus. Generously accommodates normal Corpora
// plus multiple 100k-day datetime fields (~2.2 MiB each). A field that holds
// more distinct values than its share (an author or subject field on a
// 100M+ Corpus) keeps its most frequent ones and is stored as approximate:
// failing the whole refresh instead would leave the Corpus without a
// snapshot, and every fast read across it on a sample.
const (
	facetSnapshotMaxAccumulatorEntries = 1_000_000
	facetSnapshotMaxAccumulatorBytes   = 64 << 20 // 64 MiB of tracked raw value bytes
)

// snapshotSlice is a half-open range [lower, upper) over records.id COLLATE "C".
// An omitted lower bound means (-inf, upper); an omitted upper bound means [lower, +inf).
type snapshotSlice struct {
	lower    string
	upper    string
	hasLower bool
	hasUpper bool
}

func facetSnapshotSliceCount(estimatedRecords int64) int {
	if estimatedRecords <= facetSnapshotSliceThreshold {
		return 1
	}
	slices := facetSnapshotMinSlices
	for slices < facetSnapshotMaxSlices && int64(slices)*facetSnapshotSliceTarget < estimatedRecords {
		slices <<= 1
	}
	return slices
}

// facetSnapshotSlices partitions the entire records.id COLLATE "C" keyspace
// into disjoint half-open ranges aligned on uniform 3-hex-digit record_
// prefixes. Slice 0 is unbounded below (-inf, b_1) and the final slice is
// unbounded above [b_{n-1}, +inf), so records with arbitrary or non-hex IDs
// are never missed and never double-counted.
func facetSnapshotSlices(count int) []snapshotSlice {
	if count <= 1 {
		return []snapshotSlice{{}}
	}
	n := 2
	for n < count && n < facetSnapshotHexSpan {
		n <<= 1
	}
	step := facetSnapshotHexSpan / n
	out := make([]snapshotSlice, n)
	for i := range n {
		if i > 0 {
			out[i].lower = fmt.Sprintf("%s%03x", recordIDPrefix, i*step)
			out[i].hasLower = true
		}
		if i+1 < n {
			out[i].upper = fmt.Sprintf("%s%03x", recordIDPrefix, (i+1)*step)
			out[i].hasUpper = true
		}
	}
	return out
}

type facetSnapshotAccumulator struct {
	fields []content.FacetField
	counts [len(snapshotModalities)]int64
	// A field holds at most fieldEntries[i] values and fieldBytes bytes of
	// them (not limited when zero); one that would hold more drops its least
	// frequent half first.
	fieldEntries []int
	fieldBytes   int64
	// buckets[fieldIdx][rawJSONValue] -> index into entryCounts so repeated
	// hits across slices update counts in place with zero string allocations.
	buckets     []map[string]int
	entryCounts [][len(snapshotModalities)]int64
	// free lists the entryCounts slots of dropped values, for reuse.
	free []int
	// bytes tracks the raw value bytes each field holds.
	bytes []int64
	// approximate marks the fields that dropped values: their counts are
	// lower bounds and their most frequent values may be incomplete.
	approximate []bool
}

// newFacetSnapshotAccumulator bounds the Corpus's fields to the shared
// ceilings; a ceiling of zero or less leaves its dimension unbounded.
func newFacetSnapshotAccumulator(fields []content.FacetField) *facetSnapshotAccumulator {
	return newFacetSnapshotAccumulatorWithBudget(fields, facetSnapshotMaxAccumulatorEntries, facetSnapshotMaxAccumulatorBytes)
}

func newFacetSnapshotAccumulatorWithBudget(fields []content.FacetField, maxEntries int, maxBytes int64) *facetSnapshotAccumulator {
	buckets := make([]map[string]int, len(fields))
	for i := range buckets {
		buckets[i] = make(map[string]int)
	}
	a := &facetSnapshotAccumulator{
		fields:       fields,
		fieldEntries: make([]int, len(fields)),
		buckets:      buckets,
		bytes:        make([]int64, len(fields)),
		approximate:  make([]bool, len(fields)),
	}
	share := max(len(fields), 1)
	for i, f := range fields {
		if maxEntries > 0 {
			// A field always holds twice what its snapshot keeps (a date
			// field its whole range of days) before it drops anything.
			a.fieldEntries[i] = max(maxEntries/share, 2*f.Limit, 2)
		}
	}
	if maxBytes > 0 {
		a.fieldBytes = max(maxBytes/int64(share), 1)
	}
	return a
}

func (a *facetSnapshotAccumulator) addMembership(mask int, count int64) {
	if count == 0 {
		return
	}
	for mode := 1; mode < len(snapshotModalities); mode++ {
		if mask&(1<<(mode-1)) != 0 {
			a.counts[mode] += count
		}
	}
}

func (a *facetSnapshotAccumulator) addValue(mask, field int, value []byte, count int64) {
	if count == 0 || field < 0 || field >= len(a.buckets) {
		return
	}
	m := a.buckets[field]
	idx, ok := m[string(value)]
	if !ok {
		size := int64(len(value))
		if (a.fieldEntries[field] > 0 && len(m)+1 > a.fieldEntries[field]) || (a.fieldBytes > 0 && a.bytes[field]+size > a.fieldBytes) {
			a.dropLeastFrequent(field)
		}
		if n := len(a.free); n > 0 {
			idx, a.free = a.free[n-1], a.free[:n-1]
			a.entryCounts[idx] = [len(snapshotModalities)]int64{}
		} else {
			idx = len(a.entryCounts)
			a.entryCounts = append(a.entryCounts, [len(snapshotModalities)]int64{})
		}
		a.bytes[field] += size
		m[string(value)] = idx
	}
	c := &a.entryCounts[idx]
	c[0] += count
	for mode := 1; mode < len(snapshotModalities); mode++ {
		if mask&(1<<(mode-1)) != 0 {
			c[mode] += count
		}
	}
}

// dropLeastFrequent keeps the most frequent half of a field's values, by
// count and then in byte order of the value, and frees the rest. A value
// dropped here and counted again later restarts from zero, so the field's
// counts are lower bounds from then on.
func (a *facetSnapshotAccumulator) dropLeastFrequent(field int) {
	type entry struct {
		value string
		idx   int
	}
	m := a.buckets[field]
	ranked := make([]entry, 0, len(m))
	for value, idx := range m {
		ranked = append(ranked, entry{value, idx})
	}
	sort.Slice(ranked, func(x, y int) bool {
		if cx, cy := a.entryCounts[ranked[x].idx][0], a.entryCounts[ranked[y].idx][0]; cx != cy {
			return cx > cy
		}
		return ranked[x].value < ranked[y].value
	})
	keep, kept := 0, int64(0)
	for keep < len(ranked) && (a.fieldEntries[field] <= 0 || keep < a.fieldEntries[field]/2) {
		size := int64(len(ranked[keep].value))
		if a.fieldBytes > 0 && kept+size > a.fieldBytes/2 {
			break
		}
		kept += size
		keep++
	}
	for _, e := range ranked[keep:] {
		delete(m, e.value)
		a.free = append(a.free, e.idx)
	}
	a.bytes[field] = kept
	a.approximate[field] = a.approximate[field] || keep < len(ranked)
}

func (a *facetSnapshotAccumulator) build() facetSnapshot {
	type rankedBucket struct {
		val   string
		count int64
	}
	var modeBuckets [len(snapshotModalities)][][]rawBucket
	for mode := range modeBuckets {
		modeBuckets[mode] = make([][]rawBucket, len(a.fields))
		for i, f := range a.fields {
			limit := max(f.Limit, 0)
			if limit == 0 || len(a.buckets[i]) == 0 {
				continue
			}
			ranked := make([]rankedBucket, 0, len(a.buckets[i]))
			for val, idx := range a.buckets[i] {
				if n := a.entryCounts[idx][mode]; n > 0 {
					ranked = append(ranked, rankedBucket{val: val, count: n})
				}
			}
			sort.Slice(ranked, func(x, y int) bool {
				if ranked[x].count != ranked[y].count {
					return ranked[x].count > ranked[y].count
				}
				return ranked[x].val < ranked[y].val
			})
			if len(ranked) > limit {
				ranked = ranked[:limit]
			}
			if f.Type == "datetime" {
				sort.Slice(ranked, func(x, y int) bool {
					return ranked[x].val < ranked[y].val
				})
			}
			values := make([]rawBucket, len(ranked))
			for j, r := range ranked {
				values[j] = rawBucket{Value: json.RawMessage(r.val), Count: r.count}
			}
			modeBuckets[mode][i] = values
		}
	}
	snap := facetSnapshot{
		Fields:     a.markApproximate(snapshotFields(a.fields, modeBuckets[0])),
		Modalities: make(map[string]snapshotModality, len(snapshotModalities)-1),
	}
	for i, mode := range snapshotModalities[1:] {
		snap.Modalities[mode] = snapshotModality{
			Count:  a.counts[i+1],
			Fields: a.markApproximate(snapshotFields(a.fields, modeBuckets[i+1])),
		}
	}
	return snap
}

// markApproximate labels the fields that dropped values. Their kept values
// are never a complete list, however few remain in a modality.
func (a *facetSnapshotAccumulator) markApproximate(fields map[string]snapshotField) map[string]snapshotField {
	for i, f := range a.fields {
		if a.approximate[i] {
			field := fields[f.Field]
			field.Complete, field.Approximate = false, true
			fields[f.Field] = field
		}
	}
	return fields
}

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

func (s RecordStore) scanFacetSnapshotSlice(ctx context.Context, tx pgx.Tx, org string, q content.FacetQuery, slice snapshotSlice, acc *facetSnapshotAccumulator) error {
	sql, args := facetSnapshotCountsSQLForSlice(ctx, org, q, &slice)
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return err
	}
	var routeOK bool
	var mask, field int
	var value []byte
	var count int64
	_, err = pgx.ForEachRow(rows, []any{&routeOK, &mask, &field, &value, &count}, func() error {
		if !routeOK {
			return errSnapshotRouteChanged
		}
		if field < 0 {
			acc.addMembership(mask, count)
			return nil
		}
		acc.addValue(mask, field, value, count)
		return nil
	})
	return err
}

func facetSnapshotCountsSQL(ctx context.Context, org string, q content.FacetQuery) (string, []any) {
	return facetSnapshotCountsSQLForSlice(ctx, org, q, nil)
}

func facetSnapshotCountsSQLForSlice(ctx context.Context, org string, q content.FacetQuery, slice *snapshotSlice) (string, []any) {
	route := q.Records.FilterRoutes[0]
	args := []any{org, route.CorpusID, route.GenerationID}
	bind := func(value any) string {
		args = append(args, value)
		return fmt.Sprintf("$%d", len(args))
	}
	sliced := slice != nil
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
	var sliceCond strings.Builder
	if sliced {
		if slice.hasLower {
			sliceCond.WriteString(` AND records.id COLLATE "C">=` + bind(slice.lower))
		}
		if slice.hasUpper {
			sliceCond.WriteString(` AND records.id COLLATE "C"<` + bind(slice.upper))
		}
	}
	sql := `/* facet snapshot */ WITH route AS MATERIALIZED (
 SELECT COALESCE(` + routedGenerationSQL("$1", "$2") + `=$3,false) AS ok
 ), eligible AS MATERIALIZED (
 SELECT records.current_version_id AS version_id,CASE WHEN conflict.version_id IS NULL THEN records.current_modality_mask END AS current_modality_mask FROM records
 LEFT JOIN record_modality_conflicts conflict ON (conflict.organization,conflict.version_id)=(records.organization,records.current_version_id)
 JOIN record_versions v ON (v.organization,v.id)=(records.organization,records.current_version_id)
 WHERE records.organization=$1 AND records.corpus_id=$2` + sliceCond.String() + ` AND (SELECT ok FROM route)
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
 )`
	if !sliced {
		sql += `, modes(mode,bit) AS (VALUES (0,0),(1,1),(2,2),(3,4),(4,8))`
	}
	sql += `,
 membership AS (
 SELECT mask,count(*) AS documents FROM members GROUP BY mask
 )`
	if len(q.Fields) == 0 {
		if sliced {
			return sql + `
 SELECT ok,0,-1,NULL::jsonb,0::bigint FROM route
 UNION ALL
 SELECT true,mask,-1,NULL::jsonb,documents::bigint FROM membership`, args
		}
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
 ), specification AS (`
		if sliced {
			sql += `
 SELECT (f.ordinal-1)::integer AS idx,f.field,f.is_date,f.legacy
 FROM unnest(` + bind(fieldNames) + `::text[],` + bind(dates) + `::boolean[],` + bind(legacyFields) + `::boolean[])
 WITH ORDINALITY AS f(field,is_date,legacy,ordinal)`
		} else {
			sql += `
 SELECT (f.ordinal-1)::integer AS idx,f.field,f.is_date,f.lim,f.legacy
 FROM unnest(` + bind(fieldNames) + `::text[],` + bind(dates) + `::boolean[],` + bind(limits) + `::integer[],` + bind(legacyFields) + `::boolean[])
 WITH ORDINALITY AS f(field,is_date,lim,legacy,ordinal)`
		}
		sql += `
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
 )`
		if sliced {
			return sql + `, slice_totals AS (
 SELECT mask,idx,value,sum(documents)::bigint AS count
 FROM values_by_mask
 WHERE value IS NOT NULL
 GROUP BY mask,idx,value
 )
 SELECT ok,0,-1,NULL::jsonb,0::bigint FROM route
 UNION ALL
 SELECT true,mask,-1,NULL::jsonb,documents::bigint FROM membership
 UNION ALL
 SELECT true,mask,idx,value,count FROM slice_totals`, args
		}
		sql += `, totals AS (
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
