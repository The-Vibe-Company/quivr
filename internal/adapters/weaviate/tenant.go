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

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"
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

// generationShardCount is the virtual sub-tenant count of a generation: what
// it records for a tenant-backed collection, 1 for shared collections, which
// never split. Every generation built before shard counts returns 1.
func generationShardCount(g content.Generation) int {
	if g.Collection != InitialCollection {
		return 1
	}
	return g.ShardCount()
}

// versionShard places a Version, with its item anchor, passages and vectors,
// in one sub-tenant. Version is the grouping key of item search, so a group
// never spans sub-tenants, and every write path carries the Version id.
func versionShard(versionID string, shardCount int) int {
	return recordShardIndex(versionID, shardCount)
}

// shardContext routes ctx to sub-tenant shard of a generation with
// shardCount sub-tenants; with at most one it is exactly tenantContext.
func shardContext(ctx context.Context, collection, org, corpusID, generationID string, shardCount, shard int) (context.Context, error) {
	if shardCount <= 1 || collection != InitialCollection {
		return tenantContext(ctx, collection, org, corpusID, generationID)
	}
	if org == "" || corpusID == "" || generationID == "" {
		return nil, errors.New("incomplete projection tenant route")
	}
	if shard < 0 || shard >= shardCount {
		return nil, fmt.Errorf("projection shard %d outside [0, %d)", shard, shardCount)
	}
	return context.WithValue(ctx, tenantKey{}, shardTenantName(org, corpusID, generationID, shardCount, shard)), nil
}

// versionContext routes ctx to the sub-tenant holding one Version.
func versionContext(ctx context.Context, g content.Generation, org, corpusID, versionID string) (context.Context, error) {
	n := generationShardCount(g)
	if n <= 1 {
		return tenantContext(ctx, g.Collection, org, corpusID, g.ID)
	}
	if versionID == "" {
		return nil, errors.New("sharded projection write without a version")
	}
	return shardContext(ctx, g.Collection, org, corpusID, g.ID, n, versionShard(versionID, n))
}

// partitionByShard splits items into shardCount groups by the Version each
// belongs to, keeping input order within a group.
func partitionByShard[T any](items []T, shardCount int, versionOf func(T) string) [][]T {
	groups := make([][]T, shardCount)
	for _, item := range items {
		i := versionShard(versionOf(item), shardCount)
		groups[i] = append(groups[i], item)
	}
	return groups
}

// forEachRouteShard runs fn with ctx routed to each tenant of a route's
// generation. An unsharded route runs fn once, inline. Sub-tenants run at
// most maxTenantSearches at a time; the first error in shard order wins,
// and the first error cancels the others.
func forEachRouteShard(ctx context.Context, org string, route retrieval.Route, fn func(context.Context) error) error {
	g := route.Generation
	n := generationShardCount(g)
	if n <= 1 {
		tctx, err := tenantContext(ctx, g.Collection, org, route.CorpusID, g.ID)
		if err != nil {
			return err
		}
		return fn(tctx)
	}
	errs := make([]error, n)
	group, gctx := errgroup.WithContext(ctx)
	group.SetLimit(maxTenantSearches)
	for shard := range n {
		if gctx.Err() != nil {
			break
		}
		goRecover(gctx, group, "route_shard", func() error {
			sctx, err := shardContext(gctx, g.Collection, org, route.CorpusID, g.ID, n, shard)
			if err == nil {
				err = fn(sctx)
			}
			errs[shard] = err
			return err
		})
	}
	waitErr := group.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, err := range errs {
		if err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
	}
	return waitErr
}

// shardFanout marks a context whose reads span every sub-tenant of one
// sharded generation. Search ranks such a generation once, as one tenant:
// searchRowFields sends each read to the sub-tenants and merges the rows, so
// every window, refill and fusion sees the rows one tenant would return.
type shardFanout struct {
	org, corpusID, generationID string
	count                       int
}

