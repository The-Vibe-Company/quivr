package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// RecordStore reads Record identities, Corpus catalogs and Relation targets.
type RecordStore struct{ Pool *pgxpool.Pool }

var _ content.RecordReader = RecordStore{}
var _ content.RecordCatalog = RecordStore{}
var _ content.RelationResolver = RecordStore{}

// recordSQL selects the columns of a Record that recordTargets scans.
const recordColumnsSQL = "records.id,records.corpus_id,records.namespace,records.record_key,records.withdrawn,coalesce(records.current_version_id,''),records.record_acl"
const recordSQL = "SELECT " + recordColumnsSQL + " FROM records"

func recordTargets(r *content.Record) []any {
	return []any{&r.ID, &r.Source.CorpusID, &r.Source.Namespace, &r.Source.RecordKey, &r.Withdrawn, &r.CurrentVersionID, &r.ACL}
}

func (s RecordStore) Record(ctx context.Context, org, id string) (content.Record, error) {
	r := content.Record{}
	args := []any{org, id}
	where := visibilityPredicate(ctx, &args, "records")
	err := database(ctx, s.Pool).QueryRow(ctx, recordSQL+" WHERE organization=$1 AND id=$2"+where, args...).Scan(recordTargets(&r)...)
	return r, notFound(err)
}

var _ interface {
	RecordsByID(context.Context, string, []string) (map[string]content.Record, error)
} = RecordStore{}

// RecordsByID reads many Records of one Organization in one statement, each
// exactly as Record reads it. A Record that is absent or not visible is
// omitted.
func (s RecordStore) RecordsByID(ctx context.Context, org string, ids []string) (map[string]content.Record, error) {
	records, _, err := s.LookupRecordsByID(ctx, nil, org, ids)
	return records, err
}

// LookupRecordsByID also reads Corpus visibility when both stores share the
// same database. Other Corpus stores remain responsible for their own checks.
func (s RecordStore) LookupRecordsByID(ctx context.Context, corpora corpus.Store, org string, ids []string) (map[string]content.Record, map[string]error, error) {
	out := make(map[string]content.Record, len(ids))
	if len(ids) == 0 {
		return out, nil, nil
	}
	args := []any{org, ids}
	acl := visibilityPredicate(ctx, &args, "records")
	sql := recordSQL
	var visible map[string]error
	if sharesCatalogPool(corpora, s.Pool) {
		visible = make(map[string]error)
		sql = "SELECT " + recordColumnsSQL + ",c.archived," + effectiveRetrievalSQL +
			" FROM records LEFT JOIN corpora c ON (c.organization,c.id)=(records.organization,records.corpus_id)"
	}
	rows, err := database(ctx, s.Pool).Query(ctx, sql+" WHERE records.organization=$1 AND records.id=ANY($2::text[])"+acl, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r content.Record
		var archived *bool
		var cfg []byte
		targets := recordTargets(&r)
		if visible != nil {
			targets = append(targets, &archived, &cfg)
		}
		if err = rows.Scan(targets...); err != nil {
			return nil, nil, err
		}
		if _, known := visible[r.Source.CorpusID]; visible != nil && !known {
			var err error
			if archived == nil {
				err = corpus.ErrNotFound
			} else {
				var retrieval corpus.Retrieval
				err = json.Unmarshal(cfg, &retrieval)
				if err == nil && *archived {
					err = corpus.ErrNotFound
				}
			}
			visible[r.Source.CorpusID] = err
		}
		out[r.ID] = r
	}
	return out, visible, rows.Err()
}

// catalogTimeSQL maps undated Records below every finite acceptance timestamp.
// The matching expression index permits one tuple seek across dated and undated
// pages, without an OR predicate that scans earlier pages.
const catalogTimeSQL = "coalesce(current_accepted_at,'-infinity'::timestamptz)"

// PostgreSQL dates lie on a microsecond lattice. Ceil either bound so >= and <
// preserve their meaning when the RFC3339 input has nanosecond precision.
func catalogBound(t time.Time) time.Time {
	micro := t.Truncate(time.Microsecond)
	if !micro.Equal(t) {
		micro = micro.Add(time.Microsecond)
	}
	return micro
}

func catalogRange(q content.RecordQuery, args *[]any) string {
	where := "records.organization=$1 AND records.corpus_id=$2"
	if len(q.CorpusIDs) == 1 {
		(*args)[1] = q.CorpusIDs[0]
	} else if len(q.CorpusIDs) > 1 {
		(*args)[1] = q.CorpusIDs
		where = "records.organization=$1 AND records.corpus_id=ANY($2::text[])"
	}
	corpusSQL := "$2"
	if len(q.CorpusIDs) > 1 {
		corpusSQL = "records.corpus_id"
	}
	return where + catalogPredicates(q, args, corpusSQL)
}

