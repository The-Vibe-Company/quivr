package retrieval_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/publicerr"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

const (
	imageSpace           = "crossmodal.image.vision@1"
	imageEvaluationSpace = "crossmodal.image.eval@1"
)

// imageEvents records, in order, what hydration, rechecks, encoders and the
// thumbnail signer did during one search.
type imageEvents struct {
	mu  sync.Mutex
	log []string
}

func (e *imageEvents) add(event string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.log = append(e.log, event)
}

func (e *imageEvents) list() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.log)
}

// imageQuerySpaces serves a text space and an image space; imageQueries
// says whether the image space's owner encodes image queries.
type imageQuerySpaces struct{ imageQueries bool }

func (s imageQuerySpaces) VectorSpaces(context.Context, string, string) (content.Generation, []content.SpaceCoverage, int64, error) {
	served := int64(1)
	text := content.SpaceCoverage{GenerationRole: content.SpaceServed, OwnerPluginID: "core.ingest", Segments: 1, ServingSegments: &served}
	text.ID, text.Model, text.Metric = "core.ingest.e5-small@1", "e5-small", "cosine"
	text.Indexes, text.QueryModalities, text.VectorSpace.Dimensions = []string{"text"}, []string{"text"}, 2
	image := content.SpaceCoverage{GenerationRole: content.SpaceServed, OwnerPluginID: "crossmodal.image", Segments: 1, ServingSegments: &served}
	image.ID, image.Model, image.Metric = imageSpace, "crossmodal/vision-text-512", "cosine"
	image.Indexes, image.QueryModalities, image.VectorSpace.Dimensions = []string{"image"}, []string{"text"}, 2
	if s.imageQueries {
		image.QueryModalities = []string{"text", "image"}
	}
	// An evaluation image space of the same serving owner.
	evaluation := image
	evaluation.GenerationRole, evaluation.ID = content.SpaceEvaluation, imageEvaluationSpace
	return content.Generation{}, []content.SpaceCoverage{text, image, evaluation}, 2, nil
}

// imageRanker ranks an image query by near_vector with the query Blob in
// every served space that encodes images, as core.retrieve does.
type imageRanker struct {
	apiRange string
	query    plugins.SearchQuery
	asked    []plugins.CandidateRequest
	offered  []string
	// space, when set, is the one space the ranker asks, offered or not.
	space         string
	beforeRanking func()
}

func (r *imageRanker) Manifest() *plugins.Manifest {
	return &plugins.Manifest{
		ID: "example.image.retrieve", Version: "1.0.0",
		Compatibility: plugins.Compatibility{Engine: ">=0.1.0 <0.3.0", PluginAPI: r.apiRange},
		Contributions: plugins.Contributions{Retrieval: &plugins.Retrieval{
			Profiles: map[string]plugins.RetrievalProfile{"default": {MaxLatencyMS: 2000}},
			Limits:   plugins.RetrievalLimits{MaxRounds: 3, MaxRequests: 4, MaxCandidates: 50},
		}},
	}
}
func (*imageRanker) Configuration() json.RawMessage { return json.RawMessage(`{}`) }
func (r *imageRanker) Round(_ context.Context, q plugins.SearchRequest) ([]byte, error) {
	if q.Round == 1 {
		r.query = q.Query
		var reqs []plugins.CandidateRequest
		for _, sp := range q.Spaces {
			r.offered = append(r.offered, sp.ID)
		}
		if r.space != "" {
			reqs = append(reqs, plugins.CandidateRequest{Primitive: plugins.PrimitiveNearVector, QueryBlobID: q.Query.BlobID, Space: r.space, K: q.Limit})
			return answer(map[string]any{"requests": reqs})
		}
		for _, sp := range q.Spaces {
			if sp.Role == content.SpaceServed && slices.Contains(sp.QueryModalities, plugins.QueryModalityImage) {
				reqs = append(reqs, plugins.CandidateRequest{Primitive: plugins.PrimitiveNearVector, QueryBlobID: q.Query.BlobID, Space: sp.ID, K: max(q.Limit, 2)})
			}
		}
		r.asked = reqs
		return answer(map[string]any{"requests": reqs})
	}
	if r.beforeRanking != nil {
		r.beforeRanking()
	}
	var hits []map[string]any
	for _, s := range q.Served {
		for _, c := range s.Candidates {
			hits = append(hits, map[string]any{"segment_id": c.SegmentID, "score": c.Score})
		}
	}
	return answer(map[string]any{"ranking": map[string]any{"hits": hits[:min(len(hits), q.Limit)]}})
}

