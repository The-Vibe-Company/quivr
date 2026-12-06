package postgres

import (
	"context"
	"errors"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"slices"
)

type journalFinish func() error
type journalPreparation func(context.Context, pgx.Tx) (journalFinish, error)
type journalGroupKey struct{}
type journalEvent struct {
	eventInput
	trace string
}
type journalGroup struct {
	organization    string
	locked          bool
	events          []journalEvent
	records         map[string]bool
	beforeFinishes  []journalFinish
	entries         []content.IngestionCommit
	preparedVectors map[string]bool
	segmented       map[string]bool
}

var errJournalReplay = errors.New("journal receipt already resolved")

func journalGroupOf(ctx context.Context) *journalGroup {
	group, _ := ctx.Value(journalGroupKey{}).(*journalGroup)
	return group
}

// CommitIngestion reports success per member only after a durable group commit.
// A failed group has rolled back in full; single-member retries isolate poison
// without retaining another receipt's prepared objects or journal positions.
func (s MaterializationStore) CommitIngestion(ctx context.Context, entries []content.IngestionCommit) []error {
	outcomes := make([]error, len(entries))
	err := s.commitIngestionGroup(ctx, entries)
	if err == nil {
		return outcomes
	}
	for i, e := range entries {
		if e.Context == nil {
			outcomes[i] = content.ErrInvalid
			continue
		}
		if e.Context.Err() != nil {
			outcomes[i] = e.Context.Err()
			continue
		}
		// A cancelled sibling may abort the group, but healthy members retain
		// their own activity/stage context and can commit independently.
		if e.Kind == content.CommitPublication {
			outcomes[i] = s.commitIngestionGroup(e.Context, []content.IngestionCommit{e})
			continue
		}
		outcomes[i] = retryJournalWrite(e.Context, "ingestion fallback", func(ctx context.Context) error {
			switch e.Kind {
			case content.CommitMaterialization:
				return s.publishAttempt(ctx, e.Publication.Work, e.Publication.Publication)
			case content.CommitBaseline:
				return (ProjectionStore{Pool: s.Pool}).promoteAttempt(ctx, e.Organization, e.Segmentation, e.Generation)
			case content.CommitVectors:
				return (EmbeddingStore{Pool: s.Pool}).commitEnrichmentAttempt(ctx, e.Organization, e.Segmentation, e.Generation, e.Artifacts)
			default:
				return content.ErrInvalid
			}
		})
	}
	return outcomes
}

type ingestionMemberContext struct {
	context.Context
	values context.Context
}

func (c ingestionMemberContext) Value(key any) any { return c.values.Value(key) }

func (s MaterializationStore) commitIngestionGroup(ctx context.Context, entries []content.IngestionCommit) error {
	if len(entries) == 0 {
		return nil
	}
	if len(entries) > content.MaxIngestionCommitGroup {
		return content.ErrInvalid
	}
	org := entries[0].Organization
	seen := map[string]bool{}
	preparations := make([]journalPreparation, len(entries))
	metadata := make([]versionMetadataWrite, len(entries))
	pending := make(map[string]content.Blob)
	for i, e := range entries {
		if e.Organization != org || e.RecordID == "" || seen[e.RecordID] || e.Context == nil {
			return content.ErrInvalid
		}
		seen[e.RecordID] = true
		switch e.Kind {
		case content.CommitPublication, content.CommitMaterialization:
			w, p := e.Publication.Work, e.Publication.Publication
			if w.Organization != org || w.RecordID != e.RecordID || p.Quarantine != nil {
				return content.ErrInvalid
			}
			if err := e.Context.Err(); err != nil {
				return err
			}
			prepareCtx, cancel := context.WithCancel(ingestionMemberContext{ctx, e.Context})
			stop := context.AfterFunc(e.Context, cancel)
			prepared, err := s.publicationMetadata(prepareCtx, w, pending)
			stop()
			cancel()
			metadata[i] = prepared
			if err != nil {
				return err
			}
		}
		preparations[i] = func(groupCtx context.Context, tx pgx.Tx) (journalFinish, error) {
			member := context.WithValue(ingestionMemberContext{groupCtx, e.Context}, journalGroupKey{}, journalGroupOf(groupCtx))
			switch e.Kind {
			case content.CommitPublication, content.CommitMaterialization:
				w, p := e.Publication.Work, e.Publication.Publication
				finish, err := preparePublication(member, tx, w, p, metadata[i])
				if finish == nil && err == nil && e.Kind == content.CommitPublication {
					// Another worker may have materialized the receipt while its
					// provider ran. Resolution alone does not prove keyword readiness.
					return nil, ErrGenerationChanged
				}
				if err != nil || finish == nil || e.Kind == content.CommitMaterialization {
					return finish, err
				}
				seg, g := e.Publication.Segmentation, e.Publication.Generation
				if seg.VersionID != w.VersionID {
					return nil, content.ErrInvalid
				}
				segmented, err := prepareSegmentation(member, tx, org, seg)
				if err != nil {
					return nil, err
				}
				return func() error {
					if err := finish(); err != nil {
						return err
					}
					if segmented != nil {
						if err := segmented(); err != nil {
							return err
						}
					}
					return promoteCanonical(member, tx, org, seg, g)
				}, nil
			case content.CommitBaseline:
				return func() error { return promoteCanonical(member, tx, org, e.Segmentation, e.Generation) }, nil
			case content.CommitVectors:
				return prepareEnrichment(member, tx, org, e.Segmentation, e.Generation, e.Artifacts)
			default:
				return nil, content.ErrInvalid
			}
		}
	}
	return commitJournalGroup(ctx, s.Pool, org, preparations, metadata, entries)
}

