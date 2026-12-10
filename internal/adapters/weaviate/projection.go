// Package weaviate adapts the pinned local engine; its physical schema stays private.
package weaviate

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/keywords"
	"github.com/The-Vibe-Company/quivr/internal/lifecycle"
	"github.com/The-Vibe-Company/quivr/internal/outbound"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
)

var className = regexp.MustCompile(`^[A-Z][A-Za-z0-9_]*$`)

type Store struct {
	grpc       pb.WeaviateClient
	Endpoint   string
	Client     *http.Client
	apiKey     string
	Visibility visibility.Resolver
	Modalities content.CorpusModalityResolver
	// PurgeTimeout bounds each purge selection/delete request independently of search.
	PurgeTimeout time.Duration
	purgeBatch   atomic.Int64
	purgeLimit   atomic.Int64
	// LegacySpace is the built-in space, whose named vector keeps the name it
	// had before named spaces (legacyVector), so generations built before and
	// after them stay searchable in one query.
	LegacySpace string
	// DefaultIndex configures the legacy named vector created and reconciled
	// during Bootstrap. Nil preserves the bare adapter's historical settings.
	DefaultIndex *content.VectorIndex
	// RuntimeIndex supplies deployment-wide query settings by space key. Set
	// before use. A new process reconciles each collection and vector on demand.
	RuntimeIndex func(space string) content.VectorIndex
	// LockVectorSchema serializes class schema updates across processes.
	LockVectorSchema func(context.Context, string) (func(), error)
	// GenerationShards resolves the virtual sub-tenant count a tenant-backed
	// generation records (content.Generation.ShardCount) for lifecycle calls
	// that name a generation only by id: provisioning, activity, purges. Nil
	// keeps every such generation in its single legacy tenant. Calls that
	// receive the generation read its count directly.
	GenerationShards func(ctx context.Context, generationID string) (int, error)
	shardMemo        generationShardMemo
	// vectors remembers the named vectors known to exist, by collection.
	vectors               *sync.Map
	vectorSchema          *semaphore.Weighted
	pathseerSupported     atomic.Bool
	rq1CenteringSupported atomic.Bool
	metadataMu            sync.Mutex
	metadataProperties    map[string]bool
	displaySchemaProbe    map[string]time.Time
	schemaSync            map[string]*semaphore.Weighted
	metrics               atomic.Pointer[telemetry.DependencyMetrics]

	catalogSchemaExpiry atomic.Pointer[time.Time]
	// bulkWrites admits bulk-class gRPC batch writes; nil admits all.
	bulkWrites *semaphore.Weighted
	// publishes coalesces bulk-class Publish calls; nil publishes each alone.
	publishes *publishCoalescer
	// embeddings coalesces bulk-class PublishEmbeddings calls; nil publishes
	// each alone.
	embeddings *embeddingCoalescer
}

// legacyVector is the named vector of the built-in space and of every
// generation built before named spaces.
const legacyVector = "semantic_text_v1"

const (
	filterAcorn    = "acorn"
	filterPathseer = "pathseer"
)

// lexicalProperty holds an ingestion plugin's keyword-search text.
const lexicalProperty = "lexicalText"

// VectorName is the named vector a generation stores a space's vectors
// under: legacyVector for a generation built before named spaces; for a
// space the generation records an index setting for, a name derived from the
// space key and the recorded settings. Retain the historical rescore limit in
// this hash for existing graphs. Runtime settings never enter the hash. A
// crop-tier space also hashes its crop quantization (see cropVectorName).
// Otherwise use legacyVector for the built-in space or hash the space key alone.
func (s *Store) VectorName(g content.Generation, space string) string {
	if !g.SpacesProjected {
		return legacyVector
	}
	if index := spaceIndex(g, space); index != nil {
		key := "quivr/named-vector/v2\x00" + space + "\x00" + index.Quantization + "\x00" + strconv.Itoa(index.RescoreLimit)
		if crop := cropIndex(g, space); crop != nil {
			// A crop-tier primary graph never shares a name with a graph
			// that holds crops, and its name determines its crop vector's.
			key += "\x00crop\x00" + crop.Quantization
		}
		return "s_" + content.Hash([]byte(key))[:24]
	}
	if space == s.LegacySpace {
		return legacyVector
	}
	return "s_" + content.Hash([]byte("quivr/named-vector/v1\x00" + space))[:24]
}

// spaceIndex is the index setting g records for space, nil when none.
func spaceIndex(g content.Generation, space string) *content.VectorIndex {
	for _, sp := range g.Spaces {
		if sp.ID == space {
			return sp.Index
		}
	}
	return nil
}

// distance maps a registry metric to the Weaviate distance.
func distance(metric string) string {
	switch metric {
	case "dot":
		return "dot"
	case "l2":
		return "l2-squared"
	}
	return "cosine"
}

// defaultFlatSearchCutoff is the filtered match count below which a new graph
// scans the matches instead of walking HNSW, unless the index records one.
const defaultFlatSearchCutoff = 40000

// vectorConfig declares an HNSW named vector stored as index says; a nil
// index (a space recorded before index settings) gets the default. "none"
// also opts out of a quantization the database applies by default. RQ-4
// graphs are created centered, and so are RQ-1 graphs when centerRQ1 is true
// (Weaviate 1.41 or later). Graphs already created keep their format.
func vectorConfig(metric string, index *content.VectorIndex, filterStrategy string, centerRQ1 bool) map[string]any {
	config := map[string]any{
		"distance": distance(metric), "filterStrategy": filterStrategy, "flatSearchCutoff": defaultFlatSearchCutoff,
	}
	if index != nil {
		applyHNSWQuerySettings(config, index)
		applyHNSWBuildSettings(config, index)
	}
	if bits, limit := rqConfig(index); bits != 0 {
		rq := map[string]any{"enabled": true, "bits": bits, "rescoreLimit": limit}
		if bits == 4 || (bits == 1 && centerRQ1) {
			rq["centering"] = true
		}
		config["rq"] = rq
	} else if index.Quantization == content.QuantizationNone {
		config["skipDefaultQuantization"] = true
	}
	return map[string]any{"vectorizer": map[string]any{"none": nil}, "vectorIndexType": "hnsw", "vectorIndexConfig": config}
}

// applyHNSWBuildSettings sets the graph build and memory settings an index
// records. They apply when the graph is created; zero keeps the default.
func applyHNSWBuildSettings(config map[string]any, index *content.VectorIndex) {
	if index.MaxConnections > 0 {
		config["maxConnections"] = index.MaxConnections
	}
	if index.EFConstruction > 0 {
		config["efConstruction"] = index.EFConstruction
	}
	if index.FlatSearchCutoff > 0 {
		config["flatSearchCutoff"] = index.FlatSearchCutoff
	}
	if index.VectorCacheMaxObjects > 0 {
		config["vectorCacheMaxObjects"] = index.VectorCacheMaxObjects
	}
}

func rqConfig(index *content.VectorIndex) (bits, limit int) {
	if index == nil {
		return 8, 0
	}
	switch index.Quantization {
	case content.QuantizationRQ8:
		return 8, index.RescoreLimit
	case content.QuantizationRQ4:
		return 4, index.RescoreLimit
	case content.QuantizationRQ1:
		if index.RescoreLimit == 0 {
			return 1, 512 // Preserve the historical effective RQ-1 limit.
		}
		return 1, index.RescoreLimit
	}
	return 0, 0
}

// rqSetting locates the mutable limit on an index with the expected RQ format.
func rqSetting(raw any, index *content.VectorIndex) (map[string]any, int, bool) {
	bits, limit := rqConfig(index)
	config := hnswQueryConfig(raw)
	rq, _ := config["rq"].(map[string]any)
	if bits == 0 || rq["enabled"] != true || rq["bits"] != float64(bits) || (bits == 4 && rq["centering"] != true) {
		return nil, 0, false
	}
	return rq, limit, true
}

// parseServerVersion parses a Weaviate "major.minor.patch..." version string.
func parseServerVersion(version string) (major, minor int, ok bool) {
	parts := strings.SplitN(version, ".", 3)
	if len(parts) != 3 {
		return 0, 0, false
	}
	major, majorErr := strconv.Atoi(parts[0])
	minor, minorErr := strconv.Atoi(parts[1])
	patch, _, _ := strings.Cut(parts[2], "-")
	patch, _, _ = strings.Cut(patch, "+")
	_, patchErr := strconv.ParseUint(patch, 10, 32)
	if majorErr != nil || minorErr != nil || patchErr != nil || major < 0 || minor < 0 {
		return 0, 0, false
	}
	return major, minor, true
}

func serverVersionAtLeast(major, minor, minMajor, minMinor int) bool {
	return major > minMajor || (major == minMajor && minor >= minMinor)
}

// probeServerCapabilities queries /v1/meta and latches version-gated HNSW
// capabilities: PathSeer (1.40+) and centered RQ-1 (1.41+).
func (s *Store) probeServerCapabilities(ctx context.Context) {
	var meta struct {
		Version string `json:"version"`
	}
	if _, err := s.call(ctx, http.MethodGet, "/v1/meta", nil, &meta); err != nil {
		return
	}
	major, minor, ok := parseServerVersion(meta.Version)
	if !ok {
		return
	}
	if serverVersionAtLeast(major, minor, 1, 40) {
		s.pathseerSupported.Store(true)
	}
	if serverVersionAtLeast(major, minor, 1, 41) {
		s.rq1CenteringSupported.Store(true)
	}
}

// Before 1.40, Weaviate rejects PathSeer during collection creation and updates.
// Use ACORN until the endpoint reports a version that supports PathSeer.
func (s *Store) hnswFilterStrategy(ctx context.Context) string {
	if s.pathseerSupported.Load() {
		return filterPathseer
	}
	s.probeServerCapabilities(ctx)
	if s.pathseerSupported.Load() {
		return filterPathseer
	}
	return filterAcorn
}

// newVectorCapabilities returns the HNSW filter strategy and RQ-1 centering
// capability for creating a vector with index, probing /v1/meta at most once.
func (s *Store) newVectorCapabilities(ctx context.Context, index *content.VectorIndex) (filterStrategy string, centerRQ1 bool) {
	needRQ1 := index != nil && index.Quantization == content.QuantizationRQ1
	if !s.pathseerSupported.Load() || (needRQ1 && !s.rq1CenteringSupported.Load()) {
		s.probeServerCapabilities(ctx)
	}
	if s.pathseerSupported.Load() {
		filterStrategy = filterPathseer
	} else {
		filterStrategy = filterAcorn
	}
	return filterStrategy, s.rq1CenteringSupported.Load()
}

func needsPathseer(config map[string]any, strategy string) bool {
	current := config["filterStrategy"]
	return config != nil && strategy == filterPathseer && (current == nil || current == filterAcorn)
}

// hnswQueryConfig locates the query settings on a named HNSW vector.
func hnswQueryConfig(raw any) map[string]any {
	vector, _ := raw.(map[string]any)
	if vector["vectorIndexType"] != "hnsw" {
		return nil
	}
	config, _ := vector["vectorIndexConfig"].(map[string]any)
	return config
}

type hnswQuerySetting struct {
	key                string
	want, defaultValue int
}

func hnswQuerySettings(index *content.VectorIndex) [4]hnswQuerySetting {
	return [4]hnswQuerySetting{
		{"ef", index.EF, -1},
		{"dynamicEfMin", index.DynamicEFMin, content.DefaultDynamicEFMin},
		{"dynamicEfMax", index.DynamicEFMax, content.DefaultDynamicEFMax},
		{"dynamicEfFactor", index.DynamicEFFactor, content.DefaultDynamicEFFactor},
	}
}

func hnswQuerySettingsMatch(config map[string]any, index *content.VectorIndex) bool {
	for _, option := range hnswQuerySettings(index) {
		got := config[option.key]
		want := option.want
		if want == 0 {
			if got == nil {
				continue
			}
			want = option.defaultValue
		}
		if got != float64(want) {
			return false
		}
	}
	return true
}

func applyHNSWQuerySettings(config map[string]any, index *content.VectorIndex) {
	for _, option := range hnswQuerySettings(index) {
		if option.want == 0 {
			delete(config, option.key)
		} else {
			config[option.key] = option.want
		}
	}
}

