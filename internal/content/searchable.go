package content

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
	"unsafe"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// Segmentation is an immutable derivation; offsets address canonical Part text.
type Segment struct {
	ID, PartKey, Text string
	Start, End        int
	TitleKey, Title   string
	Derivation        SegmentDerivation
	SourceExcerpts    []SourceExcerpt `json:"-"`
}

// SourceRange addresses an exact canonical Part slice using Unicode code points.
type SourceRange struct {
	PartKey string `json:"part_key"`
	Start   int    `json:"start"`
	End     int    `json:"end"`
}
type SourceExcerpt struct {
	SourceRange
	Text string `json:"text"`
}

func (p Segment) AnchorText() string {
	if len(p.SourceExcerpts) > 0 {
		return p.SourceExcerpts[0].Text
	}
	return p.Text
}
func validSourceSeparator(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsRune(s, 0) && utf8.RuneCountInString(s) <= 16
}

// SourceSlices validates reading order and resolves ranges from immutable Parts.
func SourceSlices(v Version, ranges []SourceRange) ([]SourceRange, []SourceExcerpt, error) {
	return newSourceParts(v).resolve(ranges)
}

// partText indexes one Part's text by code point once, so validating many
// segments of a Part costs one pass over it rather than one per segment.
//
// Coordinates address the code points of []rune(raw): each invalid UTF-8 byte
// decodes to its own U+FFFD. text is that decoding re-encoded, which is raw
// itself whenever raw is valid UTF-8, and offsets[i] is the byte offset of
// code point i in text, with offsets[len] == len(text).
type partText struct {
	raw     string
	text    string
	decoded bool
	offsets []int
	sha256  string
}

func (t *partText) canonical() string {
	if !t.decoded {
		t.text, t.decoded = t.raw, true
		if !utf8.ValidString(t.raw) {
			t.text = string([]rune(t.raw))
		}
	}
	return t.text
}

func (t *partText) index() []int {
	if t.offsets == nil {
		text := t.canonical()
		offsets := make([]int, 0, utf8.RuneCountInString(text)+1)
		for i := range text {
			offsets = append(offsets, i)
		}
		t.offsets = append(offsets, len(text))
	}
	return t.offsets
}

// runes is the Part's length in code points.
func (t *partText) runes() int { return len(t.index()) - 1 }

// slice is string([]rune(raw)[start:end]) for 0 <= start <= end <= runes().
// It shares the Part's text; callers that retain it beyond the Version clone it.
func (t *partText) slice(start, end int) string {
	offsets := t.index()
	return t.text[offsets[start]:offsets[end]]
}

// utf8Offset is len(string([]rune(raw)[:n])) for 0 <= n <= runes().
func (t *partText) utf8Offset(n int) int { return t.index()[n] }

// hash is Hash([]byte(string([]rune(raw)))).
func (t *partText) hash() string {
	if t.sha256 == "" {
		t.sha256 = Hash([]byte(t.canonical()))
	}
	return t.sha256
}

type sourceParts struct {
	texts map[string]*partText
	order map[string]int
}

func newSourceParts(v Version) *sourceParts {
	p := &sourceParts{texts: map[string]*partText{}, order: map[string]int{}}
	for i, part := range v.Manifest.Parts {
		if part.Content.Kind == "text" {
			p.texts[part.Key] = &partText{raw: part.Content.Text}
			p.order[part.Key] = i
		}
	}
	return p
}
func (p *sourceParts) resolve(ranges []SourceRange) ([]SourceRange, []SourceExcerpt, error) {
	if len(ranges) == 0 || len(ranges) > 256 {
		return nil, nil, ErrInvalid
	}
	out := make([]SourceExcerpt, len(ranges))
	previous := -1
	lastEnd := 0
	for i, r := range ranges {
		text, ok := p.texts[r.PartKey]
		pos := p.order[r.PartKey]
		if !ok || r.Start < 0 || r.End <= r.Start || r.End > text.runes() || r.End-r.Start > 4096 || pos < previous || pos == previous && r.Start < lastEnd {
			return nil, nil, ErrInvalid
		}
		// Excerpts outlive the Version on plugin segments: do not pin its Part.
		out[i] = SourceExcerpt{SourceRange: r, Text: strings.Clone(text.slice(r.Start, r.End))}
		previous = pos
		lastEnd = r.End
	}
	return append([]SourceRange(nil), ranges...), out, nil
}

// ImageRegion is normalized bounding-box provenance for a segment derived
// from a Blob Part (for example an image or crop).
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

// Valid reports whether the region has valid normalized [0, 1] bounds.
func (r *ImageRegion) Valid() bool {
	if r == nil || r.CoordinateSystem != "normalized_bbox" {
		return false
	}
	for _, v := range []float64{r.X, r.Y, r.Width, r.Height} {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return false
		}
	}
	if r.X < 0 || r.X > 1 || r.Y < 0 || r.Y > 1 || r.Width <= 0 || r.Width > 1 || r.Height <= 0 || r.Height > 1 {
		return false
	}
	if r.X+r.Width > 1 || r.Y+r.Height > 1 {
		return false
	}
	if r.ImageWidth < 0 || r.ImageHeight < 0 {
		return false
	}
	if r.Label != "" && (!utf8.ValidString(r.Label) || strings.ContainsRune(r.Label, 0) || utf8.RuneCountInString(r.Label) > 128) {
		return false
	}
	return true
}

type SegmentDerivation struct {
	SourceRanges    []SourceRange `json:"source_ranges,omitempty"`
	SourceSeparator string        `json:"source_separator,omitempty"`
	Region          *ImageRegion  `json:"region,omitempty"`
	// Temporal anchors the segment in time on a media Part or transcript,
	// alone or with Region for a localized keyframe (ADR 0010).
	Temporal *TemporalAnchor `json:"temporal,omitempty"`
	// Modality is text, image, video or audio; empty on legacy derivations,
	// which InferredModality reads.
	Modality         string `json:"modality,omitempty"`
	Ordinal          int    `json:"ordinal"`
	UTF8Start        int    `json:"utf8_start"`
	UTF8End          int    `json:"utf8_end"`
	TokenStart       int    `json:"token_start"`
	TokenEnd         int    `json:"token_end"`
	Overlap          int    `json:"overlap_tokens"`
	HardStart        bool   `json:"hard_start"`
	HardEnd          bool   `json:"hard_end"`
	NormalizedSHA256 string `json:"normalized_content_sha256"`
	TitleFullSHA256  string `json:"full_title_sha256,omitempty"`
	TitleUsedSHA256  string `json:"title_used_sha256,omitempty"`
	TitleTokens      int    `json:"title_tokens"`
	TitleTruncated   bool   `json:"title_truncated"`
	ModelInput       string `json:"model_input"`
	ModelInputSHA256 string `json:"model_input_sha256"`
	ModelTokens      int    `json:"model_tokens"`
	// LexicalText is the keyword-search text an ingestion plugin returned
	// for the segment, indexed apart from the source text.
	LexicalText string `json:"lexical_text,omitempty"`
	// Provenance is how an ingestion plugin made the segment, stored as is.
	Provenance json.RawMessage `json:"provenance,omitempty"`
}
type Segmentation struct {
	ID, VersionID, Recipe string
	Segments              []Segment
	Provenance            json.RawMessage
}

// Generation is a logical Projection Generation. Fields are the retrieval
// mappings it pins; its projected text is built from them.
type Generation struct {
	ID, Collection, ProfileVersion, SpaceID string
	Fields                                  []corpus.Field
	// SourceNamespaceProjected reports that every object of the generation
	// carries its Record's Source Namespace, so search can filter on it.
	SourceNamespaceProjected bool
	MetadataProjected        bool
	// ItemKeywordsProjected pins item BM25 independently of legacy passage indexes.
	ItemKeywordsProjected bool
	// ModalityProjected reports that every segment object of the generation
	// carries its modality and every item anchor its distinct segment
	// modalities, so search can filter on them. Generations built before
	// multimodal segments leave it false until they are rebuilt.
	ModalityProjected bool
	// PersonsProjected records that the writers which created the generation
	// project quivr.metadata persons, so metadata.persons can filter, browse
	// and count once the stored rows confirm it (retrieval.PersonsCoverage). A
	// generation built before the field was common leaves it false until it is
	// rebuilt: its older Versions carry persons only in their Part extensions.
	// A previous binary publishing into a generation that records it does not
	// project persons, which is why the flag alone is never trusted.
	PersonsProjected bool
	// Spaces are the vector spaces whose named vectors the generation's
	// objects carry, the served one first. SpacesProjected is false for a
	// generation built before named spaces: it serves SpaceID only and
	// refuses a request for a named space until it is rebuilt.
	Spaces          []GenerationSpace
	SpacesProjected bool
	// IngestionRouting selects the served projection by source media type.
	// Nil retains the routing of generations recorded before evaluations.
	IngestionRouting *IngestionRouting
}

type IngestionRouting struct {
	Default string            `json:"default"`
	Routes  map[string]string `json:"routes,omitempty"`
}

func (r IngestionRouting) For(mediaType string) string {
	if mediaType == "" {
		mediaType = "text/plain"
	}
	if owner := r.Routes[mediaType]; owner != "" {
		return owner
	}
	return r.Default
}

// GenerationSpace is one vector space of a generation, the distance its
// index uses and, for a generation built since index settings, how the
// index stores its vectors.
type GenerationSpace struct {
	ID            string       `json:"id"`
	Metric        string       `json:"metric"`
	Role          string       `json:"role,omitempty"`
	OwnerPluginID string       `json:"owner_plugin_id,omitempty"`
	Index         *VectorIndex `json:"index,omitempty"`
}

// ProjectsFilter reports whether the generation's projections hold every field
// the filters name. False means a filter, browse or facet on it would silently
// miss the Versions published before the field was projected: refuse it and
// ask for a rebuild instead.
func (g Generation) ProjectsFilter(fields ...string) bool {
	return g.MetadataProjected && (g.PersonsProjected || !slices.Contains(fields, corpus.PersonsField))
}

// ServedFor returns the served space owned by a plugin in this generation.
// Generations recorded before owner roles keep their single served SpaceID.
func (g Generation) ServedFor(pluginID string) string {
	for _, sp := range g.Spaces {
		if sp.OwnerPluginID == pluginID && sp.Role == SpaceServed {
			return sp.ID
		}
	}
	for _, sp := range g.Spaces {
		if sp.OwnerPluginID != "" {
			return ""
		}
	}
	return g.SpaceID
}

