package retrieval

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

type snapshotRegistry struct {
	generation string
	reads      int
	complete   chan struct{}
	fail       bool
	err        error
}

func (r *snapshotRegistry) DescribeVectorSpaces(context.Context, string, string) (content.Generation, []content.SpaceCoverage, error) {
	g := content.Generation{ID: r.generation, SpaceID: "space"}
	sp := content.SpaceCoverage{CoverageUnknown: true, GenerationRole: content.SpaceServed}
	sp.ID = "space"
	return g, []content.SpaceCoverage{sp}, nil
}

func (r *snapshotRegistry) VectorSpaces(ctx context.Context, org, id string) (content.Generation, []content.SpaceCoverage, int64, error) {
	g, spaces, _ := r.DescribeVectorSpaces(ctx, org, id)
	r.reads++
	select {
	case <-r.complete:
	case <-ctx.Done():
		return g, nil, 0, ctx.Err()
	}
	if r.err != nil {
		return g, nil, 0, r.err
	}
	if r.fail {
		return g, nil, 0, errors.New("registry unavailable")
	}
	spaces[0].Segments = 7
	return g, spaces, 10, nil
}

// A fresh replica can report coverage on its first status read.
func TestSpaceSnapshotsFirstStatusRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		registry := &snapshotRegistry{generation: "a", complete: make(chan struct{})}
		close(registry.complete)
		cache := NewSpaceSnapshots(ctx, registry, 10*time.Second)
		_, spaces, total, err := cache.StatusVectorSpaces(ctx, "org", "corpus")
		if err != nil || len(spaces) != 1 {
			t.Fatalf("spaces %+v, error %v", spaces, err)
		}
		t.Logf("first status read: unknown=%t segments=%d total=%d", spaces[0].CoverageUnknown, spaces[0].Segments, total)
		if spaces[0].CoverageUnknown || spaces[0].Segments != 7 || total != 10 || spaces[0].CoverageAgeMS == nil {
			t.Fatalf("cold status did not include coverage: %+v, total %d", spaces[0], total)
		}

		registry.complete = make(chan struct{})
		restarted := NewSpaceSnapshots(ctx, registry, 10*time.Second)
		start := time.Now()
		_, spaces, total, err = restarted.StatusVectorSpaces(ctx, "org", "corpus")
		elapsed := time.Since(start)
		t.Logf("blocked count: status waited %s", elapsed)
		if err != nil || len(spaces) != 1 || !spaces[0].CoverageUnknown || total != 0 || elapsed > 250*time.Millisecond {
			t.Fatalf("slow count should leave clean placeholders after at most 250ms: %+v total=%d after %s, err=%v", spaces, total, elapsed, err)
		}
		close(registry.complete)
		synctest.Wait()
		_, spaces, total, err = restarted.StatusVectorSpaces(ctx, "org", "corpus")
		if err != nil || len(spaces) != 1 || spaces[0].CoverageUnknown || total != 10 || registry.reads != 2 {
			t.Fatalf("timed-out status lost the running refresh: %+v total=%d counts=%d, err=%v", spaces, total, registry.reads, err)
		}

		release := make(chan struct{})
		registry.complete = release
		contended := NewSpaceSnapshots(ctx, registry, 10*time.Second)
		if _, _, _, err := contended.VectorSpaces(ctx, "org", "other-corpus"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		timer := time.AfterFunc(25*time.Millisecond, func() { close(release) })
		defer timer.Stop()
		start = time.Now()
		_, spaces, total, err = contended.StatusVectorSpaces(ctx, "org", "corpus")
		elapsed = time.Since(start)
		t.Logf("contended first read: total=%d after %s", total, elapsed)
		if err != nil || len(spaces) != 1 || spaces[0].CoverageUnknown || total != 10 || registry.reads != 4 || elapsed > 250*time.Millisecond {
			t.Fatalf("cold count did not get the refresh slot within budget: %+v total=%d counts=%d after %s, err=%v", spaces, total, registry.reads, elapsed, err)
		}
	})
}