func catalogPredicates(q content.RecordQuery, args *[]any, corpusSQL string) string {
	// The scalar primary-key lookup preserves the ordered plan even without
	// corpus statistics. A bound corpus needs only one archive check per page.
	where := " AND NOT COALESCE((SELECT c.archived FROM corpora c WHERE c.organization=$1 AND c.id=" + corpusSQL + "),false)"
	where += catalogMetadata(q, args)
	if q.AcceptedAfter != nil || q.AcceptedBefore != nil {
		where += " AND current_accepted_at IS NOT NULL"
	}
	if q.AcceptedAfter != nil {
		*args = append(*args, catalogBound(*q.AcceptedAfter))
		where += fmt.Sprintf(" AND %s >= $%d", catalogTimeSQL, len(*args))
	}
	if q.AcceptedBefore != nil {
		*args = append(*args, catalogBound(*q.AcceptedBefore))
		where += fmt.Sprintf(" AND %s < $%d", catalogTimeSQL, len(*args))
	}
	return where
}

// Records reads one keyset page, defaulting to the original byte-wise ID order.
func (s RecordStore) Records(ctx context.Context, org, corpusID string, q content.RecordQuery) ([]content.Record, error) {
	if len(q.Metadata) > 0 {
		return s.metadataRecords(ctx, org, corpusID, q)
	}
	q.CorpusIDs = union(q.CorpusIDs, nil)
	args := []any{org, corpusID}
	where := ""
	if len(q.CorpusIDs) > 1 {
		args[1] = q.CorpusIDs
		where = "records.organization=$1 AND records.corpus_id=requested.corpus_id" + catalogPredicates(q, &args, "requested.corpus_id")
	} else {
		where = catalogRange(q, &args)
	}
	cursor, order := catalogCursor(q, &args)
	where += cursor + visibilityPredicate(ctx, &args, "records")
	args = append(args, q.Limit)
	// Each corpus contributes at most one page. The outer merge can never
	// sort the corpus; its input is bounded by the requested corpus count.
	limit := fmt.Sprintf("$%d", len(args))
	cte, page := catalogWindowParts(catalogColumns, where, order, limit, q.Modality)
	sql := cte + page
	if len(q.CorpusIDs) > 1 {
		// Share the organization-wide conflict probe across all lateral pages.
		sql = cte + `SELECT page.* FROM unnest($2::text[]) AS requested(corpus_id) CROSS JOIN LATERAL (` + page + `) page ORDER BY ` + order + ` LIMIT ` + limit
	}
	rows, err := database(ctx, s.Pool).Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	records := []content.Record{}
	for rows.Next() {
		var r content.Record
		if err = rows.Scan(&r.ID, &r.Source.CorpusID, &r.Source.Namespace, &r.Source.RecordKey, &r.Withdrawn, &r.CurrentVersionID, &r.CurrentAcceptedAt); err != nil {
			return nil, err
		}
		records = append(records, r)
	}
	return records, rows.Err()
}

// RecordsByModality offers the routed catalog its canonical modality seek.
func (s RecordStore) RecordsByModality(ctx context.Context, org, corpusID string, q content.RecordQuery) ([]content.Record, error) {
	return s.Records(ctx, org, corpusID, q)
}

func catalogWindow(columns, where, order, limit, modality string) string {
	cte, page := catalogWindowParts(columns, where, order, limit, modality)
	return cte + page
}

