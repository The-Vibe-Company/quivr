package plugin

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	maxSpeakers       = 64
	maxSpeakerRunes   = 128
	speakerJSONBudget = 12 << 10 // Shares the extension cap with the timestamp array.
)

type speakerAppearance struct {
	id        string
	byteStart int
}

type speakerSpan struct {
	start, end     int // Byte offsets in the normalized provider transcript.
	startMS, endMS int
	speaker        string
	word           bool
}

func speakerTiming(text string, result transcription, duration float64, groupWords bool) (turns, wordTiming []speakerSpan) {
	var segments, words []speakerSpan
	if hasSpeaker(result.Segments) {
		segments = alignSpeakerTiming(text, result.Segments, duration, false)
	}
	segmentSpeakers := labeledSpans(segments)
	if hasSpeaker(result.Words) || groupWords && len(segmentSpeakers) != 0 {
		words = alignSpeakerTiming(text, result.Words, duration, true)
	}
	wordSpeakers := labeledSpans(words)
	switch {
	case len(segmentSpeakers) == 0 && len(wordSpeakers) == 0:
		return nil, nil
	case len(segmentSpeakers) == 0:
		return words, nil
	case len(wordSpeakers) == 0:
		return segments, words
	}
	// Segment labels take precedence within their text. Word labels fill
	// gaps in coverage, and any remaining unlabeled segments retain timing.
	labeled := mergeSpeakerSpans(segmentSpeakers, wordSpeakers)
	if len(segmentSpeakers) == len(segments) {
		return labeled, words
	}
	return mergeSpeakerSpans(labeled, segments), words
}

func alignSpeakerTiming(text string, timing []timedText, duration float64, words bool) []speakerSpan {
	spans := make([]speakerSpan, 0, min(len(timing), maxTimestampSegments))
	offset := 0
	var lastRaw []byte
	var lastID string
	var speakerCache map[string]string
	for _, item := range timing {
		label := item.label()
		startMS, endMS, ok := item.timestampRange(duration, words)
		if label == "" || !ok {
			continue
		}
		// Keep the lookahead on the start of the match so long segments can
		// still establish a turn even when they exceed the timestamp text cap.
		searchEnd := min(len(text), offset+timestampLookahead+len(label))
		start := matchingOffset(text, offset, searchEnd, label)
		if start < 0 {
			continue
		}
		offset = start + len(label)
		var speaker string
		if len(item.Speaker) != 0 {
			if len(lastRaw) != 0 && bytes.Equal(item.Speaker, lastRaw) {
				speaker = lastID
			} else if inner, handled := fastSpeakerBytes(item.Speaker); handled {
				if len(inner) != 0 {
					if id, ok := speakerCache[string(inner)]; ok {
						speaker = id
					} else {
						speaker = string(inner)
						if len(lastRaw) != 0 {
							if speakerCache == nil {
								speakerCache = make(map[string]string, 8)
								if lastID != "" {
									speakerCache[lastID] = lastID
								}
							}
							if len(speakerCache) < maxSpeakers*2 {
								speakerCache[speaker] = speaker
							}
						}
					}
				}
				lastRaw, lastID = item.Speaker, speaker
			} else {
				speaker = item.speakerIDFallback()
				lastRaw, lastID = item.Speaker, speaker
			}
		}
		spans = append(spans, speakerSpan{
			start: start, end: offset, startMS: startMS, endMS: endMS, speaker: speaker, word: words,
		})
	}
	return spans
}

func labeledSpans(spans []speakerSpan) []speakerSpan {
	count := 0
	for _, span := range spans {
		if span.speaker != "" {
			count++
		}
	}
	if count == len(spans) {
		return spans
	}
	labeled := make([]speakerSpan, 0, count)
	for _, span := range spans {
		if span.speaker != "" {
			labeled = append(labeled, span)
		}
	}
	return labeled
}