// Serves reports whether this generation serves a space, including legacy ones.
func (g Generation) Serves(space string) bool {
	for _, sp := range g.Spaces {
		if sp.ID == space && sp.Role != "" {
			return sp.Role == SpaceServed
		}
	}
	return space == g.SpaceID
}

// ShardCount is the number of virtual sub-tenants the generation was built
// with: the largest shard_count its spaces record, 1 when none does. Every
// space a generation is built with records the same deployment-wide count,
// and entries added later inherit it (or record no index), so the count
// cannot change after the generation's first write.
func (g Generation) ShardCount() int {
	n := 1
	for _, sp := range g.Spaces {
		if sp.Index != nil && sp.Index.ShardCount > n {
			n = sp.Index.ShardCount
		}
	}
	return min(n, MaxShardCount)
}

// PluginOfRecipe is the producer plugin id of a plugin segmentation recipe.
func PluginOfRecipe(recipe string) string {
	if !strings.HasPrefix(recipe, "plugin:") {
		return ""
	}
	id, _, _ := strings.Cut(strings.TrimPrefix(recipe, "plugin:"), "@")
	return id
}

// VectorSpaces lists the ids of the spaces the generation carries vectors
// for: its projected spaces, or the served space alone for a generation built
// before named spaces.
func (g Generation) VectorSpaces() []string {
	if !g.SpacesProjected || len(g.Spaces) == 0 {
		return []string{g.SpaceID}
	}
	out := make([]string, len(g.Spaces))
	for i, s := range g.Spaces {
		out[i] = s.ID
	}
	return out
}

// Carries reports whether the generation's objects carry vectors of a space.
func (g Generation) Carries(space string) bool {
	for _, id := range g.VectorSpaces() {
		if id == space {
			return true
		}
	}
	return false
}

// Candidate is one projected object a search found, with the index's score
// for that query (higher is better).
type Candidate struct {
	SegmentID, GenerationID string
	VersionID               string
	Score                   float64
	DisplayPayload          *DisplayPayload
	Text                    string
	// EvaluationPlugin explicitly selects a separate owner's projection.
	EvaluationPlugin string
	EvaluationSpace  string
	// IncludeLead asks a LeadHydrator to resolve, in the same lookup, the
	// opening text segment of the candidate's segmentation (Hydrated.Lead).
	IncludeLead bool
}

// DisplayPayload is an immutable projection copy. Only canonical hydration
// can authorize its use and verify the passage and any requested lead.
type DisplayPayload struct {
	// Compact copies omit segment, generation and record identities plus structural metadata;
	// they keep VersionID. Hydration takes those facts from the authorized segment and
	// verifies both texts. json:"-" keeps stored JSON from setting Compact.
	Compact        bool            `json:"-"`
	GenerationID   string          `json:"generationId"`
	VersionID      string          `json:"versionId"`
	SegmentationID string          `json:"segmentationId"`
	SegmentID      string          `json:"segmentId"`
	RecordID       string          `json:"recordId"`
	Title          string          `json:"title,omitempty"`
	CommonMetadata json.RawMessage `json:"commonMetadata,omitempty"`
	LeadSegmentID  string          `json:"leadSegmentId,omitempty"`
	LeadText       string          `json:"leadText,omitempty"`
	Ordinal        int             `json:"ordinal"`
	TotalPassages  int             `json:"totalPassages"`
	PartKey        string          `json:"partKey"`
	Start          int             `json:"startOffset"`
	End            int             `json:"endOffset"`
	Region         *ImageRegion    `json:"regionJson,omitempty"`
}
type Hydrated struct {
	RecordID, VersionID, SegmentationID string
	CorpusID, Namespace, RecordKey      string
	AcceptedAt                          time.Time
	GenerationID                        string
	TextSHA256                          string
	EmbeddingID, SpaceID                string
	Title                               string
	CommonMetadata                      json.RawMessage
	TotalPassages                       int
	Segment                             Segment
	Availability                        Availability
	// Media is the image Blob Part of the hit's Version, when it has one; the
	// hit's own Part is preferred. Hydration fills only stored facts: a signed
	// thumbnail URL is minted by retrieval after its final recheck, never here.
	Media *HitMedia
	// Lead is set when the candidate asked for its lead (Candidate.IncludeLead),
	// its passage ordinal is positive and the repository is a LeadHydrator.
	// A Lead with an empty SegmentID means the segmentation has no other lead.
	Lead *Lead
}

// Lead is the opening (lowest-ordinal) text segment of a hit's segmentation,
// cut from canonical storage under the hit's own serving and access fences.
type Lead struct {
	SegmentID, Text string
}

// LeadSegmentRef identifies a Version's segmentation whose opening text
// segment should be located when a retrieval plugin opts in to lead passages.
type LeadSegmentRef struct {
	VersionID      string
	SegmentationID string
}

// LeadSegmentLocator resolves the opening (lowest-ordinal) text segment ID for
// each requested segmentation.
type LeadSegmentLocator interface {
	LeadSegments(ctx context.Context, org string, refs []LeadSegmentRef) (map[string]string, error)
}

// LeadHydrator is a BaselineRepository whose Hydrate resolves Candidate.IncludeLead
// inline: a located candidate with a positive ordinal carries, in Located.Lead,
// the opening text segment of its segmentation when that is another segment.
// The lead shares the candidate's Version, Record and projection coverage, so
// it is fenced by the same lookup; candidates sharing a lead may share one
// *Located.
type LeadHydrator interface {
	HydratesLeads() bool
}

// LeadPassage names the lead Segment of a hit that a LeadHydrator fenced:
// the hit's Corpus, Generation and Version route a read of its projected copy.
type LeadPassage struct {
	CorpusID, GenerationID, VersionID, SegmentID string
}

// LeadPassageReader reads projected copies of lead passages and returns, at
// each request's index, the text it found. A copy grants nothing: a
// LeadHydrator uses it only when it has the lead's fenced canonical digest
// (VerifiesPassage), and reads the canonical lead for any copy that is
// absent, does not match, or when the reader fails.
type LeadPassageReader func(context.Context, []LeadPassage) (map[int]string, error)

type leadPassagesKey struct{}

// WithLeadPassages lets a LeadHydrator called with ctx try read before it
// reads leads from canonical storage.
func WithLeadPassages(ctx context.Context, read LeadPassageReader) context.Context {
	return context.WithValue(ctx, leadPassagesKey{}, read)
}

// LeadPassagesFrom returns the reader WithLeadPassages set, or nil.
func LeadPassagesFrom(ctx context.Context) LeadPassageReader {
	read, _ := ctx.Value(leadPassagesKey{}).(LeadPassageReader)
	return read
}

// StreamingHydrator is a BaselineRepository that looks a batch up in parts
// and reports each part as soon as it completes, so Service.Hydrate starts
// reading the part's uncached blobs while the other parts are still looked
// up. ready receives located candidates at their index in cs, with the values
// the returned map holds; it may be called concurrently and must not retain
// or modify the map. The returned map alone is the result: a candidate absent
// from it is not hydrated, whatever ready received.
type StreamingHydrator interface {
	HydrateStreaming(ctx context.Context, scope corpus.Scope, cs []Candidate, ready func(map[int]Located)) (map[int]Located, error)
}

// Quarantine stages: the step a quarantined Version failed at, which a
// reprocess reruns. A Version is quarantined at normalization when it is
// published quarantined (its normalizer failed or its route was removed), and
// at ingestion when its baseline was refused or stopped.
const (
	QuarantineNormalization = "normalization"
	QuarantineIngestion     = "ingestion"
)

type BaselineRepository interface {
	SaveSegmentation(context.Context, string, Segmentation) error
	BaselineProgress(context.Context, string, string, string, string, bool) error
	// QuarantineVersion quarantines a Version that is not searchable yet,
	// with its structured reason, like BaselineProgress with quarantined.
	QuarantineVersion(ctx context.Context, org, versionID string, reason Diagnostic) error
	Promote(context.Context, string, Segmentation, Generation) error
	HydrationStore
}

// HydrationStore is the read side of the canonical projection repository.
type HydrationStore interface {
	// Hydrate looks candidates up in one batch: at each candidate's index,
	// its segment and the blob holding its Part text, or nothing when the
	// caller may not read it or it is no longer current and routed.
	Hydrate(context.Context, corpus.Scope, []Candidate) (map[int]Located, error)
}

// HydrationRechecker is an optional narrow serving fence. Repositories that
// provide it avoid loading immutable metadata again after blob reads.
type HydrationRechecker interface {
	RecheckHydration(context.Context, corpus.Scope, []Candidate) (map[int]bool, error)
}

// Located is a candidate's segment as canonical storage records it, with the
// immutable blob holding its Part text. For legacy unpacked multi-part
// segments, ManifestBlob carries the Version's canonical Manifest so hydration
// reads one object per Version instead of one per Part.
type Located struct {
	Hydrated
	// VerifiedText marks an excerpt checked against the fenced Segment digest.
	// Its Segment already carries the excerpt and any source coordinates.
	VerifiedText bool
	Blob         Blob
	Pack         PackRange
	ManifestBlob Blob
	// ExtensionsBlob carries Version extensions whose common metadata is
	// resolved with the excerpt reads before the final serving fence.
	ExtensionsBlob Blob
	// Transcript contains the inline audio-transcribe.transcript extension data.
	Transcript json.RawMessage
	// TranscriptAudio is available when a transcript extension can match a
	// text hit to audio on a Version whose default media is an image.
	TranscriptAudio *HitMedia
	Sources         []LocatedSource
	// Lead is the candidate's inline lead segment (see LeadHydrator).
	Lead *Located
}
type LocatedSource struct {
	Range SourceRange
	Blob  Blob
	Pack  PackRange
}

func (s Service) ProcessingVersion(ctx context.Context, org, receiptID string) (Version, error) {
	r, err := s.Receipts.Receipt(ctx, org, receiptID)
	if err != nil {
		return Version{}, err
	}
	if r.VersionID == "" {
		return Version{}, nil
	}
	return s.TrustedVersion(ctx, org, r.Source.CorpusID, r.RecordID, r.VersionID)
}

