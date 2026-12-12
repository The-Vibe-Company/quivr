package weaviate

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

// legacyVector is the named vector of the built-in space and of every
// generation built before named spaces.
const legacyVector = "semantic_text_v1"

const (
	filterAcorn    = "acorn"
	filterPathseer = "pathseer"
)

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
