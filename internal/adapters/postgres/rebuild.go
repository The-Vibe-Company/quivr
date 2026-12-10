package postgres

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/operations"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// rebuildGapSQL selects current eligible Versions of Corpus $2 that target
// generation $3 does not yet cover: no projection coverage, or a segment of
// the target's segmentation whose vectors the routed generation serves
// without target vector coverage. A target with another segmentation (another
// ingestion plugin or version) gets its vectors with its projection. The same
// predicate lists work and validates activation, so they cannot drift. It
// requires aliases r and v and parameters $1 (organization), $2, $3.
// Served coverage is unique; the scalar probe keeps the bounded candidate
// lookup from hashing every covered Version into an EXISTS subplan.
var rebuildGapSQL = `r.organization=$1 AND r.corpus_id=$2 AND ` + eligibleVersionSQL + ` AND (
 NOT COALESCE((SELECT true FROM projection_coverage t WHERE t.organization=v.organization AND t.version_id=v.id AND t.generation_id=$3 AND ` + effectiveCoverageSQL("t") + `),false)
 OR EXISTS(SELECT 1 FROM segments sg JOIN LATERAL ` + embeddingCoverageForSegmentSQL("sg.organization", "sg.id") + ` ec ON true
  JOIN projection_coverage tc ON (tc.organization,tc.version_id,tc.segmentation_id,tc.generation_id)=(sg.organization,sg.version_id,sg.segmentation_id,$3) AND ` + effectiveCoverageSQL("tc") + `
  WHERE sg.organization=v.organization AND sg.version_id=v.id AND ec.generation_id<>$3
   AND ec.generation_id=` + routedGenerationSQL("r.organization", "r.corpus_id") + `
   AND NOT EXISTS(SELECT 1 FROM ` + embeddingCoverageForSegmentSQL("ec.organization", "ec.segment_id") + ` te WHERE te.organization=ec.organization AND te.segment_id=ec.segment_id AND te.generation_id=$3)))`

const currentVersionsSQL = `records r JOIN record_versions v ON (v.organization,v.id)=(r.organization,r.current_version_id)`

var (
	readOperationSQL = `SELECT ` + operationColumns + ` FROM operations WHERE organization=$1 AND id=$2`
	lockOperationSQL = readOperationSQL + ` FOR UPDATE`
)

func lockOperation(ctx context.Context, tx pgx.Tx, org, id string) (operations.Operation, error) {
	return scanOperation(tx.QueryRow(ctx, lockOperationSQL, org, id))
}

// lockJournalOperation takes the journal fence and then the Operation row lock
// in one round trip, keeping the routing -> journal -> Operation lock order.
// The Operation read is its own statement, so under READ COMMITTED its
// snapshot is taken once the journal lock is granted.
func lockJournalOperation(ctx context.Context, tx pgx.Tx, org, id string) (operations.Operation, error) {
	batch := journalBatch(org)
	batch.Queue(lockOperationSQL, org, id)
	return sendOperationBatch(ctx, tx, batch)
}

// readOperationUnderRouting takes the shared routing fence and reads the
// Operation, unlocked, in one round trip.
func readOperationUnderRouting(ctx context.Context, tx pgx.Tx, org, id string) (operations.Operation, error) {
	batch := &pgx.Batch{}
	batch.Queue(lockProjectionRoutingSQL, projectionRoutingLock, journalModeLock)
	batch.Queue(readOperationSQL, org, id)
	return sendOperationBatch(ctx, tx, batch)
}

// sendOperationBatch runs the lock statements of batch, then scans the
// Operation its last statement reads. Every path drains the batch.
func sendOperationBatch(ctx context.Context, tx pgx.Tx, batch *pgx.Batch) (operations.Operation, error) {
	results := tx.SendBatch(ctx, batch)
	defer results.Close()
	for range batch.Len() - 1 {
		if _, err := results.Exec(); err != nil {
			return operations.Operation{}, err
		}
	}
	op, err := scanOperation(results.QueryRow())
	if err != nil {
		return op, err
	}
	return op, results.Close()
}

func (s RebuildStore) BeginRebuild(ctx context.Context, org, id string) (retrieval.RebuildTarget, error) {
	var result0 retrieval.RebuildTarget
	err := retryJournalWrite(ctx, "BeginRebuild", func(ctx context.Context) error {
		var err error
		result0, err = s.beginRebuildAttempt(ctx, org, id)
		return err
	})
	if err == nil && s.Projection != nil && result0.Operation.State == operations.StateRunning {
		err = s.Projection.EnsureGeneration(ctx, result0.Generation.Collection, org, result0.Operation.CorpusID, result0.Generation.ID)
	}
	return result0, err
}