// imageEncoder owns both spaces and records every query it encodes.
type imageEncoder struct {
	events *imageEvents
	err    error
}

func (*imageEncoder) Owns(space string) bool {
	return space == "core.ingest.e5-small@1" || space == imageSpace
}
func (e *imageEncoder) EncodeQuery(_ context.Context, org, space, query string) ([]float32, error) {
	e.events.add("text:" + org + "/" + space + "/" + query)
	return []float32{0.6, 0.8}, nil
}
func (e *imageEncoder) EncodeImageQuery(_ context.Context, org, space, blobID string) ([]float32, error) {
	e.events.add("image:" + org + "/" + space + "/" + blobID)
	return []float32{0.8, 0.6}, e.err
}

type imageBlobs map[string]content.VerifiedBlob

func (b imageBlobs) VerifiedBlob(_ context.Context, _, id string) (content.VerifiedBlob, error) {
	v, ok := b[id]
	if !ok {
		return content.VerifiedBlob{}, content.ErrUnverifiedBlob
	}
	return v, nil
}

// mediaBaseline hydrates one image hit with a thumbnail and answers rechecks
// as revoked says. It keeps the media it returned, so a test can prove that
// hydration never carries a signed URL.
type mediaBaseline struct {
	content.BaselineRepository
	events         *imageEvents
	revokedSegment string
	mu             sync.Mutex
	returned       []*content.HitMedia
}

func (b *mediaBaseline) Hydrate(_ context.Context, _ corpus.Scope, cs []content.Candidate) (map[int]content.Located, error) {
	b.events.add("hydrate")
	out := map[int]content.Located{}
	for i, c := range cs {
		media := &content.HitMedia{PartKey: "image", MediaType: "image/png", BlobID: "blob-img", Width: 640, Height: 480, ThumbnailObjectKey: "derivatives/thumb-img"}
		b.mu.Lock()
		b.returned = append(b.returned, media)
		b.mu.Unlock()
		out[i] = content.Located{Hydrated: content.Hydrated{
			GenerationID: c.GenerationID, RecordID: "rec-img", VersionID: "ver-img", SegmentationID: "seg-img",
			EmbeddingID: "emb-img", SpaceID: imageSpace, TextSHA256: content.Hash(nil), Media: media,
			Segment: content.Segment{ID: c.SegmentID, PartKey: "image", Derivation: content.SegmentDerivation{
				Region: &content.ImageRegion{CoordinateSystem: "normalized_bbox", Width: 1, Height: 1}}},
		}}
	}
	return out, nil
}

func (b *mediaBaseline) RecheckHydration(_ context.Context, _ corpus.Scope, cs []content.Candidate) (map[int]bool, error) {
	b.events.add("recheck")
	out := map[int]bool{}
	for i, c := range cs {
		out[i] = c.SegmentID != b.revokedSegment
	}
	return out, nil
}

type recordingSigner struct{ events *imageEvents }

func (s recordingSigner) PresignGet(_ context.Context, key string, ttl time.Duration) (string, time.Time, error) {
	s.events.add("sign:" + key)
	return "https://storage.example/" + key + "?signature=x", time.Unix(1_800_000_000, 0).Add(ttl), nil
}

type imageSearch struct {
	svc      retrieval.Service
	ranker   *imageRanker
	baseline *mediaBaseline
	encoder  *imageEncoder
	events   *imageEvents
}

