package changes

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/telemetry"
)

type pruneStoreFunc func(context.Context, time.Duration, []string, int, int) (int, error)

func (f pruneStoreFunc) PruneChanges(ctx context.Context, retention time.Duration, organizations []string, batch, batches int) (int, error) {
	return f(ctx, retention, organizations, batch, batches)
}

func TestPrunerRunsBoundedPassesAndCountsThem(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		start := time.Now()
		metrics := &telemetry.ChangePrune{}
		var passes int
		store := pruneStoreFunc(func(work context.Context, retention time.Duration, organizations []string, batch, batches int) (int, error) {
			if retention != time.Hour || !slices.Equal(organizations, []string{"org_r"}) || batch != 1000 || batches != 1000 {
				t.Fatalf("prune pass = retention %s, organizations %v, %d batches of %d", retention, organizations, batches, batch)
			}
			if elapsed := time.Since(start); elapsed != time.Duration(passes)*time.Minute {
				t.Fatalf("pass %d began at %s", passes+1, elapsed)
			}
			passes++
			switch passes {
			case 1:
				if deadline, ok := work.Deadline(); !ok || deadline.Sub(start) != 8*time.Second {
					t.Fatalf("prune deadline = %v (present=%t), want 8 seconds after %v", deadline, ok, start)
				}
				<-work.Done()
				return 11000, work.Err()
			case 2:
				return 2000, errors.New("database unavailable")
			default:
				cancel()
				return 3000, nil
			}
		})
		Pruner{Store: store, Retention: time.Hour, Interval: time.Minute, Organizations: []string{"org_r"}, Metrics: metrics}.Run(ctx)
		if passes != 3 {
			t.Fatalf("pruner ran %d passes, want 3", passes)
		}
		var out bytes.Buffer
		metrics.Write(&out)
		for _, want := range []string{"quivr_change_events_pruned_total 16000\n", "quivr_change_prune_failures_total 1\n"} {
			if !strings.Contains(out.String(), want) {
				t.Fatalf("metrics missing %q:\n%s", want, out.String())
			}
		}
	})
}
