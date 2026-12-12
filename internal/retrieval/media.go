package retrieval

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/publicerr"
)

// MaxQueryBlobIDLength bounds the Blob ID of an image query, as the Plugin
// API bounds query.blob_id.
const MaxQueryBlobIDLength = 200

// ThumbnailURLTTL is how long a signed thumbnail URL of a search hit works.
// It bounds the window in which a URL minted just before a Record is
// withdrawn still serves the thumbnail (ADR 0010).
const ThumbnailURLTTL = 2 * time.Minute

// ThumbnailSigner issues a short-lived signed GET of a stored object.
type ThumbnailSigner interface {
	PresignGet(ctx context.Context, objectKey string, ttl time.Duration) (string, time.Time, error)
}

// ThumbnailReader reads a stored thumbnail derivative by its object key. It
// returns an error, never truncated bytes, when the object is larger than
// maxBytes.
type ThumbnailReader interface {
	ReadThumbnail(ctx context.Context, objectKey string, maxBytes int64) ([]byte, error)
}

// thumbnailReadConcurrency bounds parallel object reads across a round.
const thumbnailReadConcurrency = plugins.MaxCandidateThumbnails

type thumbnailLeg struct {
	out      []plugins.Candidate
	hydrated []*content.Hydrated
	limit    int
}

func (s Service) attachThumbnails(ctx context.Context, out []plugins.Candidate, hydrated []*content.Hydrated, limit int) time.Duration {
	return s.attachThumbnailsBatch(ctx, []thumbnailLeg{{out, hydrated, limit}})
}

// attachThumbnailsBatch selects the best image candidates up to each leg's
// limit, then reads each selected derivative once across all legs. Each read
// is best effort and goes through the digest-verifying hydration BlobCache.
// Only authorized, current candidates already selected for serving are used.
func (s Service) attachThumbnailsBatch(ctx context.Context, legs []thumbnailLeg) time.Duration {
	if s.ThumbnailBytes == nil || len(legs) == 0 {
		return 0
	}
	type target struct {
		leg, candidate int
	}
	type read struct {
		key    string
		target target
		thumb  *plugins.CandidateThumbnail
	}
	type duplicate struct {
		index  int
		target target
	}
	var reads []read
	var duplicates []duplicate
	var byKey map[string]int
	for legIndex, leg := range legs {
		if len(leg.out) != len(leg.hydrated) {
			continue
		}
		remaining := min(leg.limit, plugins.MaxCandidateThumbnails)
		for i, h := range leg.hydrated {
			if remaining <= 0 {
				break
			}
			if h.Media == nil || h.Media.ThumbnailObjectKey == "" || h.Segment.Derivation.InferredModality() != "image" {
				continue
			}
			// A failed or shared read still counts toward this leg's limit.
			remaining--
			key := h.Media.ThumbnailObjectKey
			at := target{legIndex, i}
			if index, ok := byKey[key]; ok {
				duplicates = append(duplicates, duplicate{index, at})
			} else {
				if reads == nil {
					initial := min(remaining+1, len(leg.hydrated)-i)
					reads = make([]read, 0, initial)
					byKey = make(map[string]int, initial)
				}
				byKey[key] = len(reads)
				reads = append(reads, read{key: key, target: at})
			}
		}
	}
	if len(reads) == 0 {
		return 0
	}
	start := time.Now()
	reader, cache := s.ThumbnailBytes, s.Hydrator.BlobCache
	if len(reads) == 1 {
		reads[0].thumb = readThumbnail(ctx, reader, cache, reads[0].key)
	} else {
		var wg sync.WaitGroup
		slots := make(chan struct{}, thumbnailReadConcurrency)
	readLoop:
		for i := range reads {
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				break readLoop
			}
			wg.Go(func() {
				defer func() { <-slots }()
				reads[i].thumb = readThumbnail(ctx, reader, cache, reads[i].key)
			})
		}
		wg.Wait()
	}
	for _, r := range reads {
		if r.thumb != nil {
			legs[r.target.leg].out[r.target.candidate].Thumbnail = r.thumb
		}
	}
	for _, d := range duplicates {
		if thumb := reads[d.index].thumb; thumb != nil {
			// Each candidate owns its thumbnail bytes.
			legs[d.target.leg].out[d.target.candidate].Thumbnail = &plugins.CandidateThumbnail{
				MediaType: thumb.MediaType,
				Data:      bytes.Clone(thumb.Data),
			}
		}
	}
	return time.Since(start)
}