func newImageSearch(apiRange string, imageQueries bool) imageSearch {
	events := &imageEvents{}
	gen := content.Generation{ID: "gen-img", Collection: "Shared", ProfileVersion: retrieval.ProfileVersion, SpaceID: "core.ingest.e5-small@1",
		SourceNamespaceProjected: true, SpacesProjected: true, ModalityProjected: true,
		Spaces: []content.GenerationSpace{
			{ID: "core.ingest.e5-small@1", Role: content.SpaceServed, OwnerPluginID: "core.ingest"},
			{ID: imageSpace, Role: content.SpaceServed, OwnerPluginID: "crossmodal.image"},
			{ID: imageEvaluationSpace, Role: content.SpaceEvaluation, OwnerPluginID: "crossmodal.image"},
		}}
	ranker := &imageRanker{apiRange: apiRange}
	baseline := &mediaBaseline{events: events}
	encoder := &imageEncoder{events: events}
	svc := retrieval.Service{
		Routing:    spaceRouting{"corpus": gen},
		Registry:   imageQuerySpaces{imageQueries: imageQueries},
		Spaces:     encoder,
		Projection: &spaceProjection{bySpace: map[string][]content.Candidate{imageSpace: {{SegmentID: "img-seg", GenerationID: gen.ID, Score: 0.9}}}},
		Ranker:     ranker,
		Thumbnails: recordingSigner{events: events},
		Hydrator:   content.Hydrator{Baseline: baseline, Blobs: fakeBlobs{}}, QueryBlobs: imageBlobs{
			"query-img": {ID: "query-img", MediaType: "image/jpeg", Blob: content.Blob{Key: "uploads/query-img", Size: 10, SHA256: "ab"}},
			"query-pdf": {ID: "query-pdf", MediaType: "application/pdf", Blob: content.Blob{Key: "uploads/query-pdf", Size: 10, SHA256: "cd"}},
		},
	}
	return imageSearch{svc: svc, ranker: ranker, baseline: baseline, encoder: encoder, events: events}
}

