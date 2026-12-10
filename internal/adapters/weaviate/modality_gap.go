package weaviate

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"net/url"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
)

// ModalityCenteringMode selects opt-in first-order modality-gap correction
// across corpora sharing one cosine vector space.
type ModalityCenteringMode string

const (
	// ModalityCenteringOff disables modality-gap centering (the default).
	ModalityCenteringOff ModalityCenteringMode = "off"
	// ModalityCenteringFirstOrder applies GR-CLIP-style first-order centering:
	// s' = cos(q, d) - beta * <q_hat, mu_c>.
	ModalityCenteringFirstOrder ModalityCenteringMode = "first_order"
)

const (
	// DefaultModalityCenteringBeta is the default scaling factor on <q_hat, mu_c>.
	DefaultModalityCenteringBeta = 1.0
	// MaxModalityCenteringBeta bounds the first-order correction weight.
	MaxModalityCenteringBeta = 2.0
	// DefaultModalityCenteringSample is the default maximum number of stored
	// vectors read per (space, corpus, generation) to estimate its centroid.
	DefaultModalityCenteringSample = 4096
	// MaxModalityCenteringSample caps per-corpus centroid sampling cost.
	MaxModalityCenteringSample = 65536

	centroidPageSize          = 256
	centroidPageResponseLimit = 16 << 20
	centroidSampleTimeout     = 30 * time.Second
	minCentroidSamples        = 64
	centroidRetryBackoff      = 30 * time.Second
	maxCentroidRetryBackoff   = 30 * time.Minute
	maxCentroidSamplers       = 4
	maxCentroidEntries        = 4096
)

// ModalityCenteringConfig configures opt-in first-order modality-gap centering
// on a Store.
type ModalityCenteringConfig struct {
	Mode   ModalityCenteringMode
	Beta   float64
	Sample int
}

type registeredCenterer struct {
	centerer *modalityCenterer
	cleanup  runtime.Cleanup
}

type centererCleanupArg struct {
	wp       weak.Pointer[Store]
	centerer *modalityCenterer
}

type centererRegistry struct {
	mu      sync.RWMutex
	entries map[weak.Pointer[Store]]registeredCenterer
}

var (
	activeCenterers atomic.Int64
	storeCenterers  = centererRegistry{
		entries: make(map[weak.Pointer[Store]]registeredCenterer),
	}
)

func cleanupCenterer(arg centererCleanupArg) {
	storeCenterers.mu.Lock()
	if cur, ok := storeCenterers.entries[arg.wp]; ok && cur.centerer == arg.centerer {
		delete(storeCenterers.entries, arg.wp)
		activeCenterers.Add(-1)
	}
	storeCenterers.mu.Unlock()
	arg.centerer.cancelOnly()
}

// SetModalityCentering configures opt-in GR-CLIP first-order modality-gap
// centering on s for multi-corpus semantic searches sharing one cosine space.
// Passing ModalityCenteringOff (or an empty Mode) disables centering and stops
// any active background samplers for s. The returned stop function cancels
// background samplers, waits for them to exit, and releases cached centroids.
func (s *Store) SetModalityCentering(cfg ModalityCenteringConfig) func() {
	if s == nil {
		return func() {}
	}
	wp := weak.Make(s)

	var prev *modalityCenterer
	var prevCleanup runtime.Cleanup
	storeCenterers.mu.Lock()
	if cur, ok := storeCenterers.entries[wp]; ok {
		prev = cur.centerer
		prevCleanup = cur.cleanup
		delete(storeCenterers.entries, wp)
		activeCenterers.Add(-1)
	}
	if cfg.Mode != ModalityCenteringFirstOrder {
		storeCenterers.mu.Unlock()
		if prev != nil {
			prevCleanup.Stop()
			prev.close()
		}
		return func() {}
	}
	c := newModalityCenterer(cfg)
	cleanup := runtime.AddCleanup(s, cleanupCenterer, centererCleanupArg{wp: wp, centerer: c})
	storeCenterers.entries[wp] = registeredCenterer{centerer: c, cleanup: cleanup}
	activeCenterers.Add(1)
	storeCenterers.mu.Unlock()

	if prev != nil {
		prevCleanup.Stop()
		prev.close()
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			cleanup.Stop()
			storeCenterers.mu.Lock()
			if cur, ok := storeCenterers.entries[wp]; ok && cur.centerer == c {
				delete(storeCenterers.entries, wp)
				activeCenterers.Add(-1)
			}
			storeCenterers.mu.Unlock()
			c.close()
		})
	}
}

