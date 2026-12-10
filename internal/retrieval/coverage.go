package retrieval

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

// VectorSpaceBatchDescriber is an optional batch read interface for registries
// (such as PostgreSQL SpaceStore) that can describe multiple Corpora's vector
// spaces in one database round trip.
type VectorSpaceBatchDescriber interface {
	DescribeVectorSpacesBatch(ctx context.Context, org string, corpusIDs []string) (map[string]content.Generation, map[string][]content.SpaceCoverage, error)
}

const (
	coverageEntries      = 4096
	delegatedCoverageTTL = 5 * time.Second
)

// CoverageCache keeps, for a short time, the vector spaces of each Corpus's
// routed generation and how much of the Corpus each covers. Counting that
// coverage reads every current segment of the Corpus: about 90 ms of a
// 270 ms search on a 5,000-document Corpus (THE-779), growing with the
// Corpus, for figures a retrieval plugin reads as an indication. A search
// may therefore see coverage up to TTL old; a change of routed generation or
// of its spaces (a rebuild, a space promotion) is seen at once, because both
// are part of the key.
type CoverageCache struct {
	TTL time.Duration
	// now is the clock; nil is time.Now.
	now      func() time.Time
	mu       sync.Mutex
	entries  map[coverageCacheKey]*list.Element
	recent   list.List
	inflight map[coverageCacheKey]*coverageCall
}

type coverageCacheKey struct {
	generation [sha256.Size]byte
	principals [sha256.Size]byte
	revision   int64
}

type coverageEntry struct {
	key     coverageCacheKey
	spaces  []content.SpaceCoverage
	total   int64
	expires time.Time
}

type batchCancelGroup struct {
	remaining int
	cancel    context.CancelFunc
}

type coverageCall struct {
	done     chan struct{}
	cancel   context.CancelFunc
	group    *batchCancelGroup
	waiters  int
	finished bool
	spaces   []content.SpaceCoverage
	total    int64
	err      error
}

type coverageWait struct {
	index int
	key   coverageCacheKey
	call  *coverageCall
}

type coverageFetchItem struct {
	route Route
	key   coverageCacheKey
	ttl   time.Duration
	call  *coverageCall
}

func (c *CoverageCache) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// delegatedCoverage pins coverage reuse to revisions confirmed against the
// canonical store for this request. A missing snapshot bypasses shared reuse.
type delegatedCoverage struct {
	org        string
	principals [sha256.Size]byte
	revisions  map[string]int64
}

type coverageVisibilityKey struct{}

func (p MetadataProjection) VisibilityResolver() visibility.Resolver {
	if source, ok := p.Projection.(VisibilityProjection); ok {
		return source.VisibilityResolver()
	}
	return nil
}

func (s Service) coverageContext(ctx context.Context, org string, routes []Route) context.Context {
	principals, enforced := visibility.Principals(ctx)
	source, ok := s.Projection.(VisibilityProjection)
	if s.Coverage == nil || s.Coverage.TTL <= 0 || !enforced || !ok {
		return ctx
	}
	revisions := make(map[string]int64, len(routes))
	err := guard(ctx, "coverage.visibility_revision", func() error {
		resolver := source.VisibilityResolver()
		if resolver == nil {
			return nil
		}
		observed := make([]int64, len(routes))
		errs := readEach(ctx, len(routes), "coverage.visibility_source", func(ctx context.Context, i int) error {
			sources, err := resolver.Sources(ctx, org, routes[i].CorpusID, nil)
			observed[i] = sources.Revision
			return err
		})
		for i, err := range errs {
			if err != nil {
				return err
			}
			revisions[routes[i].CorpusID] = observed[i]
		}
		// Sources can come from an in-process snapshot. One bulk read
		// confirms all revisions and evicts stale partitions on mismatch.
		current, err := resolver.Current(ctx, org, revisions)
		if !current || err != nil {
			clear(revisions)
		}
		return err
	})
	if err != nil || len(revisions) == 0 {
		return ctx
	}
	return context.WithValue(ctx, coverageVisibilityKey{}, delegatedCoverage{org, hashPrincipals(principals), revisions})
}

// hashPrincipals hashes the sorted visibility principal set with length-prefixed
// writes so distinct principal lists never collide regardless of delimiters.
func hashPrincipals(principals []string) [sha256.Size]byte {
	var stack [8]string
	var sorted []string
	if len(principals) <= len(stack) {
		sorted = stack[:len(principals)]
		copy(sorted, principals)
	} else {
		sorted = slices.Clone(principals)
	}
	slices.Sort(sorted)
	h := sha256.New()
	var scratch [128]byte
	for _, p := range sorted {
		n := binary.PutUvarint(scratch[:], uint64(len(p)))
		h.Write(scratch[:n])
		for len(p) > 0 {
			copied := copy(scratch[:], p)
			h.Write(scratch[:copied])
			p = p[copied:]
		}
	}
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return sum
}

