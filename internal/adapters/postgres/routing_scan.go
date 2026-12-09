package postgres

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/routing"
	"github.com/jackc/pgx/v5"
)

type routingRecord struct {
	org, id  string
	revision int64
}

type routingGapRow struct {
	org           string
	recordID      string
	corpus        string
	version       string
	owner         string
	space         string
	missing       int64
	fallbackOwner string
	fallbackSpace string
	required      bool
}

func (s RoutingStore) scanRoutingRecords(ctx context.Context, tx pgx.Tx, w *routingWork) error {
	rows, err := tx.Query(ctx, `SELECT organization,id FROM records WHERE (organization,id)>($1,$2) ORDER BY organization,id LIMIT $3`, w.cursorOrg, w.cursorRecord, routingBatch)
	if err != nil {
		return err
	}
	batch, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (routingRecord, error) {
		var v routingRecord
		err := r.Scan(&v.org, &v.id)
		return v, err
	})
	if err != nil {
		return err
	}
	if len(batch) > 0 {
		if err = s.countRoutingRecords(ctx, tx, w, batch, false); err != nil {
			return err
		}
		last := batch[len(batch)-1]
		w.cursorOrg, w.cursorRecord = last.org, last.id
	}
	phase := "scan"
	if len(batch) < routingBatch {
		phase = "reconcile"
		if w.settings.NoRoutingChange {
			phase = "cutover"
		}
	}
	_, err = tx.Exec(ctx, `UPDATE routing_operations SET phase=$3,cursor_organization=$4,cursor_record=$5,
 counters=jsonb_set(counters,'{records_scanned}',to_jsonb(COALESCE((counters->>'records_scanned')::bigint,0)+$6::bigint)) WHERE organization=$1 AND id=$2`, w.org, w.id, phase, w.cursorOrg, w.cursorRecord, len(batch))
	return err
}

