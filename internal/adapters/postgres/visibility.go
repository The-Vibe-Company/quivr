package postgres

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/audit"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// recordVisibilitySQL is the canonical predicate. An absent source grant
// denies access. A nonempty record ACL takes precedence over its source.
func recordVisibilitySQL(record, principals string) string {
	return fmt.Sprintf(`(CASE WHEN cardinality(%[1]s.record_acl)>0
 THEN %[1]s.record_acl && %[2]s::text[]
 ELSE EXISTS (
   SELECT 1 FROM visibility_grants vg
   WHERE (vg.organization,vg.corpus_id,vg.source_namespace)=(%[1]s.organization,%[1]s.corpus_id,%[1]s.namespace)
     AND (vg.visibility='public' OR (vg.visibility='restricted' AND vg.allowed_principals && %[2]s::text[]))
 ) END)`, record, principals)
}

func visibilityPredicate(ctx context.Context, args *[]any, record string) string {
	principals, enforced := visibility.Principals(ctx)
	if !enforced {
		return ""
	}
	*args = append(*args, principals)
	return " AND " + recordVisibilitySQL(record, fmt.Sprintf("$%d", len(*args)))
}

// Add the first source and first ACL marker before advancing the Corpus
// revision. Existing sources and records leave the revision row untouched.
const recordVisibilityAdmissionSQL = `, source AS (
 INSERT INTO visibility_source_inventory(organization,corpus_id,source_namespace)
 SELECT organization,corpus_id,namespace FROM record ON CONFLICT DO NOTHING
 RETURNING organization,corpus_id
), acl_corpus AS (
 INSERT INTO visibility_acl_corpora(organization,corpus_id)
 SELECT organization,corpus_id FROM record WHERE cardinality(record_acl)>0
 AND (SELECT count(*) FROM source)>=0 ON CONFLICT DO NOTHING
 RETURNING organization,corpus_id
), visibility_revision AS (
 INSERT INTO visibility_revisions(organization,corpus_id,revision)
 SELECT organization,corpus_id,1 FROM (
  SELECT organization,corpus_id FROM source UNION SELECT organization,corpus_id FROM acl_corpus
 ) changed ON CONFLICT (organization,corpus_id)
 DO UPDATE SET revision=visibility_revisions.revision+1
)`

const sourceCacheTTL = 250 * time.Millisecond
const sourceCacheEntries = 256

type visibilityCorpus struct{ organization, id string }

type sourceGrant struct {
	namespace string
	grant     visibility.Grant
}

type sourceSnapshot struct {
	revision       int64
	expires        time.Time
	sources        []sourceGrant
	recordOverride bool

	// Precomputed partition index populated once per loaded snapshot before
	// publication, so concurrent Sources calls remain read-only.
	prepared            bool
	publicCount         int
	restrictedCount     int
	allNamespaces       []string
	publicNamespaces    []string
	nonPublicNamespaces []string
	publicBits          []uint64
	byPrincipal         map[string][]uint32
}

// prepare builds immutable partition lookup tables once per loaded snapshot.
func (s *sourceSnapshot) prepare() {
	n := len(s.sources)
	s.prepared = true
	s.publicCount = 0
	s.restrictedCount = 0
	s.allNamespaces = nil
	s.publicNamespaces = nil
	s.nonPublicNamespaces = nil
	s.publicBits = nil
	s.byPrincipal = nil
	if n == 0 {
		return
	}
	var pubCount, resCount, totalGrantPrincipals int
	for i := range s.sources {
		g := &s.sources[i].grant
		switch g.Visibility {
		case visibility.Public:
			pubCount++
		case visibility.Restricted:
			if len(g.AllowedPrincipals) > 0 {
				resCount++
				totalGrantPrincipals += len(g.AllowedPrincipals)
			}
		}
	}
	s.publicCount = pubCount
	s.restrictedCount = resCount
	s.allNamespaces = make([]string, n)
	if pubCount > 0 {
		s.publicNamespaces = make([]string, 0, pubCount)
	}
	if nonPubCount := n - pubCount; nonPubCount > 0 {
		s.nonPublicNamespaces = make([]string, 0, nonPubCount)
	}
	if resCount > 0 {
		s.byPrincipal = make(map[string][]uint32, min(totalGrantPrincipals, 256))
		if pubCount > 0 {
			s.publicBits = make([]uint64, (n+63)/64)
		}
	}
	for i := range s.sources {
		src := &s.sources[i]
		s.allNamespaces[i] = src.namespace
		switch src.grant.Visibility {
		case visibility.Public:
			s.publicNamespaces = append(s.publicNamespaces, src.namespace)
			if s.publicBits != nil {
				s.publicBits[uint(i)>>6] |= uint64(1) << (uint(i) & 63)
			}
		case visibility.Restricted:
			s.nonPublicNamespaces = append(s.nonPublicNamespaces, src.namespace)
			idx := uint32(i)
			for _, p := range src.grant.AllowedPrincipals {
				indices := s.byPrincipal[p]
				if len(indices) == 0 || indices[len(indices)-1] != idx {
					s.byPrincipal[p] = append(indices, idx)
				}
			}
		default:
			s.nonPublicNamespaces = append(s.nonPublicNamespaces, src.namespace)
		}
	}
}

