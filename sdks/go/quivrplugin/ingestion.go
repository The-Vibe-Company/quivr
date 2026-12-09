package quivrplugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Ingester segments and embeds Record Versions for the vector spaces the
// manifest declares (the ingestion Contribution, Plugin API 0.6). Both
// methods must be deterministic: the same request yields the same answer.
// Since Plugin API 0.8 a request may name no space: the core asks for the
// segments first and for the vectors later, and the segments must match.
type Ingester interface {
	// SegmentAndEmbed cuts the request's Parts into segments, in reading
	// order, each with one vector per requested space.
	SegmentAndEmbed(ctx context.Context, req *IngestRequest) ([]Segment, error)
	// EmbedQuery encodes one query into one declared space.
	EmbedQuery(ctx context.Context, req *QueryRequest) ([]float32, error)
}

// PagedIngester implements bounded full-text processing (Plugin API 0.18).
// The host durably records each page, including provider-negotiated cuts, before
// asking for the next. Every source code point from Page.Start must be covered.
type PagedIngester interface {
	SegmentAndEmbedPage(context.Context, *IngestRequest) (IngestPage, error)
}
type IngestPageRequest struct {
	Start       int `json:"start"`
	MaxSegments int `json:"max_segments"`
}
type IngestPage struct {
	Segments  []Segment `json:"segments"`
	NextStart *int      `json:"next_start,omitempty"`
}

// IngestPart is one text Part of a Record Version.
type IngestPart struct {
	Key  string `json:"key"`
	Role string `json:"role"`
	Text string `json:"text"`
}

// BlobReference locates a verified Blob Part (file or signed_url).
type BlobReference struct {
	Kind      string `json:"kind"`
	URL       string `json:"url"`
	ExpiresAt string `json:"expires_at,omitempty"`
}

// IngestBlobPart is one verified Blob Part passed by reference (Plugin API 0.20).
type IngestBlobPart struct {
	Key       string        `json:"key"`
	Role      string        `json:"role"`
	BlobID    string        `json:"blob_id"`
	MediaType string        `json:"media_type"`
	SizeBytes int64         `json:"size_bytes"`
	SHA256    string        `json:"sha256"`
	Reference BlobReference `json:"reference"`
	// Width and Height are the intrinsic pixel dimensions of an image, when
	// the core knows them (Plugin API 0.23); zero otherwise.
	Width  int `json:"width,omitempty"`
	Height int `json:"height,omitempty"`
}

// QueryBlob is the verified query Blob of an image embed_query (Plugin API
// 0.23), passed by reference like a Blob Part.
type QueryBlob struct {
	BlobID    string        `json:"blob_id"`
	MediaType string        `json:"media_type"`
	SizeBytes int64         `json:"size_bytes"`
	SHA256    string        `json:"sha256"`
	Reference BlobReference `json:"reference"`
}

// ReadBlob reads the query Blob up to maxBytes (or its declared size) with
// the checks of IngestBlobPart.ReadBlob.
func (b QueryBlob) ReadBlob(ctx context.Context, maxBytes int64) ([]byte, error) {
	return IngestBlobPart{Key: "query", BlobID: b.BlobID, MediaType: b.MediaType, SizeBytes: b.SizeBytes, SHA256: b.SHA256, Reference: b.Reference}.ReadBlob(ctx, maxBytes)
}

// blobReadClient is shared by every ReadBlob call so concurrent reads of
// signed object-storage URLs reuse TLS connections instead of dialing per Blob.
// The default transport keeps only two idle connections per host. This bounds
// the idle pool, never active reads, and redirects are still refused.
var blobReadClient = newBlobReadClient()