// countRoutingRecords evaluates routing coverage gaps for a batch of records
// using set-based UNNEST queries rather than per-record SQL round trips.
func (s RoutingStore) countRoutingRecords(ctx context.Context, tx pgx.Tx, w *routingWork, batch []routingRecord, deleteDirty bool) error {
	if len(batch) == 0 {
		return nil
	}
	idxs := make([]int32, len(batch))
	orgs := make([]string, len(batch))
	recIDs := make([]string, len(batch))
	for i, r := range batch {
		idxs[i] = int32(i)
		orgs[i] = r.org
		recIDs[i] = r.id
	}

	type recordMeta struct {
		idx               int32
		corpus            string
		version           string
		generation        string
		media             string
		oldRoute          []byte
		oldSpaces         []byte
		oldPrimary        string
		nextRoute         []byte
		spaces            []byte
		primary           string
		hasPrevGap        bool
		prevOwner         string
		prevSpace         string
		prevMissing       int64
		prevFallbackOwner string
		prevFallbackSpace string
	}

	rows, err := tx.Query(ctx, `SELECT k.idx,rv.corpus_id,rv.version_id,g.id,COALESCE(NULLIF(ar.source_media_type,''),'text/plain'),
 g.ingestion_routing,g.spaces,g.space_id,o.ingestion_routing,o.spaces,o.space_id,
 prev_gap.owner_plugin_id IS NOT NULL,COALESCE(prev_gap.owner_plugin_id,''),COALESCE(prev_gap.space_id,''),
 COALESCE(prev_gap.missing_segments,0),COALESCE(prev_gap.fallback_owner,''),COALESCE(prev_gap.fallback_space,'')
 FROM unnest($1::int[],$2::text[],$3::text[]) k(idx,organization,record_id)
 JOIN LATERAL (
  SELECT r.corpus_id,v.id AS version_id,v.slot,`+routedGenerationSQL("r.organization", "r.corpus_id")+` AS generation_id
  FROM records r JOIN record_versions v ON (v.organization,v.id)=(r.organization,r.current_version_id)
  WHERE r.organization=k.organization AND r.id=k.record_id AND `+eligibleVersionPointSQL+`
  OFFSET 0
 ) rv ON true
 JOIN accepted_revisions ar ON (ar.organization,ar.record_id,ar.slot)=(k.organization,k.record_id,rv.slot)
 JOIN `+effectiveGenerationsSQL+` g ON g.id=rv.generation_id
 JOIN routing_generation_settings o ON (o.epoch,o.generation_id)=($4,g.id)
 LEFT JOIN LATERAL (
  SELECT pg.owner_plugin_id,pg.space_id,pg.missing_segments,pg.fallback_owner,pg.fallback_space
  FROM routing_coverage_gaps pg
  WHERE pg.epoch=$5 AND pg.organization=k.organization AND pg.record_id=k.record_id AND pg.version_id=rv.version_id
  OFFSET 0
 ) prev_gap ON true
 ORDER BY k.idx`, idxs, orgs, recIDs, w.id, w.previousEpoch)
	if err != nil {
		return err
	}
	metas, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (recordMeta, error) {
		var m recordMeta
		err := r.Scan(
			&m.idx, &m.corpus, &m.version, &m.generation, &m.media,
			&m.oldRoute, &m.oldSpaces, &m.oldPrimary,
			&m.nextRoute, &m.spaces, &m.primary,
			&m.hasPrevGap, &m.prevOwner, &m.prevSpace, &m.prevMissing, &m.prevFallbackOwner, &m.prevFallbackSpace,
		)
		return m, err
	})
	if err != nil {
		return err
	}

	var (
		planPrevious       content.IngestionRouting
		planPreviousLoaded bool
	)
	type coverageCandidate struct {
		meta     recordMeta
		rec      routingRecord
		previous content.IngestionRouting
		owner    string
		space    string
		carries  bool
	}
	var (
		gaps       []routingGapRow
		candidates []coverageCandidate
	)

	// Unchanged formats carry their exact rollback fallback into the next epoch.
	// Those gaps remain visible for recovery but do not gate an unrelated switch.
	preserveGap := func(r routingRecord, m recordMeta) {
		if !m.hasPrevGap || m.prevMissing <= 0 {
			return
		}
		gaps = append(gaps, routingGapRow{
			org:           r.org,
			recordID:      r.id,
			corpus:        m.corpus,
			version:       m.version,
			owner:         m.prevOwner,
			space:         m.prevSpace,
			missing:       m.prevMissing,
			fallbackOwner: m.prevFallbackOwner,
			fallbackSpace: m.prevFallbackSpace,
			required:      false,
		})
	}

	for _, m := range metas {
		r := batch[m.idx]
		var previous content.IngestionRouting
		if len(m.oldRoute) > 0 {
			if err = json.Unmarshal(m.oldRoute, &previous); err != nil {
				return err
			}
		} else if w.previousPlan != "" {
			if !planPreviousLoaded {
				planPrevious, err = planIngestionRouting(ctx, tx, w.previousPlan)
				if err != nil {
					return err
				}
				planPreviousLoaded = true
			}
			previous = planPrevious
		}
		owner, space := w.settings.Owner, w.command.Target
		if w.command.Kind == routing.KindPromotion && previous.For(m.media) != "" && previous.For(m.media) != owner {
			preserveGap(r, m)
			continue
		}
		if w.command.Kind != routing.KindPromotion {
			var next content.IngestionRouting
			if len(m.nextRoute) > 0 {
				if err = json.Unmarshal(m.nextRoute, &next); err != nil {
					return err
				}
			}
			if w.settings.NoRoutingChange || w.settings.Routing == nil || previous.For(m.media) == next.For(m.media) {
				preserveGap(r, m)
				continue
			}
			owner = next.For(m.media)
			space = ""
			for _, sp := range w.settings.Spaces {
				if sp.OwnerPluginID == owner && sp.Role == content.SpaceServed {
					space = sp.ID
					break
				}
			}
		}
		carried, err := scanSpaces(m.spaces)
		if err != nil {
			return err
		}
		carries := (content.Generation{SpaceID: m.primary, Spaces: carried, SpacesProjected: true}).Carries(space)
		candidates = append(candidates, coverageCandidate{
			meta:     m,
			rec:      r,
			previous: previous,
			owner:    owner,
			space:    space,
			carries:  carries,
		})
	}

	if len(candidates) > 0 {
		cIdxs := make([]int32, len(candidates))
		cOrgs := make([]string, len(candidates))
		cVersions := make([]string, len(candidates))
		cGens := make([]string, len(candidates))
		cOwners := make([]string, len(candidates))
		cSpaces := make([]string, len(candidates))
		cCountAll := make([]bool, len(candidates))
		for i, c := range candidates {
			cIdxs[i] = int32(i)
			cOrgs[i] = c.rec.org
			cVersions[i] = c.meta.version
			cGens[i] = c.meta.generation
			cOwners[i] = c.owner
			cSpaces[i] = c.space
			cCountAll[i] = !c.carries
		}
		covRows, err := tx.Query(ctx, `SELECT k.idx,pc.segmentation_id IS NOT NULL,COALESCE(seg.missing,0)::bigint
 FROM unnest($1::int[],$2::text[],$3::text[],$4::text[],$5::text[],$6::text[],$7::boolean[])
      k(idx,organization,version_id,generation_id,plugin_id,space_id,count_all)
 LEFT JOIN LATERAL (
  SELECT pc.segmentation_id FROM projection_coverage pc
  WHERE pc.organization=k.organization AND pc.version_id=k.version_id AND pc.generation_id=k.generation_id AND pc.plugin_id=k.plugin_id
  OFFSET 0
 ) pc ON true
 LEFT JOIN LATERAL (
  SELECT count(*)::bigint AS missing FROM segments sg
  WHERE pc.segmentation_id IS NOT NULL AND k.space_id<>''
    AND sg.organization=k.organization AND sg.version_id=k.version_id AND sg.segmentation_id=pc.segmentation_id
    AND (k.count_all OR NOT EXISTS(SELECT FROM `+embeddingCoverageForSegmentSQL("sg.organization", "sg.id")+` ec
         WHERE ec.organization=sg.organization AND ec.segment_id=sg.id AND ec.generation_id=k.generation_id AND ec.space_id=k.space_id))
  OFFSET 0
 ) seg ON true
 ORDER BY k.idx`, cIdxs, cOrgs, cVersions, cGens, cOwners, cSpaces, cCountAll)
		if err != nil {
			return err
		}
		type coverageResult struct {
			idx         int32
			hasCoverage bool
			missing     int64
		}
		results, err := pgx.CollectRows(covRows, func(r pgx.CollectableRow) (coverageResult, error) {
			var res coverageResult
			err := r.Scan(&res.idx, &res.hasCoverage, &res.missing)
			return res, err
		})
		if err != nil {
			return err
		}
		for _, res := range results {
			c := candidates[res.idx]
			if !res.hasCoverage && w.command.Kind == routing.KindPromotion {
				preserveGap(c.rec, c.meta)
				continue
			}
			missing := res.missing
			if !res.hasCoverage || c.space == "" {
				missing = 1
			}
			if missing == 0 {
				continue
			}
			fallbackOwner, fallbackSpace := "", ""
			if w.command.Kind == routing.KindRollback {
				if c.meta.hasPrevGap && c.meta.prevFallbackOwner != "" {
					fallbackOwner, fallbackSpace = c.meta.prevFallbackOwner, c.meta.prevFallbackSpace
				} else {
					fallbackOwner = c.previous.For(c.meta.media)
					oldSpaces, err := scanSpaces(c.meta.oldSpaces)
					if err != nil {
						return err
					}
					fallbackSpace = (content.Generation{SpaceID: c.meta.oldPrimary, Spaces: oldSpaces}).ServedFor(fallbackOwner)
				}
			}
			gaps = append(gaps, routingGapRow{
				org:           c.rec.org,
				recordID:      c.rec.id,
				corpus:        c.meta.corpus,
				version:       c.meta.version,
				owner:         c.owner,
				space:         c.space,
				missing:       missing,
				fallbackOwner: fallbackOwner,
				fallbackSpace: fallbackSpace,
				required:      true,
			})
		}
	}

	return s.replaceRoutingGaps(ctx, tx, w, batch, orgs, recIDs, gaps, deleteDirty)
}

