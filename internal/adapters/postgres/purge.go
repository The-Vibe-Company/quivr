package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// abandonedGenerationsSQL selects (Organization, Corpus, generation) triples
// that can never be routed again. A route only switches to the target of a
// running Operation, a terminal Operation never runs again (a rerun is a new
// Operation with a new generation), and routes are never deleted, so a
// routed Corpus never falls back to the default generation, nor to a former
// default (default_until set): a Corpus served by one when the default moved
// was routed to it, and a Corpus created later never followed it. A native
// tenant has a Corpus-owned generation even when seeded at creation.
var abandonedGenerationsSQL = `SELECT o.organization,o.corpus_id,o.target_generation_id FROM operations o
WHERE o.state IN ('succeeded','failed','canceled') AND o.target_generation_id<>` + routedGenerationSQL("o.organization", "o.corpus_id") + `
UNION
SELECT cr.organization,cr.corpus_id,dg.id FROM corpus_projection_routes cr JOIN ` + effectiveGenerationsSQL + ` dg ON (dg.active OR dg.default_until IS NOT NULL) AND dg.collection<>$2 WHERE cr.generation_id<>dg.id
 AND NOT EXISTS(SELECT 1 FROM projection_generations seed
   WHERE seed.organization=cr.organization AND seed.corpus_id=cr.corpus_id AND seed.collection=$2
     AND NOT EXISTS(SELECT 1 FROM operations o WHERE o.organization=seed.organization AND o.target_generation_id=seed.id))
UNION
SELECT g.organization,g.corpus_id,g.id FROM projection_generations g
JOIN corpus_projection_routes cr ON (cr.organization,cr.corpus_id)=(g.organization,g.corpus_id)
WHERE g.collection=$2 AND g.id<>cr.generation_id
  AND NOT EXISTS(SELECT 1 FROM operations o WHERE o.organization=g.organization AND o.target_generation_id=g.id)`

// deadVersionSQL is true for a Version aliased v of Record r that can never be
// served again: its Record is withdrawn or tombstoned (absorbing fences), or it
// is neither the Record's current nor its desired Version. desired only moves
// to a newly reserved slot at a newer source position, a Version identity is
// reserved once per Record slot (a revert to earlier bytes reserves a new slot
// and so a new Version, ADR 0003), and current only moves to desired.
const deadVersionSQL = `(` + recordGoneSQL + `
 OR (v.id IS DISTINCT FROM r.current_version_id AND v.id IS DISTINCT FROM r.desired_version_id))`

// Materialize a bounded batch before point-reading canonical state. LIMIT 1
// on unique-key lookups prevents a planner alternative that pre-hashes all
// Versions/Records. The candidate deletion and ledger insert share one atomic
// statement; concurrent application upserts wait and enqueue again after commit.
const noticeVersionPurgesSQL = `WITH candidates AS MATERIALIZED (
 SELECT organization,version_id FROM projection_purge_candidates
 ORDER BY organization,version_id LIMIT $1 FOR UPDATE SKIP LOCKED
), consumed AS (
 DELETE FROM projection_purge_candidates q USING candidates c
 WHERE (q.organization,q.version_id)=(c.organization,c.version_id)
 RETURNING q.organization,q.version_id
)
INSERT INTO projection_purges(organization,kind,version_id)
SELECT v.organization,'version',v.id FROM consumed c
JOIN LATERAL (SELECT * FROM record_versions v WHERE (v.organization,v.id)=(c.organization,c.version_id) LIMIT 1) v ON true
JOIN LATERAL (SELECT * FROM records r WHERE (r.organization,r.id)=(v.organization,v.record_id) LIMIT 1) r ON true
WHERE (r.withdrawn OR COALESCE((SELECT true FROM tombstones t WHERE t.organization=r.organization AND t.record_id=r.id),false)
 OR (v.id IS DISTINCT FROM r.current_version_id AND v.id IS DISTINCT FROM r.desired_version_id))
 AND COALESCE((SELECT true FROM segmentations sg WHERE sg.organization=v.organization AND sg.version_id=v.id LIMIT 1),false)
ON CONFLICT DO NOTHING`