func newBlobReadClient() *http.Client {
	transport := http.DefaultTransport
	if defaults, ok := transport.(*http.Transport); ok {
		owned := defaults.Clone()
		owned.MaxIdleConnsPerHost = 128
		owned.MaxIdleConns = 256
		transport = owned
	}
	return &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// ReadBlob reads a verified Blob Part up to maxBytes (or its declared size),
// refusing HTTP redirects and verifying both byte length and SHA-256.
// Input URLs never appear in error messages.
func (p IngestBlobPart) ReadBlob(ctx context.Context, maxBytes int64) ([]byte, error) {
	if p.SizeBytes < 0 || p.SizeBytes == math.MaxInt64 {
		return nil, TerminalIngestError("invalid_input", "invalid blob size")
	}
	if maxBytes > 0 && p.SizeBytes > maxBytes {
		return nil, TerminalIngestError("blob_too_large", fmt.Sprintf("blob part %q exceeds max size of %d bytes", p.Key, maxBytes))
	}
	var reader io.ReadCloser
	if p.Reference.Kind == "file" {
		u, err := url.Parse(p.Reference.URL)
		if err != nil || u.Scheme != "file" || (u.Host != "" && u.Host != "localhost") {
			return nil, TerminalIngestError("invalid_input", "invalid local blob reference")
		}
		f, err := os.Open(u.Path)
		if err != nil {
			return nil, RetryableIngestError("input_unavailable", "cannot read blob part")
		}
		reader = f
	} else if p.Reference.Kind == "signed_url" {
		u, err := url.Parse(p.Reference.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, TerminalIngestError("invalid_input", "invalid blob reference")
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.Reference.URL, nil)
		if err != nil {
			return nil, TerminalIngestError("invalid_input", "invalid blob reference")
		}
		InjectTrace(ctx, req.Header)
		resp, err := blobReadClient.Do(req)
		if err != nil {
			return nil, RetryableIngestError("input_unavailable", "cannot read blob part")
		}
		reader = resp.Body
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			reader.Close()
			if resp.StatusCode >= 500 || slices.Contains([]int{401, 403, 408, 425, 429}, resp.StatusCode) {
				return nil, RetryableIngestError("input_unavailable", "blob storage service unavailable")
			}
			return nil, TerminalIngestError("input_unavailable", "blob storage service refused the read")
		}
	} else {
		return nil, TerminalIngestError("invalid_input", "unsupported blob reference kind")
	}
	defer reader.Close()
	if err := ctx.Err(); err != nil {
		return nil, RetryableIngestError("input_unavailable", "blob part read cancelled")
	}
	limit := p.SizeBytes + 1
	if maxBytes > 0 && maxBytes < limit-1 {
		limit = maxBytes + 1
	}
	b, err := io.ReadAll(io.LimitReader(reader, limit))
	if err != nil {
		return nil, RetryableIngestError("input_unavailable", "cannot read blob part")
	}
	if maxBytes > 0 && int64(len(b)) > maxBytes {
		return nil, TerminalIngestError("blob_too_large", fmt.Sprintf("blob part %q exceeds max size of %d bytes", p.Key, maxBytes))
	}
	sum := sha256.Sum256(b)
	if int64(len(b)) != p.SizeBytes || hex.EncodeToString(sum[:]) != p.SHA256 {
		return nil, TerminalIngestError("input_integrity", "blob part size or SHA-256 differs")
	}
	return b, nil
}

// ImageRegion is normalized bounding-box provenance for an image segment.
type ImageRegion struct {
	CoordinateSystem string  `json:"coordinate_system"`
	X                float64 `json:"x"`
	Y                float64 `json:"y"`
	Width            float64 `json:"width"`
	Height           float64 `json:"height"`
	ImageWidth       int     `json:"image_width,omitempty"`
	ImageHeight      int     `json:"image_height,omitempty"`
	Label            string  `json:"label,omitempty"`
}

// TemporalAnchor addresses an instant (StartMS == EndMS, a video keyframe)
// or a window (a clip or an audio span) of a time-based Blob Part, in integer
// milliseconds (Plugin API 0.23).
type TemporalAnchor struct {
	Unit              string `json:"unit"`
	StartMS           int64  `json:"start_ms"`
	EndMS             int64  `json:"end_ms"`
	FrameIndex        *int64 `json:"frame_index,omitempty"`
	DerivativeVariant string `json:"derivative_variant,omitempty"`
}

// Milliseconds is a TemporalAnchor's only unit.
const Milliseconds = "milliseconds"

// IngestRequest is a validated segment_and_embed request.
type IngestRequest struct {
	InvocationID   string          `json:"invocation_id"`
	Contribution   string          `json:"contribution"`
	IdempotencyKey string          `json:"idempotency_key"`
	OrganizationID string          `json:"organization_id"`
	Configuration  json.RawMessage `json:"configuration"`
	Version        struct {
		CorpusID        string `json:"corpus_id"`
		RecordID        string `json:"record_id"`
		RecordVersionID string `json:"record_version_id"`
	} `json:"version"`
	// Language is a BCP 47 hint, empty when the core knows none.
	Language  string           `json:"language,omitempty"`
	Parts     []IngestPart     `json:"parts"`
	BlobParts []IngestBlobPart `json:"blob_parts,omitempty"`
	// Spaces are the declared spaces to embed: every segment carries one
	// vector for each. Empty (Plugin API 0.8) asks for the segments only.
	Spaces []string           `json:"spaces"`
	Page   *IngestPageRequest `json:"page,omitempty"`
	logger *slog.Logger
}