func (s RoutingStore) replaceRoutingGaps(ctx context.Context, tx pgx.Tx, w *routingWork, batch []routingRecord, allOrgs, allRecIDs []string, gaps []routingGapRow, deleteDirty bool) error {
	pgBatch := &pgx.Batch{}
	var prevVersions, prevSegments, prevRequired int64
	pgBatch.Queue(`WITH deleted AS (
 DELETE FROM routing_coverage_gaps g
 USING unnest($2::text[],$3::text[]) k(organization,record_id)
 WHERE g.epoch=$1 AND g.organization=k.organization AND g.record_id=k.record_id
 RETURNING g.missing_segments,g.cutover_required
)
SELECT COALESCE(count(*) FILTER (WHERE missing_segments>0),0),
       COALESCE(sum(missing_segments),0),
       COALESCE(count(*) FILTER (WHERE missing_segments>0 AND cutover_required),0)
FROM deleted`, w.id, allOrgs, allRecIDs).QueryRow(func(row pgx.Row) error {
		return row.Scan(&prevVersions, &prevSegments, &prevRequired)
	})

	var newVersions, newSegments, newRequired int64
	if len(gaps) > 0 {
		gOrgs := make([]string, len(gaps))
		gRecs := make([]string, len(gaps))
		gCorpora := make([]string, len(gaps))
		gVersions := make([]string, len(gaps))
		gOwners := make([]string, len(gaps))
		gSpaces := make([]string, len(gaps))
		gMissing := make([]int64, len(gaps))
		gFallbackOwners := make([]string, len(gaps))
		gFallbackSpaces := make([]string, len(gaps))
		gRequired := make([]bool, len(gaps))
		for i, g := range gaps {
			gOrgs[i] = g.org
			gRecs[i] = g.recordID
			gCorpora[i] = g.corpus
			gVersions[i] = g.version
			gOwners[i] = g.owner
			gSpaces[i] = g.space
			gMissing[i] = g.missing
			gFallbackOwners[i] = g.fallbackOwner
			gFallbackSpaces[i] = g.fallbackSpace
			gRequired[i] = g.required
			if g.missing > 0 {
				newVersions++
				newSegments += g.missing
				if g.required {
					newRequired++
				}
			}
		}
		pgBatch.Queue(`INSERT INTO routing_coverage_gaps(epoch,organization,record_id,corpus_id,version_id,owner_plugin_id,space_id,missing_segments,fallback_owner,fallback_space,cutover_required)
 SELECT $1,organization,record_id,corpus_id,version_id,owner_plugin_id,space_id,missing_segments,fallback_owner,fallback_space,cutover_required
 FROM unnest($2::text[],$3::text[],$4::text[],$5::text[],$6::text[],$7::text[],$8::bigint[],$9::text[],$10::text[],$11::boolean[])
      AS t(organization,record_id,corpus_id,version_id,owner_plugin_id,space_id,missing_segments,fallback_owner,fallback_space,cutover_required)`,
			w.id, gOrgs, gRecs, gCorpora, gVersions, gOwners, gSpaces, gMissing, gFallbackOwners, gFallbackSpaces, gRequired)
	}

	if deleteDirty {
		revs := make([]int64, len(batch))
		for i, r := range batch {
			revs[i] = r.revision
		}
		// Compare the revision we observed; a concurrent writer's newer dirty
		// entry survives this step and is reconciled again.
		pgBatch.Queue(`DELETE FROM routing_dirty_records d
 USING unnest($2::text[],$3::text[],$4::bigint[]) k(organization,record_id,revision)
 WHERE d.epoch=$1 AND (d.organization,d.record_id,d.revision)=(k.organization,k.record_id,k.revision)`,
			w.id, allOrgs, allRecIDs, revs)
	}

	if err := tx.SendBatch(ctx, pgBatch).Close(); err != nil {
		return err
	}
	w.missingDelta += newVersions - prevVersions
	w.segmentsDelta += newSegments - prevSegments
	w.requiredDelta += newRequired - prevRequired
	return nil
}