// NoticePurges records up to limit newly dead items; their grace period starts now.
func (s PurgeStore) NoticePurges(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		return 0, nil
	}
	tag, err := s.Pool.Exec(ctx, `INSERT INTO projection_purges(organization,kind,corpus_id,generation_id)
SELECT d.organization,'generation',d.corpus_id,d.target_generation_id FROM (`+abandonedGenerationsSQL+`) d
WHERE NOT EXISTS(SELECT 1 FROM projection_purges p WHERE p.organization=d.organization AND p.kind='generation' AND p.corpus_id=d.corpus_id AND p.generation_id=d.target_generation_id AND p.version_id='')
LIMIT $1 ON CONFLICT DO NOTHING`, limit, s.TenantCollection)
	if err != nil {
		return 0, err
	}
	noticed := int(tag.RowsAffected())
	tag, err = s.Pool.Exec(ctx, noticeVersionPurgesSQL, limit)
	if err != nil {
		return noticed, err
	}
	return noticed + int(tag.RowsAffected()), nil
}

// PruneFacetValues advances reclamation for removals that could not acquire
// dictionary locks without waiting or could not take a fresh snapshot.
func (s PurgeStore) PruneFacetValues(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	var pending bool
	if err := s.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM facet_value_prunes)`).Scan(&pending); err != nil || !pending {
		return err
	}
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `WITH pending AS MATERIALIZED (
 SELECT scope_id,field_id,val_id FROM facet_value_prunes ORDER BY id LIMIT 128
)
SELECT projection_metadata_compact_prune(scope_id,array_agg(field_id ORDER BY field_id,val_id),
 array_agg(val_id ORDER BY field_id,val_id),false) FROM pending GROUP BY scope_id ORDER BY scope_id`); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ClaimPurges leases up to limit unpurged items noticed before now-grace. The
// claim rechecks that each item is still dead; permanence makes that a guard,
// not a race.
func (s PurgeStore) ClaimPurges(ctx context.Context, grace, lease time.Duration, limit int) ([]retrieval.PurgeItem, error) {
	rows, err := s.Pool.Query(ctx, `WITH due AS (
 SELECT p.organization,p.kind,p.corpus_id,p.generation_id,p.version_id FROM projection_purges p
 WHERE (p.purged_at IS NULL OR p.cleanup_stage<3) AND p.lease_until<now() AND p.noticed_at<now()-make_interval(secs=>$1::double precision)
  AND CASE p.kind
   WHEN 'generation' THEN p.generation_id<>`+routedGenerationSQL("p.organization", "p.corpus_id")+`
    AND NOT EXISTS(SELECT 1 FROM operations o WHERE o.organization=p.organization AND o.target_generation_id=p.generation_id AND o.state NOT IN ('succeeded','failed','canceled'))
   ELSE EXISTS(SELECT 1 FROM record_versions v JOIN records r ON (r.organization,r.id)=(v.organization,v.record_id) WHERE v.organization=p.organization AND v.id=p.version_id AND `+deadVersionSQL+`)
  END
 ORDER BY p.noticed_at LIMIT $3 FOR UPDATE OF p SKIP LOCKED)
