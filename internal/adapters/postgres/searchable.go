package postgres

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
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
	tag, err := tx.Exec(ctx, `INSERT INTO projection_generations(id,collection,profile_version,active,space_id,source_namespace_projected,spaces,spaces_projected,metadata_projected,item_keywords_projected,modality_projected,persons_projected)
SELECT $1,$2,$3,true,COALESCE(`+servedSpaceSQL+`,$4),true,COALESCE(`+deploymentSpacesSQL+`,jsonb_build_array(jsonb_build_object('id',$4::text,'metric','cosine'))),true,true,true,true,true
WHERE NOT EXISTS(SELECT 1 FROM `+effectiveGenerationsSQL+` WHERE active) ON CONFLICT DO NOTHING`, content.StableID("generation", collection, retrieval.ProfileVersion), collection, retrieval.ProfileVersion, spaceID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() > 0 {
		if err = markRoutingGeneration(ctx, tx, content.StableID("generation", collection, retrieval.ProfileVersion)); err != nil {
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
// A default that
// already matches, or a database with no default, is left
// as it is. Missing projection capabilities rotate the default even before a
// served space is registered, retaining its prior spaces. It runs after RegisterSpaces, in
// migrate and at api and worker startup.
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
	if len(r.routing) > 0 {
		err = json.Unmarshal(r.routing, &g.IngestionRouting)
	}
	return g, err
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

func (s ProjectionStore) SaveSegmentation(ctx context.Context, org string, result content.Segmentation) error {
	tx, err := database(ctx, s.Pool).Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockProcessingVersion(ctx, tx, org, result.VersionID); err != nil {
		return err
	}
	if err = insertSegmentation(ctx, tx, org, result); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func insertSegmentation(ctx context.Context, tx pgx.Tx, org string, result content.Segmentation) error {
	finish, err := prepareSegmentation(ctx, tx, org, result)
	if err != nil || finish == nil {
		return err
	}
	return finish()
}

// saveSegmentationSQL inserts the segmentation header and all of its segments
// in a single unnest statement. Ordering by (x.id, x.pos) enforces database
// collation primary-key lock order across concurrent writers while preserving
// first-input tie-breaking on ON CONFLICT DO NOTHING replay.
const saveSegmentationSQL = `WITH input AS MATERIALIZED (
 SELECT * FROM unnest($8::text[],$9::text[],$10::integer[],$11::integer[],$12::text[],$13::jsonb[])
  WITH ORDINALITY AS x(id,part_key,start_offset,end_offset,text_sha256,derivation,pos)
), lead AS (
 SELECT id,text_sha256 FROM input WHERE derivation->'region' IS NULL
 ORDER BY coalesce((derivation->>'ordinal')::integer,0),id,pos LIMIT 1
), seg AS (
 INSERT INTO segmentations(organization,id,version_id,recipe,digest,provenance,segment_count,lead_segment_id,lead_text_sha256)
 SELECT $1,$2,$3,$4,$5,$6,$7,lead.id,lead.text_sha256
 FROM (SELECT 1) header LEFT JOIN lead ON true
 ON CONFLICT(organization,id) DO NOTHING
 RETURNING id
), rows AS (
 INSERT INTO segments(organization,id,segmentation_id,version_id,part_key,start_offset,end_offset,text_sha256,derivation)
 SELECT $1,x.id,seg.id,$3,x.part_key,x.start_offset,x.end_offset,x.text_sha256,x.derivation
 FROM seg
 CROSS JOIN input x
 ORDER BY x.id, x.pos
 ON CONFLICT(organization,id) DO NOTHING
 RETURNING id,text_sha256
)
SELECT EXISTS(SELECT 1 FROM seg),
 (SELECT digest FROM segmentations WHERE organization=$1 AND id=$2),
 NOT EXISTS(SELECT 1 FROM lead WHERE NOT EXISTS(
  SELECT 1 FROM rows WHERE (rows.id,rows.text_sha256)=(lead.id,lead.text_sha256)
 ))`

// Both publication paths summarize persisted rows, so a segment ID collision
// cannot add a modality that was not written to this segmentation.
const finishSegmentationSQL = `WITH summary AS (
 UPDATE segmentations SET modality_mask=COALESCE((` + segmentationModalityMaskSQL + `=($1,$3)),0)
 WHERE organization=$1 AND id=$3
)
UPDATE record_versions SET segmented_at=clock_timestamp()
 WHERE organization=$1 AND id=$2 AND segmented_at IS NULL AND materialized_at IS NOT NULL`

type segmentInsertBatch struct {
	IDs         []string
	PartKeys    []string
	Starts      []int
	Ends        []int
	TextSHA256s []string
	Derivations []string
}

func prepareSegmentInsertBatch(segments []content.Segment) (segmentInsertBatch, error) {
	n := len(segments)
	if n == 0 {
		return segmentInsertBatch{
			IDs:         []string{},
			PartKeys:    []string{},
			Starts:      []int{},
			Ends:        []int{},
			TextSHA256s: []string{},
			Derivations: []string{},
		}, nil
	}
	batch := segmentInsertBatch{
		IDs:         make([]string, n),
		PartKeys:    make([]string, n),
		Starts:      make([]int, n),
		Ends:        make([]int, n),
		TextSHA256s: make([]string, n),
		Derivations: make([]string, n),
	}
	for i, p := range segments {
		metadata, err := compactSegmentDerivation(p.Derivation)
		if err != nil {
			return segmentInsertBatch{}, err
		}
		batch.IDs[i] = p.ID
		batch.PartKeys[i] = p.PartKey
		batch.Starts[i] = p.Start
		batch.Ends[i] = p.End
		batch.TextSHA256s[i] = content.Hash([]byte(p.Text))
		batch.Derivations[i] = string(metadata)
	}
	return batch, nil
}

func prepareSegmentation(ctx context.Context, tx pgx.Tx, org string, result content.Segmentation) (journalFinish, error) {
	if journalGroupOf(ctx) == nil {
		if err := lockProjectionRouting(ctx, tx); err != nil {
			return nil, err
		}
		if err := lockJournalVersion(ctx, tx, org, result.VersionID); err != nil {
			return nil, err
		}
	}
	batch, err := prepareSegmentInsertBatch(result.Segments)
	if err != nil {
		return nil, err
	}
	provenance := result.Provenance
	if len(provenance) == 0 {
		provenance = json.RawMessage("{}")
	}
	digest := content.SegmentationDigest(result)
	var inserted, leadStored bool
	var existing *string
	if err = tx.QueryRow(ctx, saveSegmentationSQL, org, result.ID, result.VersionID, result.Recipe, digest, provenance, len(result.Segments),
		batch.IDs, batch.PartKeys, batch.Starts, batch.Ends, batch.TextSHA256s, batch.Derivations).Scan(&inserted, &existing, &leadStored); err != nil {
		return nil, err
	}
	if !inserted {
		var storedDigest string
		if existing != nil {
			storedDigest = *existing
		} else if err = tx.QueryRow(ctx, `SELECT digest FROM segmentations WHERE organization=$1 AND id=$2`, org, result.ID).Scan(&storedDigest); err != nil {
			return nil, err
		}
		if storedDigest != digest {
			return nil, content.ErrConflict
		}
		return nil, nil
	}
	if !leadStored {
		// A conflicting Segment ID can suppress the lead insert. Keep the
		// existing membership check authoritative in that case.
		if _, err = tx.Exec(ctx, `UPDATE segmentations SET lead_text_sha256=NULL WHERE organization=$1 AND id=$2`, org, result.ID); err != nil {
			return nil, err
		}
	}
	if group := journalGroupOf(ctx); group != nil {
		group.segmented[result.VersionID] = true
	}
	return func() error {
		// Mutable progress follows the journal fence in prepared groups.
		writes := &pgx.Batch{}
		writes.Queue(finishSegmentationSQL, org, result.VersionID, result.ID)
		writes.Queue(enqueueProjectionPurgeSQL, org, result.VersionID)
		return tx.SendBatch(ctx, writes).Close()
	}, nil
}

// StoredSegmentation reads a Version's segmentation of one recipe, its
// segments in order.
func (s ProjectionStore) StoredSegmentation(ctx context.Context, org, versionID, recipe string) (content.StoredSegmentation, error) {
	var out content.StoredSegmentation
	err := database(ctx, s.Pool).QueryRow(ctx, `SELECT id,digest,provenance FROM segmentations WHERE organization=$1 AND version_id=$2 AND recipe=$3`, org, versionID, recipe).Scan(&out.ID, &out.Digest, &out.Provenance)
	if err != nil {
		return out, notFound(err)
	}
	if string(out.Provenance) == "{}" {
		out.Provenance = nil
	}
	rows, err := database(ctx, s.Pool).Query(ctx, `SELECT id,part_key,start_offset,end_offset,derivation FROM segments WHERE organization=$1 AND segmentation_id=$2 ORDER BY coalesce((derivation->>'ordinal')::integer,0)`, org, out.ID)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var p content.StoredSegment
		var derivation []byte
		if err = rows.Scan(&p.ID, &p.PartKey, &p.Start, &p.End, &derivation); err != nil {
			return out, err
		}
		if err = json.Unmarshal(derivation, &p.Derivation); err != nil {
			return out, err
		}
		out.Segments = append(out.Segments, p)
	}
	return out, rows.Err()
}

// StoredSegmentations reads stored segmentations and their ordered segments
// for many Versions of one recipe in one statement, keyed by Version ID.
func (s ProjectionStore) StoredSegmentations(ctx context.Context, org string, versionIDs []string, recipe string) (map[string]content.StoredSegmentation, error) {
	out := map[string]content.StoredSegmentation{}
	if len(versionIDs) == 0 {
		return out, nil
	}
	rows, err := database(ctx, s.Pool).Query(ctx, `SELECT s.version_id,s.id,s.digest,s.provenance,
 sg.id,sg.part_key,sg.start_offset,sg.end_offset,sg.derivation
 FROM segmentations s
 LEFT JOIN segments sg ON sg.organization=s.organization AND sg.version_id=s.version_id AND sg.segmentation_id=s.id
 WHERE s.organization=$1 AND s.version_id=ANY($2::text[]) AND s.recipe=$3
 ORDER BY s.version_id,coalesce((sg.derivation->>'ordinal')::integer,0)`, org, versionIDs, recipe)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var versionID, id, digest string
		var provenance, derivation []byte
		var segID, partKey *string
		var start, end *int
		if err = rows.Scan(&versionID, &id, &digest, &provenance, &segID, &partKey, &start, &end, &derivation); err != nil {
			return nil, err
		}
		entry, ok := out[versionID]
		if !ok {
			if string(provenance) == "{}" {
				provenance = nil
			}
			entry = content.StoredSegmentation{ID: id, Digest: digest, Provenance: provenance}
		}
		if segID != nil && partKey != nil && start != nil && end != nil {
			var p content.StoredSegment
			p.ID, p.PartKey, p.Start, p.End = *segID, *partKey, *start, *end
			if err = json.Unmarshal(derivation, &p.Derivation); err != nil {
				return nil, err
			}
			entry.Segments = append(entry.Segments, p)
		}
		out[versionID] = entry
	}
	return out, rows.Err()
}

var (
	_ content.SegmentationStore      = ProjectionStore{}
	_ content.BatchSegmentationStore = ProjectionStore{}
)

func (s ProjectionStore) BaselineProgress(ctx context.Context, org, id, state, code string, quarantined bool) error {
	if !quarantined {
		return updatePinnedVersion(ctx, s.Pool, org, id, `UPDATE record_versions SET processing=$3,error_code=$4 WHERE organization=$1 AND id=$2 AND NOT baseline_ready AND NOT quarantined AND (processing,error_code) IS DISTINCT FROM ($3,$4)`, state, code)
	}
	return s.quarantine(ctx, org, id, state, code, nil)
}

// QuarantineVersion quarantines a Version that is not searchable yet, with
// its structured reason.
func (s ProjectionStore) QuarantineVersion(ctx context.Context, org, id string, reason content.Diagnostic) error {
	return s.quarantine(ctx, org, id, "blocked", reason.Code, &reason)
}

// quarantine holds a Version that is not searchable yet, announced by
// record.quarantined; a reason is listed in its diagnostics.
func (s ProjectionStore) quarantine(ctx context.Context, org, id, state, code string, reason *content.Diagnostic) error {
	err := retryJournalWrite(ctx, "quarantine", func(ctx context.Context) error {
		return s.quarantineAttempt(ctx, org, id, state, code, reason)
	})
	return err
}

func (s ProjectionStore) quarantineAttempt(ctx context.Context, org, id, state, code string, reason *content.Diagnostic) error {
	var raw []byte
	if reason != nil {
		var err error
		if raw, err = json.Marshal(reason); err != nil {
			return err
		}
	}
	tx, err := database(ctx, s.Pool).Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockJournal(ctx, tx, org); err != nil {
		return err
	}
	serves, err := pinnedOwnerServes(ctx, tx, org, id)
	if err != nil {
		return err
	}
	if !serves {
		return tx.Commit(ctx)
	}
	var recordID, corpusID string
	var ready, held bool
	err = tx.QueryRow(ctx, `SELECT v.record_id,r.corpus_id,v.baseline_ready,v.quarantined FROM record_versions v JOIN records r ON (r.organization,r.id)=(v.organization,v.record_id) WHERE v.organization=$1 AND v.id=$2 FOR UPDATE OF v,r`, org, id).Scan(&recordID, &corpusID, &ready, &held)
	if err != nil {
		return err
	}
	if ready || held {
		return tx.Commit(ctx)
	}
	if _, err = tx.Exec(ctx, `UPDATE record_versions SET processing=$3,error_code=$4,quarantined=true,quarantine=$5,quarantine_stage='ingestion',quarantined_at=`+firstStep("quarantined_at")+` WHERE organization=$1 AND id=$2`, org, id, state, code, raw); err != nil {
		return err
	}
	if err = quarantinedEvent(ctx, tx, org, corpusID, recordID, id, code); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// quarantinedEvent announces a Version quarantined with code. A Version
// reprocessed and quarantined again with the same code was announced
// already: consumers reread its current state.
func quarantinedEvent(ctx context.Context, tx pgx.Tx, org, corpusID, recordID, versionID, code string) error {
	event := eventInput{Organization: org, CorpusID: corpusID, Kind: "record.quarantined", Resource: "record", ResourceID: recordID, MutationID: content.StableID("quarantine", versionID, code)}
	var emitted bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM change_events WHERE organization=$1 AND event_id=$2)`, org, eventID(event)).Scan(&emitted); err != nil {
		return err
	}
	if emitted {
		// Reprocessing can repeat the same event identity after changing the
		// Version again. Queue observation follows the mutation, not the event.
		return observeQueueRecords(ctx, tx, []string{org}, []string{recordID})
	}
	return appendEvent(ctx, tx, event)
}
func (s ProjectionStore) Promote(ctx context.Context, org string, seg content.Segmentation, g content.Generation) error {
	if content.IngestionBatchActive(ctx) {
		var record string
		if err := s.Pool.QueryRow(ctx, `SELECT record_id FROM record_versions WHERE organization=$1 AND id=$2`, org, seg.VersionID).Scan(&record); err != nil {
			return err
		}
		if handled, err := content.EnqueueIngestion(ctx, content.IngestionCommit{Kind: content.CommitBaseline, Organization: org, RecordID: record, Segmentation: seg, Generation: g}); handled {
			return err
		}
	}
	err := retryJournalWrite(ctx, "Promote", func(ctx context.Context) error {
		return s.promoteAttempt(ctx, org, seg, g)
	})
	return err
}

func (s ProjectionStore) promoteAttempt(ctx context.Context, org string, seg content.Segmentation, g content.Generation) error {
	tx, err := database(ctx, s.Pool).Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	if err = promoteCanonical(ctx, tx, org, seg, g); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func promoteCanonical(ctx context.Context, tx pgx.Tx, org string, seg content.Segmentation, g content.Generation) error {
	if err := lockProjectionRouting(ctx, tx); err != nil {
		return err
	}
	if err := lockJournalVersion(ctx, tx, org, seg.VersionID); err != nil {
		return err
	}
	var recordID, corpusID, desired string
	var withdrawn, quarantined, ready, active bool
	var digest, sourceMediaType *string
	var routing []byte
	err := readJournal(ctx, tx, org, `SELECT r.id,r.corpus_id,coalesce(r.desired_version_id,''),`+recordGoneSQL+`,v.quarantined,v.baseline_ready,
 $3=`+routedGenerationSQL("r.organization", "r.corpus_id")+`,
 (SELECT digest FROM segmentations WHERE organization=$1 AND id=$4 AND version_id=$2),
 (SELECT ingestion_routing FROM `+effectiveGenerationsSQL+` WHERE id=$3),
 (SELECT coalesce(nullif(ar.source_media_type,''),'text/plain') FROM accepted_revisions ar WHERE (ar.organization,ar.record_id,ar.slot)=(v.organization,v.record_id,v.slot))
 FROM record_versions v JOIN records r ON (r.organization,r.id)=(v.organization,v.record_id)
 WHERE v.organization=$1 AND v.id=$2 FOR UPDATE OF r,v`, []any{org, seg.VersionID, g.ID, seg.ID}, &recordID, &corpusID, &desired, &withdrawn, &quarantined, &ready, &active, &digest, &routing, &sourceMediaType)
	if err != nil {
		return err
	}
	if quarantined {
		return nil
	}
	if withdrawn {
		// Indexing has finished, but withdrawal prevents publishing its baseline.
		if _, err = tx.Exec(ctx, `UPDATE record_versions SET processing='idle',error_code='' WHERE organization=$1 AND id=$2`, org, seg.VersionID); err != nil {
			return err
		}
		return nil
	}
	if !active {
		return ErrGenerationChanged
	}
	if digest == nil {
		return pgx.ErrNoRows
	}
	if *digest != content.SegmentationDigest(seg) {
		return content.ErrConflict
	}
	if len(routing) > 0 {
		if err = json.Unmarshal(routing, &g.IngestionRouting); err != nil {
			return err
		}
	}
	if sourceMediaType == nil {
		return pgx.ErrNoRows
	}
	historicalRecipe := false
	if w, ok := plugins.WorkOf(ctx); ok && w.Kind == plugins.WorkIngestion {
		recipe, recipeErr := currentServingRecipe(ctx, tx, org, seg.VersionID, g)
		if recipeErr != nil {
			return recipeErr
		}
		historicalRecipe = recipe != "" && content.PluginOfRecipe(recipe) == content.PluginOfRecipe(seg.Recipe) && recipe != seg.Recipe
	}
	if historicalRecipe || (g.IngestionRouting != nil && g.IngestionRouting.For(*sourceMediaType) != "" && g.IngestionRouting.For(*sourceMediaType) != content.PluginOfRecipe(seg.Recipe)) {
		if err = coverOwnerProjection(ctx, tx, org, g, seg, nil); err != nil {
			return err
		}
		if err = queueServingProjection(ctx, tx, org, seg.VersionID); err != nil {
			return err
		}
		return nil
	}
	writes := &pgx.Batch{}
	writes.Queue(`INSERT INTO projection_coverage(organization,version_id,generation_id,segmentation_id,role)
 VALUES($1,$2,$3,$4,CASE WHEN EXISTS(SELECT FROM projection_coverage WHERE organization=$1 AND version_id=$2 AND generation_id=$3 AND role='served') THEN 'evaluation' ELSE 'served' END) ON CONFLICT DO NOTHING`, org, seg.VersionID, g.ID, seg.ID)
	writes.Queue(`UPDATE record_versions SET baseline_ready=true,processing='idle',error_code='',retrieval_ready_at=`+firstStep("retrieval_ready_at")+` WHERE organization=$1 AND id=$2`, org, seg.VersionID)
	if desired == seg.VersionID {
		writes.Queue(`UPDATE records SET current_version_id=$3 WHERE organization=$1 AND id=$2`, org, recordID, seg.VersionID)
	}
	if !ready {
		// The event observes its Record after these writes.
		queueEvent(ctx, writes, eventInput{Organization: org, CorpusID: corpusID, Kind: "record.retrieval_ready", Resource: "record", ResourceID: recordID, MutationID: content.StableID("baseline", seg.VersionID, g.ID), VersionID: seg.VersionID})
	} else {
		observeRecordInBatch(ctx, writes, org, recordID)
	}
	return tx.SendBatch(ctx, writes).Close()
}

// Compaction replaces the inline extensions with '{}' when it records
// extensions_blob_id, so only an uncompacted, non-empty value is de-TOASTed.
const inlineExtensionsSQL = `v.extensions_blob_id IS NULL AND v.extensions<>'{}'::jsonb`

// A compacted Version may keep {"quivr.metadata": node} inline (see
// versionMetadataStub). It is made only when the offloaded object has no
// transcript, so the stub alone settles common metadata and rules a
// transcript out. The full object stays authoritative for every other read.
const inlineStubSQL = `(v.extensions_blob_id IS NOT NULL AND v.extensions ? 'quivr.metadata')`

const inlineTranscriptSQL = `CASE WHEN ` + inlineExtensionsSQL + ` THEN v.extensions->'audio-transcribe.transcript'->'data' END`

// A publication without Blob Parts stamps has_image_parts=false with
// image_parts_materialized_at=materialized_at. Republishing media advances
// materialized_at, which invalidates the flag. An audio-only publication also
// stores false, so the flag alone never rules out an audio Part.
const noImagePartsSQL = `coalesce(v.has_image_parts IS FALSE AND v.image_parts_materialized_at=v.materialized_at,false)`

// Hydration reaches each requested segment, Version and Record by a bounded
// composite-key seek. Empty statistics otherwise let the planner choose an
// Organization-only prefix of an unrelated index and filter every row for
// every candidate. OFFSET 0 on an equality lookup alone does not prevent it.
// Ordering and LIMIT preserve the full key seek; outer equality rejects the
// next row when the key is absent. The same serving predicates fence the
// initial metadata lookup and the post-blob-read recheck.
// Resolve routing overlays once per distinct requested generation, rather than
// repeating their control-table probes for every hit and embedding lookup.
// Each hit's rollback gap and accepted revision are sought once in located
// (resolvedRoutingSQL) and read by both the serving decision and the response.
func hydrationLookupsSQL(response, hot bool) string {
	segmentFields, innerSegmentFields, outerVersionFields, innerVersionFields, generationFields, leadArg, leadField := "", "", "", "", "", "", ""
	recordKey := ""
	if response {
		segmentFields = ",sg.part_key,sg.start_offset,sg.end_offset,sg.text_sha256,sg.derivation"
		innerSegmentFields = segmentFields
		outerVersionFields = ",v.manifest_blob_id,v.common_metadata,v.needs_extensions_blob,v.extensions_blob_id,v.extensions_stub,v.transcript,v.no_image_parts"
		innerVersionFields = `,v.manifest_blob_id,CASE WHEN ` + inlineExtensionsSQL + ` THEN v.extensions->'quivr.metadata'->'data' END AS common_metadata,
		    (c.display_metadata_missing OR c.display_version_id<>v.id) AS needs_extensions_blob,
		    v.extensions_blob_id,` + inlineStubSQL + ` AS extensions_stub,` + inlineTranscriptSQL + ` AS transcript,` + noImagePartsSQL + ` AS no_image_parts`
		generationFields = ",g.spaces,g.space_id," + servedSpacesSQL + " AS served_spaces"
	}
	if response || hot {
		leadArg, leadField = ",$8::boolean[],$9::boolean[]", ",include_lead,display_metadata_missing"
		recordKey = ",r.record_key"
	}
	if response {
		leadArg += ",$10::text[]"
		leadField += ",display_version_id"
	}
	if hot {
		outerVersionFields = ",v.common_metadata,v.needs_extensions_blob,v.extensions_blob_id,v.extensions_stub,v.transcript,v.no_image_parts"
		innerVersionFields = `,CASE WHEN c.display_metadata_missing AND v.extensions ? 'quivr.metadata' THEN v.extensions->'quivr.metadata'->'data' END AS common_metadata,
		    c.display_metadata_missing AND v.extensions_blob_id IS NOT NULL AND NOT (v.extensions ? 'quivr.metadata') AS needs_extensions_blob,
		    v.extensions_blob_id,` + inlineStubSQL + ` AS extensions_stub,` + inlineTranscriptSQL + ` AS transcript,` + noImagePartsSQL + ` AS no_image_parts`
		segmentFields = ",sg.part_key,sg.start_offset,sg.end_offset,sg.text_sha256,sg.ordinal,sg.source_ranges,sg.source_ranges_json,sg.source_separator,sg.simple_text,sg.image_region,sg.temporal,sg.modality"
		innerSegmentFields = `,sg.part_key,sg.start_offset,sg.end_offset,sg.text_sha256,
		    coalesce((sg.derivation->>'ordinal')::int,0) AS ordinal,
		    CASE WHEN jsonb_typeof(sg.derivation->'source_ranges')='array' THEN jsonb_array_length(sg.derivation->'source_ranges') ELSE 0 END AS source_ranges,
		    CASE WHEN jsonb_typeof(sg.derivation->'source_ranges')='array' AND jsonb_array_length(sg.derivation->'source_ranges')>1 THEN sg.derivation->'source_ranges' END AS source_ranges_json,
		    coalesce(sg.derivation->>'source_separator','') AS source_separator,
		    sg.end_offset>sg.start_offset AND sg.derivation->'region' IS NULL AS simple_text,
		    CASE WHEN sg.start_offset=0 AND sg.end_offset=0 AND sg.derivation->'temporal' IS NULL THEN sg.derivation->'region' END AS image_region,
		    sg.derivation->'temporal' AS temporal,coalesce(sg.derivation->>'modality','') AS modality`
		generationFields = ",g.space_id," + servedSpacesSQL + " AS served_spaces"
	}
	routingFields, routingJoins := resolvedRoutingSQL(response || hot)
	seek := func(key, target string) string {
		if hot {
			return "(" + key + ")=(" + target + ") OFFSET 0"
		}
		return "(" + key + ")>=(" + target + ") ORDER BY " + key + " LIMIT 1"
	}
	return `WITH candidates AS MATERIALIZED (
 SELECT * FROM unnest($1::text[],$2::text[],$3::text[],$4::text[],$5::text[]` + leadArg + `) WITH ORDINALITY AS c(organization,segment_id,generation_id,evaluation_plugin,evaluation_space` + leadField + `,n)
), generations AS MATERIALIZED (
 SELECT g.id,g.coverage_routed,g.ingestion_routing` + generationFields + `
 FROM (SELECT DISTINCT generation_id FROM candidates) requested
 JOIN ` + effectiveGenerationsSQL + ` g ON g.id=requested.generation_id
), ` + gapsSQL + `, located AS MATERIALIZED (
 SELECT c.*,sg.version_id,sg.segmentation_id` + segmentFields + `,
 v.record_id,v.slot,v.baseline_ready,v.quarantined` + outerVersionFields + `,r.corpus_id,r.current_version_id,r.withdrawn,r.record_acl,r.namespace` + recordKey + routingFields + `
FROM candidates c JOIN generations g ON g.id=c.generation_id LEFT JOIN gaps ON true
JOIN LATERAL (SELECT sg.organization,sg.id,sg.version_id,sg.segmentation_id` + innerSegmentFields + `
 FROM segments sg WHERE ` + seek("sg.organization,sg.id", "c.organization,c.segment_id") + `) sg ON (sg.organization,sg.id)=(c.organization,c.segment_id)
JOIN LATERAL (SELECT v.organization,v.id,v.record_id,v.slot,v.baseline_ready,v.quarantined` + innerVersionFields + ` FROM record_versions v
 WHERE ` + seek("v.organization,v.id", "c.organization,sg.version_id") + `) v ON (v.organization,v.id)=(c.organization,sg.version_id)
JOIN LATERAL (SELECT r.organization,r.id,r.corpus_id,r.current_version_id,r.withdrawn,r.record_acl,r.namespace` + recordKey + ` FROM records r
 WHERE ` + seek("r.organization,r.id", "c.organization,v.record_id") + `) r ON (r.organization,r.id)=(c.organization,v.record_id)` + routingJoins + `
), routes AS MATERIALIZED (
 SELECT requested.organization,requested.corpus_id,cp.archived,
 ` + routedGenerationSQL("requested.organization", "requested.corpus_id") + ` AS generation_id
 FROM (SELECT DISTINCT organization,corpus_id FROM located WHERE $6::boolean OR corpus_id=ANY($7::text[])) requested
 JOIN LATERAL (SELECT cp.organization,cp.id,cp.archived FROM corpora cp
 WHERE (cp.organization,cp.id)>=(requested.organization,requested.corpus_id)
 ORDER BY cp.organization,cp.id LIMIT 1) cp ON (cp.organization,cp.id)=(requested.organization,requested.corpus_id)
)
`
}

var hydrationCandidatesSQL = `
FROM located c JOIN generations g ON g.id=c.generation_id
JOIN routes route ON (route.organization,route.corpus_id)=(c.organization,c.corpus_id)
CROSS JOIN LATERAL (SELECT c.organization,c.segment_id AS id,c.version_id,c.segmentation_id) sg
CROSS JOIN LATERAL (SELECT c.organization,c.version_id AS id,c.record_id,c.slot,c.baseline_ready,c.quarantined) v
CROSS JOIN LATERAL (SELECT c.organization,c.record_id AS id,c.corpus_id,c.current_version_id,c.withdrawn) r
CROSS JOIN LATERAL (SELECT pc.organization,pc.version_id,pc.plugin_id FROM projection_coverage pc WHERE pc.organization=c.organization AND pc.version_id=sg.version_id AND pc.generation_id=c.generation_id AND pc.segmentation_id=sg.segmentation_id AND ((c.evaluation_plugin='' AND ` + resolvedServingSQL("pc", "g", "c") + `) OR (c.evaluation_plugin<>'' AND pc.plugin_id=c.evaluation_plugin)) OFFSET 0) pc
`

// hydrationVisibility applies the canonical access predicate to the Record
// fields from the lookup in located, avoiding a second seek for the same row.
// Only response lookups bind the per-candidate lead and display requests.
func hydrationVisibility(ctx context.Context, scope corpus.Scope, cs []content.Candidate, response, hot bool) (string, []any) {
	args := hydrationArgs(scope, cs)
	if response || hot {
		include := make([]bool, len(cs))
		missing := make([]bool, len(cs))
		var versions []string
		if response {
			versions = make([]string, len(cs))
		}
		for i, c := range cs {
			include[i] = c.IncludeLead
			d := c.DisplayPayload
			if hot {
				missing[i] = (d == nil && c.Text != "") || (d != nil && (d.Compact || d.Region != nil) && len(d.CommonMetadata) == 0)
			} else {
				missing[i] = d == nil || len(commonMetadataObject(d.CommonMetadata)) == 0 ||
					(c.VersionID != "" && d.VersionID != "" && c.VersionID != d.VersionID)
				if !missing[i] {
					versions[i] = cmp.Or(c.VersionID, d.VersionID)
				}
			}
		}
		args = append(args, include, missing)
		if response {
			args = append(args, versions)
		}
	}
	acl := visibilityPredicate(ctx, &args, "c")
	return acl, args
}

var hydrationFenceSQL = `
WHERE c.generation_id=route.generation_id AND r.current_version_id=v.id AND ` + eligibleVersionSQL + ` AND NOT route.archived AND ($6::boolean OR r.corpus_id=ANY($7::text[]))`

// hydrateSourcesSQL resolves packed segment source_ranges in the same round-trip
// as hydrateSQL, only for eligible authorized candidates whose derivation carries
// a source_ranges array and is not coalesced into a single legacy Manifest read.
// Ranges on the segment's primary part reuse the already joined blob; other
// parts use bounded composite-key seeks.
var hydrateSourcesSQL = `CASE WHEN jsonb_typeof(c.derivation->'source_ranges')='array' AND (p.pack_offset IS NOT NULL OR jsonb_array_length(CASE WHEN jsonb_typeof(c.derivation->'source_ranges')='array' THEN c.derivation->'source_ranges' ELSE '[]'::jsonb END)<=1 OR mb.blob_id IS NULL) THEN (
 SELECT coalesce(jsonb_agg(jsonb_build_object(
  'part_key',sr.part_key,
  'start',sr.start_offset,
  'end',sr.end_offset,
  'key',CASE WHEN sr.part_key=c.part_key THEN b.object_key ELSE sb.object_key END,
  'sha256',CASE WHEN sr.part_key=c.part_key THEN b.sha256 ELSE sb.sha256 END,
  'size',CASE WHEN sr.part_key=c.part_key THEN b.byte_length ELSE sb.byte_length END,
  'pack_offset',CASE WHEN sr.part_key=c.part_key THEN p.pack_offset ELSE sp.pack_offset END,
  'pack_length',CASE WHEN sr.part_key=c.part_key THEN p.pack_length ELSE sp.pack_length END
 ) ORDER BY sr.ordinality),'[]'::jsonb)
 FROM jsonb_array_elements(c.derivation->'source_ranges') WITH ORDINALITY AS item(value,ordinality)
 CROSS JOIN LATERAL (SELECT item.value->>'part_key' AS part_key,(item.value->>'start')::integer AS start_offset,(item.value->>'end')::integer AS end_offset,item.ordinality) sr
 LEFT JOIN LATERAL (SELECT vp.organization,vp.version_id,vp.part_key,vp.blob_id,vp.pack_offset,vp.pack_length FROM version_parts vp
  WHERE sr.part_key<>c.part_key AND (vp.organization,vp.version_id,vp.part_key)>=(c.organization,c.version_id,sr.part_key)
  ORDER BY vp.organization,vp.version_id,vp.part_key LIMIT 1) sp ON (sp.organization,sp.version_id,sp.part_key)=(c.organization,c.version_id,sr.part_key)
 LEFT JOIN LATERAL (SELECT cb.organization,cb.blob_id,cb.object_key,cb.sha256,cb.byte_length FROM content_blobs cb
  WHERE sr.part_key<>c.part_key AND sp.blob_id IS NOT NULL AND (cb.organization,cb.blob_id)>=(c.organization,sp.blob_id)
  ORDER BY cb.organization,cb.blob_id LIMIT 1) sb ON (sb.organization,sb.blob_id)=(c.organization,sp.blob_id)
 WHERE (sr.part_key=c.part_key AND b.blob_id IS NOT NULL) OR sb.blob_id IS NOT NULL
) END`

// hydrateRowFieldsSQL lists the columns of a hit or lead row of hydrateSQL.
const hydrateRowFieldsSQL = `organization,version_id,segmentation_id,generation_id,evaluation_plugin,record_id,corpus_id,namespace,record_key,accepted_at,manifest_blob_id,common_metadata,needs_extensions_blob,extensions_blob_id,extensions_stub,source_media_type,title,transcript,no_image_parts`

// For pre-expansion writes, sort only the requested segmentation's segments
// to retain the lowest-ordinal, then lowest-ID ordering of the old lead index.
// COALESCE skips that scan when the header already names its lead. Check
// membership after the point lookup so it cannot drive the segment scan.
const leadSegmentLookupSQL = `JOIN LATERAL (
 SELECT sg.id,sg.part_key,sg.start_offset,sg.end_offset,sg.text_sha256,sg.derivation
 FROM segmentations seg
 JOIN LATERAL (
  SELECT sg.id,sg.part_key,sg.start_offset,sg.end_offset,sg.text_sha256,sg.derivation,sg.segmentation_id,sg.version_id
  FROM segments sg WHERE sg.organization=seg.organization AND sg.id=coalesce(seg.lead_segment_id,(
   SELECT legacy.id FROM segments legacy
   WHERE legacy.organization=seg.organization AND legacy.segmentation_id=seg.id AND legacy.version_id=seg.version_id
     AND legacy.derivation->'region' IS NULL
   ORDER BY coalesce((legacy.derivation->>'ordinal')::integer,0),legacy.id LIMIT 1
  ))
  LIMIT 1
 ) sg ON sg.segmentation_id=seg.id AND sg.version_id=seg.version_id
 WHERE seg.organization=req.organization AND seg.id=req.segmentation_id AND seg.version_id=req.version_id
 LIMIT 1
) lead ON true`

// hydrateSQL returns the single-statement hydration of a batch for the
// caller's access predicate acl (hydrationVisibility). hits are the candidates
// that pass every serving, currentness and access fence. Hits that asked for
// their lead ($8) with a positive ordinal add their segmentation's opening
// text segment as a lead row: one seek and one row per segmentation, serving
// every hit of it (a hit that is its own lead has no other one). A lead shares
// its hits' Version, Record and coverage, so it reuses their fences instead
// of hydrating as a candidate of its own. Blob, Manifest and
// packed-source metadata resolve the same way for hits and leads; segment
// counts and embedding coverage only for hits.
func hydrateSQL(acl string) string { return hydrateHeadSQL + acl + hydrateTailSQL }

var hydrateLookupSQL = hydrationLookupsSQL(true, false)
var hydrateHeadSQL = hydrateLookupSQL + ", hits AS MATERIALIZED (" + hydrateEligibleSQL

var hydrateEligibleSQL = `
 SELECT c.*,CASE WHEN c.evaluation_plugin='' THEN ` + resolvedVectorSpaceSQL("pc", "g", "c") + ` ELSE c.evaluation_space END AS embedding_space` + hydrationCandidatesSQL + hydrationFenceSQL

// hydrateNoMediaSQL skips the version_blob_parts seek for a hit whose Version
// has a current no-image flag and no audio evidence: no inline or compacted
// transcript, no temporal or audio anchor, and no audio or video source MIME
// type. A transcript or audio anchor can name an audio Part on a text
// passage, so any of them keeps the seek. A compacted Version with an inline
// stub has no transcript by construction, so it does not keep the seek.
const hydrateNoMediaSQL = `c.no_image_parts AND c.transcript IS NULL AND (c.extensions_blob_id IS NULL OR c.extensions_stub)
 AND c.temporal IS NULL AND c.modality<>'audio' AND lower(coalesce(c.source_media_type,'')) NOT LIKE 'audio/%'
 AND lower(coalesce(c.source_media_type,'')) NOT LIKE 'video/%'`

// With stale statistics, filtering on Version and sorting by Part preference
// in the same query lets PostgreSQL scan the Organization's blob-ID index for
// each hit. Seek the Version prefix first, rejecting the next key on a miss,
// then read that Version's Parts and select the preferred media Part. Keep image priority for legacy hits.
const hydrateMediaPartSQL = `SELECT bp.part_key,bp.media_type,bp.blob_id,bp.width,bp.height,
 CASE WHEN lower(bp.media_type) LIKE 'audio/%' THEN 'audio' ELSE 'image' END AS modality,
 CASE WHEN (c.extensions_blob_id IS NOT NULL OR c.transcript IS NOT NULL OR c.temporal IS NOT NULL) AND c.start_offset<c.end_offset THEN
  first_value(CASE WHEN lower(bp.media_type) LIKE 'audio/%' THEN
   jsonb_build_object('PartKey',bp.part_key,'MediaType',bp.media_type,'BlobID',bp.blob_id,'Modality','audio') END)
  OVER (ORDER BY lower(bp.media_type) NOT LIKE 'audio/%',bp.part_key<>c.part_key,bp.role<>'source',bp.part_key)
 END AS transcript_audio
 FROM (SELECT bp.organization,bp.version_id FROM version_blob_parts bp
  WHERE NOT c.lead AND NOT (` + hydrateNoMediaSQL + `) AND (bp.organization,bp.version_id)>=(c.organization,c.version_id)
  ORDER BY bp.organization,bp.version_id LIMIT 1) present
 CROSS JOIN LATERAL (SELECT bp.part_key,bp.media_type,bp.blob_id,bp.width,bp.height,bp.role FROM version_blob_parts bp
  WHERE (bp.organization,bp.version_id)>=(present.organization,present.version_id)
  ORDER BY bp.organization,bp.version_id FETCH FIRST 1 ROW WITH TIES) bp
 WHERE (present.organization,present.version_id)=(c.organization,c.version_id) AND (lower(bp.media_type) LIKE 'image/%' OR lower(bp.media_type) LIKE 'audio/%')
 ORDER BY bp.part_key<>c.part_key,
 (lower(bp.media_type) LIKE 'audio/%')<>(c.modality='audio'),
 lower(bp.media_type) LIKE 'audio/%' AND bp.role<>'source',bp.part_key LIMIT 1`

const hydrateMediaFieldsSQL = `coalesce(bp.part_key,''),coalesce(bp.media_type,''),coalesce(bp.blob_id,''),coalesce(bp.width,0),coalesce(bp.height,0),coalesce(td.object_key,''),CASE WHEN bp.modality='audio' THEN 'audio' ELSE '' END`

// A transcript can identify a text passage as belonging to the
// audio Part even when an image is the Version's default media.
const hydrateTranscriptAudioSQL = `CASE WHEN bp.modality='image' THEN bp.transcript_audio END`

const hydrateThumbnailSQL = `LEFT JOIN LATERAL (SELECT td.organization,td.version_id,td.part_key,td.kind,td.variant,td.object_key FROM version_derivatives td
 WHERE bp.modality='image' AND (td.organization,td.version_id,td.part_key,td.kind,td.variant)>=(c.organization,c.version_id,bp.part_key,'` + content.DerivativeImageRendition + `','` + content.VariantThumbnail + `')
 ORDER BY td.organization,td.version_id,td.part_key,td.kind,td.variant LIMIT 1) td ON (td.organization,td.version_id,td.part_key,td.kind,td.variant)=(c.organization,c.version_id,bp.part_key,'` + content.DerivativeImageRendition + `','` + content.VariantThumbnail + `')`

const hydrateEmbeddingSQL = `LEFT JOIN LATERAL (SELECT encode(ce.artifact_sha256,'hex') AS id,c.embedding_space AS space_id
 FROM (SELECT k.organization_id,k.id,k.segment_id FROM storage_segments k
  WHERE NOT c.lead AND so.id IS NOT NULL AND sp.id IS NOT NULL AND (k.organization_id,k.segment_id)>=(so.id,c.segment_id)
  ORDER BY k.organization_id,k.segment_id LIMIT 1) k
 JOIN LATERAL (SELECT ce.organization_id,ce.segment_id,ce.space_id,ce.file_id,ce.ordinal,ce.artifact_sha256 FROM compact_embeddings ce
  WHERE (ce.organization_id,ce.segment_id,ce.space_id)>=(k.organization_id,k.id,sp.id)
  ORDER BY ce.organization_id,ce.segment_id,ce.space_id LIMIT 1) ce
  ON (ce.organization_id,ce.segment_id,ce.space_id)=(k.organization_id,k.id,sp.id)
 JOIN LATERAL (SELECT cc.organization_id,cc.file_id,cc.generation_id,cc.covered FROM compact_embedding_coverage cc
  WHERE (cc.organization_id,cc.file_id,cc.generation_id)>=(ce.organization_id,ce.file_id,c.generation_id)
  ORDER BY cc.organization_id,cc.file_id,cc.generation_id LIMIT 1) cc
  ON (cc.organization_id,cc.file_id,cc.generation_id)=(ce.organization_id,ce.file_id,c.generation_id)
 WHERE (k.organization_id,k.segment_id)=(so.id,c.segment_id) AND get_bit(cc.covered,ce.ordinal)=1) e ON true`

var hydrateTailSQL = hydrateRowsSQL("hits") + ")\n" + hydrateResultSQL

// hydrateRowsSQL reads hit rows from hits and lead requests from leadHits.
func hydrateRowsSQL(leadHits string) string {
	return `
), storage_orgs AS MATERIALIZED (
 SELECT o.organization,o.id FROM storage_organizations o
 WHERE o.organization IN (SELECT DISTINCT organization FROM hits WHERE embedding_space IS NOT NULL AND embedding_space<>'')
), storage_space_ids AS MATERIALIZED (
 SELECT sp.space_id,sp.id FROM storage_spaces sp
 WHERE sp.space_id IN (SELECT DISTINCT embedding_space FROM hits WHERE embedding_space IS NOT NULL AND embedding_space<>'')
), leads AS MATERIALIZED (
 SELECT req.n,lead.id AS segment_id,lead.part_key,lead.start_offset,lead.end_offset,lead.text_sha256,lead.derivation,` + prefixed("req.", hydrateRowFieldsSQL) + `
 FROM (SELECT DISTINCT ON (h.organization,h.version_id,h.segmentation_id,h.generation_id,h.evaluation_plugin) h.n,` + prefixed("h.", hydrateRowFieldsSQL) + `
  FROM ` + leadHits + ` h WHERE h.include_lead AND coalesce((h.derivation->>'ordinal')::integer,0)>0
  ORDER BY h.organization,h.version_id,h.segmentation_id,h.generation_id,h.evaluation_plugin,h.n) req
 ` + leadSegmentLookupSQL + `
), rows AS (
 SELECT h.n,false AS lead,coalesce(h.derivation->>'modality','') AS modality,h.derivation->'temporal' AS temporal,h.segment_id,h.part_key,h.start_offset,h.end_offset,h.text_sha256,h.derivation,h.embedding_space,` + prefixed("h.", hydrateRowFieldsSQL) + ` FROM hits h
 UNION ALL
 SELECT l.n,true,'',NULL,l.segment_id,l.part_key,l.start_offset,l.end_offset,l.text_sha256,l.derivation,NULL,` + prefixed("l.", hydrateRowFieldsSQL) + ` FROM leads l
`
}

// Text ranges may have transcript timestamps even without an audio MIME
// type or a playable Part. A compacted Version without a stub may hold them;
// one with a stub holds none.
const hydrateExtensionsSQL = `NOT c.lead AND c.extensions_blob_id IS NOT NULL AND
 (c.needs_extensions_blob OR ` + hotHydrateAudioExtensionSQL + ` OR
  (c.start_offset<c.end_offset AND NOT c.extensions_stub AND c.derivation->>'region' IS NULL AND c.modality IN ('','text','audio')))`

var hydrateResultSQL = `SELECT c.n,c.lead,c.record_id,c.version_id,c.corpus_id,c.namespace,c.record_key,c.accepted_at,
 c.segmentation_id,c.segment_id,c.part_key,c.start_offset,c.end_offset,c.text_sha256,coalesce(b.object_key,''),coalesce(b.sha256,''),coalesce(b.byte_length,0),p.pack_offset,p.pack_length,coalesce(mb.object_key,''),coalesce(mb.sha256,''),coalesce(mb.byte_length,0),coalesce(e.id,''),coalesce(e.space_id,''),
 jsonb_build_object('source_ranges',c.derivation->'source_ranges','source_separator',c.derivation->'source_separator','region',c.derivation->'region','temporal',c.derivation->'temporal','modality',c.derivation->'modality','ordinal',coalesce((c.derivation->>'ordinal')::integer,0)),
 ` + hydrateSourcesSQL + `,
 coalesce(c.title,''),c.common_metadata,
 NOT c.lead AND c.extensions_blob_id IS NOT NULL,
 CASE WHEN ` + hydrateExtensionsSQL + ` THEN
 jsonb_build_object('key',xb.object_key,'sha256',xb.sha256,'size',xb.byte_length) END,
 coalesce(s.segment_count,0),c.transcript,` + hydrateTranscriptAudioSQL + `,
 ` + hydrateMediaFieldsSQL + `
FROM rows c
LEFT JOIN storage_orgs so ON NOT c.lead AND so.organization=c.organization
LEFT JOIN storage_space_ids sp ON NOT c.lead AND sp.space_id=c.embedding_space
LEFT JOIN LATERAL (SELECT s.organization,s.id,s.segment_count FROM segmentations s
 WHERE NOT c.lead AND (s.organization,s.id)>=(c.organization,c.segmentation_id)
 ORDER BY s.organization,s.id LIMIT 1) s ON (s.organization,s.id)=(c.organization,c.segmentation_id)
LEFT JOIN LATERAL (SELECT p.organization,p.version_id,p.part_key,p.blob_id,p.pack_offset,p.pack_length FROM version_parts p
 WHERE c.derivation->'region' IS NULL AND (p.organization,p.version_id,p.part_key)>=(c.organization,c.version_id,c.part_key)
 ORDER BY p.organization,p.version_id,p.part_key LIMIT 1) p ON (p.organization,p.version_id,p.part_key)=(c.organization,c.version_id,c.part_key)
LEFT JOIN LATERAL (SELECT mb.organization,mb.blob_id,mb.object_key,mb.sha256,mb.byte_length FROM content_blobs mb
 WHERE c.derivation->'region' IS NULL AND p.pack_offset IS NULL AND jsonb_typeof(c.derivation->'source_ranges')='array' AND jsonb_array_length(CASE WHEN jsonb_typeof(c.derivation->'source_ranges')='array' THEN c.derivation->'source_ranges' ELSE '[]'::jsonb END)>1 AND c.manifest_blob_id IS NOT NULL AND (mb.organization,mb.blob_id)>=(c.organization,c.manifest_blob_id)
 ORDER BY mb.organization,mb.blob_id LIMIT 1) mb ON (mb.organization,mb.blob_id)=(c.organization,c.manifest_blob_id)
LEFT JOIN LATERAL (SELECT b.organization,b.blob_id,b.object_key,b.sha256,b.byte_length FROM content_blobs b
 WHERE c.derivation->'region' IS NULL AND mb.blob_id IS NULL AND p.blob_id IS NOT NULL AND (b.organization,b.blob_id)>=(c.organization,p.blob_id)
 ORDER BY b.organization,b.blob_id LIMIT 1) b ON (b.organization,b.blob_id)=(c.organization,p.blob_id)
` + hydrateEmbeddingSQL + `
LEFT JOIN LATERAL (` + hydrateMediaPartSQL + `) bp ON true
LEFT JOIN LATERAL (SELECT xb.organization,xb.blob_id,xb.object_key,xb.sha256,xb.byte_length FROM content_blobs xb
 WHERE ` + hydrateExtensionsSQL + ` AND (xb.organization,xb.blob_id)>=(c.organization,c.extensions_blob_id)
 ORDER BY xb.organization,xb.blob_id LIMIT 1) xb ON (xb.organization,xb.blob_id)=(c.organization,c.extensions_blob_id)
` + hydrateThumbnailSQL

// prefixed qualifies each column of a comma-separated list with prefix.
func prefixed(prefix, columns string) string {
	return prefix + strings.ReplaceAll(columns, ",", ","+prefix)
}

func hydrationArgs(scope corpus.Scope, cs []content.Candidate) []any {
	orgs, segments, generations, evaluations, spaces := make([]string, len(cs)), make([]string, len(cs)), make([]string, len(cs)), make([]string, len(cs)), make([]string, len(cs))
	for i, c := range cs {
		orgs[i], segments[i], generations[i], evaluations[i], spaces[i] = scope.Organization, c.SegmentID, c.GenerationID, c.EvaluationPlugin, c.EvaluationSpace
	}
	allCorpora := scope.AllCorpora()
	corpora := scope.Corpora
	if allCorpora || corpora == nil {
		corpora = []string{}
	}
	return []any{orgs, segments, generations, evaluations, spaces, allCorpora, corpora}
}

type hydratedSourceRow struct {
	PartKey    string `json:"part_key"`
	Start      int    `json:"start"`
	End        int    `json:"end"`
	Key        string `json:"key"`
	SHA256     string `json:"sha256"`
	Size       int64  `json:"size"`
	PackOffset *int64 `json:"pack_offset"`
	PackLength *int64 `json:"pack_length"`
}

func decodeHydratedSources(expected int, raw []byte) ([]content.LocatedSource, error) {
	if expected == 0 {
		return nil, nil
	}
	if len(raw) == 0 {
		return nil, content.ErrConflict
	}
	var rows []hydratedSourceRow
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, err
	}
	if len(rows) != expected {
		return nil, content.ErrConflict
	}
	sources := make([]content.LocatedSource, len(rows))
	for i, row := range rows {
		sources[i] = content.LocatedSource{
			Range: content.SourceRange{PartKey: row.PartKey, Start: row.Start, End: row.End},
			Blob:  content.Blob{Key: row.Key, SHA256: row.SHA256, Size: row.Size},
			Pack:  content.PackRange{Offset: row.PackOffset, Length: row.PackLength},
		}
	}
	return sources, nil
}

var recheckSQL = hydrationLookupsSQL(false, false) + `SELECT c.n,r.corpus_id,c.version_id ` + hydrationCandidatesSQL + hydrationFenceSQL

// RecheckHydration checks only mutable serving fences after canonical bytes
// have been read. Immutable Part/blob/embedding metadata stays in the initial
// hydration; both paths use the same authorization and currentness predicates.
func (s ProjectionStore) RecheckHydration(ctx context.Context, scope corpus.Scope, cs []content.Candidate) (map[int]bool, error) {
	out := map[int]bool{}
	if len(cs) == 0 {
		return out, nil
	}
	acl, args := hydrationVisibility(ctx, scope, cs, false, false)
	rows, err := database(ctx, s.Pool).Query(ctx, recheckSQL+acl, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var n int
		var corpusID, versionID string
		if err = rows.Scan(&n, &corpusID, &versionID); err != nil {
			return nil, err
		}
		if scope.Contains(corpusID) && (cs[n-1].VersionID == "" || cs[n-1].VersionID == versionID) {
			out[n-1] = true
		}
	}
	return out, rows.Err()
}

// hydrateShardThreshold is the minimum batch size that amortizes snapshot setup.
const hydrateShardThreshold = 128

// hydrateShardMin is the fewest candidates one hydration shard looks up.
// Smaller batches stay one statement on one connection: their few cold seeks
// do not repay a shared snapshot's extra round-trips.
const hydrateShardMin = 16

// hydrateMaxShards caps per-search connection fan-out for batches at or above
// hydrateShardThreshold; pool sizing further bounds it to at most a quarter of
// MaxConns so concurrent searches do not starve the pool.
const hydrateMaxShards = 6

func hydrateShards(candidates int, maxConns int32) int {
	if candidates < hydrateShardThreshold {
		return 1
	}
	return max(1, min(hydrateMaxShards, int(maxConns/4), candidates/hydrateShardMin))
}

// HydrateIsAtomic reports that Hydrate fences the returned batch under one
// snapshot: a single statement, or shards that share the first one's snapshot.
// Mixed batches revalidate hot hits in the same snapshot as canonical fallback.
func (ProjectionStore) HydrateIsAtomic(context.Context, int) bool { return true }

// HydratesLeads reports that Hydrate resolves Candidate.IncludeLead inline.
func (ProjectionStore) HydratesLeads() bool { return true }

var _ content.LeadHydrator = ProjectionStore{}

// Hydrate looks a batch of candidates up with response and packed-source
// fields, and the leads candidates ask for. Batches of at least
// hydrateShardThreshold candidates outside a transaction fan out across a bounded
// slice of pool connections that share one snapshot, so cold random seeks
// execute concurrently and the result is the one a single statement reads. A
// candidate outside the caller's Corpora is absent, as if it did not exist.
func (s ProjectionStore) Hydrate(ctx context.Context, scope corpus.Scope, cs []content.Candidate) (map[int]content.Located, error) {
	return s.HydrateStreaming(ctx, scope, cs, nil)
}

var _ content.StreamingHydrator = ProjectionStore{}

// HydrateStreaming is Hydrate reporting each shard's lookup to ready, when
// set, as soon as the shard completes, while slower shards still run. A batch
// looked up in one statement is reported only by the result.
func (s ProjectionStore) HydrateStreaming(ctx context.Context, scope corpus.Scope, cs []content.Candidate, ready func(map[int]content.Located)) (map[int]content.Located, error) {
	if len(cs) == 0 {
		return map[int]content.Located{}, nil
	}
	for _, c := range cs {
		if c.DisplayPayload != nil || c.Text != "" {
			return s.hydrateProjected(ctx, scope, cs, ready)
		}
	}
	return s.hydrateCanonical(ctx, scope, cs, nil, ready)
}

func (s ProjectionStore) hydrateCanonical(ctx context.Context, scope corpus.Scope, cs []content.Candidate, hot []hotHit, ready func(map[int]content.Located)) (map[int]content.Located, error) {
	db := database(ctx, s.Pool)
	if s.Pool != nil && db == s.Pool {
		if shards := hydrateShards(len(cs)-len(hot), s.Pool.Config().MaxConns); shards > 1 {
			return s.hydrateSnapshotShards(ctx, scope, cs, hot, shards, ready)
		}
	}
	return s.hydrateBatch(ctx, db, scope, cs, hot)
}

// The hot read shares the canonical routing, eligibility and ACL predicates.
// It reads canonical media and thumbnail references but skips excerpt Blob assembly.
var hotHydrateHeadSQL = hydrationLookupsSQL(false, true) + `, hits AS MATERIALIZED (
 SELECT c.*,false AS lead,CASE WHEN c.evaluation_plugin='' THEN ` + resolvedVectorSpaceSQL("pc", "g", "c") + ` ELSE c.evaluation_space END AS embedding_space` + hydrationCandidatesSQL + hydrationFenceSQL

// Read compacted extensions on an audio hit even if display metadata was
// supplied. Audio source MIME can stand in for missing playback Part facts.
const hotHydrateAudioExtensionSQL = `(bp.modality='audio' OR bp.transcript_audio IS NOT NULL
 OR (c.start_offset<c.end_offset AND lower(c.source_media_type) LIKE 'audio/%'))`

const hotHydrateExtensionsSQL = `(c.needs_extensions_blob OR ` + hotHydrateAudioExtensionSQL + `) AND c.extensions_blob_id IS NOT NULL`

var hotHydrateTailSQL = `
), image_leads AS MATERIALIZED (
 SELECT req.organization,req.version_id,req.segmentation_id,NOT EXISTS (
  SELECT FROM segments p WHERE (p.organization,p.segmentation_id,p.version_id)=(req.organization,req.segmentation_id,req.version_id)
    AND p.derivation->'region' IS NULL
 ) AS no_lead
 FROM (SELECT DISTINCT organization,version_id,segmentation_id FROM hits
       WHERE image_region IS NOT NULL AND include_lead AND ordinal>0) req
 JOIN segmentations seg ON (seg.organization,seg.id,seg.version_id)=(req.organization,req.segmentation_id,req.version_id)
 WHERE seg.lead_segment_id IS NULL
)
SELECT c.n,c.corpus_id,c.namespace,c.record_key,c.accepted_at,c.record_id,c.version_id,c.segmentation_id,c.text_sha256,
 c.part_key,c.start_offset,c.end_offset,coalesce(c.title,''),c.common_metadata,c.needs_extensions_blob,c.extensions_stub,coalesce(seg.segment_count,0),
 c.ordinal,c.source_ranges,c.source_ranges_json,c.source_separator,
 c.simple_text,c.image_region,c.temporal,c.modality,c.transcript,
 CASE WHEN bp.part_key IS NOT NULL THEN
  jsonb_build_object('PartKey',bp.part_key,'MediaType',bp.media_type,'BlobID',bp.blob_id,'Modality',CASE WHEN bp.modality='audio' THEN 'audio' ELSE '' END,
    'Width',coalesce(bp.width,0),'Height',coalesce(bp.height,0),'ThumbnailObjectKey',coalesce(td.object_key,''))
 END,
 ` + hydrateTranscriptAudioSQL + `,
 CASE WHEN ` + hotHydrateExtensionsSQL + ` THEN
  jsonb_build_object('key',xb.object_key,'sha256',xb.sha256,'size',xb.byte_length)
 END,
 coalesce(e.id,''),coalesce(e.space_id,''),
 CASE WHEN c.include_lead AND c.ordinal>0 THEN coalesce(
  CASE WHEN seg.lead_text_sha256 IS NOT NULL THEN seg.lead_segment_id END,ls.id,'') ELSE '' END,
 CASE WHEN c.include_lead AND c.ordinal>0 THEN coalesce(seg.lead_text_sha256,ls.text_sha256,'') ELSE '' END,
 coalesce(il.no_lead,false)
FROM hits c
LEFT JOIN LATERAL (` + hydrateMediaPartSQL + `) bp ON true
` + hydrateThumbnailSQL + `
LEFT JOIN LATERAL (
 SELECT object_key,sha256,byte_length FROM content_blobs xb
 WHERE ` + hotHydrateExtensionsSQL + `
  AND (xb.organization,xb.blob_id)=(c.organization,c.extensions_blob_id) OFFSET 0
) xb ON true
LEFT JOIN image_leads il ON (il.organization,il.version_id,il.segmentation_id)=(c.organization,c.version_id,c.segmentation_id)
LEFT JOIN LATERAL (
 SELECT segment_count,lead_segment_id,lead_text_sha256 FROM segmentations seg
 WHERE (seg.organization,seg.id,seg.version_id)=(c.organization,c.segmentation_id,c.version_id) OFFSET 0
) seg ON true
LEFT JOIN storage_organizations so ON so.organization=c.organization
LEFT JOIN storage_spaces sp ON sp.space_id=c.embedding_space
` + hydrateEmbeddingSQL + `
LEFT JOIN LATERAL (
 SELECT id,text_sha256 FROM segments ls
 WHERE c.include_lead AND c.ordinal>0 AND seg.lead_segment_id IS NOT NULL AND seg.lead_text_sha256 IS NULL
   AND (ls.organization,ls.id,ls.version_id,ls.segmentation_id)=(c.organization,seg.lead_segment_id,c.version_id,c.segmentation_id)
 OFFSET 0
) ls ON true`

func (s ProjectionStore) hydrateProjected(ctx context.Context, scope corpus.Scope, cs []content.Candidate, ready func(map[int]content.Located)) (map[int]content.Located, error) {
	out, fallback, pending, err := s.hotHydrate(ctx, scope, cs)
	if err != nil {
		return nil, err
	}
	leads := projectedLeads(ctx, out, pending)
	if len(fallback)+len(leads) == 0 {
		return out, nil
	}
	// Revalidate hot hits beside the fallback under the same snapshot. The
	// service can then use its usual recheck after any asynchronous blob reads.
	// A verified hit missing only its lead keeps its passage: the canonical
	// statement fences it like any hot hit and adds just its lead row.
	indices := append(make([]int, 0, len(fallback)+len(out)), fallback...)
	batch := make([]content.Candidate, 0, cap(indices))
	hot := make([]hotHit, 0, len(out))
	for _, i := range fallback {
		batch = append(batch, cs[i])
	}
	needsLead := make(map[int]bool, len(leads))
	for _, i := range leads {
		needsLead[i] = true
		indices = append(indices, i)
		batch = append(batch, cs[i])
		hot = append(hot, hotHit{Located: out[i], lead: true})
	}
	for i, l := range out {
		if needsLead[i] {
			continue
		}
		indices = append(indices, i)
		batch = append(batch, cs[i])
		hot = append(hot, hotHit{Located: l})
	}
	remap := func(in map[int]content.Located) map[int]content.Located {
		result := make(map[int]content.Located, len(in))
		for j, l := range in {
			if c := batch[j]; c.VersionID == "" || c.VersionID == l.VersionID {
				result[indices[j]] = l
			}
		}
		return result
	}
	var report func(map[int]content.Located)
	if ready != nil {
		report = func(in map[int]content.Located) { ready(remap(in)) }
	}
	located, err := s.hydrateCanonical(ctx, scope, batch, hot, report)
	if err != nil {
		return nil, err
	}
	return remap(located), nil
}

// pendingLead is the canonical lead of the verified hit at, as hotHydrate
// fenced it, when the hit's display copy did not supply it.
type pendingLead struct {
	at         int
	id, digest string
}

// projectedLeads attaches the pending leads whose projected copy has the
// fenced canonical digest, and returns the hits whose lead the canonical
// statement must still read. A lead copy is only bytes: the hit's own fences
// authorize its lead, as for a display copy's lead, and the digest proves
// the copy is the canonical text.
func projectedLeads(ctx context.Context, out map[int]content.Located, pending []pendingLead) []int {
	read := content.LeadPassagesFrom(ctx)
	// asked[k] is the request for pending[k] plus one; zero asks nothing,
	// since an empty ID or digest is no lead a copy can stand in for.
	asked := make([]int, len(pending))
	var requests []content.LeadPassage
	for k, p := range pending {
		if read != nil && p.id != "" && p.digest != "" {
			h := out[p.at].Hydrated
			requests = append(requests, content.LeadPassage{CorpusID: h.CorpusID, GenerationID: h.GenerationID, VersionID: h.VersionID, SegmentID: p.id})
			asked[k] = len(requests)
		}
	}
	var texts map[int]string
	if len(requests) > 0 {
		if found, err := read(ctx, requests); err == nil {
			texts = found
		}
	}
	leads := make([]int, 0, len(pending))
	shared := make(map[content.LeadPassage]*content.Located)
	for k, p := range pending {
		j := asked[k] - 1
		text, ok := texts[j]
		if j < 0 || !ok || !content.VerifiesPassage(text, p.digest) {
			leads = append(leads, p.at)
			continue
		}
		request := requests[j]
		lead := shared[request]
		if lead == nil {
			lead = &content.Located{VerifiedText: true, Hydrated: content.Hydrated{
				Segment: content.Segment{ID: p.id, Text: text},
			}}
			shared[request] = lead
		}
		l := out[p.at]
		l.Lead = lead
		out[p.at] = l
	}
	return leads
}

// hotHit is a hit verified by hotHydrate that a canonical statement only
// fences. lead asks that statement for the hit's canonical lead as well.
type hotHit struct {
	content.Located
	lead bool
}

// hotHydrate returns the verified hits, the candidates that need canonical
// hydration, and the fenced leads of verified hits (in the first result)
// that their display copies could not supply.
func (s ProjectionStore) hotHydrate(ctx context.Context, scope corpus.Scope, cs []content.Candidate) (map[int]content.Located, []int, []pendingLead, error) {
	acl, args := hydrationVisibility(ctx, scope, cs, false, true)
	rows, err := database(ctx, s.Pool).Query(ctx, hotHydrateHeadSQL+acl+hotHydrateTailSQL, args...)
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()
	out := make(map[int]content.Located, len(cs))
	var fallback []int
	var leads []pendingLead
	for rows.Next() {
		var n, sourceRanges int
		var leadID, leadDigest string
		var acceptedAt *time.Time
		var simpleText, needsExtensionsBlob, extensionsStub, imageWithoutLead bool
		var commonMetadata, rangesJSON, region, temporal, media, transcriptAudio, extensionsBlob []byte
		var l content.Located
		h := &l.Hydrated
		p := &h.Segment
		if err := rows.Scan(&n, &h.CorpusID, &h.Namespace, &h.RecordKey, &acceptedAt, &h.RecordID, &h.VersionID, &h.SegmentationID, &h.TextSHA256,
			&p.PartKey, &p.Start, &p.End, &h.Title, &commonMetadata, &needsExtensionsBlob, &extensionsStub, &h.TotalPassages, &p.Derivation.Ordinal, &sourceRanges, &rangesJSON, &p.Derivation.SourceSeparator, &simpleText, &region, &temporal, &p.Derivation.Modality, &l.Transcript, &media, &transcriptAudio, &extensionsBlob,
			&h.EmbeddingID, &h.SpaceID, &leadID, &leadDigest, &imageWithoutLead); err != nil {
			return nil, nil, nil, err
		}
		i := n - 1
		c := cs[i]
		if !scope.Contains(h.CorpusID) || (c.VersionID != "" && c.VersionID != h.VersionID) {
			continue
		}
		d := c.DisplayPayload
		if (d == nil && c.Text == "") || needsExtensionsBlob && len(extensionsBlob) == 0 || sourceRanges > 1 && len(rangesJSON) == 0 {
			fallback = append(fallback, i)
			continue
		}
		if len(media) > 0 {
			if err := json.Unmarshal(media, &h.Media); err != nil {
				return nil, nil, nil, err
			}
		}
		if len(transcriptAudio) > 0 {
			if err := json.Unmarshal(transcriptAudio, &l.TranscriptAudio); err != nil {
				return nil, nil, nil, err
			}
		}
		if len(temporal) > 0 {
			if err := json.Unmarshal(temporal, &p.Derivation.Temporal); err != nil {
				return nil, nil, nil, err
			}
		}
		if len(extensionsBlob) > 0 {
			blob, err := versionJSONBlob(extensionsBlob)
			if err != nil {
				return nil, nil, nil, err
			}
			if blob == nil || blob.Key == "" {
				return nil, nil, nil, content.ErrArtifactMissing
			}
			l.ExtensionsBlob = *blob
		}
		audio := p.Derivation.Modality == content.ModalityAudio && p.Derivation.Temporal.Valid() &&
			h.Media != nil && h.Media.PartKey == p.PartKey && h.Media.Modality == content.ModalityAudio
		if !simpleText && !audio {
			// An image has an empty excerpt and a canonical region on the
			// same image Part. matchesDisplay checks its excerpt digest.
			if c.Text != "" || sourceRanges != 0 || len(region) == 0 ||
				h.Media == nil || h.Media.BlobID == "" || h.Media.PartKey != p.PartKey ||
				json.Unmarshal(region, &p.Derivation.Region) != nil || !p.Derivation.Region.Valid() {
				fallback = append(fallback, i)
				continue
			}
		}
		if !matchesDisplay(c, h) {
			fallback = append(fallback, i)
			continue
		}
		var excerpts []content.SourceExcerpt
		if sourceRanges > 1 {
			// The digest verified the joined text; the fenced ranges and
			// separator determine where each excerpt starts and ends.
			var ranges []content.SourceRange
			if json.Unmarshal(rangesJSON, &ranges) != nil || len(ranges) != sourceRanges {
				fallback = append(fallback, i)
				continue
			}
			var ok bool
			if excerpts, ok = splitSourceExcerpts(c.Text, p.Derivation.SourceSeparator, p.PartKey, p.Start, p.End, ranges); !ok {
				fallback = append(fallback, i)
				continue
			}
			p.Derivation.SourceRanges = ranges
		}
		var lead *pendingLead
		if c.IncludeLead && p.Derivation.Ordinal > 0 && leadID != c.SegmentID && (simpleText || !imageWithoutLead) {
			if d != nil && leadID != "" && d.LeadSegmentID == leadID && content.VerifiesPassage(d.LeadText, leadDigest) {
				l.Lead = &content.Located{VerifiedText: true, Hydrated: content.Hydrated{
					Segment: content.Segment{ID: leadID, Text: d.LeadText},
				}}
			} else {
				// The passage is verified. Hydrate only its canonical lead.
				lead = &pendingLead{at: i, id: leadID, digest: leadDigest}
			}
		}
		h.GenerationID = c.GenerationID
		if acceptedAt != nil {
			h.AcceptedAt = *acceptedAt
		}
		h.Availability = content.Availability{State: "retrieval_ready", Current: true, Searchable: true}
		// The fenced identities bind this display metadata to the immutable
		// Version. Only canonical records and coverage authorize serving.
		if d != nil && len(d.CommonMetadata) > 0 {
			h.CommonMetadata = d.CommonMetadata
		} else {
			h.CommonMetadata = commonMetadataObject(commonMetadata)
			if extensionsStub {
				h.CommonMetadata = compactCommonMetadata(h.CommonMetadata)
			}
		}
		p.ID, p.Text = c.SegmentID, c.Text
		switch {
		case sourceRanges == 1:
			r := content.SourceRange{PartKey: p.PartKey, Start: p.Start, End: p.End}
			p.Derivation.SourceRanges = []content.SourceRange{r}
			p.SourceExcerpts = []content.SourceExcerpt{{SourceRange: r, Text: c.Text}}
		case sourceRanges > 1:
			p.SourceExcerpts = excerpts
		}
		l.VerifiedText = true
		out[i] = l
		if lead != nil {
			leads = append(leads, *lead)
		}
	}
	return out, fallback, leads, rows.Err()
}

// splitSourceExcerpts cuts text, already verified against the Segment digest,
// into the excerpts of its source ranges joined by separator. Each range
// spans exactly End-Start code points and every separator must match byte for
// byte, so the cut is the canonical one or reported as not ok. The first range
// is the Segment's own span, as segmentation validates.
func splitSourceExcerpts(text, separator, partKey string, start, end int, ranges []content.SourceRange) ([]content.SourceExcerpt, bool) {
	if len(ranges) < 2 || !utf8.ValidString(text) || !utf8.ValidString(separator) ||
		ranges[0].PartKey != partKey || ranges[0].Start != start || ranges[0].End != end {
		return nil, false
	}
	total := utf8.RuneCountInString(separator) * (len(ranges) - 1)
	for _, r := range ranges {
		if r.PartKey == "" || r.Start < 0 || r.End <= r.Start || r.End-r.Start > len(text) {
			return nil, false
		}
		total += r.End - r.Start
	}
	if total != utf8.RuneCountInString(text) {
		return nil, false
	}
	out := make([]content.SourceExcerpt, len(ranges))
	rest := text
	for k, r := range ranges {
		if k > 0 {
			if !strings.HasPrefix(rest, separator) {
				return nil, false
			}
			rest = rest[len(separator):]
		}
		at := 0
		for range r.End - r.Start {
			if at == len(rest) {
				return nil, false
			}
			_, size := utf8.DecodeRuneInString(rest[at:])
			at += size
		}
		out[k] = content.SourceExcerpt{SourceRange: r, Text: rest[:at]}
		rest = rest[at:]
	}
	return out, rest == ""
}

func matchesDisplay(c content.Candidate, h *content.Hydrated) bool {
	d := c.DisplayPayload
	p := &h.Segment
	if d == nil {
		return c.Text != "" && (c.VersionID == "" || c.VersionID == h.VersionID) && content.VerifiesPassage(c.Text, h.TextSHA256)
	}
	if d.Compact {
		// Legacy lexical legs do not return a Version ID during ranking.
		// The later display read carries it from the same row as the text.
		return cmp.Or(c.VersionID, d.VersionID) == h.VersionID && content.VerifiesPassage(c.Text, h.TextSHA256)
	}
	region := p.Derivation.Region
	sameRegion := d.Region == region || (d.Region != nil && region != nil && *d.Region == *region)
	return d.GenerationID == c.GenerationID && d.SegmentID == c.SegmentID &&
		d.VersionID == h.VersionID && d.RecordID == h.RecordID && d.SegmentationID == h.SegmentationID &&
		d.PartKey == p.PartKey && d.Start == p.Start && d.End == p.End && d.Ordinal == p.Derivation.Ordinal &&
		d.TotalPassages == h.TotalPassages && sameRegion && content.VerifiesPassage(c.Text, h.TextSHA256)
}

// compactCommonMetadata spells common metadata read from an inline stub the
// way the extensions blob stores it, so a hit hydrated from the stub carries
// the same bytes as one hydrated from the blob.
func compactCommonMetadata(object json.RawMessage) json.RawMessage {
	var compact bytes.Buffer
	if object == nil || json.Compact(&compact, object) != nil {
		return object
	}
	return compact.Bytes()
}

func commonMetadataObject(data []byte) json.RawMessage {
	data = bytes.TrimSpace(data)
	if len(data) > 0 && data[0] == '{' && string(data) != "{}" {
		return data
	}
	return nil
}

// hydrateSnapshotBeginSQL opens a shard's transaction: REPEATABLE READ reads
// one snapshot for the whole transaction, READ ONLY takes no lock or XID.
const hydrateSnapshotBeginSQL = `BEGIN ISOLATION LEVEL REPEATABLE READ, READ ONLY`

// snapshotID matches the identifiers pg_export_snapshot returns, the only text
// SET TRANSACTION SNAPSHOT (which takes no parameter) receives.
var snapshotID = regexp.MustCompile(`^[0-9A-Fa-f]+(-[0-9A-Fa-f]+)+$`)

// hydrateSnapshotShards hydrates cs in shards contiguous chunks under one
// snapshot. The leader opens a read-only transaction and exports its snapshot;
// each follower that obtains a pool connection imports it and pulls chunks
// from the same queue as the leader. The leader alone can drain the queue, so
// a busy pool degrades to the single connection a statement would use and
// never waits on a connection while holding one. A follower that cannot join
// (no connection before the queue is drained, or the leader already
// finished) takes no chunk. When the snapshot cannot be exported, as behind a
// pooler or server that refuses it, the batch is one statement. ready, when
// set, receives each chunk's lookup, at its candidates' indexes in cs, as
// soon as the chunk completes.
func (s ProjectionStore) hydrateSnapshotShards(ctx context.Context, scope corpus.Scope, cs []content.Candidate, hot []hotHit, shards int, ready func(map[int]content.Located)) (map[int]content.Located, error) {
	leader, err := s.Pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	snapshot, err := exportSnapshot(ctx, leader)
	if err != nil {
		leader.Release()
		if ctx.Err() != nil {
			return nil, err
		}
		return s.hydrateBatch(ctx, s.Pool, scope, cs, hot)
	}
	defer endSnapshot(ctx, leader)

	chunks, offsets := make([][]content.Candidate, shards), make([]int, shards)
	hotChunks := make([][]hotHit, shards)
	fallbackCount := len(cs) - len(hot)
	base, rem := len(cs)/shards, len(cs)%shards
	offset := 0
	for i := range shards {
		size := base
		if i < rem {
			size++
		}
		chunks[i], offsets[i] = cs[offset:offset+size], offset
		if end := offset + size; end > fallbackCount {
			hotChunks[i] = hot[max(offset-fallbackCount, 0) : end-fallbackCount]
		}
		offset += size
	}
	results := make([]map[int]content.Located, shards)
	var next atomic.Int64
	work := func(ctx context.Context, db querier) error {
		for {
			i := int(next.Add(1)) - 1
			if i >= shards {
				return nil
			}
			rows, err := s.hydrateBatch(ctx, db, scope, chunks[i], hotChunks[i])
			if err != nil {
				return err
			}
			if ready != nil && len(rows) > 0 {
				shifted := make(map[int]content.Located, len(rows))
				for k, v := range rows {
					shifted[offsets[i]+k] = v
				}
				ready(shifted)
			}
			results[i] = rows
		}
	}
	// drained stops followers still waiting for a connection once the leader
	// has found the queue empty.
	drained, drain := context.WithCancel(context.Background())
	defer drain()
	if err = runShards(ctx, shards, func(ctx context.Context, i int) error {
		if i == 0 {
			defer drain()
			return work(ctx, leader)
		}
		waiting, stop := context.WithCancel(ctx)
		defer stop()
		defer context.AfterFunc(drained, stop)()
		conn, err := s.Pool.Acquire(waiting)
		if err != nil {
			return nil
		}
		if next.Load() >= int64(shards) {
			conn.Release()
			return nil
		}
		defer endSnapshot(ctx, conn)
		if _, err = conn.Exec(ctx, hydrateSnapshotBeginSQL+"; SET TRANSACTION SNAPSHOT '"+snapshot+"'"); err != nil {
			return nil
		}
		return work(ctx, conn)
	}); err != nil {
		return nil, err
	}
	out := make(map[int]content.Located, len(cs))
	for i, rows := range results {
		for k, v := range rows {
			out[offsets[i]+k] = v
		}
	}
	return out, nil
}

// exportSnapshot opens the leader's read-only transaction on conn and returns
// its exported snapshot. On failure conn's transaction is rolled back.
func exportSnapshot(ctx context.Context, conn *pgxpool.Conn) (string, error) {
	// Open the transaction and export its snapshot in one exchange before
	// followers can start. Consume both results before reusing the connection.
	var batch pgx.Batch
	batch.Queue(hydrateSnapshotBeginSQL)
	batch.Queue(`SELECT pg_export_snapshot()`)
	results := conn.SendBatch(ctx, &batch)
	var snapshot string
	_, err := results.Exec()
	if err == nil {
		err = results.QueryRow().Scan(&snapshot)
	}
	if closeErr := results.Close(); err == nil {
		err = closeErr
	}
	if err == nil && !snapshotID.MatchString(snapshot) {
		err = fmt.Errorf("postgres: unexpected snapshot identifier %q", snapshot)
	}
	if err != nil {
		rollbackSnapshot(ctx, conn)
	}
	return snapshot, err
}

// endSnapshot ends a shard's read-only transaction and releases its
// connection; the pool closes a connection left inside a transaction.
func endSnapshot(ctx context.Context, conn *pgxpool.Conn) {
	rollbackSnapshot(ctx, conn)
	conn.Release()
}

// snapshotRollbackTimeout bounds the ROLLBACK that ends a shard's
// transaction, so a stalled backend cannot hold its connection forever.
var snapshotRollbackTimeout = 2 * time.Second

// rollbackSnapshot rolls conn's transaction back within
// snapshotRollbackTimeout, even after ctx ends. When the rollback fails,
// conn is closed, so releasing it destroys it instead of returning a
// connection in an unknown transaction state to the pool.
func rollbackSnapshot(ctx context.Context, conn *pgxpool.Conn) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), snapshotRollbackTimeout)
	defer cancel()
	if _, err := conn.Exec(cleanup, "ROLLBACK"); err != nil {
		_ = conn.Conn().Close(cleanup)
	}
}

// errShardPanicked reports a shard that panicked; the panic is logged.
var errShardPanicked = errors.New("postgres: hydrate shard panicked")

// runShards runs shards 0..n-1 concurrently and returns once every shard has
// returned. The first failure cancels the others' context and is returned.
// A shard that panics or exits abnormally fails like an error: only the
// panic's type and stack are logged, since its value may quote a query, an
// Organization or content.
func runShards(ctx context.Context, n int, run func(context.Context, int) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		mu       sync.Mutex
		firstErr error
		wg       sync.WaitGroup
	)
	fail := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		if firstErr == nil {
			firstErr = err
			cancel()
		}
	}
	for i := range n {
		wg.Go(func() {
			// recover returns nil after runtime.Goexit: a shard that did
			// not return normally fails even without a panic value.
			panicking := true
			defer func() {
				if panicking {
					r := recover()
					slog.ErrorContext(ctx, "hydrate shard panicked", "panic_type", fmt.Sprintf("%T", r), "stack", string(debug.Stack()))
					fail(errShardPanicked)
				}
			}()
			if err := run(ctx, i); err != nil {
				fail(err)
			}
			panicking = false
		})
	}
	wg.Wait()
	return firstErr
}

// hydrateMixedSQL uses the same admission predicates for hot and fallback hits.
// Hot rows return only their fence identities. Canonical parts are assembled
// only for fallback rows; leads for fallback rows and for hot rows whose
// include_lead the caller kept (hydrateBatch). A hot row's lead row carries
// its n but never pairs with its fence row.
func hydrateMixedSQL(acl string, cutoffArg int) string {
	cutoff := fmt.Sprintf("$%d::bigint", cutoffArg)
	return hydrateLookupSQL + ", eligible_hits AS MATERIALIZED (" + hydrateEligibleSQL + acl + `
), hits AS MATERIALIZED (
 SELECT * FROM eligible_hits WHERE n<=` + cutoff + hydrateRowsSQL("eligible_hits") + `), hydrated AS (
` + hydrateResultSQL + `
), fenced AS (
 SELECT n,version_id,corpus_id,false AS lead FROM eligible_hits WHERE n>` + cutoff + `
)
SELECT h.*,f.n,f.version_id,f.corpus_id FROM hydrated h FULL JOIN fenced f ON (h.n,h.lead)=(f.n,f.lead)`
}

// Hot hits, when present, correspond to the final len(hot) candidates.
func (s ProjectionStore) hydrateBatch(ctx context.Context, db querier, scope corpus.Scope, cs []content.Candidate, hot []hotHit) (map[int]content.Located, error) {
	out := map[int]content.Located{}
	if len(cs) == 0 {
		return out, nil
	}
	acl, args := hydrationVisibility(ctx, scope, cs, true, false)
	fallbackCount := len(cs) - len(hot)
	query := hydrateSQL(acl)
	if len(hot) > 0 {
		// A hot hit's verified passage is only fenced. It asks for its lead
		// only when the projection could not supply a verified one.
		include := args[7].([]bool)
		for j, h := range hot {
			include[fallbackCount+j] = h.lead
		}
		args = append(args, int64(fallbackCount))
		query = hydrateMixedSQL(acl, len(args))
	}

	rows, err := db.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type leadKey struct{ segmentation, generation, evaluation string }
	var leads map[leadKey]*content.Located
	var fenceTargets []any
	var fenceN int
	var fenceVersion, fenceCorpus string
	for rows.Next() {
		// The full join pads canonical columns with NULL on fence-only rows.
		if len(hot) > 0 && rows.RawValues()[0] == nil {
			if fenceTargets == nil {
				cols := len(rows.FieldDescriptions())
				fenceTargets = make([]any, cols)
				copy(fenceTargets[cols-3:], []any{&fenceN, &fenceVersion, &fenceCorpus})
			}
			if err := rows.Scan(fenceTargets...); err != nil {
				return nil, err
			}
			i := fenceN - 1
			l := hot[i-fallbackCount].Located
			if l.VersionID == fenceVersion && scope.Contains(fenceCorpus) {
				out[i] = l
			}
			continue
		}
		var n int
		var lead, compactedMetadata bool
		var l content.Located
		var acceptedAt *time.Time
		var derivation, sourcesRaw, commonMetadata, extensionsBlob, transcriptAudio []byte
		var media content.HitMedia
		var mediaWidth, mediaHeight int32
		h := &l.Hydrated
		targets := []any{&n, &lead, &h.RecordID, &h.VersionID, &h.CorpusID, &h.Namespace, &h.RecordKey, &acceptedAt,
			&h.SegmentationID, &h.Segment.ID, &h.Segment.PartKey, &h.Segment.Start, &h.Segment.End, &h.TextSHA256,
			&l.Blob.Key, &l.Blob.SHA256, &l.Blob.Size, &l.Pack.Offset, &l.Pack.Length, &l.ManifestBlob.Key, &l.ManifestBlob.SHA256, &l.ManifestBlob.Size, &h.EmbeddingID, &h.SpaceID, &derivation, &sourcesRaw, &h.Title, &commonMetadata, &compactedMetadata, &extensionsBlob, &h.TotalPassages, &l.Transcript, &transcriptAudio,
			&media.PartKey, &media.MediaType, &media.BlobID, &mediaWidth, &mediaHeight, &media.ThumbnailObjectKey, &media.Modality}
		if len(hot) > 0 {
			targets = append(targets, nil, nil, nil)
		}
		if err = rows.Scan(targets...); err != nil {
			return nil, err
		}
		if media.PartKey != "" {
			media.Width, media.Height = int(mediaWidth), int(mediaHeight)
			h.Media = &media
		}
		if len(transcriptAudio) > 0 {
			if err := json.Unmarshal(transcriptAudio, &l.TranscriptAudio); err != nil {
				return nil, err
			}
		}
		if err = json.Unmarshal(derivation, &h.Segment.Derivation); err != nil {
			return nil, err
		}
		h.CommonMetadata = commonMetadataObject(commonMetadata)
		if !scope.Contains(h.CorpusID) {
			continue
		}
		c := cs[n-1]
		metadataBlob, err := versionJSONBlob(extensionsBlob)
		if err != nil {
			return nil, err
		}
		if metadataBlob != nil {
			if metadataBlob.Key == "" {
				return nil, content.ErrArtifactMissing
			}
			l.ExtensionsBlob = *metadataBlob
		} else if compactedMetadata {
			// The SQL only omitted the reference when the display metadata
			// matched this Version and no transcript facts were needed.
			h.CommonMetadata = c.DisplayPayload.CommonMetadata
		}
		if l.ManifestBlob.Key == "" {
			if l.Sources, err = decodeHydratedSources(len(h.Segment.Derivation.SourceRanges), sourcesRaw); err != nil {
				return nil, err
			}
		}
		h.GenerationID = c.GenerationID
		if acceptedAt != nil {
			h.AcceptedAt = *acceptedAt
		}
		h.Availability = content.Availability{State: "retrieval_ready", Current: true, Searchable: true}
		if lead {
			if leads == nil {
				leads = map[leadKey]*content.Located{}
			}
			leads[leadKey{h.SegmentationID, c.GenerationID, c.EvaluationPlugin}] = &l
			continue
		}
		out[n-1] = l
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	// hydrateSQL emits one lead per segmentation; every hit of it that asked
	// for its lead shares it. content.Service reports no lead for the lead
	// itself.
	for i, l := range out {
		wantsLead := !l.VerifiedText || (i >= fallbackCount && hot[i-fallbackCount].lead)
		if c := cs[i]; wantsLead && c.IncludeLead && l.Segment.Derivation.Ordinal > 0 {
			if lead := leads[leadKey{l.SegmentationID, c.GenerationID, c.EvaluationPlugin}]; lead != nil {
				l.Lead = lead
				out[i] = l
			}
		}
	}
	return out, nil
}

// ProjectionStore persists baseline projection artifacts and Corpus routing.
type ProjectionStore struct{ Pool *pgxpool.Pool }

// LeadSegments resolves the opening (lowest-ordinal) text segment ID for each
// requested segmentation using the same lookup as Hydrate, which
// resolves the same leads inline for Candidate.IncludeLead.
func (s ProjectionStore) LeadSegments(ctx context.Context, org string, refs []content.LeadSegmentRef) (map[string]string, error) {
	out := map[string]string{}
	if len(refs) == 0 {
		return out, nil
	}
	orgs := make([]string, len(refs))
	versions := make([]string, len(refs))
	segmentations := make([]string, len(refs))
	for i, ref := range refs {
		orgs[i], versions[i], segmentations[i] = org, ref.VersionID, ref.SegmentationID
	}
	rows, err := database(ctx, s.Pool).Query(ctx, `SELECT req.segmentation_id, lead.id
FROM unnest($1::text[],$2::text[],$3::text[]) AS req(organization,version_id,segmentation_id)
`+leadSegmentLookupSQL, orgs, versions, segmentations)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var segID, leadID string
		if err = rows.Scan(&segID, &leadID); err != nil {
			return nil, err
		}
		out[segID] = leadID
	}
	return out, rows.Err()
}

var _ content.LeadSegmentLocator = ProjectionStore{}

// Keep the storage encoding sparse while preserving the domain encoding used
// by segment identity. Conversion checks that the fields and types still match.
type storedSegmentDerivation struct {
	SourceRanges     []content.SourceRange   `json:"source_ranges,omitempty"`
	SourceSeparator  string                  `json:"source_separator,omitempty"`
	Region           *content.ImageRegion    `json:"region,omitempty"`
	Temporal         *content.TemporalAnchor `json:"temporal,omitempty"`
	Modality         string                  `json:"modality,omitempty"`
	Ordinal          int                     `json:"ordinal,omitempty"`
	UTF8Start        int                     `json:"utf8_start,omitempty"`
	UTF8End          int                     `json:"utf8_end,omitempty"`
	TokenStart       int                     `json:"token_start,omitempty"`
	TokenEnd         int                     `json:"token_end,omitempty"`
	Overlap          int                     `json:"overlap_tokens,omitempty"`
	HardStart        bool                    `json:"hard_start,omitempty"`
	HardEnd          bool                    `json:"hard_end,omitempty"`
	NormalizedSHA256 string                  `json:"normalized_content_sha256,omitempty"`
	TitleFullSHA256  string                  `json:"full_title_sha256,omitempty"`
	TitleUsedSHA256  string                  `json:"title_used_sha256,omitempty"`
	TitleTokens      int                     `json:"title_tokens,omitempty"`
	TitleTruncated   bool                    `json:"title_truncated,omitempty"`
	ModelInput       string                  `json:"model_input,omitempty"`
	ModelInputSHA256 string                  `json:"model_input_sha256,omitempty"`
	ModelTokens      int                     `json:"model_tokens,omitempty"`
	LexicalText      string                  `json:"lexical_text,omitempty"`
	Provenance       json.RawMessage         `json:"provenance,omitempty"`
}

func compactSegmentDerivation(d content.SegmentDerivation) ([]byte, error) {
	return json.Marshal(storedSegmentDerivation(d))
}
