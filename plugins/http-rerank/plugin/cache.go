package plugin

import (
	"container/list"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"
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
	var score [1]float64
	found := c.getMany([]pairKey{key}, score[:])
	return score[0], found[0]
}

func (c *pairCache) put(key pairKey, score float64) {
	c.putMany([]pairKey{key}, []float64{score})
}

// getMany looks up every key under a single lock acquisition. It writes hits
// into scores (which must be as long as keys) and reports which keys hit.
func (c *pairCache) getMany(keys []pairKey, scores []float64) []bool {
	found := make([]bool, len(keys))
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, key := range keys {
		entry, ok := c.entries[key]
		if !ok {
			continue
		}
		c.recent.MoveToFront(entry)
		scores[i] = entry.Value.(pairScore).score
		found[i] = true
	}
	return found
}

// putMany stores every score under a single lock acquisition, with the same
// LRU semantics as calling put for each key in order.
func (c *pairCache) putMany(keys []pairKey, scores []float64) {
	if c.capacity <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[pairKey]*list.Element)
	}
	for i, key := range keys {
		value := pairScore{key, scores[i]}
		if entry, ok := c.entries[key]; ok {
			entry.Value = value
			c.recent.MoveToFront(entry)
			continue
		}
		if len(c.entries) >= c.capacity {
			oldest := c.recent.Back()
			delete(c.entries, oldest.Value.(pairScore).key)
			c.recent.Remove(oldest)
		}
		c.entries[key] = c.recent.PushFront(value)
	}
}

var errPairFlightAborted = errors.New("reranker request failed")

// phaseStage records how far a shared request has progressed. A nil stage
// ignores updates.
type phaseStage struct{ phase atomic.Pointer[string] }

func (s *phaseStage) set(phase string) {
	if s != nil {
		s.phase.Store(&phase)
	}
}

func (s *phaseStage) get() string {
	if s == nil {
		return timeoutPhaseBudget
	}
	if phase := s.phase.Load(); phase != nil {
		return *phase
	}
	return timeoutPhaseBudget
}

// pairFlights coalesces concurrent cache misses. Each in-flight pair maps to
// the upstream batch that is scoring it; a later caller missing the same pair
// waits for that batch instead of sending the document again. Keys are full
// pairKeys, so organizations never share a flight, just as they never share a
// cache entry.
type pairFlights struct {
	mu     sync.Mutex
	active map[pairKey]pairFlight
}

type pairFlight struct {
	batch *pairBatch
	index int
}

// pairBatch is one upstream request. It runs on a context detached from the
// caller that started it, so that caller's cancellation cannot fail sibling
// waiters. It is canceled only when every waiter has left.
type pairBatch struct {
	keys    []pairKey
	done    chan struct{}
	cancel  context.CancelFunc
	stage   phaseStage
	waiters int
	scores  []float64
	phase   string
	err     error
}

// join registers the caller on the flights for misses, starting one batch for
// the pairs nobody is scoring yet. It holds f.mu once for all pairs.
func (f *pairFlights) join(misses []pairKey) (slots []pairFlight, batches []*pairBatch, owned *pairBatch) {
	slots = make([]pairFlight, len(misses))
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.active == nil {
		f.active = make(map[pairKey]pairFlight)
	}
	for i, key := range misses {
		flight, ok := f.active[key]
		if !ok {
			if owned == nil {
				owned = &pairBatch{done: make(chan struct{}), err: errPairFlightAborted, phase: timeoutPhaseNone}
				owned.waiters++
				batches = append(batches, owned)
			}
			flight = pairFlight{owned, len(owned.keys)}
			owned.keys = append(owned.keys, key)
			f.active[key] = flight
		} else if !slices.Contains(batches, flight.batch) {
			flight.batch.waiters++
			batches = append(batches, flight.batch)
		}
		slots[i] = flight
	}
	return slots, batches, owned
}

// leave drops the caller from batches it is still waiting on. The last waiter
// to leave a running batch cancels it and unpublishes its pairs so new callers
// start a fresh request rather than join an aborted one.
func (f *pairFlights) leave(batches []*pairBatch) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, batch := range batches {
		batch.waiters--
		if batch.waiters > 0 {
			continue
		}
		select {
		case <-batch.done:
			continue
		default:
		}
		f.unpublish(batch)
		if batch.cancel != nil {
			batch.cancel()
		}
	}
}