func (s *Store) modalityCenterer() *modalityCenterer {
	if s == nil || activeCenterers.Load() == 0 {
		return nil
	}
	wp := weak.Make(s)
	storeCenterers.mu.RLock()
	reg, ok := storeCenterers.entries[wp]
	storeCenterers.mu.RUnlock()
	if !ok {
		return nil
	}
	return reg.centerer
}

// activeModalityCenterer returns the Store's modality centerer when this
// request is eligible: centering is enabled, the request is a comparable
// semantic search on a cosine space, and at least two distinct corpora are
// being searched. Single-corpus, lexical, hybrid, and mixed-space/metric
// searches return nil.
func (s *Store) activeModalityCenterer(routes []retrieval.Route, q retrieval.Request) *modalityCenterer {
	c := s.modalityCenterer()
	if c == nil || !comparableSemanticScores(routes, q) || !hasDistinctCorpora(routes) {
		return nil
	}
	_, metric := routeSpace(routes[0], q.Space)
	if metric != "cosine" {
		return nil
	}
	return c
}

func hasDistinctCorpora(routes []retrieval.Route) bool {
	if len(routes) < 2 {
		return false
	}
	first := routes[0].CorpusID
	for _, r := range routes[1:] {
		if r.CorpusID != first {
			return true
		}
	}
	return false
}

type centroidSlot struct {
	organization string
	corpusID     string
	spaceID      string
}

type centroidKey struct {
	organization string
	corpusID     string
	generationID string
	collection   string
	spaceID      string
	vectorName   string
}

func (k centroidKey) slot() centroidSlot {
	return centroidSlot{
		organization: k.organization,
		corpusID:     k.corpusID,
		spaceID:      k.spaceID,
	}
}

type modalityCentroid struct {
	mean  []float32
	count int
}

type corpusCentroids struct {
	overall    []float32
	count      int
	byModality map[string]modalityCentroid
}

// dot computes <q_hat, mu> for the requested modalities without allocating.
// When qModalities is empty or the corpus has no projected modality tags, it
// uses the per-(space, corpus) centroid (equivalent for single-modality
// corpora).
func (cc *corpusCentroids) dot(q []float32, invQNorm float64, qModalities []string) (float64, bool) {
	if cc == nil || cc.count == 0 || len(cc.overall) == 0 || len(cc.overall) != len(q) {
		return 0, false
	}
	if len(qModalities) == 0 || len(cc.byModality) == 0 {
		return dotProduct(q, cc.overall) * invQNorm, true
	}
	if len(qModalities) == 1 {
		mc, ok := cc.byModality[qModalities[0]]
		if !ok || mc.count < minCentroidSamples || len(mc.mean) != len(q) {
			return 0, false
		}
		return dotProduct(q, mc.mean) * invQNorm, true
	}
	var weightedSum float64
	var totalWeight int
	for i, mod := range qModalities {
		if slices.Contains(qModalities[:i], mod) {
			continue
		}
		mc, ok := cc.byModality[mod]
		if !ok || mc.count == 0 || len(mc.mean) != len(q) {
			continue
		}
		weightedSum += float64(mc.count) * dotProduct(q, mc.mean)
		totalWeight += mc.count
	}
	if totalWeight < minCentroidSamples {
		return 0, false
	}
	return (weightedSum / float64(totalWeight)) * invQNorm, true
}