// catalogWindowParts seeks the populated and pending masks separately so neither
// branch hides the other's partial index. Both use the same cursor and cap
// before merging. Coverage and eligibility still fence each admitted Record.
func catalogWindowParts(columns, where, order, limit, modality string) (cte, page string) {
	selectRows := "SELECT " + columns + " FROM records WHERE " + where
	ordered := " ORDER BY " + order + " LIMIT " + limit
	bit := catalogModalityBit(modality)
	if bit == 0 {
		return "", selectRows + ordered
	}
	// Below the cutoff conflict_keys contains the full set for the Organization.
	// Reuse it for both the populated-mask exclusion and the conflict seeks.
	const sparseConflict = "COALESCE(records.current_version_id = ANY(ARRAY(SELECT version_id FROM conflict_keys)),false)"
	populated := selectRows + " AND " + recordModalityBitSQL(bit) + " AND NOT " + sparseConflict + catalogServedModality(false, "")
	fallback := catalogServedModality(false, catalogModalityMembership(bit, false))
	pending := selectRows + " AND records.current_modality_mask IS NULL" + fallback
	// Drive ambiguous populated masks from the conflict keys instead of
	// walking the catalog to prove most corpora have none.
	conflicted := `SELECT candidate.* FROM conflict_keys conflict CROSS JOIN LATERAL (` +
		selectRows + ` AND records.current_version_id=conflict.version_id
 AND records.current_modality_mask IS NOT NULL` + fallback + ` OFFSET 0) candidate` + ordered
	// A dense conflict branch must check every routed segmentation before it
	// can sort its first page. Bound the probe, then use the ordinary catalog
	// order and test conflict membership by primary key only as rows are read.
	const conflictProbeLimit = "129"
	const conflictKeys = `SELECT version_id FROM record_modality_conflicts WHERE organization=$1 ORDER BY version_id LIMIT ` + conflictProbeLimit
	const dense = "(SELECT count(*)=" + conflictProbeLimit + " FROM conflict_keys)"
	sparseArms := "(" + populated + ordered + ") UNION ALL (" + pending + ordered + ") UNION ALL (" + conflicted + ")"
	populatedMatch := recordModalityBitSQL(bit) + catalogServedModality(false, "")
	if modality == content.ModalityAudio {
		// Find stale populated masks by starting from their audio Blob Parts.
		// The other branches handle NULL, conflicted and audio masks.
		blob := `SELECT * FROM (SELECT candidate.* FROM (
 SELECT DISTINCT version_id FROM version_blob_parts WHERE organization=$1 AND lower(media_type) LIKE 'audio/%'
 ) audio JOIN record_versions av ON (av.organization,av.id)=($1,audio.version_id)
 CROSS JOIN LATERAL (` + selectRows + ` AND records.id=av.record_id AND records.current_version_id=av.id
 AND records.current_modality_mask IS NOT NULL AND NOT ` + recordModalityBitSQL(bit) + " AND NOT " + sparseConflict +
			catalogServedModality(false, "") + " OFFSET 0) candidate) stale_audio" + ordered
		sparseArms += " UNION ALL (" + blob + ")"
		populatedMatch = "(" + recordModalityBitSQL(bit) + " OR " + recordAudioPartSQL + ")" + catalogServedModality(false, "")
	}
	sparse := "SELECT * FROM (" + sparseArms + ") AS sparse"
	conflictPoint := `COALESCE((SELECT true FROM record_modality_conflicts conflict
 WHERE (conflict.organization,conflict.version_id)=(records.organization,records.current_version_id)),false)`
	densePage := selectRows + " AND " + dense + " AND (CASE WHEN records.current_modality_mask IS NULL OR " +
		conflictPoint + " THEN true" + fallback + " ELSE " + populatedMatch + " END)" + ordered
	return "WITH conflict_keys AS MATERIALIZED (" + conflictKeys + ") ", "SELECT * FROM ((" + sparse + " WHERE NOT " + dense + ordered +
		") UNION ALL (" + densePage + ")) AS modality_page" + ordered
}

// catalogCursor is shared by ordered windows and candidate pages, so the
// adaptive path preserves the unfiltered catalog's exclusive tuple seek.
func catalogCursor(q content.RecordQuery, args *[]any) (where, order string) {
	order = `id COLLATE "C"`
	if q.Order == content.AcceptedAtDesc {
		order = catalogTimeSQL + ` DESC,id COLLATE "C" DESC`
		if q.AfterID != "" {
			after := pgtype.Timestamptz{InfinityModifier: pgtype.NegativeInfinity, Valid: true}
			if q.AfterAcceptedAt != nil {
				after = pgtype.Timestamptz{Time: *q.AfterAcceptedAt, Valid: true}
			}
			*args = append(*args, after, q.AfterID)
			if q.AfterVersionID == "" {
				where += fmt.Sprintf(` AND (%s,id COLLATE "C") < ($%d,$%d)`, catalogTimeSQL, len(*args)-1, len(*args))
			} else {
				*args = append(*args, q.AfterVersionID)
				where += fmt.Sprintf(` AND (%s,id COLLATE "C",coalesce(current_version_id,'') COLLATE "C") < ($%d,$%d,$%d)`, catalogTimeSQL, len(*args)-2, len(*args)-1, len(*args))
			}
		}
	} else {
		*args = append(*args, q.AfterID)
		if q.AfterVersionID == "" {
			where += fmt.Sprintf(` AND id > $%d COLLATE "C"`, len(*args))
		} else {
			*args = append(*args, q.AfterVersionID)
			where += fmt.Sprintf(` AND (id COLLATE "C",coalesce(current_version_id,'') COLLATE "C") > ($%d,$%d)`, len(*args)-1, len(*args))
		}
	}
	return where, order
}