func (s *Store) runtimeIndex(sp content.GenerationSpace) (*content.VectorIndex, bool) {
	if s.RuntimeIndex == nil && sp.Index == nil {
		return nil, true
	}
	index := content.VectorIndex{Quantization: content.QuantizationRQ8}
	if sp.Index != nil {
		index = *sp.Index
		if index.InitialRescoreLimit != 0 {
			index.RescoreLimit = index.InitialRescoreLimit
		}
	}
	if s.RuntimeIndex == nil {
		return &index, true
	}
	return withRuntimeSettings(index, s.RuntimeIndex(sp.ID))
}

// withRuntimeSettings applies the deployment's query controls to a recorded
// index, and its rescore limit when both use the same quantization.
func withRuntimeSettings(index, runtime content.VectorIndex) (*content.VectorIndex, bool) {
	index.EF = runtime.EF
	index.DynamicEFMin = runtime.DynamicEFMin
	index.DynamicEFMax = runtime.DynamicEFMax
	index.DynamicEFFactor = runtime.DynamicEFFactor
	sameQuantization := index.Quantization == runtime.Quantization
	if sameQuantization {
		index.RescoreLimit = runtime.RescoreLimit
	}
	// A former generation can still serve after a quantization change.
	// Keep its live rescore limit and use the snapshot only to create a graph.
	return &index, sameQuantization
}

// ensureVectors adds missing spaces and reconciles RQ limits and HNSW
// query settings before caching a generation's named vectors.
func (s *Store) ensureVectors(ctx context.Context, g content.Generation) error {
	spaces := g.Spaces
	if !g.SpacesProjected {
		if s.RuntimeIndex == nil || g.SpaceID == "" {
			return nil
		}
		spaces = []content.GenerationSpace{{ID: g.SpaceID}}
	}
	known := s.vectors
	if known == nil {
		known = &sync.Map{}
	}
	cached := func() bool {
		for _, sp := range spaces {
			if _, ok := known.Load(g.Collection + "/" + s.VectorName(g, sp.ID)); !ok {
				return false
			}
			if crop := cropVectorName(g, sp.ID); crop != "" {
				if _, ok := known.Load(g.Collection + "/" + crop); !ok {
					return false
				}
			}
		}
		return true
	}
	if cached() {
		return nil
	}
	// Parallel tenant queries share named-vector definitions. Serialize
	// cache misses so that one class PUT includes previous additions.
	if s.vectorSchema != nil {
		if err := s.vectorSchema.Acquire(ctx, 1); err != nil {
			return err
		}
		defer s.vectorSchema.Release(1)
		if cached() {
			return nil
		}
	}
	if s.LockVectorSchema != nil {
		release, err := s.LockVectorSchema(ctx, g.Collection)
		if err != nil {
			return err
		}
		defer release()
	}
	var class map[string]any
	if _, err := s.call(ctx, "GET", "/v1/schema/"+g.Collection, nil, &class); err != nil {
		return err
	}
	configs, _ := class["vectorConfig"].(map[string]any)
	if configs == nil {
		configs = map[string]any{}
	}
	var filterStrategy string
	if s.pathseerSupported.Load() {
		filterStrategy = filterPathseer
	}
	centerRQ1 := s.rq1CenteringSupported.Load()
	for _, raw := range configs {
		cfg := hnswQueryConfig(raw)
		if cfg["filterStrategy"] == filterPathseer {
			filterStrategy = filterPathseer
		}
		if rq, _ := cfg["rq"].(map[string]any); rq["enabled"] == true && rq["bits"] == float64(1) && rq["centering"] == true {
			centerRQ1 = true
		}
	}
	probed := false
	probe := func() {
		if probed {
			return
		}
		probed = true
		s.probeServerCapabilities(ctx)
		if s.pathseerSupported.Load() {
			filterStrategy = filterPathseer
		} else if filterStrategy == "" {
			filterStrategy = filterAcorn
		}
		if s.rq1CenteringSupported.Load() {
			centerRQ1 = true
		}
	}
	changed := false
	rescoreSettings := map[string]*content.VectorIndex{}
	querySettings := map[string]*content.VectorIndex{}
	filterUpdates := map[string]bool{}
	type namedVector struct {
		name, metric string
		index        *content.VectorIndex
		tuneRescore  bool
	}
	vectors := make([]namedVector, 0, len(spaces))
	for _, sp := range spaces {
		index, tuneRescore := s.runtimeIndex(sp)
		vectors = append(vectors, namedVector{s.VectorName(g, sp.ID), sp.Metric, index, tuneRescore})
		if crop := cropVectorName(g, sp.ID); crop != "" {
			index, tuneRescore := s.cropRuntimeIndex(sp)
			vectors = append(vectors, namedVector{crop, sp.Metric, index, tuneRescore})
		}
	}
	for _, v := range vectors {
		name, index, tuneRescore := v.name, v.index, v.tuneRescore
		raw, exists := configs[name]
		cfg := hnswQueryConfig(raw)
		if filterStrategy == "" && (!exists || needsPathseer(cfg, filterPathseer)) {
			probe()
		}
		if !exists {
			if !centerRQ1 && index != nil && index.Quantization == content.QuantizationRQ1 {
				probe()
			}
			configs[name] = vectorConfig(v.metric, index, filterStrategy, centerRQ1)
			filterUpdates[name] = true
			changed = true
			if index == nil || index.Quantization != content.QuantizationNone {
				rescoreSettings[name] = index
			}
			if index != nil {
				querySettings[name] = index
			}
		} else {
			rq, limit, rqMatches := rqSetting(raw, index)
			if index != nil && index.Quantization == content.QuantizationRQ4 && !rqMatches {
				return errors.New("projection named vector requires centered RQ-4")
			}
			if rqMatches && tuneRescore {
				rescoreSettings[name] = index
				if rq["rescoreLimit"] != float64(limit) {
					rq["rescoreLimit"] = limit
					changed = true
				}
			}
			if cfg != nil {
				if needsPathseer(cfg, filterStrategy) {
					cfg["filterStrategy"] = filterStrategy
					filterUpdates[name] = true
					changed = true
				}
				if index != nil {
					querySettings[name] = index
				}
				if index != nil && !hnswQuerySettingsMatch(cfg, index) {
					applyHNSWQuerySettings(cfg, index)
					changed = true
				}
			}
		}
	}
	if changed {
		class["vectorConfig"] = configs
		if _, err := s.call(ctx, "PUT", "/v1/schema/"+g.Collection, class, nil); err != nil {
			return err
		}
		class = nil
		if _, err := s.call(ctx, "GET", "/v1/schema/"+g.Collection, nil, &class); err != nil {
			return err
		}
		configs, _ = class["vectorConfig"].(map[string]any)
	}
	for _, v := range vectors {
		name := v.name
		if _, ok := configs[name]; !ok {
			return errors.New("projection named vector missing")
		}
		if filterUpdates[name] && hnswQueryConfig(configs[name])["filterStrategy"] != filterStrategy {
			return errors.New("projection named vector HNSW filter strategy differs")
		}
		if index, check := rescoreSettings[name]; check {
			rq, limit, ok := rqSetting(configs[name], index)
			if !ok || rq["rescoreLimit"] != float64(limit) {
				return errors.New("projection named vector rescore setting differs")
			}
		}
		if index, check := querySettings[name]; check {
			cfg := hnswQueryConfig(configs[name])
			if cfg == nil || !hnswQuerySettingsMatch(cfg, index) {
				return errors.New("projection named vector HNSW query settings differ")
			}
		}
	}
	for _, v := range vectors {
		known.Store(g.Collection+"/"+v.name, true)
	}
	return nil
}

func New(endpoint string, apiKey ...string) *Store {
	return newStore(endpoint, outbound.DefaultTransport(), apiKey)
}

func newStore(endpoint string, transport http.RoundTripper, apiKey []string) *Store {
	store := &Store{Endpoint: strings.TrimRight(endpoint, "/"), vectors: &sync.Map{}, vectorSchema: semaphore.NewWeighted(1), bulkWrites: semaphore.NewWeighted(bulkWriteConcurrency)}
	store.publishes = newPublishCoalescer(store, publishCoalesceDocs, publishCoalesceWait)
	store.embeddings = newEmbeddingCoalescer(store, publishCoalesceDocs, publishCoalesceWait)
	store.Client = &http.Client{Timeout: 4 * time.Second, Transport: telemetry.Transport(store.countRequests(store.authenticate(transport, apiKey)), "weaviate.request")}
	if store.apiKey != "" {
		store.Client.CheckRedirect = outbound.CheckRedirect
	}
	return store
}
func (s *Store) call(ctx context.Context, method, path string, in, out any) (int, error) {
	return s.callLimit(ctx, method, path, in, out, 2<<20)
}

var errResponseLimit = errors.New("projection response exceeds byte limit")

const maxPooledResponseBuf = 512 << 10

var responseBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 4<<10))
	},
}

func (s *Store) callLimit(ctx context.Context, method, path string, in, out any, responseLimit int64) (int, error) {
	body, err := requestBody(in)
	if err != nil {
		return 0, err
	}
	return s.send(ctx, s.controlPlaneClient(method, path), method, path, body, out, responseLimit)
}

// controlPlaneTimeout is the least time a schema or tenant change may take.
// A large multi-node cluster commits such a change through consensus and can
// exceed the read timeout while it does; a request timeout configured above
// this is kept as is.
const controlPlaneTimeout = 30 * time.Second

// controlPlaneClient extends the request timeout of a schema or tenant change
// to controlPlaneTimeout. Reads and an unbounded timeout stay as configured.
func (s *Store) controlPlaneClient(method, path string) *http.Client {
	client := s.Client
	if method == http.MethodGet || method == http.MethodHead || !strings.HasPrefix(path, "/v1/schema") || client.Timeout <= 0 || client.Timeout >= controlPlaneTimeout {
		return client
	}
	extended := *client
	extended.Timeout = controlPlaneTimeout
	return &extended
}

// writeCall sends a write whose deadline grows with its encoded size.
func (s *Store) writeCall(ctx context.Context, method, path string, in, out any) (int, error) {
	body, err := requestBody(in)
	if err != nil {
		return 0, err
	}
	client := s.Client
	if timeout := s.writeTimeout(len(body)); timeout != client.Timeout {
		sized := *client
		sized.Timeout = timeout
		client = &sized
	}
	return s.send(ctx, client, method, path, body, out, 2<<20)
}

func requestBody(in any) ([]byte, error) {
	if in == nil {
		return nil, nil
	}
	return json.Marshal(in)
}

// writeThroughputFloor is the slowest sustained upload, in bytes per second,
// a write deadline allows on top of the request timeout.
const writeThroughputFloor = 1 << 20

// maxWriteTimeout caps a size-scaled write deadline; a request timeout
// configured above it is kept as is.
const maxWriteTimeout = 60 * time.Second

// writeTimeout extends the request timeout by the time size bytes take at
// writeThroughputFloor. A zero request timeout stays unbounded.
func (s *Store) writeTimeout(size int) time.Duration {
	base := s.Client.Timeout
	if base <= 0 || size <= 0 {
		return base
	}
	transfer := time.Duration(size/writeThroughputFloor)*time.Second +
		time.Duration(size%writeThroughputFloor)*time.Second/writeThroughputFloor
	return min(base+transfer, max(base, maxWriteTimeout))
}