// No wall-clock waits: virtual time verifies cold, stale and failed refreshes
// while the real counting dependency is deliberately blocked (THE-1231).
func TestSpaceSnapshotsNeverWaitForCoverage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		registry := &snapshotRegistry{generation: "a", complete: make(chan struct{})}
		cache := NewSpaceSnapshots(ctx, registry, 10*time.Second)
		read := func(org string) content.SpaceCoverage {
			t.Helper()
			_, spaces, total, err := cache.VectorSpaces(context.Background(), org, "corpus")
			if err != nil || len(spaces) != 1 {
				t.Fatalf("spaces %+v, error %v", spaces, err)
			}
			if spaces[0].CoverageUnknown && (total != 0 || spaces[0].CoverageAgeMS != nil) {
				t.Fatalf("unknown coverage must not invent an observation: total %d, %+v", total, spaces[0])
			}
			return spaces[0]
		}
		if !read("org").CoverageUnknown {
			t.Fatal("cold snapshot must be unknown")
		}
		synctest.Wait()
		for range 5 {
			if !read("org").CoverageUnknown {
				t.Fatal("blocked count must remain unknown")
			}
		}
		if registry.reads != 1 {
			t.Fatalf("%d simultaneous full counts, want one", registry.reads)
		}
		close(registry.complete)
		synctest.Wait()
		if sp := read("org"); sp.CoverageUnknown || sp.Segments != 7 || sp.CoverageAgeMS == nil || *sp.CoverageAgeMS != 0 {
			t.Fatalf("completed snapshot %+v", sp)
		}
		delegated := visibility.WithPrincipals(ctx, []string{"group:reader"})
		_, spaces, total, err := cache.VectorSpaces(delegated, "org", "corpus")
		if err != nil || len(spaces) != 1 || total != 0 || spaces[0].Segments != 0 ||
			!spaces[0].CoverageUnknown || spaces[0].CoverageAgeMS != nil {
			t.Fatalf("delegated read exposed corpus snapshot: %v total=%d err=%v", spaces, total, err)
		}
		registry.complete = make(chan struct{})
		time.Sleep(11 * time.Second) // advances only the synctest clock
		if sp := read("org"); sp.CoverageUnknown || sp.Segments != 7 || *sp.CoverageAgeMS != 11000 {
			t.Fatalf("stale snapshot must stay available during refresh: %+v", sp)
		}
		synctest.Wait()
		registry.fail = true
		close(registry.complete)
		synctest.Wait()
		if sp := read("org"); sp.CoverageUnknown || sp.Segments != 7 || *sp.CoverageAgeMS != 11000 {
			t.Fatalf("failed refresh must preserve observation and age: %+v", sp)
		}
		if !read("other-org").CoverageUnknown {
			t.Fatal("snapshot crossed organization boundary")
		}
		synctest.Wait()
		registry.generation = "b"
		registry.complete = make(chan struct{})
		if !read("org").CoverageUnknown {
			t.Fatal("new generation inherited old counts")
		}
		synctest.Wait()
		// The query was already reading generation b when routing moved to c.
		registry.generation = "c"
		registry.fail = false
		close(registry.complete)
		synctest.Wait()
		if !read("org").CoverageUnknown {
			t.Fatal("concurrent routing change inherited another generation")
		}
		cancel()
		synctest.Wait()
	})
}

// Persistent coverage refresh failures back off exponentially up to the cap so
// a slow corpus does not thrash canonical storage every TTL, and reset once a
// refresh succeeds.
func TestSpaceSnapshotsBackOffAfterRepeatedFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		closed := make(chan struct{})
		close(closed)
		registry := &snapshotRegistry{generation: "a", complete: closed, fail: true}
		cache := NewSpaceSnapshots(ctx, registry, 10*time.Second)

		probe := func() {
			t.Helper()
			if _, _, _, err := cache.VectorSpaces(context.Background(), "org", "corpus"); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}

		// Failure 1 -> retry allowed after 10s.
		probe()
		if registry.reads != 1 {
			t.Fatalf("reads=%d, want 1", registry.reads)
		}
		time.Sleep(9 * time.Second)
		probe()
		if registry.reads != 1 {
			t.Fatalf("retried before first ttl: reads=%d", registry.reads)
		}

		// Failure 2 -> retry backs off to 20s.
		time.Sleep(2 * time.Second)
		probe()
		if registry.reads != 2 {
			t.Fatalf("reads=%d, want 2", registry.reads)
		}
		time.Sleep(15 * time.Second)
		probe()
		if registry.reads != 2 {
			t.Fatalf("retried during 20s backoff: reads=%d", registry.reads)
		}

		// Failure 3 -> retry backs off to 40s.
		time.Sleep(6 * time.Second)
		probe()
		if registry.reads != 3 {
			t.Fatalf("reads=%d, want 3", registry.reads)
		}
		time.Sleep(35 * time.Second)
		probe()
		if registry.reads != 3 {
			t.Fatalf("retried during 40s backoff: reads=%d", registry.reads)
		}

		// Recovery resets the backoff back to 10s.
		registry.fail = false
		time.Sleep(6 * time.Second)
		probe()
		if registry.reads != 4 {
			t.Fatalf("reads=%d, want 4", registry.reads)
		}
		time.Sleep(11 * time.Second)
		probe()
		if registry.reads != 5 {
			t.Fatalf("backoff did not reset after success: reads=%d, want 5", registry.reads)
		}
		if got := coverageFailureBackoff(10*time.Second, 20); got != maxCoverageFailureBackoff {
			t.Fatalf("capped backoff = %s, want %s", got, maxCoverageFailureBackoff)
		}
		if got := coverageFailureBackoff(30*time.Minute, 1); got != maxCoverageFailureBackoff {
			t.Fatalf("large ttl backoff = %s, want %s", got, maxCoverageFailureBackoff)
		}
	})
}