// Logger returns the request logger.
func (r *IngestRequest) Logger() *slog.Logger { return r.logger }

// SourceRange is one non-empty Unicode code point slice of a request Part.
// Ranges in one Segment are listed in the request's reading order.
type SourceRange struct {
	PartKey string `json:"part_key"`
	Start   int    `json:"start"`
	End     int    `json:"end"`
}

const (
	// MaxSourceRangeRunes matches the host's maximum size for one source slice.
	MaxSourceRangeRunes = 4096
	// MaxPackedTextRunes matches the host's maximum joined passage size.
	MaxPackedTextRunes = 16384
)

// Segment is one segment of a Part: Unicode code point offsets [Start, End)
// in the Part text, a vector per requested space, and optional lexical text,
// provenance and multi-Part source ranges.
type Segment struct {
	PartKey         string               `json:"part_key"`
	Start           int                  `json:"start"`
	End             int                  `json:"end"`
	SourceRanges    []SourceRange        `json:"source_ranges,omitempty"`
	SourceSeparator string               `json:"source_separator,omitempty"`
	Vectors         map[string][]float32 `json:"vectors"`
	LexicalText     string               `json:"lexical_text,omitempty"`
	Region          *ImageRegion         `json:"region,omitempty"`
	// Modality (Plugin API 0.23) is text, image, video or audio; omitted it
	// is image with a Region and text otherwise. Temporal anchors a video
	// (optionally with a Region) or audio segment of a Blob Part.
	Modality   string          `json:"modality,omitempty"`
	Temporal   *TemporalAnchor `json:"temporal,omitempty"`
	Provenance map[string]any  `json:"provenance,omitempty"`
}

// QueryRequest is a validated embed_query request.
type QueryRequest struct {
	InvocationID   string          `json:"invocation_id"`
	Contribution   string          `json:"contribution"`
	OrganizationID string          `json:"organization_id"`
	Configuration  json.RawMessage `json:"configuration"`
	Space          string          `json:"space"`
	// Query is a text query (Modality text, Text) or, since Plugin API 0.23,
	// an image query (Modality image, Blob read with Blob.ReadBlob).
	Query struct {
		Modality string     `json:"modality"`
		Text     string     `json:"text,omitempty"`
		Blob     *QueryBlob `json:"blob,omitempty"`
		// TargetModalities, since Plugin API 0.24 and only to a plugin whose
		// plugin_api range admits only 0.24 or later, names the segment
		// modalities a text query's vector will rank when the candidate
		// request filters on modalities, so a space shared by several
		// modalities can encode a query for image segments differently.
		// Empty, the query targets every modality.
		TargetModalities []string `json:"target_modalities,omitempty"`
	} `json:"query"`
	logger *slog.Logger
}

// Logger returns the request logger.
func (r *QueryRequest) Logger() *slog.Logger { return r.logger }

// Ingestion registers the implementation of the declared ingestion
// Contribution.
func (p *Plugin) Ingestion(impl Ingester) error {
	if p.m.Ingestion == nil {
		return fmt.Errorf("the manifest declares no ingestion Contribution")
	}
	p.ingester = impl
	return nil
}

// IngestError is a failure of an Ingester. A retryable one (a backend
// outage) makes the core retry the Version later; a terminal one blocks it.
type IngestError struct {
	Code      string
	Message   string
	Retryable bool
}

func (e *IngestError) Error() string { return e.Code + ": " + e.Message }

// TerminalIngestError reports content the plugin can never segment or embed.
func TerminalIngestError(code, message string) *IngestError {
	return &IngestError{Code: code, Message: message}
}

// RetryableIngestError reports a failure worth retrying, such as a backend outage.
func RetryableIngestError(code, message string) *IngestError {
	return &IngestError{Code: code, Message: message, Retryable: true}
}

