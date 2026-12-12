package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
	"github.com/jackc/pgx/v5"
)

type scannedVectorSpaceDescription struct {
	row       generationRow
	eligible  *bool
	routed    bool
	described map[string]describedSpace
}

// DescribeVectorSpaces reads only registry metadata and projection presence.
// Coverage counting belongs to a background refresh, never this request.
// The routed generation, every space's registry row and owner presence, and
// the Corpus eligibility probe come from one statement: one round trip and
// one snapshot per Corpus.
func (s SpaceStore) DescribeVectorSpaces(ctx context.Context, org, corpusID string) (content.Generation, []content.SpaceCoverage, error) {
	scanned, err := s.readDescriptions(ctx, org, []string{corpusID})
	if err != nil {
		return content.Generation{}, nil, err
	}
	return s.finalizeVectorSpaceDescription(ctx, org, corpusID, scanned[0])
}

// Repeated seeks in the owner probe can look expensive to PostgreSQL
// before the background indexes are ready. Compiling that plan can cost
// more than a second even when the owner gate stops at the first row.
// A pool batch owns one implicit transaction. Scope the setting to that
// transaction and leave a caller's audit transaction unchanged.
func (s SpaceStore) readDescriptions(ctx context.Context, org string, ids []string) ([]scannedVectorSpaceDescription, error) {
	db := database(ctx, s.Pool)
	batch := &pgx.Batch{}
	if db == s.Pool {
		// This batch has no explicit BEGIN. SET LOCAL would also
		// produce a no_active_sql_transaction warning on PostgreSQL.
		batch.Queue(`SELECT set_config('jit','off',true)`)
	}
	args := []any{org, ""}
	sql := describeVectorSpacesSQL(ctx, &args)
	scanned := make([]scannedVectorSpaceDescription, len(ids))
	for i, id := range ids {
		params := slices.Clone(args)
		params[1] = id
		batch.Queue(sql, params...).Query(func(rows pgx.Rows) error {
			var err error
			scanned[i], err = scanVectorSpaceDescription(rows)
			return err
		})
	}
	return scanned, db.SendBatch(ctx, batch).Close()
}

// DescribeVectorSpacesBatch describes multiple Corpora's vector spaces in one
// pipelined database round trip via pgx.Batch, preserving exact parity with
// DescribeVectorSpaces (including mixed-case generation JSON and eligibility
// fallbacks, which run only after the batch connection is released).
func (s SpaceStore) DescribeVectorSpacesBatch(ctx context.Context, org string, corpusIDs []string) (map[string]content.Generation, map[string][]content.SpaceCoverage, error) {
	gens := make(map[string]content.Generation, len(corpusIDs))
	spaces := make(map[string][]content.SpaceCoverage, len(corpusIDs))
	if len(corpusIDs) == 0 {
		return gens, spaces, nil
	}
	unique := make([]string, 0, len(corpusIDs))
	seen := make(map[string]struct{}, len(corpusIDs))
	for _, corpusID := range corpusIDs {
		if _, ok := seen[corpusID]; ok {
			continue
		}
		seen[corpusID] = struct{}{}
		unique = append(unique, corpusID)
	}
	scanned, err := s.readDescriptions(ctx, org, unique)
	if err != nil {
		return nil, nil, err
	}
	for i, corpusID := range unique {
		g, cov, err := s.finalizeVectorSpaceDescription(ctx, org, corpusID, scanned[i])
		if err != nil {
			return nil, nil, err
		}
		gens[corpusID] = g
		spaces[corpusID] = cov
	}
	return gens, spaces, nil
}

