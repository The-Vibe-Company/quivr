package plugin

import (
	"context"
	"sync"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

const (
	prefetchLookaheadFactor = 2
	prefetchLookaheadBytes  = int64(64 << 20)
)

// prefetcher reads listed objects with bounded concurrency while the caller
// consumes them in listing order. Only a bounded window ahead of the current
// index is requested, so a short page does not fetch the whole listing, and
// results are handed out strictly by index.
type prefetcher struct {
	ctx       context.Context
	cancel    context.CancelFunc
	store     *storage
	objects   []objectMeta
	maxBytes  int64
	lookahead int
	jobs      chan int
	results   []fetchResult
	next      int
	wg        sync.WaitGroup
	stopOnce  sync.Once
}

type fetchResult struct {
	data        []byte
	contentType string
	err         error
	ready       chan struct{}
}

func newPrefetcher(ctx context.Context, store *storage, objects []objectMeta, maxBytes int64, concurrency int) *prefetcher {
	if concurrency < 1 {
		concurrency = 1
	}
	lookahead := concurrency * prefetchLookaheadFactor
	if concurrency == 1 {
		// Keep the single-worker path strictly sequential: read only the
		// object the page is about to consume.
		lookahead = 1
	}
	pctx, cancel := context.WithCancel(ctx)
	p := &prefetcher{
		ctx:       pctx,
		cancel:    cancel,
		store:     store,
		objects:   objects,
		maxBytes:  maxBytes,
		lookahead: lookahead,
		jobs:      make(chan int, lookahead),
		results:   make([]fetchResult, len(objects)),
	}
	for i := range p.results {
		p.results[i].ready = make(chan struct{})
	}
	workers := min(concurrency, lookahead)
	p.wg.Add(workers)
	for range workers {
		go p.worker()
	}
	return p
}

// cost is the number of bytes a fetched object is expected to hold. Objects
// the page would skip on their listing size are never fetched.
func (p *prefetcher) cost(i int) int64 {
	size := p.objects[i].Size
	if size <= 0 || size > p.maxBytes {
		return 0
	}
	return size
}

// ensure schedules every index from the current one through the lookahead
// window, while keeping the window's expected bytes bounded.
func (p *prefetcher) ensure(i int) {
	if i >= len(p.objects) {
		return
	}
	if p.next < i {
		p.next = i
	}
	want := min(i+p.lookahead, len(p.objects))
	var used int64
	for j := i; j < p.next; j++ {
		used += p.cost(j)
	}
	for p.next < want {
		cost := p.cost(p.next)
		if p.next > i && used+cost > prefetchLookaheadBytes {
			break
		}
		select {
		case p.jobs <- p.next:
			p.next++
			used += cost
		case <-p.ctx.Done():
			return
		}
	}
}

func (p *prefetcher) result(i int) ([]byte, string, error) {
	p.ensure(i)
	r := &p.results[i]
	select {
	case <-r.ready:
		return p.finish(r)
	default:
	}
	select {
	case <-r.ready:
		return p.finish(r)
	case <-p.ctx.Done():
		return nil, "", prefixCancelled()
	}
}

func (p *prefetcher) finish(r *fetchResult) ([]byte, string, error) {
	if r.err != nil && p.ctx.Err() != nil {
		return nil, "", prefixCancelled()
	}
	return r.data, r.contentType, r.err
}

func prefixCancelled() error {
	return quivrplugin.TransientError("prefix_cancelled", "prefix listing was interrupted")
}

func (p *prefetcher) worker() {
	defer p.wg.Done()
	for {
		select {
		case <-p.ctx.Done():
			return
		case i := <-p.jobs:
			res := fetchResult{}
			if p.cost(i) > 0 {
				res.data, res.contentType, res.err = p.store.get(p.ctx, p.objects[i].Key, p.objects[i].ETag, p.maxBytes)
			}
			p.results[i].data = res.data
			p.results[i].contentType = res.contentType
			p.results[i].err = res.err
			close(p.results[i].ready)
		}
	}
}

func (p *prefetcher) stop() {
	p.stopOnce.Do(p.cancel)
	p.wg.Wait()
}