// A full snapshot cache evicts its least recently used Corpus. Hot Corpora
// keep their coverage observation instead of all turning unknown at once.
func TestSpaceSnapshotsEvictLeastRecentlyUsed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		registry := &snapshotRegistry{generation: "a", complete: make(chan struct{})}
		close(registry.complete)
		cache := NewSpaceSnapshots(ctx, registry, time.Hour)
		read := func(i int) content.SpaceCoverage {
			t.Helper()
			_, spaces, _, err := cache.VectorSpaces(context.Background(), fmt.Sprintf("org-%d", i), "corpus")
			if err != nil || len(spaces) != 1 {
				t.Fatalf("spaces %+v, error %v", spaces, err)
			}
			synctest.Wait() // The refresh this read started has finished.
			return spaces[0]
		}
		for i := range coverageEntries {
			read(i)
		}
		if read(0).CoverageUnknown || read(1).CoverageUnknown {
			t.Fatal("completed refreshes left coverage unknown")
		}
		read(coverageEntries) // Full: evicts org-2, the least recently used.
		if read(0).CoverageUnknown || read(1).CoverageUnknown || read(coverageEntries-1).CoverageUnknown {
			t.Fatal("eviction dropped a recently used observation")
		}
		if !read(2).CoverageUnknown {
			t.Fatal("least recently used snapshot was not evicted")
		}
		cancel()
		synctest.Wait()
	})
}

// A Corpus too large to count, or a count that runs out its deadline, must
// not hold a database backend on every TTL: the deferred size check waits 15
// minutes and a timed-out count at least 5, while an observation taken
// before the Corpus grew stays known with its age and a recovered count
// returns to the TTL.
func TestSpaceSnapshotsLargeCorpusDoesNotThrash(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		closed := make(chan struct{})
		close(closed)
		registry := &snapshotRegistry{generation: "a", complete: closed}
		cache := NewSpaceSnapshots(ctx, registry, 10*time.Second)
		read := func() content.SpaceCoverage {
			t.Helper()
			_, spaces, _, err := cache.VectorSpaces(context.Background(), "org", "corpus")
			if err != nil || len(spaces) != 1 {
				t.Fatalf("spaces %+v, error %v", spaces, err)
			}
			synctest.Wait()
			return spaces[0]
		}
		read()
		if sp := read(); sp.CoverageUnknown || sp.Segments != 7 {
			t.Fatalf("small corpus lost exact coverage: %+v", sp)
		}

		// The Corpus grows past the scan limit.
		registry.err = fmt.Errorf("%w: 2000000 records, limit 1000000", content.ErrCoverageDeferred)
		time.Sleep(11 * time.Second)
		read()
		if registry.reads != 2 {
			t.Fatalf("reads=%d, want 2", registry.reads)
		}
		time.Sleep(coverageDeferredRecheck - time.Second)
		if sp := read(); sp.CoverageUnknown || sp.Segments != 7 || sp.CoverageAgeMS == nil {
			t.Fatalf("deferred count dropped the earlier observation: %+v", sp)
		}
		if registry.reads != 2 {
			t.Fatalf("deferred corpus rechecked within %s: reads=%d", coverageDeferredRecheck, registry.reads)
		}
		time.Sleep(2 * time.Second)
		read()
		if registry.reads != 3 {
			t.Fatalf("deferred corpus never rechecked: reads=%d", registry.reads)
		}

		// The count is attempted again but runs out its deadline.
		registry.err = nil
		registry.complete = make(chan struct{})
		time.Sleep(coverageDeferredRecheck + time.Second)
		read()
		time.Sleep(coverageRefreshTimeout)
		synctest.Wait()
		if registry.reads != 4 {
			t.Fatalf("reads=%d, want 4", registry.reads)
		}
		time.Sleep(coverageTimeoutBackoff - time.Second)
		read()
		if registry.reads != 4 {
			t.Fatalf("timed-out count retried within %s: reads=%d", coverageTimeoutBackoff, registry.reads)
		}

		// Recovery returns to the TTL.
		close(registry.complete)
		time.Sleep(2 * time.Second)
		read()
		if sp := read(); registry.reads != 5 || sp.CoverageUnknown || sp.Segments != 7 || *sp.CoverageAgeMS != 0 {
			t.Fatalf("recovered count: reads=%d %+v", registry.reads, sp)
		}
		time.Sleep(11 * time.Second)
		read()
		if registry.reads != 6 {
			t.Fatalf("recovery did not reset the backoff: reads=%d", registry.reads)
		}
	})
}