func (s RebuildStore) beginRebuildAttempt(ctx context.Context, org, id string) (retrieval.RebuildTarget, error) {
	var out retrieval.RebuildTarget
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback(ctx)
	op, err := lockJournalOperation(ctx, tx, org, id)
	if err != nil {
		return out, err
	}
	if op.State == operations.StateQueued || op.State == operations.StateRunning {
		// An Operation already outranked by the routed generation can never
		// activate; it fails before building anything.
		rank, err := rankAgainstRoute(ctx, tx, op)
		if err != nil {
			return out, err
		}
		if rank.failure != nil {
			if err = failOperation(ctx, tx, op, *rank.failure); err != nil {
				return out, err
			}
			op.State = operations.StateFailed
			op.Errors = []operations.Error{*rank.failure}
			out.Operation = op
			return out, tx.Commit(ctx)
		}
	}
	if op.State == operations.StateQueued {
		if _, err = tx.Exec(ctx, `UPDATE operations SET state='running',updated_at=now() WHERE organization=$1 AND id=$2`, org, id); err != nil {
			return out, err
		}
		if err = operationEvent(ctx, tx, org, op.CorpusID, id, operations.StateRunning); err != nil {
			return out, err
		}
		op.State = operations.StateRunning
	}
	// A target's source routing belongs to the same immutable plan as its
	// derivation. Record it before this generation can become a serving route.
	plan := ""
	if work, ok := plugins.WorkOf(ctx); ok {
		plan = work.Plan
	}
	if err = recordGenerationIngestion(ctx, tx, op.TargetGenerationID, plan); err != nil {
		return out, err
	}
	g := &out.Generation
	var cfg, spaces []byte
	if err = tx.QueryRow(ctx, `SELECT g.id,g.collection,g.profile_version,g.space_id,g.source_namespace_projected,g.spaces,g.spaces_projected,g.metadata_projected,g.item_keywords_projected,g.modality_projected,g.persons_projected,COALESCE(g.retrieval,c.retrieval) FROM `+effectiveGenerationsSQL+` g, corpora c WHERE g.id=$1 AND c.organization=$2 AND c.id=$3`, op.TargetGenerationID, org, op.CorpusID).Scan(&g.ID, &g.Collection, &g.ProfileVersion, &g.SpaceID, &g.SourceNamespaceProjected, &spaces, &g.SpacesProjected, &g.MetadataProjected, &g.ItemKeywordsProjected, &g.ModalityProjected, &g.PersonsProjected, &cfg); err != nil {
		return out, err
	}
	if g.Spaces, err = scanSpaces(spaces); err != nil {
		return out, err
	}
	if g.Fields, err = retrievalFields(cfg); err != nil {
		return out, err
	}
	if err = loadGenerationIngestion(ctx, tx, g); err != nil {
		return out, err
	}
	out.Operation = op
	if err = tx.QueryRow(ctx, `SELECT rebuild_cursor FROM operations WHERE organization=$1 AND id=$2`, org, id).Scan(&out.Cursor); err != nil {
		return out, err
	}
	return out, tx.Commit(ctx)
}

func (s RebuildStore) RebuildCandidates(ctx context.Context, org, id string, limit int) ([]retrieval.RebuildCandidate, error) {
	if err := s.advanceRebuildValidation(ctx, org, id, false); err != nil {
		return nil, err
	}
	var after string
	if err := s.Pool.QueryRow(ctx, `SELECT rebuild_cursor FROM operations WHERE organization=$1 AND id=$2`, org, id).Scan(&after); err != nil {
		return nil, notFound(err)
	}
	out, err := s.rebuildValidationCandidates(ctx, org, id, after, limit)
	if err != nil || len(out) > 0 || after == "" {
		return out, err
	}
	return s.rebuildValidationCandidates(ctx, org, id, "", limit)
}

// RebuildCandidatesAfter advances only the dispatch scan. Persisted progress
// and the final gap sweep remain owned by RebuildCandidates/CheckpointRebuild.
func (s RebuildStore) RebuildCandidatesAfter(ctx context.Context, org, id, after string, limit int) ([]retrieval.RebuildCandidate, error) {
	var corpusID, generationID string
	if err := s.Pool.QueryRow(ctx, `SELECT corpus_id,target_generation_id FROM operations WHERE organization=$1 AND id=$2`, org, id).Scan(&corpusID, &generationID); err != nil {
		return nil, notFound(err)
	}
	return s.rebuildCandidatesAfter(ctx, org, corpusID, generationID, after, limit)
}

