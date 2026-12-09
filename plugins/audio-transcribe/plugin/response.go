package plugin

import (
	"fmt"
	"math"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
	"golang.org/x/text/language"
	"golang.org/x/text/language/display"
)

const (
	transcriptNamespace  = "audio-transcribe.transcript"
	transcriptVersion    = "1"
	maxBodyParts         = 4
	maxBodyRunes         = 64 << 10
	maxTimestampSegments = 512
	maxTimestampRunes    = 256
	timestampLookahead   = 2048
	// Leave room for shared metadata under the engine's 64 KiB extension cap.
	timestampJSONBudget = 48 << 10
)

type timestampSegment struct {
	PartKey   string `json:"part_key"`
	StartRune int    `json:"start_rune"`
	EndRune   int    `json:"end_rune"`
	StartMS   int    `json:"start_ms"`
	EndMS     int    `json:"end_ms"`
	Text      string `json:"text"`
	Speaker   string `json:"speaker,omitempty"`
}

func buildResponse(req *quivrplugin.NormalizerRequest, cfg config, result transcription) (*quivrplugin.NormalizerResponse, error) {
	duration := *result.Duration
	if duration > float64(cfg.MaxDuration) {
		return nil, quivrplugin.TerminalError("audio_too_long", "reported audio duration exceeds max_duration_s")
	}
	text := normalizeText(result.Text)
	if text == "" {
		return nil, quivrplugin.TerminalError("empty_transcript", "transcription endpoint returned no searchable text")
	}
	language := cfg.Language
	if language == "auto" {
		language = detectedLanguage(result.Language)
	}
	title := path.Base(req.Source.RecordKey)
	title = limitRunes(normalizeText(strings.TrimSuffix(title, path.Ext(title))), 200)
	if title == "" || title == "/" {
		title = "Audio transcript"
	}

	parts := []quivrplugin.NormalizedPart{
		{Key: "source", Role: "source", Content: quivrplugin.NormalizedContent{Kind: "blob", BlobID: req.Input.BlobID, MediaType: req.Input.MediaType}},
		{Key: "title", Role: "title", ParentKey: "source", Content: quivrplugin.NormalizedContent{Kind: "text", Text: title}},
	}
	bodyParts, segments, speakers := transcriptBody(text, cfg, result, duration)
	data := map[string]any{
		"version": transcriptVersion, "model": cfg.Model, "language": language, "duration_ms": millis(duration),
		"transcript_mode": cfg.Mode, "segments": segments,
	}
	if len(speakers) != 0 {
		data["speakers"] = speakers
	}
	for i, body := range bodyParts {
		parts = append(parts, quivrplugin.NormalizedPart{
			Key: bodyKey(i), Role: "body", ParentKey: "source", Content: quivrplugin.NormalizedContent{Kind: "text", Text: body.text},
		})
	}
	return &quivrplugin.NormalizerResponse{
		Manifest: quivrplugin.NormalizedManifest{Kind: "manifest", Parts: parts},
		Language: language,
		Extensions: map[string]quivrplugin.Extension{
			quivrplugin.CommonMetadataNamespace: quivrplugin.CommonMetadataExtension(quivrplugin.CommonMetadata{Language: language}),
			transcriptNamespace:                 {SchemaVersion: transcriptVersion, Data: data},
		},
	}, nil
}

// Verbose JSON providers can return a BCP 47 tag or the English name.
var languageByName = func() map[string]string {
	names := map[string]string{}
	for _, base := range language.Supported.BaseLanguages() {
		if name := display.English.Languages().Name(base); name != "" {
			names[strings.ToLower(name)] = base.String()
		}
	}
	return names
}()

func detectedLanguage(value string) string {
	value = strings.ToLower(normalizeText(value))
	if tag, err := language.Parse(value); err == nil && len(tag.String()) <= 200 {
		return tag.String()
	}
	if tag := languageByName[value]; tag != "" {
		return tag
	}
	return "und"
}

func normalizeText(value string) string {
	separator := func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }
	space := true
	for _, r := range value {
		if r == utf8.RuneError || r == ' ' && space || r != ' ' && separator(r) {
			return strings.Join(strings.FieldsFunc(strings.ToValidUTF8(value, "�"), separator), " ")
		}
		space = r == ' '
	}
	return strings.TrimSuffix(value, " ")
}

func limitRunes(value string, limit int) string {
	for index := range value {
		if limit == 0 {
			return value[:index]
		}
		limit--
	}
	return value
}

func bodyKey(index int) string { return fmt.Sprintf("body-%d", index+1) }