func (s RoutingStore) reconcileRouting(ctx context.Context, tx pgx.Tx, w *routingWork) error {
	// A rebuild route invalidates a whole Corpus. Turn that invalidation into
	// bounded record batches, never a fan-out in the publication transaction.
	var org, corpus, cursor string
	var revision int64
	err := tx.QueryRow(ctx, `SELECT organization,corpus_id,cursor_record,revision FROM routing_dirty_corpora WHERE epoch=$1 ORDER BY organization,corpus_id LIMIT 1`, w.id).Scan(&org, &corpus, &cursor, &revision)
	if err == nil {
		rows, err := tx.Query(ctx, `SELECT id FROM records WHERE organization=$1 AND corpus_id=$2 AND id>$3 ORDER BY id LIMIT $4`, org, corpus, cursor, routingBatch)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		orgs := make([]string, len(ids))
		for i := range ids {
			orgs[i] = org
		}
		if len(ids) > 0 {
			if _, err = tx.Exec(ctx, markRoutingRecordsSQL, orgs, ids); err != nil {
				return err
			}
			cursor = ids[len(ids)-1]
		}
		if len(ids) < routingBatch {
			_, err = tx.Exec(ctx, `DELETE FROM routing_dirty_corpora WHERE epoch=$1 AND organization=$2 AND corpus_id=$3 AND revision=$4`, w.id, org, corpus, revision)
		} else {
			_, err = tx.Exec(ctx, `UPDATE routing_dirty_corpora SET cursor_record=$4 WHERE epoch=$1 AND organization=$2 AND corpus_id=$3 AND revision=$5`, w.id, org, corpus, cursor, revision)
		}
		return err
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	var generation string
	err = tx.QueryRow(ctx, `SELECT generation_id FROM routing_dirty_generations WHERE epoch=$1 ORDER BY generation_id LIMIT 1`, w.id).Scan(&generation)
	if err == nil {
		// Restage from the current effective settings; records of this
		// generation must also be rechecked before the pointer can change.
		if _, err = tx.Exec(ctx, `DELETE FROM routing_dirty_generations WHERE epoch=$1 AND generation_id=$2`, w.id, generation); err != nil {
			return err
		}
		// Generation counts are small control metadata, but staging still
		// advances in batches. Restarting that cursor preserves cumulative data.
		_, err = tx.Exec(ctx, `UPDATE routing_operations SET phase='generations',cursor_generation='',cursor_organization='',cursor_record='' WHERE organization=$1 AND id=$2`, w.org, w.id)
		return err
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT organization,record_id,revision FROM routing_dirty_records WHERE epoch=$1 ORDER BY organization,record_id LIMIT $2`, w.id, routingBatch)
	if err != nil {
		return err
	}
	batch, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (routingRecord, error) {
		var v routingRecord
		err := r.Scan(&v.org, &v.id, &v.revision)
		return v, err
	})
	if err != nil {
		return err
	}
	if len(batch) > 0 {
		if err = s.countRoutingRecords(ctx, tx, w, batch, true); err != nil {
			return err
		}
		return nil
	}
	_, err = tx.Exec(ctx, `UPDATE routing_operations SET phase='cutover' WHERE organization=$1 AND id=$2`, w.org, w.id)
	return err
}
