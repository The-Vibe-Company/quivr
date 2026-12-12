package postgres

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

// Both verified display copies and canonical rows report the same serving
// state after the visibility and currentness checks have succeeded.
func markHydrated(h *content.Hydrated, generationID string, acceptedAt *time.Time) {
	h.GenerationID = generationID
	if acceptedAt != nil {
		h.AcceptedAt = *acceptedAt
	}
	h.Availability = content.Availability{State: "retrieval_ready", Current: true, Searchable: true}
}

// hotHydrate returns the verified hits, the candidates that need canonical
// hydration, and the fenced leads of verified hits (in the first result)
// that their display copies could not supply.
func (s ProjectionStore) hotHydrate(ctx context.Context, scope corpus.Scope, cs []content.Candidate) (map[int]content.Located, []int, []pendingLead, error) {
	acl, args := hydrationVisibility(ctx, scope, cs, false, true)
	rows, err := database(ctx, s.Pool).Query(ctx, hotHydrateHeadSQL+acl+hotHydrateTailSQL, args...)
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()
	out := make(map[int]content.Located, len(cs))
	var fallback []int
	var leads []pendingLead
	for rows.Next() {
		var n, sourceRanges int
		var leadID, leadDigest string
		var acceptedAt *time.Time
		var simpleText, needsExtensionsBlob, extensionsStub, imageWithoutLead bool
		var commonMetadata, rangesJSON, region, temporal, media, transcriptAudio, extensionsBlob []byte
		var l content.Located
		h := &l.Hydrated
		p := &h.Segment
		if err := rows.Scan(&n, &h.CorpusID, &h.Namespace, &h.RecordKey, &acceptedAt, &h.RecordID, &h.VersionID, &h.SegmentationID, &h.TextSHA256,
			&p.PartKey, &p.Start, &p.End, &h.Title, &commonMetadata, &needsExtensionsBlob, &extensionsStub, &h.TotalPassages, &p.Derivation.Ordinal, &sourceRanges, &rangesJSON, &p.Derivation.SourceSeparator, &simpleText, &region, &temporal, &p.Derivation.Modality, &l.Transcript, &media, &transcriptAudio, &extensionsBlob,
			&h.EmbeddingID, &h.SpaceID, &leadID, &leadDigest, &imageWithoutLead); err != nil {
			return nil, nil, nil, err
		}
		i := n - 1
		c := cs[i]
		if !scope.Contains(h.CorpusID) || (c.VersionID != "" && c.VersionID != h.VersionID) {
			continue
		}
		d := c.DisplayPayload
		if (d == nil && c.Text == "") || needsExtensionsBlob && len(extensionsBlob) == 0 || sourceRanges > 1 && len(rangesJSON) == 0 {
			fallback = append(fallback, i)
			continue
		}
		if len(media) > 0 {
			if err := json.Unmarshal(media, &h.Media); err != nil {
				return nil, nil, nil, err
			}
		}
		if len(transcriptAudio) > 0 {
			if err := json.Unmarshal(transcriptAudio, &l.TranscriptAudio); err != nil {
				return nil, nil, nil, err
			}
		}
		if len(temporal) > 0 {
			if err := json.Unmarshal(temporal, &p.Derivation.Temporal); err != nil {
				return nil, nil, nil, err
			}
		}
		if len(extensionsBlob) > 0 {
			blob, err := versionJSONBlob(extensionsBlob)
			if err != nil {
				return nil, nil, nil, err
			}
			if blob == nil || blob.Key == "" {
				return nil, nil, nil, content.ErrArtifactMissing
			}
			l.ExtensionsBlob = *blob
		}
		audio := p.Derivation.Modality == content.ModalityAudio && p.Derivation.Temporal.Valid() &&
			h.Media != nil && h.Media.PartKey == p.PartKey && h.Media.Modality == content.ModalityAudio
		if !simpleText && !audio {
			// An image has an empty excerpt and a canonical region on the
			// same image Part. matchesDisplay checks its excerpt digest.
			if c.Text != "" || sourceRanges != 0 || len(region) == 0 ||
				h.Media == nil || h.Media.BlobID == "" || h.Media.PartKey != p.PartKey ||
				json.Unmarshal(region, &p.Derivation.Region) != nil || !p.Derivation.Region.Valid() {
				fallback = append(fallback, i)
				continue
			}
		}
		if !matchesDisplay(c, h) {
			fallback = append(fallback, i)
			continue
		}
		var excerpts []content.SourceExcerpt
		if sourceRanges > 1 {
			// The digest verified the joined text; the fenced ranges and
			// separator determine where each excerpt starts and ends.
			var ranges []content.SourceRange
			if json.Unmarshal(rangesJSON, &ranges) != nil || len(ranges) != sourceRanges {
				fallback = append(fallback, i)
				continue
			}
			var ok bool
			if excerpts, ok = splitSourceExcerpts(c.Text, p.Derivation.SourceSeparator, p.PartKey, p.Start, p.End, ranges); !ok {
				fallback = append(fallback, i)
				continue
			}
			p.Derivation.SourceRanges = ranges
		}
		var lead *pendingLead
		if c.IncludeLead && p.Derivation.Ordinal > 0 && leadID != c.SegmentID && (simpleText || !imageWithoutLead) {
			if d != nil && leadID != "" && d.LeadSegmentID == leadID && content.VerifiesPassage(d.LeadText, leadDigest) {
				l.Lead = &content.Located{VerifiedText: true, Hydrated: content.Hydrated{
					Segment: content.Segment{ID: leadID, Text: d.LeadText},
				}}
			} else {
				// The passage is verified. Hydrate only its canonical lead.
				lead = &pendingLead{at: i, id: leadID, digest: leadDigest}
			}
		}
		markHydrated(h, c.GenerationID, acceptedAt)
		// The fenced identities bind this display metadata to the immutable
		// Version. Only canonical records and coverage authorize serving.
		if d != nil && len(d.CommonMetadata) > 0 {
			h.CommonMetadata = d.CommonMetadata
		} else {
			h.CommonMetadata = commonMetadataObject(commonMetadata)
			if extensionsStub {
				h.CommonMetadata = compactCommonMetadata(h.CommonMetadata)
			}
		}
		p.ID, p.Text = c.SegmentID, c.Text
		switch {
		case sourceRanges == 1:
			r := content.SourceRange{PartKey: p.PartKey, Start: p.Start, End: p.End}
			p.Derivation.SourceRanges = []content.SourceRange{r}
			p.SourceExcerpts = []content.SourceExcerpt{{SourceRange: r, Text: c.Text}}
		case sourceRanges > 1:
			p.SourceExcerpts = excerpts
		}
		l.VerifiedText = true
		out[i] = l
		if lead != nil {
			leads = append(leads, *lead)
		}
	}
	return out, fallback, leads, rows.Err()
}

