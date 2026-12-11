package retrieval

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
)

// pendingEncode is a query encoding running on its own goroutine.
type pendingEncode struct {
	vector   *PendingVector
	cancel   context.CancelFunc
	finished chan struct{}
	// stopped is set before the search ends the encoder, so that the
	// encoder's cancellation is not mistaken for its failure.
	stopped atomic.Bool
	// elapsed and err are the encoder's own, valid once finished is closed;
	// failed reports an error the encoder returned on its own.
	elapsed time.Duration
	err     error
	failed  bool
}

// stop ends an encoder whose answer the search no longer needs.
func (e *pendingEncode) stop() {
	e.stopped.Store(true)
	e.cancel()
}

// startEncode runs encode on a new goroutine. A panic is ErrPanicked, as it is
// for the encoder of a serial search. When the encoder fails, onFailure stops
// the search that waits for its vector.
func startEncode(ctx context.Context, encode func(context.Context) ([]float32, time.Duration, error), onFailure func()) *pendingEncode {
	ctx, cancel := context.WithCancel(ctx)
	vector, resolve := NewPendingVector()
	enc := &pendingEncode{vector: vector, cancel: cancel, finished: make(chan struct{})}
	go func() {
		defer close(enc.finished)
		var v []float32
		enc.err = guard(ctx, "query.encode", func() (err error) {
			v, enc.elapsed, err = encode(ctx)
			return err
		})
		enc.failed = enc.err != nil && !enc.stopped.Load()
		resolve(v, enc.err)
		if enc.failed {
			onFailure()
		}
	}()
	return enc
}

// encode encodes a query with the owner of a space: the engine's E5 encoder
// for the legacy space that Corpora not yet rebuilt since THE-777 serve, the
// pinned ingestion plugin for its own. targets, when set, are the segment
// modalities a modality-filtered candidate request ranks; a targeted vector
// never shares a cache entry with the plain one.
func (sv *server) encode(ctx context.Context, space, text string, targets []string) ([]float32, time.Duration, error) {
	// The serving registration can change between candidate rounds. Let
	// encodeQuery resolve it before consulting the shared cache.
	_, pinAware := sv.s.Spaces.(pinnedQueryEncoder)
	var key string
	if !pinAware {
		if _, ok := sv.s.Spaces.(TargetedQueryEncoder); !ok {
			targets = nil
		}
		key = queryVectorKey(space, text)
		if len(targets) > 0 {
			key = queryVectorKey(space, text, strings.Join(targets, ","))
		}
		sv.mu.Lock()
		v, ok := sv.vectors[key]
		sv.mu.Unlock()
		if ok {
			return v, 0, nil
		}
	}
	started := time.Now()
	// The shared query-vector cache recovers a panic on its own goroutine; this
	// guard covers an encoder that runs on the search's goroutine. Either way
	// the encoder did not answer: ErrModelUnavailable.
	vector, err := sv.s.encodeTargetedQuery(ctx, sv.scope.Organization, space, text, targets)
	elapsed := time.Since(started)
	if err != nil {
		if errors.Is(err, ErrUnavailable) {
			return nil, elapsed, ErrModelUnavailable
		}
		return nil, elapsed, err
	}
	if !pinAware {
		sv.mu.Lock()
		sv.vectors[key] = vector
		sv.mu.Unlock()
	}
	return vector, elapsed, nil
}

// EncodeQuery encodes a query outside a search. An encoder that panics on the
// caller's goroutine is ErrUnavailable; the shared query-vector cache recovers
// a panic on its own flight goroutine.
func (s Service) EncodeQuery(ctx context.Context, org, space, text string) ([]float32, error) {
	return s.encodeTargetedQuery(ctx, org, space, text, nil)
}