func (s *Store) send(ctx context.Context, client *http.Client, method, path string, body []byte, out any, responseLimit int64) (int, error) {
	if shardFanoutFrom(ctx) != nil && !strings.HasPrefix(path, "/v1/schema") && path != "/v1/meta" {
		return 0, errUnshardedRead
	}
	req, err := http.NewRequestWithContext(ctx, method, s.Endpoint+path, bytes.NewReader(body))
	if err != nil {
		return 0, s.safeError(err)
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := client.Do(req)
	if err != nil {
		failure := errors.New("projection request failed")
		if ctx.Err() != nil {
			return 0, errors.Join(failure, ctx.Err())
		}
		// A response accompanying an error means the client refused a redirect.
		if res != nil {
			return 0, failure
		}
		var timeout net.Error
		if errors.As(err, &timeout) && timeout.Timeout() {
			return 0, errors.Join(failure, workqueue.DependencyTimeout)
		}
		var op *net.OpError
		if (errors.As(err, &op) && (op.Op == "dial" || op.Op == "connect" || op.Op == "proxyconnect")) ||
			errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) ||
			errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return 0, errors.Join(failure, workqueue.DependencyUnavailable)
		}
		return 0, failure
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		failure := errors.New("projection request failed")
		switch res.StatusCode {
		case http.StatusTooManyRequests:
			return res.StatusCode, errors.Join(failure, workqueue.ProviderThrottled)
		case http.StatusBadGateway, http.StatusServiceUnavailable:
			return res.StatusCode, errors.Join(failure, workqueue.DependencyUnavailable)
		case http.StatusRequestTimeout, http.StatusGatewayTimeout:
			return res.StatusCode, errors.Join(failure, workqueue.DependencyTimeout)
		}
		return res.StatusCode, failure
	}
	if out != nil {
		buf := responseBufPool.Get().(*bytes.Buffer)
		buf.Reset()
		limited := &io.LimitedReader{R: res.Body, N: responseLimit}
		_, readErr := buf.ReadFrom(limited)
		if readErr != nil {
			err = readErr
		} else {
			err = json.Unmarshal(buf.Bytes(), out)
		}
		if err != nil && limited.N == 0 {
			err = errResponseLimit
		}
		if buf.Cap() <= maxPooledResponseBuf {
			buf.Reset()
			responseBufPool.Put(buf)
		}
	}
	return res.StatusCode, s.safeError(err)
}
func (s *Store) Ready(ctx context.Context) error {
	_, err := s.call(ctx, "GET", "/v1/.well-known/ready", nil, nil)
	return err
}
func (s *Store) Bootstrap(ctx context.Context, collection string) error {
	if !className.MatchString(collection) {
		return errors.New("invalid projection route")
	}
	if s.LockVectorSchema != nil {
		release, err := s.LockVectorSchema(ctx, collection)
		if err != nil {
			return err
		}
		defer release()
	}
	var existing struct {
		VectorConfig map[string]any `json:"vectorConfig"`
		MultiTenancy struct {
			Enabled              bool `json:"enabled"`
			AutoTenantCreation   bool `json:"autoTenantCreation"`
			AutoTenantActivation bool `json:"autoTenantActivation"`
		} `json:"multiTenancyConfig"`
		Properties []struct {
			Name string `json:"name"`
		} `json:"properties"`
	}
	status, err := s.call(ctx, "GET", "/v1/schema/"+collection, nil, &existing)
	if err == nil {
		if collection == InitialCollection && (!existing.MultiTenancy.Enabled || existing.MultiTenancy.AutoTenantCreation || !existing.MultiTenancy.AutoTenantActivation) {
			return errors.New("projection tenant configuration differs")
		}
		present := map[string]bool{}
		for _, p := range existing.Properties {
			present[p.Name] = true
		}
		// A collection created before source routing, named spaces, or lexical
		// plugin metadata gains the missing properties. Older objects lack a
		// value, so their immutable anchors keep their original bytes.
		for _, property := range legacyAnchorProperties() {
			if present[property["name"].(string)] {
				continue
			}
			if _, err = s.call(ctx, "POST", "/v1/schema/"+collection+"/properties", property, nil); err != nil {
				return err
			}
		}
		// Bootstrap owns only the legacy default. Other named vectors require
		// their generation's recorded settings, reconciled by ensureVectors.
		rq, wantRescore, checkRescore := rqSetting(existing.VectorConfig[legacyVector], s.DefaultIndex)
		needRescore := checkRescore && rq["rescoreLimit"] != float64(wantRescore)
		cfg := hnswQueryConfig(existing.VectorConfig[legacyVector])
		existingRQ, _ := cfg["rq"].(map[string]any)
		if s.DefaultIndex != nil && s.DefaultIndex.Quantization == content.QuantizationRQ4 && existingRQ["bits"] == float64(4) && !checkRescore {
			return errors.New("projection legacy vector requires centered RQ-4")
		}
		needQuerySettings := cfg != nil && s.DefaultIndex != nil && !hnswQuerySettingsMatch(cfg, s.DefaultIndex)
		var filterStrategy string
		if needsPathseer(cfg, filterPathseer) {
			filterStrategy = s.hnswFilterStrategy(ctx)
		}
		needFilter := needsPathseer(cfg, filterStrategy)
		if needRescore || needQuerySettings || needFilter {
			var class map[string]any
			if _, err = s.call(ctx, "GET", "/v1/schema/"+collection, nil, &class); err != nil {
				return err
			}
			configs, _ := class["vectorConfig"].(map[string]any)
			if needRescore {
				rq, _, ok := rqSetting(configs[legacyVector], s.DefaultIndex)
				if !ok {
					return errors.New("projection legacy vector setting changed")
				}
				rq["rescoreLimit"] = wantRescore
			}
			if needQuerySettings || needFilter {
				cfg := hnswQueryConfig(configs[legacyVector])
				if cfg == nil {
					return errors.New("projection legacy vector setting changed")
				}
				if needQuerySettings {
					applyHNSWQuerySettings(cfg, s.DefaultIndex)
				}
				if needFilter {
					cfg["filterStrategy"] = filterStrategy
				}
			}
			if _, err = s.call(ctx, "PUT", "/v1/schema/"+collection, class, nil); err != nil {
				return err
			}
			if _, err = s.call(ctx, "GET", "/v1/schema/"+collection, nil, &existing); err != nil {
				return err
			}
			if needRescore {
				rq, _, ok := rqSetting(existing.VectorConfig[legacyVector], s.DefaultIndex)
				if !ok || rq["rescoreLimit"] != float64(wantRescore) {
					return errors.New("projection legacy vector rescore setting differs")
				}
			}
			if needQuerySettings {
				cfg := hnswQueryConfig(existing.VectorConfig[legacyVector])
				if cfg == nil || !hnswQuerySettingsMatch(cfg, s.DefaultIndex) {
					return errors.New("projection legacy vector HNSW query settings differ")
				}
			}
			if needFilter && hnswQueryConfig(existing.VectorConfig[legacyVector])["filterStrategy"] != filterStrategy {
				return errors.New("projection legacy vector HNSW filter strategy differs")
			}
		}
		return nil
	}
	if status != 404 {
		return err
	}
	properties := []any{}
	for _, name := range []string{"organization", "corpusId", "generationId", "segmentId", "versionId", "segmentationId", projectionPluginProperty, sourceMediaTypeProperty, sourceNamespaceProperty} {
		property := filterable(name)
		if collection == InitialCollection && (name == "organization" || name == "corpusId" || name == "generationId") {
			// Retain these values for canonical hydration and replay checks.
			property["indexFilterable"] = false
		}
		if name == "segmentationId" {
			// Read back for hydration only; no query filters on it, so a new
			// collection skips its inverted index.
			property["indexFilterable"] = false
		}
		properties = append(properties, property)
	}
	for _, name := range []string{"title", "body", lexicalProperty} {
		properties = append(properties, searchable(name))
	}
	filterStrategy, centerRQ1 := s.newVectorCapabilities(ctx, s.DefaultIndex)
	schema := map[string]any{"class": collection, "properties": properties, "vectorConfig": map[string]any{legacyVector: vectorConfig("cosine", s.DefaultIndex, filterStrategy, centerRQ1)}, "invertedIndexConfig": map[string]any{"stopwords": map[string]any{"preset": "none"}, "indexNullState": true}, "replicationConfig": map[string]any{"factor": 1}}
	if collection == InitialCollection {
		// A read already admitted before archive may still reach its shard.
		// Canonical routing rejects new reads while the Corpus is archived.
		schema["multiTenancyConfig"] = map[string]bool{"enabled": true, "autoTenantCreation": false, "autoTenantActivation": true}
	}
	_, err = s.call(ctx, "POST", "/v1/schema", schema, nil)
	return err
}

// sourceNamespaceProperty holds the Record's Source Namespace for filtering.
const sourceNamespaceProperty = "sourceNamespace"

// modalityProperty holds the modality a segment object addresses ("text",
// "image", "video" or "audio") and modalitiesProperty the sorted distinct
// modalities of an item anchor's segments, both for filtering. Only
// modality-projected generations write them.
const (
	modalityProperty   = "modality"
	modalitiesProperty = "modalities"
)

var modalityPropertyNames = []string{modalityProperty, modalitiesProperty}

// modalityProperties declares the exact-match keyword properties a
// modality-projected generation filters on.
func modalityProperties() []map[string]any {
	list := filterable(modalitiesProperty)
	list["dataType"] = []string{"text[]"}
	return []map[string]any{filterable(modalityProperty), list}
}

// regionLabelProperty holds the label of the image region a segment object
// addresses (for example a full frame or one crop of it), for filtering.
// Only modality-projected generations write it; objects without a region
// carry none.
const regionLabelProperty = "regionLabel"

var regionPropertyNames = []string{regionLabelProperty}

func regionProperties() []map[string]any {
	return []map[string]any{filterable(regionLabelProperty)}
}

// ensureModalitySchema reconciles the modality and region properties before
// a modality-projected generation writes or filters on them.
func (s *Store) ensureModalitySchema(ctx context.Context, g content.Generation) error {
	if !g.ModalityProjected {
		return nil
	}
	if err := s.ensurePropertiesLazy(ctx, g.Collection, modalityPropertyNames, modalityProperties); err != nil {
		return err
	}
	return s.ensurePropertiesLazy(ctx, g.Collection, regionPropertyNames, regionProperties)
}

// modalityFilter keeps segment objects (property modalityProperty) or item
// anchors (modalitiesProperty) of the requested modalities. Every route must
// be modality projected and its schema reconciled, since an empty generation
// may be routed before its first publication.
func (s *Store) modalityFilter(ctx context.Context, routes []retrieval.Route, modalities []string, property string) (filter, error) {
	if len(modalities) == 0 {
		return filter{}, nil
	}
	for _, r := range routes {
		if !r.Generation.ModalityProjected {
			return filter{}, retrieval.ErrModalityFilterUnavailable
		}
	}
	if canOmitModalityFilter(ctx, routes) {
		retrieval.NoteModalityOmitted(ctx)
		return filter{}, nil
	}
	for _, r := range routes {
		if err := s.ensureModalitySchema(ctx, r.Generation); err != nil {
			return filter{}, err
		}
	}
	return containsAny(property, modalities), nil
}

// regionFilter keeps segment and vector objects whose region label is one of
// include and drops those whose label is one of exclude, so ranking and the
// candidate limit apply after it. NotEqual matches through the inverse
// equality bitmap in the pinned Weaviate, so an exclusion keeps objects
// without a label: text segments and objects written before labels were
// projected. Item anchors have no region and are never filtered. Every routed
// collection declares the property first, since Weaviate rejects a filter on
// an unknown one; a generation that never wrote labels then keeps everything
// under an exclusion or an empty-string inclusion.
func (s *Store) regionFilter(ctx context.Context, routes []retrieval.Route, include, exclude []string, kind string) (filter, error) {
	if kind == "item" || len(include)+len(exclude) == 0 {
		return filter{}, nil
	}
	ensured := map[string]bool{}
	for _, r := range routes {
		if collection := r.Generation.Collection; !ensured[collection] {
			ensured[collection] = true
			if err := s.ensurePropertiesLazy(ctx, collection, regionPropertyNames, regionProperties); err != nil {
				return filter{}, err
			}
		}
	}
	operands := make([]filter, 0, 1+len(exclude))
	if len(include) > 0 {
		included := containsAny(regionLabelProperty, include)
		if slices.Contains(include, "") {
			included = withoutLabel()
			labels := slices.DeleteFunc(slices.Clone(include), func(label string) bool { return label == "" })
			if len(labels) > 0 {
				included = or(containsAny(regionLabelProperty, labels), included)
			}
		}
		operands = append(operands, included)
	}
	for _, label := range exclude {
		operands = append(operands, notEqual(regionLabelProperty, label))
	}
	if len(operands) == 1 {
		return operands[0], nil
	}
	return and(operands...), nil
}

// segmentModalities lists the distinct modalities of a segmentation, sorted.
func segmentModalities(seg content.Segmentation) []string {
	var out []string
	for _, p := range seg.Segments {
		if m := p.Derivation.InferredModality(); !slices.Contains(out, m) {
			out = append(out, m)
		}
	}
	slices.Sort(out)
	return out
}

