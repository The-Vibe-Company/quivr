package pluginhttp

import (
	"maps"
	"slices"
	"sync/atomic"

	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

// LiveRetriever resolves deployment names against the active pipeline plan.
// Each search keeps the same snapshot for its outer and composed profiles.
type LiveRetriever struct {
	live    *plugins.Live
	aliases map[string]string
	current atomic.Pointer[snapshotRetriever]
}

var _ retrieval.SnapshotRouter = (*LiveRetriever)(nil)

func NewLiveRetriever(live *plugins.Live, aliases map[string]string) *LiveRetriever {
	return &LiveRetriever{live: live, aliases: maps.Clone(aliases)}
}

func (l *LiveRetriever) Profiles() []retrieval.Profile {
	return l.Snapshot().Profiles()
}

func (l *LiveRetriever) Resolve(profile string) (retrieval.Ranker, string, bool) {
	return l.Snapshot().Resolve(profile)
}

// Snapshot retains only one compiled profile list. A concurrent reload can
// replace the cache without changing a selection already in use.
func (l *LiveRetriever) Snapshot() retrieval.ProfileRouter {
	previous := l.current.Load()
	set := l.live.Set()
	if previous != nil && previous.set == set {
		return previous
	}
	profiles, err := set.RetrievalProfiles(l.aliases)
	if err != nil {
		// A plan with invalid aliases offers no profiles. Never serve the
		// previous plan's registrations on behalf of its replacement.
		profiles = nil
	}
	next := &snapshotRetriever{set: set, profiles: profiles}
	l.current.CompareAndSwap(previous, next)
	return next
}

type snapshotRetriever struct {
	set      *plugins.PinSet
	profiles plugins.PinnedProfiles
}

func (l *snapshotRetriever) Profiles() []retrieval.Profile {
	out := make([]retrieval.Profile, 0, len(l.profiles))
	for _, p := range l.profiles {
		budget := p.Pin.Manifest.Contributions.Retrieval.Profiles[p.Name]
		out = append(out, retrieval.Profile{Name: p.Name, FullName: p.FullName, Aliases: slices.Clone(p.Aliases),
			Description: budget.Description, MaxLatencyMS: budget.MaxLatencyMS, MaxCostCents: budget.MaxCostCents,
			PluginID: p.Pin.Manifest.ID, PluginVersion: p.Pin.Manifest.Version})
	}
	return out
}

func (l *snapshotRetriever) Resolve(profile string) (retrieval.Ranker, string, bool) {
	p, ok := l.profiles.Resolve(profile)
	if !ok {
		return nil, "", false
	}
	return Retriever{Pin: p.Pin}, p.Name, true
}
