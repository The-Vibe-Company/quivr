package httpapi

import (
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"

	transport "github.com/The-Vibe-Company/quivr/internal/transport/generated"
)

const (
	searchWireBufferBytes = 8 << 10
	searchWireFlushBytes  = 3 << 10
)

// sendSearch writes a search answer with the same bytes, status and
// Content-Type as send, but encodes the fixed response shape directly instead
// of reflecting over every hit. Search answers are dominated by long passage
// strings, so this keeps the hot path bounded to one small buffer, avoids the
// reflection layer, and reuses the encoded anchor text when a hit's passage and
// source excerpts repeat it, all while preserving encoding/json's escaping and
// field order.
func sendSearch(w http.ResponseWriter, response searchResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	buf := appendSearchResponse(make([]byte, 0, searchWireBufferBytes), response, func(buf []byte) []byte {
		_, _ = w.Write(buf)
		return buf[:0]
	})
	_, _ = w.Write(append(buf, '\n'))
}

func appendKey(dst []byte, first *bool, key string) []byte {
	if !*first {
		dst = append(dst, ',')
	}
	*first = false
	dst = append(dst, '"')
	dst = append(dst, key...)
	return append(dst, '"', ':')
}

func appendStringArray(dst []byte, items []string) []byte {
	if items == nil {
		return append(dst, "null"...)
	}
	dst = append(dst, '[')
	for i, item := range items {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = appendJSONString(dst, item)
	}
	return append(dst, ']')
}

func appendJSONString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		if b := s[i]; b < utf8.RuneSelf {
			if b >= 0x20 && b != '"' && b != '\\' && b != '<' && b != '>' && b != '&' {
				i++
				continue
			}
			dst = append(dst, s[start:i]...)
			switch b {
			case '\\', '"':
				dst = append(dst, '\\', b)
			case '\b':
				dst = append(dst, `\b`...)
			case '\f':
				dst = append(dst, `\f`...)
			case '\n':
				dst = append(dst, `\n`...)
			case '\r':
				dst = append(dst, `\r`...)
			case '\t':
				dst = append(dst, `\t`...)
			default:
				dst = appendEscapedUnicodeByte(dst, b)
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			dst = append(dst, s[start:i]...)
			dst = append(dst, invalidUTF8JSON...)
			i++
			start = i
			continue
		}
		if r == '\u2028' || r == '\u2029' {
			dst = append(dst, s[start:i]...)
			if r == '\u2028' {
				dst = append(dst, `\u2028`...)
			} else {
				dst = append(dst, `\u2029`...)
			}
			i += size
			start = i
			continue
		}
		i += size
	}
	dst = append(dst, s[start:]...)
	return append(dst, '"')
}

func appendEscapedUnicodeByte(dst []byte, b byte) []byte {
	const hex = "0123456789abcdef"
	return append(dst, '\\', 'u', '0', '0', hex[b>>4], hex[b&0xf])
}

// appendJSONRaw copies a validated metadata object verbatim when the encoder
// would not compact or escape it; otherwise it falls back to encoding/json for
// exact byte parity.
func appendJSONRaw(dst []byte, raw []byte) []byte {
	for _, b := range raw {
		if b >= utf8.RuneSelf || b < 0x20 || b == ' ' || b == '<' || b == '>' || b == '&' {
			encoded, err := json.Marshal(json.RawMessage(raw))
			if err != nil {
				return append(dst, "null"...)
			}
			return append(dst, encoded...)
		}
	}
	return append(dst, raw...)
}

// appendJSONTime matches time.Time.MarshalJSON for the RFC 3339 range; out of
// range values fall back to encoding/json.
func appendJSONTime(dst []byte, t time.Time) []byte {
	if y := t.Year(); y < 0 || y > 9999 {
		encoded, err := json.Marshal(t)
		if err != nil {
			return append(dst, "null"...)
		}
		return append(dst, encoded...)
	}
	dst = append(dst, '"')
	dst = t.AppendFormat(dst, time.RFC3339Nano)
	return append(dst, '"')
}