// projectionPluginProperty identifies the ingestion plugin that made a
// plugin segmentation. Empty for legacy anchors projected before ownership
// was recorded.
const projectionPluginProperty = "projectionPlugin"

// sourceMediaTypeProperty records the source Blob media type used to route a
// plugin segmentation. Plugin recipes with no recorded type use text/plain.
const sourceMediaTypeProperty = "sourceMediaType"

// searchable declares a text property keyword search scores (BM25).
func searchable(name string) map[string]any {
	return map[string]any{"name": name, "dataType": []string{"text"}, "tokenization": "word", "indexFilterable": false, "indexSearchable": true}
}

// filterable declares an exact-match text property that search never scores.
func filterable(name string) map[string]any {
	return map[string]any{"name": name, "dataType": []string{"text"}, "tokenization": "field", "indexFilterable": true, "indexSearchable": false}
}

func uuidOf(stable string) string {
	h := content.Hash([]byte(stable))
	return h[:8] + "-" + h[8:12] + "-5" + h[13:16] + "-a" + h[17:20] + "-" + h[20:32]
}

// objectID names the lexical object promotion publishes for a segment.
func objectID(org, generation, segment string) string {
	return uuidOf(content.StableID("projection", org, generation, segment))
}

// enrichedID names the object carrying one embedding payload for a segment. It
// is scoped like objectID: segments belong to one Version, and neither another
// generation nor another Version can share the identity.
func enrichedID(org, generation, segment, payloadSHA string) string {
	return uuidOf(content.StableID("projection-embedding", org, generation, segment, payloadSHA))
}

var lexicalProperties = []string{"organization", "corpusId", "generationId", "versionId", "segmentationId", "segmentId", projectionPluginProperty, sourceMediaTypeProperty, sourceNamespaceProperty, recordACLProperty, recordACLRestrictedProperty, "body", "title", lexicalProperty, "recordId", itemKind, passageText, displayPayload, compactDisplayProperty, modalityProperty, regionLabelProperty}

var legacyAnchorFields = []string{projectionPluginProperty, sourceMediaTypeProperty, sourceNamespaceProperty, lexicalProperty}

func legacyAnchorProperties() []map[string]any {
	return []map[string]any{
		filterable(projectionPluginProperty), filterable(sourceMediaTypeProperty),
		filterable(sourceNamespaceProperty), searchable(lexicalProperty),
	}
}

func (s *Store) anchorPropertyNames(g content.Generation) []string {
	fields := make([]string, 0, len(lexicalProperties))
	for _, name := range lexicalProperties {
		switch name {
		case displayPayload, compactDisplayProperty:
			continue
		case "recordId", itemKind, passageText:
			if !g.ItemKeywordsProjected {
				continue
			}
		case modalityProperty, regionLabelProperty:
			if !g.ModalityProjected {
				continue
			}
		}
		fields = append(fields, name)
	}
	fields = append(fields, s.cachedDisplayFields(g.Collection)...)
	if g.MetadataProjected {
		if g.PersonsProjected {
			fields = append(fields, personsCoverageProperty)
		}
		for _, field := range projectedMetadataFields(g) {
			fields = append(fields, metadataPropertyFor(g, field))
		}
	}
	return fields
}

type storedObject struct {
	Properties map[string]any       `json:"properties"`
	Vectors    map[string][]float32 `json:"vectors"`
}

// object reads one object by identity; found is false only on a definite 404.
func (s *Store) object(ctx context.Context, collection, id string) (storedObject, bool, error) {
	var stored storedObject
	status, err := s.call(ctx, "GET", tenantPath(ctx, "/v1/objects/"+collection+"/"+id+"?include=vector"), nil, &stored)
	if status == http.StatusNotFound {
		return stored, false, nil
	}
	return stored, err == nil, err
}

// anchorProperties reads one anchor object's properties without fetching vector payloads.
func (s *Store) anchorProperties(ctx context.Context, collection, id string) (storedObject, bool, error) {
	var stored storedObject
	status, err := s.call(ctx, "GET", tenantPath(ctx, "/v1/objects/"+collection+"/"+id), nil, &stored)
	if status == http.StatusNotFound {
		return stored, false, nil
	}
	return stored, err == nil, err
}

// anchorFetchConcurrency bounds parallel REST fallback reads when gRPC is unavailable.
const anchorFetchConcurrency = 16

// fetchAnchors deduplicates anchor IDs and retrieves their properties in one
// gRPC batch query when available, falling back to bounded parallel REST GETs
// for any IDs not returned or when operating over HTTP only.
func (s *Store) fetchAnchors(ctx context.Context, g content.Generation, ids []string) (map[string]storedObject, error) {
	unique := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			unique = append(unique, id)
		}
	}
	anchors := make(map[string]storedObject, len(unique))
	if len(unique) == 0 {
		return anchors, nil
	}
	missing := unique
	if s.grpc != nil {
		// Weaviate rejects requests for properties absent from the collection.
		// Reconcile the ACL schema even for an unrestricted batch: an anchor
		// may belong to a restricted Record written by another worker.
		if err := s.ensurePublishSchema(ctx, g, true); err != nil {
			return nil, err
		}
		// Collections predating named spaces may also lack these additive
		// lexical fields even though they can already accept vectors.
		if err := s.ensurePropertiesLazy(ctx, g.Collection, legacyAnchorFields, legacyAnchorProperties); err != nil {
			return nil, err
		}
		propsByID, err := s.grpcAnchorProperties(ctx, g.Collection, unique, s.anchorPropertyNames(g))
		if err != nil && !errors.Is(err, errResponseLimit) {
			return nil, err
		}
		if err == nil {
			missing = missing[:0]
			for _, id := range unique {
				if props, ok := propsByID[id]; ok {
					anchors[id] = storedObject{Properties: props}
				} else {
					missing = append(missing, id)
				}
			}
		}
	}
	if len(missing) == 0 {
		return anchors, nil
	}
	var mu sync.Mutex
	workers, gctx := errgroup.WithContext(ctx)
	workers.SetLimit(anchorFetchConcurrency)
	for _, id := range missing {
		goRecover(gctx, workers, "fetch_anchors", func() error {
			anchor, projected, err := s.anchorProperties(gctx, g.Collection, id)
			if err != nil {
				return err
			}
			if !projected {
				return retrieval.ErrProjectionMissing
			}
			mu.Lock()
			anchors[id] = anchor
			mu.Unlock()
			return nil
		})
	}
	if err := workers.Wait(); err != nil {
		return nil, err
	}
	return anchors, nil
}

func sameProperties(stored, want map[string]any) bool {
	for key, value := range want {
		if !sameMetadata(stored[key], value) {
			if strings.HasPrefix(key, "m_") {
				a, aok := stored[key].(string)
				b, bok := value.(string)
				if aok && bok {
					na, aok := corpus.FilterDate(a)
					nb, bok := corpus.FilterDate(b)
					if aok && bok && na == nb {
						continue
					}
				}
			}
			return false
		}
	}
	return true
}

// projectionBatch bounds write requests and identity lookups.
const projectionBatch = 100

type projectionObject struct {
	Class      string               `json:"class"`
	Tenant     string               `json:"tenant,omitempty"`
	ID         string               `json:"id"`
	Properties map[string]any       `json:"properties"`
	Vectors    map[string][]float32 `json:"vectors,omitempty"`
	// encoded holds the validated little-endian payload of each named vector,
	// so the gRPC write and verification reuse it instead of encoding again.
	encoded map[string][]byte
	// Legacy item modalities are derived from the canonical segmentation
	// before applying the audio projection. They are only used on replay.
	legacyModalities []string
}

const embeddingRevision = "embeddingRevision"

func embeddingRevisionProperty() map[string]any {
	return map[string]any{"name": embeddingRevision, "dataType": []string{"int"}, "indexFilterable": false, "indexSearchable": false}
}

type projectionRow struct {
	SegmentID   string `json:"segmentId"`
	Kind        string `json:"itemKind"`
	Revision    int64  `json:"embeddingRevision"`
	LexicalText string `json:"lexicalText"`
	// RegionLabel is read only by a crop-tier generation's vector inventory.
	RegionLabel string `json:"regionLabel"`
	Additional  struct {
		ID      string `json:"id"`
		Created int64  `json:"creationTimeUnix,string"`
	} `json:"_additional"`
}

// projectionRows lists identities and only the requested properties without
// fetching vectors.
func (s *Store) projectionRows(ctx context.Context, collection string, where filter, limit int, order searchOrder, properties []string, created bool) ([]projectionRow, error) {
	return s.projectionRowsLimit(ctx, collection, where, limit, order, properties, created, 2<<20)
}

func (s *Store) projectionRowsLimit(ctx context.Context, collection string, where filter, limit int, order searchOrder, properties []string, created bool, responseLimit int) ([]projectionRow, error) {
	if s.grpc != nil {
		return s.grpcProjectionRows(ctx, collection, where, limit, order, properties, created, responseLimit)
	}
	qb := make([]byte, 0, len("{Get{(")+len(collection)+where.encodedLen()+order.encodedLen()+len(properties)*16+96)
	qb = append(qb, "{Get{"...)
	qb = append(qb, collection...)
	qb = append(qb, '(')
	if tenantArg := tenantArgument(ctx); tenantArg != "" {
		qb = append(qb, tenantArg...)
	}
	if where.operator != 0 {
		qb = append(qb, "where:"...)
		qb = where.appendGraphQL(qb)
		qb = append(qb, ',')
	}
	qb = append(qb, " limit:"...)
	qb = strconv.AppendInt(qb, int64(limit), 10)
	if order.field != "" {
		qb = append(qb, ',')
		qb = order.appendGraphQL(qb)
		qb = qb[:len(qb)-1]
	}
	qb = append(qb, "){"...)
	for _, prop := range properties {
		qb = append(qb, prop...)
		qb = append(qb, ' ')
	}
	if created {
		qb = append(qb, "_additional{id creationTimeUnix}"...)
	} else {
		qb = append(qb, "_additional{id}"...)
	}
	qb = append(qb, "}}}"...)
	query := ownedBytesToString(qb)
	var response struct {
		Data struct {
			Get map[string][]projectionRow `json:"Get"`
		} `json:"data"`
		Errors []any `json:"errors"`
	}
	if _, err := s.callLimit(ctx, "POST", "/v1/graphql", map[string]any{"query": query}, &response, int64(responseLimit)); err != nil {
		return nil, err
	}
	rows := response.Data.Get[collection]
	if len(response.Errors) > 0 || rows == nil {
		return nil, errors.New("projection query failed")
	}
	for _, row := range rows {
		if row.Additional.ID == "" {
			return nil, errors.New("projection identity missing")
		}
	}
	return rows, nil
}

func (s *Store) verifyObject(ctx context.Context, want projectionObject) error {
	stored, found, err := s.object(ctx, want.Class, want.ID)
	if err != nil {
		return err
	}
	if !found || !sameProperties(stored.Properties, want.Properties) {
		return errors.New("projection verification mismatch")
	}
	if !sameVectors(stored.Vectors, want) {
		return errors.New("embedding projection verification failed")
	}
	return nil
}

// sameVectors reports whether every stored named vector has exactly the bits
// of the wanted one, comparing against the payload encoded at validation.
func sameVectors(stored map[string][]float32, want projectionObject) bool {
	for name, vector := range want.Vectors {
		expected, ok := want.encoded[name]
		if !ok {
			var err error
			if expected, err = content.VectorBytes(vector); err != nil {
				return false
			}
		}
		if !vectorBits(stored[name], expected) {
			return false
		}
	}
	return true
}

// vectorBits compares a decoded vector with a valid little-endian payload.
// The payload holds only finite values, so equal bits also reject NaN and
// infinities, as encoding the stored vector would.
func vectorBits(stored []float32, expected []byte) bool {
	if len(stored) == 0 || len(expected) != 4*len(stored) {
		return false
	}
	for i, x := range stored {
		if math.Float32bits(x) != binary.LittleEndian.Uint32(expected[4*i:]) {
			return false
		}
	}
	return true
}

