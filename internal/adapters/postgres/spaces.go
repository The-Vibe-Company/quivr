package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// spacesLock serializes registrations of concurrent api, worker and migrate
// processes.
const spacesLock = 7760001

// RegisterSpaces records the deployment's vector spaces in the registry and
// retires every other one. A space keeps its first owner: another owner is
// content.ErrSpaceOwner, and another model, dimensions or metric under the
// same id is content.ErrSpaceChanged. The owner's version and the role follow
// the deployment.
func (s SpaceStore) RegisterSpaces(ctx context.Context, spaces []content.RegisteredSpace) error {
	tx, err := database(ctx, s.Pool).Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = registerSpaces(ctx, tx, spaces); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// registerSpaces is RegisterSpaces inside tx, which a plugin activation
// commits with its plan.
//
// Under the lock it reads every declared space's registry row in one
// statement, checks the spaces in their given order, and writes them and
// retires the rest in one batch: a fixed number of round trips whatever the
// number of spaces.
func registerSpaces(ctx context.Context, tx pgx.Tx, spaces []content.RegisteredSpace) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, spacesLock); err != nil {
		return err
	}
	spaces, err := keepPromotion(ctx, tx, spaces)
	if err != nil {
		return err
	}
	ids := make([]string, len(spaces))
	for i, sp := range spaces {
		ids[i] = sp.ID
	}
	current, err := registeredSpaces(ctx, tx, spaces)
	if err != nil {
		return err
	}
	batch := &pgx.Batch{}
	// written is what this call wrote to each id so far: a later entry with
	// the same id meets the row the earlier one left.
	written := make(map[string]*registeredRow, len(spaces))
	for i, sp := range spaces {
		// The index setting is deployment configuration, not part of the
		// space: it changes in place and applies to generations built later.
		var index []byte
		if sp.Index != nil {
			if index, err = json.Marshal(sp.Index); err != nil {
				return err
			}
		}
		row := current[i]
		if prior, ok := written[sp.ID]; ok {
			row = *prior
			// An UPDATE keeps the stored manifest; an INSERT stored the first
			// entry's.
			row.sameManifest = current[i].sameManifest
			if !current[i].found {
				row.sameManifest = current[i].sameFirst
			}
		}
		if err = checkSpace(sp, row); err != nil {
			return err
		}
		if !row.found {
			batch.Queue(`INSERT INTO vector_spaces(id,manifest,name,version,owner_plugin_id,owner_plugin_version,model,dimensions,metric,indexes,query_modalities,role,vector_index) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`,
				sp.ID, sp.Manifest, sp.Name, sp.Version, sp.OwnerPluginID, sp.OwnerPluginVersion, sp.Model, sp.Dimensions, sp.Metric, sp.Indexes, sp.QueryModalities, sp.Role, index)
		} else {
			batch.Queue(`UPDATE vector_spaces SET name=$2,version=$3,owner_plugin_id=$4,owner_plugin_version=$5,model=$6,dimensions=$7,metric=$8,indexes=$9,query_modalities=$10,role=$11,vector_index=$12 WHERE id=$1`,
				sp.ID, sp.Name, sp.Version, sp.OwnerPluginID, sp.OwnerPluginVersion, sp.Model, sp.Dimensions, sp.Metric, sp.Indexes, sp.QueryModalities, sp.Role, index)
		}
		written[sp.ID] = &registeredRow{found: true, owner: sp.OwnerPluginID, model: sp.Model, dimensions: sp.Dimensions, metric: sp.Metric}
	}
	batch.Queue(`UPDATE vector_spaces SET role='retired' WHERE NOT (id=ANY($1)) AND role<>'retired'`, ids)
	results := tx.SendBatch(ctx, batch)
	for range batch.Len() {
		if _, err = results.Exec(); err != nil {
			results.Close()
			return err
		}
	}
	return results.Close()
}

// registeredRow is a declared space's registry row as registerSpaces meets
// it.
type registeredRow struct {
	found                   bool
	owner, model, metric    string
	dimensions              int
	sameManifest, sameFirst *bool
}

