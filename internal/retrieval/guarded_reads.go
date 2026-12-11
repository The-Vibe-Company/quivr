package retrieval

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"sync/atomic"
)

// ErrPanicked reports a search dependency that panicked and was recovered.
// It is ErrUnavailable; transports answer it as their own panic guard does.
var ErrPanicked = fmt.Errorf("%w: dependency panicked", ErrUnavailable)

// unavailable preserves typed dependency refusals and recovered panics.
// Other dependency failures are reported as unavailable.
func unavailable(err error) error {
	switch {
	case errors.Is(err, ErrPanicked):
		return err
	case errors.Is(err, ErrMetadataFilterUnavailable):
		return ErrMetadataFilterUnavailable
	default:
		return ErrUnavailable
	}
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
