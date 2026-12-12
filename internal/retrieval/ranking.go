package retrieval

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
)

// profileRun is one invocation of a pinned retrieval profile. A composed
// profile has its own query, timing and result, and shares the search chain
// and its ancestors' spending limits with the caller.
type profileRun struct {
	service     Service
	scope       corpus.Scope
	query       Request
	routes      []Route
	result      Result
	started     time.Time
	chain       *searchChain
	ancestors   []*profileSpend
	timing      *Phases
	manifest    *plugins.Manifest
	canFallback bool
}

// rank starts the outer profile. Only the outer search may retry with
// the default ranker. Its deadline is bounded by the original caller.
func (r *profileRun) rank(ctx, parentCtx context.Context) (Result, error) {
	ranker, local, ok := r.service.resolveProfile(DefaultProfile)
	r.canFallback = ok && r.service.canFallbackToDefault(ranker, local, r.query.Profile)
	if r.canFallback && parentCtx.Err() == nil && r.service.tooLateToRerank(ctx) {
		deadline, _ := ctx.Deadline()
		slog.WarnContext(ctx, "search profile degraded to default before reranking due to tight deadline",
			"component", "search", "profile", r.result.Profile, "remaining_ms", max(0, time.Until(deadline).Milliseconds()))
		return r.runDefault(parentCtx, ranker, local, DegradationRerankerBudgetExceeded)
	}
	return r.rankProfile(ctx, parentCtx)
}

func (s Service) isDefaultResolved(m *plugins.Manifest, localProfile string) bool {
	if defRanker, defLocal, ok := s.resolveProfile(DefaultProfile); ok && defRanker != nil {
		dm := defRanker.Manifest()
		return m.ID == dm.ID && localProfile == defLocal
	}
	return localProfile == DefaultProfile
}

func (r *profileRun) withUsage(rounds int) Result {
	out := r.result
	out.Usage = r.usage(rounds)
	out.Usage.DefaultProfile = r.service.isDefaultResolved(r.manifest, r.query.Profile)
	return out
}

func (r *profileRun) usage(rounds int) *Usage {
	paidCalls, costCents, profiles := r.chain.snapshotUsage()
	profile := r.manifest.Contributions.Retrieval.Profiles[r.query.Profile]
	u := &Usage{
		Rounds:    rounds,
		Elapsed:   time.Since(r.started),
		PaidCalls: paidCalls,
		CostCents: costCents,
		Objective: profile.Objective(),
		Phases:    *r.timing,
		Profiles:  profiles,
	}
	u.OverObjective = u.Elapsed > u.Objective
	return u
}

func (r *profileRun) rankProfile(ctx, parentCtx context.Context) (Result, error) {
	m := r.service.Ranker.Manifest()
	r.manifest = m
	api := m.StrictAPI()
	budget := m.SupportsSearchBudget()
	if len(r.ancestors) == 0 {
		r.chain.setEnforce(budget)
	}
	name := r.query.Profile
	profile := m.Contributions.Retrieval.Profiles[name]
	if r.timing == nil {
		r.timing = &Phases{Routing: time.Since(r.started)}
	}
	r.result.ProfileVersion = "plugin:" + m.ID + "@" + m.Version + "/" + name
	spend := &profileSpend{max: profile.MaxCostCents, usage: ProfileUsage{Profile: m.ID + "/" + name, PluginVersion: m.Version}}
	r.chain.addProfile(spend)

	var text string
	if r.query.QueryBlobID == "" {
		var err error
		if text, err = normalizeQuery(r.query.Query); err != nil {
			return r.result, ErrUnsupported
		}
	} else if !api.Speaks(plugins.FeatureMultimodalRetrieval) {
		return r.result, ErrUnsupported
	}

	plan, err := r.spacePlan(ctx)
	if err != nil {
		return r.withUsage(0), r.unserved(ctx, unavailable(err))
	}
	if plan.empty && r.query.EvaluationPlugin == "" {
		return r.result, nil
	}
	spaces, err := plan.rankerSpaces(&r.query, r.service.Registry != nil, r.chain)
	if err != nil {
		return r.result, err
	}
	session := r.newSession(api, text, spaces)
	// Narrow hydration to the requested scope as well as the caller's grants.
	r.scope.Corpora = r.query.CorpusIDs
	sv := server{
		s: r.service, api: api, scope: r.scope, routes: r.routes, spaces: spaces, plan: plan,
		byGeneration: make(map[string]*Route, len(r.routes)),
		hydrated:     map[string]hydratedCandidate{}, vectors: map[string][]float32{},
		timing: r.timing, chain: r.chain, frames: append(slices.Clone(r.ancestors), spend),
		canFallback: r.canFallback,
	}
	for i := range r.routes {
		sv.byGeneration[r.routes[i].Generation.ID] = &r.routes[i]
	}
	return r.rounds(ctx, parentCtx, session, &sv, budget)
}

