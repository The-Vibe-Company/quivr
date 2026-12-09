package pluginhttp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/normalization"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/plugins/call"
	"github.com/The-Vibe-Company/quivr/internal/plugins/devhost"
	"github.com/The-Vibe-Company/quivr/internal/plugins/registry"
	"github.com/The-Vibe-Company/quivr/internal/processing"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

// BatchBlobSource optionally resolves verified Blobs in one lookup. A missing
// entry means that the requested Blob does not belong to the Organization or
// has not been verified.
type BatchBlobSource interface {
	VerifiedBlobs(ctx context.Context, org string, ids []string) (map[string]content.VerifiedBlob, error)
}

// Ingestor is the pinned plugin's ingestion Contribution as the engine calls
// it: segment_and_embed for the worker, embed_query for search. Every answer
// is judged with the Contract Runner's checks before anything is stored.
type Ingestor struct {
	Pin *plugins.Pin
	// Live supplies the current serving build for execution-equivalent updates.
	// The descriptor and work binding remain those of Pin.
	Live *plugins.Live
	// BlobSource and Signer resolve and presign verified Blob Parts for
	// multimodal ingestion plugins (Plugin API 0.20).
	BlobSource content.BlobSource
	Signer     normalization.Signer
	// Media supplies published Blob Part sizes and renditions to plugins
	// that speak Plugin API 0.23 (multimodal_query); nil sends originals.
	Media content.IngestionMediaReader
}

func (i Ingestor) indexesImage() bool {
	in := i.contribution()
	if in == nil {
		return false
	}
	for _, space := range in.Spaces {
		if slices.Contains(space.Indexes, "image") {
			return true
		}
	}
	return false
}

func (i Ingestor) serving() Ingestor {
	if i.Live != nil {
		for _, next := range i.Live.Set().Pins() {
			if next.Manifest.ID == i.Pin.Manifest.ID {
				i.Pin = registry.IngestionReplacement(i.Pin, next)
				break
			}
		}
	}
	return i
}

var (
	_ processing.IngestionPlugin = Ingestor{}
	_ processing.Pinned          = Ingestor{}
	_ retrieval.QueryEncoder     = Ingestor{}
)

// Bind records the selected owner even when stored artifacts avoid a call.
func (i Ingestor) Bind(ctx context.Context) error { return plugins.BindIngestion(ctx, i.Pin) }

func (i Ingestor) contribution() *plugins.Ingestion { return i.Pin.Manifest.Contributions.Ingestion }

// Descriptor captures the metadata of this installed ingestion owner.
func (i Ingestor) Descriptor() processing.IngestionDescriptor {
	// Model and segment settings can change without a plugin version change.
	// Keep both derivations immutable and reusable across projection generations;
	// endpoints, registration ids and enabled roles do not affect the output.
	recipe := registry.IngestionRecipe(i.Pin)
	provenance := registry.IngestionProvenance(i.Pin)
	d := processing.IngestionDescriptor{PluginID: i.Pin.Manifest.ID, PluginVersion: i.Pin.Manifest.Version,
		RegistrationID: i.Pin.Registration, Configuration: i.Pin.Configuration, InputPrices: map[string]*float64{},
		Recipe: recipe, Producer: recipe, Provenance: provenance,
		SegmentsOnly: i.Pin.Speaks(plugins.FeatureSegmentsOnly), VectorSpaces: map[string]content.VectorSpace{}}
	for _, space := range i.Pin.EnabledSpaces() {
		d.Spaces = append(d.Spaces, space.Key)
	}
	if in := i.contribution(); in != nil {
		d.Paged = in.Paging && i.Pin.Speaks(plugins.FeatureIngestionPages)
		d.Images = i.Pin.Speaks(plugins.FeatureMultimodalIngestion) && i.indexesImage()
		d.MaxResponseBytes = plugins.IngestionMaxResponseBytes(&i.Pin.Manifest)
		for id, space := range in.Spaces {
			key := plugins.SpaceKey(id, space.Version)
			var price *float64
			if space.InputPrice != nil {
				usd := space.InputPrice.USDPerMillionTokens
				price = &usd
			}
			d.InputPrices[key] = price
			d.VectorSpaces[key] = content.VectorSpace{ID: key, Manifest: plugins.SpaceManifest(i.Pin.Manifest.ID, id, space), Dimensions: space.Dimensions}
		}
	}
	return d
}

