package retrieval

import (
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

// SpaceDescriptions reads registry metadata without counting segments.
type SpaceDescriptions interface {
	SpaceRegistry
	DescribeVectorSpaces(context.Context, string, string) (content.Generation, []content.SpaceCoverage, error)
}

// SpaceSnapshots serves coverage from one refresh at a time per process. Search
// reads are asynchronous; status reads can briefly wait for a cold count. Warm
// reads use the previous snapshot with its age. Metadata and owner presence
// are always read from the current generation. TTL controls refresh attempts
// after a healthy refresh, not how long a snapshot remains useful during a slow
// refresh or outage; repeated refresh failures back off exponentially up to
// 15 minutes and reset on recovery. A count that ran out its deadline waits
// at least 5 minutes, and a Corpus too large to count
// (content.ErrCoverageDeferred) is rechecked every 15 minutes, so neither
// holds a database backend on every attempt.
type SpaceSnapshots struct {
	registry SpaceDescriptions
	parent   context.Context
	ttl      time.Duration
	mu       sync.Mutex
	pending  chan struct{}
	// entries index recent, most recently used first; a full cache evicts
	// the least recently used snapshot rather than every observation.
	entries map[string]*list.Element
	recent  list.List
}

const (
	coldCoverageWait          = 250 * time.Millisecond
	maxCoverageFailureBackoff = 15 * time.Minute
	coverageRefreshTimeout    = time.Minute
	// coverageTimeoutBackoff is the least wait after a count that overran
	// coverageRefreshTimeout: it spent the whole deadline in the database.
	coverageTimeoutBackoff = 5 * time.Minute
	// coverageDeferredRecheck spaces size checks of a Corpus too large to
	// count; each check is cheap, but nothing changes faster than it grows.
	coverageDeferredRecheck = maxCoverageFailureBackoff
)

type spaceSnapshot struct {
	key            string
	spaces         map[string]content.SpaceCoverage
	total          int64
	observed, next time.Time
	failures       int
	// deferred records that the last refresh found the Corpus too large to
	// count, so the condition is logged once rather than on every recheck.
	deferred bool
}

func NewSpaceSnapshots(parent context.Context, registry SpaceDescriptions, ttl time.Duration) *SpaceSnapshots {
	return &SpaceSnapshots{registry: registry, parent: parent, ttl: ttl, entries: map[string]*list.Element{}}
}

func (c *SpaceSnapshots) VectorSpaces(ctx context.Context, org, corpusID string) (content.Generation, []content.SpaceCoverage, int64, error) {
	return c.vectorSpaces(ctx, org, corpusID, false)
}

// StatusVectorSpaces gives a cold count a short head start on the status endpoint.
func (c *SpaceSnapshots) StatusVectorSpaces(ctx context.Context, org, corpusID string) (content.Generation, []content.SpaceCoverage, int64, error) {
	return c.vectorSpaces(ctx, org, corpusID, true)
}

func (c *SpaceSnapshots) vectorSpaces(ctx context.Context, org, corpusID string, waitOnCold bool) (content.Generation, []content.SpaceCoverage, int64, error) {
	g, spaces, err := c.registry.DescribeVectorSpaces(ctx, org, corpusID)
	if err != nil {
		return g, nil, 0, err
	}
	if _, enforced := visibility.Principals(ctx); enforced {
		return g, spaces, 0, nil
	}
	// Do not write a global count into a description a delegated reader
	// may later receive from the same registry.
	spaces = slices.Clone(spaces)
	key := snapshotKey(org, corpusID, g)
	now := time.Now()
	deadline := now.Add(coldCoverageWait)
	c.mu.Lock()
	e := c.entry(key, now)
	for {
		if !now.Before(e.next) {
			c.startRefresh(org, corpusID, e)
		}
		if !waitOnCold || e.spaces != nil || c.pending == nil || now.Before(e.next) ||
			!now.Before(deadline) || ctx.Err() != nil || c.parent.Err() != nil {
			break
		}
		// One deadline includes waiting for a different corpus's count to
		// release the slot and waiting for this corpus's count.
		pending := c.pending
		c.mu.Unlock()
		timer := time.NewTimer(time.Until(deadline))
		select {
		case <-pending:
		case <-ctx.Done():
		case <-c.parent.Done():
		case <-timer.C:
		}
		timer.Stop()
		c.mu.Lock()
		now = time.Now()
		e = c.entry(key, now)
	}
	e.overlay(spaces, now)
	total := e.total
	c.mu.Unlock()
	return g, spaces, total, nil
}

func (c *SpaceSnapshots) vectorSpacesBatch(ctx context.Context, org string, corpusIDs []string) (map[string]content.Generation, map[string][]content.SpaceCoverage, map[string]int64, error) {
	batcher := c.registry.(VectorSpaceBatchDescriber)
	gens, descriptions, err := batcher.DescribeVectorSpacesBatch(ctx, org, corpusIDs)
	if err != nil {
		return nil, nil, nil, err
	}
	totals := make(map[string]int64, len(corpusIDs))
	if _, enforced := visibility.Principals(ctx); enforced {
		return gens, descriptions, totals, nil
	}
	// Validate the full result and prepare the per-request copies outside
	// the refresh lock. Descriptions may share both maps and backing arrays.
	keys := make([]string, len(corpusIDs))
	spacesByCorpus := make(map[string][]content.SpaceCoverage, len(corpusIDs))
	for i, id := range corpusIDs {
		g, okG := gens[id]
		spaces, okS := descriptions[id]
		if !okG || !okS {
			return nil, nil, nil, fmt.Errorf("vector space batch missing corpus %q", id)
		}
		keys[i] = snapshotKey(org, id, g)
		spacesByCorpus[id] = slices.Clone(spaces)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	var oldest *spaceSnapshot
	var selected string
	for i, id := range corpusIDs {
		e := c.entry(keys[i], now)
		e.overlay(spacesByCorpus[id], now)
		totals[id] = e.total
		// Prefer the most overdue count, preserving failure backoff.
		if !now.Before(e.next) && (oldest == nil || e.next.Before(oldest.next)) {
			oldest, selected = e, id
		}
	}
	if oldest != nil {
		c.startRefresh(org, selected, oldest)
	}
	return gens, spacesByCorpus, totals, nil
}

func (e *spaceSnapshot) overlay(spaces []content.SpaceCoverage, now time.Time) {
	for i := range spaces {
		sp := &spaces[i]
		sp.CoverageUnknown = true
		if old, ok := e.spaces[sp.ID]; ok {
			sp.Segments, sp.TotalSegments, sp.VersionsCovered = old.Segments, old.TotalSegments, old.VersionsCovered
			sp.CoverageUnknown = false
			age := max(0, now.Sub(e.observed).Milliseconds())
			sp.CoverageAgeMS = &age
		}
	}
}

// startRefresh holds c.mu and admits at most one count per process.
func (c *SpaceSnapshots) startRefresh(org, corpusID string, e *spaceSnapshot) {
	if c.pending != nil || c.parent.Err() != nil {
		return
	}
	c.pending = make(chan struct{})
	go c.refresh(org, corpusID, e)
}

func (c *SpaceSnapshots) refresh(org, corpusID string, entry *spaceSnapshot) {
	key := entry.key
	// The refresh outlives a request deadline, but not application shutdown.
	ctx, cancel := context.WithTimeout(c.parent, coverageRefreshTimeout)
	defer cancel()
	observed := time.Now()
	g, spaces, total, err := c.registry.VectorSpaces(ctx, org, corpusID)
	deferred := errors.Is(err, content.ErrCoverageDeferred)
	timedOut := err != nil && !deferred && c.parent.Err() == nil && errors.Is(ctx.Err(), context.DeadlineExceeded)
	c.mu.Lock()
	defer func() {
		close(c.pending)
		c.pending = nil
		c.mu.Unlock()
	}()
	if err != nil {
		entry.failures++
		delay := coverageFailureBackoff(c.ttl, entry.failures)
		switch {
		case deferred:
			delay = max(delay, coverageDeferredRecheck)
			if !entry.deferred {
				slog.InfoContext(ctx, "vector space coverage count deferred for a large corpus", "corpus", corpusID, "recheck", delay, "error", err)
			}
		case timedOut:
			delay = max(delay, coverageTimeoutBackoff)
			slog.WarnContext(ctx, "vector space coverage refresh timed out", "corpus", corpusID, "timeout", coverageRefreshTimeout, "retry", delay, "error", err)
		case c.parent.Err() == nil:
			slog.WarnContext(ctx, "vector space coverage refresh failed", "corpus", corpusID, "error", err)
		}
		entry.deferred = deferred
		entry.next = time.Now().Add(delay)
		return
	}
	entry.failures, entry.deferred = 0, false
	entry.next = time.Now().Add(c.ttl)
	if current, ok := c.entries[key]; snapshotKey(org, corpusID, g) != key || !ok || current.Value != entry {
		return
	}
	entry.spaces = make(map[string]content.SpaceCoverage, len(spaces))
	for _, sp := range spaces {
		entry.spaces[sp.ID] = sp
	}
	entry.total, entry.observed = total, observed
}

// entry returns key's snapshot as the most recently used, creating it and
// evicting the least recently used one when full. A new entry is due on its
// first request, behind entries already waiting. The caller holds c.mu.
func (c *SpaceSnapshots) entry(key string, now time.Time) *spaceSnapshot {
	if el, ok := c.entries[key]; ok {
		c.recent.MoveToFront(el)
		return el.Value.(*spaceSnapshot)
	}
	if len(c.entries) >= coverageEntries {
		if cold := c.recent.Back(); cold != nil {
			c.recent.Remove(cold)
			delete(c.entries, cold.Value.(*spaceSnapshot).key)
		}
	}
	e := &spaceSnapshot{key: key, next: now}
	c.entries[key] = c.recent.PushFront(e)
	return e
}

func coverageFailureBackoff(base time.Duration, failures int) time.Duration {
	if base <= 0 {
		return 0
	}
	capDelay := maxCoverageFailureBackoff
	delay := min(base, capDelay)
	for range max(0, failures-1) {
		if delay >= capDelay/2 {
			return capDelay
		}
		delay *= 2
	}
	return delay
}

func snapshotKey(org, corpusID string, g content.Generation) string {
	data, _ := json.Marshal(g)
	return org + "\x00" + corpusID + "\x00" + string(data)
}
