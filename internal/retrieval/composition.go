package retrieval

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
)

// Keep time for the caller to consume candidates and finish its own round.
const profileReturnMargin = 10 * time.Millisecond

type profileSpend struct {
	max           float64
	cost, ownCost plugins.SearchCost
	usage         ProfileUsage
}

const searchChainInlineCap = 4

type corpusIDSet struct {
	inline   [searchChainInlineCap]string
	n        int
	overflow map[string]struct{}
}

func (s *corpusIDSet) addRoutes(routes []Route) {
	if s.overflow == nil && s.n == 0 && len(routes) > len(s.inline) {
		s.overflow = make(map[string]struct{}, len(routes))
	}
	if s.overflow != nil {
		for _, route := range routes {
			s.overflow[route.CorpusID] = struct{}{}
		}
		return
	}
	for idx, route := range routes {
		id := route.CorpusID
		dup := false
		for i := 0; i < s.n; i++ {
			if s.inline[i] == id {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		if s.n < len(s.inline) {
			s.inline[s.n] = id
			s.n++
			continue
		}
		s.overflow = make(map[string]struct{}, s.n+len(routes)-idx)
		for i := 0; i < s.n; i++ {
			s.overflow[s.inline[i]] = struct{}{}
		}
		s.overflow[id] = struct{}{}
		for _, rem := range routes[idx+1:] {
			s.overflow[rem.CorpusID] = struct{}{}
		}
		return
	}
}

func (s *corpusIDSet) has(id string) bool {
	if s.overflow != nil {
		_, ok := s.overflow[id]
		return ok
	}
	for i := 0; i < s.n; i++ {
		if s.inline[i] == id {
			return true
		}
	}
	return false
}

type searchChain struct {
	mu                sync.Mutex
	profiles          []*profileSpend
	profileBuf        [2]*profileSpend
	paidCalls         int
	totalCost         plugins.SearchCost
	enforce           bool
	degraded          map[string]struct{}
	vectors           corpusIDSet
	visibleCandidates map[content.Candidate]struct{}
	// Resolved before the first ranker round, then shared by composed
	// profiles and fallback for the same corpus routes.
	covered []routeCoverage
}

func (c *searchChain) setEnforce(enforce bool) {
	c.mu.Lock()
	c.enforce = enforce
	c.mu.Unlock()
}

// Invocations are append-only. A profile can run more than once, so its
// position, rather than its name, identifies it in a usage snapshot.
func (c *searchChain) addProfile(spend *profileSpend) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.profiles == nil {
		c.profiles = c.profileBuf[:0]
	}
	c.profiles = append(c.profiles, spend)
	return len(c.profiles) - 1
}

func (c *searchChain) setRounds(spend *profileSpend, rounds int) {
	c.mu.Lock()
	spend.usage.Rounds = rounds
	c.mu.Unlock()
}

func (c *searchChain) addDegraded(routes []Route) {
	if len(routes) == 0 {
		return
	}
	c.mu.Lock()
	if c.degraded == nil {
		c.degraded = make(map[string]struct{}, len(routes))
	}
	for _, route := range routes {
		c.degraded[route.CorpusID] = struct{}{}
	}
	c.mu.Unlock()
}

func (c *searchChain) addVectors(routes []Route) {
	if len(routes) == 0 {
		return
	}
	c.mu.Lock()
	c.vectors.addRoutes(routes)
	c.mu.Unlock()
}

func (c *searchChain) hasVisibleCandidates() bool {
	c.mu.Lock()
	has := c.visibleCandidates != nil
	c.mu.Unlock()
	return has
}

func (c *searchChain) addVisibleCandidate(candidate content.Candidate) {
	c.mu.Lock()
	if c.visibleCandidates != nil {
		c.visibleCandidates[candidate] = struct{}{}
	}
	c.mu.Unlock()
}

func (c *searchChain) snapshotUsage() (paidCalls int, costCents float64, profiles []ProfileUsage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	profiles = make([]ProfileUsage, 0, len(c.profiles))
	for _, f := range c.profiles {
		profiles = append(profiles, f.usage)
	}
	return c.paidCalls, c.totalCost.Cents(), profiles
}

func (c *searchChain) degradations() []Degradation {
	c.mu.Lock()
	if len(c.degraded) == 0 {
		c.mu.Unlock()
		return nil
	}
	ids := make([]string, 0, len(c.degraded))
	for id := range c.degraded {
		if !c.vectors.has(id) {
			ids = append(ids, id)
		}
	}
	c.mu.Unlock()
	if len(ids) == 0 {
		return nil
	}
	if len(ids) > 1 {
		slices.Sort(ids)
	}
	return []Degradation{{Reason: DegradationVectorsUnavailable, CorpusIDs: ids}}
}

func appendDegradation(existing []Degradation, reason string, routes []Route) []Degradation {
	if len(routes) == 0 {
		return existing
	}
	for i := range existing {
		if existing[i].Reason == reason {
			return existing
		}
	}
	if len(routes) == 1 {
		if routes[0].CorpusID == "" {
			return existing
		}
		return append(existing, Degradation{Reason: reason, CorpusIDs: []string{routes[0].CorpusID}})
	}
	ids := make([]string, 0, len(routes))
	for _, r := range routes {
		if r.CorpusID != "" {
			ids = append(ids, r.CorpusID)
		}
	}
	if len(ids) == 0 {
		return existing
	}
	if len(ids) > 1 {
		slices.Sort(ids)
		ids = slices.Compact(ids)
	}
	return append(existing, Degradation{Reason: reason, CorpusIDs: ids})
}

func (c *searchChain) remainingCost(frames []*profileSpend) float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	remaining := math.Inf(1)
	for _, f := range frames {
		remaining = min(remaining, max(0, f.max-f.cost.Cents()))
	}
	return remaining
}