// declared returns the declared space id of a space key.
func (i Ingestor) declared(key string) (string, plugins.VectorSpace, bool) {
	for id, space := range i.contribution().Spaces {
		if plugins.SpaceKey(id, space.Version) == key {
			return id, space, true
		}
	}
	return "", plugins.VectorSpace{}, false
}

// Owns supplies the query encoder's declared-space lookup.
func (i Ingestor) Owns(key string) bool {
	_, _, ok := i.declared(key)
	return ok
}

// ResolveQueryEncoder identifies the same serving pin that will encode a
// cache miss, including its effective settings after a serving replacement.
func (i Ingestor) ResolveQueryEncoder(_ context.Context, space string) (retrieval.QueryEncoder, string, error) {
	i = i.serving()
	if !i.Owns(space) {
		return nil, "", nil
	}
	i.Live = nil
	p := i.Pin
	// An owner that cannot receive target modalities encodes a targeted query
	// as the plain one: the cache keeps a single vector for both.
	var encoder retrieval.QueryEncoder = i
	if !p.Manifest.SupportsQueryTargetModalities() {
		encoder = untargetedQueryEncoder{i}
	}
	return encoder, content.StableID("query_encoder", p.Registration, p.Generation(), p.Manifest.ID, p.Manifest.Version,
		p.ManifestDigest, p.Endpoint, string(p.Configuration)), nil
}

// untargetedQueryEncoder hides EncodeTargetedQuery from the query-vector cache.
type untargetedQueryEncoder struct{ retrieval.QueryEncoder }

// refused is content.ErrIngestionRefused for the reason message states, which
// a Version quarantined for it shows with the plugin's name and version.
func (i Ingestor) refused(format string, args ...any) error {
	reason := content.Diagnostic{Code: content.ErrIngestionRefused.Error(), Message: fmt.Sprintf(format, args...),
		Plugin: i.Pin.Manifest.ID, PluginVersion: i.Pin.Manifest.Version, Contribution: "ingestion"}
	return &content.Refusal{Reason: reason}
}

