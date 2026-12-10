package plugins

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

// Routes of the ingestion Contribution (Plugin API 0.6).
const (
	SegmentAndEmbedRoute = "/v0/contributions/ingestion/segment_and_embed"
	EmbedQueryRoute      = "/v0/contributions/ingestion/embed_query"
)

// Issue codes for ingestion answers.
const (
	CodeOffsetOutOfRange       = "offset_out_of_range"
	CodeEmptySegment           = "empty_segment"
	CodeDuplicateSegment       = "duplicate_segment"
	CodeDuplicateSourceRange   = "duplicate_source_range"
	CodeSourceRangeOrder       = "source_range_order"
	CodeSourceRangeAnchor      = "source_range_anchor_mismatch"
	CodeSourceRangeEmpty       = "empty_source_range"
	CodeSourceRangeTooLarge    = "source_range_too_large"
	CodePackedTextTooLarge     = "packed_text_too_large"
	CodeTooManySourceRanges    = "too_many_source_ranges"
	CodeInvalidSourceSeparator = "invalid_source_separator"
	CodeMultiPartUnsupported   = "multi_part_segments_unsupported"
	CodeTooManySegments        = "too_many_segments"
	CodeMissingVector          = "missing_vector"
	CodeUnrequestedSpace       = "unrequested_space"
	CodeDimensionMismatch      = "dimension_mismatch"
	CodeInvalidVector          = "invalid_vector"
	CodeInvalidLexicalText     = "invalid_lexical_text"
	CodeLexicalTextTooLarge    = "lexical_text_too_large"
	CodeProvenanceTooLarge     = "provenance_too_large"
	CodeInvalidProvenance      = "invalid_provenance"
	CodeInvalidRegion          = "invalid_region"
	CodeMultimodalUnsupported  = "multimodal_ingestion_unsupported"
	CodeInvalidTemporal        = "invalid_temporal"
	CodeInvalidModality        = "invalid_modality"
)

// Bounds of one segment of a segment_and_embed answer.
const (
	MaxLexicalTextRunes     = 16384
	MaxProvenanceBytes      = 4 << 10
	MaxSourceRanges         = 256
	MaxSourceRangeRunes     = 4096
	MaxPackedTextRunes      = 16384
	MaxSourceSeparatorRunes = 16
	// EmbedQueryMaxResponseBytes bounds an embed_query answer: one vector of
	// at most 4096 numbers.
	EmbedQueryMaxResponseBytes = 1 << 20
)

// SpaceKey is the identity of a declared vector space: its id and its
// version. Vectors of another version belong to another space.
func SpaceKey(id, version string) string { return id + "@" + version }

// SpaceManifest is the registry's description of a declared space: its
// identity, owner and properties as canonical JSON. It excludes the owner's
// version, which may change while the space stays the same.
func SpaceManifest(pluginID, id string, s VectorSpace) json.RawMessage {
	b, _ := json.Marshal(map[string]any{"space": id, "version": s.Version, "owner": pluginID, "model": s.Model,
		"dimensions": s.Dimensions, "metric": s.Metric, "indexes": s.Indexes, "query_modalities": s.QueryModalities})
	return b
}

// IngestionMaxResponseBytes is the declared max_response_bytes of the
// ingestion Contribution, capped by EngineMaxResponseBytes.
func IngestionMaxResponseBytes(m *Manifest) int {
	limit := EngineMaxResponseBytes
	if m != nil && m.Contributions.Ingestion != nil && m.Contributions.Ingestion.Limits.MaxResponseBytes > 0 {
		limit = m.Contributions.Ingestion.Limits.MaxResponseBytes
	}
	return min(limit, EngineMaxResponseBytes)
}

// IngestionMaxSegments is the declared max_segments (or its default).
func IngestionMaxSegments(m *Manifest) int {
	if m != nil && m.Contributions.Ingestion != nil && m.Contributions.Ingestion.Limits.MaxSegments > 0 {
		return m.Contributions.Ingestion.Limits.MaxSegments
	}
	return DefaultMaxSegments
}

// IngestionPart is one text Part of a segment_and_embed request.
type IngestionPart struct {
	Key  string `json:"key"`
	Role string `json:"role"`
	Text string `json:"text"`
}

// IngestionBlobPart is one verified Blob Part passed by reference to a
// multimodal ingestion plugin (Plugin API 0.20).
type IngestionBlobPart struct {
	Key       string              `json:"key"`
	Role      string              `json:"role"`
	BlobID    string              `json:"blob_id"`
	MediaType string              `json:"media_type"`
	SizeBytes int64               `json:"size_bytes"`
	SHA256    string              `json:"sha256"`
	Reference NormalizerReference `json:"reference"`
	// Width and Height are the intrinsic pixel dimensions of an image Blob
	// Part when known (Plugin API 0.23, multimodal_query); only sent to a
	// plugin that speaks it.
	Width  int `json:"width,omitempty"`
	Height int `json:"height,omitempty"`
}