func readThumbnail(ctx context.Context, reader ThumbnailReader, cache *content.HydrationBlobCache, key string) *plugins.CandidateThumbnail {
	defer func() { _ = recover() }() // a faulty reader must never fail the search
	if ctx.Err() != nil {
		return nil
	}
	data, err := cache.ReadDerivative(ctx, key, func(ctx context.Context) ([]byte, error) {
		return reader.ReadThumbnail(ctx, key, plugins.MaxCandidateThumbnailBytes)
	})
	if err != nil || len(data) == 0 || len(data) > plugins.MaxCandidateThumbnailBytes {
		return nil
	}
	if mediaType := thumbnailMediaType(data); mediaType != "" {
		return &plugins.CandidateThumbnail{MediaType: mediaType, Data: data}
	}
	return nil
}

// thumbnailMediaType is the sniffed media type of thumbnail bytes when it is
// an image type a reranker accepts, else empty.
func thumbnailMediaType(data []byte) string {
	switch mediaType := http.DetectContentType(data); {
	case mediaType == "image/jpeg", mediaType == "image/png", mediaType == "image/webp":
		return mediaType
	case bytes.HasPrefix(data, []byte("RIFF")) && len(data) >= 12 && string(data[8:12]) == "WEBP":
		return "image/webp"
	}
	return ""
}

// ErrUnverifiedQueryBlob reports an image query whose Blob is not a verified
// Blob of the Organization.
var ErrUnverifiedQueryBlob = publicerr.UnverifiedBlob

// ErrQueryBlobNotImage reports an image query whose Blob is not an image.
var ErrQueryBlobNotImage = publicerr.WithDetail(publicerr.InvalidQuery, "query_blob_id must name an image Blob")

// verifyQueryBlob requires the Blob of an image query to be a verified image
// of the Organization before anything is ranked.
func (s Service) verifyQueryBlob(ctx context.Context, org, blobID string) (content.VerifiedBlob, error) {
	if s.QueryBlobs == nil {
		return content.VerifiedBlob{}, ErrUnsupported
	}
	blob, err := s.QueryBlobs.VerifiedBlob(ctx, org, blobID)
	switch {
	case errors.Is(err, content.ErrUnverifiedBlob), errors.Is(err, corpus.ErrNotFound):
		return content.VerifiedBlob{}, ErrUnverifiedQueryBlob
	case err != nil:
		return content.VerifiedBlob{}, unavailable(err)
	case !isImageMediaType(blob.MediaType):
		return content.VerifiedBlob{}, ErrQueryBlobNotImage
	}
	return blob, nil
}

type verifiedQueryBlobKey struct{}

type verifiedQueryBlob struct {
	org, id string
	blob    content.VerifiedBlob
}

// VerifiedQueryBlob returns the descriptor already authorized by Search for
// this Organization and query Blob. Other callers must verify at the source.
func VerifiedQueryBlob(ctx context.Context, org, id string) (content.VerifiedBlob, bool) {
	proof, ok := ctx.Value(verifiedQueryBlobKey{}).(verifiedQueryBlob)
	if !ok || proof.org != org || proof.id != id {
		return content.VerifiedBlob{}, false
	}
	return proof.blob, true
}

func isImageMediaType(mediaType string) bool {
	return strings.HasPrefix(strings.ToLower(mediaType), "image/")
}

