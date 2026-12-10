package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/publicerr"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	transport "github.com/The-Vibe-Company/quivr/internal/transport/generated"
)

const (
	maxSearchCorpora         = 16
	maxSearchLimit           = 50
	maxSearchQueryCodepoints = retrieval.MaxQueryCodepoints
	maxSearchFilterStrings   = 50
	maxSearchFilterStringLen = 200
	maxSearchMetadataFilters = corpus.MaxMetadataFilters
	maxSearchMetadataValues  = corpus.MaxFilterValues
	maxSearchQueryBlobID     = retrieval.MaxQueryBlobIDLength
	maxSearchModalities      = 4
	// Cap whole-payload string aliasing so large whitespace-padded payloads
	// never stay pinned by decoded strings.
	searchDecodeAliasMaxBytes = 4096
)

func isSearchOverload(err error) bool {
	// A recovered dependency panic is a bug, not load: like a handler
	// panic, it must not steer admission.
	if err == nil || errors.Is(err, retrieval.ErrPanicked) {
		return false
	}
	return errors.Is(err, retrieval.ErrUnavailable) ||
		errors.Is(err, retrieval.ErrModelUnavailable) ||
		errors.Is(err, retrieval.ErrDeadline) ||
		errors.Is(err, context.DeadlineExceeded)
}

func (a *API) handleSearchPanic(w http.ResponseWriter, r *http.Request, rec any, wroteResponse bool) {
	if rec == http.ErrAbortHandler {
		panic(rec)
	}
	// Never log the panic value itself: it may quote query text, request bodies,
	// or credentials. Log only its concrete Go type and stack trace.
	slog.ErrorContext(r.Context(), "search handler panicked",
		"component", "search",
		"panic_type", fmt.Sprintf("%T", rec),
		"stack", string(debug.Stack()),
	)
	if wroteResponse {
		return
	}
	a.panicHeaders(w)
	writeError(w, publicerr.SearchUnavailable, nil)
}

// panicHeaders prepares a 503 for a search that panicked, in the handler or
// in a dependency retrieval recovered (retrieval.ErrPanicked).
func (a *API) panicHeaders(w http.ResponseWriter) {
	retryAfter := 1
	if a.searchAdmission != nil {
		retryAfter = a.searchAdmission.retryAfter()
	}
	w.Header().Del("X-Quivr-Degraded")
	w.Header().Del("X-Quivr-Degraded-Reason")
	w.Header().Del("Server-Timing")
	w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
}

func (a *API) search(w http.ResponseWriter, r *http.Request, scope corpus.Scope) {
	wroteResponse := false
	defer func() {
		if rec := recover(); rec != nil {
			a.handleSearchPanic(w, r, rec, wroteResponse)
		}
	}()

	entered := time.Now()
	payload, ok := readPayload(w, r, maxRequestBytes)
	if !ok {
		wroteResponse = true
		return
	}
	q, err := decodeSearchRequest(payload)
	if err != nil {
		wroteResponse = true
		writeError(w, err, nil)
		return
	}
	started := time.Now()
	lease, retryAfter, admitted := a.searchAdmission.Acquire(r.Context())
	if !admitted {
		a.loadMetrics.SearchRefused()
		a.recordSearch(scope.Organization, q, retrieval.Result{}, started, publicerr.SearchUnavailable)
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		wroteResponse = true
		writeError(w, publicerr.SearchUnavailable, nil)
		return
	}
	// LIFO defer order guarantees the admission slot returns to 0 before the
	// outer panic recovery writes the 503 response.
	defer lease.Release(false, true)
	queued := time.Since(started)
	result, err := a.Retrieval.Search(r.Context(), scope, q)
	overload := isSearchOverload(err)
	skipObserve := errors.Is(r.Context().Err(), context.Canceled) ||
		(err != nil && !overload) ||
		(err == nil && (result.Usage == nil || result.Usage.Rounds == 0))
	var targetLatency time.Duration
	if result.Usage != nil && result.Usage.Objective > 0 {
		targetLatency = result.Usage.Objective
	}
	lease.ReleaseWithTarget(overload, skipObserve, targetLatency)
	a.recordSearch(scope.Organization, q, result, started, err)
	if err != nil {
		if u := result.Usage; u != nil {
			w.Header().Set("Server-Timing", serverTiming(u.Phases, requestTiming{queue: queued, app: time.Since(entered)}))
		}
		if errors.Is(err, retrieval.ErrPanicked) {
			a.panicHeaders(w)
		}
		wroteResponse = true
		writeError(w, err, publicerr.SearchUnavailable)
		return
	}
	response := searchResponse{SearchResponse: transport.SearchResponse{
		ExcludedCorpora:  exclusionsToTransport(result.ExcludedCorpora),
		RetrievalProfile: transport.SearchProfile{Name: result.Profile, Version: result.ProfileVersion},
	}}
	if len(result.Degraded) > 0 {
		degraded := make([]transport.SearchDegradation, 0, len(result.Degraded))
		reasons := make([]string, 0, len(result.Degraded))
		for _, d := range result.Degraded {
			a.loadMetrics.SearchDegraded(d.Reason)
			degraded = append(degraded, transport.SearchDegradation{Reason: transport.SearchDegradationReason(d.Reason), CorpusIds: d.CorpusIDs})
			reasons = append(reasons, d.Reason)
		}
		response.RetrievalProfile.Degraded = &degraded
		w.Header().Set("X-Quivr-Degraded", "true")
		w.Header().Set("X-Quivr-Degraded-Reason", strings.Join(reasons, ","))
	}
	response.Items = searchHitsToTransport(result.Hits)
	if u := result.Usage; u != nil {
		response.Usage = usageToTransport(*u)
		w.Header().Set("Server-Timing", serverTiming(u.Phases, requestTiming{queue: queued, app: time.Since(entered)}))
	}
	wroteResponse = true
	sendSearch(w, response)
}

