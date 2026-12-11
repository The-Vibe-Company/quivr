package content

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"
	"unsafe"

	"github.com/The-Vibe-Company/quivr/internal/telemetry"
)

// DefaultHydrationBlobCacheBytes is the default in-memory budget for the
// content-addressed immutable text blob cache used during hydration (64 MiB).
const DefaultHydrationBlobCacheBytes int64 = 64 << 20

// MaxHydrationBlobCacheBytes bounds operator-configured hydration blob cache
// budgets (16 GiB).
const MaxHydrationBlobCacheBytes int64 = 16 << 30

// DefaultHydrationBlobCacheDerivativeShare is the inverse of the largest
// share of a hydration blob cache derivative objects may hold by default.
const DefaultHydrationBlobCacheDerivativeShare = 8

// hydrationBlobCacheShardTarget is the preferred number of independently
// locked cache shards. Small budgets fall back to fewer shards so every shard
// keeps a useful LRU.
const hydrationBlobCacheShardTarget = 32

// minHydrationBlobCacheShardBytes is the smallest per-shard budget worth a
// separate lock and LRU.
const minHydrationBlobCacheShardBytes int64 = 64 << 10

// blobCacheEntryOverhead approximates the per-entry map bucket, doubly-linked
// list node, and string header footprint so tiny blobs cannot bypass maxBytes.
const blobCacheEntryOverhead int64 = 160

// textIndexOverhead approximates a rune index's header and pointer.
const textIndexOverhead int64 = 64

type blobCacheKey struct {
	organization string
	key          string
	sha256       string
	size         int64
	// derivative keys a derivative object (ReadDerivative) apart from every
	// canonical text blob: its bytes are never cut as text.
	derivative bool
	// metadata keys the extensionsMetadata hydration parses from an
	// extensions blob apart from that blob's raw JSON, which Version reads
	// cache under the same (organization, key, sha256, size).
	metadata bool
}

func (k blobCacheKey) cacheable() bool {
	if k.derivative {
		return k.key != "" && k.sha256 != ""
	}
	return k.organization != "" && k.key != "" && k.sha256 != "" && k.size >= 0
}

// blobCacheEntry is one verified immutable blob, resident in a cache or held
// only by the hydrations that read it.
type blobCacheEntry struct {
	key  blobCacheKey
	text string
	// valid and ascii describe the whole text once: when valid, every Part
	// cut at code point boundaries is valid canonical text.
	valid, ascii bool
	// index locates the code points of valid non-ASCII text. It is built on
	// the first cut and, while the entry is resident, charged to its bytes.
	index atomic.Pointer[textIndex]
	// metadata is set, and text empty, on a metadata-keyed entry.
	metadata   *extensionsMetadata
	bytes      int64
	prev, next *blobCacheEntry
	// dprev and dnext link a derivative entry into the cache's derivative
	// LRU list as well.
	dprev, dnext *blobCacheEntry
}

func newBlobEntry(key blobCacheKey, text string) *blobCacheEntry {
	e := &blobCacheEntry{key: key, text: text, valid: ValidText(text)}
	e.ascii = e.valid && utf8.RuneCountInString(text) == len(text)
	e.bytes = blobEntryCost(key, text, nil)
	return e
}

// HydrationBlobCacheStats is a point-in-time snapshot of hydration cache usage.
type HydrationBlobCacheStats struct {
	Bytes    int64
	MaxBytes int64
	Entries  int
}

// blobCacheShard is one independently locked slice of a HydrationBlobCache.
// Its LRU, byte accounting, and derivative sub-list stay within its own
// budget, so concurrent reads of blobs in different shards never contend on
// one lock.
type blobCacheShard struct {
	mu        sync.Mutex
	entries   map[blobCacheKey]*blobCacheEntry
	head      *blobCacheEntry
	tail      *blobCacheEntry
	usedBytes int64

	// derivativeBytes is the share of usedBytes derivative entries hold,
	// bounded by budget/derivativeShare; dhead and dtail order the
	// derivative entries alone, most recently used first.
	derivativeBytes int64
	dhead, dtail    *blobCacheEntry

	budget          int64
	derivativeShare int
}