type centroidEntry struct {
	centroids  *corpusCentroids
	inFlight   bool
	retryAfter time.Time
	backoff    time.Duration
	lastSeen   atomic.Int64
}

type modalityCenterer struct {
	beta   float64
	sample int

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu            sync.RWMutex
	closed        bool
	activeWorkers int
	entries       map[centroidKey]*centroidEntry
	slots         map[centroidSlot][]centroidKey
}

func newModalityCenterer(cfg ModalityCenteringConfig) *modalityCenterer {
	beta := cfg.Beta
	if math.IsNaN(beta) || math.IsInf(beta, 0) || beta < 0 {
		beta = DefaultModalityCenteringBeta
	} else if beta > MaxModalityCenteringBeta {
		beta = MaxModalityCenteringBeta
	}
	sample := cfg.Sample
	if sample <= 0 {
		sample = DefaultModalityCenteringSample
	} else if sample > MaxModalityCenteringSample {
		sample = MaxModalityCenteringSample
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &modalityCenterer{
		beta:    beta,
		sample:  sample,
		ctx:     ctx,
		cancel:  cancel,
		entries: make(map[centroidKey]*centroidEntry),
		slots:   make(map[centroidSlot][]centroidKey),
	}
}

func (c *modalityCenterer) cancelOnly() {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	c.cancel()
}

func (c *modalityCenterer) close() {
	c.cancelOnly()
	c.wg.Wait()
	c.mu.Lock()
	clear(c.entries)
	clear(c.slots)
	c.mu.Unlock()
}

// offsets captures usable centroids for every route before selecting the search
// path. Misses start background sampling. Even if a sampler finishes during the
// search, this request keeps the ranking path and score scale it started with.
func (c *modalityCenterer) offsets(ctx context.Context, s *Store, routes []retrieval.Route, scope corpus.Scope, q retrieval.Request, offsets []float64) bool {
	if c.sample < minCentroidSamples || (len(q.Vector) == 0 && q.Pending == nil) {
		return false
	}
	space, _ := routeSpace(routes[0], q.Space)
	var centroids [maxTenantSearches]*corpusCentroids
	allReady := true
	for i, route := range routes {
		key := centroidKey{
			organization: scope.Organization,
			corpusID:     route.CorpusID,
			generationID: route.Generation.ID,
			collection:   route.Generation.Collection,
			spaceID:      space,
			vectorName:   s.VectorName(route.Generation, space),
		}
		centroids[i] = c.centroidsOrTrigger(s, key, route)
		allReady = allReady && centroids[i] != nil
	}
	if !allReady {
		return false
	}
	qVec, err := q.QueryVector(ctx)
	if err != nil {
		return false
	}
	invNorm, ok := inverseL2Norm(qVec)
	if !ok {
		return false
	}
	for i, cc := range centroids[:len(routes)] {
		dot, ready := cc.dot(qVec, invNorm, q.Modalities)
		if !ready {
			return false
		}
		offsets[i] = c.beta * dot
	}
	return true
}

func applyCentroidOffsets(results [][]content.Candidate, offsets []float64) {
	for i, rows := range results {
		if offsets[i] == 0 {
			continue
		}
		for j := range rows {
			rows[j].Score -= offsets[i]
		}
	}
}

func (c *modalityCenterer) centroidsOrTrigger(s *Store, key centroidKey, route retrieval.Route) *corpusCentroids {
	c.mu.RLock()
	entry := c.entries[key]
	if entry != nil && entry.centroids != nil {
		entry.lastSeen.Store(time.Now().UnixNano())
		cc := entry.centroids
		c.mu.RUnlock()
		return cc
	}
	c.mu.RUnlock()

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	now := time.Now()
	entry = c.entries[key]
	if entry == nil {
		slot := key.slot()
		if keys := c.slots[slot]; len(keys) == 2 && !c.evictLocked(slices.Values(keys)) {
			// Both generations are sampling. Let their work finish.
			return nil
		}
		if len(c.entries) >= maxCentroidEntries {
			c.evictLocked(maps.Keys(c.entries))
		}
		entry = &centroidEntry{}
		c.entries[key] = entry
		c.slots[slot] = append(c.slots[slot], key)
	}
	entry.lastSeen.Store(now.UnixNano())
	if entry.centroids != nil {
		return entry.centroids
	}
	if !entry.inFlight && !now.Before(entry.retryAfter) && c.activeWorkers < maxCentroidSamplers {
		entry.inFlight = true
		c.activeWorkers++
		c.wg.Add(1)
		go c.sampleAsync(s, key, route)
	}
	return nil
}

// evictLocked drops the least-recently-seen non-in-flight entry among keys.
// Caller holds c.mu.
func (c *modalityCenterer) evictLocked(keys iter.Seq[centroidKey]) bool {
	var oldestKey centroidKey
	var oldestTime int64
	found := false
	for k := range keys {
		e := c.entries[k]
		if e.inFlight {
			continue
		}
		lastSeen := e.lastSeen.Load()
		if !found || lastSeen < oldestTime {
			oldestKey = k
			oldestTime = lastSeen
			found = true
		}
	}
	if !found {
		return false
	}
	delete(c.entries, oldestKey)
	slot := oldestKey.slot()
	remaining := c.slots[slot]
	i := slices.Index(remaining, oldestKey)
	remaining = slices.Delete(remaining, i, i+1)
	if len(remaining) == 0 {
		delete(c.slots, slot)
	} else {
		c.slots[slot] = remaining
	}
	return true
}

func (c *modalityCenterer) sampleAsync(s *Store, key centroidKey, route retrieval.Route) {
	defer c.wg.Done()

	var (
		cc  *corpusCentroids
		err error
	)
	func() {
		defer func() {
			if r := recover(); r != nil {
				logRecoveredPanic(c.ctx, "modality_centroid_sample", r)
				err = retrieval.ErrUnavailable
			}
		}()
		sampleCtx, cancel := context.WithTimeout(c.ctx, centroidSampleTimeout)
		defer cancel()
		cc, err = s.sampleRouteCentroids(sampleCtx, key, route, c.sample)
	}()

	c.mu.Lock()
	defer c.mu.Unlock()
	c.activeWorkers--

	entry := c.entries[key] // In-flight entries cannot be evicted.
	entry.inFlight = false
	if c.closed {
		return
	}
	if err != nil {
		slog.Warn("modality centroid sampling failed",
			"component", "weaviate",
			"corpus_id", key.corpusID,
			"generation_id", key.generationID,
			"space_id", key.spaceID,
			"error", err,
		)
	}
	if err != nil || cc == nil || cc.count < minCentroidSamples {
		entry.backoff = min(maxCentroidRetryBackoff, max(centroidRetryBackoff, 2*entry.backoff))
		entry.retryAfter = time.Now().Add(entry.backoff)
		return
	}
	entry.centroids = cc
}

type sampledObject struct {
	id           string
	organization string
	corpusID     string
	generationID string
	modality     string
	vector       []float32
}

// sampleRouteCentroids reads only vectors belonging to this route. Native
// tenants support cursor pagination. Shared collections page by UUID within
// a server-side route filter because Weaviate cannot combine where and after.
func (s *Store) sampleRouteCentroids(ctx context.Context, key centroidKey, route retrieval.Route, sample int) (*corpusCentroids, error) {
	if !className.MatchString(key.collection) || key.organization == "" || key.corpusID == "" || key.generationID == "" {
		return nil, errors.New("invalid projection route")
	}
	tctx, err := tenantContext(ctx, key.collection, key.organization, key.corpusID, key.generationID)
	if err != nil {
		return nil, err
	}
	var where filter
	vectorField := "vectors{" + key.vectorName + "}"
	shared := key.collection != InitialCollection
	if shared {
		where = and(equal("organization", key.organization), equal("corpusId", key.corpusID), equal("generationId", key.generationID))
		if s.grpc == nil && key.vectorName == legacyVector {
			// Older REST collections can have an unnamed default vector.
			var schema struct {
				VectorConfig map[string]json.RawMessage `json:"vectorConfig"`
			}
			if _, err := s.call(tctx, http.MethodGet, "/v1/schema/"+key.collection, nil, &schema); err != nil {
				return nil, err
			}
			if len(schema.VectorConfig) == 0 {
				vectorField = "vector"
			}
		}
	}

	acc := newCentroidAccumulator()
	maxScanned := max(sample*4, DefaultModalityCenteringSample)
	scanned := 0
	// A sharded generation places Versions uniformly, so reading its
	// sub-tenants in turn within one budget samples the whole generation.
	shards := generationShardCount(route.Generation)
	for shard := range shards {
		if acc.total >= sample || scanned >= maxScanned {
			break
		}
		if shards > 1 {
			if tctx, err = shardContext(ctx, key.collection, key.organization, key.corpusID, key.generationID, shards, shard); err != nil {
				return nil, err
			}
		}
		if scanned, err = s.sampleTenantCentroids(tctx, key, route, sample, maxScanned, scanned, where, shared, vectorField, acc); err != nil {
			return nil, err
		}
	}
	return acc.build(), nil
}

// sampleTenantCentroids pages vectors of tctx's tenant into acc until the
// sample or the scan budget is reached, and returns the objects scanned so
// far, counting the scanned objects it started with.
func (s *Store) sampleTenantCentroids(tctx context.Context, key centroidKey, route retrieval.Route, sample, maxScanned, scanned int, where filter, shared bool, vectorField string, acc *centroidAccumulator) (int, error) {
	after := ""
	for scanned < maxScanned && acc.total < sample {
		if err := tctx.Err(); err != nil {
			return scanned, err
		}
		remaining := sample - acc.total
		pageFilter := where
		if shared && after != "" {
			// The inclusive lower bound can repeat the last row. Reserve
			// room for it without counting it toward the vector sample.
			pageFilter = and(where, filter{
				operator: pb.Filters_OPERATOR_GREATER_THAN_EQUAL,
				field:    "id", jsonKey: "valueText", value: after,
			})
			remaining++
		}
		limit := min(centroidPageSize, remaining, maxScanned-scanned)
		var page []sampledObject
		var err error
		switch {
		case s.grpc != nil:
			page, err = s.grpcSamplePage(tctx, key, pageFilter, route.Generation.ModalityProjected, after, limit)
		case shared:
			page, err = s.graphqlSamplePage(tctx, key, pageFilter, route.Generation.ModalityProjected, vectorField, limit)
		default:
			page, err = s.restSamplePage(tctx, key, route.Generation.ModalityProjected, after, limit)
		}
		if err != nil {
			return scanned, err
		}
		scanned += len(page)
		for _, obj := range page {
			if shared {
				if obj.organization != key.organization || obj.corpusID != key.corpusID || obj.generationID != key.generationID || obj.id == "" {
					return scanned, errors.New("projection sample outside route")
				}
				if obj.id == after {
					continue
				}
			}
			if acc.add(obj.vector, obj.modality) && acc.total == sample {
				break
			}
		}
		if len(page) < limit {
			break
		}
		lastID := page[len(page)-1].id
		if lastID == "" || lastID == after {
			break
		}
		after = lastID
	}
	return scanned, nil
}

func (s *Store) grpcSamplePage(ctx context.Context, key centroidKey, where filter, modalityProjected bool, after string, limit int) ([]sampledObject, error) {
	shared := where.operator != 0
	var props []string
	if shared {
		props = append(props, "organization", "corpusId", "generationId")
	}
	if modalityProjected {
		props = append(props, modalityProperty)
	}
	req := &pb.SearchRequest{
		Collection:  key.collection,
		Limit:       uint32(limit),
		Uses_127Api: true,
		Metadata: &pb.MetadataRequest{
			Uuid:    true,
			Vectors: []string{key.vectorName},
		},
	}
	req.Properties = &pb.PropertiesRequest{NonRefProperties: props}
	if shared {
		req.Filters = where.proto()
		req.SortBy = []*pb.SortBy{{Path: []string{"id"}, Ascending: true}}
	} else {
		req.After = after
	}
	results, err := s.grpcSearch(ctx, req, telemetry.OpRead, centroidPageResponseLimit, false)
	if err != nil {
		return nil, err
	}
	out := make([]sampledObject, 0, len(results))
	for _, res := range results {
		m := res.GetMetadata()
		id := m.GetId()
		if raw := m.GetIdAsBytes(); len(raw) == 16 {
			id = fmt.Sprintf("%x-%x-%x-%x-%x", raw[:4], raw[4:6], raw[6:8], raw[8:10], raw[10:])
		}
		var vec []float32
		for _, v := range m.GetVectors() {
			if v.GetName() != key.vectorName {
				continue
			}
			if v.GetType() != pb.Vectors_VECTOR_TYPE_SINGLE_FP32 && v.GetType() != pb.Vectors_VECTOR_TYPE_UNSPECIFIED {
				continue
			}
			vec = decodeFP32Vector(v.GetVectorBytes())
			break
		}
		fields := res.GetProperties().GetNonRefProps().GetFields()
		item := sampledObject{
			id:     id,
			vector: vec,
		}
		if shared {
			item.organization = fields["organization"].GetTextValue()
			item.corpusID = fields["corpusId"].GetTextValue()
			item.generationID = fields["generationId"].GetTextValue()
		}
		if modalityProjected {
			item.modality = fields[modalityProperty].GetTextValue()
		}
		out = append(out, item)
	}
	return out, nil
}

func (s *Store) graphqlSamplePage(ctx context.Context, key centroidKey, where filter, modalityProjected bool, vectorField string, limit int) ([]sampledObject, error) {
	fields := "organization corpusId generationId"
	if modalityProjected {
		fields += " " + modalityProperty
	}
	query := fmt.Sprintf(`{Get{%s(%ssort:[{path:["id"],order:asc}],limit:%d){%s _additional{id %s}}}}`,
		key.collection, where.graphql(), limit, fields, vectorField)
	var resp struct {
		Data struct {
			Get map[string][]struct {
				Organization string
				CorpusID     string `json:"corpusId"`
				GenerationID string `json:"generationId"`
				Modality     string
				Additional   struct {
					ID      string
					Vector  []float32
					Vectors map[string][]float32
				} `json:"_additional"`
			}
		}
		Errors []json.RawMessage
	}
	if _, err := s.callLimit(ctx, http.MethodPost, "/v1/graphql", map[string]string{"query": query}, &resp, centroidPageResponseLimit); err != nil {
		return nil, err
	}
	if len(resp.Errors) != 0 {
		return nil, errors.New("projection sample query failed")
	}
	rows := resp.Data.Get[key.collection]
	out := make([]sampledObject, 0, len(rows))
	for _, row := range rows {
		vec := row.Additional.Vector
		if vectorField != "vector" {
			vec = row.Additional.Vectors[key.vectorName]
		}
		out = append(out, sampledObject{
			id: row.Additional.ID, vector: vec, modality: row.Modality,
			organization: row.Organization, corpusID: row.CorpusID, generationID: row.GenerationID,
		})
	}
	return out, nil
}

func (s *Store) restSamplePage(ctx context.Context, key centroidKey, modalityProjected bool, after string, limit int) ([]sampledObject, error) {
	path := "/v1/objects?class=" + key.collection + "&limit=" + strconv.Itoa(limit) + "&include=vector"
	if after != "" {
		path += "&after=" + url.QueryEscape(after)
	}
	path = tenantPath(ctx, path)

	var resp struct {
		Objects []struct {
			ID         string               `json:"id"`
			Properties map[string]any       `json:"properties"`
			Vectors    map[string][]float32 `json:"vectors"`
			Vector     []float32            `json:"vector"`
		} `json:"objects"`
	}
	if _, err := s.callLimit(ctx, http.MethodGet, path, nil, &resp, centroidPageResponseLimit); err != nil {
		return nil, err
	}
	out := make([]sampledObject, 0, len(resp.Objects))
	for _, obj := range resp.Objects {
		vec := obj.Vectors[key.vectorName]
		if len(vec) == 0 && key.vectorName == legacyVector && len(obj.Vector) > 0 {
			vec = obj.Vector
		}
		item := sampledObject{
			id:     obj.ID,
			vector: vec,
		}
		if modalityProjected && obj.Properties != nil {
			item.modality, _ = obj.Properties[modalityProperty].(string)
		}
		out = append(out, item)
	}
	return out, nil
}

func decodeFP32Vector(raw []byte) []float32 {
	if len(raw) == 0 || len(raw)%4 != 0 {
		return nil
	}
	n := len(raw) / 4
	vec := make([]float32, n)
	for i := range n {
		vec[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[4*i:]))
	}
	return vec
}