type searchResponseExcerpt struct {
	CoordinateSystem transport.SearchHitSourceExcerptsCoordinateSystem `json:"coordinate_system"`
	End              int                                               `json:"end"`
	PartKey          string                                            `json:"part_key"`
	Start            int                                               `json:"start"`
	Text             string                                            `json:"text"`
}

// Override the generated hit struct at the response boundary so common
// metadata is emitted directly as json.RawMessage and optional scalar/slice
// fields avoid per-hit heap pointer allocations and embedded-field duplication
// while preserving byte-identical JSON keys and semantics.
type searchResponse struct {
	transport.SearchResponse
	Items []searchResponseHit `json:"items"`
}

type searchResponseHit struct {
	AcceptedAt             *time.Time                   `json:"accepted_at,omitempty"`
	Availability           transport.Availability       `json:"availability"`
	CommonMetadata         json.RawMessage              `json:"common_metadata,omitempty"`
	EmbeddingArtifactId    string                       `json:"embedding_artifact_id,omitempty"`
	Excerpt                transport.SearchExcerpt      `json:"excerpt"`
	Explanation            string                       `json:"explanation,omitempty"`
	Media                  *transport.SearchHitMedia    `json:"media,omitempty"`
	Modality               transport.Modality           `json:"modality,omitempty"`
	PartKey                string                       `json:"part_key"`
	PassageText            string                       `json:"passage_text,omitempty"`
	ProjectionGenerationId string                       `json:"projection_generation_id"`
	Rank                   int                          `json:"rank"`
	RecordId               string                       `json:"record_id"`
	Region                 *transport.ImageRegion       `json:"region,omitempty"`
	SegmentId              string                       `json:"segment_id"`
	SegmentationId         string                       `json:"segmentation_id"`
	Source                 *transport.SourceIdentity    `json:"source,omitempty"`
	SourceExcerpts         []searchResponseExcerpt      `json:"source_excerpts,omitempty"`
	Temporal               *transport.SearchHitTemporal `json:"temporal,omitempty"`
	Title                  string                       `json:"title,omitempty"`
	VectorSpaceId          string                       `json:"vector_space_id,omitempty"`
	VersionId              string                       `json:"version_id"`
}

func searchHitsToTransport(hits []retrieval.Hit) []searchResponseHit {
	items := make([]searchResponseHit, len(hits))
	var sourceCount, acceptedCount, excerptCount int
	for i := range hits {
		h := &hits[i]
		if h.CorpusID != "" {
			sourceCount++
		}
		if !h.AcceptedAt.IsZero() {
			acceptedCount++
		}
		excerptCount += len(h.Segment.SourceExcerpts)
	}
	var sources []transport.SourceIdentity
	if sourceCount > 0 {
		sources = make([]transport.SourceIdentity, sourceCount)
	}
	var accepted []time.Time
	if acceptedCount > 0 {
		accepted = make([]time.Time, acceptedCount)
	}
	var excerpts []searchResponseExcerpt
	if excerptCount > 0 {
		excerpts = make([]searchResponseExcerpt, excerptCount)
	}
	var si, ai, ei int
	for i := range hits {
		h := &hits[i]
		item := &items[i]
		item.RecordId = h.RecordID
		item.VersionId = h.VersionID
		item.PartKey = h.Segment.PartKey
		item.SegmentId = h.Segment.ID
		item.SegmentationId = h.SegmentationID
		item.ProjectionGenerationId = h.GenerationID
		item.Rank = i + 1
		item.Excerpt = transport.SearchExcerpt{
			Text:             h.Segment.AnchorText(),
			Start:            h.Segment.Start,
			End:              h.Segment.End,
			CoordinateSystem: "unicode_codepoint",
		}
		item.Availability = availabilityToTransport(h.Availability)
		item.EmbeddingArtifactId = h.EmbeddingID
		item.VectorSpaceId = h.SpaceID
		item.Explanation = h.Explanation
		item.Title = h.Title
		item.Modality = transport.Modality(h.Segment.Derivation.InferredModality())
		item.CommonMetadata = searchCommonMetadata(h.CommonMetadata)
		if h.CorpusID != "" {
			sources[si] = sourceToTransport(content.Source{CorpusID: h.CorpusID, Namespace: h.Namespace, RecordKey: h.RecordKey})
			item.Source = &sources[si]
			si++
		}
		if !h.AcceptedAt.IsZero() {
			accepted[ai] = h.AcceptedAt.UTC()
			item.AcceptedAt = &accepted[ai]
			ai++
		}
		if h.Segment.Derivation.Region != nil {
			r := h.Segment.Derivation.Region
			region := transport.ImageRegion{
				CoordinateSystem: transport.ImageRegionCoordinateSystem(r.CoordinateSystem),
				X:                float32(r.X),
				Y:                float32(r.Y),
				Width:            float32(r.Width),
				Height:           float32(r.Height),
				Label:            optionalString(r.Label),
			}
			if r.ImageWidth > 0 {
				w := r.ImageWidth
				region.ImageWidth = &w
			}
			if r.ImageHeight > 0 {
				ht := r.ImageHeight
				region.ImageHeight = &ht
			}
			item.Region = &region
		}
		if temporal := h.Segment.Derivation.Temporal; temporal.Valid() {
			item.Temporal = &transport.SearchHitTemporal{
				Unit: transport.SearchHitTemporalUnit(temporal.Unit), StartMs: temporal.StartMS, EndMs: temporal.EndMS,
			}
		}
		if m := h.Media; m != nil {
			item.Media = mediaToTransport(h.RecordID, h.VersionID, *m)
		}
		if n := len(h.Segment.SourceExcerpts); n > 0 {
			item.PassageText = h.Segment.Text
			start := ei
			for _, source := range h.Segment.SourceExcerpts {
				excerpts[ei] = searchResponseExcerpt{
					CoordinateSystem: "unicode_codepoint",
					End:              source.End,
					PartKey:          source.PartKey,
					Start:            source.Start,
					Text:             source.Text,
				}
				ei++
			}
			item.SourceExcerpts = excerpts[start:ei]
		}
	}
	return items
}

