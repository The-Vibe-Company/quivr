package content

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

// Segment modalities (ADR 0010). A legacy derivation leaves Modality empty;
// InferredModality names what it addresses.
const (
	ModalityText  = "text"
	ModalityImage = "image"
	ModalityVideo = "video"
	ModalityAudio = "audio"
)

// TemporalUnit is the only unit of a TemporalAnchor: integer milliseconds
// keep digests and segment ids free of floating-point drift.
const TemporalUnit = "milliseconds"

// TemporalAnchor addresses an instant (StartMS == EndMS, such as a video
// keyframe) or a window (a clip or an audio span) of a time-based Blob Part.
// It composes with ImageRegion for a localized keyframe crop.
type TemporalAnchor struct {
	Unit    string `json:"unit"`
	StartMS int64  `json:"start_ms"`
	EndMS   int64  `json:"end_ms"`
	// FrameIndex optionally numbers a keyframe in its source.
	FrameIndex *int64 `json:"frame_index,omitempty"`
	// DerivativeVariant optionally links a keyframe segment to its
	// engine-owned derivative of the same Blob Part.
	DerivativeVariant string `json:"derivative_variant,omitempty"`
}

// Valid reports whether the anchor is a well-formed instant or window.
func (t *TemporalAnchor) Valid() bool {
	if t == nil || t.Unit != TemporalUnit || t.StartMS < 0 || t.EndMS < t.StartMS {
		return false
	}
	if t.FrameIndex != nil && *t.FrameIndex < 0 {
		return false
	}
	return t.DerivativeVariant == "" || validMediaToken(t.DerivativeVariant)
}

// InferredModality is the modality a derivation addresses: its explicit
// Modality, else image for a region and text otherwise, as legacy rows are read.
func (d SegmentDerivation) InferredModality() string {
	if d.Modality != "" {
		return d.Modality
	}
	return legacyModality(d.Region)
}

// legacyModality is what a derivation without Modality addresses.
func legacyModality(region *ImageRegion) string {
	if region != nil {
		return ModalityImage
	}
	return ModalityText
}

// ValidModality reports whether m is empty or a known modality.
func ValidModality(m string) bool {
	switch m {
	case "", ModalityText, ModalityImage, ModalityVideo, ModalityAudio:
		return true
	}
	return false
}

// validMediaToken bounds kind and variant names: lower-case ASCII words.
func validMediaToken(s string) bool {
	if len(s) == 0 || len(s) > 32 || s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}

// Derivative kinds and variants the engine accepts from a normalizer.
const (
	DerivativeImageRendition = "image_rendition"
	VariantOriginal          = "original"
	VariantThumbnail         = "thumbnail"
	VariantPreview           = "preview"
)

// BlobPartFacts are the intrinsic image facts a normalizer reported for one
// of its Blob Parts. Zero values are unknown.
type BlobPartFacts struct {
	PartKey               string `json:"part_key"`
	Width                 int    `json:"width,omitempty"`
	Height                int    `json:"height,omitempty"`
	ExifOrientation       int    `json:"exif_orientation,omitempty"`
	OrientationNormalized bool   `json:"orientation_normalized,omitempty"`
}