// appendJSONFloat32 matches encoding/json's ES6-style float formatting.
func appendJSONFloat32(dst []byte, f float32) []byte {
	v := float64(f)
	format := byte('f')
	if abs := math.Abs(v); abs != 0 && (float32(abs) < 1e-6 || float32(abs) >= 1e21) {
		format = 'e'
	}
	dst = strconv.AppendFloat(dst, v, format, -1, 32)
	if format == 'e' {
		n := len(dst)
		if n >= 4 && dst[n-4] == 'e' && dst[n-3] == '-' && dst[n-2] == '0' {
			dst[n-2] = dst[n-1]
			dst = dst[:n-1]
		}
	}
	return dst
}

// appendSearchResponse appends the full response. A non-nil flush is called
// between hits once the buffer is full, letting the handler stream a large
// answer without allocating it whole.
func appendSearchResponse(dst []byte, response searchResponse, flush func([]byte) []byte) []byte {
	dst = append(dst, '{')
	first := true
	if response.ExcludedCorpora != nil {
		dst = appendKey(dst, &first, "excluded_corpora")
		dst = append(dst, '[')
		for i, excluded := range *response.ExcludedCorpora {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = append(dst, '{')
			inner := true
			dst = appendKey(dst, &inner, "corpus_id")
			dst = appendJSONString(dst, excluded.CorpusId)
			dst = appendKey(dst, &inner, "fields")
			dst = appendStringArray(dst, excluded.Fields)
			dst = append(dst, '}')
		}
		dst = append(dst, ']')
	}
	dst = appendKey(dst, &first, "retrieval_profile")
	dst = appendSearchProfile(dst, response.RetrievalProfile)
	if response.Usage != nil {
		dst = appendKey(dst, &first, "usage")
		dst = appendSearchUsage(dst, *response.Usage)
	}
	dst = appendKey(dst, &first, "items")
	if response.Items == nil {
		dst = append(dst, "null"...)
	} else {
		dst = append(dst, '[')
		for i := range response.Items {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = appendSearchHit(dst, &response.Items[i])
			if flush != nil && len(dst) >= searchWireFlushBytes {
				dst = flush(dst)
			}
		}
		dst = append(dst, ']')
	}
	return append(dst, '}')
}

func appendSearchProfile(dst []byte, profile transport.SearchProfile) []byte {
	dst = append(dst, '{')
	first := true
	if profile.Degraded != nil {
		dst = appendKey(dst, &first, "degraded")
		dst = append(dst, '[')
		for i, degraded := range *profile.Degraded {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = append(dst, '{')
			inner := true
			dst = appendKey(dst, &inner, "corpus_ids")
			dst = appendStringArray(dst, degraded.CorpusIds)
			dst = appendKey(dst, &inner, "reason")
			dst = appendJSONString(dst, string(degraded.Reason))
			dst = append(dst, '}')
		}
		dst = append(dst, ']')
	}
	dst = appendKey(dst, &first, "name")
	dst = appendJSONString(dst, profile.Name)
	dst = appendKey(dst, &first, "version")
	dst = appendJSONString(dst, profile.Version)
	return append(dst, '}')
}

