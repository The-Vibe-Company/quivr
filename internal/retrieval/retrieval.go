// Package retrieval owns projection routing, candidate retrieval and canonical hydration.
package retrieval

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/processing"
	"github.com/The-Vibe-Company/quivr/internal/publicerr"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

// ProfileVersion identifies the projection recipe every generation is built
// with; a routed generation of another recipe cannot be searched. This persisted
// index identifier stays stable across search-profile renames.
const ProfileVersion = "balanced.e5-token-windows.v1"

// DefaultProfile answers a search that names no profile. Every retrieval
// plugin declares it beside its own.
const DefaultProfile = plugins.DefaultProfile

// Degradation reasons reported in Result.Degraded and the HTTP contract.
const (
	DegradationVectorsUnavailable     = "vectors_unavailable"
	DegradationRerankerBudgetExceeded = "reranker_budget_exceeded"
	DegradationRerankerUnavailable    = "reranker_unavailable"
)

// DefaultMinRerankBudget is the minimum remaining deadline budget required to
// invoke external deep reranking before degrading gracefully to default results.
const DefaultMinRerankBudget = 250 * time.Millisecond

// MaxLimit is the largest page a search may request.
const MaxLimit = 50

// CandidateLimit is the fewest projected objects a candidate request fetches.
// An enriched segment has a lexical object and an enriched object, and briefly
// a second enriched object while its embedding is replaced: never more than
// three. Three times MaxLimit objects therefore hold MaxLimit distinct
// segments when that many match, so deduplication cannot shrink a page.
const CandidateLimit = 3 * MaxLimit

var ErrUnsupported = publicerr.UnsupportedSearch

// ErrQueryTooLong reports a query over the length the profile or the owner of
// the searched vector space accepts. It carries a publicerr detail naming the
// limit, which the API returns as the message.
var ErrQueryTooLong = publicerr.QueryTooLong

// ErrUnsupportedProfile reports a profile the pinned retrieval plugin does
// not declare.
var ErrUnsupportedProfile = publicerr.UnsupportedProfile
var ErrUnavailable = publicerr.SearchUnavailable

// ErrModelUnavailable reports a query encoder that could not answer.
var ErrModelUnavailable = publicerr.ModelUnavailable

// ErrMetadataFilterUnavailable requires rebuilding a generation that predates
// typed metadata projection.
var ErrMetadataFilterUnavailable = publicerr.MetadataFilterUnavailable

// ErrModalityFilterUnavailable reports a modality filter on a Corpus whose
// routed generation predates projected modalities; a rebuild enables it.
var ErrModalityFilterUnavailable = publicerr.ModalityFilterUnavailable

// validModalities reports whether every modality of a filter is a known one,
// named once.
func validModalities(modalities []string) bool {
	seen := make(map[string]bool, len(modalities))
	for _, m := range modalities {
		if m == "" || !content.ValidModality(m) || seen[m] {
			return false
		}
		seen[m] = true
	}
	return true
}

// ErrSourceFilterUnavailable reports a source filter on a Corpus whose routed
// generation predates projected Source Namespaces; a rebuild enables it.
var ErrSourceFilterUnavailable = publicerr.SourceFilterUnavailable

// ErrRouteChanged reports that routing moved to a generation of other spaces
// while vectors were derived for the prior one; the caller retries.
var ErrRouteChanged = errors.New("projection route changed")

// MaxQueryCodepoints bounds a query and every query text a retrieval plugin
// asks candidates for.
const MaxQueryCodepoints = 8192

// MaxSourceNamespaces bounds the Source Namespaces one search may filter on.
const MaxSourceNamespaces = 50

// ErrProjectionMissing reports that a segment has no projected object in the
// generation, so an embedding cannot be attached to it.
var ErrProjectionMissing = errors.New("projection missing")