// spaces describes the spaces of a route's generation, from the cache while
// fresh, else from the registry. Concurrent misses for the same key share one
// registry read whose cancellation is decoupled from any single caller until
// every waiter has left.
func (c *CoverageCache) spaces(ctx context.Context, registry SpaceRegistry, org string, r Route) ([]content.SpaceCoverage, int64, error) {
	_, enforced := visibility.Principals(ctx)
	proof, _ := ctx.Value(coverageVisibilityKey{}).(delegatedCoverage)
	revision, checked := proof.revisions[r.CorpusID]
	if c == nil || enforced && (!checked || proof.org != org) {
		_, spaces, total, err := registry.VectorSpaces(ctx, org, r.CorpusID)
		return spaces, total, err
	}
	key := coverageCacheKey{generation: coverageKey(org, r.CorpusID, r.Generation)}
	ttl := c.TTL
	if enforced {
		key.principals, key.revision = proof.principals, revision
		ttl = min(ttl, delegatedCoverageTTL)
	}
	now := c.clock()
	c.mu.Lock()
	if e := c.entries[key]; e != nil {
		entry := e.Value.(coverageEntry)
		if now.Before(entry.expires) {
			c.recent.MoveToFront(e)
			c.mu.Unlock()
			return entry.spaces, entry.total, nil
		}
		c.recent.Remove(e)
		delete(c.entries, key)
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return nil, 0, err
	}
	call := c.inflight[key]
	if call != nil {
		call.waiters++
		c.mu.Unlock()
	} else {
		callCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		call = &coverageCall{
			done:    make(chan struct{}),
			cancel:  cancel,
			waiters: 1,
		}
		if c.inflight == nil {
			c.inflight = make(map[coverageCacheKey]*coverageCall)
		}
		c.inflight[key] = call
		c.mu.Unlock()
		go c.load(callCtx, call, registry, org, r, key, now, ttl)
	}
	select {
	case <-call.done:
		return call.spaces, call.total, call.err
	case <-ctx.Done():
		c.mu.Lock()
		c.releaseWaiterLocked(key, call)
		c.mu.Unlock()
		return nil, 0, ctx.Err()
	}
}

func supportsVectorSpaceBatch(registry SpaceRegistry) bool {
	if snap, ok := registry.(*SpaceSnapshots); ok {
		_, ok = snap.registry.(VectorSpaceBatchDescriber)
		return ok
	}
	_, ok := registry.(VectorSpaceBatchDescriber)
	return ok
}

func readVectorSpacesBatch(ctx context.Context, registry SpaceRegistry, org string, corpusIDs []string) (map[string]content.Generation, map[string][]content.SpaceCoverage, map[string]int64, error) {
	if snap, ok := registry.(*SpaceSnapshots); ok {
		return snap.vectorSpacesBatch(ctx, org, corpusIDs)
	}
	batcher := registry.(VectorSpaceBatchDescriber)
	gens, spaces, err := batcher.DescribeVectorSpacesBatch(ctx, org, corpusIDs)
	if err != nil {
		return nil, nil, nil, err
	}
	return gens, spaces, nil, nil
}

func (c *SpaceSnapshots) vectorSpacesBatch(ctx context.Context, org string, corpusIDs []string) (map[string]content.Generation, map[string][]content.SpaceCoverage, map[string]int64, error) {
	batcher := c.registry.(VectorSpaceBatchDescriber)
	gens, spacesByCorpus, err := batcher.DescribeVectorSpacesBatch(ctx, org, corpusIDs)
	if err != nil {
		return nil, nil, nil, err
	}
	totals := make(map[string]int64, len(corpusIDs))
	if _, enforced := visibility.Principals(ctx); enforced {
		return gens, spacesByCorpus, totals, nil
	}
	now := time.Now()
	c.mu.Lock()
	for _, corpusID := range corpusIDs {
		g, okG := gens[corpusID]
		rawSpaces, okS := spacesByCorpus[corpusID]
		if !okG || !okS {
			c.mu.Unlock()
			return nil, nil, nil, fmt.Errorf("vector space batch missing corpus %q", corpusID)
		}
		spaces := slices.Clone(rawSpaces)
		key := snapshotKey(org, corpusID, g)
		e := c.entry(key)
		if c.pending == nil && !now.Before(e.next) && c.parent.Err() == nil {
			c.pending = make(chan struct{})
			go c.refresh(org, corpusID, key, e)
		}
		for i := range spaces {
			sp := &spaces[i]
			sp.CoverageUnknown = true
			if old, ok := e.spaces[sp.ID]; ok {
				sp.Segments, sp.TotalSegments, sp.VersionsCovered = old.Segments, old.TotalSegments, old.VersionsCovered
				sp.CoverageUnknown = false
				age := max(0, now.Sub(e.observed).Milliseconds())
				sp.CoverageAgeMS = &age
			}
		}
		spacesByCorpus[corpusID] = spaces
		totals[corpusID] = e.total
	}
	c.mu.Unlock()
	return gens, spacesByCorpus, totals, nil
}

