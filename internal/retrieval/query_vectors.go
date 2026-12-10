package retrieval

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	"golang.org/x/text/unicode/norm"
)

const (
	queryVectorEntries = 32768
	queryVectorBytes   = 96 << 20
	// Account for the list node, entry, and its share of the map in addition
	// to the variable-size key and vector payload. TestQueryVectorCacheMemoryBound
	// checks the estimate against the live heap.
	queryVectorEntryOverhead = 384
	// The plugin protocol caps embed_query at 10 s. This also bounds shared
	// work after every caller has left.
	queryVectorTimeout = 10 * time.Second

	// An encoder outage is remembered per key for queryVectorFailureTTL, give
	// or take queryVectorFailureJitter, so concurrent and retried searches do
	// not hammer an encoder that just failed. Jitter spreads the retries of
	// keys that failed together.
	queryVectorFailureTTL    = time.Second
	queryVectorFailureJitter = 0.2
	// Bound remembered outages independently of the vector budget.
	queryVectorFailures     = 1024
	queryVectorFailureBytes = 1 << 20

	// Lookups are counted in striped atomics and folded into the metric family
	// every queryVectorCountBatch lookups per stripe, on each scrape, and on a
	// cold lookup at least queryVectorCountFlush after the previous fold. The
	// family serializes its writers, which would otherwise bound concurrent
	// hits.
	queryVectorCountStripes = 64
	queryVectorCountBatch   = 1024
	queryVectorCountFlush   = time.Second
)

// lookupCount batches one series of the lookups family.
type lookupCount struct {
	result  string
	stripes [queryVectorCountStripes]struct {
		n atomic.Int64
		// Keep each stripe on its own cache line.
		_ [56]byte
	}
}

type queryFlight struct {
	done     chan struct{}
	cancelMu sync.Mutex
	cancel   context.CancelFunc
	canceled bool
	waiters  int
	// abandoned is set once every waiter left, so its cancellation is not
	// remembered as an encoder outage.
	abandoned  bool
	rawClaimed atomic.Bool
	raw        []float32
	vector     []float32
	err        error
}

func (f *queryFlight) attachCancel(cancel context.CancelFunc) {
	f.cancelMu.Lock()
	if f.canceled {
		f.cancelMu.Unlock()
		cancel()
		return
	}
	f.cancel = cancel
	f.cancelMu.Unlock()
}