// Request is a search, and each candidate request's projection query.
type Request struct {
	Query string
	// QueryBlobID, instead of Query, searches by an image: a verified Blob of
	// the Organization with an image media type, encoded as an image query by
	// the owner of each served space that declares the image query modality.
	QueryBlobID string
	// IncludeMedia asks for a short-lived signed thumbnail URL on hits whose
	// Version has a thumbnail, minted only after the hits' final recheck.
	IncludeMedia bool
	// IncludeLead requests the opening passage alongside a projected hit.
	IncludeLead bool
	CorpusIDs   []string
	// EvaluationPlugin selects one ingestion plugin's projected vectors and
	// anchors for an evaluation query. An empty value follows the generation's
	// normal served routing.
	EvaluationPlugin string
	// SourceNamespaces, when set, keeps only Records from these Source
	// Namespaces. The projection applies it before ranking.
	SourceNamespaces []string
	// Modalities, when set, keeps only segments of these modalities ("text",
	// "image", "video", "audio") and items with at least one of them. The
	// projection applies it before ranking; a generation that predates
	// projected modalities refuses it until rebuilt.
	Modalities []string
	// RegionLabels, when set, keeps only segments whose image region label
	// is one of these. An empty string selects segments without a label.
	// ExcludeRegionLabels drops segments whose label is one
	// of those and keeps segments without a label, including objects
	// projected before region labels were (Plugin API 0.24). The projection
	// applies both before ranking, so a visual leg can skip localized crops
	// without starving its candidate pool.
	RegionLabels, ExcludeRegionLabels []string
	// KeywordMatch, when set, tightens how a keyword (BM25) query combines
	// its tokens for this request only; nil keeps the engine's OR default.
	KeywordMatch          *KeywordMatch
	Metadata              []corpus.MetadataFilter
	RecordIDs, VersionIDs []string
	GroupBy               string
	Mode, Profile         string
	Limit                 int
	Vector                []float32
	// Pending replaces Vector for a projection that accepts one: the vector
	// resolves while the search starts. It is never serialized.
	Pending *PendingVector `json:"-"`
	// Space names the vector space a projection query ranks in; empty is the
	// routed generations' served space.
	Space string
	// K bounds the projection's objects; 0 means CandidateLimit.
	K int
	// Field is the keyword field: FieldSource (title and body, the default)
	// or FieldLexical (an ingestion plugin's lexical text).
	Field string
	// Hybrid overrides the hybrid weight and fusion; nil keeps alpha 0.5 and
	// relative score fusion.
	Hybrid *HybridOptions
	// RankAcrossRoutes preserves per-corpus ranks when another projection
	// query supplies lexical candidates for routes without this vector.
	RankAcrossRoutes bool
}

// Keyword fields and hybrid fusions a projection query may use.
const (
	FieldSource         = plugins.FieldSource
	FieldLexical        = plugins.FieldLexical
	FusionRelativeScore = plugins.FusionRelativeScore
	FusionRanked        = plugins.FusionRanked
)

// KeywordMatch is an opt-in BM25 token operator. Operator is
// KeywordOperatorAnd (every token must match) or KeywordOperatorOr with
// MinimumOrTokensMatch > 0 (at least that many tokens must match, a soft
// AND). The index applies the minimum per keyword property, so it is opt-in
// per request rather than a global default.
type KeywordMatch struct {
	Operator             string
	MinimumOrTokensMatch int
}

// Keyword operators a KeywordMatch may name.
const (
	KeywordOperatorOr  = "or"
	KeywordOperatorAnd = "and"
)

// HybridOptions weight and fuse the two sides of a hybrid query.
type HybridOptions struct {
	Alpha  float64
	Fusion string
}

// Hit is one ranked, hydrated segment and the ranking plugin's explanation.
type Hit struct {
	content.Hydrated
	Explanation string
	Score       float64
}

type Result struct {
	Hits            []Hit
	ExcludedCorpora []corpus.CorpusExclusion
	Degraded        []Degradation
	// Profile is the resolved profile name.
	Profile string
	// ProfileVersion identifies what ranked: the retrieval plugin, its
	// version and the profile.
	ProfileVersion string
	// Usage is what the search spent.
	Usage *Usage
}

