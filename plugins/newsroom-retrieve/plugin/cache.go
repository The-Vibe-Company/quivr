package plugin

import (
	"container/list"
	"context"
	"crypto/sha256"
	"hash"
	"sync"
	"time"
	"unsafe"
)

const (
	defaultCacheMaxEntries = 4096
	maxCacheMaxEntries     = 65536
	defaultCacheTTLSeconds = 300
	maxCacheTTLSeconds     = 86400
)

type pairKey struct {
	organizationID                                     string
	endpoint, protocol, model, instruction, scoreSpace string
	query, doc                                         [sha256.Size]byte
}

type pairScore struct {
	prob, raw float64
}

type pairEntry struct {
	key        pairKey
	score      pairScore
	storedAt   time.Time
	expiresAt  time.Time
	globalNode *list.Element
	tenantNode *list.Element
	// tenant is the organization's LRU list holding tenantNode, so hits and
	// removals skip a tenants map lookup. It is never shared across tenants.
	tenant *list.List
}

// digestString hashes s without copying it to a byte slice. sha256.Sum256
// only reads its input and does not retain it, so the aliased view never
// outlives this call and is never written.
func digestString(s string) [sha256.Size]byte {
	return sha256.Sum256(unsafe.Slice(unsafe.StringData(s), len(s)))
}

// pairCache stores successful scores. Each organization has its own LRU
// limit, and a fixed process-wide ceiling bounds memory across organizations.
type pairCache struct {
	mu      sync.Mutex
	flights rerankFlights
	recent  list.List
	tenants map[string]*list.List
	entries map[pairKey]*pairEntry
}

func (c *pairCache) getLocked(key pairKey, now time.Time, ttl time.Duration) (pairScore, bool) {
	entry := c.entries[key]
	if entry == nil {
		return pairScore{}, false
	}
	if !now.Before(entry.expiresAt) {
		c.remove(entry)
		return pairScore{}, false
	}
	if now.Sub(entry.storedAt) >= ttl {
		return pairScore{}, false
	}
	c.recent.MoveToFront(entry.globalNode)
	entry.tenant.MoveToFront(entry.tenantNode)
	return entry.score, true
}

func (c *pairCache) putLocked(key pairKey, score pairScore, now time.Time, ttl time.Duration, capacity int) {
	if c.entries == nil {
		c.entries = make(map[pairKey]*pairEntry)
		c.tenants = make(map[string]*list.List)
	}
	tenant := c.tenants[key.organizationID]
	if tenant == nil {
		tenant = new(list.List)
		c.tenants[key.organizationID] = tenant
	}
	entry := c.entries[key]
	if entry == nil {
		entry = &pairEntry{key: key, tenant: tenant}
		entry.globalNode = c.recent.PushFront(entry)
		entry.tenantNode = tenant.PushFront(entry)
		c.entries[key] = entry
	} else {
		c.recent.MoveToFront(entry.globalNode)
		tenant.MoveToFront(entry.tenantNode)
	}
	entry.score, entry.storedAt, entry.expiresAt = score, now, now.Add(ttl)
	for tenant.Len() > capacity {
		c.remove(tenant.Back().Value.(*pairEntry))
	}
	if c.recent.Len() > maxCacheMaxEntries {
		c.remove(c.recent.Back().Value.(*pairEntry))
	}
}

func (c *pairCache) remove(entry *pairEntry) {
	delete(c.entries, entry.key)
	c.recent.Remove(entry.globalNode)
	entry.tenant.Remove(entry.tenantNode)
	if entry.tenant.Len() == 0 {
		delete(c.tenants, entry.key.organizationID)
	}
}