type shardFanoutKey struct{}

// withShardFanout routes ctx to all sub-tenants of a sharded generation. The
// tenant it carries is the generation's legacy tenant, which never holds a
// sharded generation's objects: queries keep their tenant form (no route
// filters), and a read that bypassed the fan-out could not see data.
func withShardFanout(ctx context.Context, g content.Generation, org, corpusID string) (context.Context, error) {
	n := generationShardCount(g)
	tctx, err := tenantContext(ctx, g.Collection, org, corpusID, g.ID)
	if err != nil || n <= 1 {
		return tctx, err
	}
	return context.WithValue(tctx, shardFanoutKey{}, &shardFanout{org: org, corpusID: corpusID, generationID: g.ID, count: n}), nil
}

func shardFanoutFrom(ctx context.Context) *shardFanout {
	fan, _ := ctx.Value(shardFanoutKey{}).(*shardFanout)
	return fan
}

// errUnshardedRead reports a read that would have reached one tenant of a
// sharded generation; it guards against a path missing the fan-out.
var errUnshardedRead = errors.New("projection read bypassed sub-tenant fan-out")

// context routes ctx to one sub-tenant, without the fan-out.
func (f *shardFanout) context(ctx context.Context, shard int) context.Context {
	sctx := context.WithValue(ctx, shardFanoutKey{}, (*shardFanout)(nil))
	sctx, _ = shardContext(sctx, InitialCollection, f.org, f.corpusID, f.generationID, f.count, shard)
	return sctx
}

// shards lists the sub-tenants a read with where can match, in shard order:
// a Version lives in one sub-tenant, so a conjunct pinning Versions limits
// the read to theirs; otherwise every sub-tenant.
func (f *shardFanout) shards(where filter) []int {
	var out []int
	if versions, ok := pinnedVersions(where); ok {
		seen := make([]bool, f.count)
		for _, v := range versions {
			seen[versionShard(v, f.count)] = true
		}
		for i, hit := range seen {
			if hit {
				out = append(out, i)
			}
		}
		return out
	}
	out = make([]int, f.count)
	for i := range out {
		out[i] = i
	}
	return out
}

// pinnedVersions returns the Versions of the first versionId EQUAL or
// CONTAINS_ANY conjunct of where. Only conjunctions are searched: a pin under
// OR or NOT does not bound the rows.
func pinnedVersions(where filter) ([]string, bool) {
	switch where.operator {
	case pb.Filters_OPERATOR_AND:
		for _, child := range where.children {
			if versions, ok := pinnedVersions(child); ok {
				return versions, true
			}
		}
	case pb.Filters_OPERATOR_EQUAL:
		if v, ok := where.value.(string); ok && where.field == "versionId" {
			return []string{v}, true
		}
	case pb.Filters_OPERATOR_CONTAINS_ANY:
		if vs, ok := where.value.([]string); ok && where.field == "versionId" {
			return vs, true
		}
	}
	return nil, false
}

type shardSlotsKey struct{}

// withShardSlots gives a search one budget of maxTenantSearches sub-tenant
// reads in flight, shared by its routes, legs and concurrent reads. Only
// leaf reads take a slot, so nested fan-outs cannot deadlock.
func withShardSlots(ctx context.Context) context.Context {
	if _, ok := ctx.Value(shardSlotsKey{}).(*semaphore.Weighted); ok {
		return ctx
	}
	return context.WithValue(ctx, shardSlotsKey{}, semaphore.NewWeighted(maxTenantSearches))
}

// acquireShardSlot takes a slot of the search's sub-tenant budget, if it has
// one, and returns its release.
func acquireShardSlot(ctx context.Context) (func(), error) {
	slots, _ := ctx.Value(shardSlotsKey{}).(*semaphore.Weighted)
	if slots == nil {
		return func() {}, nil
	}
	if err := slots.Acquire(ctx, 1); err != nil {
		return nil, err
	}
	return func() { slots.Release(1) }, nil
}