// splitSourceExcerpts cuts text, already verified against the Segment digest,
// into the excerpts of its source ranges joined by separator. Each range
// spans exactly End-Start code points and every separator must match byte for
// byte, so the cut is the canonical one or reported as not ok. The first range
// is the Segment's own span, as segmentation validates.
func splitSourceExcerpts(text, separator, partKey string, start, end int, ranges []content.SourceRange) ([]content.SourceExcerpt, bool) {
	if len(ranges) < 2 || !utf8.ValidString(text) || !utf8.ValidString(separator) ||
		ranges[0].PartKey != partKey || ranges[0].Start != start || ranges[0].End != end {
		return nil, false
	}
	total := utf8.RuneCountInString(separator) * (len(ranges) - 1)
	for _, r := range ranges {
		if r.PartKey == "" || r.Start < 0 || r.End <= r.Start || r.End-r.Start > len(text) {
			return nil, false
		}
		total += r.End - r.Start
	}
	if total != utf8.RuneCountInString(text) {
		return nil, false
	}
	out := make([]content.SourceExcerpt, len(ranges))
	rest := text
	for k, r := range ranges {
		if k > 0 {
			if !strings.HasPrefix(rest, separator) {
				return nil, false
			}
			rest = rest[len(separator):]
		}
		at := 0
		for range r.End - r.Start {
			if at == len(rest) {
				return nil, false
			}
			_, size := utf8.DecodeRuneInString(rest[at:])
			at += size
		}
		out[k] = content.SourceExcerpt{SourceRange: r, Text: rest[:at]}
		rest = rest[at:]
	}
	return out, rest == ""
}