func searchCommonMetadata(raw json.RawMessage) json.RawMessage {
	// Trim leading RFC 8259 JSON whitespace only; leading non-JSON Unicode
	// whitespace was rejected by json.NewDecoder and must remain rejected.
	start := 0
	for start < len(raw) {
		switch raw[start] {
		case ' ', '\t', '\r', '\n':
			start++
		default:
			goto trimmedLeft
		}
	}
	return nil
trimmedLeft:
	raw = raw[start:]
	if len(raw) <= 2 || raw[0] != '{' {
		return nil
	}
	// Trim trailing RFC 8259 whitespace on the ASCII fast path, and only check
	// trailing Unicode whitespace when non-ASCII bytes follow the closing brace
	// (matching the former decoder's trailing-space tolerance).
	end := len(raw)
	for end > 0 {
		switch raw[end-1] {
		case ' ', '\t', '\r', '\n':
			end--
		default:
			goto trimmedRight
		}
	}
	return nil
trimmedRight:
	raw = raw[:end]
	if len(raw) <= 2 {
		return nil
	}
	if raw[len(raw)-1] != '}' {
		if raw[len(raw)-1] < utf8.RuneSelf {
			return nil
		}
		raw = bytes.TrimRightFunc(raw, unicode.IsSpace)
		if len(raw) <= 2 || raw[len(raw)-1] != '}' {
			return nil
		}
	}

	s := commonMetadataScanner{data: raw}
	nonEmpty, ok := s.scanRootObject()
	if !ok || !nonEmpty || s.pos != len(raw) {
		return nil
	}
	if !s.needsNormalize {
		return raw
	}

	// Preserve the decoder's replacement of malformed UTF-8 and unpaired
	// UTF-16 surrogate escapes before writing the object to the response.
	var metadata map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&metadata); err != nil {
		return nil
	}
	normalized, err := json.Marshal(metadata)
	if err != nil {
		return nil
	}
	return normalized
}

type commonMetadataScanner struct {
	data           []byte
	pos            int
	depth          int
	needsNormalize bool
}

func (s *commonMetadataScanner) skipWS() {
	d := s.data
	i := s.pos
	for i < len(d) {
		switch d[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			s.pos = i
			return
		}
	}
	s.pos = i
}

// scanRootObject validates a root RFC 8259 JSON object in one pass, returning
// whether it has at least one member and is syntactically valid. While scanning
// strings it checks UTF-8 validity and UTF-16 surrogate escapes (\ud / \uD) so
// pre-validated metadata avoids extra passes and intermediate map allocations.
func (s *commonMetadataScanner) scanRootObject() (nonEmpty bool, ok bool) {
	d := s.data
	if s.pos >= len(d) || d[s.pos] != '{' {
		return false, false
	}
	s.pos++
	s.depth = 1
	s.skipWS()
	if s.pos >= len(d) {
		return false, false
	}
	if d[s.pos] == '}' {
		s.pos++
		s.depth = 0
		return false, true
	}
	for {
		if !s.scanString() {
			return false, false
		}
		s.skipWS()
		if s.pos >= len(d) || d[s.pos] != ':' {
			return false, false
		}
		s.pos++
		s.skipWS()
		if !s.scanValue() {
			return false, false
		}
		s.skipWS()
		if s.pos >= len(d) {
			return false, false
		}
		switch d[s.pos] {
		case ',':
			s.pos++
			s.skipWS()
		case '}':
			s.pos++
			s.depth = 0
			return true, true
		default:
			return false, false
		}
	}
}

func (s *commonMetadataScanner) scanString() bool {
	d := s.data
	i := s.pos
	if i >= len(d) || d[i] != '"' {
		return false
	}
	i++
	for i < len(d) {
		c := d[i]
		if c == '"' {
			s.pos = i + 1
			return true
		}
		if c == '\\' {
			i++
			if i >= len(d) {
				return false
			}
			switch d[i] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				i++
			case 'u':
				if i+4 >= len(d) {
					return false
				}
				if d[i+1] == 'd' || d[i+1] == 'D' {
					s.needsNormalize = true
				}
				if !isHexDigit(d[i+1]) || !isHexDigit(d[i+2]) || !isHexDigit(d[i+3]) || !isHexDigit(d[i+4]) {
					return false
				}
				i += 5
			default:
				return false
			}
			continue
		}
		if c < 0x20 {
			return false
		}
		if c < utf8.RuneSelf {
			i++
			continue
		}
		r, size := utf8.DecodeRune(d[i:])
		if r == utf8.RuneError && size == 1 {
			s.needsNormalize = true
		}
		i += size
	}
	return false
}

func (s *commonMetadataScanner) scanValue() bool {
	d := s.data
	if s.pos >= len(d) {
		return false
	}
	switch d[s.pos] {
	case '"':
		return s.scanString()
	case '{':
		s.depth++
		if s.depth > maxJSONNestingDepth {
			return false
		}
		s.pos++
		s.skipWS()
		if s.pos < len(d) && d[s.pos] == '}' {
			s.pos++
			s.depth--
			return true
		}
		for {
			if !s.scanString() {
				return false
			}
			s.skipWS()
			if s.pos >= len(d) || d[s.pos] != ':' {
				return false
			}
			s.pos++
			s.skipWS()
			if !s.scanValue() {
				return false
			}
			s.skipWS()
			if s.pos >= len(d) {
				return false
			}
			switch d[s.pos] {
			case ',':
				s.pos++
				s.skipWS()
			case '}':
				s.pos++
				s.depth--
				return true
			default:
				return false
			}
		}
	case '[':
		s.depth++
		if s.depth > maxJSONNestingDepth {
			return false
		}
		s.pos++
		s.skipWS()
		if s.pos < len(d) && d[s.pos] == ']' {
			s.pos++
			s.depth--
			return true
		}
		for {
			if !s.scanValue() {
				return false
			}
			s.skipWS()
			if s.pos >= len(d) {
				return false
			}
			switch d[s.pos] {
			case ',':
				s.pos++
				s.skipWS()
			case ']':
				s.pos++
				s.depth--
				return true
			default:
				return false
			}
		}
	case 't':
		if s.pos+4 <= len(d) && d[s.pos+1] == 'r' && d[s.pos+2] == 'u' && d[s.pos+3] == 'e' {
			s.pos += 4
			return true
		}
		return false
	case 'f':
		if s.pos+5 <= len(d) && d[s.pos+1] == 'a' && d[s.pos+2] == 'l' && d[s.pos+3] == 's' && d[s.pos+4] == 'e' {
			s.pos += 5
			return true
		}
		return false
	case 'n':
		if s.pos+4 <= len(d) && d[s.pos+1] == 'u' && d[s.pos+2] == 'l' && d[s.pos+3] == 'l' {
			s.pos += 4
			return true
		}
		return false
	default:
		return s.scanNumber()
	}
}