// HydrationBlobCache is a concurrency-safe, memory-budgeted LRU cache of
// immutable canonical text blobs keyed by (organization, blob_key, sha256, size).
// Its entries are spread over independently locked shards, each with a bounded
// LRU budget of maxBytes/shards. It stores verified immutable bytes only;
// Postgres authorization, current-version, quarantine, ACL, and Tombstone
// checks always run per request.
type HydrationBlobCache struct {
	// blobCacheShard holds shard zero, so a single-shard cache keeps the exact
	// global LRU and accounting it had before sharding.
	blobCacheShard

	maxBytes int64
	shards   []*blobCacheShard

	lookups   *telemetry.Counter
	evictions *telemetry.Counter

	// flights shares concurrent cold reads of one blob across hydrations,
	// and ranges shares concurrent reads of one byte window.
	flights blobFlights
	ranges  blobFlights
}

var hydrationBlobCacheGauges = []telemetry.GaugeDefinition{
	{Name: "quivr_hydration_blob_cache_bytes", Help: "Current estimated bytes held in the hydration immutable text blob LRU cache.", Unit: "By"},
	{Name: "quivr_hydration_blob_cache_max_bytes", Help: "Configured maximum byte budget of the hydration immutable text blob LRU cache.", Unit: "By"},
	{Name: "quivr_hydration_blob_cache_entries", Help: "Current number of immutable text blobs held in the hydration LRU cache.", Unit: "{entry}"},
}

var (
	hydrationBlobCacheMetricsMu  sync.Mutex
	hydrationBlobCacheRegistered bool
	activeHydrationBlobCache     atomic.Pointer[HydrationBlobCache]
)

func registerHydrationBlobCacheGauges(c *HydrationBlobCache) {
	activeHydrationBlobCache.Store(c)
	if !telemetry.Enabled() {
		return
	}
	hydrationBlobCacheMetricsMu.Lock()
	defer hydrationBlobCacheMetricsMu.Unlock()
	if hydrationBlobCacheRegistered {
		return
	}
	telemetry.RegisterGauges(hydrationBlobCacheGauges, func(context.Context) ([]float64, error) {
		if active := activeHydrationBlobCache.Load(); active != nil {
			return active.gaugeValues(), nil
		}
		return []float64{0, 0, 0}, nil
	})
	hydrationBlobCacheRegistered = true
}

// NewHydrationBlobCache constructs a bounded content-addressed LRU cache for
// canonical text blobs and binds its Prometheus/OTel metrics. A non-positive
// maxBytes disables caching and returns nil.
func NewHydrationBlobCache(maxBytes int64) *HydrationBlobCache {
	return newHydrationBlobCache(maxBytes, DefaultHydrationBlobCacheDerivativeShare, 0)
}

// NewHydrationBlobCacheWithDerivativeShare is NewHydrationBlobCache with a
// configured derivative share: derivative objects may hold at most
// 1/share of the byte budget, so image-heavy deployments can reserve a larger
// share for thumbnails. A non-positive share selects the default.
func NewHydrationBlobCacheWithDerivativeShare(maxBytes int64, share int) *HydrationBlobCache {
	return newHydrationBlobCache(maxBytes, share, 0)
}

func newHydrationBlobCache(maxBytes int64, share, shards int) *HydrationBlobCache {
	if maxBytes <= 0 {
		return nil
	}
	if share <= 0 {
		share = DefaultHydrationBlobCacheDerivativeShare
	}
	if shards <= 0 {
		shards = hydrationBlobCacheShardTarget
		for shards > 1 && maxBytes/int64(shards) < minHydrationBlobCacheShardBytes {
			shards >>= 1
		}
	} else {
		// Keep an explicitly requested shard count a power of two and large
		// enough that every shard gets at least one byte of budget.
		for shards > 1 && (shards&(shards-1) != 0 || maxBytes/int64(shards) < 1) {
			shards--
		}
	}
	budget := maxBytes / int64(shards)
	c := &HydrationBlobCache{
		maxBytes:  maxBytes,
		shards:    make([]*blobCacheShard, shards),
		lookups:   telemetry.NewCounter("quivr_hydration_blob_cache_lookups_total", "Hydration immutable text blob cache lookups by result.", []string{"result"}, []string{"hit"}, []string{"miss"}),
		evictions: telemetry.NewCounter("quivr_hydration_blob_cache_evictions_total", "Hydration immutable text blob cache entries evicted to enforce the memory budget.", nil, nil),
	}
	c.blobCacheShard = blobCacheShard{
		entries:         map[blobCacheKey]*blobCacheEntry{},
		budget:          budget,
		derivativeShare: share,
	}
	c.shards[0] = &c.blobCacheShard
	for i := 1; i < shards; i++ {
		c.shards[i] = &blobCacheShard{
			entries:         map[blobCacheKey]*blobCacheEntry{},
			budget:          budget,
			derivativeShare: share,
		}
	}
	registerHydrationBlobCacheGauges(c)
	return c
}