// registeredSpaces locks and reads the registry row of each of spaces, in
// their order. sameManifest compares the row's manifest and sameFirst the
// first entry's with the same id as jsonb, so key order and spacing never
// count as a change. Lock waits are recognised by the locking column list.
func registeredSpaces(ctx context.Context, tx pgx.Tx, spaces []content.RegisteredSpace) ([]registeredRow, error) {
	out := make([]registeredRow, len(spaces))
	if len(spaces) == 0 {
		return out, nil
	}
	ids := make([]string, len(spaces))
	manifests := make([]json.RawMessage, len(spaces))
	for i, sp := range spaces {
		ids[i], manifests[i] = sp.ID, sp.Manifest
	}
	rows, err := tx.Query(ctx, `WITH req AS (
 SELECT r.id,r.manifest,r.ord FROM unnest($1::text[],$2::jsonb[]) WITH ORDINALITY r(id,manifest,ord)
), vs AS (
 SELECT id,owner_plugin_id,model,dimensions,metric,manifest
 FROM vector_spaces WHERE id=ANY($1) ORDER BY id FOR UPDATE
)
SELECT req.ord,vs.id IS NOT NULL,COALESCE(vs.owner_plugin_id,''),COALESCE(vs.model,''),COALESCE(vs.dimensions,0),COALESCE(vs.metric,''),
 vs.manifest=req.manifest,
 (SELECT f.manifest FROM req f WHERE f.id=req.id ORDER BY f.ord LIMIT 1)=req.manifest
FROM req LEFT JOIN vs ON vs.id=req.id`, ids, manifests)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var ord int
		var r registeredRow
		if err = rows.Scan(&ord, &r.found, &r.owner, &r.model, &r.dimensions, &r.metric, &r.sameManifest, &r.sameFirst); err != nil {
			return nil, err
		}
		if ord < 1 || ord > len(out) {
			return nil, fmt.Errorf("vector space lookup returned entry %d of %d", ord, len(out))
		}
		out[ord-1] = r
	}
	return out, rows.Err()
}

// checkSpace refuses sp when the registry row it meets holds another owner
// or another model, dimensions, metric or description.
func checkSpace(sp content.RegisteredSpace, row registeredRow) error {
	if !row.found {
		return nil
	}
	// A row written before the registry (the built-in space, saved with
	// its first vector) has no description yet: it takes this one.
	described := row.dimensions > 0
	if described && row.owner != sp.OwnerPluginID {
		return &content.SpaceError{Kind: content.ErrSpaceOwner, Space: sp.ID, Detail: fmt.Sprintf("it belongs to %s; a space has exactly one owner, so declare a space of your own", ownerName(row.owner))}
	}
	if described && (row.model != sp.Model || row.dimensions != sp.Dimensions || row.metric != sp.Metric) {
		return &content.SpaceError{Kind: content.ErrSpaceChanged, Space: sp.ID, Detail: fmt.Sprintf("it was registered as %s, %d dimensions, %s; bump the space version to register %s, %d dimensions, %s", row.model, row.dimensions, row.metric, sp.Model, sp.Dimensions, sp.Metric)}
	}
	if row.sameManifest == nil {
		return fmt.Errorf("vector space %s: compare a missing manifest", sp.ID)
	}
	if !*row.sameManifest {
		return &content.SpaceError{Kind: content.ErrSpaceChanged, Space: sp.ID, Detail: "its description differs from the registered one; bump the space version"}
	}
	return nil
}

func ownerName(owner string) string {
	if owner == "" {
		return "the engine"
	}
	return "plugin " + owner
}

// deploymentSpacesSQL is the jsonb list of the registry's served and
// evaluation spaces, served first, that a new generation is built with; NULL
// when nothing is registered.
const deploymentSpacesSQL = `(SELECT jsonb_agg(` + spaceEntrySQL + ` ORDER BY vs.role<>'served',vs.id) FROM vector_spaces vs WHERE vs.role IN ('served','evaluation'))`

// spaceEntrySQL is the generation spaces entry of registry row vs, with its
// index setting when it has one.
const spaceEntrySQL = `(jsonb_build_object('id',vs.id,'metric',vs.metric,'role',vs.role,'owner_plugin_id',vs.owner_plugin_id)||CASE WHEN vs.vector_index IS NULL THEN '{}'::jsonb ELSE jsonb_build_object('index',vs.vector_index) END)`