func (f *queryFlight) stop() {
	f.cancelMu.Lock()
	f.canceled = true
	cancel := f.cancel
	f.cancel = nil
	f.cancelMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

type queryFailure struct {
	until time.Time
	err   error
}

// queryVectorLRU is an intrusive doubly-linked list of queryVectorEntry nodes.
// All mutations happen while holding QueryVectorCache.mu.
type queryVectorLRU struct {
	head, tail *queryVectorEntry
	length     int
}

func (l *queryVectorLRU) Len() int { return l.length }

func (l *queryVectorLRU) back() *queryVectorEntry { return l.tail }

func (l *queryVectorLRU) pushFront(e *queryVectorEntry) {
	e.prev = nil
	e.next = l.head
	if l.head != nil {
		l.head.prev = e
	} else {
		l.tail = e
	}
	l.head = e
	l.length++
}

func (l *queryVectorLRU) moveToFront(e *queryVectorEntry) {
	if e == l.head {
		return
	}
	if e.prev != nil {
		e.prev.next = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		l.tail = e.prev
	}
	e.prev = nil
	e.next = l.head
	if l.head != nil {
		l.head.prev = e
	} else {
		l.tail = e
	}
	l.head = e
}

func (l *queryVectorLRU) remove(e *queryVectorEntry) {
	if e.prev != nil {
		e.prev.next = e.next
	} else {
		l.head = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		l.tail = e.prev
	}
	e.prev = nil
	e.next = nil
	l.length--
}

// QueryVectorCache keeps completed encodings for one service's encoders.
// Its pointer is shared across the copies of Service used to serve searches.
//
// Hits read entries without taking mu: completed vectors are immutable and
// each hit clones its own copy. Eviction is second-chance LRU: a hit only sets
// the entry's referenced bit, and eviction moves a referenced entry back to the
// front once instead of dropping it.
type QueryVectorCache struct {
	maxEntries, maxBytes int
	lookups, evictions   *telemetry.Family
	hits, misses         lookupCount
	counted              atomic.Int64
	// entries maps a key to its *queryVectorEntry. Only holders of mu write it.
	entries      sync.Map
	mu           sync.Mutex
	flights      map[string]*queryFlight
	failures     map[string]queryFailure
	failureBytes int
	lru          queryVectorLRU
	bytes        int
}

type queryVectorEntry struct {
	key        string
	vector     []float32
	bytes      int
	referenced atomic.Bool
	// prev and next are guarded by QueryVectorCache.mu.
	prev, next *queryVectorEntry
}

func NewQueryVectorCache() *QueryVectorCache {
	return newQueryVectorCache(queryVectorEntries, queryVectorBytes)
}

func newQueryVectorCache(maxEntries, maxBytes int) *QueryVectorCache {
	if maxEntries <= 0 {
		maxEntries = queryVectorEntries
	}
	if maxBytes <= 0 {
		maxBytes = queryVectorBytes
	}
	c := &QueryVectorCache{
		maxEntries: maxEntries,
		maxBytes:   maxBytes,
		lookups:    telemetry.NewFamily("quivr_query_vector_cache_lookups_total", "Query vector cache lookups by outcome.", []string{"result"}, nil, 2),
		evictions:  telemetry.NewFamily("quivr_query_vector_cache_evictions_total", "Query vectors evicted by the cache limits.", nil, nil, 1),
		flights:    make(map[string]*queryFlight),
		failures:   make(map[string]queryFailure),
	}
	c.hits.result, c.misses.result = "hit", "miss"
	c.lookups.Add(0, "hit")
	c.lookups.Add(0, "miss")
	c.counted.Store(time.Now().UnixNano())
	return c
}

func (c *QueryVectorCache) count(l *lookupCount) {
	stripe := &l.stripes[rand.Uint32()%queryVectorCountStripes]
	if stripe.n.Add(1) >= queryVectorCountBatch {
		if n := stripe.n.Swap(0); n > 0 {
			c.lookups.Add(n, l.result)
		}
	}
}

// flushCounts folds every pending lookup into the metric family.
func (c *QueryVectorCache) flushCounts(now time.Time) {
	c.counted.Store(now.UnixNano())
	for _, l := range [2]*lookupCount{&c.hits, &c.misses} {
		n := int64(0)
		for i := range l.stripes {
			n += l.stripes[i].n.Swap(0)
		}
		if n > 0 {
			c.lookups.Add(n, l.result)
		}
	}
}

// WriteMetrics writes the cache counters in Prometheus text format.
func (c *QueryVectorCache) WriteMetrics(w io.Writer) {
	c.flushCounts(time.Now())
	c.lookups.Write(w)
	c.evictions.Write(w)
}

// normalizeQueryCacheText canonicalizes text query cache keys by trimming
// surrounding whitespace and normalizing non-ASCII text to Unicode NFC.
// Pure ASCII queries without leading/trailing whitespace take a zero-allocation
// fast path; whitespace-only queries are left unchanged so caller validation
// keeps exact semantics.
func normalizeQueryCacheText(text string) string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return text
	}
	i := 0
	for ; i+8 <= len(trimmed); i += 8 {
		word := uint64(trimmed[i]) |
			uint64(trimmed[i+1])<<8 |
			uint64(trimmed[i+2])<<16 |
			uint64(trimmed[i+3])<<24 |
			uint64(trimmed[i+4])<<32 |
			uint64(trimmed[i+5])<<40 |
			uint64(trimmed[i+6])<<48 |
			uint64(trimmed[i+7])<<56
		if word&0x8080808080808080 != 0 {
			if !norm.NFC.IsNormalString(trimmed) {
				return norm.NFC.String(trimmed)
			}
			return trimmed
		}
	}
	for ; i < len(trimmed); i++ {
		if trimmed[i] >= utf8.RuneSelf {
			if !norm.NFC.IsNormalString(trimmed) {
				return norm.NFC.String(trimmed)
			}
			return trimmed
		}
	}
	return trimmed
}