// blobCacheShardIndex hashes (organization, key, sha256, size, derivative,
// metadata) with FNV-1a and masks it to the power-of-two shard count.
func blobCacheShardIndex(key blobCacheKey, shards int) int {
	if shards <= 1 {
		return 0
	}
	const (
		offset64 = uint64(14695981039346656037)
		prime64  = uint64(1099511628211)
	)
	h := offset64
	mix := func(s string) {
		for i := 0; i < len(s); i++ {
			h ^= uint64(s[i])
			h *= prime64
		}
		h ^= 0xff
		h *= prime64
	}
	mix(key.organization)
	mix(key.key)
	mix(key.sha256)
	h ^= uint64(key.size)
	h *= prime64
	if key.derivative {
		h ^= 1
		h *= prime64
	}
	if key.metadata {
		h ^= 2
		h *= prime64
	}
	return int(h & uint64(shards-1))
}

func (c *HydrationBlobCache) shardFor(key blobCacheKey) *blobCacheShard {
	return c.shards[blobCacheShardIndex(key, len(c.shards))]
}

// Stats returns the current estimated byte usage, configured cap, and entry count.
func (c *HydrationBlobCache) Stats() HydrationBlobCacheStats {
	if c == nil {
		return HydrationBlobCacheStats{}
	}
	stats := HydrationBlobCacheStats{MaxBytes: c.maxBytes}
	for _, shard := range c.shards {
		shard.mu.Lock()
		stats.Bytes += shard.usedBytes
		stats.Entries += len(shard.entries)
		shard.mu.Unlock()
	}
	return stats
}

func (c *HydrationBlobCache) gaugeValues() []float64 {
	s := c.Stats()
	return []float64{float64(s.Bytes), float64(s.MaxBytes), float64(s.Entries)}
}

// WriteMetrics renders the cache's Prometheus text metrics. A nil cache writes nothing.
func (c *HydrationBlobCache) WriteMetrics(w io.Writer) {
	if c == nil {
		return
	}
	c.lookups.Write(w)
	c.evictions.Write(w)
	values := c.gaugeValues()
	for i, g := range hydrationBlobCacheGauges {
		telemetry.Gauge(w, g.Name, g.Help, values[i])
	}
}

// blobEntryCost is the estimated memory of an entry holding text and, once
// built, its rune index.
func blobEntryCost(key blobCacheKey, text string, index *textIndex) int64 {
	cost := int64(len(text)) + int64(len(key.organization)+len(key.key)+len(key.sha256)) + blobCacheEntryOverhead
	if index != nil {
		cost += index.cost()
	}
	return cost
}

// extensionsMetadata is what hydration reads from a Version's extensions
// blob: its non-empty common metadata object, as JSON, and its transcript
// index. It is immutable once parsed, so one cached value serves every hit.
type extensionsMetadata struct {
	common     string
	transcript transcriptMetadata
}

// decodeExtensionsMetadata parses the extensions blob data, or fails with
// ErrArtifactCorrupt when it does not decode as the extensions object.
func decodeExtensionsMetadata(data []byte) (*extensionsMetadata, error) {
	var extensions struct {
		Common     struct{ Data json.RawMessage } `json:"quivr.metadata"`
		Transcript struct{ Data json.RawMessage } `json:"audio-transcribe.transcript"`
	}
	if err := json.Unmarshal(data, &extensions); err != nil {
		return nil, ErrArtifactCorrupt
	}
	m := &extensionsMetadata{transcript: decodeTranscript(extensions.Transcript.Data)}
	if raw := extensions.Common.Data; len(raw) > 0 && raw[0] == '{' && string(raw) != "{}" {
		m.common = string(raw)
	}
	return m, nil
}

// cost is the estimated memory m holds beyond its entry; a nil m holds none.
func (m *extensionsMetadata) cost() int64 {
	if m == nil {
		return 0
	}
	return int64(unsafe.Sizeof(*m)) + int64(len(m.common)) + m.transcript.cost()
}

// blobGroup is one distinct blob a hydration batch cuts: its cache key, its
// resident entry when cached, and the span of its requests in batch order.
type blobGroup struct {
	key        blobCacheKey
	entry      *blobCacheEntry
	start, end int
}

