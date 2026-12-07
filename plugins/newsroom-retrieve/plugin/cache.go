package plugin

import (
	"container/list"
	"context"
	"crypto/sha256"
	"sync"
	"time"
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
	c.tenants[key.organizationID].MoveToFront(entry.tenantNode)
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
		entry = &pairEntry{key: key}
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
	org := entry.key.organizationID
	tenant := c.tenants[org]
	tenant.Remove(entry.tenantNode)
	if tenant.Len() == 0 {
		delete(c.tenants, org)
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
		query: sha256.Sum256([]byte(query)),
	}
	flight := rerankFlightKey{pairKey: key, parallel: parallel, timeoutMS: cfg.RerankTimeoutMS}
	batch := sha256.New()
	sent := 0
	if !cfg.CacheScores {
		// Fixed-length document digests frame the batch without copying passages.
		var digest [sha256.Size]byte
		for _, doc := range docs {
			digest = sha256.Sum256([]byte(doc))
			batch.Write(digest[:])
		}
		batch.Sum(flight.doc[:0])
		scores, started, err := r.cache.flights.score(ctx, flight, func(workCtx context.Context) (rerankScores, error) {
			return r.callRerankerSharded(workCtx, cfg, query, docs, parallel)
		})
		if started {
			sent = len(docs)
		}
		return scores, sent, err
	}

	type miss struct {
		index int
		doc   [sha256.Size]byte
	}
	var misses []miss
	var missingDocs []string
	scores := rerankScores{Prob: make([]float64, len(docs)), Raw: make([]float64, len(docs))}
	ttl := time.Duration(cfg.CacheTTLSeconds) * time.Second
	var smallDigests [64][sha256.Size]byte
	digests := smallDigests[:]
	if len(docs) > len(digests) {
		digests = make([][sha256.Size]byte, len(docs))
	}
	for i, doc := range docs {
		digests[i] = sha256.Sum256([]byte(doc))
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
				misses = make([]miss, 0, len(docs)-i)
				missingDocs = make([]string, 0, len(docs)-i)
			}
			misses = append(misses, miss{index: i, doc: key.doc})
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
	call, started := r.cache.flights.join(ctx, flight, func(workCtx context.Context) (rerankScores, error) {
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