// Degradation identifies the Corpora whose hybrid search used only keywords.
type Degradation struct {
	Reason    string
	CorpusIDs []string
}

// Route pairs a Corpus with the logical generation PostgreSQL currently routes it to.
type Route struct {
	CorpusID   string
	Generation content.Generation
}

// Routing resolves canonical per-Corpus generation routing. It never consults
// physical engine aliases.
type Routing interface {
	Authorize(context.Context, corpus.Scope, []string) error
	Generation(ctx context.Context, org, corpusID string) (content.Generation, error)
}

// BatchRouting authorizes the entire request and returns generations and
// generation errors in Corpus request order, from one snapshot.
type BatchRouting interface {
	AuthorizeAndRoute(context.Context, corpus.Scope, []string) ([]content.Generation, []error, error)
}

type Projection interface {
	content.ProjectionWriter
	Search(context.Context, []Route, corpus.Scope, Request) ([]content.Candidate, error)
}

// LexicalProjection is an optional Projection capability that updates only
// Segment.LexicalText on projected objects without modifying vectors or
// re-chunking the document.
type LexicalProjection interface {
	UpdateLexicalText(ctx context.Context, g content.Generation, org, corpusID string, updates []content.SegmentLexicalUpdate) error
}

// RouteRankFusion is implemented by projections with independent corpus indexes.
type RouteRankFusion interface {
	UsesRouteRankFusion([]Route) bool
}

type QueryEmbedder interface {
	Embed(context.Context, string) ([]float32, error)
	Space() content.VectorSpace
}

// QueryEncoder encodes queries into the vector spaces a pinned ingestion
// plugin owns, so a query vector comes from the model that made the document
// vectors. A refusal of the query itself is content.ErrInvalid.
type QueryEncoder interface {
	Owns(space string) bool
	EncodeQuery(ctx context.Context, org, space, query string) ([]float32, error)
	// EncodeImageQuery encodes a verified image Blob of the Organization as
	// an image query. An unknown or unverified Blob is
	// content.ErrUnverifiedBlob; a space or Blob that cannot make an image
	// query is content.ErrInvalid.
	EncodeImageQuery(ctx context.Context, org, space, blobID string) ([]float32, error)
}

// TargetedQueryEncoder is a QueryEncoder that can encode a text query for a
// candidate request filtered on segment modalities: targets, sorted and
// unique, are the modalities the vector will rank (Plugin API 0.24). An
// owner that cannot use them encodes the plain query. A search falls back to
// EncodeQuery when the encoder does not implement it.
type TargetedQueryEncoder interface {
	EncodeTargetedQuery(ctx context.Context, org, space, query string, targets []string) ([]float32, error)
}

type Service struct {
	// Embedder encodes queries into the legacy E5 space that generations
	// built before the core.ingest plugin (THE-777) still serve, until their
	// Corpus is rebuilt.
	Embedder QueryEmbedder
	// Spaces encodes queries into plugin-owned spaces; nil when no ingestion
	// plugin is pinned.
	Spaces QueryEncoder
	// Ranker is the pinned retrieval plugin, normally core.retrieve: it
	// answers every search, from the candidates the engine serves it.
	Ranker Ranker
	// ProfilesRouter resolves deployment names to individual retrieval plugins.
	ProfilesRouter ProfileRouter
	// Registry describes the vector spaces a ranker may request.
	Registry SpaceRegistry
	// Coverage, when set, keeps the Registry's answers for a short time.
	Coverage *CoverageCache
	// QueryVectors is shared by searches using these encoders.
	QueryVectors *QueryVectorCache
	// MinRerankBudget is the minimum remaining deadline budget required to run
	// composing reranker profiles before degrading gracefully to default results.
	// Zero selects DefaultMinRerankBudget.
	MinRerankBudget time.Duration
	// DisableProfileFallback disables engine-level degradation to the deployment's
	// default profile when a composing profile exceeds its budget or fails.
	DisableProfileFallback bool
	Routing                Routing
	Projection             Projection
	Content                content.Service
	// Thumbnails signs the thumbnail URLs a search with IncludeMedia returns;
	// nil returns none.
	Thumbnails ThumbnailSigner
	// ThumbnailBytes reads thumbnail derivatives for a retrieval plugin that
	// asks for them (Plugin API 0.24 candidate thumbnails); nil attaches none.
	ThumbnailBytes ThumbnailReader
}