func commitJournalGroup(ctx context.Context, pool *pgxpool.Pool, org string, preparations []journalPreparation, metadata []versionMetadataWrite, entries []content.IngestionCommit) error {
	memberError := func() error {
		for _, entry := range entries {
			if err := entry.Context.Err(); err != nil {
				return err
			}
		}
		return nil
	}
	return retryJournalWrite(ctx, "ingestion group", func(ctx context.Context) error {
		if err := memberError(); err != nil {
			return err
		}
		tx, err := database(ctx, pool).Begin(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback(context.WithoutCancel(ctx))
		locks := &pgx.Batch{}
		locks.Queue(lockProjectionRoutingSQL, projectionRoutingLock, journalModeLock)
		keys := make([]string, len(entries))
		var vectorRecords, vectorVersions []string
		for i, entry := range entries {
			keys[i] = entry.RecordID
			if entry.Kind == content.CommitVectors {
				vectorRecords = append(vectorRecords, entry.RecordID)
				vectorVersions = append(vectorVersions, entry.Segmentation.VersionID)
			}
		}
		queueJournalRecordLocks(locks, org, keys)
		if len(vectorVersions) != 0 {
			// Validate that the grouped Record locks protect the actual Versions.
			locks.Queue(`SELECT count(*) FROM unnest($2::text[],$3::text[]) k(record_id,version_id)
 JOIN record_versions v ON (v.organization,v.record_id,v.id)=($1,k.record_id,k.version_id)`, org, vectorRecords, vectorVersions).QueryRow(func(row pgx.Row) error {
				var found int
				if err := row.Scan(&found); err != nil {
					return err
				}
				if found != len(vectorVersions) {
					return ErrGenerationChanged
				}
				return nil
			})
		}
		if len(entries) > 1 {
			queuePublicationGroupGuards(locks, org, entries)
		}
		if err = tx.SendBatch(ctx, locks).Close(); err != nil {
			return err
		}
		group := &journalGroup{organization: org, records: map[string]bool{}, entries: entries, preparedVectors: map[string]bool{}, segmented: map[string]bool{}}
		ctx = context.WithValue(ctx, journalGroupKey{}, group)
		bulk, err := group.prepareBulk(ctx, tx, metadata)
		if err != nil {
			return err
		}
		finishes := make([]journalFinish, 0, len(preparations))
		if !bulk {
			for _, prepare := range preparations {
				finish, err := prepare(ctx, tx)
				if err != nil {
					return err
				}
				if finish != nil {
					finishes = append(finishes, finish)
				}
			}
			if len(finishes) == 0 {
				return nil
			}
		}
		if err = memberError(); err != nil {
			return err
		}
		pipelined, err := group.pipeline(ctx, tx)
		if err != nil {
			return err
		}
		group.locked = true
		if !pipelined {
			if bulk {
				// Roll back all speculative writes before the single-member path
				// handles exceptional routing, evaluation, or receipt states.
				return ErrGenerationChanged
			}
			for _, finish := range group.beforeFinishes {
				if err = finish(); err != nil {
					return err
				}
			}
			for _, finish := range finishes {
				if err = finish(); err != nil {
					return err
				}
			}
			if err = group.append(ctx, tx); err != nil {
				return err
			}
		}
		// AfterFunc links cancellation during I/O, but its callback may lag.
		// Recheck members synchronously at the durable commit boundary.
		if err = memberError(); err != nil {
			return err
		}
		return tx.Commit(ctx)
	})
}

// Allocate stable positions and observe final canonical state once per
// Record. Every event retains its member's trace.
func (group *journalGroup) append(ctx context.Context, tx pgx.Tx) error {
	writes := &pgx.Batch{}
	group.queueAppend(writes)
	return tx.SendBatch(ctx, writes).Close()
}

func (group *journalGroup) queueAppend(writes *pgx.Batch) {
	if len(group.events) > 0 {
		ids, corpora, kinds, resources, records, versions, traces := []string{}, []string{}, []string{}, []string{}, []string{}, []string{}, []string{}
		for _, e := range group.events {
			ids = append(ids, eventID(e.eventInput))
			corpora = append(corpora, e.CorpusID)
			kinds = append(kinds, e.Kind)
			resources = append(resources, e.Resource)
			records = append(records, e.ResourceID)
			versions = append(versions, e.VersionID)
			traces = append(traces, e.trace)
		}
		writes.Queue(`WITH inputs AS MATERIALIZED (
 SELECT * FROM unnest($3::text[],$4::text[],$5::text[],$6::text[],$7::text[],$8::text[],$9::text[])
 WITH ORDINALITY e(id,corpus,kind,resource,record,version,trace,n) ORDER BY e.n),
 `+batchPositionsSQL("$2")+`
 INSERT INTO change_events(organization,sequence,event_id,corpus_id,event_type,resource_type,resource_id,record_version_id,trace_context,writer_xid)
 SELECT $1,CASE WHEN p.parallel THEN nextval('change_event_positions') ELSE p.base+e.n END,
 e.id,e.corpus,e.kind,e.resource,e.record,NULLIF(e.version,''),e.trace,p.xid
 FROM inputs e CROSS JOIN positions p ORDER BY e.n`, group.organization, len(group.events), ids, corpora, kinds, resources, records, versions, traces)
	}
	orgs, records := []string{}, []string{}
	for record := range group.records {
		records = append(records, record)
	}
	slices.Sort(records)
	for range records {
		orgs = append(orgs, group.organization)
	}
	if len(records) > 0 {
		queueRecordObservations(writes, orgs, records)
	}
}