// verifyConcurrency bounds the parallel identity reads that reconcile a
// batch whose acknowledgement was lost.
const verifyConcurrency = 8

func (s *Store) verifyBatch(ctx context.Context, objects []projectionObject) error {
	if len(objects) == 1 {
		return s.verifyObject(ctx, objects[0])
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(verifyConcurrency)
	for _, object := range objects {
		goRecover(gctx, g, "verify_batch", func() error {
			if err := gctx.Err(); err != nil {
				return err
			}
			return s.verifyObject(gctx, object)
		})
	}
	return g.Wait()
}

// insertBatch trusts per-object success and reconciles lost responses by
// deterministic identity. Explicit failures and malformed responses are errors.
func (s *Store) insertBatch(ctx context.Context, objects []projectionObject) error {
	if len(objects) == 0 {
		return nil
	}
	for i := range objects {
		objects[i].Tenant = tenantFrom(ctx)
	}
	if s.grpc != nil {
		return s.grpcInsertBatch(ctx, objects)
	}
	var result []struct {
		ID     string `json:"id"`
		Result struct {
			Status string `json:"status"`
			Errors any    `json:"errors"`
		} `json:"result"`
	}
	// Request only identities; returning properties/vectors can exceed the
	// bounded response decoder even for a modest number of large objects.
	status, err := s.writeCall(ctx, "POST", "/v1/batch/objects", map[string]any{"objects": objects, "fields": []string{"id"}}, &result)
	if err != nil {
		if status == 0 {
			verified := s.verifyBatch(ctx, objects)
			if verified != nil && sharedFailure(err) {
				return errors.Join(verified, err)
			}
			return verified
		}
		if status >= 400 {
			return fmt.Errorf("projection batch request failed (HTTP %d): %w", status, err)
		}
		return errors.New("projection publication response invalid")
	}
	if len(result) != len(objects) {
		return errors.New("projection publication failed")
	}
	for i, r := range result {
		if r.ID != objects[i].ID || r.Result.Status != "SUCCESS" || r.Result.Errors != nil {
			return errors.New("projection publication failed")
		}
	}
	return nil
}

// publishAnchors leaves matching anchors untouched, including anchors written
// before routing properties were introduced. Batch upserts can change the
// document ID of an existing anchor, so on replay inspect only IDs that exist.
func (s *Store) publishAnchors(ctx context.Context, g content.Generation, org string, objects []projectionObject) error {
	if len(objects) == 0 {
		return nil
	}
	ids := make([]string, len(objects))
	for i, object := range objects {
		ids[i] = object.ID
	}
	rows, err := s.projectionRows(ctx, g.Collection, containsAny("id", ids), len(ids), searchOrder{}, nil, false)
	if err != nil {
		return err
	}
	exists := make(map[string]bool, len(rows))
	for _, row := range rows {
		exists[row.Additional.ID] = true
	}
	// A unified snapshot replaces the seed after enrichment. Find it by
	// segment when the seed ID is absent, so Publish replay does not restore it.
	var segments []string
	for _, object := range objects {
		if !exists[object.ID] && object.Properties[itemKind] == segmentKind {
			segments = append(segments, object.Properties["segmentId"].(string))
		}
	}
	snapshots := map[string]projectionRow{}
	if len(segments) > 0 {
		scope := and(generationFilter(ctx, org, g.ID), equal(itemKind, segmentKind))
		rows, err := s.projectionRows(ctx, g.Collection, and(scope, containsAny("segmentId", segments)),
			embeddingInventoryLimit, searchOrder{}, []string{"segmentId", embeddingRevision}, true)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if best, ok := snapshots[row.SegmentID]; !ok || compareEmbeddings(row, best) > 0 {
				snapshots[row.SegmentID] = row
			}
		}
		if len(rows) == embeddingInventoryLimit {
			for _, segment := range segments {
				if _, ok := snapshots[segment]; ok {
					continue
				}
				matched, err := s.projectionRows(ctx, g.Collection, and(scope, equal("segmentId", segment)),
					1, searchOrder{field: embeddingRevision, desc: true}, []string{"segmentId"}, false)
				if err != nil {
					return err
				}
				if len(matched) > 0 {
					snapshots[segment] = matched[0]
				}
			}
		}
	}
	pending := objects[:0]
	for _, object := range objects {
		id := object.ID
		if object.Properties[itemKind] == segmentKind {
			if row, ok := snapshots[object.Properties["segmentId"].(string)]; ok {
				id = row.Additional.ID
			}
		}
		if exists[object.ID] || id != object.ID {
			// Only stored properties are compared; never transfer vectors.
			stored, found, err := s.anchorProperties(ctx, g.Collection, id)
			if err != nil {
				return err
			}
			if found {
				if object.Properties[personsCoverageProperty] == true {
					for _, key := range []string{personsCoverageProperty, personsProperty} {
						want, expected := object.Properties[key]
						if !expected {
							continue
						}
						value := stored.Properties[key]
						if value == nil {
							// Preserve anchors published by an older writer and
							// report the missing proof even for a Version with no persons.
							delete(object.Properties, key)
							if report := retrieval.IncompletePersonsReporter(ctx); report != nil {
								report(object.Properties["versionId"].(string))
							}
						} else if !sameMetadata(value, want) {
							return errors.New("immutable persons projection mismatch")
						}
					}
				}
				item := object.Properties[itemKind] == "item"
				// Objects a previous binary wrote may lack properties added
				// since; their immutable bytes stay as written.
				tolerated := []string{modalitiesProperty}
				if item && stored.Properties[catalogIndexed] == nil {
					tolerated = append(tolerated, catalogIndexed, catalogAcceptedAt)
				}
				if !item {
					tolerated = []string{sourceNamespaceProperty, projectionPluginProperty, sourceMediaTypeProperty, modalityProperty, regionLabelProperty, displayPayload, compactDisplayProperty}
				}
				for _, key := range tolerated {
					if stored.Properties[key] == nil {
						delete(object.Properties, key)
					}
				}
				// A replay can encounter a legacy passage at this segment ID.
				// Its separate vectors still reference the legacy layout.
				if object.Properties[itemKind] == segmentKind && stored.Properties[itemKind] == "passage" {
					object.Properties[itemKind] = "passage"
				}
				if object.Properties[modalityProperty] == content.ModalityAudio && stored.Properties[modalityProperty] == content.ModalityText {
					object.Properties[modalityProperty] = content.ModalityText
				}
				if len(object.legacyModalities) > 0 && sameMetadata(stored.Properties[modalitiesProperty], object.legacyModalities) {
					object.Properties[modalitiesProperty] = object.legacyModalities
				}
				if sameProperties(stored.Properties, object.Properties) {
					continue
				}
				if item {
					return errors.New("immutable item projection mismatch")
				}
				if object.Properties[itemKind] == segmentKind {
					return errors.New("unified segment projection mismatch")
				}
			} else if object.Properties[itemKind] == segmentKind {
				// Embedding publication may have retired the selected
				// snapshot. Reconcile its successor on the next attempt.
				return retrieval.ErrProjectionMissing
			}
		}
		pending = append(pending, object)
	}
	return s.insertBatch(ctx, pending)
}

// Publish seeds segments and, for item-keyword generations, writes a separate
// immutable BM25 anchor for the Version. Older generations serve BM25 from
// immutable passage anchors, so their vectors remain in separate objects.
//
// Bulk-class calls for one tenant of a generation wait up to
// publishCoalesceWait to share one PublishDocuments call with concurrent
// siblings; live calls never wait. Either way Publish returns only once the
// Version's own objects are written or have failed.
func (s *Store) Publish(ctx context.Context, g content.Generation, org, corpusID, namespace string, v content.Version, seg content.Segmentation) error {
	if s.publishes.coalesces(ctx) {
		key := publishKey{org: org, corpusID: corpusID, generation: g.ID, collection: g.Collection, shard: coalesceShard(g, v.ID)}
		doc := retrieval.DocumentProjection{Namespace: namespace, Version: v, Segmentation: seg}
		return s.publishes.submit(ctx, key, publishRequest{g: g, org: org, corpusID: corpusID, doc: doc, incompletePersons: retrieval.IncompletePersonsReporter(ctx)})
	}
	return s.publishDirect(ctx, g, org, corpusID, namespace, v, seg)
}

// Close publishes the documents and embeddings waiting in a bulk window now
// and returns once every waiting caller has its result. Later calls publish
// one at a time.
func (s *Store) Close() {
	s.publishes.close()
	s.embeddings.close()
}

// publishDirect is Publish for one Version, without a window.
func (s *Store) publishDirect(ctx context.Context, g content.Generation, org, corpusID, namespace string, v content.Version, seg content.Segmentation) error {
	ctx, err := versionContext(ctx, g, org, corpusID, v.ID)
	if err != nil {
		return err
	}
	if !className.MatchString(g.Collection) {
		return errors.New("invalid projection route")
	}
	if err := s.ensurePublishSchema(ctx, g, len(v.RecordACL) > 0); err != nil {
		return err
	}
	var legacyModalities []string
	if g.ModalityProjected && v.HasAudioPart() {
		legacyModalities = segmentModalities(seg)
		seg = v.AudioTranscriptProjection(seg)
	}
	s.observeDocumentModalities(g, org, corpusID, v, seg)
	metadata := projectionMetadata(g, v)
	var display segmentDisplay
	if g.ItemKeywordsProjected {
		display = newSegmentDisplay(v, seg)
	}
	texts, _ := content.ProjectionText(v, seg, g.Fields)
	objects := make([]projectionObject, 0, projectionBatch)
	flush := func() error {
		err := s.publishAnchors(ctx, g, org, objects)
		objects = objects[:0]
		return err
	}

	for i := range seg.Segments {
		lastPassageWithItem := g.ItemKeywordsProjected && i == len(seg.Segments)-1
		if len(objects) == projectionBatch || (lastPassageWithItem && len(objects) == projectionBatch-1) {
			if err := flush(); err != nil {
				return err
			}
		}
		object := segmentAnchor(g, org, corpusID, namespace, v, seg, i, texts[i], metadata)
		if g.ItemKeywordsProjected {
			display.add(&object, seg.Segments[i])
		}
		objects = append(objects, object)
	}
	if g.ItemKeywordsProjected {
		item := itemAnchor(g, org, corpusID, namespace, v, seg, metadata)
		item.legacyModalities = legacyModalities
		objects = append(objects, item)
	}
	return flush()
}

// ensurePublishSchema reconciles the additive properties a Version's lexical
// objects need, record ACL properties only when the Version restricts access.
func (s *Store) ensurePublishSchema(ctx context.Context, g content.Generation, acl bool) error {
	if acl {
		if err := s.ensurePropertiesLazy(ctx, g.Collection, visibilityPropertyNames, visibilityProperties); err != nil {
			return err
		}
	}
	if err := s.ensureItemSchema(ctx, g); err != nil {
		return err
	}
	if g.ItemKeywordsProjected {
		if err := s.ensureDisplaySchema(ctx, g.Collection); err != nil {
			return err
		}
	}
	return s.ensureMetadata(ctx, g)
}

// projectionMetadata maps a Version's filterable metadata to the physical
// properties of g; empty unless the generation projects metadata.
func projectionMetadata(g content.Generation, v content.Version) map[string]any {
	metadata := map[string]any{}
	if g.MetadataProjected {
		if g.PersonsProjected {
			metadata[personsCoverageProperty] = true
		}
		values := content.ProjectionMetadata(v, g.Fields)
		for _, f := range projectedMetadataFields(g) {
			if value, ok := values[f.Name]; ok {
				metadata[metadataPropertyFor(g, f)] = metadataValue(value, f.Type)
			}
		}
	}
	return metadata
}