// carriedSpacesSQL aggregates the registry entries of spaces $2 carried into
// an existing generation whose shard count is $3. Each entry records that
// count in place of the registry's, and none when $3 keeps one tenant, so a
// later deployment shard_count never re-shards a built generation.
const carriedSpacesSQL = `(SELECT jsonb_agg(CASE WHEN NOT c.e ? 'index' THEN c.e
 WHEN $3::int>1 THEN jsonb_set(c.e,'{index,shard_count}',to_jsonb($3::int))
 ELSE c.e #- '{index,shard_count}' END ORDER BY vs.id)
 FROM vector_spaces vs CROSS JOIN LATERAL (SELECT ` + spaceEntrySQL + ` AS e) c WHERE vs.id=ANY($2))`

// servedSpaceSQL is the registry's served space; NULL when none is registered.
const servedSpaceSQL = `(SELECT vs.id FROM vector_spaces vs WHERE vs.role='served' ORDER BY vs.owner_plugin_id IS DISTINCT FROM (SELECT pr.plugin_id FROM active_pipeline_plan ap JOIN pipeline_plan_roles r ON r.plan_id=ap.plan_id AND r.role IN('ingestion','ingestion-default') JOIN plugin_registrations pr ON pr.id=r.registration_id),vs.id LIMIT 1)`

// scanSpaces decodes a generation's spaces.
func scanSpaces(raw []byte) ([]content.GenerationSpace, error) {
	var spaces []content.GenerationSpace
	if len(raw) == 0 {
		return nil, nil
	}
	err := json.Unmarshal(raw, &spaces)
	return spaces, err
}

