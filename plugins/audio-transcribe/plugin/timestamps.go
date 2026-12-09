package plugin

import (
	"encoding/json"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	minPhraseMS        = 8_000
	maxPhraseMS        = 15_000
	maxCompactPhraseMS = 30_000
	maxWordPauseMS     = 2_000
	// A silence at least this long between timed spans reads as a paragraph
	// boundary, even when the same speaker keeps talking.
	pauseParagraphMS = 1_500
)

// paragraphText inserts blank-line boundaries on long pauses described by the
// provider timing. Text itself is never dropped: only whitespace between two
// spans is replaced, so every timed label keeps its position and value.
func paragraphText(text string, timing []timedText, duration float64, words bool) string {
	spans := alignSpeakerTiming(text, timing, duration, words)
	if len(spans) < 2 {
		return text
	}
	type boundary struct{ after, resume int }
	var boundaries []boundary
	for i := 1; i < len(spans); i++ {
		previous, next := spans[i-1], spans[i]
		if next.startMS < previous.endMS || next.startMS-previous.endMS < pauseParagraphMS {
			continue
		}
		// Keep any punctuation or untimed word before the pause, then replace
		// only the trailing whitespace that separates it from the next label.
		after := next.start
		for after > previous.end {
			r, size := utf8.DecodeLastRuneInString(text[:after])
			if !unicode.IsSpace(r) {
				break
			}
			after -= size
		}
		if len(boundaries) != 0 && after < boundaries[len(boundaries)-1].resume {
			continue
		}
		boundaries = append(boundaries, boundary{after: after, resume: next.start})
	}
	if len(boundaries) == 0 {
		return text
	}
	var paragraph strings.Builder
	paragraph.Grow(len(text) + 2*len(boundaries))
	cursor := 0
	for _, boundary := range boundaries {
		if boundary.after < cursor {
			continue
		}
		paragraph.WriteString(text[cursor:boundary.after])
		paragraph.WriteString("\n\n")
		cursor = boundary.resume
	}
	paragraph.WriteString(text[cursor:])
	return paragraph.String()
}

type positionedTimestamp struct {
	timestampSegment
	byteStart int
	word      bool
}

func cohereWordTimestamps(model string) bool {
	switch strings.ToLower(model) {
	case strings.ToLower(defaultTranscriptionModel), "cohere-transcribe-2.0", "cohere", "coherelabs/cohere-transcribe-2.0-nano-vllm":
		return true
	default:
		return false
	}
}

func timestampSegments(parts []bodyPart, timestamps []positionedTimestamp, groupWords bool) []timestampSegment {
	segments, fits := packTimestamps(parts, timestamps, groupWords, false)
	if groupWords && !fits {
		// Spend the budget on coverage when a transcript has many short
		// sentences. Part, speaker, alignment and schema boundaries still apply.
		segments, _ = packTimestamps(parts, timestamps, true, true)
	}
	return segments
}

func packTimestamps(parts []bodyPart, timestamps []positionedTimestamp, groupWords, compact bool) ([]timestampSegment, bool) {
	segments := make([]timestampSegment, 0)
	var pending timestampSegment
	var pendingWord bool
	part, byteOffset, runeOffset, groupStart := 0, 0, 0, 0
	partKey := bodyKey(part)
	used := 1 // Array brackets minus the trailing comma counted by flush.
	flush := func() bool {
		if pending.Text == "" {
			return true
		}
		encoded, _ := json.Marshal(pending)
		used += len(encoded) + 1
		if used > timestampJSONBudget || len(segments) == maxTimestampSegments {
			return false
		}
		segments = append(segments, pending)
		return true
	}

	for _, timestamp := range timestamps {
		previousPart := part
		for part < len(parts) && timestamp.byteStart >= parts[part].byteStart+len(parts[part].text) {
			part++
			byteOffset, runeOffset = 0, 0
		}
		if part == len(parts) {
			break
		}
		if part != previousPart {
			partKey = bodyKey(part)
		}
		body := parts[part].text
		offset := timestamp.byteStart - parts[part].byteStart
		endByte := offset + len(timestamp.Text)
		if offset < 0 || endByte > len(body) {
			continue
		}

		segment := timestamp.timestampSegment
		segment.PartKey = partKey
		gap := body[byteOffset:offset]
		segment.StartRune = runeOffset + utf8.RuneCountInString(gap)
		segment.EndRune = segment.StartRune + utf8.RuneCountInString(segment.Text)
		if groupWords && pendingWord && timestamp.word && canJoinWords(pending, segment, gap, compact) {
			pending.Text = body[groupStart:endByte]
			pending.EndRune = segment.EndRune
			pending.EndMS = max(pending.EndMS, segment.EndMS)
		} else {
			if !flush() {
				return segments, false
			}
			pending, pendingWord, groupStart = segment, timestamp.word, offset
		}
		byteOffset, runeOffset = endByte, segment.EndRune
	}

	fits := flush()
	return segments, fits
}

func canJoinWords(phrase, next timestampSegment, gap string, compact bool) bool {
	if phrase.PartKey != next.PartKey || phrase.Speaker != next.Speaker ||
		next.EndRune-phrase.StartRune > maxTimestampRunes || next.StartMS < phrase.StartMS ||
		next.StartMS-phrase.EndMS >= maxWordPauseMS {
		return false
	}
	if !punctuationGap(gap) {
		return false
	}
	duration := max(phrase.EndMS, next.EndMS) - phrase.StartMS
	if compact {
		return duration <= maxCompactPhraseMS
	}
	if duration > maxPhraseMS {
		return false
	}
	if phrase.EndMS-phrase.StartMS >= minPhraseMS {
		ending, _ := utf8.DecodeLastRuneInString(strings.TrimRight(phrase.Text, "\"'”’)]}»"))
		return !strings.ContainsRune(".!?。！？", ending) && !strings.ContainsAny(gap, ".!?。！？")
	}
	return true
}

func punctuationGap(gap string) bool {
	for _, r := range gap {
		if r == '\n' || !(unicode.IsSpace(r) || unicode.IsPunct(r)) {
			return false
		}
	}
	return true
}
