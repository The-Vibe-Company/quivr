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

const (
	timestampSegmentJSONOverhead  = len(`{"part_key":,"start_rune":,"end_rune":,"start_ms":,"end_ms":,"text":}`)
	timestampSegmentSpeakerKeyLen = len(`,"speaker":`)
)

// jsonASCIIExtra stores the extra bytes added by encoding/json.Marshal (with
// HTML escaping enabled) for each ASCII byte.
var jsonASCIIExtra = [utf8.RuneSelf]uint8{
	0x00: 5, 0x01: 5, 0x02: 5, 0x03: 5, 0x04: 5, 0x05: 5, 0x06: 5, 0x07: 5,
	'\b': 1, '\t': 1, '\n': 1, 0x0b: 5, '\f': 1, '\r': 1, 0x0e: 5, 0x0f: 5,
	0x10: 5, 0x11: 5, 0x12: 5, 0x13: 5, 0x14: 5, 0x15: 5, 0x16: 5, 0x17: 5,
	0x18: 5, 0x19: 5, 0x1a: 5, 0x1b: 5, 0x1c: 5, 0x1d: 5, 0x1e: 5, 0x1f: 5,
	'"': 1, '&': 5, '<': 5, '>': 5, '\\': 1,
}

// jsonInvalidUTF8Extra is the extra byte count encoding/json.Marshal adds per
// invalid UTF-8 byte (+2 for raw U+FFFD in jsonv2, +5 for \ufffd in jsonv1).
var jsonInvalidUTF8Extra = func() int {
	encoded, _ := json.Marshal(string([]byte{0xff}))
	return len(encoded) - 3
}()

// jsonStringLen returns the exact byte length of encoding/json.Marshal(s).
func jsonStringLen(s string) int {
	n := len(s) + 2
	for i := 0; i < len(s); {
		if b := s[i]; b < utf8.RuneSelf {
			n += int(jsonASCIIExtra[b])
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			n += jsonInvalidUTF8Extra
		} else if r == '\u2028' || r == '\u2029' {
			n += 3 // 3-byte UTF-8 sequence encodes as \u2028 or \u2029 (6 bytes).
		}
		i += size
	}
	return n
}

// jsonIntLen returns the exact byte length of encoding/json.Marshal(v).
func jsonIntLen(v int) int {
	n := 0
	var u uint
	if v < 0 {
		n = 1
		u = uint(-v)
	} else {
		u = uint(v)
	}
	switch {
	case u < 10:
		return n + 1
	case u < 100:
		return n + 2
	case u < 1_000:
		return n + 3
	case u < 10_000:
		return n + 4
	case u < 100_000:
		return n + 5
	case u < 1_000_000:
		return n + 6
	case u < 10_000_000:
		return n + 7
	case u < 100_000_000:
		return n + 8
	case u < 1_000_000_000:
		return n + 9
	}
	n += 10
	for u /= 1_000_000_000; u >= 10; u /= 10 {
		n++
	}
	return n
}

// timestampSegmentJSONLen returns the exact byte length of encoding/json.Marshal(segment).
func timestampSegmentJSONLen(segment timestampSegment) int {
	n := timestampSegmentJSONOverhead +
		jsonStringLen(segment.PartKey) +
		jsonIntLen(segment.StartRune) +
		jsonIntLen(segment.EndRune) +
		jsonIntLen(segment.StartMS) +
		jsonIntLen(segment.EndMS) +
		jsonStringLen(segment.Text)
	if segment.Speaker != "" {
		n += timestampSegmentSpeakerKeyLen + jsonStringLen(segment.Speaker)
	}
	return n
}

func packTimestamps(parts []bodyPart, timestamps []positionedTimestamp, groupWords, compact bool) ([]timestampSegment, bool) {
	capHint := min(len(timestamps), maxTimestampSegments)
	if groupWords && capHint > 16 {
		capHint = min(max(len(timestamps)/16, 16), maxTimestampSegments)
	}
	segments := make([]timestampSegment, 0, capHint)
	var pending timestampSegment
	var pendingWord bool
	part, byteOffset, runeOffset, groupStart := 0, 0, 0, 0
	partKey := bodyKey(part)
	used := 1 // Array brackets minus the trailing comma counted by flush.
	flush := func() bool {
		if pending.Text == "" {
			return true
		}
		used += timestampSegmentJSONLen(pending) + 1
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
