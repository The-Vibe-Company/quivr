package plugin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"
)

var errRerankFlightAborted = errors.New("shared reranker request aborted")

type rerankFlightKey struct {
	pairKey
	parallel, timeoutMS int
	cacheEntries        int
	cacheTTL            time.Duration
}

// rerankFlights shares only identical, ordered upstream batches. Keep batch
// boundaries and sharding intact, even when different requests overlap in
// some pairs. The retriever's HTTP client and credentials are fixed.
type rerankFlights struct {
	mu     sync.Mutex
	active map[rerankFlightKey]*rerankFlight
}

type rerankFlight struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	scores  rerankScores
	err     error
}

func (f *rerankFlights) score(
	ctx context.Context, key rerankFlightKey, send func(context.Context) (rerankScores, error),
) (rerankScores, bool, error) {
	if err := rerankContextError(ctx); err != nil {
		return rerankScores{}, false, err
	}

	call, started := f.join(ctx, key, send)
	scores, err := f.wait(ctx, key, call)
	return scores, started, err
}

func (f *rerankFlights) join(
	ctx context.Context, key rerankFlightKey, send func(context.Context) (rerankScores, error),
) (*rerankFlight, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	call := f.active[key]
	started := call == nil
	if started {
		if f.active == nil {
			f.active = make(map[rerankFlightKey]*rerankFlight)
		}
		// Individual deadlines include the caller's remaining Search budget.
		// The shared call also needs a hard transport ceiling so overlapping
		// arrivals cannot keep a stalled request alive indefinitely.
		timeout := key.timeoutMS
		if timeout <= 0 {
			timeout = defaultRerankTimeoutMS
		}
		workCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Duration(timeout)*time.Millisecond)
		call = &rerankFlight{done: make(chan struct{}), cancel: cancel, err: errRerankFlightAborted}
		f.active[key] = call
		go func() {
			defer func() {
				// Recover panics on this flight goroutine so waiters receive its error.
				if r := recover(); r != nil {
					slog.ErrorContext(workCtx, "shared reranker request panicked", "panic_type", fmt.Sprintf("%T", r), "stack", string(debug.Stack()))
				}
				cancel()
				f.mu.Lock()
				if f.active[key] == call {
					delete(f.active, key)
				}
				close(call.done)
				f.mu.Unlock()
			}()
			call.scores, call.err = send(workCtx)
		}()
	}
	call.waiters++
	return call, started
}

func (f *rerankFlights) wait(ctx context.Context, key rerankFlightKey, call *rerankFlight) (rerankScores, error) {
	select {
	case <-call.done:
	case <-ctx.Done():
		f.mu.Lock()
		call.waiters--
		if call.waiters == 0 && f.active[key] == call {
			delete(f.active, key)
			call.cancel()
		}
		f.mu.Unlock()
	}
	if err := rerankContextError(ctx); err != nil {
		return rerankScores{}, err
	}
	return call.scores, call.err
}

func rerankContextError(ctx context.Context) error {
	err := ctx.Err()
	if err == context.DeadlineExceeded {
		return errRerankTimeout
	}
	return err
}
