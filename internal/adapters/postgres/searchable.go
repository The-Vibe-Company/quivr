package postgres

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ProjectionStore persists baseline projection artifacts and Corpus routing.
type ProjectionStore struct{ Pool *pgxpool.Pool }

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