// RebuildCandidatePending distinguishes withdrawn content from a still-eligible
// unreadable Version without depending on page size or dispatch progress.
func (s RebuildStore) RebuildCandidatePending(ctx context.Context, org, id, version string) (bool, error) {
	var corpusID, generationID string
	if err := s.Pool.QueryRow(ctx, `SELECT corpus_id,target_generation_id FROM operations WHERE organization=$1 AND id=$2`, org, id).Scan(&corpusID, &generationID); err != nil {
		return false, notFound(err)
	}
	var pending bool
	err := s.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM `+currentVersionsSQL+` WHERE `+rebuildGapSQL+` AND v.id=$4)`, org, corpusID, generationID, version).Scan(&pending)
	return pending, err
}

var rebuildVectorsRequiredSQL = `EXISTS(SELECT 1 FROM segments sg JOIN LATERAL ` + embeddingCoverageForSegmentSQL("sg.organization", "sg.id") + ` ec ON true JOIN ` + effectiveGenerationsSQL + ` rg ON rg.id=ec.generation_id JOIN ` + effectiveGenerationsSQL + ` tg ON tg.id=$3 WHERE sg.organization=v.organization AND sg.version_id=v.id AND ec.space_id=tg.space_id AND rg.space_id=tg.space_id AND ec.generation_id=` + routedGenerationSQL("r.organization", "r.corpus_id") + `)`

var rebuildCandidatesSQL = `WITH page AS MATERIALIZED (SELECT * FROM records WHERE organization=$1 AND corpus_id=$2 AND current_version_id>$5 ORDER BY current_version_id LIMIT GREATEST($4,256))
SELECT r.id,v.id,r.namespace,` + rebuildVectorsRequiredSQL + ` FROM page r JOIN record_versions v ON (v.organization,v.id)=(r.organization,r.current_version_id) WHERE ` + rebuildGapSQL + ` ORDER BY r.current_version_id LIMIT $4`

func (s RebuildStore) rebuildCandidatesAfter(ctx context.Context, org, corpusID, generationID, after string, limit int) ([]retrieval.RebuildCandidate, error) {
	// The current-version key gives the corpus index both the range and ordering.
	rows, err := s.Pool.Query(ctx, rebuildCandidatesSQL, org, corpusID, generationID, limit, after)
	if err != nil {
		return nil, err
	}
	return collectRebuildCandidates(rows)
}

func collectRebuildCandidates(rows pgx.Rows) ([]retrieval.RebuildCandidate, error) {
	defer rows.Close()
	var err error
	out := []retrieval.RebuildCandidate{}
	for rows.Next() {
		var c retrieval.RebuildCandidate
		if err = rows.Scan(&c.RecordID, &c.VersionID, &c.SourceNamespace, &c.VectorsRequired); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s RebuildStore) CoverRebuild(ctx context.Context, org, id string, seg content.Segmentation, artifacts []content.Embedding) (bool, error) {
	out := s.coverRebuild(ctx, org, id, []retrieval.RebuildCoverage{{Segmentation: seg, Artifacts: artifacts}})
	return out[0].Covered, out[0].Err
}

// errCoverRebuildItem reports a batch item whose CoverRebuild result differs
// from coverage: it would fail, or be withdrawn after its preparation. The
// batch rolls back and is bisected until that item is covered alone.
var errCoverRebuildItem = errors.New("rebuild coverage item needs its own transaction")

// coverRebuildSerialBatch is the failed batch size at or below which covering
// each item alone takes no more transactions than bisecting further.
const coverRebuildSerialBatch = 4

// CoverRebuildBatch records the coverage of several Versions with one
// Operation lock, one coverage insert and one progress update. Each result
// equals CoverRebuild's for that item: an item that would fail, or lose its
// eligibility after preparation, rolls the batch back, which is then split in
// two halves covered in order the same way, down to coverRebuildSerialBatch
// items covered alone. One such item among n costs about 2·log2(n)
// transactions instead of n.
func (s RebuildStore) CoverRebuildBatch(ctx context.Context, org, id string, items []retrieval.RebuildCoverage) []retrieval.RebuildCovered {
	out := s.coverRebuild(ctx, org, id, items)
	if len(items) <= 1 || len(out) == 0 || !errors.Is(out[0].Err, errCoverRebuildItem) {
		return out
	}
	if len(items) <= coverRebuildSerialBatch {
		for i := range items {
			out[i] = s.coverRebuild(ctx, org, id, items[i:i+1])[0]
		}
		return out
	}
	half := len(items) / 2
	return append(s.CoverRebuildBatch(ctx, org, id, items[:half]), s.CoverRebuildBatch(ctx, org, id, items[half:])...)
}

func (s RebuildStore) coverRebuild(ctx context.Context, org, id string, items []retrieval.RebuildCoverage) []retrieval.RebuildCovered {
	var out []retrieval.RebuildCovered
	err := retryJournalWrite(ctx, "CoverRebuild", func(ctx context.Context) error {
		var err error
		out, err = s.coverRebuildAttempt(ctx, org, id, items)
		return err
	})
	if err != nil {
		// A failure before any per-item outcome applies to every item.
		out = make([]retrieval.RebuildCovered, len(items))
		for i := range out {
			out[i].Err = err
		}
	}
	return out
}

// rebuildEligibilitySQL reports, for each Version $2 in order, whether it
// exists and is a current eligible Version of Corpus $3.
var rebuildEligibilitySQL = `SELECT e.found IS NOT NULL,e.eligible FROM unnest($2::text[]) WITH ORDINALITY k(id,ord)
 LEFT JOIN LATERAL (SELECT true AS found,` + eligibleVersionSQL + ` AND r.corpus_id=$3 AND r.current_version_id=v.id AS eligible
  FROM record_versions v JOIN records r ON (r.organization,r.id)=(v.organization,v.record_id) WHERE v.organization=$1 AND v.id=k.id) e ON true
 ORDER BY k.ord`

func rebuildEligibility(ctx context.Context, tx pgx.Tx, org, corpusID string, items []retrieval.RebuildCoverage) ([]bool, error) {
	ids := make([]string, len(items))
	for i, item := range items {
		ids[i] = item.Segmentation.VersionID
	}
	rows, err := tx.Query(ctx, rebuildEligibilitySQL, org, ids, corpusID)
	if err != nil {
		return nil, err
	}
	type row struct {
		found    bool
		eligible *bool
	}
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var out row
		err := r.Scan(&out.found, &out.eligible)
		return out, err
	})
	if err != nil {
		return nil, err
	}
	out := make([]bool, len(got))
	for i, r := range got {
		switch {
		case !r.found:
			return nil, itemFailure(items, corpus.ErrNotFound)
		case r.eligible == nil:
			return nil, itemFailure(items, errors.New("rebuild eligibility is undefined"))
		}
		out[i] = *r.eligible
	}
	return out, nil
}

// itemFailure is the error one item of items returns: its own when it is
// alone, otherwise a request to cover each item in its own transaction.
func itemFailure(items []retrieval.RebuildCoverage, err error) error {
	if len(items) == 1 || isDeadlock(err) {
		return err
	}
	return errCoverRebuildItem
}

// rebuildDigestsSQL returns the durable digest of each segmentation, in order.
const rebuildDigestsSQL = `SELECT s.digest FROM unnest($2::text[],$3::text[]) WITH ORDINALITY k(id,version_id,ord)
 LEFT JOIN segmentations s ON s.organization=$1 AND s.id=k.id AND s.version_id=k.version_id ORDER BY k.ord`

// rebuildTargetSQL reads the target generation's vector spaces.
var rebuildTargetSQL = `SELECT space_id,spaces,spaces_projected FROM ` + effectiveGenerationsSQL + ` WHERE id=$1`

// readRebuildDigestsAndTarget reads the segmentation digests and the target
// generation in one round trip. check judges the digests before the target is
// scanned, so a digest conflict keeps precedence over a target read failure.
// Both are plain reads under locks already held; neither depends on the other.
func readRebuildDigestsAndTarget(ctx context.Context, tx pgx.Tx, org, generationID string, segmentations, versions []string, check func([]*string) error) (content.Generation, error) {
	target := content.Generation{ID: generationID}
	batch := &pgx.Batch{}
	batch.Queue(rebuildDigestsSQL, org, segmentations, versions)
	batch.Queue(rebuildTargetSQL, generationID)
	results := tx.SendBatch(ctx, batch)
	defer results.Close()
	rows, err := results.Query()
	if err != nil {
		return target, err
	}
	digests, err := pgx.CollectRows(rows, pgx.RowTo[*string])
	if err != nil {
		return target, err
	}
	if err = check(digests); err != nil {
		return target, err
	}
	var spaces []byte
	if err = results.QueryRow().Scan(&target.SpaceID, &spaces, &target.SpacesProjected); err != nil {
		return target, err
	}
	if err = results.Close(); err != nil {
		return target, err
	}
	target.Spaces, err = scanSpaces(spaces)
	return target, err
}

// prepareRebuildCoverage inserts target coverage for the hinted items, in
// Version order so concurrent batches lock shared rows in one order. It
// returns the Versions each item newly covered and the total passage/space
// entries newly covered across the batch.
func prepareRebuildCoverage(ctx context.Context, tx pgx.Tx, org string, op operations.Operation, items []retrieval.RebuildCoverage, prepared []bool) (indexed []int64, passages int64, err error) {
	order := make([]int, 0, len(items))
	for i := range items {
		if prepared[i] {
			order = append(order, i)
		}
	}
	slices.SortFunc(order, func(a, b int) int {
		return cmp.Compare(items[a].Segmentation.VersionID, items[b].Segmentation.VersionID)
	})
	segmentations, versions := make([]string, len(order)), make([]string, len(order))
	totalArtifacts := 0
	for n, i := range order {
		segmentations[n], versions[n] = items[i].Segmentation.ID, items[i].Segmentation.VersionID
		totalArtifacts += len(items[i].Artifacts)
	}
	target, err := readRebuildDigestsAndTarget(ctx, tx, org, op.TargetGenerationID, segmentations, versions, func(digests []*string) error {
		for n, i := range order {
			if digests[n] == nil || *digests[n] != content.SegmentationDigest(items[i].Segmentation) {
				return itemFailure(items, content.ErrConflict)
			}
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	rows, err := tx.Query(ctx, `INSERT INTO projection_coverage(organization,version_id,generation_id,segmentation_id)
 SELECT $1,k.version_id,$2,k.segmentation_id FROM unnest($3::text[],$4::text[]) k(version_id,segmentation_id) ORDER BY k.version_id
 ON CONFLICT DO NOTHING RETURNING version_id`, org, op.TargetGenerationID, versions, segmentations)
	if err != nil {
		return nil, 0, err
	}
	inserted, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, 0, err
	}
	indexed = make([]int64, len(items))
	byVersion := make(map[string]int, len(order))
	for _, i := range order {
		byVersion[items[i].Segmentation.VersionID] = i
	}
	for _, version := range inserted {
		if i, ok := byVersion[version]; ok {
			indexed[i]++
		}
	}
	allArtifacts := make([]content.Embedding, 0, totalArtifacts)
	for _, i := range order {
		seg := items[i].Segmentation
		for _, a := range items[i].Artifacts {
			if a.VersionID != seg.VersionID || a.SegmentationID != seg.ID {
				return nil, 0, itemFailure(items, content.ErrInvalid)
			}
			allArtifacts = append(allArtifacts, a)
		}
	}
	passages, err = insertRebuildEmbeddingCoverageBatch(ctx, tx, org, op.ID, versions, target, allArtifacts)
	if err == pgx.ErrNoRows {
		err = content.ErrConflict
	}
	if err != nil {
		return nil, 0, itemFailure(items, err)
	}
	return indexed, passages, nil
}

func (s RebuildStore) coverRebuildAttempt(ctx context.Context, org, id string, items []retrieval.RebuildCoverage) ([]retrieval.RebuildCovered, error) {
	if len(items) == 0 {
		return nil, nil
	}
	seen := make(map[string]bool, len(items))
	for _, item := range items {
		if seen[item.Segmentation.VersionID] {
			return nil, errCoverRebuildItem
		}
		seen[item.Segmentation.VersionID] = true
	}
	tx, err := database(ctx, s.Pool).Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	// The hint is read under the shared routing fence, in the same round trip.
	hintOp, err := readOperationUnderRouting(ctx, tx, org, id)
	if err != nil {
		return nil, err
	}
	prepared, err := rebuildEligibility(ctx, tx, org, hintOp.CorpusID, items)
	if err != nil {
		return nil, err
	}
	anyPrepared := false
	for i := range prepared {
		prepared[i] = prepared[i] && hintOp.State == operations.StateRunning
		anyPrepared = anyPrepared || prepared[i]
	}
	indexed := make([]int64, len(items))
	var preparedPassages int64
	if anyPrepared {
		if _, err = prepareJournal(ctx, tx, func(tx pgx.Tx) error {
			indexed, preparedPassages, err = prepareRebuildCoverage(ctx, tx, org, hintOp, items, prepared)
			return err
		}); err != nil {
			return nil, err
		}
	}
	op, err := lockJournalOperation(ctx, tx, org, id)
	if err != nil {
		return nil, err
	}
	if op.State != operations.StateRunning {
		return nil, operations.ErrNotRunning
	}
	eligible, err := rebuildEligibility(ctx, tx, org, op.CorpusID, items)
	if err != nil {
		return nil, err
	}
	out := make([]retrieval.RebuildCovered, len(items))
	var versions int64
	covered := false
	for i := range items {
		switch {
		case !eligible[i] && prepared[i]:
			// Withdrawn or superseded meanwhile; its prepared coverage must
			// roll back with its own transaction.
			if len(items) == 1 {
				return out, nil
			}
			return nil, errCoverRebuildItem
		case !eligible[i]:
			// Withdrawn or superseded meanwhile; canonical hydration already hides it.
		case !prepared[i]:
			out[i].Err = ErrGenerationChanged
		default:
			out[i].Covered, covered = true, true
			versions += indexed[i]
		}
	}
	if !covered {
		// Nothing to record; like a single refused item, commit nothing.
		return out, nil
	}
	// Coverage insert deltas count Versions and passage/space entries separately.
	if _, err = tx.Exec(ctx, `UPDATE operations SET counters=counters || jsonb_build_object(
 'versions_covered',coalesce((counters->>'versions_covered')::bigint,0)+$3,
 'passages_covered',coalesce((counters->>'passages_covered')::bigint,0)+$4),
 updated_at=now() WHERE organization=$1 AND id=$2`, org, id, versions, preparedPassages); err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

var _ retrieval.BatchRebuildStore = RebuildStore{}

func (s RebuildStore) ActivateRebuild(ctx context.Context, org, id string) (bool, error) {
	var state string
	if err := s.Pool.QueryRow(ctx, `SELECT state FROM operations WHERE organization=$1 AND id=$2`, org, id).Scan(&state); err != nil {
		return false, notFound(err)
	}
	if state == operations.StateRunning {
		if err := s.advanceRebuildValidation(ctx, org, id, true); err != nil {
			return false, err
		}
	}

	var result0 bool
	err := retryJournalWrite(ctx, "ActivateRebuild", func(ctx context.Context) error {
		var err error
		result0, err = s.activateRebuildAttempt(ctx, org, id)
		return err
	})
	return result0, err
}

// rebuildActivationNeedsFence reports whether activateRebuildAttempt has a
// ready cutover or terminal transition to apply under the exclusive routing
// fence, avoiding a blocking lock wait while validation is still scanning or
// pending gaps remain.
func (s RebuildStore) rebuildActivationNeedsFence(ctx context.Context, tx pgx.Tx, org, id string) (bool, error) {
	op, err := scanOperation(tx.QueryRow(ctx, readOperationSQL, org, id))
	if err != nil {
		return false, err
	}
	if op.State != operations.StateRunning {
		return true, nil
	}
	rank, err := rankAgainstRoute(ctx, tx, op)
	if err != nil {
		return false, err
	}
	if rank.routed == op.TargetGenerationID || rank.failure != nil {
		return true, nil
	}
	validation, err := readRebuildValidationFingerprint(ctx, tx, org, id)
	if err != nil || !validation.found || !bytes.Equal(validation.validated, validation.fingerprint) {
		return false, err
	}
	scanned, ownerGap := validation.scanned, validation.ownerGap
	if ownerGap {
		return true, nil
	}
	if !scanned {
		return false, nil
	}
	var unchecked, incompatible, dirty bool
	if err = tx.QueryRow(ctx, `SELECT
 COALESCE((SELECT true FROM projection_rebuild_dirty_records WHERE organization=$1 AND operation_id=$2 AND NOT checked ORDER BY record_id LIMIT 1),false),
 COALESCE((SELECT true FROM projection_rebuild_dirty_records WHERE organization=$1 AND operation_id=$2 AND checked AND owner_gap ORDER BY record_id LIMIT 1),false),
 COALESCE((SELECT true FROM projection_rebuild_dirty_records WHERE organization=$1 AND operation_id=$2 ORDER BY record_id LIMIT 1),false)`, org, id).Scan(&unchecked, &incompatible, &dirty); err != nil {
		return false, err
	}
	if unchecked {
		return false, nil
	}
	if incompatible {
		return true, nil
	}
	return !dirty, nil
}

type rebuildValidationRead struct {
	found                  bool
	validated, fingerprint []byte
	scanned, ownerGap      bool
}

// readRebuildValidationFingerprint reads the validation row and the current
// fingerprint in one round trip. Without a validation row, the fingerprint
// result is discarded as before; both are unlocked reads.
func readRebuildValidationFingerprint(ctx context.Context, tx pgx.Tx, org, id string) (rebuildValidationRead, error) {
	var out rebuildValidationRead
	batch := &pgx.Batch{}
	batch.Queue(`SELECT fingerprint,scanned,owner_gap FROM projection_rebuild_validation WHERE organization=$1 AND operation_id=$2`, org, id)
	batch.Queue(rebuildFingerprintSQL, org, id)
	results := tx.SendBatch(ctx, batch)
	defer results.Close()
	err := results.QueryRow().Scan(&out.validated, &out.scanned, &out.ownerGap)
	if errors.Is(err, pgx.ErrNoRows) {
		// Not validated yet: not ready, whatever the fingerprint read gave.
		// The deferred Close drains it.
		return out, nil
	}
	if err != nil {
		return out, err
	}
	out.found = true
	if err = results.QueryRow().Scan(&out.fingerprint); err != nil {
		return out, err
	}
	return out, results.Close()
}

func (s RebuildStore) activateRebuildAttempt(ctx context.Context, org, id string) (bool, error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	// The exclusive routing fence drains every canonical coverage writer.
	// Try non-blocking first; under continuous live ingestion, wait with a
	// bounded lock_timeout only when the Operation is actually ready to act.
	acquired, err := tryAcquireRebuildRoutingFence(ctx, tx)
	if err != nil {
		return false, err
	}
	if !acquired {
		needsFence, err := s.rebuildActivationNeedsFence(ctx, tx, org, id)
		if err != nil || !needsFence {
			return false, err
		}
		acquired, err = acquireRebuildRoutingFenceBlocking(ctx, tx)
		if err != nil || !acquired {
			return false, err
		}
	}
	op, err := lockJournalOperation(ctx, tx, org, id)
	if err != nil {
		return false, err
	}
	rank, err := rankAgainstRoute(ctx, tx, op)
	if err != nil {
		return false, err
	}
	result, _ := json.Marshal(map[string]string{"projection_generation_id": op.TargetGenerationID})
	if rank.routed == op.TargetGenerationID {
		// Recovery after activation: record the same target's outcome once.
		if op.State != operations.StateSucceeded {
			if err = succeed(ctx, tx, op, result); err != nil {
				return false, err
			}
		}
		return true, tx.Commit(ctx)
	}
	if op.State != operations.StateRunning {
		return false, operations.ErrNotRunning
	}
	// An outranked generation would revert the configuration or undo a later
	// request; it fails instead of activating.
	if rank.failure != nil {
		if err = failOperation(ctx, tx, op, *rank.failure); err != nil {
			return false, err
		}
		if err = tx.Commit(ctx); err != nil {
			return false, err
		}
		return false, operations.ErrNotRunning
	}
	var validated []byte
	var scanned, ownerGap bool
	err = tx.QueryRow(ctx, `SELECT fingerprint,scanned,owner_gap FROM projection_rebuild_validation WHERE organization=$1 AND operation_id=$2 FOR UPDATE`, org, id).Scan(&validated, &scanned, &ownerGap)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, tx.Commit(ctx)
	}
	if err != nil {
		return false, err
	}
	fingerprint, err := rebuildFingerprint(ctx, tx, org, id)
	if err != nil {
		return false, err
	}
	if !bytes.Equal(validated, fingerprint) {
		return false, tx.Commit(ctx)
	}
	if ownerGap {
		if err = failOperation(ctx, tx, op, operations.Error{Code: "unsupported_vector_space", Message: "the rebuilt generation no longer matches the serving ingestion routing"}); err != nil {
			return false, err
		}
		if err = tx.Commit(ctx); err != nil {
			return false, err
		}
		return false, operations.ErrNotRunning
	}
	if !scanned {
		return false, tx.Commit(ctx)
	}
	var dirty, unchecked, incompatible bool
	if err = tx.QueryRow(ctx, `SELECT
 COALESCE((SELECT true FROM projection_rebuild_dirty_records WHERE organization=$1 AND operation_id=$2 AND NOT checked ORDER BY record_id LIMIT 1),false),
 COALESCE((SELECT true FROM projection_rebuild_dirty_records WHERE organization=$1 AND operation_id=$2 AND checked AND owner_gap ORDER BY record_id LIMIT 1),false),
 COALESCE((SELECT true FROM projection_rebuild_dirty_records WHERE organization=$1 AND operation_id=$2 ORDER BY record_id LIMIT 1),false)`, org, id).Scan(&unchecked, &incompatible, &dirty); err != nil {
		return false, err
	}
	if unchecked {
		return false, tx.Commit(ctx)
	}
	if incompatible {
		if err = failOperation(ctx, tx, op, operations.Error{Code: "unsupported_vector_space", Message: "the rebuilt generation no longer matches the serving ingestion routing"}); err != nil {
			return false, err
		}
		if err = tx.Commit(ctx); err != nil {
			return false, err
		}
		return false, operations.ErrNotRunning
	}
	if dirty {
		return false, tx.Commit(ctx)
	}
	// Compare-and-set on the generation read under the journal lock: a route
	// changed by any other writer aborts this activation instead of being
	// overwritten.
	// A previously staged target was not a serving route. Its owner settings
	// must be restaged now, as well as recounting this Corpus's records.
	if err = markRoutingGeneration(ctx, tx, op.TargetGenerationID); err != nil {
		return false, err
	}
	if err = markRoutingCorpus(ctx, tx, org, op.CorpusID); err != nil {
		return false, err
	}
	if s.Projection != nil {
		// Tenant activity reconciliation waits for this cutover, then
		// applies any archive request that committed concurrently.
		var archived bool
		var collection string
		err = tx.QueryRow(ctx, `SELECT c.archived,g.collection FROM corpora c, projection_generations g
 WHERE c.organization=$1 AND c.id=$2 AND g.id=$3`, org, op.CorpusID, op.TargetGenerationID).Scan(&archived, &collection)
		if err != nil {
			return false, err
		}
		if err := s.Projection.SetGenerationActive(withProjectionTx(ctx, s.Pool, tx), collection, org, op.CorpusID, op.TargetGenerationID, !archived); err != nil {
			return false, err
		}
	}
	tag, err := tx.Exec(ctx, `INSERT INTO corpus_projection_routes(organization,corpus_id,generation_id,acceptance_seq) VALUES($1,$2,$3,$4)