func (s Service) minRerankBudget() time.Duration {
	if s.MinRerankBudget > 0 {
		return s.MinRerankBudget
	}
	return DefaultMinRerankBudget
}

func (s Service) Index(ctx context.Context, org string, v content.Version, seg content.Segmentation) error {
	return s.IndexWithEmbeddings(ctx, org, v, seg, content.Generation{}, nil)
}

// IndexWithEmbeddings publishes the final search objects when baseline
// derivation already persisted their vectors. Canonical promotion and the
// subsequent enrichment commit retain their existing responsibilities.
func (s Service) IndexWithEmbeddings(ctx context.Context, org string, v content.Version, seg content.Segmentation, derivedFor content.Generation, data []content.EmbeddingData) error {
	r, g, err := processing.VersionRoute(ctx, org, v, s.Content, s.Routing)
	if err != nil {
		return err
	}
	v.RecordACL = r.ACL
	if len(data) > 0 && g.ID == derivedFor.ID && g.ItemKeywordsProjected && content.CheckCoverage(seg, g, data) == nil {
		docs := []DocumentProjection{{Namespace: r.Source.Namespace, Version: v, Segmentation: seg, Embeddings: data}}
		err = PublishDocuments(ctx, s.Projection, g, org, r.Source.CorpusID, docs)
	} else {
		err = s.Projection.Publish(ctx, g, org, r.Source.CorpusID, r.Source.Namespace, v, seg)
	}
	if err != nil {
		return err
	}
	return s.Content.Promote(ctx, org, seg, g)
}

// PrepareIndex writes the external keyword projection before the canonical
// publication transaction. Readers still require canonical eligibility.
func (s Service) PrepareIndex(ctx context.Context, org string, v content.Version, seg content.Segmentation) (content.Generation, error) {
	r, g, err := processing.VersionRoute(ctx, org, v, s.Content, s.Routing)
	if err != nil {
		return g, err
	}
	return g, s.PrepareIndexRouted(ctx, org, v, seg, r, g)
}

// PrepareIndexRouted uses the canonical Record and generation resolved while
// selecting the ingestion owner. Canonical publication rechecks the route.
func (s Service) PrepareIndexRouted(ctx context.Context, org string, v content.Version, seg content.Segmentation, r content.Record, g content.Generation) error {
	v.RecordACL = r.ACL
	return s.Projection.Publish(ctx, g, org, r.Source.CorpusID, r.Source.Namespace, v, seg)
}

func (s Service) authorizeAndRoute(ctx context.Context, scope corpus.Scope, q Request) (generations []content.Generation, errs []error, queryBlob content.VerifiedBlob, authorized bool, err error) {
	readQueryBlob := func(ctx context.Context) error {
		if q.QueryBlobID == "" {
			return nil
		}
		var err error
		queryBlob, err = s.verifyQueryBlob(ctx, scope.Organization, q.QueryBlobID)
		return err
	}
	if batch, ok := s.Routing.(BatchRouting); ok {
		route := func(ctx context.Context) error {
			var routeErr error
			generations, errs, routeErr = batch.AuthorizeAndRoute(ctx, scope, q.CorpusIDs)
			switch {
			case errors.Is(routeErr, corpus.ErrForbidden), errors.Is(routeErr, corpus.ErrArchived):
				return routeErr
			case routeErr != nil:
				return unavailable(routeErr)
			case len(generations) != len(q.CorpusIDs) || len(errs) != len(q.CorpusIDs):
				return ErrUnavailable
			}
			authorized = true
			return nil
		}
		if q.QueryBlobID == "" {
			err = guard(ctx, "routing.batch", func() error { return route(ctx) })
			return
		}
		// Verification reads an Organization-scoped descriptor. Authorization
		// still decides whether the descriptor or its error can be used.
		blobErrs, routeErr := readEachBeside(ctx, "routing.batch", route, 1, "routing.query_blob", func(ctx context.Context, _ int) error {
			return readQueryBlob(ctx)
		})
		err = routeErr
		if err == nil {
			err = blobErrs[0]
		}
		return
	}
	// Keep authorization and the query Blob ahead of route errors. Stores
	// with separate reads can overlap them while preserving request order.
	generations = make([]content.Generation, len(q.CorpusIDs))
	errs, err = readEachBeside(ctx, "routing.authorize", func(ctx context.Context) error {
		if err := s.Routing.Authorize(ctx, scope, q.CorpusIDs); err != nil {
			return err
		}
		authorized = true
		return readQueryBlob(ctx)
	}, len(q.CorpusIDs), "routing.generation", func(ctx context.Context, i int) (err error) {
		generations[i], err = s.Routing.Generation(ctx, scope.Organization, q.CorpusIDs[i])
		return err
	})
	return
}