// unpublish removes batch's pairs from the active map. f.mu must be held.
func (f *pairFlights) unpublish(batch *pairBatch) {
	for i, key := range batch.keys {
		if flight, ok := f.active[key]; ok && flight.batch == batch && flight.index == i {
			delete(f.active, key)
		}
	}
}

// runBatch sends batch upstream on a context detached from ctx's cancellation and
// bounded by cfg.TimeoutMS, caches successful scores, then releases waiters.
func (r retriever) runBatch(ctx context.Context, cfg configuration, query string, docs []string, batch *pairBatch) {
	timeout := time.Duration(cfg.TimeoutMS) * time.Millisecond
	if timeout <= 0 {
		timeout = time.Second
	}
	workCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	r.flights.mu.Lock()
	batch.cancel = cancel
	r.flights.mu.Unlock()
	go func() {
		defer func() {
			if p := recover(); p != nil {
				slog.ErrorContext(workCtx, "shared reranker request panicked", "component", "http.rerank",
					"panic_type", fmt.Sprintf("%T", p), "stack", string(debug.Stack()))
				batch.scores, batch.phase, batch.err = nil, timeoutPhaseNone, errPairFlightAborted
			}
			cancel()
			r.flights.mu.Lock()
			r.flights.unpublish(batch)
			close(batch.done)
			r.flights.mu.Unlock()
		}()
		scores, phase, err := r.rerankTracked(workCtx, cfg, query, docs, &batch.stage)
		if err == nil {
			r.cache.putMany(batch.keys, scores)
		}
		batch.scores, batch.phase, batch.err = scores, phase, err
	}()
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
	keys := make([]pairKey, len(docs))
	for i, doc := range docs {
		key.doc = sha256.Sum256([]byte(doc))
		keys[i] = key
	}
	scores := make([]float64, len(docs))
	found := r.cache.getMany(keys, scores)

	// Miss bookkeeping is allocated lazily so a full cache hit only pays for
	// keys, found and scores.
	var missKeys []pairKey
	var misses []string
	var missAt []int
	var pending map[pairKey]int
	for i, key := range keys {
		if found[i] {
			continue
		}
		if missAt == nil {
			missAt = make([]int, len(docs))
			for j := range missAt {
				missAt[j] = -1
			}
			pending = make(map[pairKey]int, len(docs)-i)
		}
		index, ok := pending[key]
		if !ok {
			index = len(misses)
			pending[key] = index
			missKeys = append(missKeys, key)
			misses = append(misses, docs[i])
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
	values, phase, err := r.scoreMisses(ctx, cfg, query, missKeys, misses)
	if err != nil {
		return nil, phase, err
	}
	for i, index := range missAt {
		if index >= 0 {
			scores[i] = values[index]
		}
	}
	return scores, timeoutPhaseNone, nil
}

// scoreMisses scores distinct uncached pairs, sharing in-flight upstream work
// with concurrent callers of the same organization, endpoint, model and query.
func (r retriever) scoreMisses(ctx context.Context, cfg configuration, query string, keys []pairKey, docs []string) ([]float64, string, error) {
	if r.flights == nil {
		values, phase, err := r.rerank(ctx, cfg, query, docs)
		if err == nil {
			r.cache.putMany(keys, values)
		}
		return values, phase, err
	}
	slots, batches, owned := r.flights.join(keys)
	if owned != nil {
		ownedDocs := make([]string, len(owned.keys))
		for i, slot := range slots {
			if slot.batch == owned {
				ownedDocs[slot.index] = docs[i]
			}
		}
		r.runBatch(ctx, cfg, query, ownedDocs, owned)
	}
	// Leaving is a no-op for batches that already finished; for one still
	// running it only cancels the request once no other caller waits on it.
	defer r.flights.leave(batches)
	for _, batch := range batches {
		select {
		case <-batch.done:
		default:
			select {
			case <-batch.done:
			case <-ctx.Done():
				phase, failure := requestFailure(ctx, batch.stage.get(), ctx.Err())
				return nil, phase, failure
			}
		}
		if batch.err != nil {
			return nil, batch.phase, batch.err
		}
	}
	values := make([]float64, len(keys))
	for i, slot := range slots {
		values[i] = slot.batch.scores[slot.index]
	}
	return values, timeoutPhaseNone, nil
}