func (c *searchChain) record(frames []*profileSpend, u *plugins.SearchUsage) error {
	if u == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	own := frames[len(frames)-1]
	own.usage.PaidCalls += u.PaidCalls
	own.ownCost.Add(u.CostCents)
	own.usage.CostCents = own.ownCost.Cents()
	c.paidCalls += u.PaidCalls
	c.totalCost.Add(u.CostCents)
	for _, f := range frames {
		f.cost.Add(u.CostCents)
		if c.enforce && f.cost.Exceeds(f.max) {
			return fmt.Errorf("%w: %s for %s", ErrPluginInvalid, plugins.CodeOverBudget, f.usage.Profile)
		}
	}
	return nil
}

func (sv *server) serveProfile(ctx context.Context, q Request, c plugins.CandidateRequest) ([]plugins.Candidate, *Result, Phases, error) {
	if len(sv.frames) >= plugins.MaxProfileDepth || c.Profile == nil || !sv.s.Ranker.Manifest().RequiresProfile(c.Profile.Name) {
		return nil, nil, Phases{}, fmt.Errorf("%w: %s or depth exceeds %d", ErrPluginInvalid, plugins.CodePluginDependency, plugins.MaxProfileDepth)
	}
	ranker, local, ok := sv.s.resolveProfile(c.Profile.Name)
	if !ok {
		return nil, nil, Phases{}, fmt.Errorf("%w: required profile unavailable", ErrPluginInvalid)
	}
	m := ranker.Manifest()
	full := m.ID + "/" + local
	for _, f := range sv.frames {
		if f.usage.Profile == full {
			return nil, nil, Phases{}, fmt.Errorf("%w: profile cycle", ErrPluginInvalid)
		}
	}
	origQuery := q.Query
	origMode := q.Mode
	origLimit := q.Limit
	origNamespaces := q.SourceNamespaces
	origModalities := q.Modalities
	q.Profile, q.Limit = local, c.Profile.Limit
	if c.Profile.Query != "" {
		// A composed profile asked with a query text searches by text.
		q.Query, q.QueryBlobID = c.Profile.Query, ""
	}
	if c.Profile.Mode != "" {
		q.Mode = c.Profile.Mode
	}
	if c.Filter != nil && len(c.Filter.SourceNamespaces) > 0 {
		q.SourceNamespaces = c.Filter.SourceNamespaces
	}
	if len(q.SourceNamespaces) > 0 {
		for _, route := range sv.routes {
			if !route.Generation.SourceNamespaceProjected {
				return nil, nil, Phases{}, ErrSourceFilterUnavailable
			}
		}
	}
	if c.Filter != nil && len(c.Filter.Modalities) > 0 {
		if !validModalities(c.Filter.Modalities) {
			return nil, nil, Phases{}, fmt.Errorf("%w: invalid modality filter", ErrPluginInvalid)
		}
		q.Modalities = c.Filter.Modalities
	}
	origRegions, origExcluded := q.RegionLabels, q.ExcludeRegionLabels
	if c.Filter != nil && (len(c.Filter.RegionLabels) > 0 || len(c.Filter.ExcludeRegionLabels) > 0) {
		q.RegionLabels, q.ExcludeRegionLabels = c.Filter.RegionLabels, c.Filter.ExcludeRegionLabels
	}
	if len(q.Modalities) > 0 {
		for _, route := range sv.routes {
			if !route.Generation.ModalityProjected {
				return nil, nil, Phases{}, ErrModalityFilterUnavailable
			}
		}
	}
	deadline, ok := ctx.Deadline()
	now := time.Now()
	if !ok || deadline.Sub(now) <= profileReturnMargin {
		return nil, nil, Phases{}, ErrDeadline
	}
	innerDeadline := deadline.Add(-profileReturnMargin)
	if bound := now.Add(m.Contributions.Retrieval.Profiles[local].Deadline()); bound.Before(innerDeadline) {
		innerDeadline = bound
	}
	innerCtx, cancel := context.WithDeadline(ctx, innerDeadline)
	defer cancel()
	inner := sv.s
	inner.Ranker = ranker
	if m.ID == "core.retrieve" && m.Version == "1.3.1" {
		// Core Retrieve 1.3.1 ranks and deduplicates by these three fields.
		// A different version may consume the full candidate transcript.
		inner.Ranker = scoreOnlyRanker{ranker}
	}
	run := profileRun{
		service: inner, scope: sv.scope, query: q, routes: sv.routes,
		result: Result{Hits: []Hit{}, Profile: full}, started: now,
		chain: sv.chain, ancestors: sv.frames,
	}
	result, err := run.rankProfile(innerCtx, innerCtx)
	if err != nil {
		return nil, nil, Phases{}, err
	}
	var fallback *Result
	if len(sv.frames) == 1 && sv.canFallback &&
		(c.Profile.Query == "" || c.Profile.Query == origQuery) &&
		(c.Profile.Mode == "" || c.Profile.Mode == origMode || c.Profile.Mode == "hybrid") &&
		c.Profile.Limit >= origLimit &&
		(c.Filter == nil ||
			(len(c.Filter.SourceNamespaces) == 0 || slices.Equal(c.Filter.SourceNamespaces, origNamespaces)) &&
				(len(c.Filter.Modalities) == 0 || slices.Equal(c.Filter.Modalities, origModalities)) &&
				slices.Equal(q.RegionLabels, origRegions) && slices.Equal(q.ExcludeRegionLabels, origExcluded)) {
		if defaultRanker, defaultLocal, hasDefault := sv.s.resolveProfile(DefaultProfile); hasDefault && local == defaultLocal {
			dm := defaultRanker.Manifest()
			if m.ID == dm.ID && m.Version == dm.Version {
				saved := result
				saved.Hits = slices.Clone(result.Hits)
				fallback = &saved
			}
		}
	}
	var phases Phases
	if u := result.Usage; u != nil {
		phases = Phases{
			Coverage:      u.Phases.Coverage,
			PluginRounds:  u.Phases.PluginRounds,
			QueryEncoding: u.Phases.QueryEncoding,
			IndexQuery:    u.Phases.IndexQuery,
			Hydration:     u.Phases.Hydration,
		}
	}
	out := make([]plugins.Candidate, len(result.Hits))
	needLeads := c.IncludeLead && len(result.Hits) > 0 && sv.api.Speaks(plugins.FeatureRichRetrievalCandidates)
	var outHydrated []*content.Hydrated
	if needLeads {
		outHydrated = make([]*content.Hydrated, len(result.Hits))
	}
	if len(result.Hits) > 0 {
		for i := range result.Hits {
			h := &result.Hits[i]
			out[i] = sv.candidate(&h.Hydrated, h.Score, h.Explanation)
			if needLeads {
				outHydrated[i] = &h.Hydrated
			}
		}
		sv.mu.Lock()
		sv.reserveHits(len(result.Hits))
		for i := range result.Hits {
			// The transcript can outlive the rest of the inner profile's results.
			h := result.Hits[i].Hydrated
			sv.hydrated[h.Segment.ID] = hydratedCandidate{value: &h}
		}
		sv.mu.Unlock()
	}
	if needLeads {
		// Use innerCtx so lead lookup/hydration stays inside the inner budget
		// and preserves profileReturnMargin for the outer ranker to finish its round.
		leadDur, err := sv.attachLeads(innerCtx, q, out, outHydrated)
		phases.Hydration += leadDur
		if err != nil {
			return nil, nil, phases, err
		}
	}
	return out, fallback, phases, nil
}

