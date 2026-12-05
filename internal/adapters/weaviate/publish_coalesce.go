package weaviate

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
)

// Bounds of the bulk publication window. Bulk ingestion publishes one
// document per worker; concurrent workers targeting the same tenant of one
// generation share a PublishDocuments call instead of a lookup and an insert
// each.
const (
	publishCoalesceDocs = 64
	publishCoalesceWait = 15 * time.Millisecond
)

// coalescer gathers bulk-class requests of one key for at most wait, or until
// docs requests wait, then serves them in one group call. Each caller returns
// only once its own request is written or has failed, so a caller's commit
// still follows its projection. group must attribute every error to the
// requests that cause it.
type coalescer[K comparable, T any] struct {
	docs int
	wait time.Duration
	// direct serves one request without a window: after close, and for a
	// request its key's open window cannot take.
	direct func(context.Context, T) error
	// group serves requests of one key, all compatible with the first,
	// setting errs[i] to the result of reqs[i].
	group func(ctx context.Context, reqs []T, errs []error)
	// compatible reports whether two requests of one key may share a call.
	compatible func(a, b T) bool

	mu     sync.Mutex
	open   map[K]*window[K, T]
	closed bool
	// flushes tracks every window from creation until its result is
	// delivered, so close waits for timers and flushes alike.
	flushes sync.WaitGroup
}

type waiter[T any] struct {
	ctx context.Context
	req T
	// done receives the request's own result exactly once.
	done chan error
	// included is set when the flush took the request; a waiter that
	// leaves afterwards releases its share of the flush context.
	included bool
	left     bool
}

type window[K comparable, T any] struct {
	key     K
	waiters []*waiter[T]
	timer   *time.Timer
	// active counts the included waiters still waiting; cancel ends the
	// flush once none is.
	active int
	cancel context.CancelFunc
}

// coalesces reports whether a call under ctx joins a window. Live work never
// waits for siblings.
func (c *coalescer[K, T]) coalesces(ctx context.Context) bool {
	return c != nil && c.docs > 1 && workqueue.Class(ctx) == workqueue.Bulk
}

// submit waits for req's own result in key's open window, or opens one. It
// returns ctx's error as soon as ctx ends; siblings are unaffected.
func (c *coalescer[K, T]) submit(ctx context.Context, key K, req T) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return c.direct(ctx, req)
	}
	b := c.open[key]
	if b != nil && !c.compatible(b.waiters[0].req, req) {
		// Another description of the key: never mix them in one call.
		c.mu.Unlock()
		return c.direct(ctx, req)
	}
	if b == nil {
		b = &window[K, T]{key: key}
		c.open[key] = b
		c.flushes.Add(1)
		b.timer = time.AfterFunc(c.wait, func() { c.expire(b) })
	}
	w := &waiter[T]{ctx: ctx, req: req, done: make(chan error, 1)}
	b.waiters = append(b.waiters, w)
	if len(b.waiters) >= c.docs && c.take(b) {
		go c.flush(b)
	}
	c.mu.Unlock()
	select {
	case err := <-w.done:
		return err
	case <-ctx.Done():
		c.leave(b, w)
		return ctx.Err()
	}
}

// take removes b from the open windows; it reports false when a flush has
// already taken it. c.mu is held.
func (c *coalescer[K, T]) take(b *window[K, T]) bool {
	if c.open[b.key] != b {
		return false
	}
	delete(c.open, b.key)
	b.timer.Stop()
	return true
}

func (c *coalescer[K, T]) expire(b *window[K, T]) {
	c.mu.Lock()
	taken := c.take(b)
	c.mu.Unlock()
	if taken {
		c.flush(b)
	}
}

func (c *coalescer[K, T]) leave(b *window[K, T], w *waiter[T]) {
	c.mu.Lock()
	defer c.mu.Unlock()
	w.left = true
	if !w.included {
		return
	}
	b.active--
	if b.active == 0 && b.cancel != nil {
		b.cancel()
	}
}