func (s *commonMetadataScanner) scanNumber() bool {
	d := s.data
	i := s.pos
	if i < len(d) && d[i] == '-' {
		i++
	}
	if i >= len(d) {
		return false
	}
	if d[i] == '0' {
		i++
	} else if d[i] >= '1' && d[i] <= '9' {
		i++
		for i < len(d) && d[i] >= '0' && d[i] <= '9' {
			i++
		}
	} else {
		return false
	}
	if i < len(d) && d[i] == '.' {
		i++
		if i >= len(d) || d[i] < '0' || d[i] > '9' {
			return false
		}
		for i < len(d) && d[i] >= '0' && d[i] <= '9' {
			i++
		}
	}
	if i < len(d) && (d[i] == 'e' || d[i] == 'E') {
		i++
		if i < len(d) && (d[i] == '+' || d[i] == '-') {
			i++
		}
		if i >= len(d) || d[i] < '0' || d[i] > '9' {
			return false
		}
		for i < len(d) && d[i] >= '0' && d[i] <= '9' {
			i++
		}
	}
	s.pos = i
	return true
}

// mediaToTransport returns a hit's media without its storage locator; the
// thumbnail URL is present only once retrieval minted it.
func mediaToTransport(recordID, versionID string, m content.HitMedia) *transport.SearchHitMedia {
	out := &transport.SearchHitMedia{PartKey: m.PartKey, MediaType: m.MediaType, BlobId: m.BlobID}
	if m.Modality == content.ModalityAudio {
		modality := transport.ModalityAudio
		out.Modality, out.DurationMs = &modality, m.DurationMS
		// Browsers normalize even percent-escaped dot-only path segments.
		if m.PartKey != "." && m.PartKey != ".." {
			path := "/v0/records/" + url.PathEscape(recordID) + "/versions/" + url.PathEscape(versionID) +
				"/parts/" + url.PathEscape(m.PartKey) + "/content"
			out.ContentPath = &path
		}
	}
	if m.Width > 0 {
		w := m.Width
		out.Width = &w
	}
	if m.Height > 0 {
		h := m.Height
		out.Height = &h
	}
	if m.ThumbnailURL != "" {
		url, expires := m.ThumbnailURL, m.ThumbnailExpiresAt.UTC()
		out.ThumbnailUrl, out.ThumbnailExpiresAt = &url, &expires
	}
	return out
}

// searchDecoder performs single-pass RFC 8259 decoding and OpenAPI
// SearchRequest validation directly into retrieval.Request, avoiding the
// intermediate map[string]any -> json.Marshal -> transport.SearchRequest ->
// metadata json.Marshal/Unmarshal round-trips.
type searchDecoder struct {
	jsonScanner
	// rawStr aliases data as a single immutable string for bounded payloads so
	// unescaped decoded strings slice without per-string heap allocations.
	rawStr           string
	sawOverflowFloat bool
}

// decodeSearchRequest parses and validates one SearchRequest payload directly
// into retrieval.Request, preserving exact OpenAPI SearchRequest, SearchFilter,
// and MetadataFilter schema semantics and malformed_json-over-invalid_schema
// error precedence.
func decodeSearchRequest(raw []byte) (retrieval.Request, error) {
	d := searchDecoder{jsonScanner: jsonScanner{data: raw}}
	if len(raw) <= searchDecodeAliasMaxBytes {
		d.rawStr = string(raw)
	}
	q, err := d.parseSearchRequest()
	if err != nil {
		if errors.Is(err, errMalformedJSON) || !json.Valid(raw) {
			return retrieval.Request{}, publicerr.MalformedJson
		}
		return retrieval.Request{}, publicerr.InvalidSchema
	}
	d.skipWS()
	if d.pos != len(raw) {
		return retrieval.Request{}, publicerr.MalformedJson
	}
	if d.sawOverflowFloat {
		for _, m := range q.Metadata {
			for _, v := range m.AnyOf {
				if _, overflow := v.(json.Number); overflow {
					return retrieval.Request{}, publicerr.InvalidQuery
				}
			}
		}
	}
	return q, nil
}

func (d *searchDecoder) decodeOwnedString() (string, error) {
	quoteStart := d.pos
	raw, escaped, err := d.scanString()
	if err != nil {
		return "", err
	}
	if !escaped {
		if d.rawStr != "" {
			return d.rawStr[quoteStart+1 : d.pos-1], nil
		}
		return string(raw), nil
	}
	var out string
	if err := json.Unmarshal(d.data[quoteStart:d.pos], &out); err != nil {
		return "", errMalformedJSON
	}
	return out, nil
}

func (d *searchDecoder) decodeBoundedString(maxRunes int) (string, error) {
	if d.pos >= len(d.data) {
		return "", errMalformedJSON
	}
	if d.data[d.pos] != '"' {
		return "", publicerr.InvalidSchema
	}
	v, err := d.decodeOwnedString()
	if err != nil {
		return "", err
	}
	if len(v) == 0 {
		return "", publicerr.InvalidSchema
	}
	if maxRunes > 0 && len(v) > maxRunes && utf8.RuneCountInString(v) > maxRunes {
		return "", publicerr.InvalidSchema
	}
	return v, nil
}