func scanVectorSpaceDescription(rows pgx.Rows) (scannedVectorSpaceDescription, error) {
	sc := scannedVectorSpaceDescription{described: map[string]describedSpace{}}
	for rows.Next() {
		var d describedSpace
		var id *string
		targets := append(sc.row.targets(), &id)
		targets = append(targets, spaceMetadataTargets(&d.coverage)...)
		if err := rows.Scan(append(targets, &d.present, &sc.eligible)...); err != nil {
			rows.Close()
			return sc, err
		}
		sc.routed = true
		if id != nil {
			d.coverage.ID = *id
			sc.described[*id] = d
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return sc, err
	}
	return sc, nil
}

func (s SpaceStore) finalizeVectorSpaceDescription(ctx context.Context, org, corpusID string, sc scannedVectorSpaceDescription) (content.Generation, []content.SpaceCoverage, error) {
	if !sc.routed {
		return content.Generation{}, nil, notFound(pgx.ErrNoRows)
	}
	g, err := sc.row.decode()
	if err != nil {
		return g, nil, notFound(err)
	}
	eligible := sc.eligible
	out := []content.SpaceCoverage{}
	for _, id := range g.VectorSpaces() {
		d, ok := sc.described[id]
		if !ok {
			// PostgreSQL lists the spaces from canonical JSON keys; a
			// generation whose stored keys only Go's decoder matches is
			// described space by space instead.
			if d, err = s.describeSpace(ctx, org, corpusID, g, id); err != nil {
				return g, nil, err
			}
		}
		c := d.coverage
		c.CoverageUnknown = true
		c.GenerationRole = content.SpaceEvaluation
		if g.Serves(id) {
			c.GenerationRole = content.SpaceServed
		}
		// Owner presence preserves independent evaluation routing without a
		// segment count. Legacy engine spaces keep generation routing.
		if c.OwnerPluginID != "" {
			presence := int64(0)
			if d.present != nil && *d.present {
				c.GenerationRole = content.SpaceServed
				presence = 1
			}
			c.ServingSegments = &presence
		}
		out = append(out, c)
	}
	// A missing served owner can mean rebuilding or an empty Corpus. Read
	// current eligibility only in this case; never use old coverage totals.
	for _, c := range out {
		if c.GenerationRole != content.SpaceServed || c.ServingSegments == nil || *c.ServingSegments != 0 {
			continue
		}
		if eligible == nil {
			// The statement evaluated eligibility from PostgreSQL's reading
			// of the generation roles; read it now if Go's reading differs.
			present := false
			args := []any{org, corpusID}
			sql := presenceVisibility(ctx, corpusEligibilityPresenceSQL, &args)
			if err = database(ctx, s.Pool).QueryRow(ctx, sql, args...).Scan(&present); err != nil {
				return g, nil, err
			}
			eligible = &present
		}
		for i := range out {
			out[i].CorpusEmpty = !*eligible
		}
		break
	}
	return g, out, nil
}

type describedSpace struct {
	coverage content.SpaceCoverage
	present  *bool
}

// describeSpace reads one space's registry row and owner presence. Presence
// selects the owner's served space from g as Go decoded it: its spaces and
// ingestion routing are passed re-encoded with canonical keys, which the
// stored generation's JSON selectors would otherwise miss.
func (s SpaceStore) describeSpace(ctx context.Context, org, corpusID string, g content.Generation, id string) (describedSpace, error) {
	var d describedSpace
	d.coverage.ID = id
	err := database(ctx, s.Pool).QueryRow(ctx, `SELECT `+spaceMetadataSQL+` FROM vector_spaces vs WHERE vs.id=$1`, id).
		Scan(spaceMetadataTargets(&d.coverage)...)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return d, err
	}
	if d.coverage.OwnerPluginID == "" {
		return d, nil
	}
	spaces, err := json.Marshal(append([]content.GenerationSpace{}, g.Spaces...))
	if err != nil {
		return d, err
	}
	routing, err := json.Marshal(g.IngestionRouting)
	if err != nil {
		return d, err
	}
	present := false
	// Unprepared pgx modes encode []byte as bytea. These parameters
	// are JSON text even when the server does not describe their types.
	args := []any{org, corpusID, g.ID, d.coverage.OwnerPluginID, id, string(spaces), string(routing)}
	decoded := `(SELECT eg.id,eg.space_id,eg.coverage_routed,$7::jsonb AS ingestion_routing,$6::jsonb AS spaces FROM ` + effectiveGenerationsSQL + ` eg)`
	sql := presenceVisibility(ctx, spaceOwnerPresence(decoded, "$3", "$4", "$5"), &args)
	err = database(ctx, s.Pool).QueryRow(ctx, sql, args...).Scan(&present)
	d.present = &present
	return d, err
}

// The only variable part of the description is whether both presence
// probes need a visibility predicate. Keep caller values out of the SQL.
var (
	allSpacesDescriptionSQL     = buildSpaceDescriptionSQL("", "")
	visibleSpacesDescriptionSQL = buildSpaceDescriptionSQL(
		" AND "+recordVisibilitySQL("r", "$3"), " AND "+recordVisibilitySQL("r", "$4"))
)

func describeVectorSpacesSQL(ctx context.Context, args *[]any) string {
	principals, enforced := visibility.Principals(ctx)
	if !enforced {
		return allSpacesDescriptionSQL
	}
	*args = append(*args, principals, principals)
	return visibleSpacesDescriptionSQL
}

