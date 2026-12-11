package retrieval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
)

func fallbackDisabledByConfig(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var cfg struct {
		FallbackOnError *bool `json:"fallback_on_error"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return false
	}
	return cfg.FallbackOnError != nil && !*cfg.FallbackOnError
}

func (s Service) canFallbackToDefault(defRanker Ranker, defLocal, local string) bool {
	if s.DisableProfileFallback || defRanker == nil || s.Ranker == nil {
		return false
	}
	dm := defRanker.Manifest()
	m := s.Ranker.Manifest()
	if dm.ID == m.ID && defLocal == local {
		return false
	}
	if fallbackDisabledByConfig(s.Ranker.Configuration()) {
		return false
	}
	return true
}

// fallbackContext bounds a fallback default search to both the default
// profile's deadline and the remaining whole-search cap under HTTP WriteTimeout.
func fallbackContext(parentCtx context.Context, started time.Time, defRanker Ranker, defLocal string) (context.Context, context.CancelFunc) {
	bound := time.Now().Add(defRanker.Manifest().Contributions.Retrieval.Profiles[defLocal].Deadline())
	if searchCap := started.Add(plugins.RetrievalDeadlineCap); searchCap.Before(bound) {
		bound = searchCap
	}
	return context.WithDeadline(parentCtx, bound)
}

// rank answers a search through the pinned retrieval plugin: each round the
// plugin asks for candidates, which the engine serves after authorization,
// withdrawal fences and generation routing, or returns the ranking, which may
// hold only served candidates. The profile's max_latency_ms is its latency
// objective: a search over it still answers and is reported with the time
// each phase took. ctx carries the profile's hard bound, parentCtx is the
// caller context before applying the profile bound, and started is when Search
// began authorizing and routing.
func (s Service) rank(ctx, parentCtx context.Context, scope corpus.Scope, q Request, routes []Route, out Result, started time.Time, chain *searchChain) (Result, error) {
	defRanker, defLocal, hasDefault := s.resolveProfile(DefaultProfile)
	canFallback := hasDefault && s.canFallbackToDefault(defRanker, defLocal, q.Profile)
	if canFallback && (parentCtx == nil || parentCtx.Err() == nil) {
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < s.minRerankBudget() {
			slog.WarnContext(ctx, "search profile degraded to default before reranking due to tight deadline",
				"component", "search", "profile", out.Profile, "remaining_ms", max(0, time.Until(deadline).Milliseconds()))
			fallbackCtx, cancel := fallbackContext(parentCtx, started, defRanker, defLocal)
			defer cancel()
			return s.runDefaultFallback(fallbackCtx, scope, q, routes, out, started, chain, nil, defRanker, defLocal, DegradationRerankerBudgetExceeded)
		}
	}
	return s.rankProfile(ctx, parentCtx, scope, q, routes, out, started, chain, nil, nil, canFallback)
}

func (s Service) runDefaultFallback(ctx context.Context, scope corpus.Scope, q Request, routes []Route, out Result, started time.Time, chain *searchChain, timing *Phases, defRanker Ranker, defLocal, reason string) (Result, error) {
	fb := s
	fb.Ranker = defRanker
	q.Profile = defLocal
	if chain == nil {
		chain = &searchChain{}
	}
	res, err := fb.rankProfile(ctx, ctx, scope, q, routes, out, started, chain, nil, timing, false)
	if err != nil {
		return res, err
	}
	res.Degraded = appendDegradation(res.Degraded, reason, routes)
	return res, nil
}

func (s Service) isDefaultResolved(m *plugins.Manifest, localProfile string) bool {
	if defRanker, defLocal, ok := s.resolveProfile(DefaultProfile); ok && defRanker != nil {
		dm := defRanker.Manifest()
		return m.ID == dm.ID && localProfile == defLocal
	}
	return localProfile == DefaultProfile
}

func (s Service) degradeToSavedFallback(ctx context.Context, out Result, q Request, routes []Route, fallback *Result, reason string, chain *searchChain, timing *Phases, started time.Time, rounds int, profile plugins.RetrievalProfile) Result {
	slog.WarnContext(ctx, "search profile degraded to default results", "component", "search", "profile", out.Profile, "fallback_version", fallback.ProfileVersion, "reason", reason)
	out.ProfileVersion = fallback.ProfileVersion
	out.Hits = append([]Hit{}, fallback.Hits[:min(len(fallback.Hits), q.Limit)]...)
	out.Degraded = appendDegradation(chain.degradations(), reason, routes)
	paidCalls, costCents, profiles := chain.snapshotUsage()
	out.Usage = &Usage{Rounds: max(rounds, 1), Elapsed: time.Since(started), PaidCalls: paidCalls, CostCents: costCents, Objective: profile.Objective(), DefaultProfile: false, Phases: *timing, Profiles: profiles}
	out.Usage.OverObjective = out.Usage.Elapsed > profile.Objective()
	return out
}

func (s Service) buildUsage(m *plugins.Manifest, localProfile string, started time.Time, timing *Phases, chain *searchChain, profile plugins.RetrievalProfile, rounds int) *Usage {
	paidCalls, costCents, profiles := chain.snapshotUsage()
	u := &Usage{
		Rounds:         rounds,
		Elapsed:        time.Since(started),
		PaidCalls:      paidCalls,
		CostCents:      costCents,
		Objective:      profile.Objective(),
		DefaultProfile: s.isDefaultResolved(m, localProfile),
		Phases:         *timing,
		Profiles:       profiles,
	}
	u.OverObjective = u.Elapsed > profile.Objective()
	return u
}

func (s Service) rankProfile(ctx, parentCtx context.Context, scope corpus.Scope, q Request, routes []Route, out Result, started time.Time, chain *searchChain, ancestors []*profileSpend, carriedTiming *Phases, canFallback bool) (Result, error) {
	m := s.Ranker.Manifest()
	api := m.StrictAPI()
	budget := m.SupportsSearchBudget()
	if len(ancestors) == 0 {
		chain.setEnforce(budget)
	}
	profile := m.Contributions.Retrieval.Profiles[q.Profile]
	timing := carriedTiming
	if timing == nil {
		timing = &Phases{Routing: time.Since(started)}
	}
	out.ProfileVersion = "plugin:" + m.ID + "@" + m.Version + "/" + q.Profile
	spend := &profileSpend{max: profile.MaxCostCents, usage: ProfileUsage{Profile: m.ID + "/" + q.Profile, PluginVersion: m.Version}}
	chain.addProfile(spend)
	frames := append(slices.Clone(ancestors), spend)
	var query string
	if q.QueryBlobID == "" {
		var err error
		if query, err = normalizeQuery(q.Query); err != nil {
			return out, ErrUnsupported
		}
	} else if !api.Speaks(plugins.FeatureMultimodalRetrieval) {
		// Older request schemas carry no image query.
		return out, ErrUnsupported
	}
	phase := time.Now()
	if len(ancestors) == 0 && chain.covered == nil && s.Registry != nil {
		var err error
		chain.covered, err = s.resolveCoverage(ctx, scope.Organization, routes)
		if err != nil {
			timing.Coverage += time.Since(phase)
			out.Usage = s.buildUsage(m, q.Profile, started, timing, chain, profile, 0)
			return out, s.unserved(ctx, m.ID, unavailable(err), timing)
		}
	}
	plan := searchSpaces(routes, chain.covered, q.Mode == "hybrid" && q.EvaluationPlugin == "")
	timing.Coverage += time.Since(phase)
	spaces := plan.spaces
	if plan.empty && q.EvaluationPlugin == "" {
		return out, nil
	}
	if q.EvaluationPlugin == "" {
		servingOwners := map[string]bool{}
		for _, sp := range spaces {
			if sp.Role == content.SpaceServed {
				servingOwners[sp.Owner.PluginID] = true
			}
		}
		spaces = slices.DeleteFunc(spaces, func(sp plugins.SearchSpace) bool { return !servingOwners[sp.Owner.PluginID] })
	}
	if q.EvaluationPlugin != "" {
		selected := slices.IndexFunc(spaces, func(sp plugins.SearchSpace) bool { return sp.ID == q.Space && sp.Owner.PluginID == q.EvaluationPlugin })
		if selected < 0 {
			return out, ErrUnsupported
		}
		// The ranker sees the requested evaluation model as this query's primary space.
		spaces = []plugins.SearchSpace{spaces[selected]}
		spaces[0].Role = content.SpaceServed
	}
	// Unioning hybrid routes must still fit the existing Plugin API envelope.
	if len(spaces) > 16 {
		return out, ErrUnsupported
	}
	if q.Mode == "hybrid" && q.EvaluationPlugin == "" && len(plan.fallback) > 0 {
		chain.addDegraded(plan.fallback)
		if !slices.ContainsFunc(spaces, func(sp plugins.SearchSpace) bool { return sp.Role == content.SpaceServed }) {
			q.Mode = "lexical"
		}
	}
	// An image query ranks only in served spaces whose owner encodes images.
	if q.QueryBlobID != "" && !slices.ContainsFunc(spaces, func(sp plugins.SearchSpace) bool {
		return sp.Role == content.SpaceServed && slices.Contains(sp.QueryModalities, plugins.QueryModalityImage)
	}) {
		return out, ErrUnsupported
	}
	// Nor may it rank in an evaluation space: only an explicit evaluation
	// selection, relabeled served above, measures one.
	if q.QueryBlobID != "" && q.EvaluationPlugin == "" {
		spaces = slices.DeleteFunc(slices.Clone(spaces), func(sp plugins.SearchSpace) bool { return sp.Role != content.SpaceServed })
	}
	if q.Mode == "semantic" && s.Registry != nil && q.EvaluationPlugin == "" && (len(plan.fallback) > 0 || !slices.ContainsFunc(spaces, func(sp plugins.SearchSpace) bool { return sp.Role == content.SpaceServed })) {
		return out, ErrUnsupported
	}
	searchScope := plugins.SearchScope{CorpusIDs: q.CorpusIDs, SourceNamespaces: q.SourceNamespaces}
	if api.Speaks(plugins.FeatureMultimodalRetrieval) {
		// Older request schemas reject the member; the core enforces the
		// modality scope on every candidate request either way.
		searchScope.Modalities = q.Modalities
	}
	searchQuery := plugins.SearchQuery{Text: query, Mode: q.Mode}
	if q.QueryBlobID != "" {
		searchQuery.Modality, searchQuery.BlobID = plugins.QueryModalityImage, q.QueryBlobID
	}
	session := plugins.NewRetrievalSession(m, plugins.SearchRequest{
		InvocationID: invocationID(), OrganizationID: scope.Organization, Configuration: s.Ranker.Configuration(),
		Profile: q.Profile, Query: searchQuery, Limit: q.Limit,
		Scope: searchScope, Spaces: spaces,
	})
	// Narrow hydration to the requested scope as well as the caller's grants.
	scope.Corpora = q.CorpusIDs
	sv := server{
		s: s, api: api, scope: scope, routes: routes, spaces: spaces, plan: plan,
		byGeneration: make(map[string]*Route, len(routes)),
		hydrated:     map[string]hydratedCandidate{}, vectors: map[string][]float32{},
		timing: timing, chain: chain, frames: frames,
		requestedProfile: out.Profile, localProfile: q.Profile, canFallback: canFallback,
	}
	for i := range routes {
		sv.byGeneration[routes[i].Generation.ID] = &routes[i]
	}
	for {
		callerDone := parentCtx != nil && parentCtx.Err() != nil
		if sv.fallback != nil && !callerDone {
			if ctx.Err() != nil {
				return s.degradeToSavedFallback(ctx, out, q, routes, sv.fallback, DegradationRerankerBudgetExceeded, chain, timing, started, session.Round(), profile), nil
			}
			if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < s.minRerankBudget() {
				return s.degradeToSavedFallback(ctx, out, q, routes, sv.fallback, DegradationRerankerBudgetExceeded, chain, timing, started, session.Round(), profile), nil
			}
		}
		if ctx.Err() != nil {
			out.Usage = s.buildUsage(m, q.Profile, started, timing, chain, profile, session.Round()-1)
			return out, s.deadline(ctx, m.ID, ErrUnavailable, timing)
		}
		if sv.chain.hasVisibleCandidates() {
			allowed, err := sv.recheckServed(ctx, q, session.Request().Served)
			if err != nil {
				out.Usage = s.buildUsage(m, q.Profile, started, timing, chain, profile, session.Round()-1)
				return out, s.unserved(ctx, m.ID, err, timing)
			}
			if !allowed {
				return out, nil
			}
		}
		phase := time.Now()
		request := session.Request()
		if !api.Speaks(plugins.FeatureCoverageSnapshots) {
			request.Spaces = slices.Clone(request.Spaces)
			for i := range request.Spaces {
				request.Spaces[i].Coverage.Unknown = false
				request.Spaces[i].Coverage.AgeMS = nil
			}
		}
		if budget {
			deadline, _ := ctx.Deadline()
			request.Budget = &plugins.SearchBudget{RemainingTimeMS: int(max(0, time.Until(deadline).Milliseconds())), RemainingCostCents: chain.remainingCost(frames)}
		}
		var body []byte
		err := guard(ctx, "ranker.round", func() (err error) {
			body, err = s.Ranker.Round(ctx, request)
			return err
		})
		timing.PluginRounds += time.Since(phase)
		callerDone = parentCtx != nil && parentCtx.Err() != nil
		switch {
		case err == nil:
		case errors.Is(err, content.ErrInvalid):
			// The plugin refuses this query: it can never be answered.
			out.Usage = s.buildUsage(m, q.Profile, started, timing, chain, profile, session.Round())
			return out, ErrUnsupported
		case errors.Is(err, ErrPluginInvalid), errors.Is(err, ErrMetadataFilterUnavailable):
			out.Usage = s.buildUsage(m, q.Profile, started, timing, chain, profile, session.Round())
			return out, err
		default:
			reason := DegradationRerankerUnavailable
			if errors.Is(context.Cause(ctx), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrDeadline) {
				reason = DegradationRerankerBudgetExceeded
			}
			if sv.fallback != nil && !callerDone {
				return s.degradeToSavedFallback(ctx, out, q, routes, sv.fallback, reason, chain, timing, started, session.Round(), profile), nil
			}
			if canFallback && len(ancestors) == 0 && !callerDone && parentCtx != nil {
				if defRanker, defLocal, ok := s.resolveProfile(DefaultProfile); ok {
					slog.WarnContext(ctx, "search profile degraded to default after reranker failure", "component", "search", "profile", out.Profile, "plugin", m.ID, "reason", reason)
					fallbackCtx, cancel := fallbackContext(parentCtx, started, defRanker, defLocal)
					defer cancel()
					return s.runDefaultFallback(fallbackCtx, scope, q, routes, out, started, chain, timing, defRanker, defLocal, reason)
				}
			}
			out.Usage = s.buildUsage(m, q.Profile, started, timing, chain, profile, session.Round())
			return out, s.deadline(ctx, m.ID, unavailable(err), timing)
		}
		answer, issues := session.Judge(body)
		if len(issues) > 0 {
			slog.WarnContext(ctx, "retrieval plugin answer refused", "component", "search", "plugin", m.ID, "round", session.Round(), "code", issues[0].Code, "path", issues[0].Path, "detail", issues[0].Message)
			out.Usage = s.buildUsage(m, q.Profile, started, timing, chain, profile, session.Round())
			return out, fmt.Errorf("%w: plugin %s: %s %s", ErrPluginInvalid, m.ID, issues[0].Code, issues[0].Message)
		}
		chain.setRounds(spend, session.Round())
		if err := chain.record(frames, answer.Usage); err != nil {
			out.Usage = s.buildUsage(m, q.Profile, started, timing, chain, profile, session.Round())
			return out, err
		}
		if ctx.Err() != nil {
			callerDone = parentCtx != nil && parentCtx.Err() != nil
			if sv.fallback != nil && !callerDone && errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
				return s.degradeToSavedFallback(ctx, out, q, routes, sv.fallback, DegradationRerankerBudgetExceeded, chain, timing, started, session.Round(), profile), nil
			}
			out.Usage = s.buildUsage(m, q.Profile, started, timing, chain, profile, session.Round())
			return out, s.deadline(ctx, m.ID, ErrUnavailable, timing)
		}
		if answer.Ranking != nil {
			out.Degraded = chain.degradations()
			out.Hits = slices.Grow(out.Hits, len(answer.Ranking.Hits))
			for _, h := range answer.Ranking.Hits {
				out.Hits = append(out.Hits, Hit{Hydrated: sv.hydrated[h.SegmentID].Hydrated, Explanation: h.Explanation, Score: h.Score})
			}
			out.Usage = s.buildUsage(m, q.Profile, started, timing, chain, profile, session.Round())
			if out.Usage.OverObjective {
				slog.WarnContext(ctx, "search over its latency objective", append([]any{"component", "search", "plugin", m.ID, "profile", q.Profile, "mode", q.Mode,
					"elapsed_ms", out.Usage.Elapsed.Milliseconds(), "objective_ms", profile.MaxLatencyMS}, timing.attrs()...)...)
			}
			if issue := session.Budget(); issue != nil {
				slog.WarnContext(ctx, "retrieval plugin over budget", "component", "search", "plugin", m.ID, "profile", q.Profile, "detail", issue.Message)
			}
			return out, nil
		}
		served, err := sv.serveRound(ctx, q, answer.Requests)
		if err != nil {
			out.Usage = s.buildUsage(m, q.Profile, started, timing, chain, profile, session.Round())
			return out, s.unserved(ctx, m.ID, err, timing)
		}
		session.Serve(invocationID(), answer.Requests, served)
	}
}

// deadline turns a failure of the plugin's round caused by the profile's
// hard bound into ErrDeadline: the plugin outran it.
func (s Service) deadline(ctx context.Context, plugin string, err error, timing *Phases) error {
	// A recovered panic stays one even past the bound: it is a bug, not a
	// plugin that outran its deadline.
	if errors.Is(err, ErrPanicked) {
		return fmt.Errorf("plugin %s: %w", plugin, err)
	}
	if errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
		slog.WarnContext(ctx, "retrieval plugin outran the profile's hard bound", append([]any{"component", "search", "plugin", plugin}, timing.attrs()...)...)
		return fmt.Errorf("plugin %s: %w", plugin, ErrDeadline)
	}
	return fmt.Errorf("plugin %s: %w", plugin, err)
}

// unserved reports a failure of the engine to serve candidates as it is,
// even when the profile's hard bound passed meanwhile: then a dependency of
// the engine (the space owner encoding the query, the index, canonical
// storage) did not answer in time, as when the embedding service is down, so
// the search is unavailable (retryable), not a plugin that outran its bound.
func (s Service) unserved(ctx context.Context, plugin string, err error, timing *Phases) error {
	if errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
		slog.WarnContext(ctx, "search candidates not served within the profile's hard bound", append([]any{"component", "search", "plugin", plugin, "error", err.Error()}, timing.attrs()...)...)
	}
	return fmt.Errorf("plugin %s: %w", plugin, err)
}