func (d *searchDecoder) parseSearchRequest() (retrieval.Request, error) {
	d.skipWS()
	if d.pos >= len(d.data) {
		return retrieval.Request{}, errMalformedJSON
	}
	if d.data[d.pos] != '{' {
		return retrieval.Request{}, publicerr.InvalidSchema
	}
	d.pos++
	d.skipWS()
	if d.pos >= len(d.data) {
		return retrieval.Request{}, errMalformedJSON
	}
	if d.data[d.pos] == '}' {
		d.pos++
		return retrieval.Request{}, publicerr.InvalidSchema
	}

	const (
		reqQuery uint16 = 1 << iota
		reqCorpusIDs
		reqMode
		reqProfile
		reqLimit
		reqEvalPlugin
		reqEvalSpace
		reqFilter
		reqQueryBlobID
		reqIncludeMedia
	)
	q := retrieval.Request{Mode: "hybrid", Limit: 10}
	var (
		seen    uint16
		invalid uint16
	)

	for {
		key, err := d.scanKey()
		if err != nil {
			return retrieval.Request{}, err
		}
		if err := d.expectColon(); err != nil {
			return retrieval.Request{}, err
		}
		valStart := d.pos
		var bit uint16
		switch string(key) {
		case "query":
			bit = reqQuery
			var v string
			v, err = d.decodeBoundedString(maxSearchQueryCodepoints)
			if err == nil {
				q.Query = v
			}
		case "query_blob_id":
			bit = reqQueryBlobID
			var v string
			v, err = d.decodeBoundedString(maxSearchQueryBlobID)
			if err == nil {
				q.QueryBlobID = v
			}
		case "include_media":
			bit = reqIncludeMedia
			var v bool
			v, err = d.parseBool()
			if err == nil {
				q.IncludeMedia = v
			}
		case "corpus_ids":
			bit = reqCorpusIDs
			var ids []string
			ids, err = d.parseUniqueStrings(maxSearchCorpora, 0)
			if err == nil {
				q.CorpusIDs = ids
			}
		case "mode":
			bit = reqMode
			var mode string
			mode, err = d.parseSearchMode()
			if err == nil {
				q.Mode = mode
			}
		case "profile":
			bit = reqProfile
			var v string
			v, err = d.decodeBoundedString(0)
			if err == nil {
				q.Profile = v
			}
		case "limit":
			bit = reqLimit
			var lim int
			lim, err = d.parseSearchLimit()
			if err == nil {
				q.Limit = lim
			}
		case "evaluation_plugin":
			bit = reqEvalPlugin
			var v string
			v, err = d.decodeBoundedString(0)
			if err == nil {
				q.EvaluationPlugin = v
			}
		case "evaluation_space":
			bit = reqEvalSpace
			var v string
			v, err = d.decodeBoundedString(0)
			if err == nil {
				q.Space = v
			}
		case "filter":
			bit = reqFilter
			var f parsedSearchFilter
			f, err = d.parseSearchFilter()
			if err == nil {
				q.SourceNamespaces = f.sourceNamespaces
				q.RecordIDs = f.recordIDs
				q.VersionIDs = f.versionIDs
				q.Modalities = f.modalities
				q.Metadata = f.metadata
			}
		default:
			return retrieval.Request{}, publicerr.InvalidSchema
		}
		if err != nil {
			if !errors.Is(err, publicerr.InvalidSchema) {
				return retrieval.Request{}, err
			}
			// Preserve last-value-wins semantics on duplicate keys while still
			// validating RFC 8259 JSON syntax of the skipped value.
			d.pos = valStart
			if skipErr := d.skipValue(); skipErr != nil {
				return retrieval.Request{}, skipErr
			}
			seen |= bit
			invalid |= bit
		} else {
			seen |= bit
			invalid &^= bit
		}

		d.skipWS()
		if d.pos >= len(d.data) {
			return retrieval.Request{}, errMalformedJSON
		}
		if d.data[d.pos] == ',' {
			d.pos++
			d.skipWS()
			continue
		}
		if d.data[d.pos] == '}' {
			d.pos++
			break
		}
		return retrieval.Request{}, errMalformedJSON
	}

	// corpus_ids and exactly one of query and query_blob_id.
	if invalid != 0 || seen&reqCorpusIDs == 0 || (seen&reqQuery == 0) == (seen&reqQueryBlobID == 0) {
		return retrieval.Request{}, publicerr.InvalidSchema
	}
	return q, nil
}

func (d *searchDecoder) parseBool() (bool, error) {
	if d.pos >= len(d.data) {
		return false, errMalformedJSON
	}
	switch rest := d.data[d.pos:]; {
	case len(rest) >= 4 && string(rest[:4]) == "true":
		d.pos += 4
		return true, nil
	case len(rest) >= 5 && string(rest[:5]) == "false":
		d.pos += 5
		return false, nil
	case rest[0] == 't' || rest[0] == 'f':
		return false, errMalformedJSON
	}
	return false, publicerr.InvalidSchema
}

// parseModalities reads SearchFilter.modalities: distinct known modalities.
func (d *searchDecoder) parseModalities() ([]string, error) {
	out, err := d.parseUniqueStrings(maxSearchModalities, 0)
	if err != nil {
		return nil, err
	}
	for _, m := range out {
		switch m {
		case "text", "image", "audio", "video":
		default:
			return nil, publicerr.InvalidSchema
		}
	}
	return out, nil
}

func (d *searchDecoder) parseSearchMode() (string, error) {
	if d.pos >= len(d.data) {
		return "", errMalformedJSON
	}
	if d.data[d.pos] != '"' {
		return "", publicerr.InvalidSchema
	}
	v, err := d.decodeOwnedString()
	if err != nil {
		return "", err
	}
	switch v {
	case "lexical":
		return "lexical", nil
	case "semantic":
		return "semantic", nil
	case "hybrid":
		return "hybrid", nil
	default:
		return "", publicerr.InvalidSchema
	}
}