// segmentAnchor is the lexical object Publish writes for segment i: an
// immutable passage anchor, or the seed of a unified segment for an
// item-keyword generation.
func segmentAnchor(g content.Generation, org, corpusID, namespace string, v content.Version, seg content.Segmentation, i int, text content.SegmentText, metadata map[string]any) projectionObject {
	p := seg.Segments[i]
	properties := map[string]any{"organization": org, "corpusId": corpusID, "generationId": g.ID, "versionId": v.ID, "segmentationId": seg.ID, "segmentId": p.ID, sourceNamespaceProperty: namespace, "body": text.Body, "title": text.Title}
	addRecordACL(properties, v.RecordACL)
	if g.ItemKeywordsProjected {
		delete(properties, "body")
		delete(properties, "title")
		properties[itemKind] = segmentKind
		properties[passageText] = p.Text
		properties["recordId"] = v.RecordID
	}
	for key, value := range metadata {
		properties[key] = value
	}
	if pluginID := content.PluginOfRecipe(seg.Recipe); pluginID != "" {
		mediaType := v.SourceMediaType
		if mediaType == "" {
			mediaType = "text/plain"
		}
		properties[projectionPluginProperty] = pluginID
		properties[sourceMediaTypeProperty] = mediaType
	}
	if g.SpacesProjected && p.Derivation.LexicalText != "" {
		properties[lexicalProperty] = p.Derivation.LexicalText
	}
	if g.ModalityProjected {
		properties[modalityProperty] = p.Derivation.InferredModality()
		if r := p.Derivation.Region; r != nil && r.Label != "" {
			properties[regionLabelProperty] = r.Label
		}
	}
	return projectionObject{Class: g.Collection, ID: objectID(org, g.ID, p.ID), Properties: properties}
}

func itemAnchor(g content.Generation, org, corpusID, namespace string, v content.Version, seg content.Segmentation, metadata map[string]any) projectionObject {
	props := map[string]any{"organization": org, "corpusId": corpusID, "generationId": g.ID, "versionId": v.ID, "recordId": v.RecordID, sourceNamespaceProperty: namespace, itemKind: "item"}
	addRecordACL(props, v.RecordACL)
	if g.ModalityProjected {
		modalities := segmentModalities(seg)
		if v.HasAudioPart() && !slices.Contains(modalities, content.ModalityAudio) {
			modalities = append(modalities, content.ModalityAudio)
			slices.Sort(modalities)
		}
		// An empty list reads back absent.
		if len(modalities) > 0 {
			props[modalitiesProperty] = modalities
		}
	}
	for k, value := range metadata {
		props[k] = value
	}
	values := content.ItemText(v, g.Fields)
	for _, f := range content.ItemFields(g.Fields) {
		if text := values[f.Name]; text != "" {
			props[itemProperty(f)] = text
			if a, ok := keywords.Lookup(f.Analyzer); ok {
				props[analyzedProperty(f, a)] = a.Analyze(text)
			}
		}
	}
	id := uuidOf(content.StableID("item-keywords", org, g.ID, v.ID))
	props[catalogIndexed] = catalogDateSupported(v.AcceptedAt) && catalogMetadataDatesSupported(g, metadata)
	if v.AcceptedAt != nil {
		props[catalogAcceptedAt] = v.AcceptedAt.UTC().Format(time.RFC3339Nano)
	}
	return projectionObject{Class: g.Collection, ID: id, Properties: props}
}

// projectionOwnerFilter keeps normal search on the served projection(s) of a
// generation. Legacy anchors without ownership remain searchable. An
// evaluation query selects one exact owner and intentionally excludes those
// legacy anchors.
func projectionOwnerFilter(g content.Generation, evaluationPlugin string) filter {
	if evaluationPlugin != "" {
		return equal(projectionPluginProperty, evaluationPlugin)
	}
	// NotEqual uses the inverse equality bitmap in the pinned engine, so it
	// includes absent properties without requiring a collection null-state
	// index. Existing collections cannot add that index during bootstrap.
	known := map[string]bool{}
	hasEvaluation := false
	for _, sp := range g.Spaces {
		if sp.Role == content.SpaceEvaluation {
			hasEvaluation = true
		}
		if sp.OwnerPluginID != "" {
			known[sp.OwnerPluginID] = true
		}
	}
	if r := g.IngestionRouting; r != nil {
		if r.Default != "" {
			known[r.Default] = true
		}
		for _, owner := range r.Routes {
			known[owner] = true
		}
	}
	// On unified item-keyword + spaces-projected generations with no evaluation
	// spaces and no media-type routing splits, when every known owner is a
	// serving owner, the NotEqual + Equal OR clause is a tautology. Omitting it
	// lets unfiltered nearVector queries run pure unfiltered HNSW.
	if g.ItemKeywordsProjected && g.SpacesProjected && !hasEvaluation && (g.IngestionRouting == nil || len(g.IngestionRouting.Routes) == 0) {
		if len(known) == 0 {
			return filter{}
		}
		served := map[string]bool{}
		if g.IngestionRouting != nil && g.IngestionRouting.Default != "" {
			served[g.IngestionRouting.Default] = true
		} else {
			for _, sp := range g.Spaces {
				if sp.Role == content.SpaceServed && sp.OwnerPluginID != "" {
					served[sp.OwnerPluginID] = true
				}
			}
		}
		if len(served) == len(known) {
			allServed := true
			for owner := range known {
				if !served[owner] {
					allServed = false
					break
				}
			}
			if allServed {
				return filter{}
			}
		}
	}
	ids := make([]string, 0, len(known))
	for owner := range known {
		ids = append(ids, owner)
	}
	sort.Strings(ids)
	var legacy []filter
	if g.Collection != InitialCollection {
		legacy = append(legacy, equal("generationId", g.ID))
	} else if len(ids) == 0 {
		return filter{}
	}
	for _, owner := range ids {
		legacy = append(legacy, notEqual(projectionPluginProperty, owner))
	}
	operands := []filter{and(legacy...)}
	if routing := g.IngestionRouting; routing != nil && routing.Default != "" {
		mediaTypes := make([]string, 0, len(routing.Routes))
		for mediaType := range routing.Routes {
			mediaTypes = append(mediaTypes, mediaType)
		}
		sort.Strings(mediaTypes)
		for _, mediaType := range mediaTypes {
			operands = append(operands, and(equal(projectionPluginProperty, routing.Routes[mediaType]), equal(sourceMediaTypeProperty, mediaType)))
		}
		defaultOperands := []filter{equal(projectionPluginProperty, routing.Default)}
		for _, mediaType := range mediaTypes {
			defaultOperands = append(defaultOperands, notEqual(sourceMediaTypeProperty, mediaType))
		}
		operands = append(operands, and(defaultOperands...))
	} else {
		owners := map[string]bool{}
		for _, space := range g.Spaces {
			if space.Role == content.SpaceServed && space.OwnerPluginID != "" {
				owners[space.OwnerPluginID] = true
			}
		}
		ownerIDs := make([]string, 0, len(owners))
		for owner := range owners {
			ownerIDs = append(ownerIDs, owner)
		}
		sort.Strings(ownerIDs)
		for _, owner := range ownerIDs {
			operands = append(operands, equal(projectionPluginProperty, owner))
		}
	}
	if len(operands) == 1 {
		return operands[0]
	}
	return or(operands...)
}

// Search queries every routed (Corpus, generation) pair in one request so hybrid
// fusion sees a single candidate set. Routes must share one physical collection.
func (s *Store) searchLegacy(ctx context.Context, routes []retrieval.Route, scope corpus.Scope, q retrieval.Request) ([]content.Candidate, error) {
	if len(routes) == 0 {
		return nil, errors.New("projection route missing")
	}
	collection := routes[0].Generation.Collection
	filters := []filter{}
	for _, r := range routes {
		if r.Generation.Collection != collection || !className.MatchString(collection) || r.Generation.ID == "" {
			return nil, errors.New("invalid projection route")
		}
		routeFilters := []filter{projectionOwnerFilter(r.Generation, q.EvaluationPlugin), routeVisibility(ctx, r.CorpusID)}
		if tenantFrom(ctx) == "" {
			routeFilters = append([]filter{equal("corpusId", r.CorpusID), equal("generationId", r.Generation.ID)}, routeFilters...)
		}
		typed, missing, err := corpus.ResolveFilters(q.Metadata, r.Generation.Fields)
		if err != nil {
			return nil, err
		}
		if len(missing) > 0 {
			continue
		}
		if len(typed) > 0 && (!r.Generation.MetadataProjected || !r.Generation.ProjectsFilter(corpus.FieldNames(q.Metadata)...)) {
			return nil, retrieval.ErrMetadataFilterUnavailable
		}
		// An empty generation may be routed before its first publication.
		// Reconcile declared fields before querying their schema properties.
		if len(typed) > 0 {
			if err := s.ensureMetadata(ctx, r.Generation); err != nil {
				return nil, err
			}
		}
		for _, f := range typed {
			routeFilters = append(routeFilters, metadataConditionFor(r.Generation, f))
		}
		filters = append(filters, and(routeFilters...))
	}
	if len(filters) == 0 {
		return []content.Candidate{}, nil
	}
	operands := []filter{or(filters...)}
	if tenantFrom(ctx) == "" {
		operands = append([]filter{equal("organization", scope.Organization)}, operands...)
	}
	// The source filter is part of the candidate query, so ranking and the
	// candidate limit apply within it in every mode.
	if len(q.SourceNamespaces) > 0 {
		operands = append(operands, containsAny(sourceNamespaceProperty, q.SourceNamespaces))
	}
	modality, err := s.modalityFilter(ctx, routes, q.Modalities, modalityProperty)
	if err != nil {
		return nil, err
	}
	region, err := s.regionFilter(ctx, routes, q.RegionLabels, q.ExcludeRegionLabels, "")
	if err != nil {
		return nil, err
	}
	operands = append(operands, modality, region)
	regionOperand := len(operands) - 1
	operands = append(operands, identityConditions(q)...)
	where := and(operands...)
	// For a vector search, every route names the space's vectors the same
	// way, or the query cannot rank them together; a keyword search reads
	// no vector.
	target, crop := "", ""
	for _, r := range routes {
		if q.Mode == "lexical" {
			break
		}
		space := q.Space
		if space == "" {
			space = r.Generation.SpaceID
		}
		name := s.VectorName(r.Generation, space)
		if target != "" && name != target {
			return nil, errors.New("routes store the space under different vectors")
		}
		// The primary name determines the crop vector's.
		target, crop = name, cropVectorName(r.Generation, space)
		// A generation's named vectors exist from its first vector write; a
		// semantic or hybrid search before any (a new install, a Corpus whose
		// Versions still wait for their vectors) adds them, and finds nothing.
		if err := s.ensureVectors(ctx, r.Generation); err != nil {
			return nil, err
		}
	}
	// The source field ranks the title and body as written; the lexical field
	// ranks the lexical text an ingestion plugin produced.
	properties := []string{"title^2", "body"}
	if q.Field == retrieval.FieldLexical {
		properties = []string{lexicalProperty}
	}
	var vector []float32
	if q.Mode != "lexical" {
		if vector, err = q.QueryVector(ctx); err != nil {
			return nil, err
		}
	}
	branch := searchBranch{mode: q.Mode, query: q.Query, properties: properties, vector: vector, target: target, alpha: 0.5, match: q.KeywordMatch}
	if q.Hybrid != nil {
		branch.alpha = q.Hybrid.Alpha
		branch.ranked = q.Hybrid.Fusion == retrieval.FusionRanked
	}
	if branch.mode != "semantic" && branch.mode != "hybrid" {
		branch.mode = "lexical"
	}
	if branch.mode != "lexical" && crop != "" {
		operands[regionOperand] = filter{}
		branch, where = cropTierBranch(branch, crop, q.RegionLabels, where, and(operands...))
	}
	limit := retrieval.CandidateLimit
	if q.K > 0 {
		limit = q.K
	}
	var rows []itemRow
	if branch.mode == "hybrid" && (shardFanoutFrom(ctx) != nil || branch.crop != nil) {
		rows, err = s.searchFusedHybrid(ctx, collection, branch, where, limit)
	} else {
		rows, err = s.searchRows(ctx, collection, branch, where, searchOrder{}, limit, false, false)
	}
	if err != nil {
		return nil, err
	}
	result := make([]content.Candidate, 0, len(rows))
	for _, r := range rows {
		if r.SegmentID == "" || r.GenerationID == "" {
			return nil, errors.New("projection candidate invalid")
		}
		candidate := r.candidate(q.Mode == "semantic")
		candidate.VersionID = ""
		result = append(result, candidate)
	}
	return result, nil
}

