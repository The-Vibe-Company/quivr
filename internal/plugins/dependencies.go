package plugins

import (
	"fmt"
	"slices"
)

// CodePluginDependency reports a missing, incompatible or looping dependency.
const CodePluginDependency = "plugin_dependency"

// MaxProfileDepth includes the outer search and its dependency.
const MaxProfileDepth = 2

// RequiresProfile reports whether a manifest declares the full profile name.
func (m *Manifest) RequiresProfile(name string) bool {
	for _, r := range m.Requires {
		for _, p := range r.Profiles {
			if name == r.Plugin+"/"+p {
				return true
			}
		}
	}
	return false
}

// SupportsSearchBudget reports whether new budget fields are safe on the wire.
// Declared dependencies require feature-capable discovery. Without them, a wide
// compatibility range may still describe an older running implementation.
func (m *Manifest) SupportsSearchBudget() bool {
	r, err := ParseRange(m.Compatibility.PluginAPI)
	if err != nil {
		return false
	}
	version, ok := NegotiatePluginAPI(r)
	if !ok || !ResolveAPI(version).Speaks(FeatureProfileCandidates) {
		return false
	}
	if len(m.Requires) > 0 {
		return true
	}
	for _, version := range SupportedPluginAPIVersions {
		v, _ := ParseVersion(version)
		if r.Contains(v) && !ResolveAPI(version).Speaks(FeatureProfileCandidates) {
			return false
		}
	}
	return true
}

// StrictAPI resolves the features safe to send to every implementation
// admitted by the manifest. Plugin API features accumulate, so the oldest
// supported version in the range defines that set.
func (m *Manifest) StrictAPI() API {
	if m == nil {
		return API{}
	}
	r, err := ParseRange(m.Compatibility.PluginAPI)
	if err != nil {
		return API{}
	}
	return strictAPI(r)
}

func strictAPI(r Range) API {
	for _, version := range SupportedPluginAPIVersions {
		v, _ := ParseVersion(version)
		if r.Contains(v) {
			return ResolveAPI(version)
		}
	}
	return API{}
}

func (m *Manifest) strictlySpeaks(feature Feature) bool {
	return m.StrictAPI().Speaks(feature)
}

// SupportsCoverageSnapshots requires the declared range to exclude older
// implementations whose request schemas reject snapshot metadata.
func (m *Manifest) SupportsCoverageSnapshots() bool {
	return m.strictlySpeaks(FeatureCoverageSnapshots)
}

// SupportsMultiPartSegments requires the declared range to exclude older
// retrieval candidate schemas that reject source ranges.
func (m *Manifest) SupportsMultiPartSegments() bool {
	return m.strictlySpeaks(FeatureMultiPartSegments)
}

// SupportsMultimodalIngestion requires the declared range to exclude older
// retrieval candidate schemas that reject segment region metadata.
func (m *Manifest) SupportsMultimodalIngestion() bool {
	return m.strictlySpeaks(FeatureMultimodalIngestion)
}

// SupportsDeepCandidatePools requires the declared range to exclude older
// retrieval request schemas whose candidate arrays cap at 100 items.
func (m *Manifest) SupportsDeepCandidatePools() bool {
	return m.strictlySpeaks(FeatureDeepCandidatePools)
}

// SupportsRichRetrievalCandidates requires the declared range to exclude older
// retrieval request schemas that reject candidate title, common_metadata,
// passage_ordinal, total_passages, or lead_passage fields.
func (m *Manifest) SupportsRichRetrievalCandidates() bool {
	return m.strictlySpeaks(FeatureRichRetrievalCandidates)
}

// SupportsMultimodalRetrieval requires the declared range to exclude older
// retrieval request schemas that reject query modality, query_blob_id, scope
// and filter modalities, or candidate modality.
func (m *Manifest) SupportsMultimodalRetrieval() bool {
	return m.strictlySpeaks(FeatureMultimodalRetrieval)
}

