package retrieval_test

import (
	"context"
	"errors"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

// pendingProjection is a projection that accepts a pending vector.
type pendingProjection struct{ barrierProjection }

func (pendingProjection) AcceptsPendingVector() bool { return true }

func hybridService(proj retrieval.Projection, encode func(context.Context) ([]float32, error)) retrieval.Service {
	return retrieval.Service{
		Spaces:     barrierSpaceEncoder{space: "space", encode: encode},
		Routing:    fakeRouting{},
		Projection: proj,
		Registry:   spaceList{},
		Ranker: &scriptedRanker{answer: func(_ context.Context, q plugins.SearchRequest) ([]byte, error) {
			if q.Round == 1 {
				return answer(map[string]any{"requests": []any{
					map[string]any{"primitive": "hybrid", "space": "space", "query_text": q.Query.Text, "k": 2},
				}})
			}
			hits := []any{}
			for _, c := range q.Served[0].Candidates {
				hits = append(hits, map[string]any{"segment_id": c.SegmentID, "score": c.Score})
			}
			return answer(map[string]any{"ranking": map[string]any{"hits": hits}})
		}},
		Hydrator: content.Hydrator{Baseline: fakeBaseline{}, Blobs: fakeBlobs{}},
	}
}

// In hybrid mode the projection starts its keyword leg while the query is
// still being encoded, and gets the vector once the encoder answers.
func TestHybridSearchStartsBeforeTheQueryEncoderReturns(t *testing.T) {
	release := make(chan struct{})
	searchStarted := make(chan struct{})
	var vector []float32
	var sawVector, sawPending bool
	proj := pendingProjection{barrierProjection{search: func(ctx context.Context, _ []retrieval.Route, _ corpus.Scope, q retrieval.Request) ([]content.Candidate, error) {
		sawVector, sawPending = q.Vector != nil, q.Pending != nil
		close(searchStarted)
		var err error
		if vector, err = q.QueryVector(ctx); err != nil {
			return nil, err
		}
		return []content.Candidate{{SegmentID: "a", GenerationID: "gen", Score: 1}}, nil
	}}}
	s := hybridService(proj, func(ctx context.Context) ([]float32, error) {
		select {
		case <-release:
			return []float32{0.5, 0.25}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	type outcome struct {
		res retrieval.Result
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := s.Search(t.Context(), searchScope, retrieval.Request{Query: "lanterne", CorpusIDs: []string{"corpus"}, Profile: "default"})
		done <- outcome{res, err}
	}()
	// The encoder is blocked on release, so this receive proves the projection
	// was called before the vector existed.
	select {
	case <-searchStarted:
	case o := <-done:
		t.Fatalf("search ended before the projection was called: %v", o.err)
	}
	close(release)
	o := <-done
	if o.err != nil {
		t.Fatal(o.err)
	}
	if !sawPending || sawVector {
		t.Fatalf("projection got pending=%v vector=%v, want only the pending vector", sawPending, sawVector)
	}
	if len(vector) != 2 || vector[0] != 0.5 {
		t.Fatalf("projection waited for vector %v, want the encoder's", vector)
	}
	if len(o.res.Hits) == 0 || o.res.Usage == nil || o.res.Usage.Phases.QueryEncoding == 0 {
		t.Fatalf("hits %d usage %+v; want hits and the encoder's time recorded", len(o.res.Hits), o.res.Usage)
	}
}

// An encoder that fails is the search's error, not the projection's, and the
// projection waiting for its vector is stopped.
func TestPendingVectorEncoderFailureIsTheSearchError(t *testing.T) {
	proj := pendingProjection{barrierProjection{search: func(ctx context.Context, _ []retrieval.Route, _ corpus.Scope, q retrieval.Request) ([]content.Candidate, error) {
		if _, err := q.QueryVector(ctx); err != nil {
			return nil, errors.New("index leg failed")
		}
		return nil, nil
	}}}
	s := hybridService(proj, func(context.Context) ([]float32, error) { return nil, retrieval.ErrQueryTooLong })
	_, err := s.Search(t.Context(), searchScope, retrieval.Request{Query: "lanterne", CorpusIDs: []string{"corpus"}, Profile: "default"})
	if !errors.Is(err, retrieval.ErrQueryTooLong) {
		t.Fatalf("error = %v, want the encoder's ErrQueryTooLong", err)
	}
}

// A projection that fails stops an encoder still running, and the search
// waits for it to end, so no goroutine outlives the search.
func TestPendingVectorProjectionFailureStopsTheEncoder(t *testing.T) {
	encoderStarted := make(chan struct{})
	encoderEnded := make(chan struct{})
	proj := pendingProjection{barrierProjection{search: func(context.Context, []retrieval.Route, corpus.Scope, retrieval.Request) ([]content.Candidate, error) {
		<-encoderStarted
		return nil, errors.New("index failed")
	}}}
	s := hybridService(proj, func(ctx context.Context) ([]float32, error) {
		defer close(encoderEnded)
		close(encoderStarted)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	_, err := s.Search(t.Context(), searchScope, retrieval.Request{Query: "lanterne", CorpusIDs: []string{"corpus"}, Profile: "default"})
	if !errors.Is(err, retrieval.ErrUnavailable) {
		t.Fatalf("error = %v, want ErrUnavailable", err)
	}
	select {
	case <-encoderEnded:
	default:
		t.Fatal("search returned while the encoder was still running")
	}
}
