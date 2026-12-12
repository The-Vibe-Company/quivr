package retrieval

import (
	"container/list"
	"context"
	"crypto/sha256"
	"slices"
	"sync"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

// routingEntries bounds the authorizations a RoutingCache keeps.
const routingEntries = 4096

// RoutingCache keeps, for TTL, the successful authorization and generation
// routing of an Organization's ordered Corpus list, and lets concurrent
// identical misses share one canonical read. Only a fully successful answer
// is kept: a refusal, an archived Corpus or a Corpus without a routed
// generation is read again on the next search. An archive, a deletion or a
// routing cutover therefore reaches searches up to TTL late, or at once after
// Invalidate; leave it unset where that delay is not acceptable.
type RoutingCache struct {
	TTL time.Duration
	// now is the clock; nil is time.Now.
	now      func() time.Time
	mu       sync.Mutex
	epoch    uint64
	entries  map[[sha256.Size]byte]*list.Element
	recent   list.List
	inflight map[[sha256.Size]byte]*routingCall
}

type routingEntry struct {
	key         [sha256.Size]byte
	generations []content.Generation
	expires     time.Time
}

type routingCall struct {
	done        chan struct{}
	cancel      context.CancelFunc
	waiters     int
	epoch       uint64
	generations []content.Generation
	errs        []error
	err         error
}

func (c *RoutingCache) enabled() bool { return c != nil && c.TTL > 0 }

func (c *RoutingCache) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// Invalidate forgets every kept routing, and keeps no answer of a read that
// started before it, so the next search reads canonical routing.
func (c *RoutingCache) Invalidate() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.epoch++
	clear(c.entries)
	c.recent.Init()
	// Waiters keep their call; new searches start a fresh read.
	clear(c.inflight)
}

// routeOnce authorizes the Corpora and returns their generations and
// generation errors in request order, from the store.
func routeOnce(ctx context.Context, routing Routing, scope corpus.Scope, ids []string) ([]content.Generation, []error, error) {
	if batch, ok := routing.(BatchRouting); ok {
		return batch.AuthorizeAndRoute(ctx, scope, ids)
	}
	generations := make([]content.Generation, len(ids))
	errs, err := readEachBeside(ctx, "routing.authorize", func(ctx context.Context) error {
		return routing.Authorize(ctx, scope, ids)
	}, len(ids), "routing.generation", func(ctx context.Context, i int) (err error) {
		generations[i], err = routing.Generation(ctx, scope.Organization, ids[i])
		return err
	})
	return generations, errs, err
}

func routingKey(org string, ids []string) [sha256.Size]byte {
	var stack [512]byte
	b := appendHashString(stack[:0], org)
	for _, id := range ids {
		b = appendHashString(b, id)
	}
	return sha256.Sum256(b)
}

// route is routeOnce, from the cache while fresh. A nil or disabled cache
// reads the store every time.
func (c *RoutingCache) route(ctx context.Context, routing Routing, scope corpus.Scope, ids []string) ([]content.Generation, []error, error) {
	if !c.enabled() {
		return routeOnce(ctx, routing, scope, ids)
	}
	key := routingKey(scope.Organization, ids)
	now := c.clock()
	c.mu.Lock()
	if e := c.entries[key]; e != nil {
		entry := e.Value.(routingEntry)
		if now.Before(entry.expires) {
			c.recent.MoveToFront(e)
			c.mu.Unlock()
			return slices.Clone(entry.generations), make([]error, len(ids)), nil
		}
		c.recent.Remove(e)
		delete(c.entries, key)
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return nil, nil, err
	}
	call := c.inflight[key]
	if call != nil {
		call.waiters++
		c.mu.Unlock()
	} else {
		callCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		call = &routingCall{done: make(chan struct{}), cancel: cancel, waiters: 1, epoch: c.epoch}
		if c.inflight == nil {
			c.inflight = make(map[[sha256.Size]byte]*routingCall)
		}
		c.inflight[key] = call
		c.mu.Unlock()
		go c.load(callCtx, call, routing, scope, ids, key, now)
	}
	select {
	case <-call.done:
		return slices.Clone(call.generations), slices.Clone(call.errs), call.err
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
		return nil, nil, ctx.Err()
	}
}

func (c *RoutingCache) load(ctx context.Context, call *routingCall, routing Routing, scope corpus.Scope, ids []string, key [sha256.Size]byte, now time.Time) {
	defer func() {
		call.cancel()
		close(call.done)
	}()
	call.err = guard(ctx, "routing.cache", func() error {
		var err error
		call.generations, call.errs, err = routeOnce(ctx, routing, scope, ids)
		return err
	})
	keep := call.err == nil && len(call.generations) == len(ids) && len(call.errs) == len(ids)
	for _, err := range call.errs {
		keep = keep && err == nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.inflight[key] == call {
		delete(c.inflight, key)
	}
	if !keep || call.epoch != c.epoch {
		return
	}
	if c.entries == nil {
		c.entries = make(map[[sha256.Size]byte]*list.Element)
	}
	entry := routingEntry{key: key, generations: slices.Clone(call.generations), expires: now.Add(c.TTL)}
	if e := c.entries[key]; e != nil {
		if !entry.expires.Before(e.Value.(routingEntry).expires) {
			e.Value = entry
			c.recent.MoveToFront(e)
		}
		return
	}
	if len(c.entries) >= routingEntries {
		old := c.recent.Back()
		delete(c.entries, old.Value.(routingEntry).key)
		c.recent.Remove(old)
	}
	c.entries[key] = c.recent.PushFront(entry)
}
