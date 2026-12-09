package plugin

import (
	"encoding/json"
	"fmt"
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

type positionedTimestamp struct {
	timestampSegment
	byteStart int
}

type speakerSpan struct {
	start, end     int // Byte offsets in the normalized provider transcript.
	startMS, endMS int
	speaker        string
}

func speakerTiming(text string, result transcription, duration float64) []speakerSpan {
	segments := alignSpeakerTiming(text, result.Segments, duration)
	words := alignSpeakerTiming(text, result.Words, duration)
	segmentSpeakers := labeledSpans(segments)
	wordSpeakers := labeledSpans(words)
	switch {
	case len(segmentSpeakers) == 0 && len(wordSpeakers) == 0:
		return nil
	case len(segmentSpeakers) == 0:
		return words
	case len(wordSpeakers) == 0:
		return segments
	}
	// Segment labels take precedence within their text. Word labels fill
	// gaps in coverage, and any remaining unlabeled segments retain timing.
	labeled := mergeSpeakerSpans(segmentSpeakers, wordSpeakers)
	return mergeSpeakerSpans(labeled, segments)
}

func alignSpeakerTiming(text string, timing []timedText, duration float64) []speakerSpan {
	if !hasSpeaker(timing) {
		return nil
	}
	var spans []speakerSpan
	offset := 0
	for _, item := range timing {
		label := item.label()
		if label == "" || !item.validTiming(duration) {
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
		spans = append(spans, speakerSpan{
			start: start, end: offset, startMS: millis(*item.Start), endMS: millis(*item.End), speaker: item.speakerID(),
		})
	}
	return spans
}

func labeledSpans(spans []speakerSpan) []speakerSpan {
	var labeled []speakerSpan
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

func packSpeakerBody(text string, timing []speakerSpan) ([]bodyPart, []timestampSegment, []string) {
	var body strings.Builder
	var appearances []speakerAppearance
	var timestamps []positionedTimestamp
	numbers := make(map[string]int)
	sourceOffset, speakerBytes := 0, 0
	lastSpeaker := ""
	for _, span := range timing {
		label := text[span.start:span.end]
		speaker := span.speaker
		number := numbers[speaker]
		newSpeaker := speaker != "" && number == 0
		if newSpeaker {
			encoded, _ := json.Marshal(speaker)
			if len(appearances) == maxSpeakers || speakerBytes+len(encoded)+1 > speakerJSONBudget {
				speaker, newSpeaker = "", false
			} else {
				number = len(appearances) + 1
				numbers[speaker] = number
				speakerBytes += len(encoded) + 1
			}
		}

		gap := text[sourceOffset:span.start]
		if speaker != lastSpeaker {
			body.WriteString(strings.TrimRight(gap, " "))
			if body.Len() > 0 {
				body.WriteByte('\n')
			}
			if speaker != "" {
				fmt.Fprintf(&body, "Speaker %d: ", number)
			}
			lastSpeaker = speaker
		} else {
			body.WriteString(gap)
		}
		if newSpeaker {
			appearances = append(appearances, speakerAppearance{id: speaker, byteStart: body.Len()})
		}
		if utf8.RuneCountInString(label) <= maxTimestampRunes {
			timestamps = append(timestamps, positionedTimestamp{
				byteStart: body.Len(),
				timestampSegment: timestampSegment{
					StartMS: span.startMS, EndMS: span.endMS, Text: label, Speaker: speaker,
				},
			})
		}
		body.WriteString(label)
		sourceOffset = span.end
	}
	body.WriteString(text[sourceOffset:])

	parts := packBody(body.String())
	last := parts[len(parts)-1]
	var speakers []string
	for _, appearance := range appearances {
		if appearance.byteStart >= last.byteStart+len(last.text) {
			break
		}
		speakers = append(speakers, appearance.id)
	}
	if len(speakers) == 0 {
		return nil, nil, nil
	}
	return parts, packSpeakerTimestamps(parts, timestamps), speakers
}

func hasSpeaker(timing []timedText) bool {
	for _, item := range timing {
		if item.speakerID() != "" {
			return true
		}
	}
	return false
}

func (item timedText) speakerID() string {
	var id string
	if len(item.Speaker) == 0 || json.Unmarshal(item.Speaker, &id) != nil ||
		strings.TrimSpace(id) == "" || utf8.RuneCountInString(id) > maxSpeakerRunes {
		return ""
	}
	return id
}

func packSpeakerTimestamps(parts []bodyPart, timestamps []positionedTimestamp) []timestampSegment {
	segments := make([]timestampSegment, 0)
	part, byteOffset, runeOffset, used := 0, 0, 0, 0
	for _, timestamp := range timestamps {
		for part < len(parts) && timestamp.byteStart >= parts[part].byteStart+len(parts[part].text) {
			part++
			byteOffset, runeOffset = 0, 0
		}
		if part == len(parts) {
			break
		}
		offset := timestamp.byteStart - parts[part].byteStart
		if offset < 0 || offset+len(timestamp.Text) > len(parts[part].text) {
			continue
		}

		segment := timestamp.timestampSegment
		segment.PartKey = bodyKey(part)
		segment.StartRune = runeOffset + utf8.RuneCountInString(parts[part].text[byteOffset:offset])
		segment.EndRune = segment.StartRune + utf8.RuneCountInString(segment.Text)
		encoded, _ := json.Marshal(segment)
		used += len(encoded) + 1
		if used > timestampJSONBudget {
			break
		}
		segments = append(segments, segment)
		if len(segments) == maxTimestampSegments {
			break
		}
		byteOffset, runeOffset = offset+len(segment.Text), segment.EndRune
	}
	return segments
}