// SegmentAndEmbed asks the plugin for a Version's segments with a vector in
// each space key; with no key, for the segments alone. A plugin that is unavailable or answers a retryable error
// is retried by the caller; a terminal error or an answer the output checks
// refuse is content.ErrIngestionRefused.
func (i Ingestor) SegmentAndEmbed(ctx context.Context, org, corpusID string, v content.Version, keys []string) ([]processing.PluginSegment, error) {
	if err := plugins.BindIngestion(ctx, i.Pin); err != nil {
		return nil, err
	}
	i = i.serving()
	ids := make([]string, 0, len(keys))
	byID := map[string]string{}
	for _, key := range keys {
		id, _, ok := i.declared(key)
		if !ok {
			return nil, i.refused("space %s is not declared by %s@%s", key, i.Pin.Manifest.ID, i.Pin.Manifest.Version)
		}
		ids = append(ids, id)
		byID[id] = key
	}
	sort.Strings(ids)
	parts := []plugins.IngestionPart{}
	var blobParts []plugins.IngestionBlobPart
	multimodal := i.Pin.Speaks(plugins.FeatureMultimodalIngestion) && i.indexesImage()
	// A 0.23 plugin reads the upright preview (or thumbnail) when the
	// Version has one, and learns each Part's intrinsic size.
	renditions := multimodal && i.Media != nil && i.Pin.Speaks(plugins.FeatureMultimodalQuery)
	var media map[string]content.IngestionMedia
	signTTL := time.Duration(i.contribution().TimeoutMS)*time.Millisecond + time.Minute
	if signTTL < 2*time.Minute {
		signTTL = 2 * time.Minute
	}
	batchSource, batch := i.BlobSource.(BatchBlobSource)
	var verified map[string]content.VerifiedBlob
	var batchErr error
	if multimodal && batch && i.Signer != nil {
		var blobIDs []string
		for _, p := range v.Manifest.Parts {
			if p.Content.Kind == "blob" {
				blobIDs = append(blobIDs, p.Content.BlobID)
			}
		}
		if len(blobIDs) > 0 {
			verified, batchErr = batchSource.VerifiedBlobs(ctx, org, blobIDs)
		}
	}
	for _, p := range v.Manifest.Parts {
		switch p.Content.Kind {
		case "text":
			parts = append(parts, plugins.IngestionPart{Key: p.Key, Role: p.Role, Text: p.Content.Text})
		case "blob":
			if !multimodal {
				continue
			}
			if i.BlobSource == nil || i.Signer == nil {
				return nil, fmt.Errorf("%w: blob storage signer is not configured for multimodal ingestion", ErrUnavailable)
			}
			var blob content.VerifiedBlob
			var err error
			if batch {
				var ok bool
				blob, ok = verified[p.Content.BlobID]
				err = batchErr
				if err == nil && !ok {
					err = content.ErrUnverifiedBlob
				}
			} else {
				blob, err = i.BlobSource.VerifiedBlob(ctx, org, p.Content.BlobID)
			}
			if err != nil {
				if errors.Is(err, content.ErrUnverifiedBlob) {
					return nil, i.refused("Blob Part %q (%s) is not a verified Blob: %v", p.Key, p.Content.BlobID, err)
				}
				return nil, fmt.Errorf("%w: verify blob part %q: %v", ErrUnavailable, p.Key, err)
			}
			if renditions && media == nil {
				if media, err = i.Media.IngestionMedia(ctx, org, v.ID); err != nil {
					return nil, fmt.Errorf("%w: read blob part media: %v", ErrUnavailable, err)
				}
				if media == nil {
					media = map[string]content.IngestionMedia{}
				}
			}
			object, mediaType := blob.Blob, p.Content.MediaType
			if mediaType == "" {
				mediaType = blob.MediaType
			}
			facts := media[p.Key]
			if d := facts.Rendition; d != nil {
				object, mediaType = d.Blob, d.MediaType
			}
			signedURL, expiresAt, err := i.Signer.PresignGet(ctx, object.Key, signTTL)
			if err != nil {
				return nil, fmt.Errorf("%w: presign blob part %q: %v", ErrUnavailable, p.Key, err)
			}
			part := plugins.IngestionBlobPart{
				Key:       p.Key,
				Role:      p.Role,
				BlobID:    p.Content.BlobID,
				MediaType: mediaType,
				SizeBytes: object.Size,
				SHA256:    object.SHA256,
				Reference: plugins.NormalizerReference{
					Kind:      "signed_url",
					URL:       signedURL,
					ExpiresAt: expiresAt.UTC().Format(time.RFC3339),
				},
			}
			if facts.Width > 0 && facts.Height > 0 && facts.Width <= 65535 && facts.Height <= 65535 {
				part.Width, part.Height = facts.Width, facts.Height
			}
			blobParts = append(blobParts, part)
		}
	}
	switch {
	case len(parts) == 0 && len(blobParts) == 0:
		return nil, i.refused("the Version has no text Part to index")
	case len(parts) > 256:
		return nil, i.refused("the Version has %d text Parts; segment_and_embed takes at most 256", len(parts))
	case len(blobParts) > 256:
		return nil, i.refused("the Version has %d Blob Parts; segment_and_embed takes at most 256", len(blobParts))
	}

	request := plugins.SegmentAndEmbedRequest{InvocationID: plugins.InvocationID(), Contribution: "ingestion",
		OrganizationID: org, Configuration: i.Pin.Configuration, Version: plugins.IngestionVersion{CorpusID: corpusID, RecordID: v.RecordID, RecordVersionID: v.ID}, Parts: parts, BlobParts: blobParts, Spaces: ids}
	body, err := call.SegmentAndEmbedBody(i.Pin, request)
	if err != nil {
		return nil, err
	}
	view := plugins.IngestionRequestView{Parts: parts, BlobParts: blobParts, Spaces: ids}
	var answer plugins.IngestionAnswer
	started := time.Now()
	result, err := body.Invoke(ctx, func(_ context.Context, b []byte) []plugins.Issue {
		var issues []plugins.Issue
		answer, issues = plugins.CheckAndDecodeSegmentAndEmbed(b, view, &i.Pin.Manifest)
		return issues
	})
	observe(i.Pin, org, OpSegmentAndEmbed, started, result, err)
	if err != nil {
		if i.Descriptor().Paged && wholeResponseTooLarge(result) {
			return nil, errors.Join(i.refused("whole-item output exceeds a page work bound"), &plugins.PluginError{Code: "segmentation_limit"})
		}
		return nil, err
	}
	out := make([]processing.PluginSegment, len(answer.Segments))
	for n, s := range answer.Segments {
		vectors := make(map[string][]float32, len(s.Vectors))
		for id, vector := range s.Vectors {
			vectors[byID[id]] = vector
		}
		ranges := make([]content.SourceRange, len(s.SourceRanges))
		for k, r := range s.SourceRanges {
			ranges[k] = content.SourceRange{PartKey: r.PartKey, Start: r.Start, End: r.End}
		}
		var region *content.ImageRegion
		if s.Region != nil {
			region = &content.ImageRegion{
				CoordinateSystem: s.Region.CoordinateSystem,
				X:                s.Region.X,
				Y:                s.Region.Y,
				Width:            s.Region.Width,
				Height:           s.Region.Height,
				ImageWidth:       s.Region.ImageWidth,
				ImageHeight:      s.Region.ImageHeight,
				Label:            s.Region.Label,
			}
		}
		var temporal *content.TemporalAnchor
		if s.Temporal != nil {
			temporal = &content.TemporalAnchor{Unit: s.Temporal.Unit, StartMS: s.Temporal.StartMS, EndMS: s.Temporal.EndMS, FrameIndex: s.Temporal.FrameIndex, DerivativeVariant: s.Temporal.DerivativeVariant}
		}
		out[n] = processing.PluginSegment{SegmentInput: content.SegmentInput{PartKey: s.PartKey, Start: s.Start, End: s.End, LexicalText: s.LexicalText, Provenance: s.Provenance, SourceRanges: ranges, SourceSeparator: s.SourceSeparator, Region: region, Temporal: temporal, Modality: s.Modality}, Vectors: vectors}
	}
	return out, nil
}