// spacesBatch resolves coverage for multiple routes in one batched registry
// round trip whenever registry supports VectorSpaceBatchDescriber (directly or
// through SpaceSnapshots). It preserves CoverageCache hits, singleflight
// coalescing, caller-cancellation isolation, and moved-generation guards.
// Returns batched=false when per-route fallback should be used instead.
func (c *CoverageCache) spacesBatch(ctx context.Context, registry SpaceRegistry, org string, routes []Route) ([]routeCoverage, bool, error) {
	if len(routes) < 2 || !supportsVectorSpaceBatch(registry) {
		return nil, false, nil
	}
	_, enforced := visibility.Principals(ctx)
	proof, _ := ctx.Value(coverageVisibilityKey{}).(delegatedCoverage)
	covered := make([]routeCoverage, len(routes))

	var bypassIdx []int
	type cacheableRoute struct {
		index int
		route Route
		key   coverageCacheKey
		ttl   time.Duration
	}
	var cacheable []cacheableRoute
	for i, r := range routes {
		revision, checked := proof.revisions[r.CorpusID]
		if c == nil || enforced && (!checked || proof.org != org) {
			bypassIdx = append(bypassIdx, i)
			continue
		}
		key := coverageCacheKey{generation: coverageKey(org, r.CorpusID, r.Generation)}
		ttl := c.TTL
		if enforced {
			key.principals, key.revision = proof.principals, revision
			ttl = min(ttl, delegatedCoverageTTL)
		}
		cacheable = append(cacheable, cacheableRoute{index: i, route: r, key: key, ttl: ttl})
	}

	if len(bypassIdx) > 0 {
		corpusIDs := make([]string, 0, len(bypassIdx))
		seen := make(map[string]struct{}, len(bypassIdx))
		for _, idx := range bypassIdx {
			id := routes[idx].CorpusID
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			corpusIDs = append(corpusIDs, id)
		}
		if len(corpusIDs) == 1 {
			var (
				spaces []content.SpaceCoverage
				total  int64
			)
			err := guard(ctx, "registry.vector_spaces", func() error {
				var err error
				_, spaces, total, err = registry.VectorSpaces(ctx, org, corpusIDs[0])
				return err
			})
			if err != nil {
				return nil, true, err
			}
			for _, idx := range bypassIdx {
				covered[idx] = routeCoverage{spaces: spaces, total: total}
			}
		} else {
			var (
				gens   map[string]content.Generation
				spaces map[string][]content.SpaceCoverage
				totals map[string]int64
			)
			err := guard(ctx, "registry.vector_spaces", func() error {
				var err error
				gens, spaces, totals, err = readVectorSpacesBatch(ctx, registry, org, corpusIDs)
				return err
			})
			if err != nil {
				return nil, true, err
			}
			for _, idx := range bypassIdx {
				id := routes[idx].CorpusID
				_, okG := gens[id]
				sp, okS := spaces[id]
				if !okG || !okS {
					return nil, true, fmt.Errorf("vector space batch missing corpus %q", id)
				}
				var total int64
				if totals != nil {
					total = totals[id]
				}
				covered[idx] = routeCoverage{spaces: sp, total: total}
			}
		}
	}

	if len(cacheable) == 0 {
		return covered, true, nil
	}

	now := c.clock()
	var waiting []coverageWait
	var toFetch []coverageFetchItem

	c.mu.Lock()
	var missed []cacheableRoute
	for _, cr := range cacheable {
		if e := c.entries[cr.key]; e != nil {
			entry := e.Value.(coverageEntry)
			if now.Before(entry.expires) {
				c.recent.MoveToFront(e)
				covered[cr.index] = routeCoverage{spaces: entry.spaces, total: entry.total}
				continue
			}
			c.recent.Remove(e)
			delete(c.entries, cr.key)
		}
		missed = append(missed, cr)
	}
	if len(missed) == 0 {
		c.mu.Unlock()
		return covered, true, nil
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return nil, true, err
	}
	for _, cr := range missed {
		if call := c.inflight[cr.key]; call != nil {
			call.waiters++
			waiting = append(waiting, coverageWait{index: cr.index, key: cr.key, call: call})
			continue
		}
		call := &coverageCall{
			done:    make(chan struct{}),
			waiters: 1,
		}
		if c.inflight == nil {
			c.inflight = make(map[coverageCacheKey]*coverageCall)
		}
		c.inflight[cr.key] = call
		waiting = append(waiting, coverageWait{index: cr.index, key: cr.key, call: call})
		toFetch = append(toFetch, coverageFetchItem{route: cr.route, key: cr.key, ttl: cr.ttl, call: call})
	}
	switch len(toFetch) {
	case 0:
	case 1:
		item := toFetch[0]
		callCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		item.call.cancel = cancel
		go c.load(callCtx, item.call, registry, org, item.route, item.key, now, item.ttl)
	default:
		callCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		group := &batchCancelGroup{remaining: len(toFetch), cancel: cancel}
		for _, item := range toFetch {
			item.call.cancel = cancel
			item.call.group = group
		}
		go c.loadBatch(callCtx, group, toFetch, registry, org, now)
	}
	c.mu.Unlock()

	for idx, w := range waiting {
		select {
		case <-w.call.done:
			if w.call.err != nil {
				c.releaseWaiters(waiting[idx+1:])
				return nil, true, w.call.err
			}
			covered[w.index] = routeCoverage{spaces: w.call.spaces, total: w.call.total}
		case <-ctx.Done():
			c.releaseWaiters(waiting[idx:])
			return nil, true, ctx.Err()
		}
	}
	return covered, true, nil
}