func uvarintLen(v uint64) int {
	if v < 0x80 {
		return 1
	}
	n := 1
	for v >= 0x80 {
		v >>= 7
		n++
	}
	return n
}

func appendKeyPart(b *strings.Builder, size *[binary.MaxVarintLen64]byte, part string) {
	if len(part) < 0x80 {
		b.WriteByte(byte(len(part)))
		b.WriteString(part)
		return
	}
	m := binary.PutUvarint(size[:], uint64(len(part)))
	b.Write(size[:m])
	b.WriteString(part)
}

const queryVectorKeyStackSize = 256

func queryVectorKey(parts ...string) string {
	n := 0
	allShort := true
	for _, part := range parts {
		l := len(part)
		if l >= 0x80 {
			allShort = false
			n += uvarintLen(uint64(l)) + l
		} else {
			n += 1 + l
		}
	}
	if allShort && n <= queryVectorKeyStackSize {
		var buf [queryVectorKeyStackSize]byte
		off := 0
		for _, part := range parts {
			buf[off] = byte(len(part))
			off++
			off += copy(buf[off:], part)
		}
		return string(buf[:off])
	}
	var size [binary.MaxVarintLen64]byte
	var key strings.Builder
	key.Grow(n)
	for _, part := range parts {
		appendKeyPart(&key, &size, part)
	}
	return key.String()
}

func queryVectorKey4(p0, p1, p2, p3 string) string {
	l0, l1, l2, l3 := len(p0), len(p1), len(p2), len(p3)
	if l0|l1|l2|l3 < 0x80 {
		n := 4 + l0 + l1 + l2 + l3
		if n <= queryVectorKeyStackSize {
			var buf [queryVectorKeyStackSize]byte
			off := 0
			buf[off] = byte(l0)
			off++
			off += copy(buf[off:], p0)
			buf[off] = byte(l1)
			off++
			off += copy(buf[off:], p1)
			buf[off] = byte(l2)
			off++
			off += copy(buf[off:], p2)
			buf[off] = byte(l3)
			off++
			off += copy(buf[off:], p3)
			return string(buf[:off])
		}
	}
	n := uvarintLen(uint64(l0)) + l0 +
		uvarintLen(uint64(l1)) + l1 +
		uvarintLen(uint64(l2)) + l2 +
		uvarintLen(uint64(l3)) + l3
	var size [binary.MaxVarintLen64]byte
	var key strings.Builder
	key.Grow(n)
	appendKeyPart(&key, &size, p0)
	appendKeyPart(&key, &size, p1)
	appendKeyPart(&key, &size, p2)
	appendKeyPart(&key, &size, p3)
	return key.String()
}

func queryVectorKey5(p0, p1, p2, p3, p4 string) string {
	l0, l1, l2, l3, l4 := len(p0), len(p1), len(p2), len(p3), len(p4)
	if l0|l1|l2|l3|l4 < 0x80 {
		n := 5 + l0 + l1 + l2 + l3 + l4
		if n <= queryVectorKeyStackSize {
			var buf [queryVectorKeyStackSize]byte
			off := 0
			buf[off] = byte(l0)
			off++
			off += copy(buf[off:], p0)
			buf[off] = byte(l1)
			off++
			off += copy(buf[off:], p1)
			buf[off] = byte(l2)
			off++
			off += copy(buf[off:], p2)
			buf[off] = byte(l3)
			off++
			off += copy(buf[off:], p3)
			buf[off] = byte(l4)
			off++
			off += copy(buf[off:], p4)
			return string(buf[:off])
		}
	}
	n := uvarintLen(uint64(l0)) + l0 +
		uvarintLen(uint64(l1)) + l1 +
		uvarintLen(uint64(l2)) + l2 +
		uvarintLen(uint64(l3)) + l3 +
		uvarintLen(uint64(l4)) + l4
	var size [binary.MaxVarintLen64]byte
	var key strings.Builder
	key.Grow(n)
	appendKeyPart(&key, &size, p0)
	appendKeyPart(&key, &size, p1)
	appendKeyPart(&key, &size, p2)
	appendKeyPart(&key, &size, p3)
	appendKeyPart(&key, &size, p4)
	return key.String()
}