// SDK error envelopes predate typed work-limit codes. Accept their size-only
// clauses exactly; a combined size/vector/offset failure remains invalid.
const sdkResponseLimitClause = `(?:[0-9]+ segments exceed max_segments [0-9]+|the response is [0-9]+ bytes; max_response_bytes is [0-9]+|the response exceeds max_(?:segments|response_bytes))`

var sdkResponseLimit = regexp.MustCompile(`^` + sdkResponseLimitClause + `(?:; ` + sdkResponseLimitClause + `)*$`)

func wholeResponseTooLarge(result *devhost.Result) bool {
	if result == nil || result.Error != nil && result.Error.Retryable {
		return false
	}
	sizeOnly := len(result.Issues) > 0
	for _, issue := range result.Issues {
		if issue.Code != plugins.CodeTooManySegments && issue.Code != plugins.CodeResponseTooLarge {
			return false
		}
	}
	return sizeOnly || result.Error != nil && (result.Error.Code == "response_too_large" || result.Error.Code == "invalid_response" && sdkResponseLimit.MatchString(result.Error.Message))
}

// Gone keeps live imports retrying through reachability outages, but preserves
// explicit stops and the budget for invocation deadlines or incompatible owners.
func (i Ingestor) Gone(ctx context.Context, cause error) (*content.Diagnostic, error) {
	if !errors.Is(cause, ErrUnavailable) && !errors.Is(cause, processing.ErrSpaceUnowned) {
		return nil, nil
	}
	if err := plugins.BindIngestion(ctx, i.Pin); err != nil {
		return nil, err
	}
	if errors.Is(cause, ErrUnavailable) && !errors.Is(cause, processing.ErrSpaceUnowned) && !errors.Is(cause, processing.ErrPluginDeadline) && !errors.Is(cause, errPageInterrupted) {
		return plugins.Unavailable(ctx, i.Pin, "ingestion")
	}
	return plugins.Unreachable(ctx, i.Pin, "ingestion")
}

