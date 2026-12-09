package retrieval

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"slices"
	"sync"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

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

type coverageCall struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	spaces  []content.SpaceCoverage
	total   int64
	err     error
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
		call.waiters--
		if call.waiters == 0 {
			call.cancel()
			if c.inflight[key] == call {
				delete(c.inflight, key)
			}
		}
		c.mu.Unlock()
		return nil, 0, ctx.Err()
	}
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