// Validate outputs at the engine boundary even when the contribution runs locally.
func (s Service) SaveSegmentation(ctx context.Context, org string, v Version, result Segmentation) error {
	sources := newSourceParts(v)
	if result.VersionID != v.ID || result.Recipe == "" || len(result.Segments) == 0 {
		return ErrInvalid
	}
	// Index each Part once; per-segment checks below are proportional to the
	// segment, not to its Part.
	parts := map[string]*partText{}
	blobParts := map[string]string{}
	for i, p := range v.Manifest.Parts {
		if p.Content.Kind == "blob" {
			blobParts[p.Key] = p.Content.BlobSHA256
			continue
		}
		if shared, ok := sources.texts[p.Key]; ok && sources.order[p.Key] == i {
			parts[p.Key] = shared
			continue
		}
		parts[p.Key] = &partText{raw: p.Content.Text}
	}
	for i := range result.Segments {
		p := &result.Segments[i]
		if blobSHA, isBlob := blobParts[p.PartKey]; isBlob {
			if p.Start != 0 || p.End != 0 || p.Text != "" || len(p.Derivation.SourceRanges) > 0 || !validBlobAnchors(p.Derivation.Region, p.Derivation.Temporal, p.Derivation.Modality) {
				return ErrInvalid
			}
			if p.TitleKey != "" {
				title, ok := parts[p.TitleKey]
				if !ok || title.canonical() != p.Title {
					return ErrInvalid
				}
			}
			d := p.Derivation
			if d.UTF8Start != 0 || d.UTF8End != 0 || d.NormalizedSHA256 != blobSHA || d.ModelInputSHA256 != Hash([]byte(d.ModelInput)) || d.ModelTokens > 512 {
				return ErrInvalid
			}
			expected := SegmentID(org, result.ID, *p)
			if p.ID != expected {
				return ErrInvalid
			}
			continue
		}
		if !validTextAnchors(p.Derivation.Region, p.Derivation.Temporal, p.Derivation.Modality) {
			return ErrInvalid
		}
		text, ok := parts[p.PartKey]
		if !ok || p.Start < 0 || p.End < p.Start || p.End > text.runes() {
			return ErrInvalid
		}
		expectedText := text.slice(p.Start, p.End)
		if len(p.Derivation.SourceRanges) > 0 {
			ranges, slices, err := sources.resolve(p.Derivation.SourceRanges)
			if err != nil || ranges[0].PartKey != p.PartKey || ranges[0].Start != p.Start || ranges[0].End != p.End || !validSourceSeparator(p.Derivation.SourceSeparator) {
				return ErrInvalid
			}
			texts := make([]string, len(slices))
			for k, slice := range slices {
				texts[k] = slice.Text
			}
			expectedText = strings.Join(texts, p.Derivation.SourceSeparator)
		}
		if p.Text != expectedText {
			return ErrInvalid
		}
		if p.Start == p.End && p.Title == "" {
			return ErrInvalid
		}
		if p.TitleKey != "" {
			title, ok := parts[p.TitleKey]
			if !ok || title.canonical() != p.Title {
				return ErrInvalid
			}
		}
		d := p.Derivation
		if d.UTF8Start != text.utf8Offset(p.Start) || d.UTF8End != text.utf8Offset(p.End) || d.NormalizedSHA256 != text.hash() || d.ModelInputSHA256 != Hash([]byte(d.ModelInput)) || d.ModelTokens > 512 {
			return ErrInvalid
		}
		expected := SegmentID(org, result.ID, *p)
		if p.ID != expected {
			return ErrInvalid
		}
	}
	expected := StableID("segmentation", org, v.ID, result.Recipe)
	if result.ID != expected {
		return ErrInvalid
	}
	return s.Baseline.SaveSegmentation(ctx, org, result)
}
func SegmentationDigest(result Segmentation) string { b, _ := json.Marshal(result); return Hash(b) }
func (s Service) BaselineProgress(ctx context.Context, org, versionID, state, code string, quarantined bool) error {
	return s.Baseline.BaselineProgress(ctx, org, versionID, state, code, quarantined)
}

// QuarantineVersion quarantines a Version that is not searchable yet with a
// structured reason, listed in its diagnostics.
func (s Service) QuarantineVersion(ctx context.Context, org, versionID string, reason Diagnostic) error {
	return s.Baseline.QuarantineVersion(ctx, org, versionID, reason)
}
func (s Service) Promote(ctx context.Context, org string, seg Segmentation, g Generation) error {
	return s.Baseline.Promote(ctx, org, seg, g)
}

// DefaultHydrationBlobCacheBytes is the default in-memory budget for the
// content-addressed immutable text blob cache used during hydration (64 MiB).
const DefaultHydrationBlobCacheBytes int64 = 64 << 20

// MaxHydrationBlobCacheBytes bounds operator-configured hydration blob cache
// budgets (16 GiB).
const MaxHydrationBlobCacheBytes int64 = 16 << 30

// DefaultHydrationBlobCacheDerivativeShare is the inverse of the largest
// share of a hydration blob cache derivative objects may hold by default.
const DefaultHydrationBlobCacheDerivativeShare = 8

// hydrationBlobCacheShardTarget is the preferred number of independently
// locked cache shards. Small budgets fall back to fewer shards so every shard
// keeps a useful LRU.
const hydrationBlobCacheShardTarget = 32

// minHydrationBlobCacheShardBytes is the smallest per-shard budget worth a
// separate lock and LRU.
const minHydrationBlobCacheShardBytes int64 = 64 << 10

// blobCacheEntryOverhead approximates the per-entry map bucket, doubly-linked
// list node, and string header footprint so tiny blobs cannot bypass maxBytes.
const blobCacheEntryOverhead int64 = 160

// textIndexOverhead approximates a rune index's header and pointer.
const textIndexOverhead int64 = 64

type blobCacheKey struct {
	organization string
	key          string
	sha256       string
	size         int64
	// derivative keys a derivative object (ReadDerivative) apart from every
	// canonical text blob: its bytes are never cut as text.
	derivative bool
	// metadata keys the extensionsMetadata hydration parses from an
	// extensions blob apart from that blob's raw JSON, which Version reads
	// cache under the same (organization, key, sha256, size).
	metadata bool
}

func (k blobCacheKey) cacheable() bool {
	if k.derivative {
		return k.key != "" && k.sha256 != ""
	}
	return k.organization != "" && k.key != "" && k.sha256 != "" && k.size >= 0
}

// blobCacheEntry is one verified immutable blob, resident in a cache or held
// only by the hydrations that read it.
type blobCacheEntry struct {
	key  blobCacheKey
	text string
	// valid and ascii describe the whole text once: when valid, every Part
	// cut at code point boundaries is valid canonical text.
	valid, ascii bool
	// index locates the code points of valid non-ASCII text. It is built on
	// the first cut and, while the entry is resident, charged to its bytes.
	index atomic.Pointer[textIndex]
	// metadata is set, and text empty, on a metadata-keyed entry.
	metadata   *extensionsMetadata
	bytes      int64
	prev, next *blobCacheEntry
	// dprev and dnext link a derivative entry into the cache's derivative
	// LRU list as well.
	dprev, dnext *blobCacheEntry
}

func newBlobEntry(key blobCacheKey, text string) *blobCacheEntry {
	e := &blobCacheEntry{key: key, text: text, valid: ValidText(text)}
	e.ascii = e.valid && utf8.RuneCountInString(text) == len(text)
	e.bytes = blobEntryCost(key, text, nil)
	return e
}

// HydrationBlobCacheStats is a point-in-time snapshot of hydration cache usage.
type HydrationBlobCacheStats struct {
	Bytes    int64
	MaxBytes int64
	Entries  int
}

// blobCacheShard is one independently locked slice of a HydrationBlobCache.
// Its LRU, byte accounting, and derivative sub-list stay within its own
// budget, so concurrent reads of blobs in different shards never contend on
// one lock.
type blobCacheShard struct {
	mu        sync.Mutex
	entries   map[blobCacheKey]*blobCacheEntry
	head      *blobCacheEntry
	tail      *blobCacheEntry
	usedBytes int64

	// derivativeBytes is the share of usedBytes derivative entries hold,
	// bounded by budget/derivativeShare; dhead and dtail order the
	// derivative entries alone, most recently used first.
	derivativeBytes int64
	dhead, dtail    *blobCacheEntry

	budget          int64
	derivativeShare int
}

// HydrationBlobCache is a concurrency-safe, memory-budgeted LRU cache of
// immutable canonical text blobs keyed by (organization, blob_key, sha256, size).
// Its entries are spread over independently locked shards, each with a bounded
// LRU budget of maxBytes/shards. It stores verified immutable bytes only;
// Postgres authorization, current-version, quarantine, ACL, and Tombstone
// checks always run per request.
type HydrationBlobCache struct {
	// blobCacheShard holds shard zero, so a single-shard cache keeps the exact
	// global LRU and accounting it had before sharding.
	blobCacheShard

	maxBytes int64
	shards   []*blobCacheShard

	lookups   *telemetry.Counter
	evictions *telemetry.Counter

	// flights shares concurrent cold reads of one blob across hydrations,
	// and ranges shares concurrent reads of one byte window.
	flights blobFlights
	ranges  blobFlights
}

var hydrationBlobCacheGauges = []telemetry.GaugeDefinition{
	{Name: "quivr_hydration_blob_cache_bytes", Help: "Current estimated bytes held in the hydration immutable text blob LRU cache.", Unit: "By"},
	{Name: "quivr_hydration_blob_cache_max_bytes", Help: "Configured maximum byte budget of the hydration immutable text blob LRU cache.", Unit: "By"},
	{Name: "quivr_hydration_blob_cache_entries", Help: "Current number of immutable text blobs held in the hydration LRU cache.", Unit: "{entry}"},
}

var (
	hydrationBlobCacheMetricsMu  sync.Mutex
	hydrationBlobCacheRegistered bool
	activeHydrationBlobCache     atomic.Pointer[HydrationBlobCache]
)

func registerHydrationBlobCacheGauges(c *HydrationBlobCache) {
	activeHydrationBlobCache.Store(c)
	if !telemetry.Enabled() {
		return
	}
	hydrationBlobCacheMetricsMu.Lock()
	defer hydrationBlobCacheMetricsMu.Unlock()
	if hydrationBlobCacheRegistered {
		return
	}
	telemetry.RegisterGauges(hydrationBlobCacheGauges, func(context.Context) ([]float64, error) {
		if active := activeHydrationBlobCache.Load(); active != nil {
			return active.gaugeValues(), nil
		}
		return []float64{0, 0, 0}, nil
	})
	hydrationBlobCacheRegistered = true
}

// NewHydrationBlobCache constructs a bounded content-addressed LRU cache for
// canonical text blobs and binds its Prometheus/OTel metrics. A non-positive
// maxBytes disables caching and returns nil.
func NewHydrationBlobCache(maxBytes int64) *HydrationBlobCache {
	return newHydrationBlobCache(maxBytes, DefaultHydrationBlobCacheDerivativeShare, 0)
}