// Search validates and authorizes a search, routes each Corpus to its
// generation, and lets the pinned retrieval plugin rank it from the
// candidates the engine serves (rank).
func (s Service) Search(ctx context.Context, scope corpus.Scope, q Request) (Result, error) {
	out := Result{Hits: []Hit{}}
	if err := scope.Require(corpus.ActionRetrievalSearch); err != nil {
		return out, err
	}
	if s.Ranker == nil && s.ProfilesRouter == nil {
		// The api refuses to start without a retrieval plugin.
		return out, ErrUnavailable
	}
	if q.Mode == "" {
		q.Mode = "hybrid"
	}
	if q.Profile == "" {
		q.Profile = DefaultProfile
	}
	if q.Limit == 0 {
		q.Limit = 10
	}
	if router, ok := s.ProfilesRouter.(SnapshotRouter); ok {
		s.ProfilesRouter = router.Snapshot()
	}
	ranker, local, supported := s.resolveProfile(q.Profile)
	if !supported {
		return out, ErrUnsupportedProfile
	}
	out.Profile = q.Profile
	// Hold the concrete plugin for the entire search, including its budgets.
	s.Ranker, q.Profile = ranker, local
	parentCtx := ctx
	// The whole search, authorization and routing included, runs under the
	// profile's hard bound.
	ctx, cancel := context.WithTimeout(ctx, s.Ranker.Manifest().Contributions.Retrieval.Profiles[q.Profile].Deadline())
	defer cancel()
	if (q.Mode != "lexical" && q.Mode != "semantic" && q.Mode != "hybrid") || q.Limit < 1 || q.Limit > MaxLimit || len(q.CorpusIDs) == 0 || len(q.CorpusIDs) > 16 {
		return out, ErrUnsupported
	}
	if (q.EvaluationPlugin == "") != (q.Space == "") {
		return out, ErrUnsupported
	}
	seen := map[string]bool{}
	for _, id := range q.CorpusIDs {
		if id == "" || seen[id] {
			return out, ErrUnsupported
		}
		seen[id] = true
		if !scope.Contains(id) {
			return out, corpus.ErrForbidden
		}
	}
	if len(q.SourceNamespaces) > MaxSourceNamespaces {
		return out, ErrUnsupported
	}
	namespaces := map[string]bool{}
	for _, ns := range q.SourceNamespaces {
		if ns == "" || namespaces[ns] {
			return out, ErrUnsupported
		}
		namespaces[ns] = true
	}
	if !validModalities(q.Modalities) {
		return out, ErrUnsupported
	}
	// An image query replaces the text query and needs vectors.
	if q.QueryBlobID != "" && (q.Query != "" || q.Mode == "lexical" || utf8.RuneCountInString(q.QueryBlobID) > MaxQueryBlobIDLength) {
		return out, ErrUnsupported
	}
	for _, ids := range [][]string{q.RecordIDs, q.VersionIDs} {
		if ids != nil && len(ids) == 0 || len(ids) > 50 {
			return out, publicerr.InvalidQuery
		}
		seen := map[string]bool{}
		for _, id := range ids {
			if id == "" || utf8.RuneCountInString(id) > 200 || seen[id] {
				return out, publicerr.InvalidQuery
			}
			seen[id] = true
		}
	}
	if err := corpus.ValidateFilters(q.Metadata); err != nil {
		return out, err
	}
	started := time.Now()
	generations, errs, queryBlob, authorized, leadErr := s.authorizeAndRoute(ctx, scope, q)
	if leadErr != nil {
		if !authorized {
			elapsed := time.Since(started)
			out.Usage = &Usage{Elapsed: elapsed, Phases: Phases{Routing: elapsed}}
		}
		return out, leadErr
	}
	routes := make([]Route, 0, len(q.CorpusIDs))
	served := ""
	for i, id := range q.CorpusIDs {
		g, err := generations[i], errs[i]
		if err != nil {
			elapsed := time.Since(started)
			out.Usage = &Usage{Elapsed: elapsed, Phases: Phases{Routing: elapsed}}
			return out, unavailable(err)
		}
		if g.ProfileVersion != ProfileVersion {
			return out, ErrUnsupported
		}
		if len(q.RecordIDs) > 0 && !g.ItemKeywordsProjected {
			return out, ErrMetadataFilterUnavailable
		}
		if len(q.Metadata) > 0 {
			_, missing, resolveErr := corpus.ResolveFilters(q.Metadata, g.Fields)
			if resolveErr != nil {
				return out, resolveErr
			}
			if len(missing) > 0 {
				out.ExcludedCorpora = append(out.ExcludedCorpora, corpus.CorpusExclusion{CorpusID: id, Fields: missing})
				continue
			}
			if !g.MetadataProjected {
				return out, publicerr.MetadataFilterUnavailable
			}
		}
		// Objects of an older generation carry no Source Namespace, so a
		// filter would silently drop them: refuse instead.
		if len(q.SourceNamespaces) > 0 && !g.SourceNamespaceProjected {
			return out, ErrSourceFilterUnavailable
		}
		// Likewise objects of a generation before modalities carry none.
		if len(q.Modalities) > 0 && !g.ModalityProjected {
			return out, ErrModalityFilterUnavailable
		}
		// One query ranks every Corpus in one space.
		if q.Mode == "semantic" && q.EvaluationPlugin == "" && served != "" && g.SpaceID != served {
			return out, ErrUnsupported
		}
		served = g.SpaceID
		routes = append(routes, Route{CorpusID: id, Generation: g})
	}
	q.CorpusIDs = nil
	for _, route := range routes {
		q.CorpusIDs = append(q.CorpusIDs, route.CorpusID)
	}
	if len(routes) == 0 {
		if _, err := normalizeQuery(q.Query); err != nil && q.QueryBlobID == "" {
			return out, ErrUnsupported
		}
		m := s.Ranker.Manifest()
		out.ProfileVersion = "plugin:" + m.ID + "@" + m.Version + "/" + q.Profile
		elapsed := time.Since(started)
		out.Usage = &Usage{Elapsed: elapsed, Phases: Phases{Routing: elapsed}, OverObjective: elapsed > m.Contributions.Retrieval.Profiles[q.Profile].Objective()}
		return out, nil
	}
	if q.QueryBlobID != "" {
		proof := verifiedQueryBlob{org: scope.Organization, id: q.QueryBlobID, blob: queryBlob}
		ctx = context.WithValue(ctx, verifiedQueryBlobKey{}, proof)
		parentCtx = context.WithValue(parentCtx, verifiedQueryBlobKey{}, proof)
	}
	chain := &searchChain{}
	if _, enforced := visibility.Principals(ctx); enforced {
		chain.visibleCandidates = make(map[content.Candidate]struct{})
	}
	out, err := s.rank(ctx, parentCtx, scope, q, routes, out, started, chain)
	var checked checkedCandidates
	if err == nil && len(out.Hits) > 0 && len(chain.visibleCandidates) > 0 {
		// A saved fallback may finish at the profile deadline. Keep this
		// last authorization read bounded by the live request context.
		check, stop := context.WithTimeout(parentCtx, 250*time.Millisecond)
		defer stop()
		scope.Corpora = q.CorpusIDs
		if checked, err = s.recheckResult(check, scope, chain.visibleCandidates, &out); err != nil {
			return Result{}, ErrUnavailable
		}
	}
	if err == nil && q.IncludeMedia && len(out.Hits) > 0 {
		// Keep signing adjacent to the final visibility fence.
		check, stop := context.WithTimeout(parentCtx, 250*time.Millisecond)
		defer stop()
		scope.Corpora = q.CorpusIDs
		if err = s.mintThumbnails(check, scope, q, &out, checked); err != nil {
			return Result{}, ErrUnavailable
		}
	}
	return out, err
}

