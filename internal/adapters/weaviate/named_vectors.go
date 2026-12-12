package weaviate

import (
	"context"
	"errors"
	"net/http"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

// ensureVectors declares the generation's named graphs before a write.
func (s *Store) ensureVectors(ctx context.Context, g content.Generation) error {
	return s.ensureNamedVectors(ctx, g, "", vectorNames{})
}

// A search has already selected one space's names when checking that all
// routes can be ranked together. Still check every graph in each generation.
func (s *Store) ensureNamedVectors(ctx context.Context, g content.Generation, selectedSpace string, selected vectorNames) error {
	if s.vectorsKnown(g, selectedSpace, selected) {
		return nil
	}
	return s.reconcileNamedVectors(ctx, g)
}

func (s *Store) vectorKnown(collection, name string) bool {
	if s.vectors == nil {
		return false
	}
	_, ok := s.vectors.Load(collection + "/" + name)
	return ok
}

func (s *Store) vectorsKnown(g content.Generation, selectedSpace string, selected vectorNames) bool {
	if !g.SpacesProjected {
		// Older generations only reconcile the built-in graph.
		return s.RuntimeIndex == nil || g.SpaceID == "" || s.vectorKnown(g.Collection, legacyVector)
	}
	for _, sp := range g.Spaces {
		names := selected
		if sp.ID != selectedSpace || names.primary == "" {
			names = s.namesForSpace(g, sp.ID)
		}
		if !s.vectorKnown(g.Collection, names.primary) || names.crop != "" && !s.vectorKnown(g.Collection, names.crop) {
			return false
		}
	}
	return true
}

// On a miss, serialize local writers before locking the collection across
// processes. The class PUT must include all earlier schema additions.
func (s *Store) reconcileNamedVectors(ctx context.Context, g content.Generation) error {
	if s.vectorSchema != nil {
		if err := s.vectorSchema.Acquire(ctx, 1); err != nil {
			return err
		}
		defer s.vectorSchema.Release(1)
		if s.vectorsKnown(g, "", vectorNames{}) {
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
	path := "/v1/schema/" + g.Collection
	var class map[string]any
	if _, err := s.call(ctx, http.MethodGet, path, nil, &class); err != nil {
		return err
	}
	configs, _ := class["vectorConfig"].(map[string]any)
	if configs == nil {
		configs = map[string]any{}
	}
	plan := s.planNamedVectors(configs)
	vectors := s.namedVectors(g)
	for _, v := range vectors {
		if err := plan.apply(ctx, v); err != nil {
			return err
		}
	}
	if plan.changed {
		class["vectorConfig"] = configs
		if _, err := s.call(ctx, http.MethodPut, path, class, nil); err != nil {
			return err
		}
		class = nil
		if _, err := s.call(ctx, http.MethodGet, path, nil, &class); err != nil {
			return err
		}
		configs, _ = class["vectorConfig"].(map[string]any)
	}
	if err := plan.check(configs, vectors); err != nil {
		return err
	}
	if s.vectors != nil {
		for _, v := range vectors {
			s.vectors.Store(g.Collection+"/"+v.name, true)
		}
	}
	return nil
}

type namedVector struct {
	name, metric string
	index        *content.VectorIndex
	tuneRescore  bool
}

func (s *Store) namedVectors(g content.Generation) []namedVector {
	spaces := g.Spaces
	if !g.SpacesProjected {
		spaces = []content.GenerationSpace{{ID: g.SpaceID}}
	}
	vectors := make([]namedVector, 0, len(spaces))
	for _, sp := range spaces {
		index, tune := s.runtimeIndex(sp)
		names := s.namesForSpace(g, sp.ID)
		vectors = append(vectors, namedVector{names.primary, sp.Metric, index, tune})
		if names.crop != "" {
			index, tune := s.cropRuntimeIndex(sp)
			vectors = append(vectors, namedVector{names.crop, sp.Metric, index, tune})
		}
	}
	return vectors
}

// A plan lives for one locked schema read. It tracks only settings this
// generation owns, so other graphs and older index formats remain intact.
type namedVectorPlan struct {
	store                          *Store
	configs                        map[string]any
	filterStrategy                 string
	centerRQ1, probed, changed     bool
	filterUpdates                  map[string]bool
	rescoreSettings, querySettings map[string]*content.VectorIndex
}

func (s *Store) planNamedVectors(configs map[string]any) namedVectorPlan {
	p := namedVectorPlan{
		store:           s,
		configs:         configs,
		filterUpdates:   map[string]bool{},
		rescoreSettings: map[string]*content.VectorIndex{},
		querySettings:   map[string]*content.VectorIndex{},
	}
	if s.pathseerSupported.Load() {
		p.filterStrategy = filterPathseer
	}
	p.centerRQ1 = s.rq1CenteringSupported.Load()
	for _, raw := range configs {
		cfg := hnswQueryConfig(raw)
		if cfg["filterStrategy"] == filterPathseer {
			p.filterStrategy = filterPathseer
		}
		if rq, _ := cfg["rq"].(map[string]any); rq["enabled"] == true && rq["bits"] == float64(1) && rq["centering"] == true {
			p.centerRQ1 = true
		}
	}
	return p
}

// Probe at most once, retaining capabilities already visible on the class.
func (p *namedVectorPlan) probe(ctx context.Context) {
	if p.probed {
		return
	}
	p.probed = true
	s := p.store
	s.probeServerCapabilities(ctx)
	if s.pathseerSupported.Load() {
		p.filterStrategy = filterPathseer
	} else if p.filterStrategy == "" {
		p.filterStrategy = filterAcorn
	}
	if s.rq1CenteringSupported.Load() {
		p.centerRQ1 = true
	}
}

func (p *namedVectorPlan) apply(ctx context.Context, v namedVector) error {
	raw, exists := p.configs[v.name]
	cfg := hnswQueryConfig(raw)
	if p.filterStrategy == "" && (!exists || needsPathseer(cfg, filterPathseer)) {
		p.probe(ctx)
	}
	if !exists {
		if !p.centerRQ1 && v.index != nil && v.index.Quantization == content.QuantizationRQ1 {
			p.probe(ctx)
		}
		p.configs[v.name] = vectorConfig(v.metric, v.index, p.filterStrategy, p.centerRQ1)
		p.changed = true
		p.filterUpdates[v.name] = true
		if v.index == nil || v.index.Quantization != content.QuantizationNone {
			p.rescoreSettings[v.name] = v.index
		}
		if v.index != nil {
			p.querySettings[v.name] = v.index
		}
		return nil
	}
	rq, limit, matches := rqSetting(raw, v.index)
	if v.index != nil && v.index.Quantization == content.QuantizationRQ4 && !matches {
		return errors.New("projection named vector requires centered RQ-4")
	}
	if matches && v.tuneRescore {
		p.rescoreSettings[v.name] = v.index
		if rq["rescoreLimit"] != float64(limit) {
			rq["rescoreLimit"] = limit
			p.changed = true
		}
	}
	if needsPathseer(cfg, p.filterStrategy) {
		cfg["filterStrategy"] = p.filterStrategy
		p.filterUpdates[v.name] = true
		p.changed = true
	}
	if cfg != nil && v.index != nil {
		p.querySettings[v.name] = v.index
		if !hnswQuerySettingsMatch(cfg, v.index) {
			applyHNSWQuerySettings(cfg, v.index)
			p.changed = true
		}
	}
	return nil
}

func (p *namedVectorPlan) check(configs map[string]any, vectors []namedVector) error {
	for _, v := range vectors {
		raw, ok := configs[v.name]
		if !ok {
			return errors.New("projection named vector missing")
		}
		if p.filterUpdates[v.name] && hnswQueryConfig(raw)["filterStrategy"] != p.filterStrategy {
			return errors.New("projection named vector HNSW filter strategy differs")
		}
		if index, check := p.rescoreSettings[v.name]; check {
			rq, limit, ok := rqSetting(raw, index)
			if !ok || rq["rescoreLimit"] != float64(limit) {
				return errors.New("projection named vector rescore setting differs")
			}
		}
		if index, check := p.querySettings[v.name]; check {
			cfg := hnswQueryConfig(raw)
			if cfg == nil || !hnswQuerySettingsMatch(cfg, index) {
				return errors.New("projection named vector HNSW query settings differ")
			}
		}
	}
	return nil
}