// VectorSpaces lists the spaces the Corpus's routed generation carries, as
// the registry describes them, with the current segments that hold a vector
// in each, and the total of current segments the generation projects. A
// Corpus above the scan limit gets content.ErrCoverageDeferred without being
// counted.
func (s SpaceStore) VectorSpaces(ctx context.Context, org, corpusID string) (content.Generation, []content.SpaceCoverage, int64, error) {
	if _, enforced := visibility.Principals(ctx); enforced {
		g, spaces, err := s.DescribeVectorSpaces(ctx, org, corpusID)
		return g, spaces, 0, err
	}
	g, err := (ProjectionStore{Pool: s.Pool}).Generation(ctx, org, corpusID)
	if err != nil {
		return g, nil, 0, notFound(err)
	}
	// projection_coverage carries no corpus, so an exact count must visit
	// every Record of the Corpus. corpus_record_totals (at most 16 rows per
	// Corpus) bounds that visit before it starts: past the limit the count
	// would overrun any refresh deadline and hold a backend for all of it.
	// While the totals are still being backfilled they undercount, and the
	// count runs as before.
	if limit := s.coverageScanRecords(); limit > 0 {
		var records int64
		if err = database(ctx, s.Pool).QueryRow(ctx, `SELECT COALESCE(sum(catalog),0)::bigint FROM corpus_record_totals WHERE organization=$1 AND corpus_id=$2`, org, corpusID).Scan(&records); err != nil {
			return g, nil, 0, err
		}
		if records > limit {
			return g, nil, 0, fmt.Errorf("%w: %d records, limit %d", content.ErrCoverageDeferred, records, limit)
		}
	}
	// Aggregate at the Version/segmentation level using segmentations.segment_count
	// (falling back to counting segments for pre-migration rows) and per-file
	// bit_count(compact_embedding_coverage.covered), resolving effectiveGenerationsSQL
	// and rollback gaps once for the generation. Composite-key seeks keep work
	// bounded even when freshly indexed data has stale statistics, and every
	// count still comes from one database snapshot.
	rows, err := database(ctx, s.Pool).Query(ctx, `WITH gen AS MATERIALIZED (
 SELECT g.id,g.coverage_routed,g.ingestion_routing
 FROM `+effectiveGenerationsSQL+` g
 WHERE g.id=$3
), org AS MATERIALIZED (
 SELECT id FROM storage_organizations WHERE organization=$1
), gaps AS MATERIALIZED (
 SELECT st.epoch FROM routing_switch_state st
 WHERE st.singleton AND EXISTS(
  SELECT 1 FROM routing_coverage_gaps gap
  WHERE gap.epoch=st.epoch AND gap.organization=$1
 )
), carried AS MATERIALIZED (
 SELECT sp.id,ss.id AS storage_space_id,`+spaceMetadataSQL+`
 FROM unnest($4::text[]) sp(id)
 LEFT JOIN vector_spaces vs ON vs.id=sp.id
 LEFT JOIN storage_spaces ss ON ss.space_id=sp.id
), current AS MATERIALIZED (
 SELECT pc.version_id,pc.segmentation_id,pc.plugin_id,
  CASE WHEN (
   NOT gen.coverage_routed AND pc.role='served'
   OR gen.coverage_routed AND pc.plugin_id=COALESCE(
    (SELECT NULLIF(gap.fallback_owner,'') FROM gaps JOIN routing_coverage_gaps gap
     ON (gap.epoch,gap.organization,gap.record_id)=(gaps.epoch,r.organization,r.id)
     AND gap.version_id=v.id),
    (SELECT COALESCE(gen.ingestion_routing->'routes'->>COALESCE(NULLIF(ar.source_media_type,''),'text/plain'),gen.ingestion_routing->>'default','')
     FROM accepted_revisions ar
     WHERE (ar.organization,ar.record_id,ar.slot)=(r.organization,r.id,v.slot))
   )
  ) THEN 'served' ELSE 'evaluation' END AS role,
  COALESCE(s.segment_count,(
   SELECT count(*)::integer FROM segments sg
   WHERE sg.organization=pc.organization AND sg.segmentation_id=pc.segmentation_id AND sg.version_id=pc.version_id
  )) AS segments
 FROM gen
 CROSS JOIN records r
 JOIN LATERAL (
  SELECT v.organization,v.id,v.record_id,v.slot,v.baseline_ready,v.quarantined FROM record_versions v
  WHERE (v.organization,v.id)>=(r.organization,r.current_version_id)
  ORDER BY v.organization,v.id LIMIT 1
 ) v ON (v.organization,v.id)=(r.organization,r.current_version_id) AND v.record_id=r.id
 JOIN LATERAL (
  SELECT pc.organization,pc.version_id,pc.segmentation_id,pc.plugin_id,pc.role FROM projection_coverage pc
  WHERE pc.organization=r.organization AND pc.version_id=v.id AND pc.generation_id=gen.id
  OFFSET 0
 ) pc ON true
 JOIN LATERAL (
  SELECT s.organization,s.id,s.segment_count FROM segmentations s
  WHERE (s.organization,s.id)>=(pc.organization,pc.segmentation_id)
  ORDER BY s.organization,s.id LIMIT 1
 ) s ON (s.organization,s.id)=(pc.organization,pc.segmentation_id)
 WHERE r.organization=$1 AND r.corpus_id=$2 AND `+eligibleVersionSQL+`
), owners AS (
 SELECT plugin_id,sum(segments)::bigint AS total,
  COALESCE(sum(segments) FILTER(WHERE role='served'),0)::bigint AS serving
 FROM current WHERE segments>0 GROUP BY plugin_id
), coverage AS (
 SELECT cur.plugin_id,sp.id AS space_id,sum(cov.covered)::bigint AS covered,
  count(*) FILTER(WHERE cov.covered=cur.segments)::bigint AS versions
 FROM current cur
 CROSS JOIN org
 JOIN carried sp ON sp.owner=cur.plugin_id AND sp.storage_space_id IS NOT NULL
 JOIN LATERAL (
  SELECT bit_count(cc.covered)::bigint AS covered
  FROM (SELECT ef.organization_id,ef.segmentation_id,ef.space_id,ef.id FROM embedding_files ef
   WHERE (ef.organization_id,ef.segmentation_id,ef.space_id)>=(org.id,cur.segmentation_id,sp.storage_space_id)
   ORDER BY ef.organization_id,ef.segmentation_id,ef.space_id LIMIT 1) ef
  JOIN LATERAL (SELECT cc.organization_id,cc.file_id,cc.generation_id,cc.covered FROM compact_embedding_coverage cc
   WHERE (cc.organization_id,cc.file_id,cc.generation_id)>=(ef.organization_id,ef.id,$3)
   ORDER BY cc.organization_id,cc.file_id,cc.generation_id LIMIT 1) cc
   ON (cc.organization_id,cc.file_id,cc.generation_id)=(ef.organization_id,ef.id,$3)
  WHERE (ef.organization_id,ef.segmentation_id,ef.space_id)=(org.id,cur.segmentation_id,sp.storage_space_id)
 ) cov ON cov.covered>0
 WHERE cur.segments>0
 GROUP BY cur.plugin_id,sp.id
)
SELECT sp.id,COALESCE(vec.covered,0)::bigint,COALESCE(p.total,0)::bigint,
 COALESCE(p.serving,0)::bigint,COALESCE(vec.versions,0)::bigint,
 (SELECT COALESCE(sum(serving),0)::bigint FROM owners),
 `+spaceMetadataColumns("sp")+`
FROM carried sp LEFT JOIN owners p ON p.plugin_id=sp.owner
 LEFT JOIN coverage vec ON vec.plugin_id=sp.owner AND vec.space_id=sp.id`, org, corpusID, g.ID, g.VectorSpaces())
	if err != nil {
		return g, nil, 0, err
	}
	type counts struct {
		covered, total, serving, versions int64
		space                             content.SpaceCoverage
	}
	bySpace := make(map[string]counts)
	var total int64
	for rows.Next() {
		var id string
		var c counts
		if err = rows.Scan(append([]any{&id, &c.covered, &c.total, &c.serving, &c.versions, &total}, spaceMetadataTargets(&c.space)...)...); err != nil {
			rows.Close()
			return g, nil, 0, err
		}
		bySpace[id] = c
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return g, nil, 0, err
	}
	out := []content.SpaceCoverage{}
	for _, id := range g.VectorSpaces() {
		// The counting statement read each carried space's registry row.
		counts := bySpace[id]
		c := counts.space
		c.ID = id
		c.GenerationRole = content.SpaceEvaluation
		if g.Serves(id) {
			c.GenerationRole = content.SpaceServed
		}
		c.Segments, c.VersionsCovered = counts.covered, counts.versions
		c.TotalSegments = &counts.total
		if c.OwnerPluginID == "" {
			counts.serving = total
		}
		c.ServingSegments = &counts.serving
		out = append(out, c)
	}
	slices.SortStableFunc(out, func(a, b content.SpaceCoverage) int {
		if a.GenerationRole == b.GenerationRole {
			return 0
		}
		if a.GenerationRole == content.SpaceServed {
			return -1
		}
		return 1
	})
	return g, out, total, nil
}