// encodeTargetedQuery is EncodeQuery for the segment modalities targets of a
// modality-filtered candidate request; nil targets every modality.
func (s Service) encodeTargetedQuery(ctx context.Context, org, space, text string, targets []string) (vector []float32, err error) {
	defer recovered(ctx, "query.encode", &err)
	return s.encodeQuery(ctx, org, space, text, targets)
}

// queryTargets is the sorted copy of a candidate filter's modalities, which
// a text query's vector will rank, or nil when the request ranks every
// modality.
func queryTargets(f *plugins.CandidateFilter) []string {
	if f == nil || len(f.Modalities) == 0 {
		return nil
	}
	targets := slices.Clone(f.Modalities)
	slices.Sort(targets)
	return slices.Compact(targets)
}

// A live encoder must return the actual serving encoder alongside its identity.
// Looking them up separately would allow a plan change to cache a vector under
// the previous pin.
type pinnedQueryEncoder interface {
	ResolveQueryEncoder(context.Context, string) (QueryEncoder, string, error)
}

func (s Service) encodeQuery(ctx context.Context, org, space, text string, targets []string) ([]float32, error) {
	if ctx.Err() != nil {
		return nil, ErrUnavailable
	}
	keyText := normalizeQueryCacheText(text)
	switch {
	case s.Embedder != nil && space == s.Embedder.Space().ID:
		// The legacy space ID identifies the engine's pinned model and template,
		// which encodes every query alike: it ignores targets.
		key := queryVectorKey4("engine", org, space, keyText)
		if vector, ok := s.QueryVectors.lookup(key); ok {
			return vector, nil
		}
		embedder := s.Embedder
		return s.QueryVectors.encode(ctx, key, func(ctx context.Context) ([]float32, error) {
			vector, err := embedder.Embed(ctx, "query: "+keyText)
			if err != nil {
				return nil, ErrUnavailable
			}
			return vector, nil
		})
	case s.Spaces != nil:
		// Pinned work must pass the plugin invocation's per-work rollback guard.
		_, pinnedWork := plugins.WorkOf(ctx)
		if resolver, ok := s.Spaces.(pinnedQueryEncoder); ok && s.QueryVectors != nil && !pinnedWork {
			encoder, pin, err := resolver.ResolveQueryEncoder(ctx, space)
			if err != nil {
				return nil, ErrUnavailable
			}
			if encoder != nil {
				key := queryVectorKey5("plugin", org, space, pin, keyText)
				if _, ok := encoder.(TargetedQueryEncoder); !ok {
					targets = nil
				} else if len(targets) > 0 {
					key = queryVectorKey("plugin", org, space, pin, keyText, strings.Join(targets, ","))
				}
				if vector, ok := s.QueryVectors.lookup(key); ok {
					return vector, nil
				}
				return s.QueryVectors.encode(ctx, key, func(ctx context.Context) ([]float32, error) {
					return encodePluginQuery(ctx, encoder, org, space, keyText, targets)
				})
			}
			return nil, ErrUnsupported
		}
		// Preserve the ordinary path for encoders without a stable identity.
		if s.Spaces.Owns(space) {
			return encodePluginQuery(ctx, s.Spaces, org, space, text, targets)
		}
	}
	return nil, ErrUnsupported
}

// encodePluginQuery encodes text with encoder, for targets when it can.
func encodePluginQuery(ctx context.Context, encoder QueryEncoder, org, space, text string, targets []string) ([]float32, error) {
	var vector []float32
	var err error
	if targeted, ok := encoder.(TargetedQueryEncoder); ok && len(targets) > 0 {
		vector, err = targeted.EncodeTargetedQuery(ctx, org, space, text, targets)
	} else {
		vector, err = encoder.EncodeQuery(ctx, org, space, text)
	}
	switch {
	case errors.Is(err, ErrQueryTooLong):
		return nil, err
	case errors.Is(err, content.ErrInvalid):
		return nil, ErrUnsupported
	case err != nil:
		return nil, ErrUnavailable
	default:
		return vector, nil
	}
}