func (s RecordStore) CountRecords(ctx context.Context, org, corpusID string, q content.RecordQuery) (int64, error) {
	args := []any{org, corpusID}
	var count int64
	where := catalogRange(q, &args)
	where += visibilityPredicate(ctx, &args, "records") + catalogModality(q.Modality, false)
	err := database(ctx, s.Pool).QueryRow(ctx, "SELECT count(*) FROM records WHERE "+where, args...).Scan(&count)
	return count, err
}

// Resolve expands immutable Record-target Relations against canonical
// currentness, baseline availability and authorization. Missing, unready,
// withdrawn, quarantined and inaccessible targets all resolve to "unavailable"
// with no target IDs.
func (s RecordStore) Resolve(ctx context.Context, scope corpus.Scope, relations []content.Relation) ([]content.ResolvedRelation, error) {
	if err := checkRelationTargets(scope, relations); err != nil {
		return nil, err
	}
	return s.resolve(ctx, scope, relations)
}

func (s RecordStore) resolve(ctx context.Context, scope corpus.Scope, relations []content.Relation) ([]content.ResolvedRelation, error) {
	resolved := make([]content.ResolvedRelation, len(relations))
	var corpora, namespaces, keys []string
	var positions []int32
	for i, relation := range relations {
		resolved[i] = content.ResolvedRelation{Source: relation, Status: "unavailable"}
		target := relation.Target
		if scope.Contains(target.CorpusID) {
			corpora = append(corpora, target.CorpusID)
			namespaces = append(namespaces, target.Namespace)
			keys = append(keys, target.RecordKey)
			positions = append(positions, int32(i))
		}
	}
	if len(positions) == 0 {
		return resolved, nil
	}
	args := []any{scope.Organization, corpora, namespaces, keys, positions}
	acl := visibilityPredicate(ctx, &args, "r")
	rows, err := database(ctx, s.Pool).Query(ctx, `SELECT x.pos,r.id,r.current_version_id
 FROM unnest($2::text[],$3::text[],$4::text[],$5::int[]) AS x(corpus_id,namespace,record_key,pos)
 JOIN records r ON r.organization=$1 AND (r.corpus_id,r.namespace,r.record_key)=(x.corpus_id,x.namespace,x.record_key)
 JOIN record_versions v ON (v.organization,v.id)=(r.organization,r.current_version_id)
 WHERE `+eligibleVersionSQL+` AND NOT EXISTS(SELECT 1 FROM corpora c WHERE c.organization=r.organization AND c.id=r.corpus_id AND c.archived)`+acl, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var i int
		var recordID, versionID string
		if err := rows.Scan(&i, &recordID, &versionID); err != nil {
			return nil, err
		}
		resolved[i].Status = "available"
		resolved[i].TargetRecordID = recordID
		resolved[i].TargetVersionID = versionID
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return resolved, nil
}

// ResolveBatch shares the query across Versions while keeping an unencodable
// target's failure local to its Version.
func (s RecordStore) ResolveBatch(ctx context.Context, scope corpus.Scope, groups [][]content.Relation) ([]content.RelationRead, error) {
	var relations []content.Relation
	out := make([]content.RelationRead, len(groups))
	for i, group := range groups {
		out[i].Err = checkRelationTargets(scope, group)
		if out[i].Err == nil {
			relations = append(relations, group...)
		}
	}
	resolved, err := s.resolve(ctx, scope, relations)
	if err != nil {
		return nil, err
	}
	for i, group := range groups {
		if out[i].Err == nil {
			n := len(group)
			out[i].Relations = resolved[:n:n]
			resolved = resolved[n:]
		}
	}
	return out, nil
}

func checkRelationTargets(scope corpus.Scope, relations []content.Relation) error {
	for _, r := range relations {
		target := r.Target
		if !scope.Contains(target.CorpusID) {
			continue
		}
		for _, field := range [...]string{target.CorpusID, target.Namespace, target.RecordKey} {
			if !utf8.ValidString(field) || strings.IndexByte(field, 0) >= 0 {
				return errors.New("relation target cannot be encoded as PostgreSQL text")
			}
		}
	}
	return nil
}