// queryFailureTTL returns how long one outage is remembered: the base TTL with
// uniform jitter of ±queryVectorFailureJitter.
func queryFailureTTL() time.Duration {
	scale := 1 - queryVectorFailureJitter + 2*queryVectorFailureJitter*rand.Float64()
	return time.Duration(float64(queryVectorFailureTTL) * scale)
}

// rememberable reports whether an encoder error is an outage worth damping.
// Errors tied to the query itself, such as ErrQueryTooLong or the
// ErrUnsupported an invalid encoder answer maps to, are returned uncached as
// before.
func rememberable(err error) bool {
	return errors.Is(err, ErrUnavailable) && !errors.Is(err, ErrQueryTooLong) && !errors.Is(err, ErrUnsupported)
}

// failure returns the remembered outage for key. The caller holds mu.
func (c *QueryVectorCache) failure(key string, now time.Time) (error, bool) {
	failure, ok := c.failures[key]
	if !ok {
		return nil, false
	}
	if now.Before(failure.until) {
		return failure.err, true
	}
	c.forget(key)
	return nil, false
}

// forget drops the remembered outage for key. The caller holds mu.
func (c *QueryVectorCache) forget(key string) {
	if len(c.failures) == 0 {
		return
	}
	if _, ok := c.failures[key]; ok {
		delete(c.failures, key)
		c.failureBytes -= len(key)
	}
}

// remember records an outage for key, dropping expired outages when full and
// skipping the record if the bound still holds. The caller holds mu.
func (c *QueryVectorCache) remember(key string, err error, now time.Time) {
	c.forget(key)
	if len(c.failures) >= queryVectorFailures || c.failureBytes+len(key) > queryVectorFailureBytes {
		for k, failure := range c.failures {
			if !now.Before(failure.until) {
				c.forget(k)
			}
		}
		if len(c.failures) >= queryVectorFailures || c.failureBytes+len(key) > queryVectorFailureBytes {
			return
		}
	}
	c.failures[key] = queryFailure{until: now.Add(queryFailureTTL()), err: err}
	c.failureBytes += len(key)
}

// store takes ownership of an immutable vector and reports how many entries
// it evicted. The caller holds mu.
func (c *QueryVectorCache) store(key string, vector []float32) int64 {
	size := queryVectorEntryOverhead + len(key) + 4*len(vector)
	if size > c.maxBytes {
		return 0
	}
	if existing, ok := c.entries.Load(key); ok {
		// An abandoned flight already populated this immutable key.
		existing.(*queryVectorEntry).referenced.Store(true)
		return 0
	}
	evicted := int64(0)
	// Each entry gets at most one second chance per store, so hits racing
	// with eviction cannot keep it looping.
	chances := c.lru.Len()
	for c.lru.Len() >= c.maxEntries || c.bytes+size > c.maxBytes {
		entry := c.lru.back()
		if chances > 0 && entry.referenced.Load() && entry.referenced.Swap(false) {
			chances--
			c.lru.moveToFront(entry)
			continue
		}
		c.entries.Delete(entry.key)
		c.lru.remove(entry)
		c.bytes -= entry.bytes
		evicted++
	}
	entry := &queryVectorEntry{key: key, vector: vector, bytes: size}
	c.lru.pushFront(entry)
	c.entries.Store(key, entry)
	c.bytes += size
	return evicted
}

// hit returns a private copy of a loaded entry's vector.
func (c *QueryVectorCache) hit(value any) []float32 {
	entry := value.(*queryVectorEntry)
	// Write the shared bit only on its first hit since the last eviction scan.
	if !entry.referenced.Load() {
		entry.referenced.Store(true)
	}
	c.count(&c.hits)
	return slices.Clone(entry.vector)
}