// readIngestion reads and validates a request against a protocol schema and
// the configuration schema; it answers the refusal itself and returns false.
func (p *Plugin) readIngestion(w http.ResponseWriter, r *http.Request, schema string, into any) bool {
	limit := requestLimit(r.URL.Path)
	body, err := requestBody(r)
	if err != nil || int64(len(body)) > limit {
		refuse(w, 400, "invalid_request", fmt.Sprintf("the request body is unreadable or larger than %d MiB", limit>>20), Credential{})
		return false
	}
	if err := validate(schema, body); err != nil {
		refuse(w, 400, "invalid_request", err.Error(), Credential{})
		return false
	}
	// The typed decode also yields the configuration, so a valid body is
	// decoded once after validation. Configuration errors still take
	// precedence over decode errors; on a decode error the configuration is
	// read in a separate pass, exactly as the refusal order requires.
	decodeErr := json.Unmarshal(body, into)
	configuration, ok := requestConfiguration(into)
	if decodeErr != nil || !ok {
		var c struct {
			Configuration json.RawMessage `json:"configuration"`
		}
		_ = json.Unmarshal(body, &c)
		configuration = c.Configuration
	}
	if err := p.validateConfiguration(configuration); err != nil {
		refuse(w, 400, "invalid_configuration", "configuration "+err.Error(), Credential{})
		return false
	}
	if decodeErr != nil {
		refuse(w, 400, "invalid_request", decodeErr.Error(), Credential{})
		return false
	}
	return true
}

// requestConfiguration returns the configuration a typed request decoded.
func requestConfiguration(into any) (json.RawMessage, bool) {
	switch r := into.(type) {
	case *IngestRequest:
		return r.Configuration, true
	case *QueryRequest:
		return r.Configuration, true
	case *SearchRequest:
		return r.Configuration, true
	case *NormalizerRequest:
		return r.Configuration, true
	case *SubscriptionRequest:
		return r.Configuration, true
	}
	return nil, false
}

func (p *Plugin) undeclared(w http.ResponseWriter, spaces ...string) bool {
	for _, id := range spaces {
		if _, ok := p.m.Ingestion.Spaces[id]; !ok {
			refuse(w, 400, "unknown_space", fmt.Sprintf("space %q is not declared by %s", id, p.m.ID), Credential{})
			return true
		}
	}
	return false
}

func (p *Plugin) ingestFail(w http.ResponseWriter, log *slog.Logger, err error) {
	var e *IngestError
	if errors.As(err, &e) {
		status := 422
		if e.Retryable {
			status = 503
		}
		writeJSON(w, status, envelope{Code: e.Code, Message: truncate(e.Message), Retryable: e.Retryable})
		return
	}
	log.Error("ingestion failed with an unclassified error", "error", err.Error())
	writeJSON(w, 503, envelope{Code: "unexpected_error", Message: "the plugin failed with an unclassified error; see the plugin log", Retryable: true})
}

func (p *Plugin) ingestPanic(w http.ResponseWriter, log *slog.Logger) {
	if v := recover(); v != nil {
		log.Error("ingestion panicked", "panic", fmt.Sprint(v))
		writeJSON(w, 500, envelope{Code: "internal_error", Message: "the plugin failed unexpectedly; see the plugin log", Retryable: false})
	}
}

func (p *Plugin) serveSegmentAndEmbed(w http.ResponseWriter, r *http.Request) {
	var req IngestRequest
	if !p.readIngestion(w, r, "plugins/v0/ingestion-segment-and-embed-request.schema.json", &req) || p.undeclared(w, req.Spaces...) {
		return
	}
	req.logger = p.requestLogger(r.Context(), Credential{}, req.InvocationID)
	defer p.ingestPanic(w, req.logger)
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(p.m.Ingestion.TimeoutMS)*time.Millisecond)
	defer cancel()
	var segments []Segment
	var next *int
	var err error
	if req.Page != nil {
		paged, ok := p.ingester.(PagedIngester)
		if !ok || !p.m.Ingestion.Paging || compareVersions(p.m.pluginAPI, "0.18.0") < 0 {
			refuse(w, 400, "invalid_request", "ingestion pages require a Plugin API 0.18 paged ingester and manifest paging: true", Credential{})
			return
		}
		page, cause := paged.SegmentAndEmbedPage(ctx, &req)
		segments, next, err = page.Segments, page.NextStart, cause
	} else {
		segments, err = p.ingester.SegmentAndEmbed(ctx, &req)
	}
	if err != nil {
		p.ingestFail(w, req.logger, err)
		return
	}
	body, problem := p.encodeSegments(&req, segments)
	if problem == "" && req.Page != nil {
		problem = ingestionPageProblem(&req, segments, next)
		if problem == "" {
			body, err = json.Marshal(IngestPage{Segments: segments, NextStart: next})
			if err != nil || len(body) > p.m.Ingestion.Limits.MaxResponseBytes {
				problem = "ingestion page exceeds max_response_bytes"
			}
		}
	}
	if problem != "" {
		req.logger.Error("the ingester returned invalid segments", "problem", problem)
		writeJSON(w, 500, envelope{Code: "invalid_response", Message: truncate(problem), Retryable: false})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	_, _ = w.Write(body)
}