// QueryTooLongCode is the error envelope code with which a plugin refuses a
// query over the length its space accepts; its message names the limit.
const QueryTooLongCode = "query_too_long"

// EncodeQuery asks the plugin that owns a space for a query's vector. A
// terminal refusal with code query_too_long is retrieval.ErrQueryTooLong
// detailed by the plugin's message, which names its limit; any other terminal
// refusal (the plugin cannot encode this query) is content.ErrInvalid;
// anything else is unavailability.
func (i Ingestor) EncodeQuery(ctx context.Context, org, key, text string) ([]float32, error) {
	i = i.serving()
	id, _, ok := i.declared(key)
	if !ok {
		return nil, fmt.Errorf("%w: space %s is not declared by the pinned ingestion plugin", ErrUnavailable, key)
	}
	return i.encode(ctx, org, id, plugins.EmbedQuery{Modality: plugins.QueryModalityText, Text: text})
}

// EncodeTargetedQuery is EncodeQuery for a text query that will rank only
// segments of targets (Plugin API 0.24, query_target_modalities). Only a
// manifest whose plugin_api range admits only 0.24 or later receives them,
// so the owner of a space shared by several modalities can encode a query
// for image segments differently; any other plugin gets the plain query.
func (i Ingestor) EncodeTargetedQuery(ctx context.Context, org, key, text string, targets []string) ([]float32, error) {
	i = i.serving()
	id, _, ok := i.declared(key)
	if !ok {
		return nil, fmt.Errorf("%w: space %s is not declared by the pinned ingestion plugin", ErrUnavailable, key)
	}
	query := plugins.EmbedQuery{Modality: plugins.QueryModalityText, Text: text}
	if len(targets) > 0 && i.Pin.Manifest.SupportsQueryTargetModalities() {
		query.TargetModalities = targets
	}
	return i.encode(ctx, org, id, query)
}

