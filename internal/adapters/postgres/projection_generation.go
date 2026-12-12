package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/jackc/pgx/v5"
)

// BootstrapGeneration creates the default generation of a fresh install with
// the registry's served and evaluation spaces (spaceID alone when nothing is
// registered). It is source-namespace, space and modality projected. An
// install that already has an active default keeps it; AlignDefaultGeneration
// moves it onto the registry's spaces.
func (s ProjectionStore) BootstrapGeneration(ctx context.Context, collection, spaceID string) error {
	tx, err := database(ctx, s.Pool).Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockProjectionRouting(ctx, tx); err != nil {
		return err
	}
	generationID := content.StableID("generation", collection, retrieval.ProfileVersion)
	tag, err := tx.Exec(ctx, `INSERT INTO projection_generations(id,collection,profile_version,active,space_id,source_namespace_projected,spaces,spaces_projected,metadata_projected,item_keywords_projected,modality_projected,persons_projected)
SELECT $1,$2,$3,true,COALESCE(`+servedSpaceSQL+`,$4),true,COALESCE(`+deploymentSpacesSQL+`,jsonb_build_array(jsonb_build_object('id',$4::text,'metric','cosine'))),true,true,true,true,true
WHERE NOT EXISTS(SELECT 1 FROM `+effectiveGenerationsSQL+` WHERE active) ON CONFLICT DO NOTHING`, generationID, collection, retrieval.ProfileVersion, spaceID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() > 0 {
		if err = markRoutingGeneration(ctx, tx, generationID); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// DefaultMove reports a default generation AlignDefaultGeneration replaced:
// Pinned Corpora were routed to Previous so it keeps serving them, and
// Corpora created afterwards follow Current. Current is empty when nothing
// moved.
type DefaultMove struct {
	Previous, Current string
	Pinned            int64
}

// AlignDefaultGeneration makes Corpora created from now on start on the
// registry's served and evaluation spaces. When the default generation, which
// a Corpus without a route follows, carries other spaces (the legacy E5 one
// after the move to an ingestion plugin, or a plugin's former spaces), every
// Corpus without a route is first routed to it, so it keeps its results until
// it is rebuilt. That default is then marked former, and a new default in the
// same collection and profile, carrying the registry's spaces, takes over.
// No existing Corpus changes generation, so in-flight work keeps the one it
// read. A change to the stored index format moves a default built with named
// spaces the same way. HNSW query settings and rescoring apply to existing
// graphs. Keeping the recorded settings also preserves their named vectors.
// This leaves a matching default or a database with no default alone.
// Missing projection capabilities rotate the default even before a served
// space is registered, retaining its prior spaces. This runs after
// RegisterSpaces in migrate and at API and worker startup.
func (s ProjectionStore) AlignDefaultGeneration(ctx context.Context) (DefaultMove, error) {
	var move DefaultMove
	tx, err := database(ctx, s.Pool).Begin(ctx)
	if err != nil {
		return move, err
	}
	defer tx.Rollback(ctx)
	if err = lockProjectionRouting(ctx, tx); err != nil {
		return move, err
	}
	// Concurrent api, worker and migrate startups register and align in turn.
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, spacesLock); err != nil {
		return move, err
	}
	// A default built before named spaces carries its one space. A crop
	// tier's presence and quantization name graphs, so they rotate it too;
	// its other settings change in place like the primary graph's. A dimension
	// change requires a new space key at registration and is detected by the
	// space list comparison.
	var matches bool
	err = tx.QueryRow(ctx, `SELECT d.id,d.metadata_projected AND d.item_keywords_projected AND d.modality_projected AND d.persons_projected AND (`+servedSpaceSQL+` IS NULL OR (d.space_id=`+servedSpaceSQL+` AND
 (SELECT array_agg(e->>'id' ORDER BY e->>'id') FROM jsonb_array_elements(CASE WHEN d.spaces_projected THEN d.spaces ELSE jsonb_build_array(jsonb_build_object('id',d.space_id)) END) e)
 =(SELECT array_agg(vs.id ORDER BY vs.id) FROM vector_spaces vs WHERE vs.role IN ('served','evaluation')) AND (NOT d.spaces_projected OR NOT EXISTS
 (SELECT 1 FROM vector_spaces vs
 LEFT JOIN LATERAL (SELECT e FROM jsonb_array_elements(d.spaces) e WHERE e->>'id'=vs.id LIMIT 1) recorded ON true
 WHERE vs.role IN ('served','evaluation') AND (
    recorded.e->>'role' IS DISTINCT FROM vs.role
 OR recorded.e->>'owner_plugin_id' IS DISTINCT FROM vs.owner_plugin_id
 OR COALESCE(recorded.e->'index'->>'quantization','rq-8') IS DISTINCT FROM COALESCE(vs.vector_index->>'quantization','rq-8')
 OR GREATEST(COALESCE((recorded.e->'index'->>'shard_count')::int,1),1) IS DISTINCT FROM GREATEST(COALESCE((vs.vector_index->>'shard_count')::int,1),1)
 OR COALESCE(recorded.e->'index'->'crop'->>'quantization','') IS DISTINCT FROM COALESCE(vs.vector_index->'crop'->>'quantization','')
 )))))
FROM `+effectiveGenerationsSQL+` d WHERE d.active`).Scan(&move.Previous, &matches)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && matches) {
		return DefaultMove{}, nil
	}
	if err != nil {
		return DefaultMove{}, err
	}
	// Corpus creation waits for the switch: a Corpus committed before it is
	// routed to the previous default, one created after follows the new one.
	if _, err = tx.Exec(ctx, `LOCK TABLE corpora IN SHARE MODE`); err != nil {
		return move, err
	}
	tag, err := tx.Exec(ctx, `INSERT INTO corpus_projection_routes(organization,corpus_id,generation_id)
SELECT c.organization,c.id,$1 FROM corpora c WHERE NOT EXISTS(SELECT 1 FROM corpus_projection_routes cr WHERE cr.organization=c.organization AND cr.corpus_id=c.id)`, move.Previous)
	if err != nil {
		return move, err
	}
	move.Pinned = tag.RowsAffected()
	var collection, profile string
	if err = tx.QueryRow(ctx, `UPDATE projection_generations SET active=false,default_until=now() WHERE id=$1 RETURNING collection,profile_version`, move.Previous).Scan(&collection, &profile); err != nil {
		return move, err
	}
	move.Current = content.StableID("generation", collection, profile, move.Previous)
	if _, err = tx.Exec(ctx, `INSERT INTO projection_generations(id,collection,profile_version,active,space_id,source_namespace_projected,spaces,spaces_projected,metadata_projected,item_keywords_projected,modality_projected,persons_projected)
SELECT $1,$2,$3,true,COALESCE(`+servedSpaceSQL+`,d.space_id),true,COALESCE(`+deploymentSpacesSQL+`,CASE WHEN d.spaces_projected THEN d.spaces ELSE jsonb_build_array(jsonb_build_object('id',d.space_id,'metric','cosine')) END),true,true,true,true,true FROM `+effectiveGenerationsSQL+` d WHERE d.id=$4`, move.Current, collection, profile, move.Previous); err != nil {
		return move, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO routing_dirty_generations(epoch,generation_id) SELECT o.id,g FROM routing_operations o CROSS JOIN unnest($1::text[]) g WHERE o.observing ON CONFLICT DO NOTHING`, []string{move.Previous, move.Current}); err != nil {
		return move, err
	}
	return move, tx.Commit(ctx)
}

// Generation returns the logical generation PostgreSQL routes the Corpus to,
// with its ingestion routing, from one statement and so one snapshot.
func (s ProjectionStore) Generation(ctx context.Context, org, corpusID string) (content.Generation, error) {
	var row generationRow
	if err := database(ctx, s.Pool).QueryRow(ctx, routedGenerationQuerySQL, org, corpusID).Scan(row.targets()...); err != nil {
		return row.g, err
	}
	return row.decode()
}

// generationColumnsSQL lists, for generation g of Corpus c, the columns
// generationRow scans; routedColumnsSQL lists them from a CTE named routed.
const generationColumnsSQL = `g.id,g.collection,g.profile_version,g.space_id,g.source_namespace_projected,g.spaces,g.spaces_projected,g.metadata_projected,g.item_keywords_projected,COALESCE(g.retrieval,c.retrieval) AS retrieval,g.ingestion_routing,g.modality_projected,g.persons_projected`
const routedColumnsSQL = `routed.id,routed.collection,routed.profile_version,routed.space_id,routed.source_namespace_projected,routed.spaces,routed.spaces_projected,routed.metadata_projected,routed.item_keywords_projected,routed.retrieval,routed.ingestion_routing,routed.modality_projected,routed.persons_projected`

// routedGenerationQuerySQL reads the generation routed for Corpus $2 of
// Organization $1.
var routedGenerationQuerySQL = `SELECT ` + generationColumnsSQL + ` FROM ` + effectiveGenerationsSQL + ` g, corpora c WHERE c.organization=$1 AND c.id=$2 AND g.id=` + routedGenerationSQL("$1", "$2")

// generationRow holds a routed generation as scanned, before JSON decoding.
type generationRow struct {
	g                    content.Generation
	spaces, cfg, routing []byte
}

func (r *generationRow) targets() []any {
	g := &r.g
	return []any{&g.ID, &g.Collection, &g.ProfileVersion, &g.SpaceID, &g.SourceNamespaceProjected, &r.spaces, &g.SpacesProjected, &g.MetadataProjected, &g.ItemKeywordsProjected, &r.cfg, &r.routing, &g.ModalityProjected, &g.PersonsProjected}
}

func (r *generationRow) decode() (content.Generation, error) {
	g := r.g
	var err error
	if g.Spaces, err = scanSpaces(r.spaces); err != nil {
		return g, err
	}
	if g.Fields, err = retrievalFields(r.cfg); err != nil {
		return g, err
	}
	g.IngestionRouting, err = decodeIngestionRouting(r.routing, g.IngestionRouting)
	return g, err
}

// A generation can be shared by several publishers. Decode a stored route
// from scratch so a removed media override cannot survive a cutover or
// mutate the caller's map. Only SQL NULL keeps the pinned legacy route.
func decodeIngestionRouting(raw []byte, pinned *content.IngestionRouting) (*content.IngestionRouting, error) {
	if len(raw) == 0 {
		return pinned, nil
	}
	var current *content.IngestionRouting
	if err := json.Unmarshal(raw, &current); err != nil {
		return nil, err
	}
	return current, nil
}

// A batch or a two-phase publication often reads the same stored route
// repeatedly. The guard rows own their bytes. Never reuse a previous
// member's pinned route when the current generation has no stored route.
type ingestionRouteDecoder struct {
	raw   []byte
	route *content.IngestionRouting
}

func (d *ingestionRouteDecoder) decode(raw []byte, pinned *content.IngestionRouting) (*content.IngestionRouting, error) {
	if len(raw) == 0 {
		return pinned, nil
	}
	if bytes.Equal(raw, d.raw) {
		return d.route, nil
	}
	route, err := decodeIngestionRouting(raw, nil)
	if err != nil {
		return nil, err
	}
	d.raw, d.route = raw, route
	return route, nil
}

func routedToAnotherPlugin(route *content.IngestionRouting, mediaType, plugin string) bool {
	if route == nil {
		return false
	}
	owner := route.For(mediaType)
	return owner != "" && owner != plugin
}

func (s ProjectionStore) Authorize(ctx context.Context, scope corpus.Scope, ids []string) error {
	var count, archived int
	err := database(ctx, s.Pool).QueryRow(ctx, `SELECT count(*),count(*) FILTER(WHERE archived) FROM corpora WHERE organization=$1 AND id=ANY($2)`, scope.Organization, ids).Scan(&count, &archived)
	if err != nil {
		return err
	}
	if count != len(ids) {
		return corpus.ErrForbidden
	}
	if archived > 0 {
		return corpus.ErrArchived
	}
	return nil
}

var _ retrieval.BatchRouting = ProjectionStore{}

// AuthorizeAndRoute reads Corpus state and effective generation together.
// Missing Corpora take precedence over archived ones, and a generation error
// is reported only after authorization has succeeded for the entire request.
func (s ProjectionStore) AuthorizeAndRoute(ctx context.Context, scope corpus.Scope, ids []string) ([]content.Generation, []error, error) {
	for _, id := range ids {
		if !scope.Contains(id) {
			return nil, nil, corpus.ErrForbidden
		}
	}
	rows, err := database(ctx, s.Pool).Query(ctx, `SELECT c.id,c.archived,
 COALESCE(g.id,''),COALESCE(g.collection,''),COALESCE(g.profile_version,''),COALESCE(g.space_id,''),
 COALESCE(g.source_namespace_projected,false),g.spaces,COALESCE(g.spaces_projected,false),
 COALESCE(g.metadata_projected,false),COALESCE(g.item_keywords_projected,false),
 COALESCE(g.retrieval,c.retrieval),g.ingestion_routing,COALESCE(g.modality_projected,false),COALESCE(g.persons_projected,false)
 FROM corpora c LEFT JOIN `+effectiveGenerationsSQL+` g ON g.id=`+routedGenerationSQL("c.organization", "c.id")+
		` WHERE c.organization=$1 AND c.id=ANY($2::text[])`, scope.Organization, ids)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	found := make(map[string]generationRow, len(ids))
	var archived bool
	for rows.Next() {
		var id string
		var isArchived bool
		var row generationRow
		if err = rows.Scan(append([]any{&id, &isArchived}, row.targets()...)...); err != nil {
			return nil, nil, err
		}
		found[id] = row
		archived = archived || isArchived
	}
	if err = rows.Err(); err != nil {
		return nil, nil, err
	}
	if len(found) != len(ids) {
		return nil, nil, corpus.ErrForbidden
	}
	if archived {
		return nil, nil, corpus.ErrArchived
	}
	generations, errs := make([]content.Generation, len(ids)), make([]error, len(ids))
	for i, id := range ids {
		row := found[id]
		if row.g.ID == "" {
			errs[i] = pgx.ErrNoRows
			continue
		}
		generations[i], errs[i] = row.decode()
	}
	return generations, errs, nil
}

// ErrGenerationChanged means routing moved while work targeted an older
// generation; the caller retries against the current route.
var ErrGenerationChanged = errors.New("projection generation changed")