func ingestionPageProblem(req *IngestRequest, segments []Segment, next *int) string {
	if len(req.Parts) != 1 || req.Page.Start < 0 || req.Page.MaxSegments < 1 || len(segments) > req.Page.MaxSegments {
		return "a page must respect its work bound and have one Part"
	}
	part := req.Parts[0]
	end := req.Page.Start
	for _, s := range segments {
		ranges := s.SourceRanges
		if len(ranges) == 0 {
			ranges = []SourceRange{{PartKey: s.PartKey, Start: s.Start, End: s.End}}
		}
		for _, r := range ranges {
			if r.PartKey != part.Key || r.Start != end || r.End <= r.Start {
				return "paged source ranges must cover every code point once"
			}
			end = r.End
		}
	}
	length := utf8.RuneCountInString(part.Text)
	if next != nil {
		if *next != end || end <= req.Page.Start || end >= length {
			return "next_start must advance to the first uncovered code point"
		}
	} else if end != length {
		return "a final page must cover the entire remaining source"
	}
	return ""
}

// encodeSegments encodes segments and checks them the way the engine will:
// Part keys and offsets, one vector per requested space with the declared
// dimensions, max_segments, the response size and schema.
func (p *Plugin) encodeSegments(req *IngestRequest, segments []Segment) ([]byte, string) {
	in := p.m.Ingestion
	if len(segments) == 0 {
		return nil, "SegmentAndEmbed returned no segment; return a terminal IngestError for content it cannot segment"
	}
	if len(segments) > in.Limits.MaxSegments {
		return nil, fmt.Sprintf("%d segments exceed max_segments %d", len(segments), in.Limits.MaxSegments)
	}
	lengths := map[string]int{}
	blobParts := map[string]bool{}
	partOrder := map[string]int{}
	hasTitle := false
	for index, part := range req.Parts {
		lengths[part.Key] = utf8.RuneCountInString(part.Text)
		partOrder[part.Key] = index
		hasTitle = hasTitle || part.Role == "title"
	}
	for _, bp := range req.BlobParts {
		blobParts[bp.Key] = true
	}
	seen := map[string]bool{}
	for i := range segments {
		if segments[i].Vectors == nil {
			segments[i].Vectors = map[string][]float32{}
		}
		s := segments[i]
		n, ok := lengths[s.PartKey]
		isBlob := blobParts[s.PartKey]
		switch {
		case !ok && !isBlob:
			return nil, fmt.Sprintf("segment %d: Part %q is not a Part of the request", i, s.PartKey)
		case isBlob:
			if compareVersions(p.m.pluginAPI, "0.20.0") < 0 {
				return nil, fmt.Sprintf("segment %d references a Blob Part, which requires Plugin API 0.20.0", i)
			}
			if s.Start != 0 || s.End != 0 {
				return nil, fmt.Sprintf("segment %d: Blob Part %q offsets must be [0, 0)", i, s.PartKey)
			}
			if s.Region == nil && s.Temporal == nil {
				return nil, fmt.Sprintf("segment %d: Blob Part %q requires region provenance or a temporal anchor", i, s.PartKey)
			}
			if problem := blobAnchorProblem(s); problem != "" {
				return nil, fmt.Sprintf("segment %d: Blob Part %q: %s", i, s.PartKey, problem)
			}
			if len(s.SourceRanges) > 0 || s.SourceSeparator != "" {
				return nil, fmt.Sprintf("segment %d: Blob Part %q may not carry source ranges or separator", i, s.PartKey)
			}
		default:
			if s.Start < 0 || s.Start > s.End || s.End > n {
				return nil, fmt.Sprintf("segment %d: [%d, %d) is not inside Part %q", i, s.Start, s.End, s.PartKey)
			}
			if s.Start == s.End && !hasTitle {
				return nil, fmt.Sprintf("segment %d is empty without a title Part", i)
			}
			if s.Region != nil || s.Temporal != nil {
				return nil, fmt.Sprintf("segment %d: region and temporal apply only to Blob Parts", i)
			}
			if s.Modality != "" && s.Modality != "text" {
				return nil, fmt.Sprintf("segment %d: a text Part segment has modality text, not %q", i, s.Modality)
			}
		}
		if (s.Modality != "" || s.Temporal != nil) && compareVersions(p.m.pluginAPI, "0.23.0") < 0 {
			return nil, fmt.Sprintf("segment %d uses modality or temporal, which requires Plugin API 0.23.0", i)
		}
		if s.Region != nil {
			if compareVersions(p.m.pluginAPI, "0.20.0") < 0 {
				return nil, fmt.Sprintf("segment %d uses region, which requires Plugin API 0.20.0", i)
			}
			if problem := imageRegionProblem(s.Region); problem != "" {
				return nil, fmt.Sprintf("segment %d: region: %s", i, problem)
			}
		}
		if len(s.SourceRanges) > 0 || s.SourceSeparator != "" {
			if compareVersions(p.m.pluginAPI, "0.17.0") < 0 {
				return nil, fmt.Sprintf("segment %d uses source ranges or a source separator, which requires Plugin API 0.17.0", i)
			}
		}
		if len(s.SourceRanges) > 256 {
			return nil, fmt.Sprintf("segment %d has %d source ranges; at most 256 are allowed", i, len(s.SourceRanges))
		}
		if !utf8.ValidString(s.SourceSeparator) || strings.ContainsRune(s.SourceSeparator, 0) {
			return nil, fmt.Sprintf("segment %d: source separator must be valid UTF-8 without NUL", i)
		}
		if utf8.RuneCountInString(s.SourceSeparator) > 16 {
			return nil, fmt.Sprintf("segment %d: source separator must be at most 16 code points", i)
		}
		if !isBlob {
			if problem := sourceRangesProblem(s, lengths, partOrder); problem != "" {
				return nil, fmt.Sprintf("segment %d: %s", i, problem)
			}
		}
		identity := sourceSegmentIdentity(s)
		if seen[identity] {
			return nil, fmt.Sprintf("segment %d repeats the same Part and offsets", i)
		}
		seen[identity] = true
		if len(s.Vectors) != len(req.Spaces) {
			return nil, fmt.Sprintf("segment %d: %d vectors for %d requested spaces", i, len(s.Vectors), len(req.Spaces))
		}
		for _, id := range req.Spaces {
			v, ok := s.Vectors[id]
			if !ok {
				return nil, fmt.Sprintf("segment %d: space %s needs a vector of %d dimensions", i, id, in.Spaces[id].Dimensions)
			}
			if problem := vectorProblem(v, in.Spaces[id]); problem != "" {
				return nil, fmt.Sprintf("segment %d: space %s: %s", i, id, problem)
			}
		}
		if !utf8.ValidString(s.LexicalText) || strings.ContainsRune(s.LexicalText, 0) || utf8.RuneCountInString(s.LexicalText) > 16384 {
			return nil, fmt.Sprintf("segment %d: lexical text must be valid UTF-8 without NUL and at most 16384 code points", i)
		}
		if problem := jsonValueProblem(s.Provenance, 4<<10); problem != "" {
			return nil, fmt.Sprintf("segment %d: provenance: %s", i, problem)
		}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(map[string]any{"segments": segments}); err != nil {
		return nil, "the segments are not JSON-encodable: " + err.Error()
	}
	body := buf.Bytes()
	if req.Page == nil && len(body) > in.Limits.MaxResponseBytes {
		return nil, fmt.Sprintf("the response is %d bytes; max_response_bytes is %d", len(body), in.Limits.MaxResponseBytes)
	}
	// The typed encoding cannot produce unknown fields or wrong JSON types, and
	// the checks above enforce every remaining constraint of
	// ingestion-segment-and-embed-response.schema.json; the validated manifest
	// and request bound the segment count, dimensions and space ids. Re-parsing
	// the body against the schema would cost more than producing it.
	return body, ""
}

func imageRegionProblem(r *ImageRegion) string {
	if r.CoordinateSystem != "normalized_bbox" {
		return "coordinate_system must be normalized_bbox"
	}
	for _, v := range []float64{r.X, r.Y, r.Width, r.Height} {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return "coordinates must be finite"
		}
	}
	if r.X < 0 || r.X > 1 || r.Y < 0 || r.Y > 1 || r.Width <= 0 || r.Width > 1 || r.Height <= 0 || r.Height > 1 {
		return "coordinates must satisfy 0 <= x,y <= 1 and 0 < width,height <= 1"
	}
	if r.X+r.Width > 1 || r.Y+r.Height > 1 {
		return "region extends outside normalized [0, 1] image frame"
	}
	// Zero means unknown and is omitted; a sent size is at least one pixel.
	if r.ImageWidth < 0 || r.ImageHeight < 0 {
		return "image_width and image_height must be at least 1 when present"
	}
	if r.Label != "" && (!utf8.ValidString(r.Label) || strings.ContainsRune(r.Label, 0) || utf8.RuneCountInString(r.Label) > 128) {
		return "label must be valid UTF-8 without NUL and at most 128 code points"
	}
	return ""
}