// getBatch sets the resident entry of every cached group and reports hits.
func (c *HydrationBlobCache) getBatch(groups []blobGroup) int {
	if c == nil || len(groups) == 0 {
		return 0
	}
	hitCount, missCount := 0, 0
	for i := range groups {
		key := groups[i].key
		if !key.cacheable() {
			continue
		}
		shard := c.shardFor(key)
		shard.mu.Lock()
		if e, ok := shard.entries[key]; ok {
			shard.moveToFront(e)
			groups[i].entry = e
			hitCount++
		} else {
			missCount++
		}
		shard.mu.Unlock()
	}
	if hitCount > 0 {
		c.lookups.Add(hitCount, "hit")
	}
	if missCount > 0 {
		c.lookups.Add(missCount, "miss")
	}
	return hitCount
}

// resident returns the cached entry for key without counting a lookup, or nil.
func (c *HydrationBlobCache) resident(key blobCacheKey) *blobCacheEntry {
	if c == nil || !key.cacheable() {
		return nil
	}
	shard := c.shardFor(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	e := shard.entries[key]
	if e != nil {
		shard.moveToFront(e)
	}
	return e
}

// get returns the cached entry for key, counting the lookup, or nil when key
// is not resident or not cacheable.
func (c *HydrationBlobCache) get(key blobCacheKey) *blobCacheEntry {
	if c == nil || !key.cacheable() {
		return nil
	}
	e := c.resident(key)
	if e != nil {
		c.lookups.Add(1, "hit")
	} else {
		c.lookups.Add(1, "miss")
	}
	return e
}

// derivativeDigestMarker separates a content-addressed object key's
// Organization prefix from the hex SHA-256 of its bytes, as Blobs.Put names
// every object it stores.
const derivativeDigestMarker = "/sha256/"

// derivativeDigest returns the SHA-256 a content-addressed object key names,
// or false for any other key.
func derivativeDigest(objectKey string) (string, bool) {
	i := strings.LastIndex(objectKey, derivativeDigestMarker)
	if i <= 0 {
		return "", false
	}
	digest := objectKey[i+len(derivativeDigestMarker):]
	if len(digest) != sha256.Size*2 {
		return "", false
	}
	for _, c := range digest {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return "", false
		}
	}
	return digest, true
}

// derivativeShare is the default inverse of the largest share of the cache's
// byte budget derivative objects may hold together, so image searches never
// flush more than that share of the canonical text hydration reads. A
// derivative admitted over the share evicts the least recently used ones.
const derivativeShare = DefaultHydrationBlobCacheDerivativeShare

// ReadDerivative returns the bytes of the immutable derivative object
// objectKey names, such as a thumbnail, calling read on a miss. A
// content-addressed key ("<prefix>/sha256/<hex digest>") is cached, and
// concurrent misses of it share one read, but only once its bytes hash to
// that digest: other bytes are returned uncached, and any other key is read
// every time. The key's prefix binds it to one Organization, so a cached
// object answers only callers that hydrated that exact key. Derivatives hold
// at most 1/derivativeShare of the cache's byte budget (configurable through
// NewHydrationBlobCacheWithDerivativeShare), never share entries with
// canonical text, and are not counted as hydration lookups. The caller owns
// the returned bytes. A nil cache always calls read.
func (c *HydrationBlobCache) ReadDerivative(ctx context.Context, objectKey string, read func(context.Context) ([]byte, error)) ([]byte, error) {
	digest, ok := derivativeDigest(objectKey)
	if c == nil || !ok {
		return read(ctx)
	}
	key := blobCacheKey{key: objectKey, sha256: digest, derivative: true}
	if e := c.resident(key); e != nil {
		return []byte(e.text), nil
	}
	e, err := c.flights.do(ctx, key, func(ctx context.Context) (*blobCacheEntry, error) {
		// An earlier flight may have admitted the object since this miss.
		if e := c.resident(key); e != nil {
			return e, nil
		}
		data, err := read(ctx)
		if err != nil {
			return nil, err
		}
		e := &blobCacheEntry{key: key, text: string(data)}
		if Hash(data) == digest {
			e = c.put(e)
		}
		return e, nil
	})
	if err != nil {
		return nil, err
	}
	return []byte(e.text), nil
}

