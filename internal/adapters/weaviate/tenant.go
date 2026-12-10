package weaviate

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
)

const InitialCollection = "QuivrTextV5"

// tenantNameCacheCap bounds the tenant-name memo. A process routes a small,
// slowly changing set of (org, corpus, generation[, shard]) tuples, so a few
// thousand entries keep the hot path allocation-free while memory stays fixed.
const tenantNameCacheCap = 4096

// tenantFrameStack is the framed-tuple size hashed without a heap buffer.
const tenantFrameStack = 256

// tenantShardTag separates sharded tenant tuples from legacy ones. The legacy
// tuple is exactly three length-framed values; a sharded tuple appends more
// frames, so the two encodings can never produce the same hashed bytes.
const tenantShardTag = "shard"

type tenantCacheKey struct {
	org, corpusID, generationID string
	shardCount, shardIndex      int
}

type tenantNameCache struct {
	mu      sync.RWMutex
	names   map[tenantCacheKey]string
	resets  atomic.Uint64
	entries atomic.Int64
}

var tenantNames = &tenantNameCache{names: make(map[tenantCacheKey]string, tenantNameCacheCap)}

func (c *tenantNameCache) get(key tenantCacheKey) (string, bool) {
	c.mu.RLock()
	name, ok := c.names[key]
	c.mu.RUnlock()
	return name, ok
}

func (c *tenantNameCache) put(key tenantCacheKey, name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.names[key]; ok {
		return
	}
	if len(c.names) >= tenantNameCacheCap {
		// Reset instead of tracking recency: names are pure functions of the
		// key, so a cold cache only costs one hash per tuple.
		clear(c.names)
		c.resets.Add(1)
	}
	c.names[key] = name
	c.entries.Store(int64(len(c.names)))
}

// tenantName returns the Weaviate tenant of one projection generation.
func tenantName(org, corpusID, generationID string) string {
	return cachedTenantName(tenantCacheKey{org: org, corpusID: corpusID, generationID: generationID})
}

func cachedTenantName(key tenantCacheKey) string {
	if name, ok := tenantNames.get(key); ok {
		return name
	}
	name := hashTenantTuple(key)
	tenantNames.put(key, name)
	return name
}

// hashTenantTuple length-frames the tuple so boundaries and original bytes are
// preserved, and keeps all 256 digest bits within Weaviate's 64-character
// tenant name limit. Sharded keys append a tag, the shard count and the shard
// index as further frames.
func hashTenantTuple(key tenantCacheKey) string {
	var stack [tenantFrameStack]byte
	size := 3*binary.MaxVarintLen64 + len(key.org) + len(key.corpusID) + len(key.generationID)
	if key.shardCount > 1 {
		size += 3*binary.MaxVarintLen64 + len(tenantShardTag)
	}
	tuple := stack[:0]
	if size > len(stack) {
		tuple = make([]byte, 0, size)
	}
	tuple = appendTenantFrame(tuple, key.org)
	tuple = appendTenantFrame(tuple, key.corpusID)
	tuple = appendTenantFrame(tuple, key.generationID)
	if key.shardCount > 1 {
		tuple = appendTenantFrame(tuple, tenantShardTag)
		tuple = binary.AppendUvarint(tuple, uint64(key.shardCount))
		tuple = binary.AppendUvarint(tuple, uint64(key.shardIndex))
	}
	sum := sha256.Sum256(tuple)
	var name [2 * sha256.Size]byte
	hex.Encode(name[:], sum[:])
	return string(name[:])
}

func appendTenantFrame(tuple []byte, value string) []byte {
	tuple = binary.AppendUvarint(tuple, uint64(len(value)))
	return append(tuple, value...)
}

// recordShardIndex places a record in one of shardCount virtual sub-tenants
// with FNV-1a 64. The placement is stable across processes and releases.
func recordShardIndex(recordID string, shardCount int) int {
	if shardCount <= 1 {
		return 0
	}
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	hash := uint64(offset64)
	for i := 0; i < len(recordID); i++ {
		hash ^= uint64(recordID[i])
		hash *= prime64
	}
	return int(hash % uint64(shardCount))
}

