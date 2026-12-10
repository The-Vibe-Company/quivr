package processing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
)

func (d PluginDeriver) segmentAndEmbed(ctx context.Context, org, corpusID string, v content.Version, spaces []string) ([]PluginSegment, bool, error) {
	if !d.descriptor.Paged {
		segments, err := d.Plugin.SegmentAndEmbed(ctx, org, corpusID, v, spaces)
		return segments, false, err
	}
	plugin, ok := d.Plugin.(PagedIngestionPlugin)
	if !ok {
		return nil, false, content.Refused("the ingestion owner declared pages without implementing them")
	}
	store, ok := d.Content.Baseline.(content.IngestionPageStore)
	if !ok {
		return nil, false, errors.New("durable ingestion page storage unavailable")
	}
	inputKey, err := content.IngestionPageInputKey(v, spaces)
	if err != nil {
		return nil, false, err
	}
	// A batch prefetch may have confirmed that this fresh Version has no page
	// 0 under any input. The hint is one-shot, so a retry under the same
	// context reads the store again. Page 0 read for the whole-item decision is
	// reused by the page loop below instead of being read twice.
	var page0 content.IngestionPage
	page0Known, page0Found := false, false
	if content.ConsumePrefetchedNoFreshIngestionPage(ctx, org, v.ID, d.descriptor.Recipe) {
		page0Known = true
	}
	// Keep consecutive Parts together for the owner's normal packing recipe.
	// A single text Part retains its existing paged segmentation. Size limits
	// partition work only: oversized items and size refusals still page in full.
	if d.wholeImageItem(v) || wholeItemFits(v, false) {
		if !page0Known {
			page0, page0Found, err = store.IngestionPage(ctx, org, v.ID, d.descriptor.Recipe, inputKey, 0)
			if err != nil {
				return nil, false, err
			}
			page0Known = true
		}
		if !page0Found {
			segments, err := d.Plugin.SegmentAndEmbed(ctx, org, corpusID, v, spaces)
			if err == nil {
				return segments, false, nil
			}
			if !wholeItemRefused(err) {
				return nil, false, err
			}
		}
	}
	var out []PluginSegment
	var cursor json.RawMessage
	seen := map[string]bool{}
	for number := 0; ; number++ {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		if seen[string(cursor)] {
			return nil, false, content.Refused("ingestion continuation did not advance")
		}
		seen[string(cursor)] = true
		var page content.IngestionPage
		var found bool
		if number == 0 && page0Known {
			page, found = page0, page0Found
		} else {
			page, found, err = store.IngestionPage(ctx, org, v.ID, d.descriptor.Recipe, inputKey, number)
			if err != nil {
				return nil, false, err
			}
		}
		var segments []PluginSegment
		if !found {
			result, err := plugin.SegmentAndEmbedPage(ctx, org, corpusID, v, spaces, cursor)
			if err != nil {
				return nil, false, err
			}
			if result.Segments == nil {
				result.Segments = []PluginSegment{}
			}
			encoded, err := json.Marshal(result.Segments)
			if err != nil {
				return nil, false, err
			}
			page, err = store.SaveIngestionPage(ctx, org, v.ID, d.descriptor.Recipe, inputKey, number, content.IngestionPage{Segments: encoded, Next: result.Next})
			if err != nil {
				return nil, false, err
			}
			// The committed page is exactly what was just encoded: decoding it
			// again would only rebuild result.Segments, vectors included.
			if bytes.Equal(page.Segments, encoded) && decodedAsEncoded(result.Segments) {
				segments = result.Segments
			}
		}
		if segments == nil {
			if err = json.Unmarshal(page.Segments, &segments); err != nil {
				return nil, false, content.ErrArtifactCorrupt
			}
		}
		out = append(out, segments...)
		cursor = page.Next
		if len(cursor) == 0 || string(cursor) == "null" {
			break
		}
	}
	return out, true, nil
}

// decodedAsEncoded reports whether json.Unmarshal(json.Marshal(segments))
// would equal segments, after normalizing Provenance in place to the bytes
// that decoding would yield. Encoding writes nil raw JSON as null, compacts
// it, and escapes HTML and some non-ASCII characters; it also replaces invalid
// UTF-8 in strings. So any string that is not valid UTF-8, or raw JSON that
// is not plain compactable ASCII, makes the caller decode instead. Every
// other field (ints, float32/float64, nil and empty slices and maps,
// pointers) round-trips exactly through encoding/json.
func decodedAsEncoded(segments []PluginSegment) bool {
	for i := range segments {
		s := &segments[i]
		if !utf8.ValidString(s.PartKey) || !utf8.ValidString(s.LexicalText) || !utf8.ValidString(s.SourceSeparator) || !utf8.ValidString(s.Modality) {
			return false
		}
		for _, r := range s.SourceRanges {
			if !utf8.ValidString(r.PartKey) {
				return false
			}
		}
		if s.Region != nil && (!utf8.ValidString(s.Region.CoordinateSystem) || !utf8.ValidString(s.Region.Label)) {
			return false
		}
		if s.Temporal != nil && (!utf8.ValidString(s.Temporal.Unit) || !utf8.ValidString(s.Temporal.DerivativeVariant)) {
			return false
		}
		for space := range s.Vectors {
			if !utf8.ValidString(space) {
				return false
			}
		}
		// On a later false return the caller decodes and discards segments,
		// so normalizing in place first is harmless.
		provenance, ok := encodedRawJSON(s.Provenance)
		if !ok {
			return false
		}
		s.Provenance = provenance
	}
	return true
}