// TemporalAnchor is the temporal anchor of a video or audio segment
// (Plugin API 0.23): an instant or a window in integer milliseconds.
type TemporalAnchor struct {
	Unit              string `json:"unit"`
	StartMS           int64  `json:"start_ms"`
	EndMS             int64  `json:"end_ms"`
	FrameIndex        *int64 `json:"frame_index,omitempty"`
	DerivativeVariant string `json:"derivative_variant,omitempty"`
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

// SourceRange identifies one non-empty Unicode code point slice of a request
// Part. Ranges in one segment are listed in the request's reading order.
type SourceRange struct {
	PartKey string `json:"part_key"`
	Start   int    `json:"start"`
	End     int    `json:"end"`
}

// IngestionRequestView is what output validation needs from a
// segment_and_embed request: the Parts and the requested spaces.
type IngestionRequestView struct {
	Parts     []IngestionPart       `json:"parts"`
	BlobParts []IngestionBlobPart   `json:"blob_parts,omitempty"`
	Spaces    []string              `json:"spaces"`
	Page      *IngestionPageRequest `json:"page,omitempty"`
}

// IngestionPageRequest bounds one call without bounding the item's coverage.
type IngestionPageRequest struct {
	Start       int `json:"start"`
	MaxSegments int `json:"max_segments"`
}

// ViewIngestionRequest reads a segment_and_embed request body.
func ViewIngestionRequest(request []byte) (IngestionRequestView, error) {
	var view IngestionRequestView
	err := json.Unmarshal(request, &view)
	return view, err
}

// IngestionSegment is one decoded segment of a valid answer. Offsets are
// Unicode code points in the Part text, or [0, 0) with Region for a Blob Part.
type IngestionSegment struct {
	PartKey         string               `json:"part_key"`
	Start           int                  `json:"start"`
	End             int                  `json:"end"`
	SourceRanges    []SourceRange        `json:"source_ranges,omitempty"`
	SourceSeparator string               `json:"source_separator,omitempty"`
	Vectors         map[string][]float32 `json:"vectors"`
	LexicalText     string               `json:"lexical_text,omitempty"`
	Region          *ImageRegion         `json:"region,omitempty"`
	Modality        string               `json:"modality,omitempty"`
	Temporal        *TemporalAnchor      `json:"temporal,omitempty"`
	Provenance      json.RawMessage      `json:"provenance,omitempty"`
}

// IngestionAnswer is a decoded segment_and_embed answer.
type IngestionAnswer struct {
	Segments  []IngestionSegment `json:"segments"`
	NextStart *int               `json:"next_start,omitempty"`
}

// CheckSegmentAndEmbedOutput judges a 200 segment_and_embed answer exactly as
// the engine does before it stores anything: the response bound, the
// response schema (unknown fields rejected), then the segment rules: a Part
// of the request, offsets inside its text, an empty segment only beside a
// title Part, no duplicate, at most max_segments, exactly one vector per
// requested space with the declared dimensions and finite values, and
// bounded lexical text and provenance.
func CheckSegmentAndEmbedOutput(raw []byte, request IngestionRequestView, m *Manifest) []Issue {
	_, issues := CheckAndDecodeSegmentAndEmbed(raw, request, m)
	return issues
}

// CheckAndDecodeSegmentAndEmbed validates the response and returns the decoded
// answer only when every schema and contract check succeeds.
func CheckAndDecodeSegmentAndEmbed(raw []byte, request IngestionRequestView, m *Manifest) (IngestionAnswer, []Issue) {
	if limit := IngestionMaxResponseBytes(m); len(raw) > limit {
		return IngestionAnswer{}, []Issue{{Code: CodeResponseTooLarge, Message: fmt.Sprintf("the response is %d bytes; the limit is %d (declared max_response_bytes, capped by the engine at %d)", len(raw), limit, EngineMaxResponseBytes)}}
	}
	answer, masks, ok := decodeSegmentAndEmbedStrict(raw, m)
	if !ok {
		if issues := ValidateDocument("ingestion-segment-and-embed-response.schema.json", raw); len(issues) > 0 {
			return IngestionAnswer{}, issues
		}
		if err := json.Unmarshal(raw, &answer); err != nil {
			return IngestionAnswer{}, []Issue{{Code: CodeSchema, Path: "/segments", Message: err.Error()}}
		}
		var wire struct {
			Segments []map[string]json.RawMessage `json:"segments"`
		}
		if err := json.Unmarshal(raw, &wire); err != nil {
			return IngestionAnswer{}, []Issue{{Code: CodeSchema, Path: "/segments", Message: err.Error()}}
		}
		masks = make([]segmentFieldMask, len(answer.Segments))
		for i := range answer.Segments {
			if i < len(wire.Segments) {
				if _, ok := wire.Segments[i]["source_ranges"]; ok {
					masks[i] |= fieldSourceRanges
				}
				if _, ok := wire.Segments[i]["source_separator"]; ok {
					masks[i] |= fieldSourceSeparator
				}
				if _, ok := wire.Segments[i]["region"]; ok {
					masks[i] |= fieldRegion
				}
				if _, ok := wire.Segments[i]["modality"]; ok {
					masks[i] |= fieldModality
				}
				if _, ok := wire.Segments[i]["temporal"]; ok {
					masks[i] |= fieldTemporal
				}
			}
		}
	}
	var issues []Issue
	partOrder := make(map[string]int, len(request.Parts))
	if limit := IngestionMaxSegments(m); len(answer.Segments) > limit {
		issues = append(issues, Issue{Code: CodeTooManySegments, Path: "/segments",
			Message: fmt.Sprintf("%d segments; the manifest declares at most %d (limits.max_segments)", len(answer.Segments), limit)})
	}
	parts := make(map[string]int, len(request.Parts))
	var blobParts map[string]bool
	if len(request.BlobParts) > 0 {
		blobParts = make(map[string]bool, len(request.BlobParts))
	}
	hasTitle := false
	keys := make([]string, 0, len(request.Parts)+len(request.BlobParts))
	for i, p := range request.Parts {
		parts[p.Key] = utf8.RuneCountInString(p.Text)
		partOrder[p.Key] = i
		keys = append(keys, p.Key)
		if p.Role == "title" {
			hasTitle = true
		}
	}
	for _, bp := range request.BlobParts {
		blobParts[bp.Key] = true
		keys = append(keys, bp.Key)
	}
	seen := make(map[string]int, len(answer.Segments))
	speaksMultimodalQuery := manifestSpeaks(m, FeatureMultimodalQuery)
	speaksMultiPart := manifestSpeaks(m, FeatureMultiPartSegments)
	speaksMultimodalIngest := manifestSpeaks(m, FeatureMultimodalIngestion)
	for i, s := range answer.Segments {
		// The segment path is built only when an issue reports it.
		path := func() string { return "/segments/" + strconv.Itoa(i) }
		mask := masks[i]
		rangesPresent := mask&fieldSourceRanges != 0
		separatorPresent := mask&fieldSourceSeparator != 0
		regionPresent := mask&fieldRegion != 0
		if mask&fieldModality != 0 && !speaksMultimodalQuery {
			issues = append(issues, Issue{Code: CodeMultimodalUnsupported, Path: path() + "/modality",
				Message: fmt.Sprintf("modality requires Plugin API %s or later", FeatureSince(FeatureMultimodalQuery))})
		}
		if mask&fieldTemporal != 0 && !speaksMultimodalQuery {
			issues = append(issues, Issue{Code: CodeMultimodalUnsupported, Path: path() + "/temporal",
				Message: fmt.Sprintf("temporal requires Plugin API %s or later", FeatureSince(FeatureMultimodalQuery))})
		}
		if (rangesPresent || separatorPresent) && !speaksMultiPart {
			field := "source_ranges"
			if !rangesPresent {
				field = "source_separator"
			}
			issues = append(issues, Issue{Code: CodeMultiPartUnsupported, Path: path() + "/" + field,
				Message: fmt.Sprintf("%s requires Plugin API %s or later", field, FeatureSince(FeatureMultiPartSegments))})
		}
		if regionPresent && !speaksMultimodalIngest {
			issues = append(issues, Issue{Code: CodeMultimodalUnsupported, Path: path() + "/region",
				Message: fmt.Sprintf("region requires Plugin API %s or later", FeatureSince(FeatureMultimodalIngestion))})
		}
		length, known := parts[s.PartKey]
		isBlob := blobParts[s.PartKey]
		switch {
		case !known && !isBlob:
			issues = append(issues, Issue{Code: CodeUnknownPartKey, Path: path() + "/part_key",
				Message: fmt.Sprintf("Part key %q is not a Part of the request (Parts: %v)", s.PartKey, keys)})
		case isBlob:
			if !speaksMultimodalIngest {
				issues = append(issues, Issue{Code: CodeMultimodalUnsupported, Path: path() + "/part_key",
					Message: fmt.Sprintf("Blob Part segments require Plugin API %s or later", FeatureSince(FeatureMultimodalIngestion))})
			}
			if s.Start != 0 || s.End != 0 {
				issues = append(issues, Issue{Code: CodeOffsetOutOfRange, Path: path(),
					Message: fmt.Sprintf("Blob Part %q segment offsets must be [0, 0), got [%d, %d)", s.PartKey, s.Start, s.End)})
			}
			if s.Region == nil && s.Temporal == nil {
				issues = append(issues, Issue{Code: CodeInvalidRegion, Path: path() + "/region",
					Message: fmt.Sprintf("Blob Part %q segment requires region provenance or a temporal anchor", s.PartKey)})
			}
			issues = append(issues, blobAnchorIssues(path(), s)...)
			if len(s.SourceRanges) > 0 || s.SourceSeparator != "" {
				issues = append(issues, Issue{Code: CodeInvalidRegion, Path: path() + "/source_ranges",
					Message: "Blob Part segments may not carry text source_ranges or source_separator"})
			}
		case s.Start > s.End || s.End > length:
			issues = append(issues, Issue{Code: CodeOffsetOutOfRange, Path: path(),
				Message: fmt.Sprintf("offsets [%d, %d) are outside Part %q, which has %d code points; start <= end <= length", s.Start, s.End, s.PartKey, length)})
		case s.Start == s.End && !hasTitle:
			issues = append(issues, Issue{Code: CodeEmptySegment, Path: path(),
				Message: fmt.Sprintf("segment [%d, %d) of Part %q is empty; an empty segment stands for the title alone, so it needs a Part with the role title", s.Start, s.End, s.PartKey)})
		}
		if known && s.Region != nil {
			issues = append(issues, Issue{Code: CodeInvalidRegion, Path: path() + "/region",
				Message: fmt.Sprintf("region applies only to Blob Parts, not text Part %q", s.PartKey)})
		}
		if known && !isBlob {
			if s.Temporal != nil {
				issues = append(issues, temporalIssues(path(), s.Temporal)...)
			}
			if s.Modality != "" && s.Modality != content.ModalityText && !(s.Modality == content.ModalityAudio && s.Temporal != nil) {
				issues = append(issues, Issue{Code: CodeInvalidModality, Path: path() + "/modality",
					Message: fmt.Sprintf("text Part %q requires text modality or an audio temporal anchor", s.PartKey)})
			}
		}
		if s.Region != nil {
			issues = append(issues, regionIssues(path()+"/region", s.Region)...)
		}
		if len(s.SourceRanges) > MaxSourceRanges {
			issues = append(issues, Issue{Code: CodeTooManySourceRanges, Path: path() + "/source_ranges",
				Message: fmt.Sprintf("%d source ranges; at most %d are allowed", len(s.SourceRanges), MaxSourceRanges)})
		}
		if n, clean := scanIndexableText(s.SourceSeparator); !clean {
			issues = append(issues, Issue{Code: CodeInvalidSourceSeparator, Path: path() + "/source_separator",
				Message: "the source separator contains a NUL character or invalid UTF-8"})
		} else if n > MaxSourceSeparatorRunes {
			issues = append(issues, Issue{Code: CodeInvalidSourceSeparator, Path: path() + "/source_separator",
				Message: fmt.Sprintf("the source separator has %d code points; at most %d are allowed", n, MaxSourceSeparatorRunes)})
		}
		if len(s.SourceRanges) > 0 && !isBlob {
			issues = append(issues, sourceRangeIssues(path()+"/source_ranges", s, parts, partOrder)...)
		}
		identity := sourceSegmentIdentity(s)
		if first, dup := seen[identity]; dup {
			issues = append(issues, Issue{Code: CodeDuplicateSegment, Path: path(),
				Message: fmt.Sprintf("segment [%d, %d) of Part %q repeats /segments/%d; return each segment once", s.Start, s.End, s.PartKey, first)})
		} else {
			seen[identity] = i
		}
		issues = append(issues, segmentVectorIssues(i, s.Vectors, request.Spaces, m)...)
		if code, message := lexicalTextIssue(s.LexicalText); code != "" {
			issues = append(issues, Issue{Code: code, Path: path() + "/lexical_text", Message: message})
		}
		if len(s.Provenance) > 0 {
			if code, message := provenanceIssue(s.Provenance); code != "" {
				issues = append(issues, Issue{Code: code, Path: path() + "/provenance", Message: message})
			}
		}
	}
	issues = append(issues, ingestionPageIssues(answer, request, m)...)
	if len(issues) > 0 {
		return IngestionAnswer{}, issues
	}
	return answer, nil
}

func ingestionPageIssues(answer IngestionAnswer, request IngestionRequestView, m *Manifest) []Issue {
	bad := func(message string) []Issue { return []Issue{{Code: "invalid_ingestion_page", Message: message}} }
	if request.Page == nil {
		if answer.NextStart != nil {
			return bad("next_start requires a paged request")
		}
		return nil
	}
	if !manifestSpeaks(m, FeatureIngestionPages) {
		return bad("ingestion pages require Plugin API 0.18.0")
	}
	if len(request.Parts) != 1 || request.Page.Start < 0 || request.Page.MaxSegments < 1 || len(answer.Segments) > request.Page.MaxSegments {
		return bad("a page needs one Part and must respect its work bound")
	}
	part := request.Parts[0]
	end := request.Page.Start
	for _, segment := range answer.Segments {
		ranges := segment.SourceRanges
		if len(ranges) == 0 {
			ranges = []SourceRange{{PartKey: segment.PartKey, Start: segment.Start, End: segment.End}}
		}
		for _, r := range ranges {
			if r.PartKey != part.Key || r.Start != end || r.End <= r.Start {
				return bad("paged source ranges must cover every code point once in reading order")
			}
			end = r.End
		}
	}
	length := utf8.RuneCountInString(part.Text)
	if answer.NextStart != nil {
		if *answer.NextStart != end || end <= request.Page.Start || end >= length {
			return bad("next_start must advance to the first uncovered code point")
		}
	} else if end != length {
		return bad("a final page must cover the entire remaining source")
	}
	return nil
}

// blobAnchorIssues checks the anchors of a Blob Part segment as the engine
// stores them: a region alone is an image (modality image or omitted); a
// temporal anchor makes a video segment, optionally localized by a region, or
// an audio segment without one.
func blobAnchorIssues(path string, s IngestionSegment) []Issue {
	issues := temporalIssues(path, s.Temporal)
	switch {
	case s.Temporal == nil && s.Region != nil && s.Modality != "" && s.Modality != content.ModalityImage:
		issues = append(issues, Issue{Code: CodeInvalidModality, Path: path + "/modality",
			Message: fmt.Sprintf("a Blob Part segment with a region and no temporal anchor is an image, not %q", s.Modality)})
	case s.Temporal != nil && s.Modality != content.ModalityVideo && s.Modality != content.ModalityAudio:
		issues = append(issues, Issue{Code: CodeInvalidModality, Path: path + "/modality",
			Message: fmt.Sprintf("a temporal segment has modality video or audio, not %q", s.Modality)})
	case s.Temporal != nil && s.Modality == content.ModalityAudio && s.Region != nil:
		issues = append(issues, Issue{Code: CodeInvalidRegion, Path: path + "/region",
			Message: "an audio segment carries no region"})
	}
	return issues
}

func temporalIssues(path string, anchor *TemporalAnchor) []Issue {
	if anchor != nil && !(*content.TemporalAnchor)(anchor).Valid() {
		return []Issue{{Code: CodeInvalidTemporal, Path: path + "/temporal",
			Message: fmt.Sprintf("temporal [%d, %d] must be in milliseconds with 0 <= start_ms <= end_ms, a non-negative frame_index and a lower-case derivative_variant", anchor.StartMS, anchor.EndMS)}}
	}
	return nil
}

func regionIssues(path string, r *ImageRegion) []Issue {
	var issues []Issue
	if r.CoordinateSystem != "normalized_bbox" {
		issues = append(issues, Issue{Code: CodeInvalidRegion, Path: path + "/coordinate_system",
			Message: fmt.Sprintf("unsupported region coordinate_system %q; expected normalized_bbox", r.CoordinateSystem)})
	}
	for _, f := range []struct {
		name string
		val  float64
	}{{"x", r.X}, {"y", r.Y}, {"width", r.Width}, {"height", r.Height}} {
		if math.IsNaN(f.val) || math.IsInf(f.val, 0) {
			issues = append(issues, Issue{Code: CodeInvalidRegion, Path: path + "/" + f.name,
				Message: fmt.Sprintf("region %s must be finite", f.name)})
		}
	}
	if r.X < 0 || r.X > 1 || r.Y < 0 || r.Y > 1 || r.Width <= 0 || r.Width > 1 || r.Height <= 0 || r.Height > 1 {
		issues = append(issues, Issue{Code: CodeInvalidRegion, Path: path,
			Message: "region coordinates must satisfy 0 <= x,y <= 1 and 0 < width,height <= 1"})
	} else if r.X+r.Width > 1 || r.Y+r.Height > 1 {
		issues = append(issues, Issue{Code: CodeInvalidRegion, Path: path,
			Message: fmt.Sprintf("region extends outside the normalized [0, 1] image frame (x+width=%g, y+height=%g)", r.X+r.Width, r.Y+r.Height)})
	}
	if r.Label != "" && (strings.ContainsRune(r.Label, 0) || !utf8.ValidString(r.Label) || utf8.RuneCountInString(r.Label) > 128) {
		issues = append(issues, Issue{Code: CodeInvalidRegion, Path: path + "/label",
			Message: "region label must be valid UTF-8 without NUL and at most 128 code points"})
	}
	return issues
}

func canonicalFloat(v float64) string {
	if v == 0 {
		v = 0
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

func manifestSpeaks(m *Manifest, feature Feature) bool {
	if m == nil || m.Compatibility.PluginAPI == "" {
		return true
	}
	r, err := ParseRange(m.Compatibility.PluginAPI)
	if err != nil {
		return true
	}
	_, admitted := admitsFeature(r, feature)
	return admitted
}

func sourceSegmentIdentity(s IngestionSegment) string {
	if s.Temporal != nil {
		// Keyframes and windows of one Blob Part differ by their anchor.
		frame := int64(-1)
		if s.Temporal.FrameIndex != nil {
			frame = *s.Temporal.FrameIndex
		}
		identity := fmt.Sprintf("%s\x00temporal\x00%s\x00%d\x00%d\x00%d\x00%s", s.PartKey, s.Modality, s.Temporal.StartMS, s.Temporal.EndMS, frame, s.Temporal.DerivativeVariant)
		if s.Region != nil || s.Start != 0 || s.End != 0 || len(s.SourceRanges) > 0 {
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
		b := make([]byte, 0, len(s.PartKey)+2+2*20)
		b = append(b, s.PartKey...)
		b = append(b, 0)
		b = strconv.AppendInt(b, int64(s.Start), 10)
		b = append(b, 0)
		b = strconv.AppendInt(b, int64(s.End), 10)
		return string(b)
	}
	size := 0
	for _, r := range s.SourceRanges {
		size += len(r.PartKey) + 3 + 2*20
	}
	b := make([]byte, 0, size)
	for _, r := range s.SourceRanges {
		b = append(b, r.PartKey...)
		b = append(b, 0)
		b = strconv.AppendInt(b, int64(r.Start), 10)
		b = append(b, 0)
		b = strconv.AppendInt(b, int64(r.End), 10)
		b = append(b, 0)
	}
	return string(b)
}

// rangeKey identifies one source range for duplicate detection. A comparable
// struct replaces the formatted "part\x00start\x00end" string: the formatted
// form splits back uniquely (the two trailing fields are integers), so both
// keys partition ranges identically.
type rangeKey struct {
	part       string
	start, end int
}

func sourceRangeIssues(path string, segment IngestionSegment, parts map[string]int, partOrder map[string]int) []Issue {
	var issues []Issue
	if segment.SourceRanges[0].PartKey != segment.PartKey || segment.SourceRanges[0].Start != segment.Start || segment.SourceRanges[0].End != segment.End {
		issues = append(issues, Issue{Code: CodeSourceRangeAnchor, Path: path + "/0",
			Message: fmt.Sprintf("the legacy anchor [%d, %d) of Part %q must equal the first source range", segment.Start, segment.End, segment.PartKey)})
	}
	// The range path is formatted only when an issue reports it.
	rangePath := func(i int) string { return path + "/" + strconv.Itoa(i) }
	seen := make(map[rangeKey]int, len(segment.SourceRanges))
	lastPart := -1
	lastEnd := map[string]int{}
	packedRunes := 0
	validRanges := 0
	separatorRunes := -1
	for i, r := range segment.SourceRanges {
		length, known := parts[r.PartKey]
		if !known {
			issues = append(issues, Issue{Code: CodeUnknownPartKey, Path: rangePath(i) + "/part_key",
				Message: fmt.Sprintf("Part key %q is not a Part of the request", r.PartKey)})
			continue
		}
		if r.Start >= r.End {
			issues = append(issues, Issue{Code: CodeSourceRangeEmpty, Path: rangePath(i),
				Message: fmt.Sprintf("source range [%d, %d) of Part %q must be non-empty", r.Start, r.End, r.PartKey)})
		} else if r.Start < 0 || r.End > length {
			issues = append(issues, Issue{Code: CodeOffsetOutOfRange, Path: rangePath(i),
				Message: fmt.Sprintf("source range [%d, %d) is outside Part %q, which has %d code points", r.Start, r.End, r.PartKey, length)})
		} else if r.End-r.Start > MaxSourceRangeRunes {
			issues = append(issues, Issue{Code: CodeSourceRangeTooLarge, Path: rangePath(i),
				Message: fmt.Sprintf("source range spans %d code points; at most %d are allowed", r.End-r.Start, MaxSourceRangeRunes)})
		} else {
			if validRanges > 0 {
				if separatorRunes < 0 {
					separatorRunes = utf8.RuneCountInString(segment.SourceSeparator)
				}
				packedRunes += separatorRunes
			}
			packedRunes += r.End - r.Start
			validRanges++
		}
		key := rangeKey{part: r.PartKey, start: r.Start, end: r.End}
		if first, duplicate := seen[key]; duplicate {
			issues = append(issues, Issue{Code: CodeDuplicateSourceRange, Path: rangePath(i),
				Message: fmt.Sprintf("source range repeats /%s/%d", path, first)})
			continue
		}
		seen[key] = i
		order := partOrder[r.PartKey]
		last := lastEnd[r.PartKey]
		if order < lastPart || (order == lastPart && r.Start < last) {
			issues = append(issues, Issue{Code: CodeSourceRangeOrder, Path: rangePath(i),
				Message: "source ranges must follow request Part order and be increasing without overlap within a Part"})
		}
		if order > lastPart {
			lastPart = order
		}
		if r.End > last {
			lastEnd[r.PartKey] = r.End
		}
	}
	if packedRunes > MaxPackedTextRunes {
		issues = append(issues, Issue{Code: CodePackedTextTooLarge, Path: path,
			Message: fmt.Sprintf("joined source ranges span %d code points including separators; at most %d are allowed", packedRunes, MaxPackedTextRunes)})
	}
	return issues
}

// segmentVectorIssues is vectorIssues for /segments/<i>/vectors, formatting
// the path only when an issue reports it.
func segmentVectorIssues(i int, vectors map[string][]float32, requested []string, m *Manifest) []Issue {
	if len(requested) == 1 && len(vectors) == 1 {
		id := requested[0]
		if vec, ok := vectors[id]; ok {
			if issue := checkVectorAt(func() string { return "/segments/" + strconv.Itoa(i) + "/vectors/" + pointerToken(id) }, id, vec, m); issue != nil {
				return []Issue{*issue}
			}
			return nil
		}
	}
	return vectorIssues("/segments/"+strconv.Itoa(i)+"/vectors", vectors, requested, m)
}

// vectorIssues checks one vector per requested space, with the declared
// dimensions and values a 32-bit float index can hold.
func vectorIssues(path string, vectors map[string][]float32, requested []string, m *Manifest) []Issue {
	// Fast path for the common single-space request.
	if len(requested) == 1 && len(vectors) == 1 {
		id := requested[0]
		if vec, ok := vectors[id]; ok {
			if issue := checkVectorAt(func() string { return path + "/" + pointerToken(id) }, id, vec, m); issue != nil {
				return []Issue{*issue}
			}
			return nil
		}
	}
	var issues []Issue
	wanted := make(map[string]bool, len(requested))
	for _, id := range requested {
		wanted[id] = true
		if _, ok := vectors[id]; !ok {
			issues = append(issues, Issue{Code: CodeMissingVector, Path: path,
				Message: fmt.Sprintf("no vector for space %q; return one vector for every requested space (%v)", id, requested)})
		}
	}
	ids := make([]string, 0, len(vectors))
	for id := range vectors {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if !wanted[id] {
			issues = append(issues, Issue{Code: CodeUnrequestedSpace, Path: path + "/" + pointerToken(id),
				Message: fmt.Sprintf("a vector for space %q, which the request does not ask for (requested: %v)", id, requested)})
			continue
		}
		if issue := checkVectorAt(func() string { return path + "/" + pointerToken(id) }, id, vectors[id], m); issue != nil {
			issues = append(issues, *issue)
		}
	}
	return issues
}

// checkVector judges one vector against the declared space.
func checkVector[T float32 | float64](path, space string, vector []T, m *Manifest) *Issue {
	return checkVectorAt(func() string { return path }, space, vector, m)
}

// checkVectorAt is checkVector with the issue path built only on failure.
func checkVectorAt[T float32 | float64](path func() string, space string, vector []T, m *Manifest) *Issue {
	declared, ok := DeclaredSpace(m, space)
	if !ok {
		return &Issue{Code: CodeUnrequestedSpace, Path: path(), Message: fmt.Sprintf("space %q is not declared by the manifest", space)}
	}
	if len(vector) != declared.Dimensions {
		return &Issue{Code: CodeDimensionMismatch, Path: path(),
			Message: fmt.Sprintf("%d numbers; space %q declares %d dimensions", len(vector), space, declared.Dimensions)}
	}
	zero := true
	for i, x := range vector {
		f64 := float64(x)
		if math.IsNaN(f64) || math.IsInf(float64(float32(x)), 0) {
			return &Issue{Code: CodeInvalidVector, Path: path() + "/" + strconv.Itoa(i), Message: fmt.Sprintf("%v does not fit a finite 32-bit float", x)}
		}
		if x != 0 {
			zero = false
		}
	}
	if zero && declared.Metric == "cosine" {
		return &Issue{Code: CodeInvalidVector, Path: path(), Message: fmt.Sprintf("an all-zero vector has no direction, so space %q (cosine) cannot rank it", space)}
	}
	return nil
}

// DeclaredSpace returns a space the manifest's ingestion Contribution declares.
func DeclaredSpace(m *Manifest, id string) (VectorSpace, bool) {
	if m == nil || m.Contributions.Ingestion == nil {
		return VectorSpace{}, false
	}
	space, ok := m.Contributions.Ingestion.Spaces[id]
	return space, ok
}

// DecodeSegmentAndEmbed decodes an answer CheckSegmentAndEmbedOutput accepted.
func DecodeSegmentAndEmbed(raw []byte) (IngestionAnswer, error) {
	if answer, _, ok := decodeSegmentAndEmbedStrict(raw, nil); ok {
		return answer, nil
	}
	var answer IngestionAnswer
	err := json.Unmarshal(raw, &answer)
	return answer, err
}

// CheckEmbedQueryOutput judges a 200 embed_query answer: the bound, the
// schema, then one vector with the space's declared dimensions.
func CheckEmbedQueryOutput(raw []byte, space string, m *Manifest) []Issue {
	if len(raw) > EmbedQueryMaxResponseBytes {
		return []Issue{{Code: CodeResponseTooLarge, Message: fmt.Sprintf("the response is %d bytes; an embed_query answer is at most %d", len(raw), EmbedQueryMaxResponseBytes)}}
	}
	if vector, ok := decodeEmbedQueryStrict(raw); ok {
		if issue := checkVector("/vector", space, vector, m); issue != nil {
			return []Issue{*issue}
		}
		return nil
	}
	// Any schema or syntax discrepancy takes the canonical path, which owns
	// the exact jsonschema error reporting.
	if issues := ValidateDocument("ingestion-embed-query-response.schema.json", raw); len(issues) > 0 {
		return issues
	}
	var answer struct {
		Vector []float64 `json:"vector"`
	}
	if err := json.Unmarshal(raw, &answer); err != nil {
		return []Issue{{Code: CodeSchema, Path: "/vector", Message: err.Error()}}
	}
	if issue := checkVector("/vector", space, answer.Vector, m); issue != nil {
		return []Issue{*issue}
	}
	return nil
}

// Float32s converts a checked vector to the 32-bit floats the index stores.
func Float32s[T float32 | float64](vector []T) []float32 {
	if v, ok := any(vector).([]float32); ok {
		return v
	}
	out := make([]float32, len(vector))
	for i, x := range vector {
		out[i] = float32(x)
	}
	return out
}

// scanIndexableText counts the code points of s in one pass and reports
// whether s is free of NUL characters and valid UTF-8, fusing the former
// strings.ContainsRune, utf8.ValidString and utf8.RuneCountInString passes.
// The count is meaningful only when clean is true.
func scanIndexableText(s string) (runes int, clean bool) {
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			if c == 0 {
				return 0, false
			}
			i++
			runes++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			return 0, false
		}
		i += size
		runes++
	}
	return runes, true
}

// lexicalTextIssue judges a segment's lexical text; code is empty when the
// engine can index it.
func lexicalTextIssue(text string) (code, message string) {
	n, clean := scanIndexableText(text)
	switch {
	case !clean:
		return CodeInvalidLexicalText, "the lexical text contains a NUL character or invalid UTF-8, which the engine cannot index"
	case n > MaxLexicalTextRunes:
		return CodeLexicalTextTooLarge, fmt.Sprintf("the lexical text has %d code points; the engine indexes at most %d", n, MaxLexicalTextRunes)
	}
	return "", ""
}

// provenanceIssue judges a segment's provenance as the engine stores it: the
// size of its re-serialized JSON, then NUL characters. code is empty when the
// engine can store it.
func provenanceIssue(raw json.RawMessage) (code, message string) {
	if n, ok := compactProvenanceLen(raw); ok {
		// Without a backslash no string can hold a NUL: JSON forbids raw
		// control characters, so a NUL needs the \u0000 escape.
		if n > MaxProvenanceBytes {
			return CodeProvenanceTooLarge, fmt.Sprintf("the provenance serializes to %d bytes of JSON; the engine stores at most %d", n, MaxProvenanceBytes)
		}
		return "", ""
	}
	var provenance any
	_ = json.Unmarshal(raw, &provenance)
	compact, _ := json.Marshal(provenance)
	switch {
	case len(compact) > MaxProvenanceBytes:
		return CodeProvenanceTooLarge, fmt.Sprintf("the provenance serializes to %d bytes of JSON; the engine stores at most %d", len(compact), MaxProvenanceBytes)
	case containsNUL(provenance):
		return CodeInvalidProvenance, "the provenance contains a NUL character, which the engine cannot store"
	}
	return "", ""
}

// provenanceMaxObjectKeys bounds the per-object duplicate-key scan of
// compactProvenanceLen; larger objects take the decoding path.
const provenanceMaxObjectKeys = 64

// provenanceMaxDepth bounds the nesting compactProvenanceLen follows; deeper
// documents take the decoding path, which owns the decoder's depth limit.
const provenanceMaxDepth = 512

type provenanceFrame struct {
	object   bool
	wantKey  bool
	keyStart int
}

// compactProvenanceLen computes len(json.Marshal(v)) for v decoded from raw
// into an any, without decoding: whitespace drops, strings gain the escapes
// json.Marshal adds (<, >, & and U+2028/U+2029 become six-byte \u escapes),
// numbers take their float64 re-encoding. raw must be valid JSON (the strict
// decoder and the RawMessage fallback both guarantee it). ok is false, and
// the caller must decode, when raw holds a backslash (escapes, including
// \u0000), invalid UTF-8, a number float64 cannot hold, a duplicate object
// key (the decoder keeps only the last) or an object with more than
// provenanceMaxObjectKeys keys.
func compactProvenanceLen(raw []byte) (n int, ok bool) {
	var keyBuf [provenanceMaxObjectKeys][]byte
	keys := keyBuf[:0]
	var frameBuf [16]provenanceFrame
	frames := frameBuf[:0]
	for i := 0; i < len(raw); {
		c := raw[i]
		switch c {
		case ' ', '\t', '\n', '\r':
			i++
		case '{':
			if len(frames) >= provenanceMaxDepth {
				return 0, false
			}
			frames = append(frames, provenanceFrame{object: true, wantKey: true, keyStart: len(keys)})
			n++
			i++
		case '[':
			if len(frames) >= provenanceMaxDepth {
				return 0, false
			}
			frames = append(frames, provenanceFrame{keyStart: len(keys)})
			n++
			i++
		case '}', ']':
			if len(frames) == 0 {
				return 0, false
			}
			keys = keys[:frames[len(frames)-1].keyStart]
			frames = frames[:len(frames)-1]
			n++
			i++
		case ',':
			if len(frames) > 0 && frames[len(frames)-1].object {
				frames[len(frames)-1].wantKey = true
			}
			n++
			i++
		case ':':
			n++
			i++
		case '"':
			j := i + 1
			size := 2
			for {
				if j >= len(raw) {
					return 0, false
				}
				b := raw[j]
				if b == '"' {
					break
				}
				if b == '\\' || b < 0x20 {
					return 0, false
				}
				if b < utf8.RuneSelf {
					if b == '<' || b == '>' || b == '&' {
						size += 6
					} else {
						size++
					}
					j++
					continue
				}
				r, w := utf8.DecodeRune(raw[j:])
				if r == utf8.RuneError && w == 1 {
					return 0, false
				}
				if r == ' ' || r == ' ' {
					size += 6
				} else {
					size += w
				}
				j += w
			}
			if top := len(frames) - 1; top >= 0 && frames[top].object && frames[top].wantKey {
				key := raw[i+1 : j]
				siblings := keys[frames[top].keyStart:]
				if len(siblings) >= provenanceMaxObjectKeys {
					return 0, false
				}
				for _, k := range siblings {
					if string(k) == string(key) {
						return 0, false
					}
				}
				keys = append(keys, key)
				frames[top].wantKey = false
			}
			n += size
			i = j + 1
		case 't', 'f', 'n':
			literal := "null"
			if c == 't' {
				literal = "true"
			} else if c == 'f' {
				literal = "false"
			}
			if len(raw)-i < len(literal) || string(raw[i:i+len(literal)]) != literal {
				return 0, false
			}
			n += len(literal)
			i += len(literal)
		default:
			j := i
			simple := true
			digits := 0
			for j < len(raw) {
				b := raw[j]
				if b >= '0' && b <= '9' {
					digits++
				} else if b == '-' && j == i {
					// sign of the integer part
				} else if b == '.' || b == 'e' || b == 'E' || b == '+' || b == '-' {
					simple = false
				} else {
					break
				}
				j++
			}
			if j == i {
				return 0, false
			}
			if simple && digits <= 15 {
				// An integer below 10^15 survives float64 exactly and
				// re-encodes to the same digits.
				n += j - i
			} else {
				w, ok := float64JSONLen(bytesAsString(raw[i:j]))
				if !ok {
					return 0, false
				}
				n += w
			}
			i = j
		}
	}
	return n, len(frames) == 0
}

// float64JSONLen is the length of json.Marshal of the float64 a JSON number
// token decodes to.
func float64JSONLen(token string) (int, bool) {
	f, err := strconv.ParseFloat(token, 64)
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
		return 0, false
	}
	var buf [40]byte
	format := byte('f')
	if abs := math.Abs(f); abs != 0 && (abs < 1e-6 || abs >= 1e21) {
		format = 'e'
	}
	b := strconv.AppendFloat(buf[:0], f, format, -1, 64)
	if format == 'e' {
		// json.Marshal writes e-09 as e-9.
		if m := len(b); m >= 4 && b[m-4] == 'e' && b[m-3] == '-' && b[m-2] == '0' {
			return m - 1, true
		}
	}
	return len(b), true
}

// decodeEmbedQueryStrict decodes an embed_query answer in one pass while
// enforcing ingestion-embed-query-response.schema.json: one object whose only
// member is "vector", an array of 1 to 4096 numbers. Any schema or syntax
// discrepancy, a duplicate member or a number float64 cannot hold returns
// ok=false so the caller falls back to ValidateDocument.
func decodeEmbedQueryStrict(raw []byte) ([]float64, bool) {
	s := segJSONScanner{b: raw}
	s.skipWS()
	if !s.consume('{') {
		return nil, false
	}
	s.skipWS()
	key, ok := s.parseString()
	if !ok || key != "vector" {
		return nil, false
	}
	s.skipWS()
	if !s.consume(':') {
		return nil, false
	}
	s.skipWS()
	if !s.consume('[') {
		return nil, false
	}
	s.skipWS()
	// Count the elements first so the vector is allocated once at its size.
	vector := make([]float64, 0, embedQueryCapHint(raw[s.i:]))
	for {
		tok, ok := s.scanNumber()
		if !ok {
			return nil, false
		}
		v, err := strconv.ParseFloat(bytesAsString(tok), 64)
		if err != nil {
			return nil, false
		}
		vector = append(vector, v)
		if len(vector) > 4096 {
			return nil, false
		}
		s.skipWS()
		if s.consume(',') {
			s.skipWS()
			continue
		}
		if s.consume(']') {
			break
		}
		return nil, false
	}
	s.skipWS()
	if !s.consume('}') {
		return nil, false
	}
	s.skipWS()
	if s.i != len(s.b) {
		return nil, false
	}
	return vector, true
}

// embedQueryCapHint estimates the element count of the number array that
// rest starts inside: one more than its commas before the closing bracket.
func embedQueryCapHint(rest []byte) int {
	n := 1
	for _, c := range rest {
		if c == ']' {
			break
		}
		if c == ',' {
			n++
		}
	}
	return min(n, 4096)
}