UPDATE projection_purges p SET lease_until=now()+make_interval(secs=>$2::double precision) FROM due
WHERE (p.organization,p.kind,p.corpus_id,p.generation_id,p.version_id)=(due.organization,due.kind,due.corpus_id,due.generation_id,due.version_id)
RETURNING p.organization,p.kind,p.corpus_id,p.generation_id,p.version_id,p.noticed_at`, grace.Seconds(), lease.Seconds(), limit)
	if err != nil {
		return nil, err
	}
	items := []retrieval.PurgeItem{}
	for rows.Next() {
		var it retrieval.PurgeItem
		if err = rows.Scan(&it.Organization, &it.Kind, &it.CorpusID, &it.GenerationID, &it.VersionID, &it.NoticedAt); err != nil {
			rows.Close()
			return nil, err
		}
		items = append(items, it)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return items, nil
	}
	var genIDs, versionOrgs, routeOrgs, routeVersions []string
	seenGen := map[string]struct{}{}
	seenOrg := map[string]struct{}{}
	seenVersion := map[versionPurgeKey]struct{}{}
	for i := range items {
		it := &items[i]
		if it.Kind == retrieval.PurgeVersion {
			if _, ok := seenOrg[it.Organization]; !ok {
				seenOrg[it.Organization] = struct{}{}
				versionOrgs = append(versionOrgs, it.Organization)
			}
			if s.TenantCollection != "" {
				key := versionPurgeKey{org: it.Organization, version: it.VersionID}
				if _, ok := seenVersion[key]; !ok {
					seenVersion[key] = struct{}{}
					routeOrgs = append(routeOrgs, it.Organization)
					routeVersions = append(routeVersions, it.VersionID)
				}
			}
		} else if _, ok := seenGen[it.GenerationID]; !ok {
			seenGen[it.GenerationID] = struct{}{}
			genIDs = append(genIDs, it.GenerationID)
		}
	}

	var genCollections map[string]string
	if len(genIDs) > 0 {
		genCollections, err = s.generationCollections(ctx, genIDs)
		if err != nil {
			return nil, err
		}
	}
	var orgCollections map[string][]string
	if len(versionOrgs) > 0 {
		orgCollections, err = s.versionCollections(ctx, versionOrgs)
		if err != nil {
			return nil, err
		}
	}
	var routesByVersion map[versionPurgeKey][]retrieval.Route
	if len(routeOrgs) > 0 {
		routesByVersion, err = s.versionPurgeRoutes(ctx, routeOrgs, routeVersions)
		if err != nil {
			return nil, err
		}
	}
	for i := range items {
		it := &items[i]
		if it.Kind == retrieval.PurgeVersion {
			it.Collections = slices.Clone(orgCollections[it.Organization])
			if s.TenantCollection != "" {
				it.VersionRoutes = slices.Clone(routesByVersion[versionPurgeKey{org: it.Organization, version: it.VersionID}])
			}
		} else if c, ok := genCollections[it.GenerationID]; ok {
			it.Collections = []string{c}
		}
	}
	return items, nil
}

// RecordPurge records projection deletion and advances one bounded coverage
// scan. Completion requires both the external deletion and every SQL stage.
func (s PurgeStore) RecordPurge(ctx context.Context, it retrieval.PurgeItem, deleted int, complete bool, limit int) (bool, error) {
	if limit <= 0 {
		return false, errors.New("purge batch must be positive")
	}
	// A purge worker must release its row lease and transaction promptly even
	// when a writer holds a lock or a growing table makes a batch expensive.
	// The context is deliberately below the five-second worker budget; the
	// transaction-local statement and lock limits provide a server-side fence.
	purgeCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	tx, err := s.Pool.Begin(purgeCtx)
	if err != nil {
		return false, err
	}
	defer func() {
		rollbackCtx, rollbackCancel := context.WithTimeout(context.WithoutCancel(purgeCtx), 500*time.Millisecond)
		defer rollbackCancel()
		_ = tx.Rollback(rollbackCtx)
	}()
	if _, err = tx.Exec(purgeCtx, "SET LOCAL lock_timeout = '500ms'; SET LOCAL statement_timeout = '3500ms'"); err != nil {
		return false, err
	}
	var stage int
	var cursor json.RawMessage
	err = tx.QueryRow(purgeCtx, `SELECT cleanup_stage,cleanup_cursor FROM projection_purges WHERE organization=$1 AND kind=$2 AND corpus_id=$3 AND generation_id=$4 AND version_id=$5 AND (purged_at IS NULL OR cleanup_stage<3) FOR UPDATE`, it.Organization, it.Kind, it.CorpusID, it.GenerationID, it.VersionID).Scan(&stage, &cursor)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if complete {
		stage, cursor, err = purgeCoverageBatch(purgeCtx, tx, it, stage, cursor, limit)
		if err != nil {
			return false, err
		}
		complete = stage == 3
	}
	_, err = tx.Exec(purgeCtx, `UPDATE projection_purges SET objects_deleted=objects_deleted+$6,lease_until='-infinity',purged_at=CASE WHEN $7 THEN now() END,cleanup_stage=$8,cleanup_cursor=$9
 WHERE organization=$1 AND kind=$2 AND corpus_id=$3 AND generation_id=$4 AND version_id=$5`, it.Organization, it.Kind, it.CorpusID, it.GenerationID, it.VersionID, deleted, complete, stage, cursor)
	if err != nil {
		return false, err
	}
	return complete, tx.Commit(purgeCtx)
}

// Version cleanup seeks the exact version in each table. Generation cleanup
// may scan across corpora that share a default, bounding discovery separately
// from ownership checks. Both paths preserve the persisted cursor tuples.
func purgeCoverageBatch(ctx context.Context, tx pgx.Tx, it retrieval.PurgeItem, stage int, cursor json.RawMessage, limit int) (int, json.RawMessage, error) {
	for stage < 3 {
		var query string
		args := []any{it.Organization, it.Kind, it.CorpusID, it.GenerationID, it.VersionID, limit, cursor}
		if stage == 0 && it.Kind == retrieval.PurgeVersion {
			args = []any{it.Organization, it.VersionID, limit, cursor}
			query = `WITH candidates AS MATERIALIZED (
    SELECT f.organization_id,cc.file_id,cc.generation_id FROM embedding_files f
    JOIN LATERAL (
     SELECT file_id,generation_id FROM compact_embedding_coverage cc
     WHERE (cc.organization_id,cc.file_id)=(f.organization_id,f.id)
       AND (cc.file_id,cc.generation_id)>(COALESCE(($4::jsonb->>0)::bigint,0),COALESCE($4::jsonb->>1,''))
     ORDER BY cc.generation_id LIMIT $3
    ) cc ON true
    WHERE f.organization_id=(SELECT id FROM storage_organizations WHERE organization=$1)
      AND f.version_id=$2 AND f.id>=COALESCE(($4::jsonb->>0)::bigint,0)
    ORDER BY f.id,cc.generation_id LIMIT $3
   ), removed AS (
    DELETE FROM compact_embedding_coverage cc USING candidates c
    WHERE (cc.organization_id,cc.file_id,cc.generation_id)=(c.organization_id,c.file_id,c.generation_id)
   ) SELECT count(*),COALESCE((SELECT jsonb_build_array(file_id,generation_id) FROM candidates ORDER BY file_id DESC,generation_id DESC LIMIT 1),'[]'::jsonb) FROM candidates`
		} else if stage == 0 {
			// compact_embedding_coverage has no generation-leading index, and
			// ownership must follow embedding_files.corpus_id (also unindexed).
			// Keep its primary-key keyset; Stage 1 below seeks the managed
			// generation index instead of walking the organization.
			args = []any{it.Organization, it.CorpusID, it.GenerationID, limit, cursor}
			query = `WITH candidates AS MATERIALIZED (
    SELECT cc.organization_id,cc.file_id,cc.generation_id FROM compact_embedding_coverage cc
    WHERE cc.organization_id=(SELECT id FROM storage_organizations WHERE organization=$1)
     AND (cc.file_id,cc.generation_id)>(COALESCE(($5::jsonb->>0)::bigint,0),COALESCE($5::jsonb->>1,''))
    ORDER BY cc.file_id,cc.generation_id LIMIT $4
   ), removed AS (
    DELETE FROM compact_embedding_coverage cc USING candidates c
    WHERE (cc.organization_id,cc.file_id,cc.generation_id)=(c.organization_id,c.file_id,c.generation_id)
     AND EXISTS(SELECT 1 FROM embedding_files f WHERE f.id=c.file_id AND f.organization_id=c.organization_id
     AND c.generation_id=$3 AND f.corpus_id=$2 LIMIT 1)
   ) SELECT count(*),COALESCE((SELECT jsonb_build_array(file_id,generation_id) FROM candidates ORDER BY file_id DESC,generation_id DESC LIMIT 1),'[]'::jsonb) FROM candidates`
		} else {
			table, pluginKey := "projection_coverage", ",pc.plugin_id"
			cursorKeys := "COALESCE($7::jsonb->>0,''),COALESCE($7::jsonb->>1,''),COALESCE($7::jsonb->>2,'')"
			if stage == 2 {
				table = "projection_metadata"
				pluginKey = ""
				cursorKeys = "COALESCE($7::jsonb->>0,''),COALESCE($7::jsonb->>1,'')"
			}
			if stage == 2 && it.Kind == retrieval.PurgeGeneration {
				// Prepared publication can write metadata before the accepted
				// Version materializes. Resolve its Corpus as publication does.
				args = []any{it.Organization, it.GenerationID, it.CorpusID, limit, cursor}
				query = `WITH candidates AS MATERIALIZED (
    SELECT pm.organization,pm.version_id,pm.generation_id FROM projection_metadata pm
    WHERE pm.organization=$1 AND pm.generation_id=$2
      AND (pm.version_id,pm.generation_id)>(COALESCE($5::jsonb->>0,''),COALESCE($5::jsonb->>1,''))
    ORDER BY pm.version_id,pm.generation_id LIMIT $4
   ), removed AS (
    DELETE FROM projection_metadata pm USING candidates c
    WHERE (pm.organization,pm.version_id,pm.generation_id)=(c.organization,c.version_id,c.generation_id)
      AND $3=(
       SELECT corpus_id FROM (
        SELECT r.corpus_id FROM accepted_revisions a JOIN records r ON(r.organization,r.id)=(a.organization,a.record_id)
        WHERE a.organization=c.organization AND a.version_id=c.version_id
        UNION ALL
        SELECT r.corpus_id FROM record_versions v JOIN records r ON(r.organization,r.id)=(v.organization,v.record_id)
        WHERE v.organization=c.organization AND v.id=c.version_id
       ) owner LIMIT 1)
   ) SELECT count(*),COALESCE((SELECT jsonb_build_array(version_id,generation_id) FROM candidates ORDER BY version_id DESC,generation_id DESC LIMIT 1),'[]'::jsonb) FROM candidates`
			}
			if query == "" && stage == 1 && it.Kind == retrieval.PurgeGeneration {
				args = []any{it.Organization, it.CorpusID, it.GenerationID, limit, cursor}
				// projection_coverage_by_generation_plugin is ordered
				// (organization,generation_id,plugin_id,version_id) and is partial
				// on generation_id <> ''. Constrain both the generation and the
				// non-empty predicate so PostgreSQL matches the partial index on
				// custom and generic plans; under a generic plan the bound $3 is
				// opaque, so generation_id=$3 alone cannot imply the predicate.
				// Seek (plugin_id,version_id) in index order so each batch is a
				// bounded index scan with no Sort, at any generation ratio. The
				// object cursor is distinguishable from the legacy three-element
				// array: an old binary reads absent keys as empty strings and
				// restarts this idempotent stage, while this binary restarts when
				// it sees a legacy array instead of misreading its elements.
				query = `WITH candidates AS MATERIALIZED (
    SELECT pc.organization,pc.generation_id,pc.plugin_id,pc.version_id FROM projection_coverage pc
    WHERE pc.organization=$1 AND pc.generation_id=$3 AND pc.generation_id<>''
      AND (pc.plugin_id,pc.version_id)>(
       CASE WHEN jsonb_typeof($5::jsonb)='object' THEN COALESCE($5::jsonb->>'plugin','') ELSE '' END,
       CASE WHEN jsonb_typeof($5::jsonb)='object' THEN COALESCE($5::jsonb->>'version','') ELSE '' END)
    ORDER BY pc.plugin_id,pc.version_id LIMIT $4
   ), removed AS (
    DELETE FROM projection_coverage pc USING candidates c
    WHERE (pc.organization,pc.generation_id,pc.plugin_id,pc.version_id)=(c.organization,c.generation_id,c.plugin_id,c.version_id)
     AND EXISTS(SELECT 1 FROM record_versions v JOIN records r ON(r.organization,r.id)=(v.organization,v.record_id)
      WHERE v.organization=c.organization AND v.id=c.version_id AND r.corpus_id=$2 LIMIT 1)
   ) SELECT count(*),COALESCE((SELECT jsonb_build_object('plugin',plugin_id,'version',version_id) FROM candidates ORDER BY plugin_id DESC,version_id DESC LIMIT 1),'[]'::jsonb) FROM candidates`
			} else if query == "" {
				candidateScope := ""
				if it.Kind == retrieval.PurgeVersion {
					candidateScope = " AND pc.version_id=$5"
				}
				keys := "pc.version_id,pc.generation_id" + pluginKey
				desc := "version_id DESC,generation_id DESC"
				if stage == 1 {
					desc += ",plugin_id DESC"
				}
				candidateKeys := "c.version_id,c.generation_id"
				jsonKeys := "version_id,generation_id"
				if stage == 1 {
					candidateKeys += ",c.plugin_id"
					jsonKeys += ",plugin_id"
				}
				query = `WITH candidates AS MATERIALIZED (
    SELECT pc.organization,` + keys + ` FROM ` + table + ` pc WHERE pc.organization=$1` + candidateScope + ` AND (` + keys + `)>(` + cursorKeys + `)
    ORDER BY ` + keys + ` LIMIT $6
   ), removed AS (
    DELETE FROM ` + table + ` pc USING candidates c WHERE pc.organization=c.organization AND (` + keys + `)=(` + candidateKeys + `)
    AND CASE WHEN $2::text='generation' THEN c.generation_id=$4 AND EXISTS(
     SELECT 1 FROM record_versions v JOIN records r ON(r.organization,r.id)=(v.organization,v.record_id)
     WHERE v.organization=c.organization AND v.id=c.version_id AND r.corpus_id=$3 LIMIT 1)
    ELSE c.version_id=$5 END
   ) SELECT count(*),COALESCE((SELECT jsonb_build_array(` + jsonKeys + `) FROM candidates ORDER BY ` + desc + ` LIMIT 1),'[]'::jsonb) FROM candidates`
			}
		}
		var scanned int
		if err := tx.QueryRow(ctx, query, args...).Scan(&scanned, &cursor); err != nil {
			return stage, cursor, err
		}
		if scanned == limit {
			return stage, cursor, nil
		}
		stage++
		cursor = json.RawMessage(`[]`)
		limit -= scanned
		if limit == 0 {
			return stage, cursor, nil
		}
	}
	return stage, cursor, nil
}

var _ retrieval.PurgeStore = PurgeStore{}

// PurgeStore persists purge state.
type PurgeStore struct {
	Pool             *pgxpool.Pool
	TenantCollection string
}

func (s PurgeStore) WithTenantVersionPurge(ctx context.Context, org, corpusID string, purge func(bool) (retrieval.PurgeResult, error)) (retrieval.PurgeResult, error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return retrieval.PurgeResult{}, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	var archived bool
	if err := tx.QueryRow(ctx, `SELECT archived FROM corpora WHERE organization=$1 AND id=$2 FOR NO KEY UPDATE`, org, corpusID).Scan(&archived); err != nil {
		return retrieval.PurgeResult{}, err
	}
	// The transaction holds only the corpus row lock. Read-only serving and
	// other Corpora can continue while maintenance temporarily warms a shard.
	return purge(archived)
}

type versionPurgeKey struct {
	org     string
	version string
}

// A generation lives in its own collection.
func (s PurgeStore) generationCollections(ctx context.Context, genIDs []string) (map[string]string, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id,collection FROM `+effectiveGenerationsSQL+` WHERE id=ANY($1::text[])`, genIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	collections := make(map[string]string, len(genIDs))
	for rows.Next() {
		var id, collection string
		if err := rows.Scan(&id, &collection); err != nil {
			return nil, err
		}
		collections[id] = collection
	}
	return collections, rows.Err()
}