// sourceEntry is an immutable cached source partition in the cache's recency
// list. Readers mark referenced atomically without taking VisibilityStore.mu;
// eviction uses it as a second-chance bit.
type sourceEntry struct {
	key        visibilityCorpus
	snapshot   sourceSnapshot
	referenced atomic.Bool
}

type sourceFastMap map[visibilityCorpus]*sourceEntry

// sourceFlight is one in-progress load of a source partition. Callers that
// find it under the current cache revision wait for it instead of loading.
// Its fields are written before done closes.
type sourceFlight struct {
	revision uint64
	done     chan struct{}
	snapshot sourceSnapshot
	err      error
	// current means no invalidation happened during the load: callers may
	// use the snapshot and it was cached.
	current bool
	// abandoned means the loading caller's context ended; waiters retry.
	abandoned bool
}

var errSourceLoadInterrupted = errors.New("visibility source load did not complete")

// VisibilityStore caches only the projection's source partition. Canonical
// reads always authorize against committed rows in their own SQL snapshot.
// Cache hits read an immutable snapshot map lock-free and mark an atomic
// second-chance bit; concurrent misses on one partition share one load, and a
// full cache evicts expired entries first, then unreferenced cold entries.
type VisibilityStore struct {
	Pool     *pgxpool.Pool
	fast     atomic.Pointer[sourceFastMap]
	mu       sync.Mutex
	cache    map[visibilityCorpus]*list.Element
	lru      list.List // of *sourceEntry, most recently used first
	flights  map[visibilityCorpus]*sourceFlight
	revision uint64
}

func (s *VisibilityStore) Grant(ctx context.Context, org, id, namespace string) (visibility.Grant, error) {
	var grant visibility.Grant
	err := database(ctx, s.Pool).QueryRow(ctx, `SELECT visibility,allowed_principals FROM visibility_grants
 WHERE organization=$1 AND corpus_id=$2 AND source_namespace=$3`, org, id, namespace).Scan(&grant.Visibility, &grant.AllowedPrincipals)
	return grant, notFound(err)
}

func (s *VisibilityStore) SetGrant(ctx context.Context, org, id, namespace string, grant visibility.Grant) error {
	tag, err := database(ctx, s.Pool).Exec(ctx, `WITH changed AS (INSERT INTO visibility_grants(organization,corpus_id,source_namespace,visibility,allowed_principals)
 SELECT $1,$2,$3,$4,coalesce($5::text[],'{}') WHERE EXISTS (SELECT 1 FROM corpora WHERE organization=$1 AND id=$2) ON CONFLICT (organization,corpus_id,source_namespace)
 DO UPDATE SET visibility=excluded.visibility,allowed_principals=excluded.allowed_principals
 RETURNING organization,corpus_id)
 INSERT INTO visibility_revisions(organization,corpus_id,revision)
 SELECT organization,corpus_id,1 FROM changed ON CONFLICT (organization,corpus_id)
 DO UPDATE SET revision=visibility_revisions.revision+1`, org, id, namespace, grant.Visibility, grant.AllowedPrincipals)
	if err == nil {
		if tag.RowsAffected() == 0 {
			return corpus.ErrNotFound
		}
		audit.AfterCommit(ctx, func(context.Context) { s.invalidate(visibilityCorpus{org, id}) })
	}
	return err
}