func (c *CoverageCache) releaseWaiterLocked(key coverageCacheKey, call *coverageCall) {
	call.waiters--
	if call.waiters == 0 && !call.finished {
		if c.inflight[key] == call {
			delete(c.inflight, key)
		}
		if call.group != nil {
			call.group.remaining--
			if call.group.remaining == 0 {
				call.group.cancel()
			}
		} else {
			call.cancel()
		}
	}
}

func (c *CoverageCache) releaseWaiters(remaining []coverageWait) {
	if len(remaining) == 0 {
		return
	}
	c.mu.Lock()
	for _, w := range remaining {
		c.releaseWaiterLocked(w.key, w.call)
	}
	c.mu.Unlock()
}

func (c *CoverageCache) loadBatch(ctx context.Context, group *batchCancelGroup, items []coverageFetchItem, registry SpaceRegistry, org string, now time.Time) {
	defer func() {
		group.cancel()
		for _, item := range items {
			close(item.call.done)
		}
	}()
	corpusIDs := make([]string, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		if _, ok := seen[item.route.CorpusID]; ok {
			continue
		}
		seen[item.route.CorpusID] = struct{}{}
		corpusIDs = append(corpusIDs, item.route.CorpusID)
	}
	var (
		gens   map[string]content.Generation
		spaces map[string][]content.SpaceCoverage
		totals map[string]int64
	)
	err := guard(ctx, "registry.vector_spaces", func() error {
		var err error
		gens, spaces, totals, err = readVectorSpacesBatch(ctx, registry, org, corpusIDs)
		return err
	})
	c.mu.Lock()
	for _, item := range items {
		if err != nil {
			item.call.err = err
		} else {
			g, okG := gens[item.route.CorpusID]
			sp, okS := spaces[item.route.CorpusID]
			if !okG || !okS {
				item.call.err = fmt.Errorf("vector space batch missing corpus %q", item.route.CorpusID)
			} else {
				var total int64
				if totals != nil {
					total = totals[item.route.CorpusID]
				}
				item.call.spaces, item.call.total = sp, total
				if coverageKey(org, item.route.CorpusID, g) == item.key.generation {
					c.storeLocked(item.key, sp, total, now.Add(item.ttl))
				}
			}
		}
		item.call.finished = true
		if c.inflight[item.key] == item.call {
			delete(c.inflight, item.key)
		}
	}
	c.mu.Unlock()
}