// shardTenantName returns the tenant of one virtual sub-tenant. With at most
// one shard it is exactly the legacy tenantName, so unsharded corpora keep
// their existing tenants. shardIndex must lie in [0, shardCount).
func shardTenantName(org, corpusID, generationID string, shardCount, shardIndex int) string {
	if shardCount <= 1 {
		return tenantName(org, corpusID, generationID)
	}
	if shardIndex < 0 || shardIndex >= shardCount {
		panic(fmt.Sprintf("weaviate: shard index %d outside [0, %d)", shardIndex, shardCount))
	}
	return cachedTenantName(tenantCacheKey{
		org: org, corpusID: corpusID, generationID: generationID,
		shardCount: shardCount, shardIndex: shardIndex,
	})
}

// allShardTenantNames lists every sub-tenant of a generation in shard order.
func allShardTenantNames(org, corpusID, generationID string, shardCount int) []string {
	if shardCount <= 1 {
		return []string{tenantName(org, corpusID, generationID)}
	}
	names := make([]string, shardCount)
	for i := range names {
		names[i] = shardTenantName(org, corpusID, generationID, shardCount, i)
	}
	return names
}

// perShardLimit is the candidate count requested from each sub-tenant before
// a global merge: three times an even share, at least 16, never more than the
// global limit.
func perShardLimit(globalLimit, shardCount int) int {
	if globalLimit <= 0 {
		return 0
	}
	if shardCount <= 1 {
		return globalLimit
	}
	share := globalLimit/shardCount + min(globalLimit%shardCount, 1)
	if share > globalLimit/3 {
		return globalLimit
	}
	return min(max(16, share*3), globalLimit)
}

type tenantKey struct{}

func tenantContext(ctx context.Context, collection, org, corpusID, generationID string) (context.Context, error) {
	if collection != InitialCollection {
		return ctx, nil
	}
	if org == "" || corpusID == "" || generationID == "" {
		return nil, errors.New("incomplete projection tenant route")
	}
	return context.WithValue(ctx, tenantKey{}, tenantName(org, corpusID, generationID)), nil
}

func tenantFrom(ctx context.Context) string {
	tenant, _ := ctx.Value(tenantKey{}).(string)
	return tenant
}

func tenantPath(ctx context.Context, path string) string {
	if tenant := tenantFrom(ctx); tenant != "" {
		separator := "?"
		if strings.Contains(path, "?") {
			separator = "&"
		}
		return path + separator + "tenant=" + tenant
	}
	return path
}

func tenantArgument(ctx context.Context) string {
	if tenant := tenantFrom(ctx); tenant != "" {
		return "tenant:" + quote(tenant) + ","
	}
	return ""
}

type tenantSpec struct {
	Name           string `json:"name"`
	ActivityStatus string `json:"activityStatus"`
}

func tenantsPath(collection string) string {
	return "/v1/schema/" + collection + "/tenants"
}

// EnsureGeneration explicitly provisions the shard before its route can serve.
func (s *Store) EnsureGeneration(ctx context.Context, collection, org, corpusID, generationID string) error {
	if collection != InitialCollection {
		return nil
	}
	ctx, err := tenantContext(ctx, collection, org, corpusID, generationID)
	if err != nil {
		return err
	}
	_, err = s.call(ctx, "POST", tenantsPath(collection), []tenantSpec{{Name: tenantFrom(ctx), ActivityStatus: "ACTIVE"}}, nil)
	return err
}

// SetGenerationActive changes the temperature of a routed generation.
func (s *Store) SetGenerationActive(ctx context.Context, collection, org, corpusID, generationID string, active bool) error {
	if collection != InitialCollection {
		return nil
	}
	ctx, err := tenantContext(ctx, collection, org, corpusID, generationID)
	if err != nil {
		return err
	}
	state := "INACTIVE"
	if active {
		state = "ACTIVE"
	}
	status, err := s.call(ctx, "PUT", tenantsPath(collection), []tenantSpec{{Name: tenantFrom(ctx), ActivityStatus: state}}, nil)
	if err != nil && status != 0 {
		return fmt.Errorf("tenant activity update HTTP %d: %w", status, err)
	}
	return err
}

func (s *Store) tenantExists(ctx context.Context, collection string) (bool, error) {
	status, err := s.call(ctx, "HEAD", tenantsPath(collection)+"/"+tenantFrom(ctx), nil, nil)
	if status == http.StatusNotFound {
		return false, nil
	}
	return err == nil, err
}