// NewHydrationBlobCacheWithDerivativeShare is NewHydrationBlobCache with a
// configured derivative share: derivative objects may hold at most
// 1/share of the byte budget, so image-heavy deployments can reserve a larger
// share for thumbnails. A non-positive share selects the default.
func NewHydrationBlobCacheWithDerivativeShare(maxBytes int64, share int) *HydrationBlobCache {
	return newHydrationBlobCache(maxBytes, share, 0)
}

func newHydrationBlobCache(maxBytes int64, share, shards int) *HydrationBlobCache {
	if maxBytes <= 0 {
		return nil
	}
	if share <= 0 {
		share = DefaultHydrationBlobCacheDerivativeShare
	}
	if shards <= 0 {
		shards = hydrationBlobCacheShardTarget
		for shards > 1 && maxBytes/int64(shards) < minHydrationBlobCacheShardBytes {
			shards >>= 1
		}
	} else {
		// Keep an explicitly requested shard count a power of two and large
		// enough that every shard gets at least one byte of budget.
		for shards > 1 && (shards&(shards-1) != 0 || maxBytes/int64(shards) < 1) {
			shards--
		}
	}
	budget := maxBytes / int64(shards)
	c := &HydrationBlobCache{
		maxBytes:  maxBytes,
		shards:    make([]*blobCacheShard, shards),
		lookups:   telemetry.NewCounter("quivr_hydration_blob_cache_lookups_total", "Hydration immutable text blob cache lookups by result.", []string{"result"}, []string{"hit"}, []string{"miss"}),
		evictions: telemetry.NewCounter("quivr_hydration_blob_cache_evictions_total", "Hydration immutable text blob cache entries evicted to enforce the memory budget.", nil, nil),
	}
	c.blobCacheShard = blobCacheShard{
		entries:         map[blobCacheKey]*blobCacheEntry{},
		budget:          budget,
		derivativeShare: share,
	}
	c.shards[0] = &c.blobCacheShard
	for i := 1; i < shards; i++ {
		c.shards[i] = &blobCacheShard{
			entries:         map[blobCacheKey]*blobCacheEntry{},
			budget:          budget,
			derivativeShare: share,
		}
	}
	registerHydrationBlobCacheGauges(c)
	return c
}

// blobCacheShardIndex hashes (organization, key, sha256, size, derivative,
// metadata) with FNV-1a and masks it to the power-of-two shard count.
func blobCacheShardIndex(key blobCacheKey, shards int) int {
	if shards <= 1 {
		return 0
	}
	const (
		offset64 = uint64(14695981039346656037)
		prime64  = uint64(1099511628211)
	)
	h := offset64
	mix := func(s string) {
		for i := 0; i < len(s); i++ {
			h ^= uint64(s[i])
			h *= prime64
		}
		h ^= 0xff
		h *= prime64
	}
	mix(key.organization)
	mix(key.key)
	mix(key.sha256)
	h ^= uint64(key.size)
	h *= prime64
	if key.derivative {
		h ^= 1
		h *= prime64
	}
	if key.metadata {
		h ^= 2
		h *= prime64
	}
	return int(h & uint64(shards-1))
}

func (c *HydrationBlobCache) shardFor(key blobCacheKey) *blobCacheShard {
	return c.shards[blobCacheShardIndex(key, len(c.shards))]
}

// Stats returns the current estimated byte usage, configured cap, and entry count.
func (c *HydrationBlobCache) Stats() HydrationBlobCacheStats {
	if c == nil {
		return HydrationBlobCacheStats{}
	}
	stats := HydrationBlobCacheStats{MaxBytes: c.maxBytes}
	for _, shard := range c.shards {
		shard.mu.Lock()
		stats.Bytes += shard.usedBytes
		stats.Entries += len(shard.entries)
		shard.mu.Unlock()
	}
	return stats
}

func (c *HydrationBlobCache) gaugeValues() []float64 {
	s := c.Stats()
	return []float64{float64(s.Bytes), float64(s.MaxBytes), float64(s.Entries)}
}

// WriteMetrics renders the cache's Prometheus text metrics. A nil cache writes nothing.
func (c *HydrationBlobCache) WriteMetrics(w io.Writer) {
	if c == nil {
		return
	}
	c.lookups.Write(w)
	c.evictions.Write(w)
	values := c.gaugeValues()
	for i, g := range hydrationBlobCacheGauges {
		telemetry.Gauge(w, g.Name, g.Help, values[i])
	}
}

// blobEntryCost is the estimated memory of an entry holding text and, once
// built, its rune index.
func blobEntryCost(key blobCacheKey, text string, index *textIndex) int64 {
	cost := int64(len(text)) + int64(len(key.organization)+len(key.key)+len(key.sha256)) + blobCacheEntryOverhead
	if index != nil {
		cost += index.cost()
	}
	return cost
}

// extensionsMetadata is what hydration reads from a Version's extensions
// blob: its non-empty common metadata object, as JSON, and its transcript
// index. It is immutable once parsed, so one cached value serves every hit.
type extensionsMetadata struct {
	common     string
	transcript transcriptMetadata
}

// decodeExtensionsMetadata parses the extensions blob data, or fails with
// ErrArtifactCorrupt when it does not decode as the extensions object.
func decodeExtensionsMetadata(data []byte) (*extensionsMetadata, error) {
	var extensions struct {
		Common     struct{ Data json.RawMessage } `json:"quivr.metadata"`
		Transcript struct{ Data json.RawMessage } `json:"audio-transcribe.transcript"`
	}
	if err := json.Unmarshal(data, &extensions); err != nil {
		return nil, ErrArtifactCorrupt
	}
	m := &extensionsMetadata{transcript: decodeTranscript(extensions.Transcript.Data)}
	if raw := extensions.Common.Data; len(raw) > 0 && raw[0] == '{' && string(raw) != "{}" {
		m.common = string(raw)
	}
	return m, nil
}

// cost is the estimated memory m holds beyond its entry; a nil m holds none.
func (m *extensionsMetadata) cost() int64 {
	if m == nil {
		return 0
	}
	return int64(unsafe.Sizeof(*m)) + int64(len(m.common)) + m.transcript.cost()
}

// blobGroup is one distinct blob a hydration batch cuts: its cache key, its
// resident entry when cached, and the span of its requests in batch order.
type blobGroup struct {
	key        blobCacheKey
	entry      *blobCacheEntry
	start, end int
}

// getBatch sets the resident entry of every cached group and reports hits.
func (c *HydrationBlobCache) getBatch(groups []blobGroup) int {
	if c == nil || len(groups) == 0 {
		return 0
	}
	hitCount, missCount := 0, 0
	for i := range groups {
		key := groups[i].key
		if !key.cacheable() {
			continue
		}
		shard := c.shardFor(key)
		shard.mu.Lock()
		if e, ok := shard.entries[key]; ok {
			shard.moveToFront(e)
			groups[i].entry = e
			hitCount++
		} else {
			missCount++
		}
		shard.mu.Unlock()
	}
	if hitCount > 0 {
		c.lookups.Add(hitCount, "hit")
	}
	if missCount > 0 {
		c.lookups.Add(missCount, "miss")
	}
	return hitCount
}

// resident returns the cached entry for key without counting a lookup, or nil.
func (c *HydrationBlobCache) resident(key blobCacheKey) *blobCacheEntry {
	if c == nil || !key.cacheable() {
		return nil
	}
	shard := c.shardFor(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	e := shard.entries[key]
	if e != nil {
		shard.moveToFront(e)
	}
	return e
}

// get returns the cached entry for key, counting the lookup, or nil when key
// is not resident or not cacheable.
func (c *HydrationBlobCache) get(key blobCacheKey) *blobCacheEntry {
	if c == nil || !key.cacheable() {
		return nil
	}
	e := c.resident(key)
	if e != nil {
		c.lookups.Add(1, "hit")
	} else {
		c.lookups.Add(1, "miss")
	}
	return e
}

// derivativeDigestMarker separates a content-addressed object key's
// Organization prefix from the hex SHA-256 of its bytes, as Blobs.Put names
// every object it stores.
const derivativeDigestMarker = "/sha256/"

// derivativeDigest returns the SHA-256 a content-addressed object key names,
// or false for any other key.
func derivativeDigest(objectKey string) (string, bool) {
	i := strings.LastIndex(objectKey, derivativeDigestMarker)
	if i <= 0 {
		return "", false
	}
	digest := objectKey[i+len(derivativeDigestMarker):]
	if len(digest) != sha256.Size*2 {
		return "", false
	}
	for _, c := range digest {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return "", false
		}
	}
	return digest, true
}

// derivativeShare is the default inverse of the largest share of the cache's
// byte budget derivative objects may hold together, so image searches never
// flush more than that share of the canonical text hydration reads. A
// derivative admitted over the share evicts the least recently used ones.
const derivativeShare = DefaultHydrationBlobCacheDerivativeShare

// ReadDerivative returns the bytes of the immutable derivative object
// objectKey names, such as a thumbnail, calling read on a miss. A
// content-addressed key ("<prefix>/sha256/<hex digest>") is cached, and
// concurrent misses of it share one read, but only once its bytes hash to
// that digest: other bytes are returned uncached, and any other key is read
// every time. The key's prefix binds it to one Organization, so a cached
// object answers only callers that hydrated that exact key. Derivatives hold
// at most 1/derivativeShare of the cache's byte budget (configurable through
// NewHydrationBlobCacheWithDerivativeShare), never share entries with
// canonical text, and are not counted as hydration lookups. The caller owns
// the returned bytes. A nil cache always calls read.
func (c *HydrationBlobCache) ReadDerivative(ctx context.Context, objectKey string, read func(context.Context) ([]byte, error)) ([]byte, error) {
	digest, ok := derivativeDigest(objectKey)
	if c == nil || !ok {
		return read(ctx)
	}
	key := blobCacheKey{key: objectKey, sha256: digest, derivative: true}
	if e := c.resident(key); e != nil {
		return []byte(e.text), nil
	}
	e, err := c.flights.do(ctx, key, func(ctx context.Context) (*blobCacheEntry, error) {
		// An earlier flight may have admitted the object since this miss.
		if e := c.resident(key); e != nil {
			return e, nil
		}
		data, err := read(ctx)
		if err != nil {
			return nil, err
		}
		e := &blobCacheEntry{key: key, text: string(data)}
		if Hash(data) == digest {
			e = c.put(e)
		}
		return e, nil
	})
	if err != nil {
		return nil, err
	}
	return []byte(e.text), nil
}