// buildSpaceDescriptionSQL reads the generation routed for Corpus $2 of
// Organization $1, then one row per space it carries (content.Generation's
// VectorSpaces, from the same JSON): the registry row, whether
// the generation serves the space (content.Generation's Serves), and owner
// presence. Every row carries Corpus eligibility, evaluated once and only
// when a served owner is absent. An unregistered space keeps zero metadata.
func buildSpaceDescriptionSQL(ownerFilter, eligibilityFilter string) string {
	const spaces = `(CASE WHEN jsonb_typeof(routed.spaces)='array' THEN routed.spaces ELSE '[]' END)`
	const projected = `(routed.spaces_projected AND jsonb_array_length(` + spaces + `)>0)`
	presence := filterPresence(spaceOwnerPresence(effectiveGenerationsSQL, "routed.id", "vs.owner_plugin_id", "listed.id"), ownerFilter)
	eligibility := filterPresence(corpusEligibilityPresenceSQL, eligibilityFilter)
	return `WITH routed AS MATERIALIZED (` + routedGenerationQuerySQL + `
), listed AS MATERIALIZED (
 SELECT l.id FROM routed CROSS JOIN LATERAL (
  SELECT COALESCE(e.sp->>'id','') AS id FROM jsonb_array_elements(` + spaces + `) e(sp) WHERE ` + projected + `
  UNION ALL SELECT routed.space_id WHERE NOT ` + projected + `
 ) l
), described AS MATERIALIZED (
 SELECT listed.id,` + spaceMetadataSQL + `,
 COALESCE((SELECT e.sp->>'role'='served' FROM jsonb_array_elements(` + spaces + `) WITH ORDINALITY e(sp,ord)
  WHERE COALESCE(e.sp->>'id','')=listed.id AND COALESCE(e.sp->>'role','')<>'' ORDER BY e.ord LIMIT 1),listed.id=routed.space_id) AS served,
 CASE WHEN vs.owner_plugin_id<>'' THEN (` + presence + `) END AS present
 FROM (SELECT DISTINCT id FROM listed) listed CROSS JOIN routed LEFT JOIN vector_spaces vs ON vs.id=listed.id
)
SELECT ` + routedColumnsSQL + `,d.id,` + spaceMetadataColumns("d") + `,d.present,
 CASE WHEN EXISTS(SELECT 1 FROM described absent WHERE absent.served AND absent.present IS FALSE) THEN (` + eligibility + `) END
FROM routed LEFT JOIN described d ON true`
}

// spaceMetadataSQL selects registry row vs, which a left join may leave
// absent, as spaceMetadataTargets scans it: zero values for a missing row.
const spaceMetadataSQL = `vs.manifest,COALESCE(vs.name,'') AS name,COALESCE(vs.version,'') AS version,COALESCE(vs.owner_plugin_id,'') AS owner,COALESCE(vs.owner_plugin_version,'') AS owner_version,COALESCE(vs.model,'') AS model,COALESCE(vs.dimensions,0) AS dimensions,COALESCE(vs.metric,'') AS metric,vs.indexes,vs.query_modalities,COALESCE(vs.role,'') AS role`

// spaceMetadataColumns lists spaceMetadataSQL's columns from relation alias.
func spaceMetadataColumns(alias string) string {
	columns := []string{"manifest", "name", "version", "owner", "owner_version", "model", "dimensions", "metric", "indexes", "query_modalities", "role"}
	for i, column := range columns {
		columns[i] = alias + "." + column
	}
	return strings.Join(columns, ",")
}

func spaceMetadataTargets(c *content.SpaceCoverage) []any {
	return []any{&c.Manifest, &c.Name, &c.Version, &c.OwnerPluginID, &c.OwnerPluginVersion, &c.Model, &c.VectorSpace.Dimensions, &c.Metric, &c.Indexes, &c.QueryModalities, &c.Role}
}