// generationShardMemoCap bounds the remembered shard counts. A count never
// changes for a generation, so a full memo is simply cleared.
const generationShardMemoCap = 4096

type generationShardMemo struct {
	mu     sync.RWMutex
	counts map[string]int
}

func (m *generationShardMemo) get(generationID string) (int, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	n, ok := m.counts[generationID]
	return n, ok
}

func (m *generationShardMemo) put(generationID string, n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.counts == nil || len(m.counts) >= generationShardMemoCap {
		m.counts = make(map[string]int, 64)
	}
	m.counts[generationID] = n
}

// shardsByID resolves the sub-tenant count of a generation named only by id,
// as lifecycle calls name it, and remembers it: a committed generation keeps
// its count for life. Without a resolver every generation is one tenant, as
// before shard counts.
func (s *Store) shardsByID(ctx context.Context, collection, generationID string) (int, error) {
	if collection != InitialCollection || s.GenerationShards == nil {
		return 1, nil
	}
	if n, ok := s.shardMemo.get(generationID); ok {
		return n, nil
	}
	n, err := s.resolveShards(ctx, collection, generationID)
	if err == nil {
		s.shardMemo.put(generationID, n)
	}
	return n, err
}

// resolveShards asks the resolver without the memo. Provisioning uses it: it
// can read a generation its caller has not committed yet, which a rolled
// back and retried creation may record differently.
func (s *Store) resolveShards(ctx context.Context, collection, generationID string) (int, error) {
	if collection != InitialCollection || s.GenerationShards == nil {
		return 1, nil
	}
	n, err := s.GenerationShards(ctx, generationID)
	if err != nil {
		return 0, err
	}
	if n < 0 || n > content.MaxShardCount {
		return 0, fmt.Errorf("generation shard count %d outside [0, %d]", n, content.MaxShardCount)
	}
	return max(n, 1), nil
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

// generationTenants lists the tenants of a generation named by id: its one
// tenant, or every sub-tenant in shard order.
func (s *Store) generationTenants(ctx context.Context, collection, org, corpusID, generationID string, resolve func(context.Context, string, string) (int, error)) ([]string, error) {
	if _, err := tenantContext(ctx, collection, org, corpusID, generationID); err != nil {
		return nil, err
	}
	n, err := resolve(ctx, collection, generationID)
	if err != nil {
		return nil, err
	}
	return allShardTenantNames(org, corpusID, generationID, n), nil
}

func tenantSpecs(names []string, state string) []tenantSpec {
	specs := make([]tenantSpec, len(names))
	for i, name := range names {
		specs[i] = tenantSpec{Name: name, ActivityStatus: state}
	}
	return specs
}

// EnsureGeneration explicitly provisions the shard before its route can serve.
// A sharded generation provisions all its sub-tenants in one request.
func (s *Store) EnsureGeneration(ctx context.Context, collection, org, corpusID, generationID string) error {
	if collection != InitialCollection {
		return nil
	}
	names, err := s.generationTenants(ctx, collection, org, corpusID, generationID, s.resolveShards)
	if err != nil {
		return err
	}
	_, err = s.call(ctx, "POST", tenantsPath(collection), tenantSpecs(names, "ACTIVE"), nil)
	return err
}

// SetGenerationActive changes the temperature of a routed generation, all of
// its sub-tenants together.
func (s *Store) SetGenerationActive(ctx context.Context, collection, org, corpusID, generationID string, active bool) error {
	if collection != InitialCollection {
		return nil
	}
	names, err := s.generationTenants(ctx, collection, org, corpusID, generationID, s.shardsByID)
	if err != nil {
		return err
	}
	state := "INACTIVE"
	if active {
		state = "ACTIVE"
	}
	status, err := s.call(ctx, "PUT", tenantsPath(collection), tenantSpecs(names, state), nil)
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