// put admits a new, unshared entry and returns the resident entry for its
// key: e, or the one already cached. An entry over the budget stays transient.
func (c *HydrationBlobCache) put(e *blobCacheEntry) *blobCacheEntry {
	if c == nil || !e.key.cacheable() {
		return e
	}
	e.bytes = blobEntryCost(e.key, e.text, e.index.Load()) + e.metadata.cost()
	shard := c.shardFor(e.key)
	if e.bytes > shard.budget {
		return e
	}
	shard.mu.Lock()
	if existing, ok := shard.entries[e.key]; ok {
		shard.moveToFront(existing)
		shard.mu.Unlock()
		return existing
	}
	evicted := 0
	if e.key.derivative {
		if e.bytes > shard.derivativeBudget() {
			shard.mu.Unlock()
			return e
		}
		evicted = shard.evictDerivativesLocked(e.bytes)
	}
	evicted += shard.evictLocked(e.bytes)
	shard.entries[e.key] = e
	shard.pushFront(e)
	shard.usedBytes += e.bytes
	if e.key.derivative {
		shard.derivativeBytes += e.bytes
	}
	shard.mu.Unlock()
	if evicted > 0 {
		c.evictions.Add(evicted)
	}
	return e
}

func (s *blobCacheShard) derivativeBudget() int64 {
	return s.budget / int64(s.derivativeShare)
}

// runeIndex returns the code point index of e's valid text, building it on
// first use. A resident entry is charged for the index, which may evict
// least recently used entries, e included, to stay within the budget.
func (c *HydrationBlobCache) runeIndex(e *blobCacheEntry) textIndex {
	if e.ascii {
		return textIndex{text: e.text, runes: len(e.text)}
	}
	if ix := e.index.Load(); ix != nil {
		return *ix
	}
	ix := newTextIndex(e.text)
	if !e.index.CompareAndSwap(nil, ix) {
		return *e.index.Load()
	}
	if c == nil {
		return *ix
	}
	shard := c.shardFor(e.key)
	evicted := 0
	shard.mu.Lock()
	if shard.entries[e.key] == e {
		cost := blobEntryCost(e.key, e.text, ix) + e.metadata.cost()
		shard.usedBytes += cost - e.bytes
		if e.key.derivative {
			shard.derivativeBytes += cost - e.bytes
		}
		e.bytes = cost
		evicted = shard.evictLocked(0)
	}
	shard.mu.Unlock()
	if evicted > 0 {
		c.evictions.Add(evicted)
	}
	return *ix
}

// evictLocked evicts least recently used entries until incoming more bytes
// fit the shard's budget, and returns how many it evicted.
func (s *blobCacheShard) evictLocked(incoming int64) int {
	evicted := 0
	for s.usedBytes+incoming > s.budget && s.tail != nil {
		s.removeLocked(s.tail)
		evicted++
	}
	return evicted
}

// evictDerivativesLocked evicts least recently used derivative entries until
// incoming more derivative bytes fit their share, and returns how many it
// evicted.
func (s *blobCacheShard) evictDerivativesLocked(incoming int64) int {
	evicted := 0
	for s.derivativeBytes+incoming > s.derivativeBudget() && s.dtail != nil {
		s.removeLocked(s.dtail)
		evicted++
	}
	return evicted
}

// removeLocked drops a resident entry and releases its bytes.
func (s *blobCacheShard) removeLocked(victim *blobCacheEntry) {
	s.unlink(victim)
	delete(s.entries, victim.key)
	s.usedBytes -= victim.bytes
	if victim.key.derivative {
		s.derivativeBytes -= victim.bytes
	}
}

func (s *blobCacheShard) moveToFront(e *blobCacheEntry) {
	if s.head == e {
		return
	}
	s.unlink(e)
	s.pushFront(e)
}

func (s *blobCacheShard) pushFront(e *blobCacheEntry) {
	e.prev = nil
	e.next = s.head
	if s.head != nil {
		s.head.prev = e
	} else {
		s.tail = e
	}
	s.head = e
	if e.key.derivative {
		e.dprev = nil
		e.dnext = s.dhead
		if s.dhead != nil {
			s.dhead.dprev = e
		} else {
			s.dtail = e
		}
		s.dhead = e
	}
}

func (s *blobCacheShard) unlink(e *blobCacheEntry) {
	if e.prev != nil {
		e.prev.next = e.next
	} else {
		s.head = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		s.tail = e.prev
	}
	e.prev = nil
	e.next = nil
	if e.key.derivative {
		if e.dprev != nil {
			e.dprev.dnext = e.dnext
		} else {
			s.dhead = e.dnext
		}
		if e.dnext != nil {
			e.dnext.dprev = e.dprev
		} else {
			s.dtail = e.dprev
		}
		e.dprev = nil
		e.dnext = nil
	}
}

// runeIndexStride is the code point spacing of a textIndex's byte offset
// marks: a lookup steps over at most runeIndexStride-1 code points, and the
// marks of non-ASCII text cost at most 1/16 of its bytes.
const runeIndexStride = 128

// textIndex locates code points in valid canonical text without decoding it
// to []rune. ASCII text addresses bytes directly; other text keeps the byte
// offset of every runeIndexStride-th code point and steps forward from the
// nearest one. Coordinates are those of []rune(text).
type textIndex struct {
	text  string
	runes int
	marks []int // nil for ASCII text
}

// newTextIndex indexes valid non-ASCII text.
func newTextIndex(text string) *textIndex {
	n := utf8.RuneCountInString(text)
	marks := make([]int, 0, (n+runeIndexStride-1)/runeIndexStride)
	for i, off := 0, 0; off < len(text); i++ {
		if i%runeIndexStride == 0 {
			marks = append(marks, off)
		}
		off += utf8Len(text[off])
	}
	return &textIndex{text: text, runes: n, marks: marks}
}

// indexText indexes one Part's text, or reports that it is not valid
// canonical text.
func indexText(text string) (textIndex, bool) {
	if !ValidText(text) {
		return textIndex{}, false
	}
	if utf8.RuneCountInString(text) == len(text) {
		return textIndex{text: text, runes: len(text)}, true
	}
	return *newTextIndex(text), true
}

func (x *textIndex) cost() int64 { return textIndexOverhead + int64(cap(x.marks))*8 }

// utf8Len is the byte length of the code point that lead byte b starts in
// valid UTF-8.
func utf8Len(b byte) int {
	switch {
	case b < 0x80:
		return 1
	case b < 0xE0:
		return 2
	case b < 0xF0:
		return 3
	}
	return 4
}

// step is the byte offset k code points after byte offset off.
func (x *textIndex) step(off, k int) int {
	if x.marks == nil {
		return off + k
	}
	for ; k > 0; k-- {
		off += utf8Len(x.text[off])
	}
	return off
}

// offset is the byte offset of code point n, for 0 <= n <= runes.
func (x *textIndex) offset(n int) int {
	if x.marks == nil {
		return n
	}
	if n == x.runes {
		return len(x.text)
	}
	return x.step(x.marks[n/runeIndexStride], n%runeIndexStride)
}

// runeAt is the number of code points before byte offset b, a code point
// boundary of text.
func (x *textIndex) runeAt(b int) int {
	if x.marks == nil {
		return b
	}
	i := sort.SearchInts(x.marks, b+1) - 1
	n, off := i*runeIndexStride, x.marks[i]
	for off < b {
		off += utf8Len(x.text[off])
		n++
	}
	return n
}

// cut is an independent copy of code points [start, end) of the Part at
// bytes [b0, b1) of text, whose ends are code point boundaries, so callers
// never pin a cache entry. It is string([]rune(text[b0:b1])[start:end]) when
// that slice is in bounds.
func (x *textIndex) cut(b0, b1, start, end int) (string, bool) {
	if start < 0 || end < start {
		return "", false
	}
	base := x.runeAt(b0)
	if end > x.runes-base {
		return "", false
	}
	from := x.offset(base + start)
	var to int
	if end-start < runeIndexStride {
		to = x.step(from, end-start)
	} else {
		to = x.offset(base + end)
	}
	if to > b1 {
		return "", false
	}
	return strings.Clone(x.text[from:to]), true
}

// runeBoundary reports whether byte offset i of s starts a code point or ends s.
func runeBoundary(s string, i int) bool { return i == len(s) || utf8.RuneStart(s[i]) }

// blobReadParallelism bounds the concurrent canonical blob reads of one
// hydration batch, its prefetched reads included, matching the S3
// transport's idle connection pool so a search page's cold blobs, leads
// included, complete in a single round-trip wave.
const blobReadParallelism = 128

// packedRangeMinBlobBytes is the smallest blob worth reading a packed
// sub-range from instead of the whole object.
const packedRangeMinBlobBytes int64 = 64 << 10

// HydrationAtomicityChecker reports whether Baseline.Hydrate executes under a
// single consistent visibility fence for a batch of n candidates. Backends that
// shard large batches across independent connections return false so Service.Hydrate
// preserves the post-lookup RecheckHydration fence even when BlobCache serves
// every excerpt locally.
type HydrationAtomicityChecker interface {
	HydrateIsAtomic(ctx context.Context, candidates int) bool
}

// Hydrator reads the canonical text of authorized, current candidates. The
// search path has no submission, materialization or publication capability.
type Hydrator struct {
	Baseline  HydrationStore
	Blobs     BlobReader
	BlobCache *HydrationBlobCache
}

func (s Service) Hydrator() Hydrator {
	return Hydrator{Baseline: s.Baseline, Blobs: s.Blobs, BlobCache: s.BlobCache}
}

func (s Service) Hydrate(ctx context.Context, scope corpus.Scope, cs []Candidate) (map[int]Hydrated, error) {
	return s.Hydrator().Hydrate(ctx, scope, cs)
}

