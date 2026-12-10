package retrieval

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/publicerr"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

// ErrDeadline reports a search that outran its profile's hard bound
// (plugins.RetrievalProfile.Deadline).
var ErrDeadline = publicerr.SearchDeadlineExceeded

// ErrPluginInvalid reports a retrieval plugin answer the engine refuses: a
// ranking with a candidate it never served, too many rounds or requests, or
// any other contract violation.
var ErrPluginInvalid = publicerr.RetrievalPluginInvalid

// Ranker is the pinned retrieval plugin as search calls it.
type Ranker interface {
	// Manifest is the plugin's validated manifest: profiles and limits.
	Manifest() *plugins.Manifest
	// Configuration is the plugin's validated installer configuration.
	Configuration() json.RawMessage
	// Round posts one round and returns the 200 answer unjudged. A terminal
	// refusal of the query is content.ErrInvalid; an answer over the size
	// bound is ErrPluginInvalid; anything else is unavailability.
	Round(ctx context.Context, request plugins.SearchRequest) ([]byte, error)
}

// ProfileRouter selects one immutable ranker and its plugin-local profile.
// Resolve is called once per search, so all rounds use the same registration.
type ProfileRouter interface {
	Profiles() []Profile
	Resolve(profile string) (Ranker, string, bool)
}

// SnapshotRouter binds dependency routing to the same plan as the outer search.
type SnapshotRouter interface{ Snapshot() ProfileRouter }

// SpaceRegistry describes the vector spaces of a Corpus's routed generation.
type SpaceRegistry interface {
	VectorSpaces(ctx context.Context, org, corpusID string) (content.Generation, []content.SpaceCoverage, int64, error)
}

// Usage is what one plugin-ranked search spent.
type Usage struct {
	Rounds    int
	Elapsed   time.Duration
	PaidCalls int
	CostCents float64
	// OverObjective reports a search that took longer than its profile's
	// latency objective, max_latency_ms.
	OverObjective bool
	// Objective is the resolved profile's declared latency objective.
	Objective time.Duration
	// DefaultProfile reports whether the resolved ranker/profile is the
	// deployment's default search profile (even when requested by full name or alias).
	DefaultProfile bool
	// Phases is the time the search spent in each of its phases.
	Phases   Phases
	Profiles []ProfileUsage
}

// ProfileUsage reports this plugin's own paid calls, without double counting dependencies.
type ProfileUsage struct {
	Profile, PluginVersion string
	Rounds, PaidCalls      int
	CostCents              float64
}

// Profile is one search profile a deployment answers.
type Profile struct {
	Name, FullName, Description string
	Aliases                     []string
	// MaxLatencyMS and MaxCostCents are the plugin's declared budgets.
	MaxLatencyMS int
	MaxCostCents float64
	// PluginID and PluginVersion name the plugin that answers it.
	PluginID, PluginVersion string
}

// Profiles lists the profiles this deployment answers, default first.
func (s Service) Profiles() []Profile {
	if s.ProfilesRouter != nil {
		return s.ProfilesRouter.Profiles()
	}
	if s.Ranker == nil {
		return []Profile{}
	}
	m := s.Ranker.Manifest()
	r := m.Contributions.Retrieval
	out := []Profile{}
	for _, name := range r.ProfileNames() {
		p := r.Profiles[name]
		out = append(out, Profile{Name: name, FullName: m.ID + "/" + name, Aliases: []string{name}, Description: p.Description, MaxLatencyMS: p.MaxLatencyMS, MaxCostCents: p.MaxCostCents, PluginID: m.ID, PluginVersion: m.Version})
	}
	return out
}

// Serves reports whether the deployment answers a profile a Saved Query may record.
func (s Service) Serves(profile string) bool {
	return s.declares(profile)
}

func (s Service) declares(profile string) bool {
	_, _, ok := s.resolveProfile(profile)
	return ok
}

func (s Service) resolveProfile(profile string) (Ranker, string, bool) {
	if s.ProfilesRouter != nil {
		return s.ProfilesRouter.Resolve(profile)
	}
	if s.Ranker == nil {
		return nil, "", false
	}
	m := s.Ranker.Manifest()
	local := profile
	if prefix := m.ID + "/"; strings.HasPrefix(local, prefix) {
		local = strings.TrimPrefix(local, prefix)
	}
	_, ok := m.Contributions.Retrieval.Profiles[local]
	return s.Ranker, local, ok
}

func invocationID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return "search-" + hex.EncodeToString(b[:])
}

// ErrPanicked reports a search dependency that panicked and was recovered.
// It is ErrUnavailable; transports answer it as their own panic guard does.
var ErrPanicked = fmt.Errorf("%w: dependency panicked", ErrUnavailable)

// unavailable is ErrUnavailable for a failed dependency call, keeping
// ErrPanicked so a transport can tell a recovered panic from an outage.
func unavailable(err error) error {
	if errors.Is(err, ErrPanicked) {
		return err
	}
	return ErrUnavailable
}

// recovered turns a panic of the call it is deferred in into ErrPanicked. The
// log names the call site and the panic's type only: a panic value may quote
// the query, the Organization or the caller's principals.
func recovered(ctx context.Context, site string, err *error) {
	if r := recover(); r != nil {
		slog.ErrorContext(ctx, "search dependency panicked", "component", "search", "site", site, "panic_type", fmt.Sprintf("%T", r), "stack", string(debug.Stack()))
		*err = ErrPanicked
	}
}

// guard calls fn on this goroutine, a panic being ErrPanicked.
func guard(ctx context.Context, site string, fn func() error) (err error) {
	defer recovered(ctx, site, &err)
	return fn()
}

// recoverGo runs fn on a new goroutine of wg. Every search fan-out starts its
// goroutines here: a panic is ErrPanicked instead of the end of the process,
// and reaches failed, when set, like any error fn returns, so the caller fails
// the request and cancels its siblings.
func recoverGo(ctx context.Context, wg *sync.WaitGroup, site string, fn func() error, failed func(error)) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := guard(ctx, site, fn); err != nil && failed != nil {
			failed(err)
		}
	}()
}

// maxControlPlaneReads bounds the per-Corpus routing or coverage reads one
// search has in flight.
const maxControlPlaneReads = 4

// readEach calls read for indexes 0..n-1, taken in index order by at most
// maxControlPlaneReads workers, the caller being one, and returns each
// index's error. A failure cancels only the reads of higher indexes, so the
// lowest failing index keeps the error a serial loop would have returned.
func readEach(ctx context.Context, n int, site string, read func(context.Context, int) error) []error {
	errs, _ := readEachBeside(ctx, "", nil, n, site, read)
	return errs
}

// readEachBeside is readEach while lead runs, when set, on the calling
// goroutine, which joins the reads once lead returns; lead counts as one of
// the maxControlPlaneReads. A failed lead cancels every read and is returned
// with no read error, so the caller judges lead before any read.
func readEachBeside(ctx context.Context, leadSite string, lead func(context.Context) error, n int, site string, read func(context.Context, int) error) ([]error, error) {
	errs := make([]error, n)
	if lead == nil && n == 1 {
		errs[0] = guard(ctx, site, func() error { return read(ctx, 0) })
		return errs, nil
	}
	cancelAll := context.CancelFunc(func() {})
	if lead != nil {
		ctx, cancelAll = context.WithCancel(ctx)
		defer cancelAll()
	}
	ctxs := make([]context.Context, n)
	cancels := make([]context.CancelFunc, n)
	for i := range n {
		ctxs[i], cancels[i] = context.WithCancel(ctx)
	}
	defer func() {
		for _, cancel := range cancels {
			cancel()
		}
	}()
	var next atomic.Int64
	work := func() error {
		for i := int(next.Add(1) - 1); i < n; i = int(next.Add(1) - 1) {
			if errs[i] = ctxs[i].Err(); errs[i] != nil {
				continue
			}
			if errs[i] = guard(ctxs[i], site, func() error { return read(ctxs[i], i) }); errs[i] != nil {
				for _, cancel := range cancels[i+1:] {
					cancel()
				}
			}
		}
		return nil
	}
	var wg sync.WaitGroup
	workers := min(n, maxControlPlaneReads)
	if lead != nil {
		workers = min(n+1, maxControlPlaneReads)
	}
	for range workers - 1 {
		recoverGo(ctx, &wg, site, work, nil)
	}
	var leadErr error
	if lead != nil {
		if leadErr = guard(ctx, leadSite, func() error { return lead(ctx) }); leadErr != nil {
			cancelAll()
		}
	}
	_ = work()
	wg.Wait()
	if leadErr != nil {
		return make([]error, n), leadErr
	}
	return errs, nil
}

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
	sv := server{s: s, api: api, scope: scope, routes: routes, spaces: spaces, plan: plan, hydrated: map[string]hydratedCandidate{}, vectors: map[string][]float32{}, timing: timing, chain: chain, frames: frames, requestedProfile: out.Profile, localProfile: q.Profile, canFallback: canFallback}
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
		case errors.Is(err, ErrPluginInvalid):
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