ON CONFLICT(organization,corpus_id) DO UPDATE SET generation_id=EXCLUDED.generation_id,acceptance_seq=EXCLUDED.acceptance_seq WHERE corpus_projection_routes.generation_id=$5`, org, op.CorpusID, op.TargetGenerationID, rank.sequence, rank.routed)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() != 1 {
		return false, errRouteChanged
	}
	if err = succeed(ctx, tx, op, result); err != nil {
		return false, err
	}
	if _, err = tx.Exec(ctx, `DELETE FROM projection_rebuild_validation WHERE organization=$1 AND operation_id=$2`, org, id); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

var errRouteChanged = errors.New("projection route changed during activation")

// routeRank compares an Operation with the route currently serving its Corpus.
type routeRank struct {
	routed   string
	sequence int64
	failure  *operations.Error
}

// rankAgainstRoute orders an Operation against the routed generation by
// (retrieval configuration version, acceptance sequence): a newer
// configuration always outranks an older one, and with the same configuration
// the later-accepted Operation wins. Callers hold the Organization journal
// lock, which every route writer takes, so ranking and the route switch are
// serialized.
func rankAgainstRoute(ctx context.Context, tx pgx.Tx, op operations.Operation) (routeRank, error) {
	var rank routeRank
	var olderConfig, laterAccepted bool
	err := tx.QueryRow(ctx, `SELECT r.id,o.acceptance_seq,t.retrieval_version<r.retrieval_version,
 t.retrieval_version=r.retrieval_version AND o.acceptance_seq<COALESCE((SELECT cr.acceptance_seq FROM corpus_projection_routes cr WHERE cr.organization=o.organization AND cr.corpus_id=o.corpus_id AND cr.generation_id=r.id),0)