func (d *searchDecoder) parseSearchLimit() (int, error) {
	if d.pos >= len(d.data) {
		return 0, errMalformedJSON
	}
	c := d.data[d.pos]
	if c != '-' && (c < '0' || c > '9') {
		return 0, publicerr.InvalidSchema
	}
	start := d.pos
	if err := d.skipNumber(); err != nil {
		return 0, err
	}
	raw := d.data[start:d.pos]
	// OpenAPI requires integer 1..50; transport.SearchRequest.Limit (*int)
	// also rejects fractional/exponential forms such as 10.0 or 1e1.
	if len(raw) == 0 || len(raw) > 2 || raw[0] < '1' || raw[0] > '9' {
		return 0, publicerr.InvalidSchema
	}
	v := int(raw[0] - '0')
	if len(raw) == 2 {
		if raw[1] < '0' || raw[1] > '9' {
			return 0, publicerr.InvalidSchema
		}
		v = v*10 + int(raw[1]-'0')
	}
	if v < 1 || v > maxSearchLimit {
		return 0, publicerr.InvalidSchema
	}
	return v, nil
}

func (d *searchDecoder) parseUniqueStrings(maxItems, maxRunes int) ([]string, error) {
	if d.pos >= len(d.data) {
		return nil, errMalformedJSON
	}
	if d.data[d.pos] != '[' {
		return nil, publicerr.InvalidSchema
	}
	d.pos++
	d.skipWS()
	if d.pos >= len(d.data) {
		return nil, errMalformedJSON
	}
	if d.data[d.pos] == ']' {
		d.pos++
		return nil, publicerr.InvalidSchema
	}

	initCap := min(maxItems, 16)
	out := make([]string, 0, initCap)
	var seen map[string]struct{}
	for {
		v, err := d.decodeBoundedString(maxRunes)
		if err != nil {
			return nil, err
		}
		if len(out) >= maxItems {
			return nil, publicerr.InvalidSchema
		}
		if seen != nil {
			if _, dup := seen[v]; dup {
				return nil, publicerr.InvalidSchema
			}
			seen[v] = struct{}{}
		} else if len(out) < 16 {
			if slices.Contains(out, v) {
				return nil, publicerr.InvalidSchema
			}
		} else {
			seen = make(map[string]struct{}, maxItems)
			for _, existing := range out {
				seen[existing] = struct{}{}
			}
			if _, dup := seen[v]; dup {
				return nil, publicerr.InvalidSchema
			}
			seen[v] = struct{}{}
		}
		out = append(out, v)

		d.skipWS()
		if d.pos >= len(d.data) {
			return nil, errMalformedJSON
		}
		if d.data[d.pos] == ',' {
			d.pos++
			d.skipWS()
			continue
		}
		if d.data[d.pos] == ']' {
			d.pos++
			return out, nil
		}
		return nil, errMalformedJSON
	}
}

type parsedSearchFilter struct {
	sourceNamespaces []string
	recordIDs        []string
	versionIDs       []string
	modalities       []string
	metadata         []corpus.MetadataFilter
}

func (d *searchDecoder) parseSearchFilter() (parsedSearchFilter, error) {
	if d.pos >= len(d.data) {
		return parsedSearchFilter{}, errMalformedJSON
	}
	if d.data[d.pos] != '{' {
		return parsedSearchFilter{}, publicerr.InvalidSchema
	}
	d.pos++
	d.skipWS()
	if d.pos >= len(d.data) {
		return parsedSearchFilter{}, errMalformedJSON
	}
	if d.data[d.pos] == '}' {
		d.pos++
		// SearchFilter requires minProperties: 1.
		return parsedSearchFilter{}, publicerr.InvalidSchema
	}

	const (
		fltSourceNamespaces uint8 = 1 << iota
		fltRecordIDs
		fltVersionIDs
		fltMetadata
		fltModalities
	)
	var (
		out     parsedSearchFilter
		seen    uint8
		invalid uint8
	)
	for {
		key, err := d.scanKey()
		if err != nil {
			return parsedSearchFilter{}, err
		}
		if err := d.expectColon(); err != nil {
			return parsedSearchFilter{}, err
		}
		valStart := d.pos
		var bit uint8
		switch string(key) {
		case "source_namespaces":
			bit = fltSourceNamespaces
			var ns []string
			ns, err = d.parseUniqueStrings(maxSearchFilterStrings, maxSearchFilterStringLen)
			if err == nil {
				out.sourceNamespaces = ns
			}
		case "record_ids":
			bit = fltRecordIDs
			var ids []string
			ids, err = d.parseUniqueStrings(maxSearchFilterStrings, maxSearchFilterStringLen)
			if err == nil {
				out.recordIDs = ids
			}
		case "version_ids":
			bit = fltVersionIDs
			var ids []string
			ids, err = d.parseUniqueStrings(maxSearchFilterStrings, maxSearchFilterStringLen)
			if err == nil {
				out.versionIDs = ids
			}
		case "modalities":
			bit = fltModalities
			var ms []string
			ms, err = d.parseModalities()
			if err == nil {
				out.modalities = ms
			}
		case "metadata":
			bit = fltMetadata
			var md []corpus.MetadataFilter
			md, err = d.parseMetadataFilters()
			if err == nil {
				out.metadata = md
			}
		default:
			return parsedSearchFilter{}, publicerr.InvalidSchema
		}
		if err != nil {
			if !errors.Is(err, publicerr.InvalidSchema) {
				return parsedSearchFilter{}, err
			}
			d.pos = valStart
			if skipErr := d.skipValue(); skipErr != nil {
				return parsedSearchFilter{}, skipErr
			}
			seen |= bit
			invalid |= bit
		} else {
			seen |= bit
			invalid &^= bit
		}

		d.skipWS()
		if d.pos >= len(d.data) {
			return parsedSearchFilter{}, errMalformedJSON
		}
		if d.data[d.pos] == ',' {
			d.pos++
			d.skipWS()
			continue
		}
		if d.data[d.pos] == '}' {
			d.pos++
			break
		}
		return parsedSearchFilter{}, errMalformedJSON
	}

	if invalid != 0 || seen == 0 {
		return parsedSearchFilter{}, publicerr.InvalidSchema
	}
	return out, nil
}