func matchesDisplay(c content.Candidate, h *content.Hydrated) bool {
	d := c.DisplayPayload
	p := &h.Segment
	if d == nil {
		return c.Text != "" && (c.VersionID == "" || c.VersionID == h.VersionID) && content.VerifiesPassage(c.Text, h.TextSHA256)
	}
	if d.Compact {
		// Legacy lexical legs do not return a Version ID during ranking.
		// The later display read carries it from the same row as the text.
		return cmp.Or(c.VersionID, d.VersionID) == h.VersionID && content.VerifiesPassage(c.Text, h.TextSHA256)
	}
	region := p.Derivation.Region
	sameRegion := d.Region == region || (d.Region != nil && region != nil && *d.Region == *region)
	return d.GenerationID == c.GenerationID && d.SegmentID == c.SegmentID &&
		d.VersionID == h.VersionID && d.RecordID == h.RecordID && d.SegmentationID == h.SegmentationID &&
		d.PartKey == p.PartKey && d.Start == p.Start && d.End == p.End && d.Ordinal == p.Derivation.Ordinal &&
		d.TotalPassages == h.TotalPassages && sameRegion && content.VerifiesPassage(c.Text, h.TextSHA256)
}

// compactCommonMetadata spells common metadata read from an inline stub the
// way the extensions blob stores it, so a hit hydrated from the stub carries
// the same bytes as one hydrated from the blob.
func compactCommonMetadata(object json.RawMessage) json.RawMessage {
	var compact bytes.Buffer
	if object == nil || json.Compact(&compact, object) != nil {
		return object
	}
	return compact.Bytes()
}

func commonMetadataObject(data []byte) json.RawMessage {
	data = bytes.TrimSpace(data)
	if len(data) > 0 && data[0] == '{' && string(data) != "{}" {
		return data
	}
	return nil
}