// Every composed profile and fallback sees the same coverage snapshot.
func (r *profileRun) spacePlan(ctx context.Context) (spacePlan, error) {
	phase := time.Now()
	defer func() { r.timing.Coverage += time.Since(phase) }()
	if len(r.ancestors) == 0 && r.chain.covered == nil && r.service.Registry != nil {
		var err error
		r.chain.covered, err = r.service.resolveCoverage(ctx, r.scope.Organization, r.routes)
		if err != nil {
			return spacePlan{}, err
		}
	}
	hybrid := r.query.Mode == "hybrid" && r.query.EvaluationPlugin == ""
	return searchSpaces(r.routes, r.chain.covered, hybrid), nil
}

func (r *profileRun) newSession(api plugins.API, query string, spaces []plugins.SearchSpace) *plugins.RetrievalSession {
	q := r.query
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
	return plugins.NewRetrievalSession(r.manifest, plugins.SearchRequest{
		InvocationID: invocationID(), OrganizationID: r.scope.Organization, Configuration: r.service.Ranker.Configuration(),
		Profile: q.Profile, Query: searchQuery, Limit: q.Limit,
		Scope: searchScope, Spaces: spaces,
	})
}

// pluginRound adapts the request to the pinned plugin API without changing
// the transcript used by the session to judge its reply.
func (sv *server) pluginRound(ctx context.Context, session *plugins.RetrievalSession, budget bool) ([]byte, error) {
	phase := time.Now()
	request := session.Request()
	if !sv.api.Speaks(plugins.FeatureCoverageSnapshots) {
		request.Spaces = slices.Clone(request.Spaces)
		for i := range request.Spaces {
			request.Spaces[i].Coverage.Unknown = false
			request.Spaces[i].Coverage.AgeMS = nil
		}
	}
	if budget {
		deadline, _ := ctx.Deadline()
		request.Budget = &plugins.SearchBudget{RemainingTimeMS: int(max(0, time.Until(deadline).Milliseconds())), RemainingCostCents: sv.chain.remainingCost(sv.frames)}
	}
	var body []byte
	err := guard(ctx, "ranker.round", func() (err error) {
		body, err = sv.s.Ranker.Round(ctx, request)
		return err
	})
	sv.timing.PluginRounds += time.Since(phase)
	return body, err
}

// If this profile has a saved ranking, leave time to return it. The first
// invocation and profiles without a fallback keep their full deadline.
func (sv *server) canStartRound(ctx context.Context) bool {
	return ctx.Err() == nil && (sv.fallback == nil || !sv.s.tooLateToRerank(ctx))
}

var errTranscriptDenied = errors.New("candidate transcript no longer visible")

// An inner refusal must stop the enclosing plugin too. Only the outer search
// returns an empty result, with the work already reported by all profiles.
func (r *profileRun) deniedTranscript(rounds int) (Result, error) {
	if len(r.ancestors) > 0 {
		return Result{}, errTranscriptDenied
	}
	return r.withUsage(rounds), nil
}