func (s *VisibilityStore) DeleteGrant(ctx context.Context, org, id, namespace string) error {
	var exists bool
	err := database(ctx, s.Pool).QueryRow(ctx, `WITH removed AS (
 DELETE FROM visibility_grants WHERE organization=$1 AND corpus_id=$2 AND source_namespace=$3 RETURNING organization,corpus_id
), rev AS (
 INSERT INTO visibility_revisions(organization,corpus_id,revision)
 SELECT organization,corpus_id,1 FROM removed ON CONFLICT (organization,corpus_id)
 DO UPDATE SET revision=visibility_revisions.revision+1
) SELECT EXISTS(SELECT 1 FROM corpora WHERE organization=$1 AND id=$2)`, org, id, namespace).Scan(&exists)
	if err == nil {
		if !exists {
			return corpus.ErrNotFound
		}
		audit.AfterCommit(ctx, func(context.Context) { s.invalidate(visibilityCorpus{org, id}) })
	}
	return err
}

// invalidate advances the revision, so no load in flight is joined, cached
// or returned, and drops the partition's cached snapshot.
func (s *VisibilityStore) invalidate(key visibilityCorpus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.revision++
	if e, ok := s.cache[key]; ok {
		s.lru.Remove(e)
		delete(s.cache, key)
		s.publishFast()
	}
}

func (s *VisibilityStore) Sources(ctx context.Context, org, id string, principals []string) (visibility.Sources, error) {
	return s.sourcesUsing(ctx, visibilityCorpus{org, id}, principals, s.loadSources)
}

func (s *VisibilityStore) sourcesUsing(ctx context.Context, key visibilityCorpus, principals []string, load func(context.Context, visibilityCorpus) (sourceSnapshot, error)) (visibility.Sources, error) {
	snapshot, err := s.snapshotPtrUsing(ctx, key, load)
	if err != nil {
		return visibility.Sources{}, err
	}
	return partitionSources(snapshot, principals), nil
}

func partitionSources(snapshot *sourceSnapshot, principals []string) visibility.Sources {
	out := visibility.Sources{RecordOverride: snapshot.recordOverride, Revision: snapshot.revision}
	n := len(snapshot.sources)
	if n == 0 {
		return out
	}
	if !snapshot.prepared {
		out.Allowed = make([]string, 0, n)
		out.Denied = make([]string, 0, n)
		for i := range snapshot.sources {
			src := &snapshot.sources[i]
			if src.grant.Allows(principals) {
				out.Allowed = append(out.Allowed, src.namespace)
			} else {
				out.Denied = append(out.Denied, src.namespace)
			}
		}
		if len(out.Allowed) == 0 {
			out.Allowed = nil
		}
		if len(out.Denied) == 0 {
			out.Denied = nil
		}
		return out
	}
	if snapshot.restrictedCount == 0 || len(principals) == 0 {
		out.Allowed, out.Denied = clonePublicSplit(snapshot.publicNamespaces, snapshot.nonPublicNamespaces)
		return out
	}

	var stackBits [4]uint64
	words := (n + 63) / 64
	var matched []uint64
	if words <= len(stackBits) {
		matched = stackBits[:words]
	} else {
		matched = make([]uint64, words)
	}

	matchedRestricted := 0
	for _, p := range principals {
		for _, idx := range snapshot.byPrincipal[p] {
			word := idx >> 6
			mask := uint64(1) << (idx & 63)
			if matched[word]&mask == 0 {
				matched[word] |= mask
				matchedRestricted++
				if matchedRestricted == snapshot.restrictedCount {
					goto build
				}
			}
		}
	}

build:
	if matchedRestricted == 0 {
		out.Allowed, out.Denied = clonePublicSplit(snapshot.publicNamespaces, snapshot.nonPublicNamespaces)
		return out
	}
	allowedCount := snapshot.publicCount + matchedRestricted
	if allowedCount == n {
		out.Allowed = slices.Clone(snapshot.allNamespaces)
		return out
	}
	if snapshot.publicBits != nil {
		for w := range matched {
			matched[w] |= snapshot.publicBits[w]
		}
	}
	buf := make([]string, n)
	ai, di := 0, allowedCount
	for i, ns := range snapshot.allNamespaces {
		if matched[uint(i)>>6]&(uint64(1)<<(uint(i)&63)) != 0 {
			buf[ai] = ns
			ai++
		} else {
			buf[di] = ns
			di++
		}
	}
	out.Allowed = buf[:ai:ai]
	out.Denied = buf[allowedCount:di:n]
	return out
}

