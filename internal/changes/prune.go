package changes

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/lifecycle"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
)

// Journal pruning uses short transactions, with a per-Organization batch cap
// and an overall time budget for each pass.
const (
	PruneBatch   = 1000
	PruneBatches = 1000
	pruneBudget  = 8 * time.Second
	auditBatches = 10
)

// PruneStore physically deletes aged journal events that every internal
// consumer has passed, and records the pruned watermark.
type PruneStore interface {
	PruneChanges(ctx context.Context, retention time.Duration, organizations []string, batch, batches int) (int, error)
}

// Pruner is the worker loop that keeps the journal bounded by retention.
// Organizations restricts it (all when empty).
type Pruner struct {
	Audit interface {
		PruneAudit(context.Context, int, int) (int, error)
	}
	AuditRetentionMonths int
	Store                PruneStore
	Retention            time.Duration
	Interval             time.Duration
	Organizations        []string
	Metrics              *telemetry.ChangePrune
}

// Run prunes immediately, then on every interval until ctx ends.
func (p Pruner) Run(ctx context.Context) {
	ticker := time.NewTicker(p.Interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		work, admitted := lifecycle.Admit(ctx)
		if !admitted {
			return
		}
		pruneCtx, cancel := context.WithTimeout(work, pruneBudget)
		n, err := p.Store.PruneChanges(pruneCtx, p.Retention, p.Organizations, PruneBatch, PruneBatches)
		budgetSpent := errors.Is(pruneCtx.Err(), context.DeadlineExceeded) && errors.Is(err, context.DeadlineExceeded) && work.Err() == nil
		cancel()
		p.Metrics.Pruned(n)
		if p.Audit != nil {
			for range auditBatches {
				count, pruneErr := p.Audit.PruneAudit(work, p.AuditRetentionMonths, PruneBatch)
				if pruneErr != nil {
					slog.WarnContext(work, "audit retention prune failed; retrying next interval", "error", pruneErr)
					break
				}
				if count < PruneBatch {
					break
				}
			}
		}
		if err != nil && !budgetSpent && ctx.Err() == nil {
			p.Metrics.Failed()
			slog.Warn("change journal prune failed; retrying next interval", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