// blobAnchorProblem mirrors the core: a region alone is an image; a temporal
// anchor is a video segment, optionally with a region, or an audio segment
// without one.
func blobAnchorProblem(s Segment) string {
	if t := s.Temporal; t != nil {
		if t.Unit != Milliseconds || t.StartMS < 0 || t.EndMS < t.StartMS || t.FrameIndex != nil && *t.FrameIndex < 0 || !variantPattern.MatchString(t.DerivativeVariant) {
			return "temporal must be in milliseconds with 0 <= start_ms <= end_ms, a non-negative frame_index and a lower-case derivative_variant"
		}
		switch {
		case s.Modality != "video" && s.Modality != "audio":
			return fmt.Sprintf("a temporal segment has modality video or audio, not %q", s.Modality)
		case s.Modality == "audio" && s.Region != nil:
			return "an audio segment carries no region"
		}
		return ""
	}
	if s.Region != nil && s.Modality != "" && s.Modality != "image" {
		return fmt.Sprintf("a region segment without a temporal anchor is an image, not %q", s.Modality)
	}
	return ""
}

var variantPattern = regexp.MustCompile(`^(?:[a-z][a-z0-9_]{0,31})?$`)

func canonicalFloat(v float64) string {
	if v == 0 {
		v = 0
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

func sourceSegmentIdentity(s Segment) string {
	if t := s.Temporal; t != nil {
		frame := int64(-1)
		if t.FrameIndex != nil {
			frame = *t.FrameIndex
		}
		identity := fmt.Sprintf("%s\x00temporal\x00%s\x00%d\x00%d\x00%d\x00%s", s.PartKey, s.Modality, t.StartMS, t.EndMS, frame, t.DerivativeVariant)
		if s.Region != nil {
			s.Temporal = nil
			identity += "\x00" + sourceSegmentIdentity(s)
		}
		return identity
	}
	if s.Region != nil {
		return fmt.Sprintf("%s\x00region\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s",
			s.PartKey, s.Region.CoordinateSystem,
			canonicalFloat(s.Region.X), canonicalFloat(s.Region.Y),
			canonicalFloat(s.Region.Width), canonicalFloat(s.Region.Height),
			s.Region.Label)
	}
	if len(s.SourceRanges) == 0 {
		return fmt.Sprintf("%s\x00%d\x00%d", s.PartKey, s.Start, s.End)
	}
	var b strings.Builder
	for _, r := range s.SourceRanges {
		fmt.Fprintf(&b, "%s\x00%d\x00%d\x00", r.PartKey, r.Start, r.End)
	}
	return b.String()
}

func sourceRangesProblem(s Segment, lengths, partOrder map[string]int) string {
	if len(s.SourceRanges) == 0 {
		return ""
	}
	first := s.SourceRanges[0]
	if first.PartKey != s.PartKey || first.Start != s.Start || first.End != s.End {
		return "the first source range must equal the legacy part_key/start/end anchor"
	}
	seen := map[string]bool{}
	lastPart := -1
	lastEnd := map[string]int{}
	packedRunes := 0
	for _, r := range s.SourceRanges {
		length, ok := lengths[r.PartKey]
		if !ok {
			return fmt.Sprintf("source range names unknown Part %q", r.PartKey)
		}
		if r.Start < 0 || r.Start >= r.End || r.End > length {
			return fmt.Sprintf("source range [%d, %d) is not a non-empty slice of Part %q", r.Start, r.End, r.PartKey)
		}
		if r.End-r.Start > MaxSourceRangeRunes {
			return fmt.Sprintf("source range [%d, %d) spans more than %d code points", r.Start, r.End, MaxSourceRangeRunes)
		}
		if packedRunes > 0 {
			packedRunes += utf8.RuneCountInString(s.SourceSeparator)
		}
		packedRunes += r.End - r.Start
		identity := fmt.Sprintf("%s\x00%d\x00%d", r.PartKey, r.Start, r.End)
		if seen[identity] {
			return fmt.Sprintf("source range [%d, %d) of Part %q is duplicated", r.Start, r.End, r.PartKey)
		}
		seen[identity] = true
		order := partOrder[r.PartKey]
		if order < lastPart || (order == lastPart && r.Start < lastEnd[r.PartKey]) {
			return "source ranges must follow request Part order and be increasing without overlap within a Part"
		}
		if order > lastPart {
			lastPart = order
		}
		if r.End > lastEnd[r.PartKey] {
			lastEnd[r.PartKey] = r.End
		}
	}
	if packedRunes > MaxPackedTextRunes {
		return fmt.Sprintf("joined source ranges span more than %d code points", MaxPackedTextRunes)
	}
	return ""
}

func (p *Plugin) serveEmbedQuery(w http.ResponseWriter, r *http.Request) {
	var req QueryRequest
	if !p.readIngestion(w, r, "plugins/v0/ingestion-embed-query-request.schema.json", &req) || p.undeclared(w, req.Space) {
		return
	}
	req.logger = p.requestLogger(r.Context(), Credential{}, req.InvocationID)
	defer p.ingestPanic(w, req.logger)
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(p.m.Ingestion.QueryTimeoutMS)*time.Millisecond)
	defer cancel()
	if !slices.Contains(p.m.Ingestion.Spaces[req.Space].QueryModalities, req.Query.Modality) {
		refuse(w, 400, "unsupported_modality", fmt.Sprintf("space %q does not accept %q queries", req.Space, req.Query.Modality), Credential{})
		return
	}
	vector, err := p.ingester.EmbedQuery(ctx, &req)
	if err != nil {
		p.ingestFail(w, req.logger, err)
		return
	}
	if problem := vectorProblem(vector, p.m.Ingestion.Spaces[req.Space]); problem != "" {
		req.logger.Error("the ingester returned an invalid query vector", "problem", problem)
		writeJSON(w, 500, envelope{Code: "invalid_response", Message: problem, Retryable: false})
		return
	}
	p.contributionResponse(w, map[string]any{"vector": vector}, "ingestion-embed-query-response.schema.json", 1<<20)
}

func vectorProblem(vector []float32, space Space) string {
	if len(vector) != space.Dimensions {
		return fmt.Sprintf("a vector of %d dimensions; the space declares %d", len(vector), space.Dimensions)
	}
	zero := true
	for _, x := range vector {
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return "a vector contains a non-finite value"
		}
		zero = zero && x == 0
	}
	if zero && space.Metric == "cosine" {
		return "an all-zero vector has no direction in a cosine space"
	}
	return ""
}