// Phases is the time one search spent in each of its phases: authorizing and
// routing, reading space coverage, the retrieval plugin's rounds, encoding the
// query with each space's owner, querying the index, and hydrating candidates
// from canonical storage.
type Phases struct {
	Routing, Coverage, PluginRounds, QueryEncoding, IndexQuery, Hydration time.Duration
}

// add accumulates phase durations into p.
func (p *Phases) add(other Phases) {
	p.Routing += other.Routing
	p.Coverage += other.Coverage
	p.PluginRounds += other.PluginRounds
	p.QueryEncoding += other.QueryEncoding
	p.IndexQuery += other.IndexQuery
	p.Hydration += other.Hydration
}

// mergeWavePhases summarizes a concurrent wave of per-leg phases without
// exceeding the wave's wall-clock elapsed time.
func mergeWavePhases(legs []Phases, wall time.Duration) Phases {
	var merged Phases
	for _, leg := range legs {
		merged.Coverage = max(merged.Coverage, leg.Coverage)
		merged.PluginRounds = max(merged.PluginRounds, leg.PluginRounds)
		merged.QueryEncoding = max(merged.QueryEncoding, leg.QueryEncoding)
		merged.IndexQuery = max(merged.IndexQuery, leg.IndexQuery)
		merged.Hydration = max(merged.Hydration, leg.Hydration)
	}
	total := merged.Coverage + merged.PluginRounds + merged.QueryEncoding + merged.IndexQuery + merged.Hydration
	if total <= wall || total <= 0 {
		return merged
	}
	if wall <= 0 {
		return Phases{}
	}
	scale := func(d time.Duration) time.Duration {
		return time.Duration(float64(d) * float64(wall) / float64(total))
	}
	merged.Coverage = scale(merged.Coverage)
	merged.PluginRounds = scale(merged.PluginRounds)
	merged.QueryEncoding = scale(merged.QueryEncoding)
	merged.IndexQuery = scale(merged.IndexQuery)
	merged.Hydration = scale(merged.Hydration)
	return merged
}

// attrs are the phases as log attributes, preceded by the slowest one.
func (p *Phases) attrs() []any {
	named := []struct {
		name string
		d    time.Duration
	}{{"routing", p.Routing}, {"coverage", p.Coverage}, {"plugin_rounds", p.PluginRounds}, {"query_encoding", p.QueryEncoding}, {"index_query", p.IndexQuery}, {"hydration", p.Hydration}}
	slowest := named[0]
	out := []any{}
	for _, n := range named {
		if n.d > slowest.d {
			slowest = n
		}
		out = append(out, n.name+"_ms", n.d.Milliseconds())
	}
	return append([]any{"slowest_phase", slowest.name}, out...)
}

// spacePlan retains per-Corpus routing alongside the plugin's aggregate space
// descriptions. Unknown coverage does not disable a route. An absent served
// projection or current coverage with no vectors uses keywords instead. A
// background snapshot may predate ingestion and cannot disable a current route.
type spacePlan struct {
	spaces       []plugins.SearchSpace
	bySpace      map[string][]Route
	carried      map[string][]Route
	fallback     []Route
	empty        bool
	emptyCorpora map[string]bool
}

type routeCoverage struct {
	spaces []content.SpaceCoverage
	total  int64
}

func (s Service) resolveCoverage(ctx context.Context, org string, routes []Route) ([]routeCoverage, error) {
	ctx = s.coverageContext(ctx, org, routes)
	if covered, batched, err := s.Coverage.spacesBatch(ctx, s.Registry, org, routes); batched {
		return covered, err
	}
	covered := make([]routeCoverage, len(routes))
	errs := readEach(ctx, len(routes), "registry.vector_spaces", func(ctx context.Context, i int) (err error) {
		covered[i].spaces, covered[i].total, err = s.Coverage.spaces(ctx, s.Registry, org, routes[i])
		return err
	})
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return covered, nil
}

func searchSpaces(routes []Route, covered []routeCoverage, hybrid bool) spacePlan {
	plan := spacePlan{spaces: []plugins.SearchSpace{}, bySpace: map[string][]Route{}, carried: map[string][]Route{}, empty: len(covered) > 0, emptyCorpora: map[string]bool{}}
	var out []plugins.SearchSpace
	for i, coverage := range covered {
		r := routes[i]
		existing := len(out)
		spaces, total := coverage.spaces, coverage.total
		byID := map[string]content.SpaceCoverage{}
		corpusEmpty := len(spaces) > 0 && spaces[0].CorpusEmpty
		plan.emptyCorpora[r.CorpusID] = corpusEmpty
		plan.empty = plan.empty && corpusEmpty
		served := false
		for _, c := range spaces {
			if r.Generation.Carries(c.ID) {
				noProjection := c.ServingSegments != nil && *c.ServingSegments == 0
				noVectors := !c.CoverageUnknown && c.CoverageAgeMS == nil && c.TotalSegments != nil && c.Segments == 0
				if noProjection || noVectors {
					c.GenerationRole = content.SpaceEvaluation
				} else {
					plan.carried[c.ID] = append(plan.carried[c.ID], r)
					if c.GenerationRole == content.SpaceServed {
						plan.bySpace[c.ID] = append(plan.bySpace[c.ID], r)
						served = true
					}
				}
				byID[c.ID] = c
			}
		}
		if !served && !corpusEmpty {
			plan.fallback = append(plan.fallback, r)
		}
		if i == 0 || hybrid {
			for _, listed := range spaces {
				c, ok := byID[listed.ID]
				if !ok || slices.ContainsFunc(out, func(sp plugins.SearchSpace) bool { return sp.ID == c.ID }) {
					continue
				}
				owner := plugins.SpaceOwner{Kind: "engine"}
				if c.OwnerPluginID != "" {
					owner = plugins.SpaceOwner{Kind: "plugin", PluginID: c.OwnerPluginID, PluginVersion: c.OwnerPluginVersion}
				}
				out = append(out, plugins.SearchSpace{ID: c.ID, Owner: owner, Model: c.Model, Dimensions: c.VectorSpace.Dimensions, Metric: c.Metric,
					Indexes: nonNil(c.Indexes), QueryModalities: nonNil(c.QueryModalities), Role: c.GenerationRole, Coverage: plugins.SpaceCoverage{Segments: c.Segments, Total: ownerTotal(c, total), Unknown: c.CoverageUnknown, AgeMS: c.CoverageAgeMS}})
			}
			if i == 0 {
				continue
			}
		}
		// Explicit semantic/evaluation selections still require a common space.
		if !hybrid {
			out = slices.DeleteFunc(out, func(sp plugins.SearchSpace) bool {
				_, ok := byID[sp.ID]
				return !ok
			})
		}
		for j := range out {
			if hybrid && j >= existing {
				continue // A newly offered space already includes this Corpus.
			}
			if c, ok := byID[out[j].ID]; ok {
				if c.GenerationRole == content.SpaceServed {
					out[j].Role = content.SpaceServed
				}
				out[j].Coverage.Segments += c.Segments
				out[j].Coverage.Total += ownerTotal(c, total)
				out[j].Coverage.Unknown = out[j].Coverage.Unknown || c.CoverageUnknown
				if c.CoverageAgeMS != nil && (out[j].Coverage.AgeMS == nil || *c.CoverageAgeMS > *out[j].Coverage.AgeMS) {
					out[j].Coverage.AgeMS = c.CoverageAgeMS
				}
			}
		}
	}
	if out == nil {
		out = []plugins.SearchSpace{}
	}
	plan.spaces = out
	return plan
}