// PublishEmbeddings attaches named vectors by publishing a replacement
// snapshot before retiring the unified segment's seed or an older snapshot.
// Legacy passage and item keyword anchors remain immutable.
//
// Bulk-class calls for one tenant of a generation wait up to
// publishCoalesceWait to share one PublishEmbeddingsBatch call with
// concurrent siblings; live calls never wait. Either way PublishEmbeddings
// returns only once the call's own embeddings are written or have failed.
func (s *Store) PublishEmbeddings(ctx context.Context, g content.Generation, org string, data []content.EmbeddingData) error {
	if len(data) > 0 && s.embeddings.coalesces(ctx) {
		key := embeddingKey{org: org, corpusID: data[0].Artifact.CorpusID, generation: g.ID, collection: g.Collection, shard: coalesceShard(g, data[0].Artifact.VersionID)}
		return s.embeddings.submit(ctx, key, embeddingRequest{g: g, org: org, data: data})
	}
	return s.publishEmbeddingsDirect(ctx, g, org, data)
}

// publishEmbeddingsDirect is PublishEmbeddings for one call, without a window.
func (s *Store) publishEmbeddingsDirect(ctx context.Context, g content.Generation, org string, data []content.EmbeddingData) error {
	if !className.MatchString(g.Collection) {
		return errors.New("invalid embedding projection")
	}
	if err := s.ensureItemSchema(ctx, g); err != nil {
		return err
	}
	if err := s.ensureVectors(ctx, g); err != nil {
		return err
	}
	order, bySegment, err := embeddingsBySegment(g, org, data)
	if err != nil {
		return err
	}
	if len(order) == 0 {
		return nil
	}
	if g.Collection == InitialCollection {
		corpusID := data[0].Artifact.CorpusID
		for _, d := range data {
			if d.Artifact.CorpusID != corpusID {
				return errors.New("embedding projection spans tenants")
			}
		}
		if n := generationShardCount(g); n > 1 {
			return s.publishShardedEmbeddings(ctx, g, org, corpusID, data, n)
		}
		var err error
		ctx, err = tenantContext(ctx, g.Collection, org, corpusID, g.ID)
		if err != nil {
			return err
		}
	}
	return s.publishTenantEmbeddings(ctx, g, org, order, bySegment)
}

// publishShardedEmbeddings writes each Version's vectors to its sub-tenant,
// in shard order.
func (s *Store) publishShardedEmbeddings(ctx context.Context, g content.Generation, org, corpusID string, data []content.EmbeddingData, shardCount int) error {
	if slices.ContainsFunc(data, func(d content.EmbeddingData) bool { return d.Artifact.VersionID == "" }) {
		return errors.New("sharded projection write without a version")
	}
	for shard, group := range partitionByShard(data, shardCount, func(d content.EmbeddingData) string { return d.Artifact.VersionID }) {
		if len(group) == 0 {
			continue
		}
		sctx, err := shardContext(ctx, g.Collection, org, corpusID, g.ID, shardCount, shard)
		if err != nil {
			return err
		}
		order, bySegment, err := embeddingsBySegment(g, org, group)
		if err != nil {
			return err
		}
		if err := s.publishTenantEmbeddings(sctx, g, org, order, bySegment); err != nil {
			return err
		}
	}
	return nil
}

// publishTenantEmbeddings writes vectors whose objects all live in ctx's
// tenant.
func (s *Store) publishTenantEmbeddings(ctx context.Context, g content.Generation, org string, order []string, bySegment map[string][]encodedEmbedding) error {
	if !g.ItemKeywordsProjected {
		if err := s.ensureProperties(ctx, g.Collection, []map[string]any{embeddingRevisionProperty()}); err != nil {
			return err
		}
	}
	for segments := range slices.Chunk(order, projectionBatch) {
		if err := s.publishEmbeddingBatch(ctx, g, org, segments, bySegment); err != nil {
			return err
		}
	}
	return nil
}

// embeddingsBySegment validates data for g and groups it into one enriched
// object per segment, in the order segments first appear.
func embeddingsBySegment(g content.Generation, org string, data []content.EmbeddingData) ([]string, map[string][]encodedEmbedding, error) {
	var order []string
	bySegment := map[string][]encodedEmbedding{}
	for _, p := range data {
		e := p.Artifact
		if e.Organization != org || !g.Carries(e.SpaceID) {
			return nil, nil, errors.New("incompatible embedding projection")
		}
		raw, err := content.VectorBytes(p.Vector)
		if err != nil || content.Hash(raw) != e.Payload.SHA256 {
			return nil, nil, errors.New("embedding payload mismatch")
		}
		if _, ok := bySegment[e.SegmentID]; !ok {
			order = append(order, e.SegmentID)
		}
		bySegment[e.SegmentID] = append(bySegment[e.SegmentID], encodedEmbedding{EmbeddingData: p, raw: raw})
	}
	return order, bySegment, nil
}

// encodedEmbedding pairs an embedding with the payload validated against its
// checksum, which is exactly the payload the gRPC write sends.
type encodedEmbedding struct {
	content.EmbeddingData
	raw []byte
}

func (s *Store) embeddingObject(g content.Generation, org, segment string, vectors []encodedEmbedding) (projectionObject, error) {
	keys := make([]string, 0, len(vectors))
	named := make(map[string][]float32, len(vectors))
	encoded := make(map[string][]byte, len(vectors))
	checksums := make(map[string]string, len(vectors))
	for _, p := range vectors {
		name := s.VectorName(g, p.Artifact.SpaceID)
		checksum := p.Artifact.Payload.SHA256
		if old, ok := checksums[name]; ok && old != checksum {
			return projectionObject{}, errors.New("conflicting embedding payloads for named vector")
		}
		checksums[name] = checksum
		named[name] = p.Vector
		encoded[name] = p.raw
		keys = append(keys, p.Artifact.SpaceID+"="+checksum)
	}
	payload := vectors[0].Artifact.Payload.SHA256
	if len(keys) > 1 {
		// Several spaces: the identity covers every payload, by space.
		sort.Strings(keys)
		payload = content.Hash([]byte(strings.Join(keys, "\n")))
	}
	return projectionObject{
		Class: g.Collection, ID: enrichedID(org, g.ID, segment, payload),
		Properties: map[string]any{"segmentId": segment}, Vectors: named, encoded: encoded,
	}, nil
}

// A legacy segment has an anchor and an enriched object. Allow room for
// partial writes and in-flight replacements in the bounded inventory.
const embeddingInventoryLimit = 3 * projectionBatch

func (s *Store) embeddingRows(ctx context.Context, g content.Generation, where filter, order searchOrder, limit int) ([]projectionRow, error) {
	properties := []string{"segmentId", embeddingRevision}
	if g.ItemKeywordsProjected {
		properties = append(properties, itemKind)
	}
	if cropTiered(g) {
		// A replayed identity is verified under the vectors its label chose.
		properties = append(properties, regionLabelProperty)
	}
	rows, err := s.projectionRows(ctx, g.Collection, where, limit, order, properties, true)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if row.SegmentID == "" || row.Revision < 0 {
			return nil, errors.New("invalid embedding inventory")
		}
	}
	return rows, nil
}

func (s *Store) publishEmbeddingBatch(ctx context.Context, g content.Generation, org string, segments []string, bySegment map[string][]encodedEmbedding) error {
	scope := generationFilter(ctx, org, g.ID)
	inventoryLimit := max(embeddingInventoryLimit, 3*len(segments))
	inventory := func(segments []string) ([]projectionRow, error) {
		return s.embeddingRows(ctx, g, and(scope, containsAny("segmentId", segments)), searchOrder{}, inventoryLimit)
	}
	rows, err := inventory(segments)
	if err != nil {
		return err
	}
	full := len(rows) >= inventoryLimit
	rowsBySegment := make(map[string][]projectionRow, len(segments))
	for _, row := range rows {
		rowsBySegment[row.SegmentID] = append(rowsBySegment[row.SegmentID], row)
	}

	type pendingSpec struct {
		object    projectionObject
		anchorID  string
		replacing bool
		revision  int64
	}
	var replacements []string
	specs := make([]pendingSpec, 0, len(segments))
	anchorIDs := make([]string, 0, len(segments))
	var existing []projectionObject
	for _, segment := range segments {
		object, err := s.embeddingObject(g, org, segment, bySegment[segment])
		if err != nil {
			return err
		}
		anchorID := objectID(org, g.ID, segment)
		rows := rowsBySegment[segment]
		if full {
			// Read the highest revisions for each segment independently when
			// the bounded inventory could have omitted them.
			rows, err = s.embeddingRows(ctx, g, and(scope, equal("segmentId", segment)), searchOrder{field: embeddingRevision, desc: true}, embeddingInventoryLimit)
			if err != nil {
				return err
			}
		}
		var revision int64
		var found, replacing, hasSeed bool
		var snapshot projectionRow
		label := ""
		for _, row := range rows {
			switch row.Additional.ID {
			case anchorID:
				hasSeed = row.Kind == segmentKind
			case object.ID:
				found = true
				label = row.RegionLabel
			default:
				replacing = true
				revision = max(revision, row.Revision)
			}
			if row.Additional.ID != anchorID && row.Kind == segmentKind &&
				(snapshot.Additional.ID == "" || compareEmbeddings(row, snapshot) > 0) {
				snapshot = row
			}
		}
		if replacing || hasSeed {
			replacements = append(replacements, segment)
		}
		if full && len(rows) >= embeddingInventoryLimit && !found {
			// An older object with the requested ID may be beyond the page.
			var stored storedObject
			if stored, found, err = s.object(ctx, g.Collection, object.ID); err != nil {
				return err
			}
			label = anchorRegionLabel(stored.Properties)
		}
		if found {
			s.placeCropVectors(g, &object, label)
			existing = append(existing, object)
			continue
		}
		if snapshot.Additional.ID != "" {
			anchorID = snapshot.Additional.ID
		}
		if replacing && revision >= math.MaxInt32 {
			return errors.New("embedding revision exhausted")
		}
		specs = append(specs, pendingSpec{object: object, anchorID: anchorID, replacing: replacing, revision: revision})
		anchorIDs = append(anchorIDs, anchorID)
	}
	anchors, err := s.fetchAnchors(ctx, g, anchorIDs)
	if err != nil {
		return err
	}
	pending := make([]projectionObject, 0, len(specs))
	for _, spec := range specs {
		anchor, projected := anchors[spec.anchorID]
		if !projected {
			return retrieval.ErrProjectionMissing
		}
		object := spec.object
		enrichFromAnchor(g, &object, anchor.Properties)
		s.placeCropVectors(g, &object, anchorRegionLabel(anchor.Properties))
		if spec.replacing {
			object.Properties[embeddingRevision] = spec.revision + 1
		}
		pending = append(pending, object)
	}
	if err := s.insertBatch(ctx, pending); err != nil {
		return err
	}
	// Verify replayed identities before destructive cleanup so a corrupt
	// winner cannot trigger deletion of older objects. A replayed identity
	// is never rewritten: Weaviate would re-key its docID and tombstone it.
	if err := s.verifyEmbeddingReplay(ctx, existing); err != nil {
		return err
	}
	if len(replacements) > 0 {
		// Read the replacements together after the write. Concurrent publishers
		// can see different sets, so each may only delete objects that lose to a
		// higher-ranked object. This prevents writers from deleting both replacements.
		rows, err = inventory(replacements)
		if err != nil {
			return err
		}
		if len(rows) >= inventoryLimit {
			for _, segment := range replacements {
				if err := s.removeStaleEnrichedOverflow(ctx, g, org, scope, segment); err != nil {
					return err
				}
			}
		} else if err := s.removeStaleEnriched(ctx, g, org, rows); err != nil {
			return err
		}
		// Re-verify after cleanup so a superseded replayed identity that was
		// just retired cannot return nil and commit deleted vectors.
		if err := s.verifyEmbeddingReplay(ctx, existing); err != nil {
			return err
		}
	}
	return nil
}

// enrichFromAnchor copies the lexical, routing and metadata properties of the
// anchor an enriched object replaces or accompanies. An enriched object beside
// an immutable anchor is a vector object; one replacing a seed is the segment.
func enrichFromAnchor(g content.Generation, object *projectionObject, anchor map[string]any) {
	for _, key := range lexicalProperties {
		// A legacy anchor may have no value to copy.
		if value, ok := anchor[key]; ok {
			object.Properties[key] = value
		}
	}
	if g.ItemKeywordsProjected && anchor[itemKind] != segmentKind {
		object.Properties[itemKind] = "vector"
	}
	for key, value := range anchor {
		if strings.HasPrefix(key, "m_") {
			object.Properties[key] = value
		}
	}
}