// Hydrate rechecks candidates and reads their excerpts from canonical storage
// as one batch: one lookup, one read per distinct uncached blob, then one recheck
// when any uncached blob was read from canonical storage, while the lookup ran
// (StreamingHydrator) or after it, or the initial lookup
// spanned multiple independent shards, since access and currentness may change
// while bytes are fetched or between shards. When every blob is served
// synchronously from BlobCache under a single atomic lookup, the initial
// Baseline.Hydrate already enforces every visibility and currentness fence.
// A LeadHydrator's inline leads are cut in the same excerpt pass as their
// candidates and share their candidates' fences and recheck.
// Projected lead copies (WithLeadPassages) read after the lookup's fence
// are rechecked like blobs.
// The result holds, at each candidate's index, its hydration, or nothing when
// the caller may not read it or it is no longer current.
func (s Hydrator) Hydrate(ctx context.Context, scope corpus.Scope, cs []Candidate) (map[int]Hydrated, error) {
	if err := scope.Require(corpus.ActionContentHydrate); err != nil {
		return nil, err
	}
	if len(cs) == 0 {
		return map[int]Hydrated{}, nil
	}
	// Projected lead copies are read after the lookup's fence, like blobs:
	// a lookup that asked for any must recheck before returning them.
	var readLeadCopies atomic.Bool
	if read := LeadPassagesFrom(ctx); read != nil {
		ctx = WithLeadPassages(ctx, func(ctx context.Context, requests []LeadPassage) (map[int]string, error) {
			if len(requests) > 0 {
				readLeadCopies.Store(true)
			}
			return read(ctx, requests)
		})
	}
	// A StreamingHydrator's completed parts start their blob reads while
	// its other parts are still looked up.
	var located map[int]Located
	var pre *blobPrefetch
	var err error
	if streaming, ok := s.Baseline.(StreamingHydrator); ok {
		pre = s.newBlobPrefetch(ctx, scope.Organization)
		defer pre.stop()
		if located, err = streaming.HydrateStreaming(pre.ctx, scope, cs, pre.start); err != nil {
			return nil, pre.failure(err)
		}
	} else if located, err = s.Baseline.Hydrate(ctx, scope, cs); err != nil {
		return nil, err
	}
	inlineLeads := s.HydratesLeads()
	// Distinct inline leads are cut with the candidates, at indexes after them.
	var leadAt map[*Located]int
	if inlineLeads {
		for i := range cs {
			lead := located[i].Lead
			if lead == nil {
				continue
			}
			if _, ok := leadAt[lead]; ok {
				continue
			}
			if leadAt == nil {
				leadAt = map[*Located]int{}
			}
			at := len(cs) + len(leadAt)
			leadAt[lead] = at
			located[at] = *lead
		}
	}
	excerpts, readBlobs, err := s.excerpts(ctx, scope.Organization, located, pre)
	if err != nil {
		return nil, err
	}
	// A prefetched read may have admitted its blob to BlobCache before the
	// excerpt pass looked it up: it was still read from canonical storage.
	readBlobs = readBlobs || pre.readAny()
	out := make(map[int]Hydrated, len(located))
	found := make([]int, 0, len(located))
	for i := range cs {
		l, ok := located[i]
		if !ok {
			continue
		}
		l.Hydrated.Segment.Text = excerpts[i]
		l.applyTranscript(decodeTranscript(l.Transcript))
		if inlineLeads && cs[i].IncludeLead && l.Segment.Derivation.Ordinal > 0 {
			lead := &Lead{}
			if l.Lead != nil && l.Lead.Segment.ID != l.Segment.ID {
				lead = &Lead{SegmentID: l.Lead.Segment.ID, Text: excerpts[leadAt[l.Lead]]}
			}
			l.Hydrated.Lead = lead
		}
		out[i] = l.Hydrated
		found = append(found, i)
	}
	atomicLookup := true
	if checker, ok := s.Baseline.(HydrationAtomicityChecker); ok {
		atomicLookup = checker.HydrateIsAtomic(ctx, len(cs))
	}
	if len(found) == 0 || (!readBlobs && !readLeadCopies.Load() && atomicLookup) {
		return out, nil
	}
	recheck := make([]Candidate, len(found))
	for j, i := range found {
		recheck[j] = cs[i]
	}
	still, err := s.RecheckHydration(ctx, scope, recheck)
	if err != nil {
		return nil, err
	}
	for j, i := range found {
		if !still[j] {
			delete(out, i)
		}
	}
	return out, nil
}

func (l *Located) applyTranscript(transcript transcriptMetadata) {
	segment := &l.Segment
	audio := l.Media
	if audio == nil || audio.Modality != ModalityAudio {
		audio = l.TranscriptAudio
	}
	if anchor := transcript.audioAnchor(*segment, audio != nil); anchor != nil {
		segment.Derivation.Temporal = anchor
		if audio != nil {
			segment.Derivation.Modality = ModalityAudio
			l.Media = audio
		}
	}
	if l.Media != nil && l.Media.Modality == ModalityAudio && transcript.DurationMS != nil && *transcript.DurationMS > 0 {
		media := *l.Media
		// transcript may be cached: each hydration owns its duration.
		durationMS := *transcript.DurationMS
		media.DurationMS = &durationMS
		l.Media = &media
	}
}

// HydratesLeads reports whether Hydrate resolves Candidate.IncludeLead inline,
// so callers need no separate LeadSegments lookup and lead hydration.
func (s Hydrator) HydratesLeads() bool {
	h, ok := s.Baseline.(LeadHydrator)
	return ok && h.HydratesLeads()
}

// RecheckHydration verifies currentness and access without rereading Parts.
func (s Hydrator) RecheckHydration(ctx context.Context, scope corpus.Scope, candidates []Candidate) (map[int]bool, error) {
	if err := scope.Require(corpus.ActionContentHydrate); err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	if guard, ok := s.Baseline.(HydrationRechecker); ok {
		return guard.RecheckHydration(ctx, scope, candidates)
	}
	hydrated, err := s.Baseline.Hydrate(ctx, scope, candidates)
	if err != nil {
		return nil, err
	}
	still := make(map[int]bool, len(hydrated))
	for i := range hydrated {
		still[i] = true
	}
	return still, nil
}

// LeadSegments resolves the opening (lowest-ordinal) text segment ID per
// segmentation when the underlying BaselineRepository supports it.
func (s Hydrator) LeadSegments(ctx context.Context, scope corpus.Scope, refs []LeadSegmentRef) (map[string]string, error) {
	if err := scope.Require(corpus.ActionContentHydrate); err != nil {
		return nil, err
	}
	if len(refs) == 0 {
		return map[string]string{}, nil
	}
	locator, ok := s.Baseline.(LeadSegmentLocator)
	if !ok {
		return map[string]string{}, nil
	}
	return locator.LeadSegments(ctx, scope.Organization, refs)
}