// SupportsCandidateThumbnails requires the declared range to exclude older
// retrieval request schemas that reject a candidate request's thumbnails or a
// candidate's thumbnail.
func (m *Manifest) SupportsCandidateThumbnails() bool {
	return m.strictlySpeaks(FeatureCandidateThumbnails)
}

// SupportsRegionFilters requires the declared range to exclude older
// search response schemas that reject region label filters.
func (m *Manifest) SupportsRegionFilters() bool {
	return m.strictlySpeaks(FeatureRegionFilters)
}

// SupportsKeywordMatch requires the declared range to exclude older search
// response schemas that reject a keyword match operator.
func (m *Manifest) SupportsKeywordMatch() bool {
	return m.strictlySpeaks(FeatureKeywordMatch)
}

// SupportsQueryTargetModalities requires the declared range to exclude older
// embed_query request schemas that reject target modalities.
func (m *Manifest) SupportsQueryTargetModalities() bool {
	return m.strictlySpeaks(FeatureQueryTargetModalities)
}

// SupportsDepictedPersons requires the declared range to exclude older
// retrieval request schemas whose common metadata rejects persons.
func (m *Manifest) SupportsDepictedPersons() bool {
	return m.strictlySpeaks(FeatureDepictedPersons)
}

// SupportsMultimodalQuery requires the declared range to exclude older
// embed_query request schemas that reject an image query.
func (m *Manifest) SupportsMultimodalQuery() bool {
	return m.strictlySpeaks(FeatureMultimodalQuery)
}

func dependencyIssues(pins []*Pin) []Issue {
	byID := map[string]*Pin{}
	for _, p := range pins {
		byID[p.Manifest.ID] = p
	}
	var issues []Issue
	for i, p := range pins {
		for j, r := range p.Manifest.Requires {
			path := fmt.Sprintf("/plugins/%d/manifest/requires/%d", i, j)
			add := func(message string) {
				issues = append(issues, Issue{Code: CodePluginDependency, Path: path, PluginID: p.Manifest.ID, PluginVersion: p.Manifest.Version, Message: message})
			}
			dep := byID[r.Plugin]
			if dep == nil {
				add(fmt.Sprintf("%s requires %s; install it before activating this plugin", p.Manifest.ID, r.Plugin))
				continue
			}
			v, ve := ParseVersion(dep.Manifest.Version)
			ran, re := ParseRange(r.Version)
			if ve != nil || re != nil || !ran.Contains(v) {
				add(fmt.Sprintf("%s requires %s %s; installed version is %s", p.Manifest.ID, r.Plugin, r.Version, dep.Manifest.Version))
			}
			for _, name := range r.Profiles {
				profiles := retrievalOf(&dep.Manifest)
				if profiles == nil {
					add(fmt.Sprintf("%s provides no retrieval profiles", r.Plugin))
					break
				}
				if _, ok := profiles.Profiles[name]; !ok {
					add(fmt.Sprintf("%s does not declare required profile %q", r.Plugin, name))
				}
			}
		}
	}
	if len(issues) > 0 {
		return issues
	}
	// A bounded walk from every root also checks shared subgraphs at their
	// deepest occurrence, independent of installation order.
	var walk func(string, []string) string
	walk = func(id string, path []string) string {
		if slices.Contains(path, id) {
			return fmt.Sprintf("dependency cycle: %v -> %s", path, id)
		}
		if len(path) >= MaxProfileDepth {
			return fmt.Sprintf("dependency depth exceeds %d profile levels: %v -> %s", MaxProfileDepth, path, id)
		}
		for _, r := range byID[id].Manifest.Requires {
			if issue := walk(r.Plugin, append(slices.Clone(path), id)); issue != "" {
				return issue
			}
		}
		return ""
	}
	for i, p := range pins {
		if issue := walk(p.Manifest.ID, nil); issue != "" {
			issues = append(issues, Issue{Code: CodePluginDependency, Path: fmt.Sprintf("/plugins/%d/manifest/requires", i), PluginID: p.Manifest.ID, PluginVersion: p.Manifest.Version, Message: issue})
		}
	}
	return issues
}