// normalizeQuery prepares a query: valid text of at most MaxQueryCodepoints,
// line breaks as LF, trimmed, not empty. The space's owner applies its own
// template and length limits.
func normalizeQuery(q string) (string, error) {
	if !content.ValidText(q) || utf8.RuneCountInString(q) > MaxQueryCodepoints {
		return "", content.ErrInvalid
	}
	q = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(q, "\r\n", "\n"), "\r", "\n"))
	if q == "" {
		return "", content.ErrInvalid
	}
	return q, nil
}

// IndexEmbeddings attaches a Version's vectors to its routed generation. A
// Version that is no longer current and eligible has nothing to serve, so its
// enrichment ends here instead of retrying against objects a rebuild never
// projected.
func (s Service) IndexEmbeddings(ctx context.Context, org string, v content.Version, seg content.Segmentation, data []content.EmbeddingData) error {
	return s.IndexEmbeddingsWithLexical(ctx, org, v, seg, data, nil)
}

// IndexEmbeddingsWithLexical attaches a Version's vectors and, when lexical is
// non-empty, updates only Segment.LexicalText on the projected objects without
// recreating vectors or re-chunking before committing enrichment.
func (s Service) IndexEmbeddingsWithLexical(ctx context.Context, org string, v content.Version, seg content.Segmentation, data []content.EmbeddingData, lexical []content.SegmentLexicalUpdate) error {
	eligible, err := s.Content.EnrichmentEligible(ctx, org, v.ID)
	if err != nil {
		return err
	}
	if !eligible {
		return s.Content.EnrichmentProgress(ctx, org, v.ID, "idle", "")
	}
	r, g, err := processing.VersionRoute(ctx, org, v, s.Content, s.Routing)
	if err != nil {
		return err
	}
	if content.CheckCoverage(seg, g, data) != nil {
		// Derived for a generation of other spaces: routing moved meanwhile.
		return ErrRouteChanged
	}
	publish, err := s.Content.ReconcileServingEnrichment(ctx, org, seg, g)
	if err != nil || !publish {
		return err
	}
	if err = s.Projection.PublishEmbeddings(ctx, g, org, data); err != nil {
		if errors.Is(err, ErrProjectionMissing) {
			// Withdrawn or superseded since the check above: end, else retry.
			if eligible, recheck := s.Content.EnrichmentEligible(ctx, org, v.ID); recheck == nil && !eligible {
				return s.Content.EnrichmentProgress(ctx, org, v.ID, "idle", "")
			}
		}
		return err
	}
	if len(lexical) > 0 {
		updater, ok := s.Projection.(LexicalProjection)
		if !ok {
			return errors.New("projection does not support lexical text updates")
		}
		if err = updater.UpdateLexicalText(ctx, g, org, r.Source.CorpusID, lexical); err != nil {
			if errors.Is(err, ErrProjectionMissing) {
				if eligible, recheck := s.Content.EnrichmentEligible(ctx, org, v.ID); recheck == nil && !eligible {
					return s.Content.EnrichmentProgress(ctx, org, v.ID, "idle", "")
				}
			}
			return err
		}
	}
	return s.Content.CommitEnrichment(ctx, org, seg, g, data)
}