// spaceOwnerPresence reports whether the owner's served projection in the
// generation selects the space for a current eligible Record of Corpus $2;
// generations is the relation the generation's routing settings come from.
// Short-circuit before touching records when the generation neither selects
// the space for that owner nor holds a Corpus rollback gap targeting it, or
// when the generation has no coverage rows at all for that owner plugin.
// Otherwise, intersect projection_coverage_by_generation_plugin and
// records_by_current_version lazily via a recursive B-tree zig-zag skip scan:
// each step seeks strictly past the smaller version_id on the opposite index,
// bounding work to O(min(|corpus records|, |owner coverage|)) instead of
// scanning all records of a large Corpus in a shared generation, and stopping
// at the first eligible served match.
func spaceOwnerPresence(generations, generation, owner, space string) string {
	return `SELECT EXISTS(WITH RECURSIVE zz(p_ver,r_ver) AS (
 SELECT p0.version_id,r0.current_version_id FROM (
  SELECT pc.version_id FROM projection_coverage pc
  WHERE EXISTS(
   SELECT 1 FROM ` + generations + ` gate_g
   WHERE gate_g.id=` + generation + `
   AND (
    COALESCE(
     (SELECT sp->>'id' FROM jsonb_array_elements(CASE WHEN jsonb_typeof(gate_g.spaces)='array' THEN gate_g.spaces ELSE '[]'::jsonb END) sp
      WHERE sp->>'owner_plugin_id'=` + owner + ` AND sp->>'role'='served' LIMIT 1),
     gate_g.space_id
    )=` + space + `
    OR EXISTS(
     SELECT 1 FROM routing_coverage_gaps gap
     JOIN routing_switch_state st ON st.singleton AND st.epoch=gap.epoch
     WHERE gap.organization=$1 AND gap.corpus_id=$2 AND gap.fallback_owner=` + owner + ` AND NULLIF(gap.fallback_space,'')=` + space + `
    )
   )
  )
  AND pc.organization=$1 AND pc.generation_id=` + generation + ` AND pc.plugin_id=` + owner + `
  AND pc.generation_id<>''
  ORDER BY pc.version_id LIMIT 1
 ) p0
 JOIN LATERAL (
  SELECT r.current_version_id FROM records r
  WHERE r.organization=$1 AND r.corpus_id=$2 AND r.current_version_id>=p0.version_id
  ORDER BY r.current_version_id LIMIT 1
 ) r0 ON true
 UNION ALL
 SELECT next_p.version_id,CASE WHEN next_p.version_id=zz.r_ver THEN zz.r_ver ELSE next_r.current_version_id END
 FROM zz
 JOIN LATERAL (
  SELECT pc.version_id FROM projection_coverage pc
  WHERE pc.organization=$1 AND pc.generation_id=` + generation + ` AND pc.plugin_id=` + owner + `
  AND pc.generation_id<>''
  AND pc.version_id>=zz.r_ver AND pc.version_id>zz.p_ver
  ORDER BY pc.version_id LIMIT 1
 ) next_p ON true
 LEFT JOIN LATERAL (
  SELECT r.current_version_id FROM records r
  WHERE next_p.version_id>zz.r_ver
  AND r.organization=$1 AND r.corpus_id=$2 AND r.current_version_id>=next_p.version_id
  ORDER BY r.current_version_id LIMIT 1
 ) next_r ON true
 WHERE next_p.version_id=zz.r_ver OR next_r.current_version_id IS NOT NULL
)
SELECT 1 FROM zz
JOIN LATERAL (
 SELECT r.* FROM records r
 WHERE r.organization=$1 AND r.corpus_id=$2 AND r.current_version_id=zz.p_ver OFFSET 0
) r ON true
JOIN LATERAL (
 SELECT v.* FROM record_versions v
 WHERE (v.organization,v.id)=(r.organization,r.current_version_id) OFFSET 0
) v ON v.record_id=r.id
JOIN LATERAL (
 SELECT 1 FROM projection_coverage pc
 JOIN ` + generations + ` selected_g ON selected_g.id=pc.generation_id
 WHERE (pc.organization,pc.version_id,pc.generation_id,pc.plugin_id)=(v.organization,v.id,` + generation + `,` + owner + `)
 AND ` + effectiveServingSQL("pc", "selected_g") + `
 AND ` + space + `=` + selectedVectorSpaceSQL("pc", "selected_g") + ` OFFSET 0
) pc ON true
WHERE zz.p_ver=zz.r_ver AND ` + eligibleVersionPointSQL + `)`
}

var spaceOwnerPresenceSQL = spaceOwnerPresence(effectiveGenerationsSQL, "$3", "$4", "$5")

const corpusEligibilityPresenceSQL = `SELECT EXISTS(
 SELECT 1 FROM records r JOIN LATERAL (
  SELECT v.* FROM record_versions v
  WHERE (v.organization,v.id)=(r.organization,r.current_version_id) OFFSET 0
 ) v ON true
 WHERE r.organization=$1 AND r.corpus_id=$2 AND ` + eligibleVersionPointSQL + `)`

// Both presence queries end in the closing parenthesis of their EXISTS.
func presenceVisibility(ctx context.Context, sql string, args *[]any) string {
	return filterPresence(sql, visibilityPredicate(ctx, args, "r"))
}

func filterPresence(sql, predicate string) string {
	return strings.TrimSuffix(sql, ")") + predicate + ")"
}
