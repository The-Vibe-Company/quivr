package weaviate

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

// legacyVector is the named vector of the built-in space and of every
// generation built before named spaces.
const legacyVector = "semantic_text_v1"

const (
	filterAcorn    = "acorn"
	filterPathseer = "pathseer"
)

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

// Bootstrap owns only the legacy default vector. Other named vectors
// require their generation's recorded settings, reconciled by ensureVectors.
func (s *Store) reconcileLegacyVector(ctx context.Context, collection string, existing collectionSchema) error {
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
	if !needRescore && !needQuerySettings && !needFilter {
		return nil
	}
	var class map[string]any
	if _, err := s.call(ctx, "GET", "/v1/schema/"+collection, nil, &class); err != nil {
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
	if _, err := s.call(ctx, "PUT", "/v1/schema/"+collection, class, nil); err != nil {
		return err
	}
	if _, err := s.call(ctx, "GET", "/v1/schema/"+collection, nil, &existing); err != nil {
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
	return nil
}
