package retrieval

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

// A keywordCall shares an in-flight lookup and then its completed result.
// Every consumer must apply the same canonical check if the index omitted
// the modality filter, including a consumer in a later ranking round.
type keywordCall struct {
	done      chan struct{}
	rows      []content.Candidate
	omitted   atomic.Bool
	err       error
	abandoned bool
}

func (sv *server) keywordLookup(key string) (call *keywordCall, leader bool) {
	sv.mu.Lock()
	defer sv.mu.Unlock()
	if call := sv.keywords[key]; call != nil {
		return call, false
	}
	if sv.keywords == nil {
		sv.keywords = make(map[string]*keywordCall)
	}
	call = &keywordCall{done: make(chan struct{})}
	sv.keywords[key] = call
	return call, true
}

// Only the first leg queries the index. A higher-index leader can be
// canceled while a lower-index waiter is still needed. That waiter starts
// a fresh lookup so it cannot inherit the wrong request's cancellation.
func (kw *keywordLeg) lookup(ctx context.Context, sv *server, key string, routes []Route, q Request) error {
	for {
		call, leader := sv.keywordLookup(key)
		if leader {
			readCtx := ctx
			if len(q.Modalities) != 0 {
				readCtx = WithModalityOmissionTracker(ctx, &call.omitted)
			}
			kw.searchStart = time.Now()
			call.err = guard(readCtx, "projection.search", func() (err error) {
				call.rows, err = sv.s.Projection.Search(readCtx, routes, sv.scope, q)
				return err
			})
			kw.searchDone = time.Now()
			if call.err != nil {
				call.abandoned = ctx.Err() != nil
				sv.mu.Lock()
				delete(sv.keywords, key)
				sv.mu.Unlock()
			}
			close(call.done)
		} else {
			select {
			case <-call.done:
			case <-ctx.Done():
				return ErrUnavailable
			}
			if call.abandoned && ctx.Err() == nil {
				continue
			}
		}
		if call.err != nil {
			return unavailable(call.err)
		}
		if call.omitted.Load() {
			NoteModalityOmitted(ctx)
		}
		kw.res = call.rows
		return nil
	}
}

// keywordLeg is the keyword fallback request of one candidate request,
// running beside its vector search.
type keywordLeg struct {
	cancel context.CancelFunc
	done   chan struct{}
	res    []content.Candidate
	err    error
	// searchStart and searchDone bound this leg's own index query; both stay
	// zero when another leg's identical request answered it.
	searchStart, searchDone time.Time
}

// startKeywordFallback starts the keyword request that the vector request pq
// sends, in its place, to the fallback routes, sharing it within the search
// through keywordLookup.
func (sv *server) startKeywordFallback(ctx context.Context, pq Request, fallback []Route) *keywordLeg {
	kwCtx, cancel := context.WithCancel(ctx)
	kw := &keywordLeg{cancel: cancel, done: make(chan struct{})}
	keywords := pq
	keywords.Mode, keywords.Space, keywords.Vector, keywords.Pending, keywords.Hybrid = "lexical", "", nil, nil, nil
	keywords.K = fetchFor(pq.Limit, fallback, keywords.Field)
	keywords.CorpusIDs = make([]string, len(fallback))
	for i := range fallback {
		keywords.CorpusIDs[i] = fallback[i].CorpusID
	}
	key, err := json.Marshal(keywords)
	if err != nil {
		kw.err = ErrUnsupported
		close(kw.done)
		return kw
	}
	kk := string(key)
	if principals, enforced := visibility.Principals(ctx); enforced {
		// The index filters these candidates by the caller's principals.
		// They are shared only within this search (sv), under the same
		// principals; hydration still rechecks each one, uncached.
		who, err := json.Marshal(principals)
		if err != nil {
			kw.err = ErrUnsupported
			close(kw.done)
			return kw
		}
		kk = string(who) + "\x00" + kk
	}
	go func() {
		defer close(kw.done)
		kw.err = guard(kwCtx, "projection.keyword_fallback", func() error {
			return kw.lookup(kwCtx, sv, kk, fallback, keywords)
		})
	}()
	return kw
}

// wait joins the keyword lookup and reports only the time it added
// beyond the concurrent primary index query. A shared lookup is timed
// by the leg that issued it.
func (kw *keywordLeg) wait(primaryDone time.Time) ([]content.Candidate, time.Duration, error) {
	<-kw.done
	from := kw.searchStart
	if primaryDone.After(from) {
		from = primaryDone
	}
	return kw.res, max(0, kw.searchDone.Sub(from)), kw.err
}

// stop cancels a keyword request whose answer is no longer needed and waits
// for it, so that it never outlives its candidate request.
func (kw *keywordLeg) stop() {
	kw.cancel()
	<-kw.done
}