// Hot hits, when present, correspond to the final len(hot) candidates.
func (s ProjectionStore) hydrateBatch(ctx context.Context, db querier, scope corpus.Scope, cs []content.Candidate, hot []hotHit) (map[int]content.Located, error) {
	out := map[int]content.Located{}
	if len(cs) == 0 {
		return out, nil
	}
	query, args, fallbackCount := hydrateBatchQuery(ctx, scope, cs, hot)
	rows, err := db.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type leadKey struct{ segmentation, generation, evaluation string }
	var leads map[leadKey]*content.Located
	var fenceTargets []any
	var fenceN int
	var fenceVersion, fenceCorpus string
	for rows.Next() {
		// The full join pads canonical columns with NULL on fence-only rows.
		if len(hot) > 0 && rows.RawValues()[0] == nil {
			if fenceTargets == nil {
				cols := len(rows.FieldDescriptions())
				fenceTargets = make([]any, cols)
				copy(fenceTargets[cols-3:], []any{&fenceN, &fenceVersion, &fenceCorpus})
			}
			if err := rows.Scan(fenceTargets...); err != nil {
				return nil, err
			}
			i := fenceN - 1
			l := hot[i-fallbackCount].Located
			if l.VersionID == fenceVersion && scope.Contains(fenceCorpus) {
				out[i] = l
			}
			continue
		}
		var n int
		var lead, compactedMetadata bool
		var l content.Located
		var acceptedAt *time.Time
		var derivation, sourcesRaw, commonMetadata, extensionsBlob, transcriptAudio []byte
		var media content.HitMedia
		var mediaWidth, mediaHeight int32
		h := &l.Hydrated
		targets := []any{&n, &lead, &h.RecordID, &h.VersionID, &h.CorpusID, &h.Namespace, &h.RecordKey, &acceptedAt,
			&h.SegmentationID, &h.Segment.ID, &h.Segment.PartKey, &h.Segment.Start, &h.Segment.End, &h.TextSHA256,
			&l.Blob.Key, &l.Blob.SHA256, &l.Blob.Size, &l.Pack.Offset, &l.Pack.Length, &l.ManifestBlob.Key, &l.ManifestBlob.SHA256, &l.ManifestBlob.Size, &h.EmbeddingID, &h.SpaceID, &derivation, &sourcesRaw, &h.Title, &commonMetadata, &compactedMetadata, &extensionsBlob, &h.TotalPassages, &l.Transcript, &transcriptAudio,
			&media.PartKey, &media.MediaType, &media.BlobID, &mediaWidth, &mediaHeight, &media.ThumbnailObjectKey, &media.Modality}
		if len(hot) > 0 {
			targets = append(targets, nil, nil, nil)
		}
		if err = rows.Scan(targets...); err != nil {
			return nil, err
		}
		if media.PartKey != "" {
			media.Width, media.Height = int(mediaWidth), int(mediaHeight)
			h.Media = &media
		}
		if len(transcriptAudio) > 0 {
			if err := json.Unmarshal(transcriptAudio, &l.TranscriptAudio); err != nil {
				return nil, err
			}
		}
		if err = json.Unmarshal(derivation, &h.Segment.Derivation); err != nil {
			return nil, err
		}
		h.CommonMetadata = commonMetadataObject(commonMetadata)
		if !scope.Contains(h.CorpusID) {
			continue
		}
		c := cs[n-1]
		metadataBlob, err := versionJSONBlob(extensionsBlob)
		if err != nil {
			return nil, err
		}
		if metadataBlob != nil {
			if metadataBlob.Key == "" {
				return nil, content.ErrArtifactMissing
			}
			l.ExtensionsBlob = *metadataBlob
		} else if compactedMetadata {
			// The SQL only omitted the reference when the display metadata
			// matched this Version and no transcript facts were needed.
			h.CommonMetadata = c.DisplayPayload.CommonMetadata
		}
		if l.ManifestBlob.Key == "" {
			if l.Sources, err = decodeHydratedSources(len(h.Segment.Derivation.SourceRanges), sourcesRaw); err != nil {
				return nil, err
			}
		}
		markHydrated(h, c.GenerationID, acceptedAt)
		if lead {
			if leads == nil {
				leads = map[leadKey]*content.Located{}
			}
			leads[leadKey{h.SegmentationID, c.GenerationID, c.EvaluationPlugin}] = &l
			continue
		}
		out[n-1] = l
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	// hydrateSQL emits one lead per segmentation; every hit of it that asked
	// for its lead shares it. content.Service reports no lead for the lead
	// itself.
	for i, l := range out {
		wantsLead := !l.VerifiedText || (i >= fallbackCount && hot[i-fallbackCount].lead)
		if c := cs[i]; wantsLead && c.IncludeLead && l.Segment.Derivation.Ordinal > 0 {
			if lead := leads[leadKey{l.SegmentationID, c.GenerationID, c.EvaluationPlugin}]; lead != nil {
				l.Lead = lead
				out[i] = l
			}
		}
	}
	return out, nil
}

type hydratedSourceRow struct {
	PartKey    string `json:"part_key"`
	Start      int    `json:"start"`
	End        int    `json:"end"`
	Key        string `json:"key"`
	SHA256     string `json:"sha256"`
	Size       int64  `json:"size"`
	PackOffset *int64 `json:"pack_offset"`
	PackLength *int64 `json:"pack_length"`
}

func decodeHydratedSources(expected int, raw []byte) ([]content.LocatedSource, error) {
	if expected == 0 {
		return nil, nil
	}
	if len(raw) == 0 {
		return nil, content.ErrConflict
	}
	var rows []hydratedSourceRow
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, err
	}
	if len(rows) != expected {
		return nil, content.ErrConflict
	}
	sources := make([]content.LocatedSource, len(rows))
	for i, row := range rows {
		sources[i] = content.LocatedSource{
			Range: content.SourceRange{PartKey: row.PartKey, Start: row.Start, End: row.End},
			Blob:  content.Blob{Key: row.Key, SHA256: row.SHA256, Size: row.Size},
			Pack:  content.PackRange{Offset: row.PackOffset, Length: row.PackLength},
		}
	}
	return sources, nil
}