// flush serves the requests whose callers still wait, under a context that
// outlives any single caller: it keeps the first caller's values (tenant
// routing, work class, trace), ends at the latest caller deadline and is
// cancelled once every caller has left.
func (c *coalescer[K, T]) flush(b *window[K, T]) {
	defer c.flushes.Done()
	c.mu.Lock()
	var waiters []*waiter[T]
	var latest time.Time
	bounded := true
	for _, w := range b.waiters {
		if w.left || w.ctx.Err() != nil {
			continue
		}
		w.included = true
		waiters = append(waiters, w)
		if d, ok := w.ctx.Deadline(); !ok {
			bounded = false
		} else if d.After(latest) {
			latest = d
		}
	}
	if len(waiters) == 0 {
		c.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(waiters[0].ctx))
	if bounded {
		ctx, cancel = withDeadline(ctx, cancel, latest)
	}
	b.active, b.cancel = len(waiters), cancel
	c.mu.Unlock()
	defer cancel()

	reqs := make([]T, len(waiters))
	for i, w := range waiters {
		reqs[i] = w.req
	}
	errs := make([]error, len(reqs))
	c.group(ctx, reqs, errs)
	for i, w := range waiters {
		w.done <- errs[i]
	}
}

func withDeadline(parent context.Context, cancelParent context.CancelFunc, deadline time.Time) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithDeadline(parent, deadline)
	return ctx, func() { cancel(); cancelParent() }
}

// close flushes every open window now and waits until each caller has its
// result. Later calls take the direct path.
func (c *coalescer[K, T]) close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.closed = true
	var pending []*window[K, T]
	for _, b := range c.open {
		if c.take(b) {
			pending = append(pending, b)
		}
	}
	c.mu.Unlock()
	for _, b := range pending {
		go c.flush(b)
	}
	c.flushes.Wait()
}

// sharedFailure reports errors no document causes: an unreachable or
// overloaded Weaviate fails every document alike, and bisecting would only
// multiply calls against it.
func sharedFailure(err error) bool {
	return errors.Is(err, retrieval.ErrUnavailable) ||
		errors.Is(err, context.DeadlineExceeded) ||
		workqueue.IsSaturationError(err)
}

// publishKey routes documents to one tenant of one generation, the scope one
// PublishDocuments call covers.
type publishKey struct {
	org, corpusID, generation, collection string
}

// publishRequest is one Publish call waiting in a window.
type publishRequest struct {
	g             content.Generation
	org, corpusID string
	doc           retrieval.DocumentProjection
}

// publishCoalescer coalesces bulk-class Publish calls of one tenant into
// PublishDocuments calls. A failed batch is bisected until the failure is
// attributed to the documents that cause it; a lone document takes the
// per-document path, so its error is the one Publish would return.
type publishCoalescer = coalescer[publishKey, publishRequest]

func newPublishCoalescer(s *Store, docs int, wait time.Duration) *publishCoalescer {
	return &publishCoalescer{
		docs: docs, wait: wait, open: map[publishKey]*window[publishKey, publishRequest]{},
		direct:     s.publishRequestDirect,
		group:      s.publishGroup,
		compatible: func(a, b publishRequest) bool { return reflect.DeepEqual(a.g, b.g) },
	}
}

func (s *Store) publishRequestDirect(ctx context.Context, r publishRequest) error {
	if len(r.doc.Embeddings) > 0 {
		return s.publishDocumentsDirect(ctx, r.g, r.org, r.corpusID, []retrieval.DocumentProjection{r.doc})
	}
	return s.publishDirect(ctx, r.g, r.org, r.corpusID, r.doc.Namespace, r.doc.Version, r.doc.Segmentation)
}

// publishGroup publishes reqs together and, when the call fails for a reason
// other than ctx ending or Weaviate being unreachable, publishes each half
// again so one failing document cannot fail or hide behind its siblings.
// Publication is idempotent: a document a failed call already wrote is
// verified as a replay.
func (s *Store) publishGroup(ctx context.Context, reqs []publishRequest, errs []error) {
	r := reqs[0]
	if len(reqs) == 1 {
		errs[0] = s.publishRequestDirect(ctx, r)
		return
	}
	docs := make([]retrieval.DocumentProjection, len(reqs))
	for i, req := range reqs {
		docs[i] = req.doc
	}
	err := s.publishDocumentsDirect(ctx, r.g, r.org, r.corpusID, docs)
	if err == nil {
		return
	}
	if ctx.Err() != nil || sharedFailure(err) {
		for i := range errs {
			errs[i] = err
		}
		return
	}
	mid := len(reqs) / 2
	s.publishGroup(ctx, reqs[:mid], errs[:mid])
	s.publishGroup(ctx, reqs[mid:], errs[mid:])
}