// Derivative is an engine-verified immutable rendition of a Blob Part, such
// as a thumbnail. Blob is its content-addressed object in the Organization's
// storage; it has no visibility of its own outside its Version.
type Derivative struct {
	PartKey   string `json:"part_key"`
	Kind      string `json:"kind"`
	Variant   string `json:"variant"`
	MediaType string `json:"media_type"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	Blob      Blob   `json:"blob"`
	// Producer names the plugin and version that produced the bytes.
	Producer string `json:"producer"`
}

// NormalizedMedia is what a normalization produced beside its Manifest:
// facts about its Blob Parts and its verified derivatives. Publication
// records both with the Version.
type NormalizedMedia struct {
	Parts       []BlobPartFacts `json:"parts,omitempty"`
	Derivatives []Derivative    `json:"derivatives,omitempty"`
}

// Empty reports whether nothing was produced.
func (m *NormalizedMedia) Empty() bool {
	return m == nil || len(m.Parts) == 0 && len(m.Derivatives) == 0
}

// BlobPart is one Blob Part of a published Version as version_blob_parts
// keeps it; its byte length and checksum are those of the verified Blob.
type BlobPart struct {
	Key, Role, ParentKey string
	BlobID, MediaType    string
	Facts                BlobPartFacts
}

// blobParts lists the Blob Parts of a Manifest in Manifest order.
func blobParts(m Manifest) []BlobPart {
	var out []BlobPart
	for _, p := range m.Parts {
		if p.Content.Kind == "blob" {
			out = append(out, BlobPart{Key: p.Key, Role: p.Role, ParentKey: p.ParentKey, BlobID: p.Content.BlobID, MediaType: p.Content.MediaType})
		}
	}
	return out
}

// HitMedia is the image or audio Blob Part a search hit's Version carries, as
// version_blob_parts and version_derivatives record it. Width and Height are
// zero when unknown.
type HitMedia struct {
	PartKey, MediaType, BlobID string
	Modality                   string
	DurationMS                 *int64
	Width, Height              int
	// ThumbnailObjectKey locates the Part's thumbnail derivative in the
	// Organization's storage, empty without one. It is never returned.
	ThumbnailObjectKey string
	// ThumbnailURL and ThumbnailExpiresAt are a short-lived signed GET of the
	// thumbnail. Only retrieval sets them, for a search that asked, after the
	// hit passed its final access and currentness recheck. They are never
	// cached nor shared with another search.
	ThumbnailURL       string
	ThumbnailExpiresAt time.Time
}

// transcriptMetadata supplies playback anchors for legacy text segments.
// The normalizer records half-open rune offsets relative to each text Part.
type transcriptMetadata struct {
	DurationMS *int64
	singleKey  string
	singlePart transcriptPartIndex
	parts      map[string]transcriptPartIndex
}

// cost is the estimated memory t references beyond its own struct: its
// duration, part keys, map entries and span arrays.
func (t transcriptMetadata) cost() int64 {
	const mapEntryOverhead = 16 // bucket tophash, key and value slots amortized
	var n int64
	if t.DurationMS != nil {
		n += int64(unsafe.Sizeof(*t.DurationMS))
	}
	n += int64(len(t.singleKey)) + int64(cap(t.singlePart.spans))*int64(unsafe.Sizeof(transcriptSpan{}))
	for k, part := range t.parts {
		n += mapEntryOverhead + int64(len(k)) + int64(unsafe.Sizeof(k)+unsafe.Sizeof(part)) + int64(cap(part.spans))*int64(unsafe.Sizeof(transcriptSpan{}))
	}
	return n
}

type transcriptSpan struct {
	startRune int
	endRune   int
	subMaxEnd int // subtree max endRune when !monotonic
	startMS   int64
	endMS     int64
}

type transcriptPartIndex struct {
	spans     []transcriptSpan
	lastRune  int
	lastMS    int64
	monotonic bool // startRune, endRune, startMS, endMS all non-decreasing
}

type rawTranscriptMetadata struct {
	DurationMS *int64 `json:"duration_ms"`
	Segments   []struct {
		PartKey   string `json:"part_key"`
		StartRune int    `json:"start_rune"`
		EndRune   int    `json:"end_rune"`
		StartMS   *int64 `json:"start_ms"`
		EndMS     *int64 `json:"end_ms"`
	} `json:"segments"`
}

func decodeTranscript(raw json.RawMessage) transcriptMetadata {
	if len(raw) == 0 {
		return transcriptMetadata{}
	}
	var parsed rawTranscriptMetadata
	if json.Unmarshal(raw, &parsed) != nil {
		return transcriptMetadata{}
	}
	b := newTranscriptIndexBuilder(parsed.DurationMS)
	hint := len(parsed.Segments)
	for _, span := range parsed.Segments {
		if span.StartMS == nil || span.EndMS == nil {
			continue
		}
		b.add(span.PartKey, span.StartRune, span.EndRune, *span.StartMS, *span.EndMS, hint)
	}
	return b.build()
}

// decodeTranscriptData reads duration_ms and segments directly from a decoded
// extension Data map, falling back to JSON only for unexpected Go types or
// case-folded keys.
func decodeTranscriptData(data map[string]any) transcriptMetadata {
	if len(data) == 0 {
		return transcriptMetadata{}
	}
	if transcript, ok := decodeTranscriptMapDirect(data); ok {
		return transcript
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return transcriptMetadata{}
	}
	return decodeTranscript(raw)
}

func decodeTranscriptMapDirect(data map[string]any) (transcriptMetadata, bool) {
	var durVal, segVal any
	var hasDur, hasSeg bool
	for k, val := range data {
		switch k {
		case "duration_ms":
			durVal = val
			hasDur = true
		case "segments":
			segVal = val
			hasSeg = true
		default:
			if (len(k) == len("duration_ms") && strings.EqualFold(k, "duration_ms")) ||
				(len(k) == len("segments") && strings.EqualFold(k, "segments")) {
				return transcriptMetadata{}, false
			}
		}
	}
	var durationMS *int64
	if hasDur && durVal != nil {
		n, ok := parseTranscriptInt64(durVal)
		if !ok {
			return transcriptMetadata{}, false
		}
		durationMS = &n
	}
	b := newTranscriptIndexBuilder(durationMS)
	if !hasSeg || segVal == nil {
		return b.build(), true
	}
	switch segs := segVal.(type) {
	case []any:
		hint := len(segs)
		for _, elem := range segs {
			if elem == nil {
				continue
			}
			m, ok := elem.(map[string]any)
			if !ok {
				return transcriptMetadata{}, false
			}
			if !parseTranscriptSegmentMap(&b, m, hint) {
				return transcriptMetadata{}, false
			}
		}
	case []map[string]any:
		hint := len(segs)
		for _, m := range segs {
			if m == nil {
				continue
			}
			if !parseTranscriptSegmentMap(&b, m, hint) {
				return transcriptMetadata{}, false
			}
		}
	default:
		return transcriptMetadata{}, false
	}
	return b.build(), true
}

func parseTranscriptSegmentMap(b *transcriptIndexBuilder, m map[string]any, hint int) bool {
	var partKey string
	var startRune, endRune int
	var startMS, endMS int64
	var hasStartMS, hasEndMS bool
	for k, val := range m {
		switch k {
		case "part_key":
			if val == nil {
				continue
			}
			s, ok := val.(string)
			if !ok {
				return false
			}
			partKey = s
		case "start_rune":
			if val == nil {
				continue
			}
			n, ok := parseTranscriptInt(val)
			if !ok {
				return false
			}
			startRune = n
		case "end_rune":
			if val == nil {
				continue
			}
			n, ok := parseTranscriptInt(val)
			if !ok {
				return false
			}
			endRune = n
		case "start_ms":
			if val == nil {
				continue
			}
			n, ok := parseTranscriptInt64(val)
			if !ok {
				return false
			}
			startMS = n
			hasStartMS = true
		case "end_ms":
			if val == nil {
				continue
			}
			n, ok := parseTranscriptInt64(val)
			if !ok {
				return false
			}
			endMS = n
			hasEndMS = true
		default:
			if isTranscriptSegmentKeyFold(k) {
				return false
			}
		}
	}
	if hasStartMS && hasEndMS {
		b.add(partKey, startRune, endRune, startMS, endMS, hint)
	}
	return true
}

func isTranscriptSegmentKeyFold(k string) bool {
	switch len(k) {
	case len("end_ms"):
		return strings.EqualFold(k, "end_ms")
	case len("part_key"): // also len("end_rune") and len("start_ms")
		return strings.EqualFold(k, "part_key") || strings.EqualFold(k, "end_rune") || strings.EqualFold(k, "start_ms")
	case len("start_rune"):
		return strings.EqualFold(k, "start_rune")
	default:
		return false
	}
}

const maxExactFloat64Int = 1 << 53

func parseTranscriptInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		if n >= -maxExactFloat64Int && n <= maxExactFloat64Int && math.Trunc(n) == n {
			return int64(n), true
		}
		return 0, false
	case int:
		return int64(n), true
	case int64:
		return n, true
	case int32:
		return int64(n), true
	case int16:
		return int64(n), true
	case int8:
		return int64(n), true
	case uint:
		if uint64(n) <= math.MaxInt64 {
			return int64(n), true
		}
		return 0, false
	case uint64:
		if n <= math.MaxInt64 {
			return int64(n), true
		}
		return 0, false
	case uint32:
		return int64(n), true
	case uint16:
		return int64(n), true
	case uint8:
		return int64(n), true
	case json.Number:
		s := string(n)
		if !validJSONInt(s) {
			return 0, false
		}
		i, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return 0, false
		}
		return i, true
	default:
		return 0, false
	}
}

func parseTranscriptInt(v any) (int, bool) {
	n, ok := parseTranscriptInt64(v)
	if !ok || n < math.MinInt || n > math.MaxInt {
		return 0, false
	}
	return int(n), true
}

func validJSONInt(s string) bool {
	if len(s) == 0 {
		return false
	}
	if s[0] == '-' {
		s = s[1:]
		if len(s) == 0 {
			return false
		}
	}
	if s[0] == '0' {
		return len(s) == 1
	}
	if s[0] < '1' || s[0] > '9' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

type transcriptIndexBuilder struct {
	durationMS    *int64
	knownDuration bool
	maxDurationMS int64
	hasSingle     bool
	singleKey     string
	singlePart    transcriptPartIndex
	parts         map[string]transcriptPartIndex
}

func newTranscriptIndexBuilder(durationMS *int64) transcriptIndexBuilder {
	b := transcriptIndexBuilder{durationMS: durationMS}
	if durationMS != nil && *durationMS >= 0 {
		b.knownDuration = true
		b.maxDurationMS = *durationMS
	}
	return b
}

func (b *transcriptIndexBuilder) add(partKey string, startRune, endRune int, startMS, endMS int64, hint int) {
	if startRune < 0 || endRune <= startRune || startMS < 0 || endMS < startMS ||
		(b.knownDuration && endMS > b.maxDurationMS) {
		return
	}
	span := transcriptSpan{
		startRune: startRune,
		endRune:   endRune,
		startMS:   startMS,
		endMS:     endMS,
	}
	if b.parts == nil {
		if !b.hasSingle {
			b.hasSingle = true
			b.singleKey = partKey
			if hint > 0 {
				b.singlePart.spans = make([]transcriptSpan, 0, hint)
			}
			b.singlePart.spans = append(b.singlePart.spans, span)
			b.singlePart.lastRune = endRune
			b.singlePart.lastMS = endMS
			return
		}
		if partKey == b.singleKey {
			b.singlePart.spans = append(b.singlePart.spans, span)
			if endRune > b.singlePart.lastRune {
				b.singlePart.lastRune = endRune
				b.singlePart.lastMS = endMS
			}
			return
		}
		b.parts = make(map[string]transcriptPartIndex, 4)
		b.parts[b.singleKey] = b.singlePart
		b.singleKey = ""
		b.singlePart = transcriptPartIndex{}
	}
	part := b.parts[partKey]
	part.spans = append(part.spans, span)
	if endRune > part.lastRune {
		part.lastRune = endRune
		part.lastMS = endMS
	}
	b.parts[partKey] = part
}

func (b *transcriptIndexBuilder) build() transcriptMetadata {
	if b.parts != nil {
		for k, part := range b.parts {
			finalizePartIndex(&part)
			b.parts[k] = part
		}
		return transcriptMetadata{
			DurationMS: b.durationMS,
			parts:      b.parts,
		}
	}
	if b.hasSingle {
		finalizePartIndex(&b.singlePart)
		return transcriptMetadata{
			DurationMS: b.durationMS,
			singleKey:  b.singleKey,
			singlePart: b.singlePart,
		}
	}
	return transcriptMetadata{DurationMS: b.durationMS}
}

func finalizePartIndex(part *transcriptPartIndex) {
	spans := part.spans
	if len(spans) <= 1 {
		part.monotonic = true
		return
	}
	sorted := true
	monotonic := true
	for i := 1; i < len(spans); i++ {
		prev, cur := spans[i-1], spans[i]
		if cur.startRune < prev.startRune {
			sorted = false
			monotonic = false
			break
		}
		if cur.endRune < prev.endRune || cur.startMS < prev.startMS || cur.endMS < prev.endMS {
			monotonic = false
		}
	}
	if !sorted {
		slices.SortFunc(spans, func(a, b transcriptSpan) int {
			if a.startRune != b.startRune {
				return cmp.Compare(a.startRune, b.startRune)
			}
			if a.endRune != b.endRune {
				return cmp.Compare(a.endRune, b.endRune)
			}
			if a.startMS != b.startMS {
				return cmp.Compare(a.startMS, b.startMS)
			}
			return cmp.Compare(a.endMS, b.endMS)
		})
		monotonic = true
		for i := 1; i < len(spans); i++ {
			prev, cur := spans[i-1], spans[i]
			if cur.endRune < prev.endRune || cur.startMS < prev.startMS || cur.endMS < prev.endMS {
				monotonic = false
				break
			}
		}
	}
	part.monotonic = monotonic
	if !monotonic {
		buildSubMaxEnd(spans, 0, len(spans))
	}
}

func buildSubMaxEnd(spans []transcriptSpan, l, r int) int {
	if l >= r {
		return 0
	}
	mid := int(uint(l+r) >> 1)
	m := spans[mid].endRune
	if lm := buildSubMaxEnd(spans, l, mid); lm > m {
		m = lm
	}
	if rm := buildSubMaxEnd(spans, mid+1, r); rm > m {
		m = rm
	}
	spans[mid].subMaxEnd = m
	return m
}

func (p transcriptPartIndex) query(start, end int) (startMS, endMS int64, ok bool) {
	spans := p.spans
	n := len(spans)
	if n == 0 {
		return 0, 0, false
	}
	if p.monotonic {
		lo, hi := 0, n
		for lo < hi {
			mid := int(uint(lo+hi) >> 1)
			if spans[mid].startRune < end {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		if hi == 0 || spans[hi-1].endRune <= start {
			return 0, 0, false
		}
		first, right := 0, hi
		for first < right {
			mid := int(uint(first+right) >> 1)
			if spans[mid].endRune <= start {
				first = mid + 1
			} else {
				right = mid
			}
		}
		if first >= hi {
			return 0, 0, false
		}
		return spans[first].startMS, spans[hi-1].endMS, true
	}
	return queryTranscriptTree(spans, 0, n, start, end, 0, 0, false)
}

func queryTranscriptTree(spans []transcriptSpan, l, r, start, end int, startMS, endMS int64, found bool) (int64, int64, bool) {
	if l >= r {
		return startMS, endMS, found
	}
	mid := int(uint(l+r) >> 1)
	s := &spans[mid]
	if s.subMaxEnd <= start {
		return startMS, endMS, found
	}
	if l < mid {
		startMS, endMS, found = queryTranscriptTree(spans, l, mid, start, end, startMS, endMS, found)
	}
	if s.startRune < end {
		if s.endRune > start {
			if !found {
				startMS, endMS = s.startMS, s.endMS
				found = true
			} else {
				if s.startMS < startMS {
					startMS = s.startMS
				}
				if s.endMS > endMS {
					endMS = s.endMS
				}
			}
		}
		if mid+1 < r {
			startMS, endMS, found = queryTranscriptTree(spans, mid+1, r, start, end, startMS, endMS, found)
		}
	}
	return startMS, endMS, found
}

const audioTranscriptExtension = "audio-transcribe.transcript"

// HasAudioPart reports whether a Version preserves an audio Blob Part.
func (v Version) HasAudioPart() bool {
	return slices.ContainsFunc(v.Manifest.Parts, func(p Part) bool {
		return p.Content.Kind == "blob" && len(p.Content.MediaType) >= len("audio/") &&
			strings.EqualFold(p.Content.MediaType[:len("audio/")], "audio/")
	})
}

// AudioTranscriptProjection classifies text passages with playback anchors
// without changing the stored segmentation or its text embedding identities.
func (v Version) AudioTranscriptProjection(seg Segmentation) Segmentation {
	if len(seg.Segments) == 0 || !v.HasAudioPart() {
		return seg
	}
	transcript := decodeTranscriptData(v.Extensions[audioTranscriptExtension].Data)
	cloned := false
	for i, p := range seg.Segments {
		anchor := transcript.audioAnchor(p, true)
		if anchor == nil {
			continue
		}
		if !cloned {
			seg.Segments = slices.Clone(seg.Segments)
			cloned = true
		}
		seg.Segments[i].Derivation.Modality = ModalityAudio
		seg.Segments[i].Derivation.Temporal = anchor
	}
	return seg
}

// audioAnchor recognizes a text passage on an audio timeline. The provider's
// timestamp payload can end before the transcript does. In that case the
// remaining playback window starts at the last known timestamp in the Part.
func (t transcriptMetadata) audioAnchor(p Segment, playable bool) *TemporalAnchor {
	if p.Start >= p.End || p.Derivation.Region != nil ||
		(p.Derivation.InferredModality() != ModalityText && p.Derivation.Modality != ModalityAudio) {
		return nil
	}
	if p.Derivation.Temporal.Valid() {
		return p.Derivation.Temporal
	}
	if len(p.Derivation.SourceRanges) == 0 {
		return t.rangeAnchor(SourceRange{PartKey: p.PartKey, Start: p.Start, End: p.End}, playable)
	}
	var startMS, endMS int64
	matched := false
	for _, r := range p.Derivation.SourceRanges {
		s, e, ok := t.rangeAnchorBounds(r, playable)
		if !ok {
			continue
		}
		if !matched {
			startMS, endMS = s, e
			matched = true
		} else {
			startMS = min(startMS, s)
			endMS = max(endMS, e)
		}
	}
	if !matched {
		return nil
	}
	return &TemporalAnchor{Unit: TemporalUnit, StartMS: startMS, EndMS: endMS}
}

func (t transcriptMetadata) rangeAnchor(r SourceRange, playable bool) *TemporalAnchor {
	startMS, endMS, ok := t.rangeAnchorBounds(r, playable)
	if !ok {
		return nil
	}
	return &TemporalAnchor{Unit: TemporalUnit, StartMS: startMS, EndMS: endMS}
}

func (t transcriptMetadata) rangeAnchorBounds(r SourceRange, playable bool) (startMS, endMS int64, ok bool) {
	if r.Start >= r.End {
		return 0, 0, false
	}
	knownDuration := t.DurationMS != nil && *t.DurationMS >= 0
	var part transcriptPartIndex
	hasPart := false
	if t.parts != nil {
		part, hasPart = t.parts[r.PartKey]
	} else if len(t.singlePart.spans) > 0 && r.PartKey == t.singleKey {
		part, hasPart = t.singlePart, true
	}
	var lastRune int
	var lastMS int64
	if hasPart {
		lastRune, lastMS = part.lastRune, part.lastMS
		startMS, endMS, ok = part.query(r.Start, r.End)
	}
	if !playable || !knownDuration {
		return startMS, endMS, ok
	}
	if lastRune > 0 && r.End > lastRune {
		if !ok {
			return lastMS, *t.DurationMS, true
		}
		endMS = *t.DurationMS
	}
	if ok {
		return startMS, endMS, true
	}
	// The audio-transcribe extension identifies its normalized body Parts
	// even when the provider omitted their timestamps. Use the known clip
	// bounds as a playback window in the absence of a closer anchor.
	number, found := strings.CutPrefix(r.PartKey, "body-")
	if n, err := strconv.Atoi(number); found && err == nil && n > 0 {
		return 0, *t.DurationMS, true
	}
	return 0, 0, false
}

// PartObject locates the verified bytes one Record-scoped content read
// serves: the canonical Blob of a Blob Part or one of its derivatives.
type PartObject struct {
	MediaType     string
	Blob          Blob
	Width, Height int
}

// PartContentReader finds the object of a Blob Part variant of a Version that
// the caller may read. It applies the Organization, Record ACL, Tombstone and
// quarantine fences and is corpus.ErrNotFound for anything absent or hidden.
// It also returns the Record's Corpus, which the caller's scope must contain.
type PartContentReader interface {
	PartObject(ctx context.Context, org, recordID, versionID, partKey, variant string) (corpusID string, object PartObject, err error)
}

// IngestionMedia is what multimodal ingestion reads about one published
// Blob Part: its intrinsic size (zero when unknown) and the rendition a
// visual model reads instead of the original, when one exists.
type IngestionMedia struct {
	Width, Height int
	// Rendition is the Part's preview, or else its thumbnail; nil reads the
	// original.
	Rendition *Derivative
}

// IngestionMediaReader lists the IngestionMedia of a published Version's
// Blob Parts by Part key. A Version not yet published has none.
type IngestionMediaReader interface {
	IngestionMedia(ctx context.Context, org, versionID string) (map[string]IngestionMedia, error)
}

// ObjectStreamer streams a stored object. The reader fails at the end, never
// silently, when the bytes are not those of b.
type ObjectStreamer interface {
	OpenVerified(ctx context.Context, b Blob) (io.ReadCloser, error)
}

// ObjectRangeStreamer reads a byte window of an immutable object.
type ObjectRangeStreamer interface {
	ReadRange(ctx context.Context, key string, offset, count int64) (io.ReadCloser, error)
}

// VerifiedReader streams body as the bytes of b. The Read that completes b's
// size first proves the checksum and that nothing follows, so a consumer never
// receives the final bytes of a corrupt object; a short or altered body ends
// in ErrArtifactCorrupt instead of io.EOF.
func VerifiedReader(body io.ReadCloser, b Blob) io.ReadCloser {
	return &verifiedReader{body: body, want: b.SHA256, remaining: b.Size, hash: sha256.New()}
}

type verifiedReader struct {
	body      io.ReadCloser
	want      string
	remaining int64
	hash      hash.Hash
	err       error
	sum       [sha256.Size]byte
	extra     [1]byte
}

func (v *verifiedReader) Read(p []byte) (int, error) {
	if v.err != nil {
		return 0, v.err
	}
	if int64(len(p)) > v.remaining {
		p = p[:v.remaining]
	}
	n, err := v.body.Read(p)
	v.hash.Write(p[:n])
	v.remaining -= int64(n)
	if v.remaining > 0 {
		if errors.Is(err, io.EOF) {
			v.err = fmt.Errorf("object shorter than its identity: %w", ErrArtifactCorrupt)
			return n, v.err
		}
		return n, err
	}
	// The end must be proven, not assumed: a failed probe withholds the
	// final bytes and keeps its own error.
	m, probe := io.ReadFull(v.body, v.extra[:])
	switch {
	case m > 0 || !v.digestMatches():
		v.err = fmt.Errorf("object differs from its identity: %w", ErrArtifactCorrupt)
		return 0, v.err
	case probe != nil && !errors.Is(probe, io.EOF):
		v.err = fmt.Errorf("object end unreadable: %w", probe)
		return 0, v.err
	}
	v.err = io.EOF
	return n, nil
}

func (v *verifiedReader) digestMatches() bool {
	if len(v.want) != sha256.Size*2 {
		return false
	}
	var got [sha256.Size * 2]byte
	hex.Encode(got[:], v.hash.Sum(v.sum[:0]))
	return string(got[:]) == v.want
}

func (v *verifiedReader) Close() error { return v.body.Close() }

// PartContent locates the verified bytes of one variant ("original",
// "thumbnail" or "preview") of a Blob Part of a Version. It applies every
// fence of a Version read and more before storage is touched: the action, the
// Organization and Corpus scope, an unarchived Corpus, the Record ACL, and a
// Record neither withdrawn nor tombstoned with a Version not quarantined.
// Anything absent or hidden is corpus.ErrNotFound, so existence never leaks.
// OpenPartContent then streams the located object.
func (s Service) PartContent(ctx context.Context, scope corpus.Scope, recordID, versionID, partKey, variant string) (PartObject, error) {
	if err := scope.Require(corpus.ActionContentVersion); err != nil {
		return PartObject{}, err
	}
	if variant == "" {
		variant = VariantOriginal
	}
	if s.Parts == nil || s.Streams == nil || variant != VariantOriginal && variant != VariantThumbnail && variant != VariantPreview {
		return PartObject{}, corpus.ErrNotFound
	}
	corpusID, object, err := s.Parts.PartObject(ctx, scope.Organization, recordID, versionID, partKey, variant)
	if err == nil && !scope.Contains(corpusID) {
		err = corpus.ErrNotFound
	}
	if err == nil {
		err = s.visibleCorpus(ctx, scope.Organization, corpusID)
	}
	if err != nil {
		return PartObject{}, err
	}
	return object, nil
}

// OpenPartContent streams an object PartContent located.
func (s Service) OpenPartContent(ctx context.Context, object PartObject) (io.ReadCloser, error) {
	return s.Streams.OpenVerified(ctx, object.Blob)
}

// OpenPartContentRange reads a bounded window of the immutable, verified
// object located by PartContent. Without range support, the caller receives
// a full verifying stream and must seek and verify it.
func (s Service) OpenPartContentRange(ctx context.Context, object PartObject, start, length int64) (io.ReadCloser, bool, error) {
	if streamer, ok := s.Streams.(ObjectRangeStreamer); ok {
		body, err := streamer.ReadRange(ctx, object.Blob.Key, start, length)
		return body, true, err
	}
	body, err := s.OpenPartContent(ctx, object)
	return body, false, err
}