// jsonValueProblem checks stored JSON using the engine's compact encoding.
// Decoding also covers nested typed maps/slices returned by Go implementations.
func jsonValueProblem(value any, maxBytes int) string {
	b, err := json.Marshal(value)
	if err != nil {
		return "the value is not JSON-encodable"
	}
	var doc any
	if err := json.Unmarshal(b, &doc); err != nil {
		return "the value is not JSON-decodable"
	}
	// The engine decodes JSON numbers as float64 before storing this value.
	// Rounding a Go integer can change the persisted length across a bound.
	compact, err := json.Marshal(doc)
	if err != nil {
		return "the stored value is not JSON-encodable"
	}
	if maxBytes > 0 && len(compact) > maxBytes {
		return fmt.Sprintf("JSON exceeds %d bytes", maxBytes)
	}
	if containsNUL(doc) {
		return "JSON contains NUL"
	}
	return ""
}

func containsNUL(value any) bool {
	switch v := value.(type) {
	case string:
		return strings.ContainsRune(v, 0)
	case map[string]any:
		for key, child := range v {
			if strings.ContainsRune(key, 0) || containsNUL(child) {
				return true
			}
		}
	case []any:
		for _, child := range v {
			if containsNUL(child) {
				return true
			}
		}
	}
	return false
}