// scoreOnlyRanker projects the inner round at the transport boundary. The
// engine keeps the original session and hydrated hits for visibility checks,
// the composed consumer, and saved fallback.
type scoreOnlyRanker struct{ Ranker }

func (r scoreOnlyRanker) Round(ctx context.Context, request plugins.SearchRequest) ([]byte, error) {
	if len(request.Served) == 0 {
		return r.Ranker.Round(ctx, request)
	}
	totalCandidates := 0
	for i := range request.Served {
		totalCandidates += len(request.Served[i].Candidates)
	}
	served := make([]plugins.ServedRequest, len(request.Served))
	var backing []plugins.Candidate
	if totalCandidates > 0 {
		backing = make([]plugins.Candidate, totalCandidates)
	}
	off := 0
	for i := range request.Served {
		entry := &request.Served[i]
		n := len(entry.Candidates)
		var cands []plugins.Candidate
		if n > 0 {
			cands = backing[off : off+n : off+n]
			off += n
			for j := range entry.Candidates {
				c := &entry.Candidates[j]
				// Keep the Plugin API's required identifiers and offsets.
				cands[j] = plugins.Candidate{
					SegmentID: c.SegmentID, RecordID: c.RecordID, Score: c.Score,
					VersionID: c.VersionID, PartKey: c.PartKey, Start: c.Start, End: c.End,
				}
			}
		} else {
			cands = []plugins.Candidate{}
		}
		// Build a fresh entry because the original can cache its full encoding.
		served[i] = plugins.ServedRequest{
			Round: entry.Round, RequestIndex: entry.RequestIndex, Request: entry.Request,
			Candidates: cands,
		}
	}
	request.Served = served
	return r.Ranker.Round(ctx, request)
}
