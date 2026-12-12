package postgres

import (
	"context"
	"encoding/json"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/jackc/pgx/v5"
)

func (s ProjectionStore) SaveSegmentation(ctx context.Context, org string, result content.Segmentation) error {
	tx, err := database(ctx, s.Pool).Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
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
	// Even an empty segmentation must bind non-nil arrays for unnest.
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
		// Parallel publishers already hold the Record when they lock its
		// Version. Taking the Version first would invert that order.
		if _, err := tx.Exec(ctx, lockVersionSQL, org, result.VersionID); err != nil {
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
	return retryJournalWrite(ctx, "quarantine", func(ctx context.Context) error {
		return s.quarantineAttempt(ctx, org, id, state, code, reason)
	})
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
	return retryJournalWrite(ctx, "Promote", func(ctx context.Context) error {
		return s.promoteAttempt(ctx, org, seg, g)
	})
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
	g.IngestionRouting, err = decodeIngestionRouting(routing, g.IngestionRouting)
	if err != nil {
		return err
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
	if historicalRecipe || routedToAnotherPlugin(g.IngestionRouting, *sourceMediaType, content.PluginOfRecipe(seg.Recipe)) {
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