// scoreDocuments returns scores in shortlist order and the number of documents
// sent upstream. Cache reuse assumes the endpoint scores each pair independently.
func (r retriever) scoreDocuments(ctx context.Context, cfg configuration, organizationID, query string, docs []string, parallel int) (rerankScores, int, error) {
	if r.cache == nil || organizationID == "" || len(docs) == 0 {
		scores, err := r.callRerankerSharded(ctx, cfg, query, docs, parallel)
		return scores, len(docs), err
	}

	key := pairKey{
		organizationID: organizationID,
		endpoint:       cfg.RerankEndpoint, protocol: cfg.RerankProtocol, model: cfg.RerankModel,
		instruction: cfg.RerankInstruction, scoreSpace: cfg.RerankScoreSpace,
		query: digestString(query),
	}
	flight := rerankFlightKey{pairKey: key, parallel: parallel, timeoutMS: cfg.RerankTimeoutMS}
	sent := 0
	if !cfg.CacheScores {
		batch := sha256.New()
		// Fixed-length document digests frame the batch without copying passages.
		var digest [sha256.Size]byte
		for _, doc := range docs {
			digest = digestString(doc)
			batch.Write(digest[:])
		}
		batch.Sum(flight.doc[:0])
		return r.scoreUncachedFlight(ctx, cfg, flight, query, docs, parallel)
	}

	var misses []pairMiss
	var missingDocs []string
	// The batch digest only names a flight, so warm hits never allocate it.
	var batch hash.Hash
	scores := rerankScores{Prob: make([]float64, len(docs)), Raw: make([]float64, len(docs))}
	ttl := time.Duration(cfg.CacheTTLSeconds) * time.Second
	var smallDigests [64][sha256.Size]byte
	digests := smallDigests[:]
	if len(docs) > len(digests) {
		digests = make([][sha256.Size]byte, len(docs))
	}
	for i, doc := range docs {
		digests[i] = digestString(doc)
	}
	// Scan and admit a flight under the cache lock. A completing flight
	// publishes its entire result before it leaves the active flights map.
	r.cache.mu.Lock()
	now := time.Now()
	for i, doc := range docs {
		key.doc = digests[i]
		if score, ok := r.cache.getLocked(key, now, ttl); ok {
			scores.Prob[i], scores.Raw[i] = score.prob, score.raw
		} else {
			if misses == nil {
				misses = make([]pairMiss, 0, len(docs)-i)
				missingDocs = make([]string, 0, len(docs)-i)
				batch = sha256.New()
			}
			misses = append(misses, pairMiss{index: i, doc: key.doc})
			missingDocs = append(missingDocs, doc)
			batch.Write(key.doc[:])
		}
	}
	if err := rerankContextError(ctx); err != nil {
		r.cache.mu.Unlock()
		return rerankScores{}, 0, err
	}
	if len(misses) == 0 {
		r.cache.mu.Unlock()
		return scores, 0, nil
	}

	batch.Sum(flight.doc[:0])
	flight.cacheTTL, flight.cacheEntries = ttl, cfg.CacheMaxEntries
	call, started := r.joinMissFlight(ctx, cfg, flight, query, misses, missingDocs, parallel)
	r.cache.mu.Unlock()
	fresh, err := r.cache.flights.wait(ctx, flight, call)
	if started {
		sent = len(misses)
	}
	if err != nil {
		return rerankScores{}, sent, err
	}
	for i, miss := range misses {
		scores.Prob[miss.index], scores.Raw[miss.index] = fresh.Prob[i], fresh.rawAt(i)
	}
	return scores, sent, nil
}

type pairMiss struct {
	index int
	doc   [sha256.Size]byte
}

// scoreUncachedFlight coalesces identical uncached batches. It is separate
// from scoreDocuments so the closure's captures do not move the caller's
// configuration and flight key to the heap on warm cache hits.
func (r retriever) scoreUncachedFlight(ctx context.Context, cfg configuration, flight rerankFlightKey, query string, docs []string, parallel int) (rerankScores, int, error) {
	scores, started, err := r.cache.flights.score(ctx, flight, func(workCtx context.Context) (rerankScores, error) {
		return r.callRerankerSharded(workCtx, cfg, query, docs, parallel)
	})
	sent := 0
	if started {
		sent = len(docs)
	}
	return scores, sent, err
}

// joinMissFlight joins or starts the flight that scores and publishes the
// misses. The caller holds r.cache.mu, as in scoreDocuments.
func (r retriever) joinMissFlight(ctx context.Context, cfg configuration, flight rerankFlightKey, query string, misses []pairMiss, missingDocs []string, parallel int) (*rerankFlight, bool) {
	ttl := flight.cacheTTL
	return r.cache.flights.join(ctx, flight, func(workCtx context.Context) (rerankScores, error) {
		fresh, err := r.callRerankerSharded(workCtx, cfg, query, missingDocs, parallel)
		if err != nil {
			return rerankScores{}, err
		}
		r.cache.mu.Lock()
		defer r.cache.mu.Unlock()
		// A later flight can publish after this one was abandoned. Check
		// cancellation under the publication lock to avoid overwriting it.
		if err := rerankContextError(workCtx); err != nil {
			return rerankScores{}, err
		}
		now := time.Now()
		for i, miss := range misses {
			cacheKey := flight.pairKey
			cacheKey.doc = miss.doc
			score := pairScore{prob: fresh.Prob[i], raw: fresh.rawAt(i)}
			r.cache.putLocked(cacheKey, score, now, ttl, cfg.CacheMaxEntries)
		}
		return fresh, nil
	})
}
