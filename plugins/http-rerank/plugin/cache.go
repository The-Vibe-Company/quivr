package plugin

import (
	"container/list"
	"context"
	"crypto/sha256"
	"sync"
)

type pairKey struct {
	organizationID            string
	endpoint, protocol, model string
	query, doc                [sha256.Size]byte
}

type pairScore struct {
	key   pairKey
	score float64
}

// pairCache stores successful scores only. The authorized shortlist and its
// ranking are rebuilt by Search on every invocation.
type pairCache struct {
	mu       sync.Mutex
	capacity int
	recent   list.List
	entries  map[pairKey]*list.Element
}

func (c *pairCache) get(key pairKey) (float64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return 0, false
	}
	c.recent.MoveToFront(entry)
	return entry.Value.(pairScore).score, true
}

func (c *pairCache) put(key pairKey, score float64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	value := pairScore{key, score}
	if entry, ok := c.entries[key]; ok {
		entry.Value = value
		c.recent.MoveToFront(entry)
		return
	}
	if c.entries == nil {
		c.entries = make(map[pairKey]*list.Element)
	}
	if len(c.entries) == c.capacity {
		oldest := c.recent.Back()
		delete(c.entries, oldest.Value.(pairScore).key)
		c.recent.Remove(oldest)
	}
	c.entries[key] = c.recent.PushFront(value)
}

func (r retriever) scoreDocuments(ctx context.Context, cfg configuration, organizationID, query string, docs []string) ([]float64, string, error) {
	if !cfg.CacheScores || r.cache == nil {
		return r.rerank(ctx, cfg, query, docs)
	}
	key := pairKey{
		organizationID: organizationID,
		endpoint:       cfg.Endpoint, protocol: cfg.Protocol, model: cfg.Model,
		query: sha256.Sum256([]byte(query)),
	}
	scores := make([]float64, len(docs))
	keys := make([]pairKey, 0, len(docs))
	misses := make([]string, 0, len(docs))
	missAt := make([]int, len(docs))
	pending := make(map[pairKey]int, len(docs))
	for i, doc := range docs {
		key.doc = sha256.Sum256([]byte(doc))
		missAt[i] = -1
		if score, ok := r.cache.get(key); ok {
			scores[i] = score
			continue
		}
		index, ok := pending[key]
		if !ok {
			index = len(misses)
			pending[key] = index
			keys = append(keys, key)
			misses = append(misses, doc)
		}
		missAt[i] = index
	}
	if err := ctx.Err(); err != nil {
		phase, failure := requestFailure(ctx, timeoutPhaseBudget, err)
		return nil, phase, failure
	}
	if len(misses) == 0 {
		return scores, timeoutPhaseNone, nil
	}
	values, phase, err := r.rerank(ctx, cfg, query, misses)
	if err != nil {
		return nil, phase, err
	}
	for i, key := range keys {
		r.cache.put(key, values[i])
	}
	for i, index := range missAt {
		if index >= 0 {
			scores[i] = values[index]
		}
	}
	return scores, timeoutPhaseNone, nil
}