type centroidAccumulator struct {
	dim        int
	total      int
	overallSum []float64
	modSums    map[string][]float64
	modCounts  map[string]int
}

func newCentroidAccumulator() *centroidAccumulator {
	return &centroidAccumulator{
		modSums:   make(map[string][]float64),
		modCounts: make(map[string]int),
	}
}

func (a *centroidAccumulator) add(vec []float32, modality string) bool {
	if len(vec) == 0 {
		return false
	}
	invNorm, ok := inverseL2Norm(vec)
	if !ok {
		return false
	}
	if a.dim == 0 {
		a.dim = len(vec)
		a.overallSum = make([]float64, a.dim)
	} else if len(vec) != a.dim {
		return false
	}
	a.total++
	for i, v := range vec {
		a.overallSum[i] += float64(v) * invNorm
	}
	if modality != "" {
		ms := a.modSums[modality]
		if ms == nil {
			ms = make([]float64, a.dim)
			a.modSums[modality] = ms
		}
		a.modCounts[modality]++
		for i, v := range vec {
			ms[i] += float64(v) * invNorm
		}
	}
	return true
}

func (a *centroidAccumulator) build() *corpusCentroids {
	if a.total == 0 || a.dim == 0 {
		return nil
	}
	overall := make([]float32, a.dim)
	invTotal := 1.0 / float64(a.total)
	for i, sum := range a.overallSum {
		overall[i] = float32(sum * invTotal)
	}
	var byMod map[string]modalityCentroid
	if len(a.modCounts) > 0 {
		byMod = make(map[string]modalityCentroid, len(a.modCounts))
		for mod, count := range a.modCounts {
			if count == 0 {
				continue
			}
			sums := a.modSums[mod]
			mean := make([]float32, a.dim)
			invCount := 1.0 / float64(count)
			for i, sum := range sums {
				mean[i] = float32(sum * invCount)
			}
			byMod[mod] = modalityCentroid{mean: mean, count: count}
		}
	}
	return &corpusCentroids{
		overall:    overall,
		count:      a.total,
		byModality: byMod,
	}
}

func inverseL2Norm(vec []float32) (float64, bool) {
	var sum float64
	for _, v := range vec {
		f := float64(v)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		sum += f * f
	}
	if sum == 0 || math.IsNaN(sum) || math.IsInf(sum, 0) {
		return 0, false
	}
	return 1.0 / math.Sqrt(sum), true
}

func dotProduct(a, b []float32) float64 {
	var sum float64
	for i := range a {
		sum += float64(a[i]) * float64(b[i])
	}
	return sum
}