// An image query reaches a 0.23 ranker as query.modality image with the
// verified Blob, its near_vector request is encoded by the space owner as an
// image query, and a hit's thumbnail URL is signed only after its recheck,
// on a copy that hydration never sees.
func TestImageQuerySearchMintsThumbnailAfterRecheck(t *testing.T) {
	s := newImageSearch(">=0.23.0 <0.24.0", true)
	res, err := s.svc.Search(context.Background(), searchScope, retrieval.Request{QueryBlobID: "query-img", IncludeMedia: true, CorpusIDs: []string{"corpus"}, Mode: "hybrid", Limit: 5})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if s.ranker.query.Modality != plugins.QueryModalityImage || s.ranker.query.BlobID != "query-img" || s.ranker.query.Text != "" {
		t.Fatalf("ranker query = %+v, want an image query of query-img", s.ranker.query)
	}
	if len(res.Hits) != 1 || res.Hits[0].Media == nil {
		t.Fatalf("hits = %+v, want one image hit with media", res.Hits)
	}
	media := res.Hits[0].Media
	if media.ThumbnailURL != "https://storage.example/derivatives/thumb-img?signature=x" || media.ThumbnailExpiresAt.IsZero() || media.BlobID != "blob-img" {
		t.Fatalf("media = %+v, want a signed thumbnail", media)
	}
	want := []string{"image:org/" + imageSpace + "/query-img", "hydrate", "recheck", "sign:derivatives/thumb-img"}
	if got := s.events.list(); !slices.Equal(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	for _, m := range s.baseline.returned {
		if m.ThumbnailURL != "" || m == media {
			t.Fatal("a signed URL reached the media hydration returned")
		}
	}

	// Without include_media nothing is signed, and nothing rechecked for it.
	s = newImageSearch(">=0.23.0 <0.24.0", true)
	res, err = s.svc.Search(context.Background(), searchScope, retrieval.Request{QueryBlobID: "query-img", CorpusIDs: []string{"corpus"}, Mode: "semantic", Limit: 5})
	if err != nil || len(res.Hits) != 1 || res.Hits[0].Media == nil || res.Hits[0].Media.ThumbnailURL != "" {
		t.Fatalf("Search without include_media = %+v, %v; want media without a URL", res.Hits, err)
	}
	if got := s.events.list(); slices.ContainsFunc(got, func(e string) bool { return e == "recheck" || e == "sign:derivatives/thumb-img" }) {
		t.Fatalf("events = %v, want no recheck or signature", got)
	}
}

// Revoke during the final plugin round, after the transcript recheck. The
// ranker receives two inputs and returns only the first one.
func TestImageQueryThumbnailFinalFence(t *testing.T) {
	for _, tc := range []struct {
		name    string
		revoked string
		signed  bool
	}{
		{"allowed", "", true},
		{"withdrawn hit", "img-seg", false},
		{"revoked ranker input outside final hits", "img-second", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newImageSearch(">=0.23.0 <0.24.0", true)
			s.svc.Projection.(*spaceProjection).bySpace[imageSpace] = []content.Candidate{
				{SegmentID: "img-seg", GenerationID: "gen-img", Score: 0.9},
				{SegmentID: "img-second", GenerationID: "gen-img", Score: 0.8},
			}
			s.ranker.beforeRanking = func() { s.baseline.revokedSegment = tc.revoked }
			ctx := visibility.WithPrincipals(t.Context(), []string{"role:reader"})
			res, err := s.svc.Search(ctx, searchScope, retrieval.Request{QueryBlobID: "query-img", IncludeMedia: true, CorpusIDs: []string{"corpus"}, Limit: 1})
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"image:org/" + imageSpace + "/query-img", "hydrate", "recheck", "recheck"}
			if tc.signed {
				want = append(want, "sign:derivatives/thumb-img")
				if len(res.Hits) != 1 || res.Hits[0].Media.ThumbnailURL == "" {
					t.Fatalf("expected one signed hit, got %+v", res.Hits)
				}
			} else if cap(res.Hits) != 0 {
				t.Fatalf("a revoked input must release the ranking, got %d hits with capacity %d", len(res.Hits), cap(res.Hits))
			}
			if got := s.events.list(); !slices.Equal(got, want) {
				t.Fatalf("events = %v, want %v", got, want)
			}
		})
	}
	// The unrestricted path lacks a post-rank fence and must check before signing.
	s := newImageSearch(">=0.23.0 <0.24.0", true)
	s.ranker.beforeRanking = func() { s.baseline.revokedSegment = "img-seg" }
	res, err := s.svc.Search(t.Context(), searchScope, retrieval.Request{QueryBlobID: "query-img", IncludeMedia: true, CorpusIDs: []string{"corpus"}, Limit: 5})
	if err != nil || cap(res.Hits) != 0 || slices.Contains(s.events.list(), "sign:derivatives/thumb-img") {
		t.Fatalf("withdrawn hit: want no retained hits or signature, capacity=%d events=%v error=%v", cap(res.Hits), s.events.list(), err)
	}
}

// Image queries the engine cannot answer are refused before any vector is
// encoded, with the public code that names why.
func TestImageQueryRefusals(t *testing.T) {
	for _, tc := range []struct {
		name         string
		apiRange     string
		imageQueries bool
		q            retrieval.Request
		want         error
	}{
		{"unknown blob", ">=0.23.0 <0.24.0", true, retrieval.Request{QueryBlobID: "missing"}, publicerr.UnverifiedBlob},
		{"not an image", ">=0.23.0 <0.24.0", true, retrieval.Request{QueryBlobID: "query-pdf"}, publicerr.InvalidQuery},
		{"ranker before 0.23", ">=0.20.0 <0.21.0", true, retrieval.Request{QueryBlobID: "query-img"}, retrieval.ErrUnsupported},
		{"no image query space", ">=0.23.0 <0.24.0", false, retrieval.Request{QueryBlobID: "query-img"}, retrieval.ErrUnsupported},
		{"lexical", ">=0.23.0 <0.24.0", true, retrieval.Request{QueryBlobID: "query-img", Mode: "lexical"}, retrieval.ErrUnsupported},
		{"text and image", ">=0.23.0 <0.24.0", true, retrieval.Request{Query: "harbour", QueryBlobID: "query-img"}, retrieval.ErrUnsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newImageSearch(tc.apiRange, tc.imageQueries)
			tc.q.CorpusIDs, tc.q.Limit = []string{"corpus"}, 5
			_, err := s.svc.Search(context.Background(), searchScope, tc.q)
			if !errors.Is(err, tc.want) {
				t.Fatalf("Search = %v, want %v", err, tc.want)
			}
			if got := s.events.list(); slices.ContainsFunc(got, func(e string) bool { return len(e) > 6 && e[:6] == "image:" }) {
				t.Fatalf("events = %v: a refused query was encoded", got)
			}
		})
	}
	// An encoder refusing the Blob after the early check maps the same way.
	s := newImageSearch(">=0.23.0 <0.24.0", true)
	s.encoder.err = content.ErrUnverifiedBlob
	if _, err := s.svc.Search(context.Background(), searchScope, retrieval.Request{QueryBlobID: "query-img", CorpusIDs: []string{"corpus"}, Limit: 5}); !errors.Is(err, publicerr.UnverifiedBlob) {
		t.Fatalf("Search with a refusing encoder = %v, want unverified_blob", err)
	}
}