func (d *searchDecoder) parseMetadataFilters() ([]corpus.MetadataFilter, error) {
	if d.pos >= len(d.data) {
		return nil, errMalformedJSON
	}
	if d.data[d.pos] != '[' {
		return nil, publicerr.InvalidSchema
	}
	d.pos++
	d.skipWS()
	if d.pos >= len(d.data) {
		return nil, errMalformedJSON
	}
	if d.data[d.pos] == ']' {
		d.pos++
		return nil, publicerr.InvalidSchema
	}

	out := make([]corpus.MetadataFilter, 0, 4)
	for {
		f, err := d.parseMetadataFilter()
		if err != nil {
			return nil, err
		}
		if len(out) >= maxSearchMetadataFilters {
			return nil, publicerr.InvalidSchema
		}
		out = append(out, f)

		d.skipWS()
		if d.pos >= len(d.data) {
			return nil, errMalformedJSON
		}
		if d.data[d.pos] == ',' {
			d.pos++
			d.skipWS()
			continue
		}
		if d.data[d.pos] == ']' {
			d.pos++
			return out, nil
		}
		return nil, errMalformedJSON
	}
}

func (d *searchDecoder) parseMetadataFilter() (corpus.MetadataFilter, error) {
	if d.pos >= len(d.data) {
		return corpus.MetadataFilter{}, errMalformedJSON
	}
	if d.data[d.pos] != '{' {
		return corpus.MetadataFilter{}, publicerr.InvalidSchema
	}
	d.pos++
	d.skipWS()
	if d.pos >= len(d.data) {
		return corpus.MetadataFilter{}, errMalformedJSON
	}
	if d.data[d.pos] == '}' {
		d.pos++
		return corpus.MetadataFilter{}, publicerr.InvalidSchema
	}

	const (
		mdField uint8 = 1 << iota
		mdAnyOf
		mdGte
		mdLte
	)
	var (
		out     corpus.MetadataFilter
		seen    uint8
		invalid uint8
	)
	for {
		key, err := d.scanKey()
		if err != nil {
			return corpus.MetadataFilter{}, err
		}
		if err := d.expectColon(); err != nil {
			return corpus.MetadataFilter{}, err
		}
		valStart := d.pos
		var bit uint8
		switch string(key) {
		case "field":
			bit = mdField
			var v string
			v, err = d.decodeBoundedString(0)
			if err == nil && !isValidMetadataFieldName(v) {
				err = publicerr.InvalidSchema
			}
			if err == nil {
				out.Field = v
			}
		case "any_of":
			bit = mdAnyOf
			var vals []any
			vals, err = d.parseMetadataAnyOf()
			if err == nil {
				out.AnyOf = vals
			}
		case "gte":
			bit = mdGte
			var v string
			v, err = d.parseRFC3339String()
			if err == nil {
				out.Gte = v
			}
		case "lte":
			bit = mdLte
			var v string
			v, err = d.parseRFC3339String()
			if err == nil {
				out.Lte = v
			}
		default:
			return corpus.MetadataFilter{}, publicerr.InvalidSchema
		}
		if err != nil {
			if !errors.Is(err, publicerr.InvalidSchema) {
				return corpus.MetadataFilter{}, err
			}
			d.pos = valStart
			if skipErr := d.skipValue(); skipErr != nil {
				return corpus.MetadataFilter{}, skipErr
			}
			seen |= bit
			invalid |= bit
		} else {
			seen |= bit
			invalid &^= bit
		}

		d.skipWS()
		if d.pos >= len(d.data) {
			return corpus.MetadataFilter{}, errMalformedJSON
		}
		if d.data[d.pos] == ',' {
			d.pos++
			d.skipWS()
			continue
		}
		if d.data[d.pos] == '}' {
			d.pos++
			break
		}
		return corpus.MetadataFilter{}, errMalformedJSON
	}

	const conditionBits = mdAnyOf | mdGte | mdLte
	if invalid != 0 || seen&mdField == 0 || seen&conditionBits == 0 {
		return corpus.MetadataFilter{}, publicerr.InvalidSchema
	}
	return out, nil
}

func (d *searchDecoder) parseMetadataAnyOf() ([]any, error) {
	if d.pos >= len(d.data) {
		return nil, errMalformedJSON
	}
	if d.data[d.pos] != '[' {
		return nil, publicerr.InvalidSchema
	}
	d.pos++
	d.skipWS()
	if d.pos >= len(d.data) {
		return nil, errMalformedJSON
	}
	if d.data[d.pos] == ']' {
		d.pos++
		return nil, publicerr.InvalidSchema
	}

	out := make([]any, 0, 4)
	for {
		if d.pos >= len(d.data) {
			return nil, errMalformedJSON
		}
		if len(out) >= maxSearchMetadataValues {
			return nil, publicerr.InvalidSchema
		}
		var elem any
		switch d.data[d.pos] {
		case '"':
			v, err := d.decodeBoundedString(maxSearchFilterStringLen)
			if err != nil {
				return nil, err
			}
			elem = v
		case 't':
			if d.pos+4 <= len(d.data) && string(d.data[d.pos:d.pos+4]) == "true" {
				d.pos += 4
				elem = true
			} else {
				return nil, errMalformedJSON
			}
		case 'f':
			if d.pos+5 <= len(d.data) && string(d.data[d.pos:d.pos+5]) == "false" {
				d.pos += 5
				elem = false
			} else {
				return nil, errMalformedJSON
			}
		case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
			numStart := d.pos
			if err := d.skipNumber(); err != nil {
				return nil, err
			}
			var numStr string
			if d.rawStr != "" {
				numStr = d.rawStr[numStart:d.pos]
			} else {
				numStr = string(d.data[numStart:d.pos])
			}
			f, err := strconv.ParseFloat(numStr, 64)
			if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
				d.sawOverflowFloat = true
				elem = json.Number(numStr)
			} else {
				elem = f
			}
		case 'n', '{', '[':
			return nil, publicerr.InvalidSchema
		default:
			return nil, errMalformedJSON
		}
		out = append(out, elem)

		d.skipWS()
		if d.pos >= len(d.data) {
			return nil, errMalformedJSON
		}
		if d.data[d.pos] == ',' {
			d.pos++
			d.skipWS()
			continue
		}
		if d.data[d.pos] == ']' {
			d.pos++
			return out, nil
		}
		return nil, errMalformedJSON
	}
}

