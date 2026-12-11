package content

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
	"unsafe"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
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
	if !g.SpacesProjected || len(g.Spaces) == 0 {
		return g.SpaceID == space
	}
	for i := range g.Spaces {
		if g.Spaces[i].ID == space {
			return true
		}
	}
	return false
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