// Each round may request candidates or rank candidates already served.
// A refusal before invoking the plugin charges only the preceding rounds.
func (r *profileRun) rounds(ctx, parentCtx context.Context, session *plugins.RetrievalSession, sv *server, budget bool) (Result, error) {
	id := r.manifest.ID
	spend := sv.frames[len(sv.frames)-1]
	for {
		round := session.Round()
		if round > 1 && r.chain.hasVisibleCandidates() && sv.canStartRound(ctx) {
			allowed, err := sv.recheckServed(ctx, r.query, session.Request().Served)
			if err != nil {
				return r.withUsage(round - 1), r.unserved(ctx, err)
			}
			if !allowed {
				return r.deniedTranscript(round - 1)
			}
		}
		// The visibility read can consume the remaining budget or outlive
		// the caller. A saved ranking still passes the final visibility check.
		if !sv.canStartRound(ctx) {
			if sv.fallback != nil && parentCtx.Err() == nil {
				return r.savedFallback(ctx, sv.fallback, DegradationRerankerBudgetExceeded, round), nil
			}
			return r.withUsage(round - 1), r.deadline(ctx, ErrUnavailable)
		}
		body, err := sv.pluginRound(ctx, session, budget)
		// A fallback still reports the failed invocation that triggered it.
		r.chain.setRounds(spend, round)
		if err != nil {
			return r.roundFailure(ctx, parentCtx, err, sv.fallback, round)
		}
		answer, issues := session.Judge(body)
		if len(issues) > 0 {
			slog.WarnContext(ctx, "retrieval plugin answer refused", "component", "search", "plugin", id, "round", round, "code", issues[0].Code, "path", issues[0].Path, "detail", issues[0].Message)
			return r.withUsage(round), fmt.Errorf("%w: plugin %s: %s %s", ErrPluginInvalid, id, issues[0].Code, issues[0].Message)
		}
		if err := r.chain.record(sv.frames, answer.Usage); err != nil {
			return r.withUsage(round), err
		}
		if ctx.Err() != nil {
			if sv.fallback != nil && parentCtx.Err() == nil && errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
				return r.savedFallback(ctx, sv.fallback, DegradationRerankerBudgetExceeded, round), nil
			}
			return r.withUsage(round), r.deadline(ctx, ErrUnavailable)
		}
		if answer.Ranking != nil {
			return r.ranked(ctx, session, sv.hydrated, answer.Ranking), nil
		}
		served, err := sv.serveRound(ctx, r.query, answer.Requests)
		if err != nil {
			if errors.Is(err, errTranscriptDenied) {
				return r.deniedTranscript(round)
			}
			return r.withUsage(round), r.unserved(ctx, err)
		}
		session.Serve(invocationID(), answer.Requests, served)
	}
}

func (r *profileRun) ranked(ctx context.Context, session *plugins.RetrievalSession, hydrated map[string]hydratedCandidate, ranking *plugins.SearchRanking) Result {
	r.result.Degraded = r.chain.degradations()
	r.result.Hits = slices.Grow(r.result.Hits, len(ranking.Hits))
	for _, h := range ranking.Hits {
		r.result.Hits = append(r.result.Hits, Hit{Hydrated: hydrated[h.SegmentID].Hydrated, Explanation: h.Explanation, Score: h.Score})
	}
	out := r.withUsage(session.Round())
	if out.Usage.OverObjective {
		slog.WarnContext(ctx, "search over its latency objective", append([]any{"component", "search", "plugin", r.manifest.ID, "profile", r.query.Profile, "mode", r.query.Mode,
			"elapsed_ms", out.Usage.Elapsed.Milliseconds(), "objective_ms", out.Usage.Objective.Milliseconds()}, r.timing.attrs()...)...)
	}
	if issue := session.Budget(); issue != nil {
		slog.WarnContext(ctx, "retrieval plugin over budget", "component", "search", "plugin", r.manifest.ID, "profile", r.query.Profile, "detail", issue.Message)
	}
	return out
}

// deadline turns a failure of the plugin's round caused by the profile's
// hard bound into ErrDeadline: the plugin outran it.
func (r *profileRun) deadline(ctx context.Context, err error) error {
	plugin := r.manifest.ID
	// A recovered panic stays one even past the bound: it is a bug, not a
	// plugin that outran its deadline.
	if errors.Is(err, ErrPanicked) {
		return fmt.Errorf("plugin %s: %w", plugin, err)
	}
	if errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
		slog.WarnContext(ctx, "retrieval plugin outran the profile's hard bound", append([]any{"component", "search", "plugin", plugin}, r.timing.attrs()...)...)
		return fmt.Errorf("plugin %s: %w", plugin, ErrDeadline)
	}
	return fmt.Errorf("plugin %s: %w", plugin, err)
}

// unserved reports a failure of the engine to serve candidates as it is,
// even when the profile's hard bound passed meanwhile: then a dependency of
// the engine (the space owner encoding the query, the index, canonical
// storage) did not answer in time, as when the embedding service is down, so
// the search is unavailable (retryable), not a plugin that outran its bound.
func (r *profileRun) unserved(ctx context.Context, err error) error {
	plugin := r.manifest.ID
	if errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
		slog.WarnContext(ctx, "search candidates not served within the profile's hard bound", append([]any{"component", "search", "plugin", plugin, "error", err.Error()}, r.timing.attrs()...)...)
	}
	return fmt.Errorf("plugin %s: %w", plugin, err)
}