// put admits a new, unshared entry and returns the resident entry for its
// key: e, or the one already cached. An entry over the budget stays transient.
func (c *HydrationBlobCache) put(e *blobCacheEntry) *blobCacheEntry {
	if c == nil || !e.key.cacheable() {
		return e
	}
	e.bytes = blobEntryCost(e.key, e.text, e.index.Load()) + e.metadata.cost()
	shard := c.shardFor(e.key)
	if e.bytes > shard.budget {
		return e
	}
	shard.mu.Lock()
	if existing, ok := shard.entries[e.key]; ok {
		shard.moveToFront(existing)
		shard.mu.Unlock()
		return existing
	}
	evicted := 0
	if e.key.derivative {
		if e.bytes > shard.derivativeBudget() {
			shard.mu.Unlock()
			return e
		}
		evicted = shard.evictDerivativesLocked(e.bytes)
	}
	evicted += shard.evictLocked(e.bytes)
	shard.entries[e.key] = e
	shard.pushFront(e)
	shard.usedBytes += e.bytes
	if e.key.derivative {
		shard.derivativeBytes += e.bytes
	}
	shard.mu.Unlock()
	if evicted > 0 {
		c.evictions.Add(evicted)
	}
	return e
}

func (s *blobCacheShard) derivativeBudget() int64 {
	return s.budget / int64(s.derivativeShare)
}

// runeIndex returns the code point index of e's valid text, building it on
// first use. A resident entry is charged for the index, which may evict
// least recently used entries, e included, to stay within the budget.
func (c *HydrationBlobCache) runeIndex(e *blobCacheEntry) textIndex {
	if e.ascii {
		return textIndex{text: e.text, runes: len(e.text)}
	}
	if ix := e.index.Load(); ix != nil {
		return *ix
	}
	ix := newTextIndex(e.text)
	if !e.index.CompareAndSwap(nil, ix) {
		return *e.index.Load()
	}
	if c == nil {
		return *ix
	}
	shard := c.shardFor(e.key)
	evicted := 0
	shard.mu.Lock()
	if shard.entries[e.key] == e {
		cost := blobEntryCost(e.key, e.text, ix) + e.metadata.cost()
		shard.usedBytes += cost - e.bytes
		if e.key.derivative {
			shard.derivativeBytes += cost - e.bytes
		}
		e.bytes = cost
		evicted = shard.evictLocked(0)
	}
	shard.mu.Unlock()
	if evicted > 0 {
		c.evictions.Add(evicted)
	}
	return *ix
}

// evictLocked evicts least recently used entries until incoming more bytes
// fit the shard's budget, and returns how many it evicted.
func (s *blobCacheShard) evictLocked(incoming int64) int {
	evicted := 0
	for s.usedBytes+incoming > s.budget && s.tail != nil {
		s.removeLocked(s.tail)
		evicted++
	}
	return evicted
}

// evictDerivativesLocked evicts least recently used derivative entries until
// incoming more derivative bytes fit their share, and returns how many it
// evicted.
func (s *blobCacheShard) evictDerivativesLocked(incoming int64) int {
	evicted := 0
	for s.derivativeBytes+incoming > s.derivativeBudget() && s.dtail != nil {
		s.removeLocked(s.dtail)
		evicted++
	}
	return evicted
}

// removeLocked drops a resident entry and releases its bytes.
func (s *blobCacheShard) removeLocked(victim *blobCacheEntry) {
	s.unlink(victim)
	delete(s.entries, victim.key)
	s.usedBytes -= victim.bytes
	if victim.key.derivative {
		s.derivativeBytes -= victim.bytes
	}
}

func (s *blobCacheShard) moveToFront(e *blobCacheEntry) {
	if s.head == e {
		return
	}
	s.unlink(e)
	s.pushFront(e)
}

func (s *blobCacheShard) pushFront(e *blobCacheEntry) {
	e.prev = nil
	e.next = s.head
	if s.head != nil {
		s.head.prev = e
	} else {
		s.tail = e
	}
	s.head = e
	if e.key.derivative {
		e.dprev = nil
		e.dnext = s.dhead
		if s.dhead != nil {
			s.dhead.dprev = e
		} else {
			s.dtail = e
		}
		s.dhead = e
	}
}

func (s *blobCacheShard) unlink(e *blobCacheEntry) {
	if e.prev != nil {
		e.prev.next = e.next
	} else {
		s.head = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		s.tail = e.prev
	}
	e.prev = nil
	e.next = nil
	if e.key.derivative {
		if e.dprev != nil {
			e.dprev.dnext = e.dnext
		} else {
			s.dhead = e.dnext
		}
		if e.dnext != nil {
			e.dnext.dprev = e.dprev
		} else {
			s.dtail = e.dprev
		}
		e.dprev = nil
		e.dnext = nil
	}
}