// An image query ranks only in served spaces: an evaluation image space is
// neither offered to the ranker nor rankable when it names it anyway.
func TestImageQueryNeverRanksInEvaluationSpaces(t *testing.T) {
	s := newImageSearch(">=0.23.0 <0.24.0", true)
	if _, err := s.svc.Search(context.Background(), searchScope, retrieval.Request{QueryBlobID: "query-img", CorpusIDs: []string{"corpus"}, Limit: 5}); err != nil {
		t.Fatalf("Search: %v", err)
	}
	if slices.Contains(s.ranker.offered, imageEvaluationSpace) || !slices.Contains(s.ranker.offered, imageSpace) {
		t.Fatalf("offered spaces %v, want the served image space only", s.ranker.offered)
	}
	s = newImageSearch(">=0.23.0 <0.24.0", true)
	s.ranker.space = imageEvaluationSpace
	if _, err := s.svc.Search(context.Background(), searchScope, retrieval.Request{QueryBlobID: "query-img", CorpusIDs: []string{"corpus"}, Limit: 5}); !errors.Is(err, retrieval.ErrPluginInvalid) {
		t.Fatalf("ranking in an evaluation space = %v, want a refused plugin answer", err)
	}
	if got := s.events.list(); slices.Contains(got, "image:org/"+imageEvaluationSpace+"/query-img") {
		t.Fatalf("events = %v: the evaluation space encoded the query", got)
	}
}

type gatedQueryBlobs struct {
	content.BlobSource
	started chan struct{}
	release chan struct{}
}

func (b gatedQueryBlobs) VerifiedBlob(ctx context.Context, org, id string) (content.VerifiedBlob, error) {
	close(b.started)
	<-b.release
	return b.BlobSource.VerifiedBlob(ctx, org, id)
}

func TestImageQueryVerificationOverlapsBatchRouting(t *testing.T) {
	for _, tc := range []struct {
		name, blobID string
		routeErr     error
	}{
		{"authorized", "query-img", nil},
		{"archived wins over invalid blob", "missing", corpus.ErrArchived},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newImageSearch(">=0.23.0 <0.24.0", true)
				base := s.svc.Routing
				routeStarted, blobStarted, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
				s.svc.Routing = searchRoutingBatch{Routing: base, read: func(ctx context.Context, scope corpus.Scope, ids []string) ([]content.Generation, []error, error) {
					close(routeStarted)
					<-release
					if tc.routeErr != nil {
						return nil, nil, tc.routeErr
					}
					g, err := base.Generation(ctx, scope.Organization, ids[0])
					return []content.Generation{g}, []error{err}, nil
				}}
				s.svc.QueryBlobs = gatedQueryBlobs{s.svc.QueryBlobs, blobStarted, release}
				done := make(chan error, 1)
				go func() {
					_, err := s.svc.Search(t.Context(), searchScope, retrieval.Request{QueryBlobID: tc.blobID, CorpusIDs: []string{"corpus"}, Limit: 5})
					done <- err
				}()
				synctest.Wait()
				for _, started := range []chan struct{}{routeStarted, blobStarted} {
					select {
					case <-started:
					default:
						t.Error("routing and Blob verification did not overlap")
					}
				}
				close(release)
				if err := <-done; err != tc.routeErr {
					t.Fatalf("Search returned %v, want %v", err, tc.routeErr)
				}
			})
		})
	}
}