// Both inputs are sorted and internally non-overlapping. A fallback span is
// kept only when its entire text is outside the preferred spans.
func mergeSpeakerSpans(preferred, fallback []speakerSpan) []speakerSpan {
	merged := make([]speakerSpan, 0, len(preferred)+len(fallback))
	for _, span := range fallback {
		for len(preferred) > 0 && preferred[0].end <= span.start {
			merged = append(merged, preferred[0])
			preferred = preferred[1:]
		}
		if len(preferred) == 0 || span.end <= preferred[0].start {
			merged = append(merged, span)
		}
	}
	return append(merged, preferred...)
}

func packSpeakerBody(text string, timing, wordTiming []speakerSpan, groupWords bool) ([]bodyPart, []timestampSegment, []string) {
	if !groupWords {
		wordTiming = nil
	}
	var body strings.Builder
	body.Grow(len(text))
	var appearances []speakerAppearance
	timestamps := make([]positionedTimestamp, 0, min(len(timing), maxTimestampSegments))
	numbers := make(map[string]int)
	sourceOffset, speakerBytes := 0, 0
	lastSpeaker := ""
	havePrevious := false
	previousEndMS := 0
	for _, span := range timing {
		label := text[span.start:span.end]
		speaker := span.speaker
		number := numbers[speaker]
		newSpeaker := speaker != "" && number == 0
		if newSpeaker {
			encodedLen := jsonStringLen(speaker)
			if len(appearances) == maxSpeakers || speakerBytes+encodedLen+1 > speakerJSONBudget {
				speaker, newSpeaker = "", false
			} else {
				number = len(appearances) + 1
				numbers[speaker] = number
				speakerBytes += encodedLen + 1
			}
		}

		gap := text[sourceOffset:span.start]
		turn := speaker != lastSpeaker
		pause := havePrevious && span.startMS >= previousEndMS &&
			span.startMS-previousEndMS >= pauseParagraphMS
		paragraph := turn || pause
		if paragraph {
			gap = strings.TrimRight(gap, " ")
		}
		var words []speakerSpan
		words, wordTiming = takeContainedWords(wordTiming, sourceOffset, sourceOffset+len(gap))
		timestamps = appendWordTimes(timestamps, words, text, "", body.Len()-sourceOffset)
		body.WriteString(gap)
		if paragraph && body.Len() > 0 {
			body.WriteString("\n\n")
		}
		if turn {
			if speaker != "" {
				body.WriteString("Speaker ")
				body.WriteString(strconv.Itoa(number))
				body.WriteString(": ")
			}
			lastSpeaker = speaker
		}
		havePrevious = true
		previousEndMS = span.endMS
		if newSpeaker {
			appearances = append(appearances, speakerAppearance{id: speaker, byteStart: body.Len()})
		}

		longText := utf8.RuneCountInString(label) > maxTimestampRunes
		longTime := span.endMS-span.startMS > maxPhraseMS
		words, wordTiming = takeContainedWords(wordTiming, span.start, span.end)
		if groupWords && (longText || longTime && wordsCover(text, span, words)) {
			// A long provider segment labels the turn. Its contained word
			// timings can describe the phrases inside the same rendered text.
			timestamps = appendWordTimes(timestamps, words, text, speaker, body.Len()-span.start)
		} else if !longText {
			timestamps = append(timestamps, span.timestamp(label, speaker, body.Len()))
		}
		body.WriteString(label)
		sourceOffset = span.end
	}
	words, _ := takeContainedWords(wordTiming, sourceOffset, len(text))
	timestamps = appendWordTimes(timestamps, words, text, "", body.Len()-sourceOffset)
	body.WriteString(text[sourceOffset:])

	parts := packBody(body.String())
	last := parts[len(parts)-1]
	speakers := make([]string, 0, len(appearances))
	for _, appearance := range appearances {
		if appearance.byteStart >= last.byteStart+len(last.text) {
			break
		}
		speakers = append(speakers, appearance.id)
	}
	if len(speakers) == 0 {
		return nil, nil, nil
	}
	return parts, timestampSegments(parts, timestamps, groupWords), speakers
}