// lookup serves a lock-free cache hit without requiring the caller to allocate
// an encoding closure.
func (c *QueryVectorCache) lookup(key string) ([]float32, bool) {
	if c == nil {
		return nil, false
	}
	if value, ok := c.entries.Load(key); ok {
		return c.hit(value), true
	}
	return nil, false
}

func (c *QueryVectorCache) encode(ctx context.Context, key string, run func(context.Context) ([]float32, error)) ([]float32, error) {
	if c == nil {
		return run(ctx)
	}
	if ctx.Err() != nil {
		return nil, ErrUnavailable
	}
	if value, ok := c.entries.Load(key); ok {
		return c.hit(value), nil
	}
	c.mu.Lock()
	// A flight may have completed since the lock-free lookup.
	if value, ok := c.entries.Load(key); ok {
		c.mu.Unlock()
		return c.hit(value), nil
	}
	f := c.flights[key]
	if f != nil {
		f.waiters++
		c.mu.Unlock()
		c.count(&c.misses)
	} else {
		var now time.Time
		if len(c.failures) > 0 {
			now = time.Now()
			if err, ok := c.failure(key, now); ok {
				c.mu.Unlock()
				c.count(&c.misses)
				return nil, err
			}
		}
		f = &queryFlight{done: make(chan struct{}), waiters: 1}
		c.flights[key] = f
		c.mu.Unlock()
		work, cancel := context.WithTimeout(context.WithoutCancel(ctx), queryVectorTimeout)
		f.attachCancel(cancel)
		c.count(&c.misses)
		if now.IsZero() {
			now = time.Now()
		}
		if now.UnixNano()-c.counted.Load() >= int64(queryVectorCountFlush) {
			c.flushCounts(now)
		}
		go c.fly(key, f, work, run)
	}
	select {
	case <-ctx.Done():
		c.mu.Lock()
		f.waiters--
		abandoned := f.waiters == 0
		if abandoned {
			f.abandoned = true
			if c.flights[key] == f {
				delete(c.flights, key)
			}
		}
		c.mu.Unlock()
		if abandoned {
			f.stop()
		}
		return nil, ErrUnavailable
	case <-f.done:
		if ctx.Err() != nil {
			return nil, ErrUnavailable
		}
		if f.err != nil {
			return nil, f.err
		}
		if f.raw != nil && f.rawClaimed.CompareAndSwap(false, true) {
			return f.raw, nil
		}
		return slices.Clone(f.vector), nil
	}
}

// fly runs one shared encoding. A panicking encoder fails its waiters with
// ErrUnavailable instead of crashing the process, and always releases the
// flight.
func (c *QueryVectorCache) fly(key string, f *queryFlight, work context.Context, run func(context.Context) ([]float32, error)) {
	var raw, stored []float32
	var err error = ErrUnavailable
	defer func() {
		if r := recover(); r != nil {
			// The panic value may quote tenant input; log only its type.
			slog.Error("query encoder panicked; failing the shared lookup", "component", "search", "panic_type", fmt.Sprintf("%T", r), "stack", string(debug.Stack()))
			raw, stored, err = nil, nil, ErrUnavailable
		}
		f.stop()
		c.finish(key, f, raw, stored, err)
	}()
	raw, err = run(work)
	if err == nil {
		stored = slices.Clone(raw)
	}
}

func (c *QueryVectorCache) finish(key string, f *queryFlight, raw, stored []float32, err error) {
	evicted := int64(0)
	c.mu.Lock()
	switch {
	case err == nil:
		evicted = c.store(key, stored)
		c.forget(key)
	case !f.abandoned && rememberable(err):
		c.remember(key, err, time.Now())
	}
	f.raw = raw
	f.vector = stored
	f.err = err
	if c.flights[key] == f {
		delete(c.flights, key)
	}
	c.mu.Unlock()
	if evicted > 0 {
		c.evictions.Add(evicted)
	}
	// A caller that finishes waiting can immediately scrape the eviction count.
	close(f.done)
}