func appendSearchUsage(dst []byte, usage transport.SearchUsage) []byte {
	dst = append(dst, '{')
	first := true
	dst = appendKey(dst, &first, "cost_cents")
	dst = appendJSONFloat32(dst, usage.CostCents)
	dst = appendKey(dst, &first, "elapsed_ms")
	dst = strconv.AppendInt(dst, int64(usage.ElapsedMs), 10)
	dst = appendKey(dst, &first, "paid_calls")
	dst = strconv.AppendInt(dst, int64(usage.PaidCalls), 10)
	if usage.Phases != nil {
		dst = appendKey(dst, &first, "phases")
		dst = appendSearchPhases(dst, *usage.Phases)
	}
	if usage.Profiles != nil {
		dst = appendKey(dst, &first, "profiles")
		dst = append(dst, '[')
		for i, profile := range *usage.Profiles {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = append(dst, '{')
			inner := true
			dst = appendKey(dst, &inner, "cost_cents")
			dst = appendJSONFloat32(dst, profile.CostCents)
			dst = appendKey(dst, &inner, "paid_calls")
			dst = strconv.AppendInt(dst, int64(profile.PaidCalls), 10)
			dst = appendKey(dst, &inner, "plugin_version")
			dst = appendJSONString(dst, profile.PluginVersion)
			dst = appendKey(dst, &inner, "profile")
			dst = appendJSONString(dst, profile.Profile)
			dst = appendKey(dst, &inner, "rounds")
			dst = strconv.AppendInt(dst, int64(profile.Rounds), 10)
			dst = append(dst, '}')
		}
		dst = append(dst, ']')
	}
	dst = appendKey(dst, &first, "rounds")
	dst = strconv.AppendInt(dst, int64(usage.Rounds), 10)
	return append(dst, '}')
}

func appendSearchPhases(dst []byte, phases transport.SearchPhases) []byte {
	dst = append(dst, '{')
	first := true
	dst = appendKey(dst, &first, "coverage_ms")
	dst = strconv.AppendInt(dst, int64(phases.CoverageMs), 10)
	dst = appendKey(dst, &first, "hydration_ms")
	dst = strconv.AppendInt(dst, int64(phases.HydrationMs), 10)
	dst = appendKey(dst, &first, "index_query_ms")
	dst = strconv.AppendInt(dst, int64(phases.IndexQueryMs), 10)
	dst = appendKey(dst, &first, "plugin_rounds_ms")
	dst = strconv.AppendInt(dst, int64(phases.PluginRoundsMs), 10)
	dst = appendKey(dst, &first, "query_encoding_ms")
	dst = strconv.AppendInt(dst, int64(phases.QueryEncodingMs), 10)
	dst = appendKey(dst, &first, "routing_ms")
	dst = strconv.AppendInt(dst, int64(phases.RoutingMs), 10)
	return append(dst, '}')
}