// EncodeImageQuery asks the plugin that owns a space for the vector of an
// image query: a verified image Blob of the Organization, passed by a
// short-lived signed reference (Plugin API 0.23, multimodal_query). Only a
// manifest whose plugin_api range admits only 0.23 or later and a space that
// declares the image query modality encode one; otherwise, or for a Blob that
// is not an image, it is content.ErrInvalid. An unknown or unverified Blob is
// content.ErrUnverifiedBlob. The plugin's answer maps as for EncodeQuery.
func (i Ingestor) EncodeImageQuery(ctx context.Context, org, key, blobID string) ([]float32, error) {
	i = i.serving()
	id, space, ok := i.declared(key)
	if !ok {
		return nil, fmt.Errorf("%w: space %s is not declared by the pinned ingestion plugin", ErrUnavailable, key)
	}
	if !i.Pin.Manifest.SupportsMultimodalQuery() || !slices.Contains(space.QueryModalities, plugins.QueryModalityImage) {
		return nil, fmt.Errorf("%w: space %s encodes no image query", content.ErrInvalid, key)
	}
	if i.Signer == nil {
		return nil, fmt.Errorf("%w: blob storage signer is not configured for image queries", ErrUnavailable)
	}
	blob, verified := retrieval.VerifiedQueryBlob(ctx, org, blobID)
	var err error
	if !verified {
		if i.BlobSource == nil {
			return nil, fmt.Errorf("%w: blob source is not configured for image queries", ErrUnavailable)
		}
		blob, err = i.BlobSource.VerifiedBlob(ctx, org, blobID)
	}
	switch {
	case errors.Is(err, content.ErrUnverifiedBlob):
		return nil, err
	case err != nil:
		return nil, fmt.Errorf("%w: verify query blob: %v", ErrUnavailable, err)
	case !strings.HasPrefix(strings.ToLower(blob.MediaType), "image/"):
		return nil, fmt.Errorf("%w: query blob is %s, not an image", content.ErrInvalid, blob.MediaType)
	}
	ttl := time.Duration(i.contribution().QueryTimeoutMS)*time.Millisecond + time.Minute
	if ttl < 2*time.Minute {
		ttl = 2 * time.Minute
	}
	signed, expiresAt, err := i.Signer.PresignGet(ctx, blob.Blob.Key, ttl)
	if err != nil {
		return nil, fmt.Errorf("%w: presign query blob: %v", ErrUnavailable, err)
	}
	return i.encode(ctx, org, id, plugins.NewImageQuery(plugins.NormalizerInput{
		BlobID: blobID, MediaType: blob.MediaType, SizeBytes: blob.Blob.Size, SHA256: blob.Blob.SHA256,
		Reference: plugins.NormalizerReference{Kind: "signed_url", URL: signed, ExpiresAt: expiresAt.UTC().Format(time.RFC3339)},
	}))
}

// encode posts one observed embed_query and reads its checked vector.
func (i Ingestor) encode(ctx context.Context, org, space string, query plugins.EmbedQuery) ([]float32, error) {
	started := time.Now()
	result, err := i.embedQuery(ctx, plugins.InvocationID(), org, space, query)
	observe(i.Pin, org, OpEmbedQuery, started, result, err)
	if err != nil {
		return nil, err
	}
	var answer struct {
		Vector []float64 `json:"vector"`
	}
	if err := json.Unmarshal(result.Body, &answer); err != nil {
		return nil, err
	}
	return plugins.Float32s(answer.Vector), nil
}

// embedQuery posts one embed_query within the contribution's query_timeout_ms.
func (i Ingestor) embedQuery(ctx context.Context, invocation, org, space string, query plugins.EmbedQuery) (*devhost.Result, error) {
	body, err := plugins.BuildEmbedQueryRequest(plugins.EmbedQueryRequest{InvocationID: invocation, Contribution: "ingestion", OrganizationID: org, Configuration: i.Pin.Configuration, Space: space, Query: query})
	if err != nil {
		return nil, err
	}
	m := &i.Pin.Manifest
	return call.Invoke(ctx, i.Pin, call.EmbedQuery, call.Bytes(body), func(ctx context.Context, b []byte) []plugins.Issue { return plugins.CheckEmbedQueryOutput(b, space, m) }, nil)
}

// WarmUpOrganization is the organization_id of a warm-up embed_query: it
// belongs to no Organization.
const WarmUpOrganization = "engine.warm-up"

// Warm sends one embed_query to each space the pin enables, served first, so
// that the plugin loads what it loads on first use (core.ingest starts its
// tokenizer process) before a search waits for it, not within that search's
// latency budget. An error answer is a failed warm-up, so callers can retry
// rather than report successful loading. The calls count for no Organization,
// so they are not observed.
func (i Ingestor) Warm(ctx context.Context) error {
	for _, space := range i.Pin.EnabledSpaces() {
		if !slices.Contains(space.Space.QueryModalities, plugins.QueryModalityText) {
			continue // an image-only query space has no text to warm up with
		}
		if _, err := i.embedQuery(ctx, "warm-up-"+plugins.InvocationID(), WarmUpOrganization, space.ID, plugins.EmbedQuery{Modality: plugins.QueryModalityText, Text: "warm-up"}); err != nil {
			return fmt.Errorf("%w: %v", ErrUnavailable, err)
		}
	}
	return nil
}