func nonNil(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

// maxHydrationBatches bounds the hydration batches of one candidate request.
const maxHydrationBatches = 3

// server serves the candidate requests of one search.
type server struct {
	s      Service
	api    plugins.API
	scope  corpus.Scope
	routes []Route
	spaces []plugins.SearchSpace
	plan   spacePlan
	mu     sync.Mutex
	// hydrated indexes hydrated segments for ranking replies and transcript checks.
	hydrated map[string]hydratedCandidate
	// The hydration caches are local to this profile invocation's fixed scope.
	// Delegated reads always hydrate against the live authorization fence.
	leads  map[segmentationKey]*content.Lead
	absent map[candidateKey]bool
	// vectors caches query encodings when no pin-aware encoder is configured.
	vectors map[string][]float32
	// keywordCandidates avoids querying the same fallback partition for every
	// healthy space. Keys include the full effective lexical request.
	keywordCandidates map[string][]content.Candidate
	keywordFlights    map[string]*keywordCall
	timing            *Phases
	chain             *searchChain
	frames            []*profileSpend
	requestedProfile  string
	localProfile      string
	canFallback       bool
	fallback          *Result
}

type keywordCall struct {
	done chan struct{}
	res  []content.Candidate
	err  error
	// abandoned reports a leader whose own request was canceled, as when a
	// lower-index sibling failed: its error is not the waiters' to inherit.
	abandoned bool
}

// sharedKeywords answers one keyword fallback request once per server: from
// the cache, by waiting for the request already in flight, or by asking the
// index. A waiter whose leader was canceled asks again under its own context,
// so a sibling's cancellation never replaces a lower-index error.
func (sv *server) sharedKeywords(ctx context.Context, key string, search func() ([]content.Candidate, error)) ([]content.Candidate, error) {
	for {
		sv.mu.Lock()
		if cached, ok := sv.keywordCandidates[key]; ok {
			sv.mu.Unlock()
			return cached, nil
		}
		if flight, ok := sv.keywordFlights[key]; ok {
			sv.mu.Unlock()
			select {
			case <-flight.done:
			case <-ctx.Done():
				return nil, ErrUnavailable
			}
			if flight.err == nil {
				return flight.res, nil
			}
			if flight.abandoned && ctx.Err() == nil {
				continue
			}
			return nil, unavailable(flight.err)
		}
		flight := &keywordCall{done: make(chan struct{})}
		if sv.keywordFlights == nil {
			sv.keywordFlights = map[string]*keywordCall{}
		}
		sv.keywordFlights[key] = flight
		sv.mu.Unlock()

		res, err := search()
		flight.res, flight.err, flight.abandoned = res, err, err != nil && ctx.Err() != nil
		sv.mu.Lock()
		delete(sv.keywordFlights, key)
		if err == nil {
			if sv.keywordCandidates == nil {
				sv.keywordCandidates = map[string][]content.Candidate{}
			}
			sv.keywordCandidates[key] = res
		}
		sv.mu.Unlock()
		close(flight.done)
		if err != nil {
			return nil, unavailable(err)
		}
		return res, nil
	}
}

// keywordLeg is the keyword fallback request of one candidate request,
// running beside its vector search.
type keywordLeg struct {
	cancel context.CancelFunc
	done   chan struct{}
	res    []content.Candidate
	err    error
	// searchStart and searchDone bound this leg's own index query; both stay
	// zero when another leg's identical request answered it.
	searchStart, searchDone time.Time
}

// startKeywordFallback starts the keyword request that the vector request pq
// sends, in its place, to the fallback routes, sharing it within the search
// through sharedKeywords.
func (sv *server) startKeywordFallback(ctx context.Context, k int, pq Request, fallback []Route) *keywordLeg {
	kwCtx, cancel := context.WithCancel(ctx)
	kw := &keywordLeg{cancel: cancel, done: make(chan struct{})}
	keywords := pq
	keywords.Mode, keywords.Space, keywords.Vector, keywords.Pending, keywords.Hybrid = "lexical", "", nil, nil, nil
	keywords.K = fetchFor(k, fallback, keywords.Field)
	keywords.CorpusIDs = nil
	for _, route := range fallback {
		keywords.CorpusIDs = append(keywords.CorpusIDs, route.CorpusID)
	}
	key, err := json.Marshal(keywords)
	if err != nil {
		kw.err = ErrUnsupported
		close(kw.done)
		return kw
	}
	kk := string(key)
	if principals, enforced := visibility.Principals(ctx); enforced {
		// The index filters these candidates by the caller's principals.
		// They are shared only within this search (sv), under the same
		// principals; hydration still rechecks each one, uncached.
		who, err := json.Marshal(principals)
		if err != nil {
			kw.err = ErrUnsupported
			close(kw.done)
			return kw
		}
		kk = string(who) + "\x00" + kk
	}
	if ForceModalityFilter(ctx) {
		kk += "\x01forced"
	}
	go func() {
		defer close(kw.done)
		kw.err = guard(kwCtx, "projection.keyword_fallback", func() (err error) {
			kw.res, err = sv.sharedKeywords(kwCtx, kk, func() (found []content.Candidate, err error) {
				kw.searchStart = time.Now()
				defer func() { kw.searchDone = time.Now() }()
				err = guard(kwCtx, "projection.search", func() (err error) {
					found, err = sv.s.Projection.Search(kwCtx, fallback, sv.scope, keywords)
					return err
				})
				return found, err
			})
			return err
		})
	}()
	return kw
}

// wait returns the keyword candidates once the request ended.
func (kw *keywordLeg) wait() ([]content.Candidate, error) {
	<-kw.done
	return kw.res, kw.err
}

// stop cancels a keyword request whose answer is no longer needed and waits
// for it, so that it never outlives its candidate request.
func (kw *keywordLeg) stop() {
	kw.cancel()
	<-kw.done
}

type fetchedCandidates struct {
	unique              []content.Candidate
	vectorRoutes        []Route
	fallbackRoutes      []Route
	phases              Phases
	requestedModalities []string
	modalityOmitted     atomic.Bool
}

// serveRound executes all candidate requests of one round. When a round issues
// multiple requests, candidate fetching (encoding, index search, composed
// profiles) runs concurrently while preserving deterministic served order and
// lowest-index error precedence, and overlapping segments across requests are
// hydrated together per wave.
func (sv *server) serveRound(ctx context.Context, q Request, requests []plugins.CandidateRequest) ([][]plugins.Candidate, error) {
	if len(requests) == 0 {
		return [][]plugins.Candidate{}, nil
	}
	if len(requests) == 1 {
		c := requests[0]
		if c.Primitive == plugins.PrimitiveProfile {
			cands, fb, phases, err := sv.serveProfile(ctx, q, c)
			if err != nil {
				return nil, err
			}
			if fb != nil && sv.fallback == nil {
				sv.fallback = fb
			}
			sv.timing.add(phases)
			return [][]plugins.Candidate{cands}, nil
		}
		fc, err := sv.fetchCandidates(ctx, q, c)
		sv.timing.add(fc.phases)
		if err != nil {
			return nil, err
		}
		sv.chain.addVectors(fc.vectorRoutes)
		sv.chain.addDegraded(fc.fallbackRoutes)
		served := make([][]plugins.Candidate, 1)
		if err := sv.hydrateRound(ctx, q, requests, []*fetchedCandidates{fc}, served); err != nil {
			return nil, err
		}
		return served, nil
	}

	n := len(requests)
	served := make([][]plugins.Candidate, n)
	fetched := make([]*fetchedCandidates, n)
	fallbacks := make([]*Result, n)
	legPhases := make([]Phases, n)
	errs := make([]error, n)
	ctxs := make([]context.Context, n)
	cancels := make([]context.CancelFunc, n)
	for i := range n {
		ctxs[i], cancels[i] = context.WithCancel(ctx)
	}
	defer func() {
		for _, cancel := range cancels {
			cancel()
		}
	}()

	profileIndices := make([]int, 0, n)
	for i, c := range requests {
		if c.Primitive == plugins.PrimitiveProfile {
			profileIndices = append(profileIndices, i)
		}
	}
	// When a round composes multiple profile requests, execute those profile
	// calls sequentially in index order so each sees the exact remaining cost
	// allowance after preceding paid work, while still running primitive legs
	// concurrently alongside them.
	serializeProfiles := len(profileIndices) > 1

	// failed records request i's error and cancels only higher-index
	// requests, so lower-index error precedence is never poisoned by a
	// sibling cancellation.
	failed := func(i int) func(error) {
		return func(err error) {
			errs[i] = err
			for _, cancel := range cancels[i+1:] {
				cancel()
			}
		}
	}
	fetchStart := time.Now()
	var wg sync.WaitGroup
	var round *roundVisibility
	_, enforced := visibility.Principals(ctx)
	if enforced && n-len(profileIndices) > 1 {
		round = &roundVisibility{checks: make(map[roundVisibilityScope]map[string]int64)}
	}
	var modRound *roundModality
	if n-len(profileIndices) > 1 {
		modRound = &roundModality{checks: make(map[roundModalityScope]map[string]uint8)}
	}
	fetchPrimitive := func(i int, c plugins.CandidateRequest, forceModality bool) {
		legCtx := ctxs[i]
		if round != nil {
			legCtx = context.WithValue(legCtx, roundVisibilityKey{}, round)
		}
		if modRound != nil {
			legCtx = context.WithValue(legCtx, roundModalityKey{}, modRound)
		}
		if forceModality {
			legCtx = WithForceModalityFilter(legCtx)
		}
		recoverGo(legCtx, &wg, "candidate_request", func() error {
			fc, err := sv.fetchCandidates(legCtx, q, c)
			fetched[i] = fc
			if fc != nil {
				legPhases[i] = fc.phases
			}
			return err
		}, failed(i))
	}
	for i, c := range requests {
		if c.Primitive == plugins.PrimitiveProfile {
			if !serializeProfiles {
				recoverGo(ctxs[i], &wg, "candidate_request", func() error {
					var err error
					served[i], fallbacks[i], legPhases[i], err = sv.serveProfile(ctxs[i], q, c)
					return err
				}, failed(i))
			}
			continue
		}
		fetchPrimitive(i, c, false)
	}
	if serializeProfiles {
		current := profileIndices[0]
		recoverGo(ctx, &wg, "profile_requests", func() error {
			var serialPhases Phases
			// Attribute sequential profile legs as one summed concurrent lane
			// so mergeWavePhases does not collapse their sequential durations via max.
			defer func() { legPhases[profileIndices[0]] = serialPhases }()
			for _, i := range profileIndices {
				current = i
				if err := ctxs[i].Err(); err != nil {
					return err
				}
				var ph Phases
				var err error
				served[i], fallbacks[i], ph, err = sv.serveProfile(ctxs[i], q, requests[i])
				serialPhases.add(ph)
				if err != nil {
					return err
				}
			}
			return nil
		}, func(err error) { failed(current)(err) })
	}
	wg.Wait()
	sv.timing.add(mergeWavePhases(legPhases, time.Since(fetchStart)))

	for i := range n {
		if errs[i] != nil {
			return nil, errs[i]
		}
	}
	if round != nil || modRound.hasChecks() {
		for attempt := range 2 {
			checkStart := time.Now()
			visCurrent, modCurrent := true, true
			var visErr, modErr error
			checkVis := round != nil
			checkMod := modRound.hasChecks()
			if checkVis && checkMod {
				var fenceWG sync.WaitGroup
				fenceWG.Add(1)
				go func() {
					defer fenceWG.Done()
					modCurrent, modErr = modRound.current(ctx)
				}()
				visCurrent, visErr = round.current(ctx)
				fenceWG.Wait()
			} else if checkVis {
				visCurrent, visErr = round.current(ctx)
			} else if checkMod {
				modCurrent, modErr = modRound.current(ctx)
			}
			sv.timing.IndexQuery += time.Since(checkStart)
			if visErr != nil {
				return nil, unavailable(visErr)
			}
			if visCurrent && modErr == nil && modCurrent {
				break
			}
			if !visCurrent && attempt == 1 {
				return nil, ErrUnavailable
			}
			// Discard all primitive rows and retry on a fresh snapshot with
			// explicit modality filters enforced. Composed profiles have their
			// own fences and are not replayed.
			if round != nil {
				clear(round.checks)
			}
			modRound.reset()
			clear(legPhases)
			retryStart := time.Now()
			for i, c := range requests {
				if c.Primitive != plugins.PrimitiveProfile {
					fetchPrimitive(i, c, true)
				}
			}
			wg.Wait()
			sv.timing.add(mergeWavePhases(legPhases, time.Since(retryStart)))
			for _, err := range errs {
				if err != nil {
					return nil, err
				}
			}
			if round == nil {
				break
			}
		}
	}
	for i := range n {
		if fallbacks[i] != nil && sv.fallback == nil {
			sv.fallback = fallbacks[i]
		}
		if fc := fetched[i]; fc != nil {
			sv.chain.addVectors(fc.vectorRoutes)
			sv.chain.addDegraded(fc.fallbackRoutes)
		}
	}
	if err := sv.hydrateRound(ctx, q, requests, fetched, served); err != nil {
		return nil, err
	}
	return served, nil
}

// fetchCandidates runs one non-profile candidate request through query
// encoding and the projection, returning deduplicated index candidates in best-
// first order without mutating sv.timing or sv.chain.
func (sv *server) fetchCandidates(ctx context.Context, q Request, c plugins.CandidateRequest) (*fetchedCandidates, error) {
	fc := &fetchedCandidates{}
	text := c.QueryText
	if text != "" {
		normalized, err := normalizeQuery(text)
		if err != nil {
			return fc, ErrUnsupported
		}
		text = normalized
	}
	pq := Request{EvaluationPlugin: q.EvaluationPlugin, Query: text, CorpusIDs: q.CorpusIDs, SourceNamespaces: q.SourceNamespaces, Modalities: q.Modalities, Metadata: q.Metadata, RecordIDs: q.RecordIDs, VersionIDs: q.VersionIDs, GroupBy: c.GroupBy, IncludeLead: c.IncludeLead, Space: c.Space, Field: c.EffectiveField(), Limit: c.K}
	switch c.Primitive {
	case plugins.PrimitiveBM25:
		pq.Mode, pq.Space = "lexical", ""
	case plugins.PrimitiveNearVector:
		pq.Mode = "semantic"
	case plugins.PrimitiveHybrid:
		pq.Mode = "hybrid"
		pq.Hybrid = &HybridOptions{Alpha: c.EffectiveAlpha(), Fusion: c.EffectiveFusion()}
	}
	if m := c.KeywordMatch; m != nil && pq.Mode != "semantic" {
		pq.KeywordMatch = &KeywordMatch{Operator: m.Operator, MinimumOrTokensMatch: m.MinimumOrTokensMatch}
	}
	pq.RegionLabels, pq.ExcludeRegionLabels = q.RegionLabels, q.ExcludeRegionLabels
	if c.Filter != nil && (len(c.Filter.RegionLabels) > 0 || len(c.Filter.ExcludeRegionLabels) > 0) {
		pq.RegionLabels, pq.ExcludeRegionLabels = c.Filter.RegionLabels, c.Filter.ExcludeRegionLabels
	}
	routes := sv.routes
	var fallback []Route
	if q.Mode == "hybrid" && q.EvaluationPlugin == "" && pq.Mode != "lexical" && sv.s.Registry != nil {
		routes = sv.plan.bySpace[c.Space]
		// A ranker may explicitly select an offered evaluation space of a
		// serving owner. A globally served space uses only each Corpus's
		// served routes, never another Corpus's evaluation vectors.
		if slices.ContainsFunc(sv.spaces, func(sp plugins.SearchSpace) bool { return sp.ID == c.Space && sp.Role == content.SpaceEvaluation }) {
			routes = sv.plan.carried[c.Space]
		}
		if pq.Mode == "hybrid" {
			for _, route := range sv.routes {
				if !sv.plan.emptyCorpora[route.CorpusID] && !slices.ContainsFunc(routes, func(vectorRoute Route) bool { return vectorRoute.CorpusID == route.CorpusID }) {
					fallback = append(fallback, route)
				}
			}
		}
	}
	pq.K = fetchFor(c.K, routes, pq.Field)
	if c.Filter != nil && len(c.Filter.SourceNamespaces) > 0 {
		pq.SourceNamespaces = c.Filter.SourceNamespaces
		for _, r := range routes {
			if !r.Generation.SourceNamespaceProjected {
				return fc, ErrSourceFilterUnavailable
			}
		}
		for _, r := range fallback {
			if !r.Generation.SourceNamespaceProjected {
				return fc, ErrSourceFilterUnavailable
			}
		}
	}
	if c.Filter != nil && len(c.Filter.Modalities) > 0 {
		if !validModalities(c.Filter.Modalities) {
			return fc, fmt.Errorf("%w: invalid modality filter", ErrPluginInvalid)
		}
		pq.Modalities = c.Filter.Modalities
		// Validate modality projection only against routes this candidate leg
		// will actually query: a space-scoped visual leg must not fail because
		// a text-only Corpus in the same search lacks that space and predates
		// modality projection.
		for _, r := range routes {
			if !r.Generation.ModalityProjected {
				return fc, ErrModalityFilterUnavailable
			}
		}
		for _, r := range fallback {
			if !r.Generation.ModalityProjected {
				return fc, ErrModalityFilterUnavailable
			}
		}
	}
	fc.requestedModalities = pq.Modalities
	if len(pq.Modalities) > 0 {
		ctx = WithModalityOmissionTracker(ctx, &fc.modalityOmitted)
	}
	// enc is the query encoding running beside the search, when the
	// projection accepts a pending vector; searchCtx ends if it fails.
	var enc *pendingEncode
	searchCtx := ctx
	if pq.Mode != "lexical" && len(routes) > 0 {
		if c.Vector != nil {
			pq.Vector = plugins.Float32s(c.Vector)
		} else {
			encode := func(ctx context.Context) ([]float32, time.Duration, error) {
				if c.QueryBlobID != "" {
					// The session admits only the search's own query Blob, which
					// Search verified before the first round.
					return sv.encodeImage(ctx, c.Space, c.QueryBlobID)
				}
				return sv.encode(ctx, c.Space, text, queryTargets(c.Filter))
			}
			if pending, ok := sv.s.Projection.(PendingVectorProjection); ok && pending.AcceptsPendingVector() {
				// The projection starts its keyword leg and its visibility
				// reads while the encoder runs, and waits for the vector only
				// where it queries the vector index.
				var cancelSearch context.CancelFunc
				searchCtx, cancelSearch = context.WithCancel(ctx)
				defer cancelSearch()
				enc = startEncode(ctx, encode, cancelSearch)
				defer enc.stop()
				pq.Pending = enc.vector
			} else {
				vector, elapsed, err := encode(ctx)
				fc.phases.QueryEncoding += elapsed
				if err != nil {
					return fc, err
				}
				pq.Vector = vector
			}
		}
	}
	if fusion, ok := sv.s.Projection.(RouteRankFusion); ok && len(fallback) > 0 {
		pq.RankAcrossRoutes = fusion.UsesRouteRankFusion(sv.routes)
	}
	searchIn := func(ctx context.Context, routes []Route, request Request) (found []content.Candidate, err error) {
		phase := time.Now()
		defer func() { fc.phases.IndexQuery += time.Since(phase) }()
		err = guard(ctx, "projection.search", func() (err error) {
			found, err = sv.s.Projection.Search(ctx, routes, sv.scope, request)
			return err
		})
		return found, err
	}
	// The keyword fallback of the Corpora that do not serve the leg's space
	// does not depend on the vector search: it runs beside it, so a mixed
	// multi-Corpus search waits for the slower of the two instead of their
	// sum. Its errors keep their precedence: an encoder or vector failure is
	// returned first and stops the keyword request.
	var kw *keywordLeg
	if len(fallback) > 0 {
		kw = sv.startKeywordFallback(ctx, c.K, pq, fallback)
		defer kw.stop()
	}
	found := []content.Candidate{}
	vectorDone := time.Now()
	if len(routes) > 0 {
		var err error
		found, err = searchIn(searchCtx, routes, pq)
		vectorDone = time.Now()
		if enc != nil {
			// The encoder's own failure is the error, as when it ran first;
			// a search that failed first stops the encoder and waits for it.
			if err != nil {
				enc.stop()
			}
			<-enc.finished
			fc.phases.QueryEncoding += enc.elapsed
			if enc.failed {
				return fc, enc.err
			}
		}
		if err != nil {
			return fc, unavailable(err)
		}
		if q.EvaluationPlugin == "" && pq.Mode != "lexical" {
			fc.vectorRoutes = routes
		}
	}
	if kw != nil {
		more, err := kw.wait()
		// Only the part of the keyword request that outlasted the vector
		// search adds to the leg's index time.
		if !kw.searchDone.IsZero() {
			from := vectorDone
			if kw.searchStart.After(from) {
				from = kw.searchStart
			}
			fc.phases.IndexQuery += max(0, kw.searchDone.Sub(from))
		}
		if err != nil {
			return fc, err
		}
		if !pq.RankAcrossRoutes {
			found, more = NormalizeCandidateRanks(found), NormalizeCandidateRanks(more)
		}
		found = append(found, more...)
		fc.fallbackRoutes = fallback
		slices.SortStableFunc(found, func(a, b content.Candidate) int {
			return cmp.Or(cmp.Compare(b.Score, a.Score), cmp.Compare(a.SegmentID, b.SegmentID))
		})
	}
	routed := map[string]Route{}
	for _, r := range sv.routes {
		routed[r.Generation.ID] = r
	}
	// Keep the first object of each segment: the index returns the best first.
	seen := map[string]bool{}
	for _, f := range found {
		if _, ok := routed[f.GenerationID]; !ok || seen[f.SegmentID] {
			continue
		}
		seen[f.SegmentID] = true
		f.EvaluationPlugin, f.EvaluationSpace = q.EvaluationPlugin, q.Space
		fc.unique = append(fc.unique, f)
	}
	return fc, nil
}

// pendingEncode is a query encoding running on its own goroutine.
type pendingEncode struct {
	vector   *PendingVector
	cancel   context.CancelFunc
	finished chan struct{}
	// stopped is set before the search ends the encoder, so that the
	// encoder's cancellation is not mistaken for its failure.
	stopped atomic.Bool
	// elapsed and err are the encoder's own, valid once finished is closed;
	// failed reports an error the encoder returned on its own.
	elapsed time.Duration
	err     error
	failed  bool
}

// stop ends an encoder whose answer the search no longer needs.
func (e *pendingEncode) stop() {
	e.stopped.Store(true)
	e.cancel()
}

// startEncode runs encode on a new goroutine. A panic is ErrPanicked, as it is
// for the encoder of a serial search. When the encoder fails, onFailure stops
// the search that waits for its vector.
func startEncode(ctx context.Context, encode func(context.Context) ([]float32, time.Duration, error), onFailure func()) *pendingEncode {
	ctx, cancel := context.WithCancel(ctx)
	vector, resolve := NewPendingVector()
	enc := &pendingEncode{vector: vector, cancel: cancel, finished: make(chan struct{})}
	go func() {
		defer close(enc.finished)
		var v []float32
		enc.err = guard(ctx, "query.encode", func() (err error) {
			v, enc.elapsed, err = encode(ctx)
			return err
		})
		enc.failed = enc.err != nil && !enc.stopped.Load()
		resolve(v, enc.err)
		if enc.failed {
			onFailure()
		}
	}()
	return enc
}

// dedupCandidatesByVersion pre-deduplicates candidates with a non-empty
// VersionID while preserving exact ranking order. Candidates without a
// VersionID are never dropped because they cannot be proven to share a Record
// before hydration.
func dedupCandidatesByVersion(unique []content.Candidate) []content.Candidate {
	if len(unique) <= 1 {
		return unique
	}
	var seen map[string]struct{}
	var out []content.Candidate
	for i, f := range unique {
		if f.VersionID == "" {
			if out != nil {
				out = append(out, f)
			}
			continue
		}
		if seen == nil {
			seen = make(map[string]struct{}, len(unique))
		}
		if _, dup := seen[f.VersionID]; dup {
			if out == nil {
				out = make([]content.Candidate, i, len(unique)-1)
				copy(out, unique[:i])
			}
			continue
		}
		seen[f.VersionID] = struct{}{}
		if out != nil {
			out = append(out, f)
		}
	}
	if out == nil {
		return unique
	}
	return out
}

// wave1Headroom returns bounded Wave-1 hydration headroom for legs whose
// post-hydration filters (record grouping, omitted modality defense-in-depth,
// or vector embedding coverage verification) can drop candidates after
// hydration. Unfiltered legs keep exact size so they read only what they keep.
func wave1Headroom(c plugins.CandidateRequest, fc *fetchedCandidates) int {
	if c.GroupBy != plugins.GroupByRecord &&
		!(fc.modalityOmitted.Load() && len(fc.requestedModalities) > 0) &&
		c.Primitive != plugins.PrimitiveNearVector {
		return 0
	}
	return min(max(c.K/8, 2), 6)
}

// hydrateRound hydrates fetched candidates across all non-profile requests in
// the round wave-by-wave, coalescing overlapping SegmentIDs into one batch
// lookup per wave so Postgres and blob reads are never duplicated across legs.
func (sv *server) hydrateRound(ctx context.Context, q Request, requests []plugins.CandidateRequest, fetched []*fetchedCandidates, served [][]plugins.Candidate) error {
	type legState struct {
		unique   []content.Candidate
		next     int
		out      []plugins.Candidate
		hydrated []content.Hydrated
		records  map[string]bool
	}
	routed := make(map[string]Route, len(sv.routes))
	for _, r := range sv.routes {
		routed[r.Generation.ID] = r
	}
	states := make([]*legState, len(requests))
	active := false
	for i, fc := range fetched {
		if fc == nil {
			continue
		}
		unique := fc.unique
		if requests[i].GroupBy == plugins.GroupByRecord {
			unique = dedupCandidatesByVersion(unique)
		}
		states[i] = &legState{unique: unique, out: []plugins.Candidate{}, hydrated: []content.Hydrated{}, records: map[string]bool{}}
		if len(unique) > 0 && requests[i].K > 0 {
			active = true
		}
	}
	if !active {
		for i, st := range states {
			if st != nil {
				served[i] = st.out
			}
		}
		return nil
	}

	type legWave struct {
		candidates []content.Candidate
		indices    []int
	}

	// Lead passages of opted-in legs resolve inside the wave's own hydration
	// lookup when the repository inlines them.
	inlineLeads := sv.api.Speaks(plugins.FeatureRichRetrievalCandidates) && sv.s.Content.HydratesLeads()
	for batch := 1; ; batch++ {
		waves := make([]legWave, len(requests))
		var combined []content.Candidate
		dedup := map[candidateKey]int{}
		overlap := false
		for i, st := range states {
			if st == nil {
				continue
			}
			unique := st.unique
			c := requests[i]
			if st.next >= len(unique) || len(st.out) >= c.K {
				continue
			}
			size := c.K - len(st.out)
			if st.next == 0 {
				size += wave1Headroom(c, fetched[i])
			} else {
				if len(st.out) == 0 || batch == maxHydrationBatches {
					size = len(unique)
				} else {
					size = max(size, (size*st.next+len(st.out)-1)/len(st.out))
				}
			}
			wave := unique[st.next:min(len(unique), st.next+size)]
			st.next += len(wave)
			idxs := make([]int, len(wave))
			for j, f := range wave {
				key := candidateKeyOf(f)
				idx, ok := dedup[key]
				if !ok {
					idx = len(combined)
					dedup[key] = idx
					combined = append(combined, f)
				} else {
					overlap = true
				}
				if inlineLeads && c.IncludeLead {
					combined[idx].IncludeLead = true
				}
				idxs[j] = idx
			}
			waves[i] = legWave{candidates: wave, indices: idxs}
		}
		if len(combined) == 0 {
			break
		}
		phase := time.Now()
		hydrated, err := sv.hydrate(ctx, combined)
		sv.timing.Hydration += time.Since(phase)
		if err != nil {
			return err
		}
		// Each leg supplies its own score and optional attachments. Reuse
		// the common candidate fields for overlapping hits in this wave.
		var projected map[int]plugins.Candidate
		if overlap {
			projected = make(map[int]plugins.Candidate)
		}
		for i, wave := range waves {
			if len(wave.candidates) == 0 {
				continue
			}
			st := states[i]
			c := requests[i]
			for j, f := range wave.candidates {
				idx := wave.indices[j]
				h, ok := hydrated[idx]
				if !ok {
					continue
				}
				if fetched[i].modalityOmitted.Load() && len(fetched[i].requestedModalities) > 0 &&
					!slices.Contains(fetched[i].requestedModalities, h.Segment.Derivation.InferredModality()) {
					continue
				}
				// A vector hit on the served space counts only with its embedding
				// coverage, as in a semantic search.
				if c.Primitive == plugins.PrimitiveNearVector && (routed[f.GenerationID].Generation.Serves(c.Space) || q.EvaluationPlugin != "") && h.EmbeddingID == "" {
					continue
				}
				if c.GroupBy == plugins.GroupByRecord {
					if st.records[h.RecordID] {
						continue
					}
					st.records[h.RecordID] = true
				}
				candidate, ok := projected[idx]
				if !ok {
					candidate = sv.candidate(h, 0, "")
					if overlap {
						projected[idx] = candidate
					}
				}
				candidate.Score = f.Score
				st.out = append(st.out, candidate)
				st.hydrated = append(st.hydrated, h)
				sv.chain.addVisibleCandidate(visibilityCandidate(h, q))
				if len(st.out) == c.K {
					break
				}
			}
		}
	}
	withLeads := sv.api.Speaks(plugins.FeatureRichRetrievalCandidates)
	withThumbnails := sv.s.ThumbnailBytes != nil && sv.api.Speaks(plugins.FeatureCandidateThumbnails)
	var leadOuts [][]plugins.Candidate
	var leadHydrated [][]content.Hydrated
	var thumbnailLegs []thumbnailLeg
	for i, st := range states {
		if st == nil || len(st.out) == 0 {
			continue
		}
		if withLeads && requests[i].IncludeLead {
			leadOuts = append(leadOuts, st.out)
			leadHydrated = append(leadHydrated, st.hydrated)
		}
		if withThumbnails && requests[i].Thumbnails > 0 {
			thumbnailLegs = append(thumbnailLegs, thumbnailLeg{st.out, st.hydrated, requests[i].Thumbnails})
		}
	}
	if err := sv.attachRoundExtras(ctx, q, leadOuts, leadHydrated, thumbnailLegs); err != nil {
		return err
	}
	for i, st := range states {
		if st != nil {
			served[i] = st.out
		}
	}
	return nil
}

func (sv *server) attachRoundExtras(ctx context.Context, q Request, leadOuts [][]plugins.Candidate, leadHydrated [][]content.Hydrated, thumbnailLegs []thumbnailLeg) error {
	switch {
	case len(leadOuts) == 0:
		sv.timing.Hydration += sv.s.attachThumbnailsBatch(ctx, thumbnailLegs)
		return nil
	case len(thumbnailLegs) == 0:
		elapsed, err := sv.attachLeadsBatch(ctx, q, leadOuts, leadHydrated)
		sv.timing.Hydration += elapsed
		return err
	}

	// Both lanes read the hydrated hits and write distinct candidate fields.
	// Join before exposing candidates to the ranker and charge the overlap once.
	start := time.Now()
	group, ctx := errgroup.WithContext(ctx)
	group.Go(func() error {
		return guard(ctx, "candidate.leads", func() error {
			_, err := sv.attachLeadsBatch(ctx, q, leadOuts, leadHydrated)
			return err
		})
	})
	group.Go(func() error {
		return guard(ctx, "candidate.thumbnails", func() error {
			sv.s.attachThumbnailsBatch(ctx, thumbnailLegs)
			return nil
		})
	})
	err := group.Wait()
	sv.timing.Hydration += time.Since(start)
	return err
}

// fetch is how many projected objects serving k candidates asks a legacy
// (non-item-projected) index for: three per candidate, since a segment has up
// to three objects (its lexical anchor and one or, while its embedding is
// replaced, two enriched objects), and never fewer than CandidateLimit, so the
// index query, and therefore its ranking, does not depend on k.
func fetch(k int) int {
	return max(3*k, CandidateLimit)
}

// fetchFor bounds the projection query depth for the routed generations.
// Unified item-keyword generations (ItemKeywordsProjected) already deduplicate
// items/segments inside the projection adapter, so they need only bounded
// hydration headroom above k instead of the 3x legacy overfetch. FieldLexical
// still queries the legacy passage path and keeps the 3x floor.
func fetchFor(k int, routes []Route, field string) int {
	if len(routes) > 0 && field != FieldLexical {
		allItemProjected := true
		for _, r := range routes {
			if !r.Generation.ItemKeywordsProjected {
				allItemProjected = false
				break
			}
		}
		if allItemProjected {
			if k <= 0 {
				return CandidateLimit
			}
			return k + min(max(k/4, 5), 20)
		}
	}
	return fetch(k)
}

// candidateKey identifies a lookup within a fixed organization and scope.
type candidateKey struct {
	segmentID, generationID, versionID string
	evaluationPlugin, evaluationSpace  string
}

func candidateKeyOf(f content.Candidate) candidateKey {
	return candidateKey{f.SegmentID, f.GenerationID, f.VersionID, f.EvaluationPlugin, f.EvaluationSpace}
}

type hydratedCandidate struct {
	content.Hydrated
	// Only the exact canonical lookup can reuse this entry. Composed hits
	// and delegated reads leave the key unset.
	key candidateKey
}

type segmentationKey struct {
	versionID, segmentationID, generationID string
	evaluationPlugin, evaluationSpace       string
}

func segmentationKeyOf(h content.Hydrated, f content.Candidate) segmentationKey {
	return segmentationKey{h.VersionID, h.SegmentationID, h.GenerationID, f.EvaluationPlugin, f.EvaluationSpace}
}

// hydrate reads candidates from canonical storage in one batch. Within the
// same unrestricted profile invocation, repeated lookups reuse metadata and
// an inline lead resolved for another passage of the same segmentation.
func (sv *server) hydrate(ctx context.Context, found []content.Candidate) (map[int]content.Hydrated, error) {
	out := make(map[int]content.Hydrated, len(found))
	_, enforced := visibility.Principals(ctx)
	var batch []content.Candidate
	var at []int
	inlineLeads := sv.s.Content.HydratesLeads()
	sv.mu.Lock()
	for i, f := range found {
		if !enforced {
			key := candidateKeyOf(f)
			if entry, cached := sv.hydrated[f.SegmentID]; cached && entry.key == key {
				h := entry.Hydrated
				if f.IncludeLead && inlineLeads && h.Lead == nil && h.Segment.Derivation.Ordinal > 0 {
					h.Lead = sv.leads[segmentationKeyOf(h, f)]
				}
				if !f.IncludeLead || !inlineLeads || h.Lead != nil || h.Segment.Derivation.Ordinal <= 0 {
					out[i] = h
					continue
				}
			}
			if sv.absent[key] {
				continue
			}
		}
		batch, at = append(batch, f), append(at, i)
	}
	sv.mu.Unlock()
	if len(batch) == 0 {
		return out, nil
	}
	var hydrated map[int]content.Hydrated
	err := guard(ctx, "content.hydrate", func() (err error) {
		hydrated, err = sv.s.Content.Hydrate(ctx, sv.scope, batch)
		return err
	})
	if err != nil {
		return nil, unavailable(err)
	}
	sv.mu.Lock()
	defer sv.mu.Unlock()
	for j, f := range batch {
		h, ok := hydrated[j]
		if enforced {
			if ok {
				out[at[j]] = h
				sv.hydrated[h.Segment.ID] = hydratedCandidate{Hydrated: h}
			}
			continue
		}
		key := candidateKeyOf(f)
		if !ok {
			if sv.absent == nil {
				sv.absent = make(map[candidateKey]bool)
			}
			sv.absent[key] = true
			// Keep the original transcript entry for ranking or rechecks,
			// but disable further reuse of this lookup.
			if entry, exists := sv.hydrated[f.SegmentID]; exists && entry.key == key {
				entry.key = candidateKey{}
				sv.hydrated[f.SegmentID] = entry
			}
			continue
		}
		// An empty inline lead can mean the candidate is itself the lead.
		// Only a concrete lead can be shared with a different passage.
		if h.Lead != nil && h.Lead.SegmentID != "" && h.SegmentationID != "" && h.VersionID != "" {
			if sv.leads == nil {
				sv.leads = make(map[segmentationKey]*content.Lead)
			}
			sv.leads[segmentationKeyOf(h, f)] = h.Lead
		}
		if entry := sv.hydrated[h.Segment.ID]; entry.key == key && h.Lead == nil {
			h.Lead = entry.Lead
		}
		out[at[j]] = h
		sv.hydrated[h.Segment.ID] = hydratedCandidate{Hydrated: h, key: key}
	}
	return out, nil
}

// encode encodes a query with the owner of a space: the engine's E5 encoder
// for the legacy space that Corpora not yet rebuilt since THE-777 serve, the
// pinned ingestion plugin for its own. targets, when set, are the segment
// modalities a modality-filtered candidate request ranks; a targeted vector
// never shares a cache entry with the plain one.
func (sv *server) encode(ctx context.Context, space, text string, targets []string) ([]float32, time.Duration, error) {
	// The serving registration can change between candidate rounds. Let
	// encodeQuery resolve it before consulting the shared cache.
	_, pinAware := sv.s.Spaces.(pinnedQueryEncoder)
	var key string
	if !pinAware {
		if _, ok := sv.s.Spaces.(TargetedQueryEncoder); !ok {
			targets = nil
		}
		key = queryVectorKey(space, text)
		if len(targets) > 0 {
			key = queryVectorKey(space, text, strings.Join(targets, ","))
		}
		sv.mu.Lock()
		v, ok := sv.vectors[key]
		sv.mu.Unlock()
		if ok {
			return v, 0, nil
		}
	}
	started := time.Now()
	// The shared query-vector cache recovers a panic on its own goroutine; this
	// guard covers an encoder that runs on the search's goroutine. Either way
	// the encoder did not answer: ErrModelUnavailable.
	vector, err := sv.s.encodeTargetedQuery(ctx, sv.scope.Organization, space, text, targets)
	elapsed := time.Since(started)
	if err != nil {
		if errors.Is(err, ErrUnavailable) {
			return nil, elapsed, ErrModelUnavailable
		}
		return nil, elapsed, err
	}
	if !pinAware {
		sv.mu.Lock()
		sv.vectors[key] = vector
		sv.mu.Unlock()
	}
	return vector, elapsed, nil
}

// EncodeQuery encodes a query outside a search. An encoder that panics on the
// caller's goroutine is ErrUnavailable; the shared query-vector cache recovers
// a panic on its own flight goroutine.
func (s Service) EncodeQuery(ctx context.Context, org, space, text string) ([]float32, error) {
	return s.encodeTargetedQuery(ctx, org, space, text, nil)
}

// encodeTargetedQuery is EncodeQuery for the segment modalities targets of a
// modality-filtered candidate request; nil targets every modality.
func (s Service) encodeTargetedQuery(ctx context.Context, org, space, text string, targets []string) (vector []float32, err error) {
	defer recovered(ctx, "query.encode", &err)
	return s.encodeQuery(ctx, org, space, text, targets)
}

// queryTargets is the sorted copy of a candidate filter's modalities, which
// a text query's vector will rank, or nil when the request ranks every
// modality.
func queryTargets(f *plugins.CandidateFilter) []string {
	if f == nil || len(f.Modalities) == 0 {
		return nil
	}
	targets := slices.Clone(f.Modalities)
	slices.Sort(targets)
	return slices.Compact(targets)
}

// A live encoder must return the actual serving encoder alongside its identity.
// Looking them up separately would allow a plan change to cache a vector under
// the previous pin.
type pinnedQueryEncoder interface {
	ResolveQueryEncoder(context.Context, string) (QueryEncoder, string, error)
}

func (s Service) encodeQuery(ctx context.Context, org, space, text string, targets []string) ([]float32, error) {
	if ctx.Err() != nil {
		return nil, ErrUnavailable
	}
	keyText := normalizeQueryCacheText(text)
	switch {
	case s.Embedder != nil && space == s.Embedder.Space().ID:
		// The legacy space ID identifies the engine's pinned model and template,
		// which encodes every query alike: it ignores targets.
		key := queryVectorKey4("engine", org, space, keyText)
		if vector, ok := s.QueryVectors.lookup(key); ok {
			return vector, nil
		}
		embedder := s.Embedder
		return s.QueryVectors.encode(ctx, key, func(ctx context.Context) ([]float32, error) {
			vector, err := embedder.Embed(ctx, "query: "+keyText)
			if err != nil {
				return nil, ErrUnavailable
			}
			return vector, nil
		})
	case s.Spaces != nil:
		// Pinned work must pass the plugin invocation's per-work rollback guard.
		_, pinnedWork := plugins.WorkOf(ctx)
		if resolver, ok := s.Spaces.(pinnedQueryEncoder); ok && s.QueryVectors != nil && !pinnedWork {
			encoder, pin, err := resolver.ResolveQueryEncoder(ctx, space)
			if err != nil {
				return nil, ErrUnavailable
			}
			if encoder != nil {
				key := queryVectorKey5("plugin", org, space, pin, keyText)
				if _, ok := encoder.(TargetedQueryEncoder); !ok {
					targets = nil
				} else if len(targets) > 0 {
					key = queryVectorKey("plugin", org, space, pin, keyText, strings.Join(targets, ","))
				}
				if vector, ok := s.QueryVectors.lookup(key); ok {
					return vector, nil
				}
				return s.QueryVectors.encode(ctx, key, func(ctx context.Context) ([]float32, error) {
					return encodePluginQuery(ctx, encoder, org, space, keyText, targets)
				})
			}
			return nil, ErrUnsupported
		}
		// Preserve the ordinary path for encoders without a stable identity.
		if s.Spaces.Owns(space) {
			return encodePluginQuery(ctx, s.Spaces, org, space, text, targets)
		}
	}
	return nil, ErrUnsupported
}

// encodePluginQuery encodes text with encoder, for targets when it can.
func encodePluginQuery(ctx context.Context, encoder QueryEncoder, org, space, text string, targets []string) ([]float32, error) {
	var vector []float32
	var err error
	if targeted, ok := encoder.(TargetedQueryEncoder); ok && len(targets) > 0 {
		vector, err = targeted.EncodeTargetedQuery(ctx, org, space, text, targets)
	} else {
		vector, err = encoder.EncodeQuery(ctx, org, space, text)
	}
	switch {
	case errors.Is(err, ErrQueryTooLong):
		return nil, err
	case errors.Is(err, content.ErrInvalid):
		return nil, ErrUnsupported
	case err != nil:
		return nil, ErrUnavailable
	default:
		return vector, nil
	}
}

func ownerTotal(c content.SpaceCoverage, legacy int64) int64 {
	if c.TotalSegments != nil {
		return *c.TotalSegments
	}
	return legacy
}

// candidate preserves the single-Part text/offset contract for older rankers.
func (sv *server) candidate(h content.Hydrated, score float64, explanation string) plugins.Candidate {
	c := plugins.Candidate{SegmentID: h.Segment.ID, RecordID: h.RecordID, VersionID: h.VersionID, PartKey: h.Segment.PartKey,
		Text: h.Segment.AnchorText(), Start: h.Segment.Start, End: h.Segment.End, Score: score, Explanation: explanation}
	if len(h.Segment.Derivation.SourceRanges) > 0 && sv.api.Speaks(plugins.FeatureMultiPartSegments) {
		c.PassageText = h.Segment.Text
		c.SourceSeparator = h.Segment.Derivation.SourceSeparator
		for _, r := range h.Segment.Derivation.SourceRanges {
			c.SourceRanges = append(c.SourceRanges, plugins.SourceRange{PartKey: r.PartKey, Start: r.Start, End: r.End})
		}
	}
	if h.Segment.Derivation.Region != nil && sv.api.Speaks(plugins.FeatureMultimodalIngestion) {
		r := h.Segment.Derivation.Region
		c.Region = &plugins.ImageRegion{
			CoordinateSystem: r.CoordinateSystem,
			X:                r.X,
			Y:                r.Y,
			Width:            r.Width,
			Height:           r.Height,
			ImageWidth:       r.ImageWidth,
			ImageHeight:      r.ImageHeight,
			Label:            r.Label,
		}
	}
	if sv.api.Speaks(plugins.FeatureMultimodalRetrieval) {
		c.Modality = h.Segment.Derivation.InferredModality()
	}
	if anchor := h.Segment.Derivation.Temporal; sv.api.Speaks(plugins.FeatureCandidateTemporal) && anchor.Valid() {
		c.Temporal = &plugins.CandidateTemporal{Unit: anchor.Unit, StartMS: anchor.StartMS, EndMS: anchor.EndMS}
	}
	if sv.api.Speaks(plugins.FeatureRichRetrievalCandidates) {
		if title := truncateRunes(h.Title, maxCandidateTitleRunes); title != "" {
			c.Title = title
		}
		if len(h.CommonMetadata) > 0 && h.CommonMetadata[0] == '{' && string(h.CommonMetadata) != "{}" {
			c.CommonMetadata = sv.api.CandidateCommonMetadata(h.CommonMetadata)
		}
		ord := max(0, h.Segment.Derivation.Ordinal)
		c.PassageOrdinal = &ord
		if h.TotalPassages > 0 {
			c.TotalPassages = h.TotalPassages
		}
	}
	return c
}

const (
	maxCandidateTitleRunes       = 1024
	maxCandidateLeadPassageRunes = 16384
)

func truncateRunes(s string, maxRunes int) string {
	if s == "" || maxRunes <= 0 {
		return ""
	}
	if len(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes])
}