// Word spans are sorted and non-overlapping. Advance the cursor as each
// source range is rendered so a word is timed at most once.
func takeContainedWords(words []speakerSpan, start, end int) (contained, remaining []speakerSpan) {
	for len(words) > 0 && words[0].start < start {
		words = words[1:]
	}
	count := 0
	for count < len(words) && words[count].end <= end {
		count++
	}
	return words[:count], words[count:]
}

func appendWordTimes(timestamps []positionedTimestamp, words []speakerSpan, text, speaker string, byteShift int) []positionedTimestamp {
	for _, word := range words {
		label := text[word.start:word.end]
		if utf8.RuneCountInString(label) <= maxTimestampRunes {
			timestamps = append(timestamps, word.timestamp(label, speaker, word.start+byteShift))
		}
	}
	return timestamps
}

func wordsCover(text string, span speakerSpan, words []speakerSpan) bool {
	offset := span.start
	for _, word := range words {
		if !punctuationGap(text[offset:word.start]) {
			return false
		}
		offset = word.end
	}
	return len(words) != 0 && punctuationGap(text[offset:span.end])
}

func (span speakerSpan) timestamp(label, speaker string, byteStart int) positionedTimestamp {
	return positionedTimestamp{
		byteStart: byteStart,
		word:      span.word,
		timestampSegment: timestampSegment{
			StartMS: span.startMS, EndMS: span.endMS, Text: label, Speaker: speaker,
		},
	}
}

func hasSpeaker(timing []timedText) bool {
	for _, item := range timing {
		if item.hasSpeakerID() {
			return true
		}
	}
	return false
}

func isJSONSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n'
}

// fastSpeakerBytes parses an unescaped JSON string speaker label without
// allocating. When handled is true, inner holds the validated speaker bytes
// (or nil when raw cannot yield a valid speaker ID). When handled is false,
// the caller must fall back to json.Unmarshal.
func fastSpeakerBytes(raw json.RawMessage) (inner []byte, handled bool) {
	b := []byte(raw)
	for len(b) > 0 && isJSONSpace(b[0]) {
		b = b[1:]
	}
	for len(b) > 0 && isJSONSpace(b[len(b)-1]) {
		b = b[:len(b)-1]
	}
	if len(b) < 2 || b[0] != '"' || b[len(b)-1] != '"' {
		// Only a JSON string literal can unmarshal into a non-empty Go string.
		return nil, true
	}
	inner = b[1 : len(b)-1]
	hasNonSpace := false
	hasNonASCII := false
	for _, c := range inner {
		if c < utf8.RuneSelf {
			if c < 0x20 || c == '\\' || c == '"' {
				return nil, false
			}
			if c != ' ' {
				hasNonSpace = true
			}
		} else {
			hasNonASCII = true
		}
	}
	if !hasNonASCII {
		if !hasNonSpace || len(inner) > maxSpeakerRunes {
			return nil, true
		}
		return inner, true
	}
	if !utf8.Valid(inner) {
		// encoding/json coerces invalid UTF-8 bytes inside JSON strings to U+FFFD.
		return nil, false
	}
	if len(bytes.TrimSpace(inner)) == 0 || utf8.RuneCount(inner) > maxSpeakerRunes {
		return nil, true
	}
	return inner, true
}

func (item timedText) hasSpeakerID() bool {
	inner, handled := fastSpeakerBytes(item.Speaker)
	if handled {
		return len(inner) != 0
	}
	return item.speakerIDFallback() != ""
}

func (item timedText) speakerID() string {
	inner, handled := fastSpeakerBytes(item.Speaker)
	if handled {
		if len(inner) == 0 {
			return ""
		}
		return string(inner)
	}
	return item.speakerIDFallback()
}

func (item timedText) speakerIDFallback() string {
	var id string
	if json.Unmarshal(item.Speaker, &id) != nil ||
		strings.TrimSpace(id) == "" || utf8.RuneCountInString(id) > maxSpeakerRunes {
		return ""
	}
	return id
}