func appendSearchHit(dst []byte, hit *searchResponseHit) []byte {
	dst = append(dst, '{')
	first := true
	if hit.AcceptedAt != nil {
		dst = appendKey(dst, &first, "accepted_at")
		dst = appendJSONTime(dst, *hit.AcceptedAt)
	}
	dst = appendKey(dst, &first, "availability")
	dst = append(dst, '{')
	inner := true
	dst = appendKey(dst, &inner, "is_current")
	dst = strconv.AppendBool(dst, hit.Availability.IsCurrent)
	dst = appendKey(dst, &inner, "searchable")
	dst = strconv.AppendBool(dst, hit.Availability.Searchable)
	dst = appendKey(dst, &inner, "state")
	dst = appendJSONString(dst, string(hit.Availability.State))
	dst = append(dst, '}')
	if len(hit.CommonMetadata) > 0 {
		dst = appendKey(dst, &first, "common_metadata")
		dst = appendJSONRaw(dst, hit.CommonMetadata)
	}
	if hit.EmbeddingArtifactId != "" {
		dst = appendKey(dst, &first, "embedding_artifact_id")
		dst = appendJSONString(dst, hit.EmbeddingArtifactId)
	}
	dst = appendKey(dst, &first, "excerpt")
	dst = append(dst, '{')
	inner = true
	dst = appendKey(dst, &inner, "coordinate_system")
	dst = appendJSONString(dst, string(hit.Excerpt.CoordinateSystem))
	dst = appendKey(dst, &inner, "end")
	dst = strconv.AppendInt(dst, int64(hit.Excerpt.End), 10)
	dst = appendKey(dst, &inner, "start")
	dst = strconv.AppendInt(dst, int64(hit.Excerpt.Start), 10)
	dst = appendKey(dst, &inner, "text")
	excerptStart := len(dst)
	dst = appendJSONString(dst, hit.Excerpt.Text)
	excerptJSON := dst[excerptStart:]
	dst = append(dst, '}')
	if hit.Explanation != "" {
		dst = appendKey(dst, &first, "explanation")
		dst = appendJSONString(dst, hit.Explanation)
	}
	if hit.Media != nil {
		dst = appendKey(dst, &first, "media")
		dst = appendSearchHitMedia(dst, hit.Media)
	}
	if hit.Modality != "" {
		dst = appendKey(dst, &first, "modality")
		dst = appendJSONString(dst, string(hit.Modality))
	}
	dst = appendKey(dst, &first, "part_key")
	dst = appendJSONString(dst, hit.PartKey)
	var passageJSON []byte
	if hit.PassageText != "" {
		dst = appendKey(dst, &first, "passage_text")
		if hit.PassageText == hit.Excerpt.Text {
			passageJSON = excerptJSON
			dst = append(dst, excerptJSON...)
		} else {
			passageStart := len(dst)
			dst = appendJSONString(dst, hit.PassageText)
			passageJSON = dst[passageStart:]
		}
	}
	dst = appendKey(dst, &first, "projection_generation_id")
	dst = appendJSONString(dst, hit.ProjectionGenerationId)
	dst = appendKey(dst, &first, "rank")
	dst = strconv.AppendInt(dst, int64(hit.Rank), 10)
	dst = appendKey(dst, &first, "record_id")
	dst = appendJSONString(dst, hit.RecordId)
	if hit.Region != nil {
		dst = appendKey(dst, &first, "region")
		dst = appendImageRegion(dst, hit.Region)
	}
	dst = appendKey(dst, &first, "segment_id")
	dst = appendJSONString(dst, hit.SegmentId)
	dst = appendKey(dst, &first, "segmentation_id")
	dst = appendJSONString(dst, hit.SegmentationId)
	if hit.Source != nil {
		dst = appendKey(dst, &first, "source")
		dst = append(dst, '{')
		inner = true
		dst = appendKey(dst, &inner, "corpus_id")
		dst = appendJSONString(dst, hit.Source.CorpusId)
		dst = appendKey(dst, &inner, "namespace")
		dst = appendJSONString(dst, hit.Source.Namespace)
		dst = appendKey(dst, &inner, "record_key")
		dst = appendJSONString(dst, hit.Source.RecordKey)
		dst = append(dst, '}')
	}
	if len(hit.SourceExcerpts) > 0 {
		dst = appendKey(dst, &first, "source_excerpts")
		dst = append(dst, '[')
		for i := range hit.SourceExcerpts {
			if i > 0 {
				dst = append(dst, ',')
			}
			excerpt := &hit.SourceExcerpts[i]
			dst = append(dst, '{')
			inner = true
			dst = appendKey(dst, &inner, "coordinate_system")
			dst = appendJSONString(dst, string(excerpt.CoordinateSystem))
			dst = appendKey(dst, &inner, "end")
			dst = strconv.AppendInt(dst, int64(excerpt.End), 10)
			dst = appendKey(dst, &inner, "part_key")
			dst = appendJSONString(dst, excerpt.PartKey)
			dst = appendKey(dst, &inner, "start")
			dst = strconv.AppendInt(dst, int64(excerpt.Start), 10)
			dst = appendKey(dst, &inner, "text")
			switch {
			case excerpt.Text == hit.Excerpt.Text:
				dst = append(dst, excerptJSON...)
			case hit.PassageText != "" && excerpt.Text == hit.PassageText:
				dst = append(dst, passageJSON...)
			default:
				dst = appendJSONString(dst, excerpt.Text)
			}
			dst = append(dst, '}')
		}
		dst = append(dst, ']')
	}
	if hit.Temporal != nil {
		dst = appendKey(dst, &first, "temporal")
		dst = append(dst, '{')
		inner = true
		dst = appendKey(dst, &inner, "end_ms")
		dst = strconv.AppendInt(dst, hit.Temporal.EndMs, 10)
		dst = appendKey(dst, &inner, "start_ms")
		dst = strconv.AppendInt(dst, hit.Temporal.StartMs, 10)
		dst = appendKey(dst, &inner, "unit")
		dst = appendJSONString(dst, string(hit.Temporal.Unit))
		dst = append(dst, '}')
	}
	if hit.Title != "" {
		dst = appendKey(dst, &first, "title")
		dst = appendJSONString(dst, hit.Title)
	}
	if hit.VectorSpaceId != "" {
		dst = appendKey(dst, &first, "vector_space_id")
		dst = appendJSONString(dst, hit.VectorSpaceId)
	}
	dst = appendKey(dst, &first, "version_id")
	dst = appendJSONString(dst, hit.VersionId)
	return append(dst, '}')
}