// excerpts reads each distinct blob of a batch once, serving verified immutable
// blobs from BlobCache when present and reading only misses concurrently from
// canonical storage, then cuts and checksum-verifies each candidate's excerpt.
// Concurrent batches missing the same cacheable blob share one read. The first
// failed read fails the batch at once and cancels its other reads. It also
// reports whether any uncached blob had to be read from canonical storage.
// A blob pre started reading during the lookup is taken from pre.
func (s Hydrator) excerpts(ctx context.Context, org string, located map[int]Located, pre *blobPrefetch) (_ map[int]string, _ bool, err error) {
	var cutTime *atomic.Int64
	if parent := trace.SpanFromContext(ctx); parent.IsRecording() {
		var span trace.Span
		ctx, span = parent.TracerProvider().Tracer("quivr").Start(ctx, "content.hydrate.excerpts")
		cutTime = new(atomic.Int64)
		defer func() {
			// Cuts can overlap one another and canonical reads.
			span.SetAttributes(attribute.Int64("quivr.excerpt.cut_ns", cutTime.Load()))
			telemetry.Fail(span, err)
			span.End()
		}()
	}
	// A request cuts one source excerpt of a candidate from its blob, into
	// pieces[at], or, with ranges, all of a candidate's excerpts from its
	// legacy Manifest blob, into pieces[at:at+len(ranges)].
	type request struct {
		group, at int
		source    SourceRange
		pack      PackRange
		ranges    []SourceRange
		metadata  bool
		digest    string
	}
	var regionOnly map[int]bool
	total := 0
	for i, l := range located {
		switch {
		case l.VerifiedText:
		case len(l.Sources) == 0 && l.Blob.Key == "" && l.ManifestBlob.Key == "" && (l.Segment.Derivation.Region != nil || l.Segment.Derivation.Temporal != nil) && l.Segment.Start == 0 && l.Segment.End == 0:
			if regionOnly == nil {
				regionOnly = map[int]bool{}
			}
			regionOnly[i] = true
		case len(l.Sources) == 0 && l.ManifestBlob.Key != "" && len(l.Segment.Derivation.SourceRanges) > 0:
			total += len(l.Segment.Derivation.SourceRanges)
		case len(l.Sources) > 0:
			total += len(l.Sources)
		default:
			total++
		}
	}
	// pieces holds every candidate's source excerpts; slices views each
	// candidate's own, capped so a caller appending cannot reach another's.
	pieces := make([]SourceExcerpt, total)
	slices := make(map[int][]SourceExcerpt, len(located)-len(regionOnly))
	requests := make([]request, 0, total)
	groups := make([]blobGroup, 0, total)
	// A blob read for its extensions metadata is grouped apart from any text
	// cut from the same object.
	type groupID struct {
		key      string
		metadata bool
	}
	groupOf := make(map[groupID]int, total)
	addRequest := func(blob Blob, r request) error {
		id := groupID{blob.Key, r.metadata}
		g, ok := groupOf[id]
		if !ok {
			g = len(groups)
			groupOf[id] = g
			groups = append(groups, blobGroup{key: blobCacheKey{organization: org, key: blob.Key, sha256: blob.SHA256, size: blob.Size, metadata: r.metadata}})
		} else if k := groups[g].key; k.sha256 != blob.SHA256 || k.size != blob.Size {
			return ErrArtifactCorrupt
		}
		r.group = g
		groups[g].end++
		requests = append(requests, r)
		return nil
	}
	at := 0
	var metadataAt []int
	for i, l := range located {
		if l.ExtensionsBlob.Key != "" {
			if err := addRequest(l.ExtensionsBlob, request{at: len(metadataAt), metadata: true}); err != nil {
				return nil, false, err
			}
			metadataAt = append(metadataAt, i)
		}
		if l.VerifiedText || regionOnly[i] {
			continue
		}
		var err error
		n := 1
		switch {
		case len(l.Sources) == 0 && l.ManifestBlob.Key != "" && len(l.Segment.Derivation.SourceRanges) > 0:
			n = len(l.Segment.Derivation.SourceRanges)
			err = addRequest(l.ManifestBlob, request{at: at, ranges: l.Segment.Derivation.SourceRanges})
		case len(l.Sources) > 0:
			n = len(l.Sources)
			for k, source := range l.Sources {
				if err = addRequest(source.Blob, request{at: at + k, source: source.Range, pack: source.Pack}); err != nil {
					break
				}
			}
		default:
			err = addRequest(l.Blob, request{at: at, source: SourceRange{PartKey: l.Segment.PartKey, Start: l.Segment.Start, End: l.Segment.End}, pack: l.Pack, digest: l.TextSHA256})
		}
		if err != nil {
			return nil, false, err
		}
		slices[i] = pieces[at : at+n : at+n]
		at += n
	}
	// Order requests by group: groups[g] owns order[groups[g].start:groups[g].end].
	next := 0
	for g := range groups {
		count := groups[g].end
		groups[g].start, groups[g].end = next, next
		next += count
	}
	order := make([]int, len(requests))
	for j, r := range requests {
		order[groups[r.group].end] = j
		groups[r.group].end++
	}
	metadata := make([]*extensionsMetadata, len(metadataAt))
	// cutBlob writes the excerpts of one group's requests into their pieces;
	// requests of distinct groups write distinct pieces.
	cutBlob := func(e *blobCacheEntry, g blobGroup) error {
		if cutTime != nil {
			start := time.Now()
			defer func() { cutTime.Add(int64(time.Since(start))) }()
		}
		blob := e.text
		var manifestParts map[string]string
		var manifestIndexes map[string]textIndex
		var whole textIndex
		indexed := false
		var parts map[[2]int64]textIndex
		for _, j := range order[g.start:g.end] {
			req := &requests[j]
			if req.metadata {
				// A metadata group's entry is always a parsed one.
				metadata[req.at] = e.metadata
				continue
			}
			if len(req.ranges) > 0 {
				if manifestParts == nil {
					var manifest Manifest
					if err := json.Unmarshal([]byte(blob), &manifest); err != nil {
						return ErrArtifactCorrupt
					}
					manifestParts = make(map[string]string, len(manifest.Parts))
					manifestIndexes = make(map[string]textIndex, len(manifest.Parts))
					for _, part := range manifest.Parts {
						if part.Content.Kind == "text" {
							manifestParts[part.Key] = part.Content.Text
						}
					}
				}
				for k, r := range req.ranges {
					ix, ok := manifestIndexes[r.PartKey]
					if !ok {
						partText, exists := manifestParts[r.PartKey]
						if !exists {
							return ErrArtifactCorrupt
						}
						if ix, ok = indexText(partText); !ok {
							return ErrArtifactCorrupt
						}
						manifestIndexes[r.PartKey] = ix
					}
					cut, valid := ix.cut(0, len(ix.text), r.Start, r.End)
					if !valid {
						return ErrArtifactCorrupt
					}
					pieces[req.at+k] = SourceExcerpt{SourceRange: r, Text: cut}
				}
				continue
			}
			bounds, err := req.pack.bounds(int64(len(blob)))
			if err != nil {
				return err
			}
			b0, b1 := int(bounds[0]), int(bounds[1])
			var ix textIndex
			if e.valid {
				// Within valid text, a Part is valid exactly when it is cut at
				// code point boundaries, so the blob's index serves every Part.
				if !runeBoundary(blob, b0) || !runeBoundary(blob, b1) {
					return ErrArtifactCorrupt
				}
				if !indexed {
					whole, indexed = s.BlobCache.runeIndex(e), true
				}
				ix = whole
			} else {
				var ok bool
				if ix, ok = parts[bounds]; !ok {
					if ix, ok = indexText(blob[b0:b1]); !ok {
						return ErrArtifactCorrupt
					}
					if parts == nil {
						parts = map[[2]int64]textIndex{}
					}
					parts[bounds] = ix
				}
				b0, b1 = 0, len(ix.text)
			}
			r := req.source
			cut, valid := ix.cut(b0, b1, r.Start, r.End)
			if !valid {
				return ErrArtifactCorrupt
			}
			pieces[req.at] = SourceExcerpt{SourceRange: r, Text: cut}
		}
		return nil
	}
	// packedSpan returns the byte window covering every request of g when all
	// of them cut a packed sub-range much smaller than the shared blob.
	packedSpan := func(g blobGroup) (start, length int64, ok bool) {
		if g.key.size <= packedRangeMinBlobBytes {
			return 0, 0, false
		}
		start, end := int64(math.MaxInt64), int64(0)
		for _, j := range order[g.start:g.end] {
			req := &requests[j]
			if req.metadata || len(req.ranges) > 0 || req.digest == "" || req.pack.Offset == nil || req.pack.Length == nil {
				return 0, 0, false
			}
			bounds, err := req.pack.bounds(g.key.size)
			if err != nil {
				return 0, 0, false
			}
			if bounds[0] < start {
				start = bounds[0]
			}
			if bounds[1] > end {
				end = bounds[1]
			}
		}
		if end <= start || end-start > g.key.size/2 {
			return 0, 0, false
		}
		return start, end - start, true
	}
	// readPackedRange fetches one byte window, coalescing concurrent reads of
	// the same window across hydrations when BlobCache is available.
	readPackedRange := func(ctx context.Context, key blobCacheKey, offset, count int64) (string, error) {
		reader, ok := s.Blobs.(RangeBlobReader)
		if !ok {
			return "", errors.New("canonical blob range reads unavailable")
		}
		read := func(ctx context.Context) (*blobCacheEntry, error) {
			body, err := reader.ReadRange(ctx, key.key, offset, count)
			if err != nil {
				return nil, err
			}
			if body == nil {
				return nil, errors.New("canonical blob range read returned no body")
			}
			data, err := io.ReadAll(io.LimitReader(body, count+1))
			body.Close()
			if err != nil {
				return nil, err
			}
			if int64(len(data)) != count {
				return nil, ErrArtifactCorrupt
			}
			return &blobCacheEntry{key: key, text: string(data)}, nil
		}
		if s.BlobCache == nil || !key.cacheable() {
			e, err := read(ctx)
			if err != nil {
				return "", err
			}
			return e.text, nil
		}
		rangeKey := key
		rangeKey.key = fmt.Sprintf("%s#bytes:%d:%d", key.key, offset, count)
		rangeKey.size = count
		e, err := s.BlobCache.ranges.do(ctx, rangeKey, read)
		if err != nil {
			return "", err
		}
		return e.text, nil
	}
	// cutPackedRange cuts requests of g from a fetched span and verifies every
	// resulting excerpt against its recorded digest before anything is kept.
	cutPackedRange := func(g blobGroup, text string, start int64) error {
		ix, ok := indexText(text)
		if !ok {
			return ErrArtifactCorrupt
		}
		for _, j := range order[g.start:g.end] {
			req := &requests[j]
			bounds, err := req.pack.bounds(g.key.size)
			if err != nil {
				return err
			}
			b0, b1 := bounds[0]-start, bounds[1]-start
			if b0 < 0 || b1 > int64(len(text)) {
				return ErrArtifactCorrupt
			}
			if !runeBoundary(text, int(b0)) || !runeBoundary(text, int(b1)) {
				return ErrArtifactCorrupt
			}
			cut, valid := ix.cut(int(b0), int(b1), req.source.Start, req.source.End)
			if !valid || !hashMatches(cut, req.digest) {
				return ErrArtifactCorrupt
			}
			pieces[req.at] = SourceExcerpt{SourceRange: req.source, Text: cut}
		}
		return nil
	}
	s.BlobCache.getBatch(groups)
	var misses []int
	for g := range groups {
		if e := groups[g].entry; e != nil {
			if err := cutBlob(e, groups[g]); err != nil {
				return nil, false, err
			}
			continue
		}
		misses = append(misses, g)
	}
	readBlobs := len(misses) > 0
	if readBlobs {
		batch, cancel := context.WithCancel(ctx)
		defer cancel()
		var mu sync.Mutex
		var failure error
		fail := func(err error) {
			mu.Lock()
			if failure == nil {
				failure = err
			}
			mu.Unlock()
			cancel()
		}
		var wg sync.WaitGroup
		// Reads share pre's slots, so prefetched and late reads together stay
		// within blobReadParallelism; waiting on a prefetched read takes none.
		slots := pre.readSlots()
		if slots == nil {
			slots = make(chan struct{}, min(blobReadParallelism, len(misses)))
		}
		for _, g := range misses {
			prefetched := pre.flight(groups[g].key)
			if prefetched == nil {
				select {
				case slots <- struct{}{}:
				case <-batch.Done():
				}
			}
			if batch.Err() != nil {
				fail(ctx.Err())
				break
			}
			wg.Add(1)
			go func(g blobGroup) {
				defer wg.Done()
				if prefetched == nil {
					defer func() { <-slots }()
				}
				defer func() {
					if r := recover(); r != nil {
						fail(recoveredBlobPanic(r))
					}
				}()
				if prefetched != nil {
					e, err := prefetched.wait(batch)
					if err == nil {
						err = cutBlob(e, g)
					}
					if err != nil {
						fail(err)
					}
					return
				}
				if start, length, ok := packedSpan(g); ok {
					if text, rangeErr := readPackedRange(batch, g.key, start, length); rangeErr == nil {
						if cutPackedRange(g, text, start) == nil {
							return
						}
					}
					if batch.Err() != nil {
						fail(batch.Err())
						return
					}
				}
				// Verify the whole shared object once through Read before slicing Parts.
				e, err := s.readBlob(batch, g.key)
				if err == nil {
					err = cutBlob(e, g)
				}
				if err != nil {
					fail(err)
				}
			}(groups[g])
		}
		wg.Wait()
		if failure != nil {
			return nil, readBlobs, failure
		}
	}
	for at, i := range metadataAt {
		l := located[i]
		// The parsed metadata may be shared through BlobCache: each
		// hydration gets its own copy of the common metadata bytes.
		if m := metadata[at]; m.common != "" {
			l.CommonMetadata = json.RawMessage(m.common)
		} else {
			l.CommonMetadata = nil
		}
		l.applyTranscript(metadata[at].transcript)
		located[i] = l
	}
	out := make(map[int]string, len(located))
	for i, l := range located {
		if l.VerifiedText {
			out[i] = l.Segment.Text
		}
	}
	for i := range regionOnly {
		if !hashMatches("", located[i].TextSHA256) {
			return nil, readBlobs, fmt.Errorf("canonical excerpt mismatch: %w", ErrArtifactCorrupt)
		}
		out[i] = ""
	}
	for i, pieces := range slices {
		text := pieces[0].Text
		if len(pieces) > 1 {
			separator := located[i].Segment.Derivation.SourceSeparator
			n := len(separator) * (len(pieces) - 1)
			for _, p := range pieces {
				n += len(p.Text)
			}
			var b strings.Builder
			b.Grow(n)
			for k, p := range pieces {
				if k > 0 {
					b.WriteString(separator)
				}
				b.WriteString(p.Text)
			}
			text = b.String()
		}
		if !hashMatches(text, located[i].TextSHA256) {
			return nil, readBlobs, fmt.Errorf("canonical excerpt mismatch: %w", ErrArtifactCorrupt)
		}
		out[i] = text
		l := located[i]
		if len(l.Sources) > 0 || (l.ManifestBlob.Key != "" && len(l.Segment.Derivation.SourceRanges) > 0) {
			l.Segment.SourceExcerpts = pieces
			located[i] = l
		}
	}
	return out, readBlobs, nil
}