func (c *CoverageCache) load(ctx context.Context, call *coverageCall, registry SpaceRegistry, org string, r Route, key coverageCacheKey, now time.Time, ttl time.Duration) {
	defer func() {
		call.cancel()
		close(call.done)
	}()
	var (
		g      content.Generation
		spaces []content.SpaceCoverage
		total  int64
	)
	err := guard(ctx, "registry.vector_spaces", func() error {
		var err error
		g, spaces, total, err = registry.VectorSpaces(ctx, org, r.CorpusID)
		return err
	})
	if err != nil {
		call.err = err
	} else {
		call.spaces, call.total = spaces, total
	}
	c.mu.Lock()
	call.finished = true
	if c.inflight[key] == call {
		delete(c.inflight, key)
	}
	// Routing or its served space moved between the two reads: serve this
	// answer, keep nothing.
	if err == nil && coverageKey(org, r.CorpusID, g) == key.generation {
		c.storeLocked(key, spaces, total, now.Add(ttl))
	}
	c.mu.Unlock()
}

func (c *CoverageCache) storeLocked(key coverageCacheKey, spaces []content.SpaceCoverage, total int64, expires time.Time) {
	if c.entries == nil {
		c.entries = make(map[coverageCacheKey]*list.Element)
	}
	entry := coverageEntry{key: key, spaces: spaces, total: total, expires: expires}
	if e := c.entries[key]; e != nil {
		if !expires.Before(e.Value.(coverageEntry).expires) {
			e.Value = entry
			c.recent.MoveToFront(e)
		}
		return
	}
	if len(c.entries) >= coverageEntries {
		old := c.recent.Back()
		delete(c.entries, old.Value.(coverageEntry).key)
		c.recent.Remove(old)
	}
	c.entries[key] = c.recent.PushFront(entry)
}

// coverageKey identifies a Corpus's routed generation and everything that
// decides its coverage: its served space, its spaces' roles, owners, and
// index settings, its ingestion routing, and its carried vector spaces.
func coverageKey(org, corpusID string, g content.Generation) [sha256.Size]byte {
	var stack [512]byte
	b := stack[:0]
	b = appendHashString(b, org)
	b = appendHashString(b, corpusID)
	b = appendHashString(b, g.ID)
	b = appendHashString(b, g.SpaceID)
	b = binary.AppendUvarint(b, uint64(len(g.Spaces)))
	for i := range g.Spaces {
		sp := &g.Spaces[i]
		b = appendHashString(b, sp.ID)
		b = appendHashString(b, sp.Metric)
		b = appendHashString(b, sp.Role)
		b = appendHashString(b, sp.OwnerPluginID)
		if sp.Index == nil {
			b = append(b, 0)
		} else {
			b = append(b, 1)
			b = appendHashString(b, sp.Index.Quantization)
			b = binary.AppendVarint(b, int64(sp.Index.RescoreLimit))
			b = binary.AppendVarint(b, int64(sp.Index.EF))
			b = binary.AppendVarint(b, int64(sp.Index.DynamicEFMin))
			b = binary.AppendVarint(b, int64(sp.Index.DynamicEFMax))
			b = binary.AppendVarint(b, int64(sp.Index.DynamicEFFactor))
			b = binary.AppendVarint(b, int64(sp.Index.InitialRescoreLimit))
		}
	}
	if g.IngestionRouting == nil {
		b = append(b, 0)
	} else {
		b = append(b, 1)
		b = appendHashString(b, g.IngestionRouting.Default)
		routes := g.IngestionRouting.Routes
		b = binary.AppendUvarint(b, uint64(len(routes)))
		switch len(routes) {
		case 0:
		case 1:
			for k, v := range routes {
				b = appendHashString(b, k)
				b = appendHashString(b, v)
			}
		default:
			var keyStack [8]string
			var keys []string
			if len(routes) <= len(keyStack) {
				keys = keyStack[:0]
			} else {
				keys = make([]string, 0, len(routes))
			}
			for k := range routes {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			for _, k := range keys {
				b = appendHashString(b, k)
				b = appendHashString(b, routes[k])
			}
		}
	}
	if !g.SpacesProjected || len(g.Spaces) == 0 {
		b = binary.AppendUvarint(b, 1)
		b = appendHashString(b, g.SpaceID)
	} else {
		b = binary.AppendUvarint(b, uint64(len(g.Spaces)))
		for i := range g.Spaces {
			b = appendHashString(b, g.Spaces[i].ID)
		}
	}
	return sha256.Sum256(b)
}

func appendHashString(b []byte, s string) []byte {
	b = binary.AppendUvarint(b, uint64(len(s)))
	return append(b, s...)
}
