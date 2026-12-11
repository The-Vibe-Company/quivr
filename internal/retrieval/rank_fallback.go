package retrieval

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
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
	return !fallbackDisabledByConfig(s.Ranker.Configuration())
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

func (s Service) tooLateToRerank(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ok && time.Until(deadline) < s.minRerankBudget()
}

// Copy the invocation so the default profile gets its own ranker and
// query. Keep the requested result name, chain and any time already spent.
func (r profileRun) runDefault(parentCtx context.Context, ranker Ranker, local, reason string) (Result, error) {
	ctx, cancel := fallbackContext(parentCtx, r.started, ranker, local)
	defer cancel()
	r.service.Ranker, r.query.Profile = ranker, local
	r.canFallback = false
	result, err := r.rankProfile(ctx, ctx)
	if err != nil {
		return result, err
	}
	result.Degraded = appendDegradation(result.Degraded, reason, r.routes)
	return result, nil
}

func (r *profileRun) savedFallback(ctx context.Context, fallback *Result, reason string, rounds int) Result {
	out := r.result
	slog.WarnContext(ctx, "search profile degraded to default results", "component", "search", "profile", out.Profile, "fallback_version", fallback.ProfileVersion, "reason", reason)
	out.ProfileVersion = fallback.ProfileVersion
	out.Hits = append([]Hit{}, fallback.Hits[:min(len(fallback.Hits), r.query.Limit)]...)
	out.Degraded = appendDegradation(r.chain.degradations(), reason, r.routes)
	out.Usage = r.usage(max(rounds, 1))
	return out
}

// Only an unavailable ranker can yield fallback results. Query refusals,
// invalid plugin answers and missing metadata must be returned to the caller.
func (r *profileRun) roundFailure(ctx, parentCtx context.Context, err error, fallback *Result, rounds int) (Result, error) {
	switch {
	case errors.Is(err, content.ErrInvalid):
		return r.withUsage(rounds), ErrUnsupported
	case errors.Is(err, ErrPluginInvalid), errors.Is(err, ErrMetadataFilterUnavailable):
		return r.withUsage(rounds), err
	}
	reason := DegradationRerankerUnavailable
	if errors.Is(context.Cause(ctx), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrDeadline) {
		reason = DegradationRerankerBudgetExceeded
	}
	if parentCtx.Err() == nil {
		if fallback != nil {
			return r.savedFallback(ctx, fallback, reason, rounds), nil
		}
		if r.canFallback && len(r.ancestors) == 0 {
			if ranker, local, ok := r.service.resolveProfile(DefaultProfile); ok {
				slog.WarnContext(ctx, "search profile degraded to default after reranker failure", "component", "search", "profile", r.result.Profile, "plugin", r.manifest.ID, "reason", reason)
				return r.runDefault(parentCtx, ranker, local, reason)
			}
		}
	}
	return r.withUsage(rounds), r.deadline(ctx, unavailable(err))
}