// verifiedBlobReader returns bytes only after verifying the full object.
type verifiedBlobReader interface {
	ReadVerified(context.Context, Blob) ([]byte, error)
}

// RangeBlobReader optionally reads an exact byte window of an immutable
// object. Canonical hydration uses it to fetch only the spanned bytes of
// packed text Parts; every returned excerpt is still verified against its
// recorded digest, and any range failure falls back to a verified full read.
type RangeBlobReader interface {
	ReadRange(ctx context.Context, key string, offset, count int64) (io.ReadCloser, error)
}

// readBlob reads a missed blob, through one shared flight per cacheable key
// when BlobCache is set, and admits it to BlobCache only when its bytes match
// the size and SHA-256 that canonical storage recorded. A metadata key's
// entry holds only the extensionsMetadata parsed from the blob, never its
// raw JSON.
func (s Hydrator) readBlob(ctx context.Context, key blobCacheKey) (*blobCacheEntry, error) {
	read := func(ctx context.Context) (*blobCacheEntry, error) {
		// An earlier flight may have admitted the blob since this batch missed.
		if e := s.BlobCache.resident(key); e != nil {
			return e, nil
		}
		blob := Blob{Key: key.key, SHA256: key.sha256, Size: key.size}
		reader, verified := s.Blobs.(verifiedBlobReader)
		var data []byte
		var err error
		if verified {
			data, err = reader.ReadVerified(ctx, blob)
		} else {
			data, err = s.Blobs.Read(ctx, blob)
		}
		if err != nil {
			return nil, err
		}
		var e *blobCacheEntry
		if key.metadata {
			m, err := decodeExtensionsMetadata(data)
			if err != nil {
				return nil, err
			}
			e = &blobCacheEntry{key: key, metadata: m}
		} else {
			e = newBlobEntry(key, string(data))
		}
		if s.BlobCache != nil && key.cacheable() && int64(len(data)) == key.size && (verified || Hash(data) == key.sha256) {
			e = s.BlobCache.put(e)
		}
		return e, nil
	}
	if s.BlobCache == nil || !key.cacheable() {
		return read(ctx)
	}
	return s.BlobCache.flights.do(ctx, key, read)
}

// blobPrefetch reads the uncached blobs of a StreamingHydrator's completed
// lookup parts while its other parts are still looked up. Its reads share one
// set of blobReadParallelism slots with the excerpt pass. The first failed
// read cancels ctx, the lookup's context, with its error as cause. A nil
// *blobPrefetch prefetches nothing.
type blobPrefetch struct {
	s   Hydrator
	org string
	// ctx scopes the lookup and every prefetched read; cancel ends both.
	ctx    context.Context
	cancel context.CancelCauseFunc
	slots  chan struct{}
	wg     sync.WaitGroup
	mu     sync.Mutex
	reads  map[blobCacheKey]*prefetchedBlob
}

// prefetchedBlob is one prefetched read; done closes once entry or err is set.
type prefetchedBlob struct {
	done  chan struct{}
	entry *blobCacheEntry
	err   error
}

func (s Hydrator) newBlobPrefetch(ctx context.Context, org string) *blobPrefetch {
	p := &blobPrefetch{s: s, org: org, slots: make(chan struct{}, blobReadParallelism), reads: map[blobCacheKey]*prefetchedBlob{}}
	p.ctx, p.cancel = context.WithCancelCause(ctx)
	return p
}

// start begins reading the blobs of located that are neither resident in
// BlobCache nor already being read. It is the ready callback of
// StreamingHydrator.HydrateStreaming and returns without waiting for reads.
func (p *blobPrefetch) start(located map[int]Located) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, l := range located {
		p.startBlobs(l)
		if l.Lead != nil {
			p.startBlobs(*l.Lead)
		}
	}
}

// startBlobs starts the reads of the blobs the excerpt pass cuts l from.
// Single-source packed sub-ranges of large blobs with a recorded excerpt
// digest are left to the excerpt pass, which reads only their spanned bytes,
// when range reads are available. The caller holds p.mu.
func (p *blobPrefetch) startBlobs(l Located) {
	p.startRead(l.ExtensionsBlob, true)
	_, rangeReads := p.s.Blobs.(RangeBlobReader)
	switch {
	case len(l.Sources) == 0 && l.ManifestBlob.Key != "" && len(l.Segment.Derivation.SourceRanges) > 0:
		p.startRead(l.ManifestBlob, false)
	case len(l.Sources) > 0:
		for _, source := range l.Sources {
			p.startRead(source.Blob, false)
		}
	default:
		if rangeReads && l.TextSHA256 != "" && l.Pack.smallRange(l.Blob.Size) {
			return
		}
		p.startRead(l.Blob, false)
	}
}

// startRead starts reading blob, for its extensions metadata when metadata
// is set, unless it has no key, is resident in BlobCache or is already being
// read. The caller holds p.mu.
func (p *blobPrefetch) startRead(blob Blob, metadata bool) {
	key := blobCacheKey{organization: p.org, key: blob.Key, sha256: blob.SHA256, size: blob.Size, metadata: metadata}
	if key.key == "" || p.ctx.Err() != nil || p.reads[key] != nil || p.s.BlobCache.resident(key) != nil {
		return
	}
	f := &prefetchedBlob{done: make(chan struct{})}
	p.reads[key] = f
	p.wg.Go(func() {
		defer close(f.done)
		defer func() {
			if r := recover(); r != nil {
				f.entry, f.err = nil, recoveredBlobPanic(r)
			}
			if f.err != nil {
				p.cancel(f.err)
			}
		}()
		select {
		case p.slots <- struct{}{}:
		case <-p.ctx.Done():
			f.err = context.Cause(p.ctx)
			return
		}
		defer func() { <-p.slots }()
		if f.entry, f.err = p.s.readBlob(p.ctx, key); f.err != nil && p.ctx.Err() != nil {
			// Cancelled by a sibling's failure: report that failure.
			f.err = context.Cause(p.ctx)
		}
	})
}

// flight returns the prefetched read of key, or nil when none was started.
func (p *blobPrefetch) flight(key blobCacheKey) *prefetchedBlob {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reads[key]
}

// readSlots returns the read slots shared with the excerpt pass, or nil.
func (p *blobPrefetch) readSlots() chan struct{} {
	if p == nil {
		return nil
	}
	return p.slots
}

// readAny reports whether any blob read from canonical storage was started.
func (p *blobPrefetch) readAny() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.reads) > 0
}

// failure returns the error a failed lookup reports: the first failed
// prefetched read's when it cancelled the lookup, else the lookup's own.
func (p *blobPrefetch) failure(err error) error {
	if cause := context.Cause(p.ctx); cause != nil && !errors.Is(cause, context.Canceled) && !errors.Is(cause, context.DeadlineExceeded) {
		return cause
	}
	return err
}

// stop cancels the reads still in flight and waits for every one to return.
func (p *blobPrefetch) stop() {
	p.cancel(context.Canceled)
	p.wg.Wait()
}

// wait returns the prefetched read's result, or ctx's error once ctx ends.
func (f *prefetchedBlob) wait(ctx context.Context) (*blobCacheEntry, error) {
	select {
	case <-f.done:
		return f.entry, f.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// hashMatches reports whether Hash([]byte(s)) == want without copying s or
// allocating the digest: SHA-256 only reads its input.
func hashMatches(s, want string) bool {
	sum := sha256.Sum256(unsafe.Slice(unsafe.StringData(s), len(s)))
	var digest [2 * sha256.Size]byte
	hex.Encode(digest[:], sum[:])
	return string(digest[:]) == want
}

// VerifiesPassage reports whether text has the canonical Segment digest.
func VerifiesPassage(text, digest string) bool { return hashMatches(text, digest) }

// bounds returns a half-open byte interval. Check the length with subtraction
// first so corrupt BIGINT offsets cannot overflow during addition.
func (p PackRange) bounds(size int64) ([2]int64, error) {
	if p.Offset == nil && p.Length == nil {
		return [2]int64{0, size}, nil
	}
	if p.Offset == nil || p.Length == nil {
		return [2]int64{}, ErrArtifactCorrupt
	}
	offset, length := *p.Offset, *p.Length
	if offset < 0 || offset > size || length <= 0 || length > size-offset {
		return [2]int64{}, ErrArtifactCorrupt
	}
	return [2]int64{offset, offset + length}, nil
}

// smallRange reports whether p addresses at most half of a blob larger than
// the packed range read threshold.
func (p PackRange) smallRange(size int64) bool {
	if p.Offset == nil || p.Length == nil || size <= packedRangeMinBlobBytes {
		return false
	}
	bounds, err := p.bounds(size)
	if err != nil {
		return false
	}
	return bounds[1]-bounds[0] <= size/2
}

func SegmentID(org, segmentation string, p Segment) string {
	base := StableID("segment", org, segmentation, p.PartKey, strconv.Itoa(p.Derivation.Ordinal), strconv.Itoa(p.Start), strconv.Itoa(p.End), strconv.Itoa(p.Derivation.UTF8Start), strconv.Itoa(p.Derivation.UTF8End), p.Derivation.NormalizedSHA256, Hash([]byte(p.Text)))
	// Legacy text, region and packed segments keep their exact hash inputs,
	// so no persisted id changes. A temporal anchor, or a modality other than
	// the one a legacy derivation implies, hashes in its own domain.
	if d := p.Derivation; d.Temporal != nil || d.Modality != "" && d.Modality != legacyModality(d.Region) {
		region, _ := json.Marshal(d.Region)
		temporal, _ := json.Marshal(d.Temporal)
		ranges, _ := json.Marshal(d.SourceRanges)
		return StableID("multimodal-segment", base, d.InferredModality(), string(region), string(temporal), string(ranges), d.SourceSeparator)
	}
	if p.Derivation.Region != nil {
		raw, _ := json.Marshal(p.Derivation.Region)
		return StableID("region-segment", base, string(raw))
	}
	if len(p.Derivation.SourceRanges) == 0 {
		return base
	}
	raw, _ := json.Marshal(p.Derivation.SourceRanges)
	return StableID("packed-segment", base, string(raw), p.Derivation.SourceSeparator)
}
