package connectors

import (
	"context"
	"sync"
	"time"
)

const (
	// defaultPollLeaseMaxAge bounds how long one shared BeginPoll transaction
	// remains open before draining so corpus archive, pause, and disable
	// transitions are observed promptly without starving waiting writers.
	defaultPollLeaseMaxAge = 500 * time.Millisecond
	// defaultPollLeaseMaxAdmits bounds how many acquisitions may share one
	// BeginPoll transaction before draining, preserving lock fairness even
	// under fast overlapping bursts.
	defaultPollLeaseMaxAdmits = 128
)

type pollOpen struct {
	done        chan struct{}
	active      bool
	err         error
	ctxCanceled bool
}

// pollGate shares a single PollingStore.BeginPoll transaction across
// concurrent source attempts of one acquisition run.
//
// At most one underlying BeginPoll lease is open or opening at a time. When
// active references drop to zero, the underlying release completes before any
// subsequent BeginPoll begins, preserving a zero-lock gap for queued archive
// writers. Reaching maxAge or maxAdmits drains active holders before opening a
// fresh lease.
type pollGate struct {
	store     PollingStore
	org       string
	id        string
	run       int64
	now       func() time.Time
	maxAge    time.Duration
	maxAdmits int

	mu        sync.Mutex
	refs      int
	admits    int
	openedAt  time.Time
	releaseFn func()
	gen       uint64

	opening   *pollOpen
	releasing chan struct{}
	draining  chan struct{}
	closed    bool
	closedCh  chan struct{}
}

func newPollGate(store PollingStore, org, id string, run int64, now func() time.Time) *pollGate {
	if now == nil {
		now = time.Now
	}
	return &pollGate{
		store:     store,
		org:       org,
		id:        id,
		run:       run,
		now:       now,
		maxAge:    defaultPollLeaseMaxAge,
		maxAdmits: defaultPollLeaseMaxAdmits,
		closedCh:  make(chan struct{}),
	}
}

func (g *pollGate) acquire(ctx context.Context) (func(), bool, error) {
	if g == nil || g.store == nil {
		return func() {}, true, nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		g.mu.Lock()
		if g.closed {
			g.mu.Unlock()
			return nil, false, nil
		}
		if ch := g.releasing; ch != nil {
			g.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-g.closedCh:
				return nil, false, nil
			case <-ctx.Done():
				return nil, false, ctx.Err()
			}
		}
		if g.releaseFn != nil {
			expired := (g.maxAdmits > 0 && g.admits >= g.maxAdmits) ||
				(g.maxAge > 0 && g.now().Sub(g.openedAt) >= g.maxAge)
			if !expired && g.draining == nil {
				g.refs++
				g.admits++
				gen := g.gen
				g.mu.Unlock()
				return g.makeRelease(gen), true, nil
			}
			if g.draining == nil {
				g.draining = make(chan struct{})
			}
			ch := g.draining
			g.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-g.closedCh:
				return nil, false, nil
			case <-ctx.Done():
				return nil, false, ctx.Err()
			}
		}
		if op := g.opening; op != nil {
			g.mu.Unlock()
			select {
			case <-op.done:
				if op.ctxCanceled {
					continue
				}
				if op.err != nil || !op.active {
					return nil, op.active, op.err
				}
				continue
			case <-g.closedCh:
				return nil, false, nil
			case <-ctx.Done():
				return nil, false, ctx.Err()
			}
		}

		op := &pollOpen{done: make(chan struct{})}
		g.opening = op
		g.mu.Unlock()

		var (
			releaseFn func()
			active    bool
			err       error
			completed bool
		)
		func() {
			defer func() {
				if !completed {
					g.mu.Lock()
					g.opening = nil
					op.err = context.Canceled
					op.ctxCanceled = true
					close(op.done)
					g.mu.Unlock()
				}
			}()
			releaseFn, active, err = g.store.BeginPoll(ctx, g.org, g.id, g.run)
			completed = true
		}()

		g.mu.Lock()
		g.opening = nil
		if err != nil || !active {
			op.active = active
			op.err = err
			op.ctxCanceled = err != nil && ctx.Err() != nil
			close(op.done)
			g.mu.Unlock()
			if releaseFn != nil {
				releaseFn()
			}
			return nil, active, err
		}
		if g.closed {
			op.active = false
			close(op.done)
			relCh := make(chan struct{})
			g.releasing = relCh
			g.mu.Unlock()
			func() {
				defer func() {
					g.mu.Lock()
					g.releasing = nil
					close(relCh)
					g.mu.Unlock()
				}()
				releaseFn()
			}()
			return nil, false, nil
		}
		g.gen++
		g.releaseFn = releaseFn
		g.refs = 1
		g.admits = 1
		g.openedAt = g.now()
		gen := g.gen
		op.active = true
		close(op.done)
		g.mu.Unlock()
		return g.makeRelease(gen), true, nil
	}
}

func (g *pollGate) makeRelease(gen uint64) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			g.release(gen)
		})
	}
}

func (g *pollGate) release(gen uint64) {
	g.mu.Lock()
	if g.gen != gen || g.refs == 0 {
		g.mu.Unlock()
		return
	}
	g.refs--
	if g.refs > 0 {
		g.mu.Unlock()
		return
	}
	fn := g.releaseFn
	g.releaseFn = nil
	g.admits = 0
	drainCh := g.draining
	g.draining = nil
	relCh := make(chan struct{})
	g.releasing = relCh
	g.mu.Unlock()

	defer func() {
		g.mu.Lock()
		g.releasing = nil
		close(relCh)
		if drainCh != nil {
			close(drainCh)
		}
		g.mu.Unlock()
	}()
	if fn != nil {
		fn()
	}
}

// close stops future admissions and waits for any in-flight open or release to
// finish cleanly. Callers holding an already-admitted lease still release it
// via their returned release function.
func (g *pollGate) close() {
	if g == nil {
		return
	}
	g.mu.Lock()
	if !g.closed {
		g.closed = true
		close(g.closedCh)
	}
	for {
		if op := g.opening; op != nil {
			g.mu.Unlock()
			<-op.done
			g.mu.Lock()
			continue
		}
		if ch := g.releasing; ch != nil {
			g.mu.Unlock()
			<-ch
			g.mu.Lock()
			continue
		}
		if g.releaseFn != nil && g.refs == 0 {
			fn := g.releaseFn
			g.releaseFn = nil
			g.admits = 0
			drainCh := g.draining
			g.draining = nil
			relCh := make(chan struct{})
			g.releasing = relCh
			g.mu.Unlock()
			func() {
				defer func() {
					g.mu.Lock()
					g.releasing = nil
					close(relCh)
					if drainCh != nil {
						close(drainCh)
					}
					g.mu.Unlock()
				}()
				fn()
			}()
			g.mu.Lock()
			continue
		}
		g.mu.Unlock()
		return
	}
}
