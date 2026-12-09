package content

import (
	"context"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

// SegmentInput is one segment an ingestion plugin cut from a Version: either
// Unicode code point offsets [Start, End) into a text Part, or a region-only
// segment on a Blob Part (Start and End are 0 with Region set), plus the
// lexical text and provenance the plugin returned for it.
type SegmentInput struct {
	PartKey         string
	Start, End      int
	LexicalText     string
	Provenance      json.RawMessage
	SourceRanges    []SourceRange
	SourceSeparator string
	Region          *ImageRegion
	// Temporal and Modality are the composable anchors of ADR 0010; both are
	// optional and absent from every legacy segment.
	Temporal *TemporalAnchor
	Modality string
}

// StoredSegmentation is a segmentation as PostgreSQL keeps it: its identity,
// digest and provenance, and each segment's id, offsets and derivation.
type StoredSegmentation struct {
	ID, Digest string
	Provenance json.RawMessage
	Segments   []StoredSegment
}

// StoredSegment is one stored segment.
type StoredSegment struct {
	ID, PartKey string
	Start, End  int
	Derivation  SegmentDerivation
}

// SegmentationStore reads a stored segmentation of a Version by recipe;
// corpus.ErrNotFound when there is none.
type SegmentationStore interface {
	StoredSegmentation(ctx context.Context, org, versionID, recipe string) (StoredSegmentation, error)
}

// BatchSegmentationStore is an optional SegmentationStore capability that
// reads stored segmentations for many Versions of one recipe at once, keyed by
// Version ID. Absent Versions are omitted from the returned map.
type BatchSegmentationStore interface {
	StoredSegmentations(ctx context.Context, org string, versionIDs []string, recipe string) (map[string]StoredSegmentation, error)
}

// PluginSegmentation builds the Segmentation of an ingestion plugin's
// segments. Segments are numbered in order; each carries the Version's title
// when it has exactly one text Part with the role title, as the built-in
// windows do, so the projection's title field is the same for every path.
// The recipe names the plugin, its version and installed derivation inputs, so
// changing its model or segment settings makes another Segmentation and ids.
func PluginSegmentation(org string, v Version, recipe string, provenance json.RawMessage, in []SegmentInput) (Segmentation, error) {
	out := Segmentation{ID: StableID("segmentation", org, v.ID, recipe), VersionID: v.ID, Recipe: recipe, Provenance: canonical(provenance)}
	parts := map[string]string{}
	blobParts := map[string]string{}
	title, titleKey, titles := "", "", 0
	for _, p := range v.Manifest.Parts {
		if p.Content.Kind == "blob" {
			blobParts[p.Key] = p.Content.BlobSHA256
			continue
		}
		if p.Content.Kind != "text" {
			continue
		}
		parts[p.Key] = p.Content.Text
		if p.Role == "title" {
			title, titleKey = p.Content.Text, p.Key
			titles++
		}
	}
	if titles != 1 {
		title, titleKey = "", ""
	}
	sources := newSourceParts(v)
	empty := Hash(nil)
	for i, s := range in {
		if blobSHA, isBlob := blobParts[s.PartKey]; isBlob {
			if s.Start != 0 || s.End != 0 || len(s.SourceRanges) > 0 || !validBlobAnchors(s.Region, s.Temporal, s.Modality) {
				return out, ErrInvalid
			}
			d := SegmentDerivation{Ordinal: i, NormalizedSHA256: blobSHA, ModelInputSHA256: empty,
				LexicalText: s.LexicalText, Provenance: canonical(s.Provenance), Modality: s.Modality}
			if s.Region != nil {
				region := *s.Region
				d.Region = &region
			}
			if s.Temporal != nil {
				temporal := *s.Temporal
				d.Temporal = &temporal
			}
			segment := Segment{PartKey: s.PartKey, Text: "", Start: 0, End: 0, Title: title, TitleKey: titleKey, Derivation: d}
			segment.ID = SegmentID(org, out.ID, segment)
			out.Segments = append(out.Segments, segment)
			continue
		}
		if !validTextAnchors(s.Region, s.Temporal, s.Modality) {
			return out, ErrInvalid
		}
		text, ok := parts[s.PartKey]
		runes := []rune(text)
		if !ok || s.Start < 0 || s.End < s.Start || s.End > len(runes) {
			return out, ErrInvalid
		}
		d := SegmentDerivation{Ordinal: i, UTF8Start: len(string(runes[:s.Start])), UTF8End: len(string(runes[:s.End])),
			NormalizedSHA256: Hash([]byte(text)), ModelInputSHA256: empty, LexicalText: s.LexicalText, Provenance: canonical(s.Provenance), Modality: s.Modality}
		if s.Temporal != nil {
			temporal := *s.Temporal
			d.Temporal = &temporal
		}
		segment := Segment{PartKey: s.PartKey, Text: string(runes[s.Start:s.End]), Start: s.Start, End: s.End, Title: title, TitleKey: titleKey, Derivation: d}
		if len(s.SourceRanges) > 0 {
			ranges, slices, err := sources.resolve(s.SourceRanges)
			if err != nil || ranges[0].PartKey != s.PartKey || ranges[0].Start != s.Start || ranges[0].End != s.End || !validSourceSeparator(s.SourceSeparator) {
				return out, ErrInvalid
			}
			segment.Derivation.SourceRanges = ranges
			segment.Derivation.SourceSeparator = s.SourceSeparator
			segment.SourceExcerpts = slices
			texts := make([]string, len(slices))
			for k, slice := range slices {
				texts[k] = slice.Text
			}
			segment.Text = strings.Join(texts, s.SourceSeparator)
			if utf8.RuneCountInString(segment.Text) > 16384 {
				return out, ErrInvalid
			}
		}
		segment.ID = SegmentID(org, out.ID, segment)
		out.Segments = append(out.Segments, segment)
	}
	if len(out.Segments) == 0 {
		return out, ErrInvalid
	}
	return out, nil
}

// PluginSegmentationOf reads back a stored plugin segmentation and rebuilds
// it from the Version's canonical text. It is ErrConflict when the rebuilt
// segments or digest differ from what was stored, and corpus.ErrNotFound when
// the Version has no segmentation of that recipe.
func (s Service) PluginSegmentationOf(ctx context.Context, org string, v Version, recipe string) (Segmentation, error) {
	store, ok := s.Baseline.(SegmentationStore)
	if !ok {
		return Segmentation{}, corpus.ErrNotFound
	}
	var stored StoredSegmentation
	var err error
	if prefetched, found, hit := prefetchedSegmentation(ctx, org, v.ID, recipe); hit {
		if !found {
			return Segmentation{}, corpus.ErrNotFound
		}
		stored = prefetched
	} else {
		stored, err = store.StoredSegmentation(ctx, org, v.ID, recipe)
		if err != nil {
			return Segmentation{}, err
		}
	}
	in := make([]SegmentInput, len(stored.Segments))
	for i, p := range stored.Segments {
		in[i] = SegmentInput{PartKey: p.PartKey, Start: p.Start, End: p.End, LexicalText: p.Derivation.LexicalText, Provenance: p.Derivation.Provenance, SourceRanges: p.Derivation.SourceRanges, SourceSeparator: p.Derivation.SourceSeparator, Region: p.Derivation.Region, Temporal: p.Derivation.Temporal, Modality: p.Derivation.Modality}
	}
	seg, err := PluginSegmentation(org, v, recipe, stored.Provenance, in)
	if err != nil {
		return seg, ErrConflict
	}
	for i := range seg.Segments {
		if seg.Segments[i].ID != stored.Segments[i].ID {
			return seg, ErrConflict
		}
	}
	if seg.ID != stored.ID || SegmentationDigest(seg) != stored.Digest {
		return seg, ErrConflict
	}
	return seg, nil
}

// validBlobAnchors checks the anchors of a segment on a Blob Part: a valid
// region (an image or crop), or a valid temporal anchor of a video or audio
// segment, optionally with a region for a localized keyframe. Construction
// and the save boundary share it.
func validBlobAnchors(region *ImageRegion, temporal *TemporalAnchor, modality string) bool {
	if !ValidModality(modality) || modality == ModalityText {
		return false
	}
	if temporal == nil {
		return region.Valid() && (modality == "" || modality == ModalityImage)
	}
	if !temporal.Valid() || region != nil && !region.Valid() {
		return false
	}
	return modality == ModalityVideo || modality == ModalityAudio && region == nil
}

// validTextAnchors allows a timeline on a text Part. An explicit audio
// modality requires a valid temporal anchor.
func validTextAnchors(region *ImageRegion, temporal *TemporalAnchor, modality string) bool {
	return region == nil && (temporal == nil || temporal.Valid()) &&
		(modality == "" || modality == ModalityText || modality == ModalityAudio && temporal != nil)
}

// canonical re-encodes a JSON value with sorted keys and no spaces, so a
// value read back from PostgreSQL (jsonb reorders keys) hashes the same.
func canonical(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return raw
	}
	out, _ := json.Marshal(v)
	return out
}