// encodedRawJSON returns the bytes encoding/json writes for raw, a value that
// json.Marshal already accepted, when they are plain ASCII JSON with no
// escapes or HTML characters: raw with insignificant whitespace removed, or
// null when raw is empty. It does not call the encoder, whose pooled buffer
// would otherwise be shrunk by many small calls between page encodings.
func encodedRawJSON(raw json.RawMessage) (json.RawMessage, bool) {
	if len(raw) == 0 {
		return json.RawMessage("null"), true
	}
	inString, spaces := false, 0
	for _, c := range raw {
		switch {
		case c >= utf8.RuneSelf || c < 0x20 && (inString || c != '\t' && c != '\n' && c != '\r'), c == '\\', c == '<', c == '>', c == '&':
			return nil, false
		case c == '"':
			inString = !inString
		case !inString && (c == ' ' || c == '\t' || c == '\n' || c == '\r'):
			spaces++
		}
	}
	if inString {
		return nil, false
	}
	if spaces == 0 {
		return raw, true
	}
	out := make(json.RawMessage, 0, len(raw)-spaces)
	for _, c := range raw {
		if c == '"' {
			inString = !inString
		}
		if inString || c != ' ' && c != '\t' && c != '\n' && c != '\r' {
			out = append(out, c)
		}
	}
	return out, true
}

// wholeItemRefused reports a terminal refusal of a whole-item call that
// paging can still serve: the item exceeds a work bound or the provider's
// input size.
func wholeItemRefused(err error) bool {
	var refusal *plugins.PluginError
	return errors.Is(err, content.ErrIngestionRefused) && errors.As(err, &refusal) && !refusal.Retryable &&
		(refusal.Code == "segmentation_limit" || refusal.Code == "input_size")
}

// wholeItemFits reports whether a Version is sent whole rather than paged.
// With images, the Version has image Blob Parts its owner reads: pages carry
// one text Part and never a Blob Part, so it is sent whole, its caption and
// metadata Parts included, and needs no second text Part.
func wholeItemFits(v content.Version, images bool) bool {
	if len(v.Manifest.Parts) > 64 {
		return false
	}
	textParts, bytes := 0, 0
	for _, part := range v.Manifest.Parts {
		if part.Content.Kind == "text" {
			switch part.Role {
			case "body", "title", "context":
			case "caption", "metadata":
				if !images {
					return false
				}
			default:
				// Preserve full-text paging for roles outside the normal body
				// packing recipe, rather than silently dropping their text.
				return false
			}
			textParts++
			bytes += len(part.Content.Text)
			if bytes > 256<<10 {
				return false
			}
		}
	}
	return textParts > 1 || images
}

// wholeImageItem reports whether a paged owner reads v's image Blob Parts and
// v fits one whole-item call with them.
func (d PluginDeriver) wholeImageItem(v content.Version) bool {
	return d.descriptor.Images && hasImageBlob(v) && wholeItemFits(v, true)
}

// hasImageBlob reports whether a Version has an image Blob Part.
func hasImageBlob(v content.Version) bool {
	for _, part := range v.Manifest.Parts {
		if part.Content.Kind == "blob" && strings.HasPrefix(part.Content.MediaType, "image/") {
			return true
		}
	}
	return false
}

// completePages runs only after canonical segmentation and every requested
// vector are durable, when pages were read or written during derivation.
func (d PluginDeriver) completePages(ctx context.Context, org string, v content.Version, spaces []string) error {
	if !d.descriptor.Paged {
		return nil
	}
	store, ok := d.Content.Baseline.(content.IngestionPageStore)
	if !ok {
		return errors.New("durable ingestion page storage unavailable")
	}
	key, err := content.IngestionPageInputKey(v, spaces)
	if err != nil {
		return err
	}
	return store.DeleteIngestionPages(ctx, org, v.ID, d.descriptor.Recipe, key)
}

// completeStoredPages retires any committed pages left by a crash after
// canonical artifacts were saved, avoiding a DeleteIngestionPages write
// transaction when no pages exist for this input.
func (d PluginDeriver) completeStoredPages(ctx context.Context, org string, v content.Version, spaces []string) error {
	if !d.descriptor.Paged {
		return nil
	}
	if content.PrefetchedNoIngestionPages(ctx, org, v.ID, d.descriptor.Recipe) {
		return nil
	}
	store, ok := d.Content.Baseline.(content.IngestionPageStore)
	if !ok {
		return errors.New("durable ingestion page storage unavailable")
	}
	key, err := content.IngestionPageInputKey(v, spaces)
	if err != nil {
		return err
	}
	_, found, err := store.IngestionPage(ctx, org, v.ID, d.descriptor.Recipe, key, 0)
	if err != nil || !found {
		return err
	}
	return store.DeleteIngestionPages(ctx, org, v.ID, d.descriptor.Recipe, key)
}