// attachLeads attaches the opening (ordinal 0) text segment of each served
// candidate whose passage_ordinal > 0. A lead hydrated inline with its hit
// (content.LeadHydrator) is used as is; others are located and hydrated here,
// reusing the search's hydration cache and enforcing every canonical
// authorization, currentness, and routing fence.
// It returns the hydration time spent rather than mutating sv.timing so callers
// running in concurrent round goroutines (such as serveProfile) stay race-free.
func (sv *server) attachLeads(ctx context.Context, q Request, out []plugins.Candidate, hydrated []content.Hydrated) (time.Duration, error) {
	if len(out) == 0 || len(out) != len(hydrated) {
		return 0, nil
	}
	return sv.attachLeadsBatch(ctx, q, [][]plugins.Candidate{out}, [][]content.Hydrated{hydrated})
}

func (sv *server) attachLeadsBatch(ctx context.Context, q Request, outs [][]plugins.Candidate, hydrateds [][]content.Hydrated) (time.Duration, error) {
	if len(outs) == 0 || len(outs) != len(hydrateds) {
		return 0, nil
	}
	setLead := func(c *plugins.Candidate, text string) {
		if text = truncateRunes(text, maxCandidateLeadPassageRunes); text != "" {
			c.LeadPassage = text
		}
	}
	var refs []content.LeadSegmentRef
	seenSeg := map[string]bool{}
	for leg, hydrated := range hydrateds {
		if len(outs[leg]) == 0 || len(outs[leg]) != len(hydrated) {
			continue
		}
		for i, h := range hydrated {
			if h.Segment.Derivation.Ordinal <= 0 {
				continue
			}
			if h.Lead != nil {
				if h.Lead.SegmentID != "" && h.Lead.SegmentID != h.Segment.ID {
					setLead(&outs[leg][i], h.Lead.Text)
				}
				continue
			}
			if h.SegmentationID == "" || h.VersionID == "" || seenSeg[h.SegmentationID] {
				continue
			}
			seenSeg[h.SegmentationID] = true
			refs = append(refs, content.LeadSegmentRef{VersionID: h.VersionID, SegmentationID: h.SegmentationID})
		}
	}
	if len(refs) == 0 {
		return 0, nil
	}
	var elapsed time.Duration
	phase := time.Now()
	var leadIDs map[string]string
	err := guard(ctx, "content.lead_segments", func() (err error) {
		leadIDs, err = sv.s.Content.LeadSegments(ctx, sv.scope, refs)
		return err
	})
	elapsed += time.Since(phase)
	if err != nil {
		return elapsed, unavailable(err)
	}
	if len(leadIDs) == 0 {
		return elapsed, nil
	}
	var batch []content.Candidate
	segToLeadIdx := map[string]int{}
	for leg, hydrated := range hydrateds {
		if len(outs[leg]) == 0 || len(outs[leg]) != len(hydrated) {
			continue
		}
		for _, h := range hydrated {
			if h.Segment.Derivation.Ordinal <= 0 || h.Lead != nil {
				continue
			}
			leadID, ok := leadIDs[h.SegmentationID]
			if !ok || leadID == "" || leadID == h.Segment.ID {
				continue
			}
			if _, queued := segToLeadIdx[h.SegmentationID]; queued {
				continue
			}
			segToLeadIdx[h.SegmentationID] = len(batch)
			batch = append(batch, content.Candidate{
				SegmentID:        leadID,
				GenerationID:     h.GenerationID,
				EvaluationPlugin: q.EvaluationPlugin,
				EvaluationSpace:  q.Space,
			})
		}
	}
	if len(batch) == 0 {
		return elapsed, nil
	}
	phase = time.Now()
	leadHydrated, err := sv.hydrate(ctx, batch)
	elapsed += time.Since(phase)
	if err != nil {
		return elapsed, err
	}
	for leg, hydrated := range hydrateds {
		out := outs[leg]
		if len(out) == 0 || len(out) != len(hydrated) {
			continue
		}
		for i, h := range hydrated {
			if h.Segment.Derivation.Ordinal <= 0 || h.Lead != nil {
				continue
			}
			idx, ok := segToLeadIdx[h.SegmentationID]
			if !ok {
				continue
			}
			lh, ok := leadHydrated[idx]
			if !ok || lh.Segment.ID == h.Segment.ID {
				continue
			}
			setLead(&out[i], lh.Segment.Text)
		}
	}
	return elapsed, nil
}