func transcriptBody(text string, cfg config, result transcription, duration float64) ([]bodyPart, []timestampSegment, []string) {
	groupWords := cohereWordTimestamps(cfg.Model)
	if cfg.Diarize {
		timing, wordTiming := speakerTiming(text, result, duration, groupWords)
		if len(timing) != 0 {
			if parts, segments, speakers := packSpeakerBody(text, timing, wordTiming, groupWords); len(speakers) != 0 {
				return parts, segments, speakers
			}
		}
	}
	timing := result.Words
	words := len(result.Words) != 0
	if len(timing) == 0 {
		timing = result.Segments
	}
	if len(timing) != 0 {
		text = paragraphText(text, timing, duration, words)
	}
	parts := packBody(text)
	timestamps := alignTimestamps(parts, timing, duration, words)
	return parts, timestampSegments(parts, timestamps, groupWords), nil
}

type bodyPart struct {
	text      string
	byteStart int
}

// Bound every part in runes so even the worst case of six JSON bytes per
// rune across four parts stays below 2 MiB. Prefer a nearby word boundary.
func packBody(text string) []bodyPart {
	parts := make([]bodyPart, 0, maxBodyParts)
	byteStart := 0
	for len(parts) < maxBodyParts && text != "" {
		part := limitRunes(text, maxBodyRunes)
		if len(part) < len(text) && text[len(part)] != '\n' {
			if line := strings.LastIndexByte(part, '\n'); line > 0 && len(part)-line <= 1024 {
				part = part[:line]
			} else if text[len(part)] != ' ' {
				if space := strings.LastIndexByte(part, ' '); space > 0 && len(part)-space <= 1024 {
					part = part[:space]
				}
			}
		}
		parts = append(parts, bodyPart{text: strings.TrimSpace(part), byteStart: byteStart})
		remaining := strings.TrimLeft(text[len(part):], " \n")
		byteStart += len(text) - len(remaining)
		text = remaining
	}
	return parts
}

func millis(seconds float64) int { return int(math.Round(seconds * 1000)) }

// Align provider words in transcript order. Skip words that cannot be matched
// within a Part rather than inventing a position for them.
func alignTimestamps(parts []bodyPart, timing []timedText, duration float64, words bool) []positionedTimestamp {
	var timestamps []positionedTimestamp
	part, byteOffset := 0, 0
	for _, item := range timing {
		label := item.label()
		startMS, endMS, ok := item.timestampRange(duration, words)
		if label == "" || utf8.RuneCountInString(label) > maxTimestampRunes || !ok {
			continue
		}
		matchedPart, matchedOffset := findTimestamp(parts, part, byteOffset, label)
		if matchedPart < 0 {
			continue
		}
		timestamps = append(timestamps, positionedTimestamp{
			byteStart:        parts[matchedPart].byteStart + matchedOffset,
			word:             words,
			timestampSegment: timestampSegment{StartMS: startMS, EndMS: endMS, Text: label},
		})
		part, byteOffset = matchedPart, matchedOffset+len(label)
	}
	return timestamps
}

func (word timedText) label() string {
	if word.Word != "" {
		return normalizeText(word.Word)
	}
	return normalizeText(word.Text)
}

func (item timedText) timestampRange(duration float64, word bool) (startMS, endMS int, ok bool) {
	if item.Start == nil || item.End == nil || *item.Start < 0 || *item.End < *item.Start {
		return 0, 0, false
	}
	start, end := *item.Start, *item.End
	if word {
		// Provider frame quantization can put the final word past the
		// reported duration. Keep its text aligned and clamp both times.
		end = min(end, duration)
		start = min(start, end)
	} else if end > duration+0.0005 || millis(end) > millis(duration) {
		return 0, 0, false
	}
	return millis(start), millis(end), true
}

func findTimestamp(parts []bodyPart, part, offset int, label string) (int, int) {
	// Look ahead far enough to skip punctuation or omitted words while
	// avoiding repeated scans of a large transcript for unmatched timings.
	remaining := timestampLookahead
	for ; part < len(parts) && remaining > 0; part++ {
		end := min(len(parts[part].text), offset+remaining)
		if index := matchingOffset(parts[part].text, offset, end, label); index >= 0 {
			return part, index
		}
		remaining -= end - offset
		offset = 0
	}
	return -1, -1
}

func matchingOffset(body string, offset, end int, label string) int {
	first, _ := utf8.DecodeRuneInString(label)
	last, _ := utf8.DecodeLastRuneInString(label)
	for offset < end {
		index := strings.Index(body[offset:end], label)
		if index < 0 {
			return -1
		}
		start := offset + index
		before, _ := utf8.DecodeLastRuneInString(body[:start])
		after, _ := utf8.DecodeRuneInString(body[start+len(label):])
		if !(wordRune(first) && wordRune(before)) && !(wordRune(last) && wordRune(after)) {
			return start
		}
		offset = start + 1
	}
	return -1
}

// Scripts such as Han can have adjacent words without separators.
func wordRune(r rune) bool {
	return unicode.In(r, unicode.Latin, unicode.Greek, unicode.Cyrillic) || unicode.IsDigit(r) || unicode.IsMark(r)
}
