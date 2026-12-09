package content

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"time"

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
	var transcript transcriptMetadata
	if len(raw) > 0 && json.Unmarshal(raw, &transcript) != nil {
		return transcriptMetadata{}
	}
	return transcript
}

func (t transcriptMetadata) anchor(segment Segment) *TemporalAnchor {
	ranges := segment.Derivation.SourceRanges
	if len(ranges) == 0 {
		ranges = []SourceRange{{PartKey: segment.PartKey, Start: segment.Start, End: segment.End}}
	}
	var anchor *TemporalAnchor
	for _, span := range t.Segments {
		if span.StartRune < 0 || span.EndRune <= span.StartRune ||
			span.StartMS == nil || span.EndMS == nil || *span.StartMS < 0 || *span.EndMS < *span.StartMS {
			continue
		}
		for _, r := range ranges {
			if r.PartKey != span.PartKey || r.Start >= r.End || r.Start >= span.EndRune || span.StartRune >= r.End {
				continue
			}
			if anchor == nil {
				anchor = &TemporalAnchor{Unit: TemporalUnit, StartMS: *span.StartMS, EndMS: *span.EndMS}
			} else {
				anchor.StartMS = min(anchor.StartMS, *span.StartMS)
				anchor.EndMS = max(anchor.EndMS, *span.EndMS)
			}
			break
		}
	}
	return anchor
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
	var extra [1]byte
	m, probe := io.ReadFull(v.body, extra[:])
	switch {
	case m > 0 || hex.EncodeToString(v.hash.Sum(nil)) != v.want:
		v.err = fmt.Errorf("object differs from its identity: %w", ErrArtifactCorrupt)
		return 0, v.err
	case probe != nil && !errors.Is(probe, io.EOF):
		v.err = fmt.Errorf("object end unreadable: %w", probe)
		return 0, v.err
	}
	v.err = io.EOF
	return n, nil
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
