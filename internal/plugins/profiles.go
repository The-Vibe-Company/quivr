package plugins

import (
	"fmt"
	"slices"
	"sort"
	"strings"
)

// PinnedProfile is a plugin-local profile and its deployment names.
type PinnedProfile struct {
	Pin            *Pin
	Name, FullName string
	Aliases        []string
}

// PinnedProfiles is the ordered list of profiles and aliases for one plan.
type PinnedProfiles []PinnedProfile

// Resolve selects the deployment alias or full name in this plan.
func (profiles PinnedProfiles) Resolve(profile string) (PinnedProfile, bool) {
	if profile == "" {
		profile = DefaultProfile
	}
	for _, p := range profiles {
		if p.FullName == profile || slices.Contains(p.Aliases, profile) {
			return p, true
		}
	}
	return PinnedProfile{}, false
}

// RetrievalProfiles resolves deployment aliases against all installed profiles.
// A single plugin without a map retains its profile names as aliases. Multiple
// plugins require an explicit map containing default. Full names always resolve.
func (s *PinSet) RetrievalProfiles(aliases map[string]string) (PinnedProfiles, error) {
	pins := s.Retrievals()
	if aliases == nil && len(pins) > 1 {
		pluginIDs := make([]string, 0, len(pins))
		available := make([]string, 0, len(pins)*2)
		for _, pin := range pins {
			pluginIDs = append(pluginIDs, pin.Manifest.ID)
			for _, name := range pin.Manifest.Contributions.Retrieval.ProfileNames() {
				available = append(available, pin.Manifest.ID+"/"+name)
			}
		}
		sort.Strings(pluginIDs)
		sort.Strings(available)
		example := ""
		if len(available) > 0 {
			example = fmt.Sprintf(`; example: {"default": %q}`, available[0])
		}
		return nil, fmt.Errorf("retrieval.profiles must map default to plugin/profile when several retrieval plugins are pinned (pinned: %s; available: %s%s)", strings.Join(pluginIDs, ", "), strings.Join(available, ", "), example)
	}
	if aliases != nil && aliases["default"] == "" {
		return nil, fmt.Errorf("retrieval.profiles must contain default")
	}
	out := PinnedProfiles{}
	byName := map[string]int{}
	for _, pin := range pins {
		for _, name := range pin.Manifest.Contributions.Retrieval.ProfileNames() {
			full := pin.Manifest.ID + "/" + name
			byName[full] = len(out)
			out = append(out, PinnedProfile{Pin: pin, Name: name, FullName: full, Aliases: []string{}})
		}
	}
	if aliases == nil && len(pins) == 1 {
		if _, ok := pins[0].Manifest.Contributions.Retrieval.Profiles[DefaultProfile]; !ok {
			return nil, fmt.Errorf("retrieval.profiles must map default to plugin/profile when the retrieval plugin declares no default profile")
		}
		aliases = map[string]string{}
		for _, p := range out {
			aliases[p.Name] = p.FullName
		}
	}
	for _, alias := range sortedProfileAliases(aliases) {
		if strings.TrimSpace(alias) != alias || alias == "" || strings.Contains(alias, "/") {
			return nil, fmt.Errorf("retrieval.profiles alias %q must be a nonempty short name without a slash", alias)
		}
		target := aliases[alias]
		i, ok := byName[target]
		if !ok {
			return nil, fmt.Errorf("retrieval.profiles[%q] names unknown profile %q", alias, target)
		}
		out[i].Aliases = append(out[i].Aliases, alias)
	}
	sort.Slice(out, func(i, j int) bool {
		left, right := false, false
		for _, a := range out[i].Aliases {
			left = left || a == "default"
		}
		for _, a := range out[j].Aliases {
			right = right || a == "default"
		}
		if left != right {
			return left
		}
		return out[i].FullName < out[j].FullName
	})
	return out, nil
}

func sortedProfileAliases(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