FROM operations o JOIN `+effectiveGenerationsSQL+` t ON t.id=o.target_generation_id
JOIN `+effectiveGenerationsSQL+` r ON r.id=`+routedGenerationSQL("o.organization", "o.corpus_id")+`
WHERE o.organization=$1 AND o.id=$2`, op.Organization, op.ID).Scan(&rank.routed, &rank.sequence, &olderConfig, &laterAccepted)
	if err != nil || rank.routed == op.TargetGenerationID {
		return rank, err
	}
	switch {
	case olderConfig:
		rank.failure = &operations.Error{Code: operations.ErrSuperseded.Error(), Message: "a newer retrieval configuration is already effective"}
	case laterAccepted:
		rank.failure = &operations.Error{Code: operations.ErrOperationSuperseded.Error(), Message: "a later-accepted Operation for this Corpus is already effective"}
	}
	return rank, nil
}

func succeed(ctx context.Context, tx pgx.Tx, op operations.Operation, result []byte) error {
	if _, err := tx.Exec(ctx, `UPDATE operations SET state='succeeded',result=$3,updated_at=now() WHERE organization=$1 AND id=$2`, op.Organization, op.ID, result); err != nil {
		return err
	}
	return operationEvent(ctx, tx, op.Organization, op.CorpusID, op.ID, operations.StateSucceeded)
}

func (s RebuildStore) FailRebuild(ctx context.Context, org, id string, failure operations.Error) error {
	err := retryJournalWrite(ctx, "FailRebuild", func(ctx context.Context) error {
		return s.failRebuildAttempt(ctx, org, id, failure)
	})
	return err
}

func (s RebuildStore) failRebuildAttempt(ctx context.Context, org, id string, failure operations.Error) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockJournal(ctx, tx, org); err != nil {
		return err
	}
	op, err := lockOperation(ctx, tx, org, id)
	if err != nil {
		return err
	}
	if op.State != operations.StateQueued && op.State != operations.StateRunning {
		return tx.Commit(ctx)
	}
	if err = failOperation(ctx, tx, op, failure); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func failOperation(ctx context.Context, tx pgx.Tx, op operations.Operation, failure operations.Error) error {
	errs, _ := json.Marshal([]operations.Error{failure})
	if _, err := tx.Exec(ctx, `UPDATE operations SET state='failed',errors=$3,updated_at=now() WHERE organization=$1 AND id=$2`, op.Organization, op.ID, errs); err != nil {
		return err
	}
	return operationEvent(ctx, tx, op.Organization, op.CorpusID, op.ID, operations.StateFailed)
}

var _ retrieval.RebuildStore = RebuildStore{}

// RebuildStore persists rebuild state.
type RebuildStore struct {
	Pool       *pgxpool.Pool
	Projection CorpusProjection
}

// CheckpointRebuild persists an exclusive position below unfinished work.
// A reconciliation scan may restart below the old cursor.
func (s RebuildStore) CheckpointRebuild(ctx context.Context, org, id, after string) error {
	tag, err := s.Pool.Exec(ctx, `UPDATE operations SET rebuild_cursor=$3,updated_at=now() WHERE organization=$1 AND id=$2 AND state='running'`, org, id, after)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return operations.ErrNotRunning
	}
	return nil
}