func appendSearchHitMedia(dst []byte, media *transport.SearchHitMedia) []byte {
	dst = append(dst, '{')
	first := true
	dst = appendKey(dst, &first, "blob_id")
	dst = appendJSONString(dst, media.BlobId)
	if media.ContentPath != nil {
		dst = appendKey(dst, &first, "content_path")
		dst = appendJSONString(dst, *media.ContentPath)
	}
	if media.DurationMs != nil {
		dst = appendKey(dst, &first, "duration_ms")
		dst = strconv.AppendInt(dst, *media.DurationMs, 10)
	}
	if media.Height != nil {
		dst = appendKey(dst, &first, "height")
		dst = strconv.AppendInt(dst, int64(*media.Height), 10)
	}
	dst = appendKey(dst, &first, "media_type")
	dst = appendJSONString(dst, media.MediaType)
	if media.Modality != nil {
		dst = appendKey(dst, &first, "modality")
		dst = appendJSONString(dst, string(*media.Modality))
	}
	dst = appendKey(dst, &first, "part_key")
	dst = appendJSONString(dst, media.PartKey)
	if media.ThumbnailExpiresAt != nil {
		dst = appendKey(dst, &first, "thumbnail_expires_at")
		dst = appendJSONTime(dst, *media.ThumbnailExpiresAt)
	}
	if media.ThumbnailUrl != nil {
		dst = appendKey(dst, &first, "thumbnail_url")
		dst = appendJSONString(dst, *media.ThumbnailUrl)
	}
	if media.Width != nil {
		dst = appendKey(dst, &first, "width")
		dst = strconv.AppendInt(dst, int64(*media.Width), 10)
	}
	return append(dst, '}')
}

func appendImageRegion(dst []byte, region *transport.ImageRegion) []byte {
	dst = append(dst, '{')
	first := true
	dst = appendKey(dst, &first, "coordinate_system")
	dst = appendJSONString(dst, string(region.CoordinateSystem))
	dst = appendKey(dst, &first, "height")
	dst = appendJSONFloat32(dst, region.Height)
	if region.ImageHeight != nil {
		dst = appendKey(dst, &first, "image_height")
		dst = strconv.AppendInt(dst, int64(*region.ImageHeight), 10)
	}
	if region.ImageWidth != nil {
		dst = appendKey(dst, &first, "image_width")
		dst = strconv.AppendInt(dst, int64(*region.ImageWidth), 10)
	}
	if region.Label != nil {
		dst = appendKey(dst, &first, "label")
		dst = appendJSONString(dst, *region.Label)
	}
	dst = appendKey(dst, &first, "width")
	dst = appendJSONFloat32(dst, region.Width)
	dst = appendKey(dst, &first, "x")
	dst = appendJSONFloat32(dst, region.X)
	dst = appendKey(dst, &first, "y")
	dst = appendJSONFloat32(dst, region.Y)
	return append(dst, '}')
}