// Embedding revisions order successive replacements. Creation time orders
// older objects without a revision and IDs break ties between concurrent writes.
func compareEmbeddings(a, b projectionRow) int {
	if n := cmp.Compare(a.Revision, b.Revision); n != 0 {
		return n
	}
	if a.Revision == 0 {
		if n := cmp.Compare(a.Additional.Created, b.Additional.Created); n != 0 {
			return n
		}
	}
	return cmp.Compare(a.Additional.ID, b.Additional.ID)
}

func (s *Store) removeStaleEnriched(ctx context.Context, g content.Generation, org string, rows []projectionRow) error {
	winners := make(map[string]projectionRow)
	for _, row := range rows {
		if row.Additional.ID == objectID(org, g.ID, row.SegmentID) {
			continue
		}
		if winner, ok := winners[row.SegmentID]; !ok || compareEmbeddings(row, winner) > 0 {
			winners[row.SegmentID] = row
		}
	}
	// Superseded enriched objects are retired before seeds, matching the
	// order of the former per-object deletes, but in the same ID batches.
	var stale, seeds []string
	for _, row := range rows {
		id := row.Additional.ID
		winner, ok := winners[row.SegmentID]
		if !ok || id == winner.Additional.ID {
			continue
		}
		if id == objectID(org, g.ID, row.SegmentID) {
			if row.Kind == segmentKind && winner.Kind == segmentKind {
				seeds = append(seeds, id)
			}
			continue
		}
		stale = append(stale, id)
	}
	// Delete observed identities only. A filter excluding the winner's ID could
	// match a concurrent insert before Weaviate indexes its ID. An identity
	// another publisher already removed simply does not match.
	return s.removeObserved(ctx, g.Collection, append(stale, seeds...))
}

// observedDeleteBatch bounds the IDs named by one batch delete request.
const observedDeleteBatch = 250

// removeObserved retires exactly the given observed identities (superseded
// enriched objects and seeds replaced by a confirmed snapshot) through gRPC
// BatchDelete, falling back to the REST batch endpoint on older servers.
func (s *Store) removeObserved(ctx context.Context, collection string, ids []string) error {
	for len(ids) != 0 {
		batchSize := observedDeleteBatch
		if limit := s.purgeLimit.Load(); limit > 0 && limit < observedDeleteBatch {
			batchSize = int(limit)
		}
		window := ids[:min(len(ids), batchSize)]
		remaining := len(window)
		for {
			deleted, complete, err := s.deleteObservedWindow(ctx, collection, window)
			if err != nil {
				return err
			}
			if deleted > remaining || (!complete && deleted == 0) {
				return errors.New("projection stale deletion made invalid progress")
			}
			remaining -= deleted
			if complete {
				break
			}
			// If the provider truncated this request, delete only the same
			// observed IDs again. An absent ID means another call won.
		}
		ids = ids[len(window):]
	}
	return nil
}

func (s *Store) deleteObservedWindow(ctx context.Context, collection string, ids []string) (int, bool, error) {
	if s.grpc != nil {
		reply, err := s.grpcPurge(ctx, collection, containsAny("id", ids))
		if err == nil {
			matches, limit := reply.GetMatches(), reply.GetLimit()
			if limit > 0 {
				s.purgeLimit.Store(limit)
			}
			if matches > int64(len(ids)) {
				return 0, false, errors.New("projection stale deletion exceeded selection")
			}
			result, err := grpcPurgeResult(reply)
			complete := err == nil && reply.GetSuccessful() == matches && (matches == 0 || (limit > 0 && matches < limit))
			return result.Deleted, complete, err
		}
		if !errors.Is(err, errBatchDeleteUnavailable) {
			return 0, false, err
		}
	}
	where := map[string]any{"path": []string{"id"}, "operator": "ContainsAny", "valueTextArray": ids}
	result, err := s.deleteWhere(ctx, s.purgeClient(), collection, where)
	return result.Deleted, result.Complete, err
}

// An interrupted series of replacements can exceed the shared inventory.
func (s *Store) removeStaleEnrichedOverflow(ctx context.Context, g content.Generation, org string, scope filter, segment string) error {
	where := and(scope, equal("segmentId", segment))
	for {
		rows, err := s.embeddingRows(ctx, g, where, searchOrder{}, embeddingInventoryLimit)
		if err != nil {
			return err
		}
		if err := s.removeStaleEnriched(ctx, g, org, rows); err != nil {
			return err
		}
		if len(rows) < embeddingInventoryLimit {
			return nil
		}
	}
}

// deleteWhere runs one batch delete by filter. Weaviate deletes at most its
// configured maximum matches per call; the result is complete only when fewer
// objects matched than that limit and none failed.
func (s *Store) deleteWhere(ctx context.Context, client *http.Client, collection string, where map[string]any) (retrieval.PurgeResult, error) {
	if !className.MatchString(collection) {
		return retrieval.PurgeResult{}, errors.New("invalid projection collection")
	}
	var response purgeResponse

	scoped := Store{Endpoint: s.Endpoint, Client: client, apiKey: s.apiKey}
	if err := scoped.purgeCall(ctx, "DELETE", tenantPath(ctx, "/v1/batch/objects"), map[string]any{"match": map[string]any{"class": collection, "where": where}, "output": "verbose"}, &response); err != nil {
		return retrieval.PurgeResult{}, err
	}
	r := response.Results
	if r == nil || r.Matches == nil || r.Successful == nil || r.Failed == nil || *r.Matches < 0 || *r.Successful < 0 || *r.Successful > *r.Matches || *r.Failed < 0 {
		return retrieval.PurgeResult{}, errors.New("projection purge result missing or invalid")
	}
	result := retrieval.PurgeResult{Deleted: *r.Successful}
	// Failed slots may already have committed tombstones. Only matches beyond
	// the server's admitted delete limit are known to be outside this attempt.
	if r.Limit > 0 {
		result.RemainingAtLeast = max(0, *r.Matches-r.Limit)
	}
	if *r.Failed > 0 {
		reason := "provider reported failed objects"
		for _, object := range r.Objects {
			if object.Errors != nil && len(object.Errors.Error) > 0 {
				reason = object.Errors.Error[0].Message
				break
			}
		}
		return result, fmt.Errorf("projection delete: %d failed, %d successful: %.1024s", *r.Failed, *r.Successful, s.redact(reason))
	}
	// Missing limits or incomplete success counts never prove completion.
	result.Complete = *r.Successful == *r.Matches && (*r.Matches == 0 || (r.Limit > 0 && *r.Matches < r.Limit))
	return result, nil
}

func (s *Store) purgeClient() *http.Client {
	c := *s.Client
	c.Timeout = s.purgeRequestTimeout()
	return &c
}

func equalText(path, value string) map[string]any {
	return map[string]any{"path": []string{path}, "operator": "Equal", "valueText": value}
}

// PurgeGeneration deletes a native tenant, with every sub-tenant of a
// sharded generation, or drains the matching objects of a legacy
// (Organization, Corpus, generation) route.
func (s *Store) PurgeGeneration(ctx context.Context, collection, org, corpusID, generationID string) (retrieval.PurgeResult, error) {
	if org == "" || corpusID == "" || generationID == "" {
		return retrieval.PurgeResult{}, errors.New("incomplete generation purge filter")
	}
	if collection == InitialCollection {
		names, err := s.generationTenants(ctx, collection, org, corpusID, generationID, s.shardsByID)
		if err != nil {
			return retrieval.PurgeResult{}, err
		}
		client := Store{Endpoint: s.Endpoint, Client: s.purgeClient(), apiKey: s.apiKey}
		status, err := client.call(ctx, "DELETE", tenantsPath(collection), names, nil)
		if status == http.StatusNotFound {
			return retrieval.PurgeResult{Complete: true}, nil
		}
		return retrieval.PurgeResult{Complete: err == nil}, err
	}
	result, err := s.purgeGenerationWindow(ctx, collection, org, corpusID, generationID)
	if s.collectionRetired(ctx, collection, err) {
		return retrieval.PurgeResult{Complete: true}, nil
	}
	return result, err
}

// PurgeVersion deletes every object of one Record Version, lexical and
// enriched, in every generation of the collection, by filter.
func (s *Store) PurgeVersion(ctx context.Context, collection, org, versionID string) (retrieval.PurgeResult, error) {
	if collection == InitialCollection || org == "" || versionID == "" {
		return retrieval.PurgeResult{}, errors.New("incomplete version purge filter")
	}
	result, err := s.deleteVersionWhere(ctx, s.purgeClient(), collection,
		and(equal("organization", org), equal("versionId", versionID)),
		map[string]any{"operator": "And", "operands": []any{equalText("organization", org), equalText("versionId", versionID)}})
	if s.collectionRetired(ctx, collection, err) {
		return retrieval.PurgeResult{Complete: true}, nil
	}
	return result, err
}

// PurgeVersionInGeneration deletes one dead Version within a live tenant.
// Generation retirement uses a separate whole-tenant operation.
func (s *Store) PurgeVersionInGeneration(ctx context.Context, collection, org, corpusID, generationID, versionID string, archived bool) (retrieval.PurgeResult, error) {
	if collection != InitialCollection || versionID == "" {
		return retrieval.PurgeResult{}, errors.New("invalid tenant version purge")
	}
	if _, err := tenantContext(ctx, collection, org, corpusID, generationID); err != nil {
		return retrieval.PurgeResult{}, err
	}
	// The Version lives in one sub-tenant of a sharded generation.
	shards, err := s.shardsByID(ctx, collection, generationID)
	if err != nil {
		return retrieval.PurgeResult{}, err
	}
	ctx, err = shardContext(ctx, collection, org, corpusID, generationID, shards, versionShard(versionID, shards))
	if err != nil {
		return retrieval.PurgeResult{}, err
	}
	client := s.purgeClient()
	result, err := s.deleteVersionWhere(ctx, client, collection, equal("versionId", versionID), equalText("versionId", versionID))
	if archived {
		// Batch delete can auto-activate a tenant even with no matches.
		cleanup, cancel := lifecycle.CleanupContext(ctx, 5*time.Second)
		err = errors.Join(err, s.SetGenerationActive(cleanup, collection, org, corpusID, generationID, false))
		cancel()
	}
	if err != nil {
		// A rebuild may have retired this route after the claim. Missing
		// tenants already satisfy the deletion.
		reader := &Store{Endpoint: s.Endpoint, Client: client, apiKey: s.apiKey}
		if exists, check := reader.tenantExists(ctx, collection); check == nil && !exists {
			result.Complete = true
			return result, nil
		}
	}
	return result, err
}

// Version deletes use the provider cap to prove completion. Older servers
// can omit the cap, so REST confirms an otherwise indistinguishable empty
// protobuf reply before a purge becomes terminal.
func (s *Store) deleteVersionWhere(ctx context.Context, client *http.Client, collection string, where filter, restWhere map[string]any) (retrieval.PurgeResult, error) {
	if !className.MatchString(collection) {
		return retrieval.PurgeResult{}, errors.New("invalid projection collection")
	}
	if s.grpc == nil {
		return s.deleteWhere(ctx, client, collection, restWhere)
	}
	reply, err := s.grpcPurge(ctx, collection, where)
	if errors.Is(err, errBatchDeleteUnavailable) {
		return s.deleteWhere(ctx, client, collection, restWhere)
	}
	if err != nil {
		return retrieval.PurgeResult{}, err
	}
	if reply.Limit == nil && reply.GetMatches() == 0 {
		return s.deleteWhere(ctx, client, collection, restWhere)
	}
	result, err := grpcPurgeResult(reply)
	matches, limit := reply.GetMatches(), reply.GetLimit()
	if limit > 0 {
		result.RemainingAtLeast = int(max(0, matches-limit))
	}
	result.Complete = err == nil && reply.GetSuccessful() == matches && (matches == 0 || (limit > 0 && matches < limit))
	return result, err
}

var _ retrieval.PurgeProjection = (*Store)(nil)