// A Version may have objects in any collection its Organization's generations
// or the current or former defaults use.
func (s PurgeStore) versionCollections(ctx context.Context, orgs []string) (map[string][]string, error) {
	rows, err := s.Pool.Query(ctx, `SELECT DISTINCT collection,
 CASE WHEN active OR default_until IS NOT NULL THEN NULL ELSE organization END,
 active OR default_until IS NOT NULL
FROM `+effectiveGenerationsSQL+`
WHERE (active OR default_until IS NOT NULL OR organization=ANY($1::text[]))
  AND collection<>$2
ORDER BY collection`, orgs, s.TenantCollection)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type entry struct {
		collection string
		shared     bool
		orgs       map[string]struct{}
	}
	var entries []entry
	index := map[string]int{}
	for rows.Next() {
		var collection string
		var org *string
		var shared bool
		if err := rows.Scan(&collection, &org, &shared); err != nil {
			return nil, err
		}
		idx, ok := index[collection]
		if !ok {
			idx = len(entries)
			index[collection] = idx
			entries = append(entries, entry{collection: collection})
		}
		if shared {
			entries[idx].shared = true
		} else if org != nil {
			if entries[idx].orgs == nil {
				entries[idx].orgs = map[string]struct{}{}
			}
			entries[idx].orgs[*org] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	collections := make(map[string][]string, len(orgs))
	for _, e := range entries {
		if e.shared {
			for _, org := range orgs {
				collections[org] = append(collections[org], e.collection)
			}
			continue
		}
		for org := range e.orgs {
			collections[org] = append(collections[org], e.collection)
		}
	}
	return collections, nil
}

func (s PurgeStore) versionPurgeRoutes(ctx context.Context, orgs, versions []string) (map[versionPurgeKey][]retrieval.Route, error) {
	// Abandoned tenants are removed as a unit. Only the serving and
	// in-progress rebuild targets need an individual Version delete.
	rows, err := s.Pool.Query(ctx, `WITH requested AS (
 SELECT organization,version_id FROM unnest($1::text[],$2::text[]) AS req(organization,version_id)
), owner AS (
 SELECT v.organization,v.id AS version_id,r.corpus_id
 FROM requested req
 JOIN record_versions v ON (v.organization,v.id)=(req.organization,req.version_id)
 JOIN records r ON (r.organization,r.id)=(v.organization,v.record_id)
), owner_corpora AS (
 SELECT DISTINCT organization,corpus_id FROM owner
), targets AS (
 SELECT organization,corpus_id,`+routedGenerationSQL("owner_corpora.organization", "owner_corpora.corpus_id")+` AS generation_id FROM owner_corpora
 UNION
 SELECT o.organization,o.corpus_id,o.target_generation_id FROM operations o
 JOIN owner_corpora c ON (c.organization,c.corpus_id)=(o.organization,o.corpus_id)
 WHERE o.state IN ('queued','running')
), tenant_targets AS (
 SELECT t.organization,t.corpus_id,g.id AS generation_id,g.collection
 FROM targets t JOIN `+effectiveGenerationsSQL+` g ON g.id=t.generation_id
 WHERE g.collection=$3
)
SELECT o.organization,o.version_id,tt.corpus_id,tt.generation_id,tt.collection
FROM owner o
JOIN tenant_targets tt ON (tt.organization,tt.corpus_id)=(o.organization,o.corpus_id)
ORDER BY o.organization,o.version_id,tt.generation_id`, orgs, versions, s.TenantCollection)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	routes := make(map[versionPurgeKey][]retrieval.Route, len(orgs))
	for rows.Next() {
		var key versionPurgeKey
		var r retrieval.Route
		if err := rows.Scan(&key.org, &key.version, &r.CorpusID, &r.Generation.ID, &r.Generation.Collection); err != nil {
			return nil, err
		}
		routes[key] = append(routes[key], r)
	}
	return routes, rows.Err()
}