func clonePublicSplit(pub, nonPub []string) (allowed, denied []string) {
	if len(pub) == 0 {
		return nil, slices.Clone(nonPub)
	}
	if len(nonPub) == 0 {
		return slices.Clone(pub), nil
	}
	buf := make([]string, len(pub)+len(nonPub))
	copy(buf, pub)
	copy(buf[len(pub):], nonPub)
	return buf[:len(pub):len(pub)], buf[len(pub):len(buf):len(buf)]
}

func (s *VisibilityStore) snapshot(ctx context.Context, key visibilityCorpus) (sourceSnapshot, error) {
	return s.snapshotUsing(ctx, key, s.loadSources)
}

func (s *VisibilityStore) snapshotUsing(ctx context.Context, key visibilityCorpus, load func(context.Context, visibilityCorpus) (sourceSnapshot, error)) (sourceSnapshot, error) {
	snapshot, err := s.snapshotPtrUsing(ctx, key, load)
	if err != nil {
		return sourceSnapshot{}, err
	}
	return *snapshot, nil
}

func (s *VisibilityStore) snapshotPtrUsing(ctx context.Context, key visibilityCorpus, load func(context.Context, visibilityCorpus) (sourceSnapshot, error)) (*sourceSnapshot, error) {
	for {
		start := time.Now()
		if m := s.fast.Load(); m != nil {
			if entry := (*m)[key]; entry != nil && start.Before(entry.snapshot.expires) {
				if !entry.referenced.Load() {
					entry.referenced.Store(true)
				}
				return &entry.snapshot, nil
			}
		}
		s.mu.Lock()
		if e, ok := s.cache[key]; ok {
			if entry := e.Value.(*sourceEntry); start.Before(entry.snapshot.expires) {
				s.lru.MoveToFront(e)
				s.mu.Unlock()
				return &entry.snapshot, nil
			}
		}
		f := s.flights[key]
		lead := f == nil || f.revision != s.revision
		if lead {
			f = &sourceFlight{revision: s.revision, done: make(chan struct{})}
			if s.flights == nil {
				s.flights = make(map[visibilityCorpus]*sourceFlight)
			}
			s.flights[key] = f
		}
		s.mu.Unlock()
		if lead {
			// The load runs on its own goroutine so that even an exit recover
			// cannot stop (runtime.Goexit) leaves the leader waiting below.
			go s.fly(ctx, key, f, start, load)
		}
		select {
		case <-f.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if f.current {
			return &f.snapshot, nil
		}
		if f.err != nil && !f.abandoned {
			return nil, f.err
		}
		// An invalidation raced the load, or its caller gave up: load again.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
}

// fly runs flight f on its own goroutine and publishes its result. A load
// that panics or exits abnormally fails the flight with
// errSourceLoadInterrupted for the leading caller and every waiter; only the
// panic's type and stack are logged, since its value may quote a query or an
// Organization.
func (s *VisibilityStore) fly(ctx context.Context, key visibilityCorpus, f *sourceFlight, start time.Time, load func(context.Context, visibilityCorpus) (sourceSnapshot, error)) {
	panicking := true
	defer func() {
		if panicking {
			r := recover()
			slog.ErrorContext(ctx, "visibility source load panicked", "panic_type", fmt.Sprintf("%T", r), "stack", string(debug.Stack()))
			f.snapshot, f.err, f.abandoned = sourceSnapshot{}, errSourceLoadInterrupted, false
		}
		s.mu.Lock()
		if s.flights[key] == f {
			delete(s.flights, key)
		}
		if f.err == nil && s.revision == f.revision {
			f.snapshot.expires = start.Add(sourceCacheTTL)
			f.current = true
			s.store(key, f.snapshot)
		}
		s.mu.Unlock()
		close(f.done)
	}()
	f.snapshot, f.err = load(ctx, key)
	if f.err == nil {
		f.snapshot.prepare()
	}
	f.abandoned = f.err != nil && ctx.Err() != nil
	panicking = false
}

// store caches a snapshot as the most recently used. It holds s.mu.
func (s *VisibilityStore) store(key visibilityCorpus, snapshot sourceSnapshot) {
	entry := &sourceEntry{key: key, snapshot: snapshot}
	if e, ok := s.cache[key]; ok {
		e.Value = entry
		s.lru.MoveToFront(e)
		s.publishFast()
		return
	}
	now := time.Now()
	chances := len(s.cache)
	for e := s.lru.Back(); e != nil; e = s.lru.Back() {
		cold := e.Value.(*sourceEntry)
		if !now.Before(cold.snapshot.expires) {
			s.lru.Remove(e)
			delete(s.cache, cold.key)
			continue
		}
		if len(s.cache) < sourceCacheEntries {
			break
		}
		if chances > 0 && cold.referenced.Swap(false) {
			chances--
			s.lru.MoveToFront(e)
			continue
		}
		s.lru.Remove(e)
		delete(s.cache, cold.key)
	}
	if s.cache == nil {
		s.cache = make(map[visibilityCorpus]*list.Element)
	}
	s.cache[key] = s.lru.PushFront(entry)
	s.publishFast()
}

// publishFast publishes an immutable read snapshot of s.cache. It holds s.mu.
func (s *VisibilityStore) publishFast() {
	if len(s.cache) == 0 {
		s.fast.Store(nil)
		return
	}
	next := make(sourceFastMap, len(s.cache))
	for k, e := range s.cache {
		next[k] = e.Value.(*sourceEntry)
	}
	s.fast.Store(&next)
}

func (s *VisibilityStore) loadSources(ctx context.Context, key visibilityCorpus) (sourceSnapshot, error) {
	// Seek the next distinct namespace with the records identity index.
	rows, err := s.Pool.Query(ctx, `WITH RECURSIVE record_namespaces(namespace) AS (
 (SELECT namespace FROM records WHERE organization=$1 AND corpus_id=$2 ORDER BY namespace LIMIT 1)
 UNION ALL
 SELECT next.namespace FROM record_namespaces n CROSS JOIN LATERAL (
   SELECT namespace FROM records WHERE organization=$1 AND corpus_id=$2 AND namespace>n.namespace
   ORDER BY namespace LIMIT 1
 ) next
), namespaces AS (
 SELECT namespace FROM record_namespaces
 UNION SELECT source_namespace FROM visibility_source_inventory WHERE organization=$1 AND corpus_id=$2
), overrides AS MATERIALIZED (
 SELECT EXISTS (SELECT 1 FROM visibility_acl_corpora WHERE organization=$1 AND corpus_id=$2) AS present,
 coalesce((SELECT revision FROM visibility_revisions WHERE organization=$1 AND corpus_id=$2),0) AS revision
)
SELECT n.namespace,coalesce(v.visibility,''),coalesce(v.allowed_principals,'{}'),o.present,o.revision
FROM overrides o LEFT JOIN namespaces n ON true
LEFT JOIN visibility_grants v ON (v.organization,v.corpus_id,v.source_namespace)=($1,$2,n.namespace)
ORDER BY n.namespace`, key.organization, key.id)
	if err != nil {
		return sourceSnapshot{}, err
	}
	defer rows.Close()
	var out sourceSnapshot
	for rows.Next() {
		var ns *string
		var grant visibility.Grant
		if err = rows.Scan(&ns, &grant.Visibility, &grant.AllowedPrincipals, &out.recordOverride, &out.revision); err != nil {
			return sourceSnapshot{}, err
		}
		if ns != nil {
			out.sources = append(out.sources, sourceGrant{*ns, grant})
		}
	}
	return out, rows.Err()
}

func (s *VisibilityStore) Current(ctx context.Context, org string, revisions map[string]int64) (bool, error) {
	corpora := make([]string, 0, len(revisions))
	for id := range revisions {
		corpora = append(corpora, id)
	}
	rows, err := s.Pool.Query(ctx, `SELECT requested.id,coalesce(v.revision,0)
 FROM unnest($2::text[]) requested(id)
 LEFT JOIN visibility_revisions v ON (v.organization,v.corpus_id)=($1,requested.id)`, org, corpora)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	current := true
	for rows.Next() {
		var id string
		var revision int64
		if err := rows.Scan(&id, &revision); err != nil {
			return false, err
		}
		if revision != revisions[id] {
			current = false
			s.invalidate(visibilityCorpus{org, id})
		}
	}
	return current, rows.Err()
}

func (s *VisibilityStore) SourceVersions(ctx context.Context, org, id string, namespaces []string, limit int) ([]string, error) {
	rows, err := s.Pool.Query(ctx, `SELECT current_version_id FROM records
 WHERE organization=$1 AND corpus_id=$2 AND namespace=ANY($3::text[]) AND current_version_id IS NOT NULL LIMIT $4`, org, id, namespaces, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}