func (d *searchDecoder) parseRFC3339String() (string, error) {
	if d.pos >= len(d.data) {
		return "", errMalformedJSON
	}
	if d.data[d.pos] != '"' {
		return "", publicerr.InvalidSchema
	}
	v, err := d.decodeOwnedString()
	if err != nil {
		return "", err
	}
	normalized, ok := parseStrictRFC3339(v)
	if !ok {
		return "", publicerr.InvalidSchema
	}
	return normalized, nil
}

// parseStrictRFC3339 validates and canonicalizes an RFC 3339 timestamp with the
// exact same rules as time.Time.UnmarshalJSON + time.Time.MarshalJSON.
func parseStrictRFC3339(v string) (string, bool) {
	if len(v) < 20 || len(v) > 64 {
		return "", false
	}
	var buf [66]byte
	buf[0] = '"'
	n := copy(buf[1:], v)
	buf[n+1] = '"'
	var ts time.Time
	if err := ts.UnmarshalJSON(buf[:n+2]); err != nil {
		return "", false
	}
	if len(v) == 20 && v[19] == 'Z' {
		return v, true
	}
	return ts.Format(time.RFC3339Nano), true
}

// isValidMetadataFieldName matches OpenAPI's ^(metadata\.)?[a-z][a-z0-9_]{0,63}$.
func isValidMetadataFieldName(s string) bool {
	s = strings.TrimPrefix(s, "metadata.")
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	if s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_') {
			return false
		}
	}
	return true
}

// usageToTransport is what a search spent, with each phase in whole
// milliseconds, rounded down.
func usageToTransport(u retrieval.Usage) *transport.SearchUsage {
	// A search that ranked nothing spent no round, and the contract requires
	// at least one: its phases reach the Server-Timing header only.
	if u.Rounds == 0 {
		return nil
	}
	ph := u.Phases
	profiles := make([]transport.SearchProfileUsage, 0, len(u.Profiles))
	for _, p := range u.Profiles {
		profiles = append(profiles, transport.SearchProfileUsage{Profile: p.Profile, PluginVersion: p.PluginVersion, Rounds: p.Rounds, PaidCalls: p.PaidCalls, CostCents: float32(p.CostCents)})
	}
	out := &transport.SearchUsage{Rounds: u.Rounds, ElapsedMs: int(u.Elapsed.Milliseconds()), PaidCalls: u.PaidCalls, CostCents: float32(u.CostCents),
		Phases: &transport.SearchPhases{RoutingMs: int(ph.Routing.Milliseconds()), CoverageMs: int(ph.Coverage.Milliseconds()), PluginRoundsMs: int(ph.PluginRounds.Milliseconds()),
			QueryEncodingMs: int(ph.QueryEncoding.Milliseconds()), IndexQueryMs: int(ph.IndexQuery.Milliseconds()), HydrationMs: int(ph.Hydration.Milliseconds())}}
	if len(profiles) > 0 {
		out.Profiles = &profiles
	}
	return out
}

// requestTiming is what the search handler spent around retrieval: queue is
// the wait for a search admission slot, app the handler's wall time from the
// request's arrival to its headers, the body read and decoded, the queue,
// retrieval and the answer's mapping included. app minus queue and the phases
// approximates the time no phase names; the client's time minus app is the
// answer's encoding and the network.
type requestTiming struct {
	queue, app time.Duration
}

// serverTiming renders the phases, then the handler's queue and app times, as
// a Server-Timing header value, each metric in milliseconds with microsecond
// precision. It carries numbers only, never request content.
func serverTiming(p retrieval.Phases, t requestTiming) string {
	metrics := [...]struct {
		name string
		d    time.Duration
	}{{"routing", p.Routing}, {"coverage", p.Coverage}, {"plugin", p.PluginRounds}, {"encode", p.QueryEncoding}, {"index", p.IndexQuery}, {"hydrate", p.Hydration}, {"queue", t.queue}, {"app", t.app}}
	b := make([]byte, 0, 160)
	for i, m := range metrics {
		if i > 0 {
			b = append(b, ", "...)
		}
		b = append(b, m.name...)
		b = append(b, ";dur="...)
		b = strconv.AppendFloat(b, float64(m.d.Microseconds())/1000, 'f', -1, 64)
	}
	return string(b)
}

// searchProfiles lists the search profiles this deployment answers.
func (a *API) searchProfiles(w http.ResponseWriter, scope corpus.Scope) {
	profiles, err := a.Retrieval.ProfilesScoped(scope)
	if err != nil {
		writeError(w, publicerr.Forbidden, nil)
		return
	}
	out := transport.SearchProfileList{Items: []transport.SearchProfileDescription{}}
	for _, p := range profiles {
		latency, cost := p.MaxLatencyMS, float32(p.MaxCostCents)
		item := transport.SearchProfileDescription{Name: p.Name, FullName: p.FullName, Aliases: p.Aliases, Description: optionalString(p.Description), MaxLatencyMs: &latency, MaxCostCents: &cost}
		item.Provider.Kind = transport.SearchProfileDescriptionProviderKindPlugin
		item.Provider.PluginId, item.Provider.PluginVersion = optionalString(p.PluginID), optionalString(p.PluginVersion)
		out.Items = append(out.Items, item)
	}
	send(w, 200, out)
}
