package plugin

import (
	"container/list"
	"context"
	"crypto/sha256"
	"math"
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
	key       pairKey
	score     pairScore
	storedAt  time.Time
	expiresAt time.Time
}

// pairCache stores successful scores in a process-wide LRU. Each Search
// rebuilds the authorized shortlist and ranks it independently.
type pairCache struct {
	mu      sync.Mutex
	recent  list.List
	entries map[pairKey]*list.Element
}

func (c *pairCache) get(key pairKey, now time.Time, ttl time.Duration) (pairScore, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.entries[key]
	if !ok {
		return pairScore{}, false
	}
	entry := elem.Value.(pairEntry)
	if !now.Before(entry.expiresAt) {
		c.remove(elem)
		return pairScore{}, false
	}
	if now.Sub(entry.storedAt) >= ttl {
		return pairScore{}, false
	}
	c.recent.MoveToFront(elem)
	return entry.score, true
}

func (c *pairCache) put(key pairKey, score pairScore, now time.Time, ttl time.Duration, capacity int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := pairEntry{key: key, score: score, storedAt: now, expiresAt: now.Add(ttl)}
	if elem, ok := c.entries[key]; ok {
		elem.Value = entry
		c.recent.MoveToFront(elem)
	} else {
		if c.entries == nil {
			c.entries = make(map[pairKey]*list.Element)
		}
		c.entries[key] = c.recent.PushFront(entry)
	}
	for len(c.entries) > capacity {
		c.remove(c.recent.Back())
	}
}

func (c *pairCache) remove(elem *list.Element) {
	delete(c.entries, elem.Value.(pairEntry).key)
	c.recent.Remove(elem)
}

// scoreDocuments returns scores in shortlist order and the number of documents
// sent upstream. Cache reuse assumes the endpoint scores each pair independently.
func (r retriever) scoreDocuments(ctx context.Context, cfg configuration, organizationID, query string, docs []string, parallel int) (rerankScores, int, error) {
	if !cfg.CacheScores || r.cache == nil || organizationID == "" {
		scores, err := r.callRerankerSharded(ctx, cfg, query, docs, parallel)
		return scores, len(docs), err
	}

	key := pairKey{
		organizationID: organizationID,
		endpoint:       cfg.RerankEndpoint, protocol: cfg.RerankProtocol, model: cfg.RerankModel,
		instruction: cfg.RerankInstruction, scoreSpace: cfg.RerankScoreSpace,
		query: sha256.Sum256([]byte(query)),
	}
	type miss struct {
		index int
		key   pairKey
	}
	var misses []miss
	var missingDocs []string
	scores := rerankScores{Prob: make([]float64, len(docs)), Raw: make([]float64, len(docs))}
	ttl := time.Duration(cfg.CacheTTLSeconds) * time.Second
	now := time.Now()
	for i, doc := range docs {
		key.doc = sha256.Sum256([]byte(doc))
		if score, ok := r.cache.get(key, now, ttl); ok {
			scores.Prob[i], scores.Raw[i] = score.prob, score.raw
		} else {
			misses = append(misses, miss{index: i, key: key})
			missingDocs = append(missingDocs, doc)
		}
	}
	if err := ctx.Err(); err != nil {
		if err == context.DeadlineExceeded {
			err = errRerankTimeout
		}
		return rerankScores{}, 0, err
	}
	if len(misses) == 0 {
		return scores, 0, nil
	}

	fresh, err := r.callRerankerSharded(ctx, cfg, query, missingDocs, parallel)
	if err != nil {
		return rerankScores{}, len(misses), err
	}
	now = time.Now()
	for i, miss := range misses {
		raw := math.NaN()
		if fresh.Raw != nil {
			raw = fresh.Raw[i]
		}
		score := pairScore{prob: fresh.Prob[i], raw: raw}
		scores.Prob[miss.index], scores.Raw[miss.index] = score.prob, score.raw
		r.cache.put(miss.key, score, now, ttl, cfg.CacheMaxEntries)
	}
	return scores, len(misses), nil
}