// mintThumbnails signs copies of the final hits' media after the post-rank
// fence. Candidates outside that fence need their own currentness check.
func (s Service) mintThumbnails(ctx context.Context, scope corpus.Scope, q Request, result *Result, checked checkedCandidates) error {
	if s.Thumbnails == nil {
		return nil
	}
	start := time.Now()
	var at []int
	var candidates []content.Candidate
	allChecked := true
	for i, h := range result.Hits {
		if h.Media != nil && h.Media.ThumbnailObjectKey != "" {
			at = append(at, i)
			candidate := visibilityCandidate(h.Hydrated, q)
			candidates = append(candidates, candidate)
			_, ok := checked[candidate]
			allChecked = allChecked && ok
		}
	}
	if len(at) == 0 {
		return nil
	}
	var allowed map[int]bool
	if !allChecked {
		var err error
		allowed, err = s.Hydrator.RecheckHydration(ctx, scope, candidates)
		if err != nil {
			return err
		}
	}
	// Reuse a signature only within this result and only after checking
	// each hit's currentness. The signer owns the URL format and expiration.
	type signature struct {
		url     string
		expires time.Time
	}
	signed := make(map[string]signature)
	revoked := map[int]bool{}
	for j, i := range at {
		if !allChecked && !allowed[j] {
			revoked[i] = true
			continue
		}
		media := *result.Hits[i].Media
		sig, ok := signed[media.ThumbnailObjectKey]
		if !ok {
			url, expires, err := s.Thumbnails.PresignGet(ctx, media.ThumbnailObjectKey, ThumbnailURLTTL)
			if err != nil {
				return err
			}
			sig = signature{url, expires}
			signed[media.ThumbnailObjectKey] = sig
		}
		media.ThumbnailURL, media.ThumbnailExpiresAt = sig.url, sig.expires
		result.Hits[i].Media = &media
	}
	if len(revoked) > 0 {
		// Drop the old backing array, including media and excerpts in
		// the unused tail that would otherwise outlive their withdrawal.
		kept := make([]Hit, 0, len(result.Hits)-len(revoked))
		for i, h := range result.Hits {
			if !revoked[i] {
				kept = append(kept, h)
			}
		}
		result.Hits = kept
	}
	if result.Usage != nil {
		elapsed := time.Since(start)
		result.Usage.Elapsed += elapsed
		result.Usage.Phases.Hydration += elapsed
		result.Usage.OverObjective = result.Usage.Elapsed > result.Usage.Objective
	}
	return nil
}

// imageQueryKey keys an image query vector apart from every text query: a
// Blob ID never collides with a query text of the same space.
func imageQueryKey(parts ...string) string {
	return queryVectorKey(append([]string{"image"}, parts...)...)
}

// encodeImage encodes the search's query Blob with the owner of a space, as
// encode does a query text.
func (sv *server) encodeImage(ctx context.Context, space, blobID string) ([]float32, time.Duration, error) {
	_, pinAware := sv.s.Spaces.(pinnedQueryEncoder)
	var key string
	if !pinAware {
		key = imageQueryKey(space, blobID)
		sv.mu.Lock()
		v, ok := sv.vectors[key]
		sv.mu.Unlock()
		if ok {
			return v, 0, nil
		}
	}
	started := time.Now()
	var vector []float32
	err := guard(ctx, "query.encode_image", func() (err error) {
		vector, err = sv.s.encodeImageQuery(ctx, sv.scope.Organization, space, blobID)
		return err
	})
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

// encodeImageQuery encodes an image query with the plugin that owns space.
// The engine's legacy encoder is text only. A vector is cached per
// Organization, space, serving pin and Blob: a verified Blob is immutable.
func (s Service) encodeImageQuery(ctx context.Context, org, space, blobID string) ([]float32, error) {
	if ctx.Err() != nil {
		return nil, ErrUnavailable
	}
	if s.Spaces == nil || s.Embedder != nil && space == s.Embedder.Space().ID {
		return nil, ErrUnsupported
	}
	_, pinnedWork := plugins.WorkOf(ctx)
	if resolver, ok := s.Spaces.(pinnedQueryEncoder); ok && s.QueryVectors != nil && !pinnedWork {
		encoder, pin, err := resolver.ResolveQueryEncoder(ctx, space)
		if err != nil {
			return nil, ErrUnavailable
		}
		if encoder == nil {
			return nil, ErrUnsupported
		}
		key := imageQueryKey("plugin", org, space, pin, blobID)
		if vector, ok := s.QueryVectors.lookup(key); ok {
			return vector, nil
		}
		return s.QueryVectors.encode(ctx, key, func(ctx context.Context) ([]float32, error) {
			return encodePluginImageQuery(ctx, encoder, org, space, blobID)
		})
	}
	if s.Spaces.Owns(space) {
		return encodePluginImageQuery(ctx, s.Spaces, org, space, blobID)
	}
	return nil, ErrUnsupported
}

func encodePluginImageQuery(ctx context.Context, encoder QueryEncoder, org, space, blobID string) ([]float32, error) {
	vector, err := encoder.EncodeImageQuery(ctx, org, space, blobID)
	switch {
	case errors.Is(err, content.ErrUnverifiedBlob):
		return nil, ErrUnverifiedQueryBlob
	case errors.Is(err, content.ErrInvalid):
		return nil, ErrUnsupported
	case err != nil:
		return nil, ErrUnavailable
	default:
		return vector, nil
	}
}