// RegisteredSpaces lists the vector space registry.
func (s SpaceStore) RegisteredSpaces(ctx context.Context) ([]content.RegisteredSpace, error) {
	rows, err := database(ctx, s.Pool).Query(ctx, `SELECT id,manifest,name,version,owner_plugin_id,owner_plugin_version,model,dimensions,metric,indexes,query_modalities,role FROM vector_spaces ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []content.RegisteredSpace{}
	for rows.Next() {
		var sp content.RegisteredSpace
		if err = rows.Scan(&sp.ID, &sp.Manifest, &sp.Name, &sp.Version, &sp.OwnerPluginID, &sp.OwnerPluginVersion, &sp.Model, &sp.Dimensions, &sp.Metric, &sp.Indexes, &sp.QueryModalities, &sp.Role); err != nil {
			return nil, err
		}
		out = append(out, sp)
	}
	return out, rows.Err()
}

// DefaultCoverageScanRecords is the most Records an exact coverage count
// visits when SpaceStore.CoverageScanRecords is zero: well inside the one
// minute refresh deadline at a few tens of microseconds per Record.
const DefaultCoverageScanRecords int64 = 1_000_000

// SpaceStore persists vector space registrations and coverage.
type SpaceStore struct {
	Pool *pgxpool.Pool
	// CoverageScanRecords caps the Records VectorSpaces counts coverage
	// over; a larger Corpus gets content.ErrCoverageDeferred. Zero means
	// DefaultCoverageScanRecords and a negative value removes the cap.
	CoverageScanRecords int64
}

func (s SpaceStore) coverageScanRecords() int64 {
	if s.CoverageScanRecords == 0 {
		return DefaultCoverageScanRecords
	}
	return s.CoverageScanRecords
}
