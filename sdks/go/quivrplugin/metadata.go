package quivrplugin

import (
	"encoding/json"
	"strings"
	"unicode/utf8"
)

// CommonMetadataNamespace is the reserved extension namespace available to
// every connector and normalizer.
const CommonMetadataNamespace = "quivr.metadata"

// CommonMetadataVersion is the first version of the shared metadata contract.
const CommonMetadataVersion = "1"

// CommonMetadata contains source metadata that the engine can expose through
// the same contract for every first-party plugin. Empty values are omitted.
type CommonMetadata struct {
	Language    string   `json:"language,omitempty"`
	PublishedAt string   `json:"published_at,omitempty"`
	SourceType  string   `json:"source_type,omitempty"`
	Source      string   `json:"source,omitempty"`
	Author      []string `json:"author,omitempty"`
	Subjects    []string `json:"subjects,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	Country     []string `json:"country,omitempty"`
	Place       []string `json:"place,omitempty"`
	// Persons names the people shown in the media (Plugin API 0.25), such as
	// IPTC PersonInImage: never people only mentioned in the text. Emit it only
	// from a plugin whose plugin_api range starts at 0.25.0 or later: the engine
	// refuses it (invalid_extension) from a range admitting an older version.
	Persons []string `json:"persons,omitempty"`
}

// CommonMetadataExtension builds the reserved extension using only the
// contract's wire keys. Values are bounded before they leave a plugin; date
// syntax is intentionally left for the engine contract validator to reject.
// The serialized common extension is kept below the helper's 8 KiB budget;
// callers still own the combined size of all extensions in one item.
func CommonMetadataExtension(metadata CommonMetadata) Extension {
	data := map[string]any{}
	put := func(key, value string) {
		if value = boundedMetadataString(value); value != "" {
			data[key] = value
		}
	}
	put("language", metadata.Language)
	put("published_at", metadata.PublishedAt)
	put("source_type", metadata.SourceType)
	put("source", metadata.Source)
	putList := func(key string, values []string) {
		bounded := boundedMetadataList(values)
		if len(bounded) > 0 {
			data[key] = bounded
		}
	}
	putList("author", metadata.Author)
	putList("subjects", metadata.Subjects)
	putList("tags", metadata.Tags)
	putList("country", metadata.Country)
	putList("place", metadata.Place)
	if persons := boundedList(metadata.Persons, maxCommonMetadataPersons, maxCommonMetadataPersonRunes); len(persons) > 0 {
		data["persons"] = persons
	}
	boundCommonMetadataJSON(data)
	return Extension{SchemaVersion: CommonMetadataVersion, Data: data}
}

// Common metadata bounds: most strings hold 200 runes and lists 50 values;
// persons holds 32 names of 256 runes.
const (
	maxCommonMetadataRunes       = 200
	maxCommonMetadataValues      = 50
	maxCommonMetadataPersons     = 32
	maxCommonMetadataPersonRunes = 256
)

func boundedMetadataString(value string) string {
	return boundedString(value, maxCommonMetadataRunes)
}

func boundedString(value string, maxRunes int) string {
	value = strings.TrimSpace(value)
	if len(value) <= maxRunes {
		return value
	}
	runes := 0
	for i := range value {
		if runes == maxRunes {
			return value[:i]
		}
		runes++
	}
	return value
}

func boundedMetadataList(values []string) []string {
	return boundedList(values, maxCommonMetadataValues, maxCommonMetadataRunes)
}

func boundedList(values []string, maxValues, maxRunes int) []string {
	out := make([]string, 0, min(len(values), maxValues))
	for _, value := range values {
		if value = boundedString(value, maxRunes); value != "" {
			out = append(out, value)
			if len(out) == maxValues {
				break
			}
		}
	}
	return out
}

// The engine bounds the combined extension JSON at 64 KiB. Keep this common
// extension below 8 KiB so a connector's own extension can use the remaining
// space (RSS, for example, allows 48 KiB for its owned extension). This budget
// applies to the common extension alone; callers with other large extensions
// still own the combined-payload check. Trimming list tails preserves the
// first values and makes the helper safe to use without a second common-only
// size check in every connector.
const commonMetadataJSONBudget = 8 << 10

// Persons is trimmed last: it is the only list that names who is shown.
var commonMetadataListKeys = [...]string{"author", "subjects", "tags", "country", "place", "persons"}

func boundCommonMetadataJSON(data map[string]any) {
	size := commonMetadataJSONSize(data)
	for _, key := range commonMetadataListKeys {
		values, ok := data[key].([]string)
		if !ok || len(values) == 0 {
			continue
		}
		valueSize := jsonStringArraySize(values)
		originalLen := len(values)
		for size > commonMetadataJSONBudget {
			if len(values) == 1 {
				entrySize := jsonStringSize(key) + 1 + valueSize
				if len(data) > 1 {
					entrySize++
				}
				delete(data, key)
				size -= entrySize
				values = nil
				break
			}
			last := len(values) - 1
			trimmedSize := valueSize - jsonStringSize(values[last]) - 1
			size -= valueSize - trimmedSize
			valueSize = trimmedSize
			values = values[:last]
		}
		if values != nil && len(values) < originalLen {
			data[key] = values
		}
	}
}

func commonMetadataJSONSize(data map[string]any) int {
	dataSize, ok := jsonMapSize(data)
	if !ok {
		b, err := json.Marshal(map[string]Extension{
			CommonMetadataNamespace: {SchemaVersion: CommonMetadataVersion, Data: data},
		})
		if err != nil {
			return int(^uint(0) >> 1)
		}
		return len(b)
	}
	size := 1 +
		jsonStringSize(CommonMetadataNamespace) + 1 +
		1 +
		jsonStringSize("schema_version") + 1 + jsonStringSize(CommonMetadataVersion) + 1 +
		jsonStringSize("data") + 1 +
		dataSize +
		1 + 1
	return size
}

func jsonMapSize(data map[string]any) (int, bool) {
	if data == nil {
		return len("null"), true
	}
	size := 2
	entries := 0
	for key, value := range data {
		valueSize, ok := jsonValueSize(value)
		if !ok {
			return 0, false
		}
		if entries > 0 {
			size++
		}
		size += jsonStringSize(key) + 1 + valueSize
		entries++
	}
	return size, true
}

func jsonValueSize(value any) (int, bool) {
	switch value := value.(type) {
	case nil:
		return len("null"), true
	case string:
		return jsonStringSize(value), true
	case []string:
		if value == nil {
			return len("null"), true
		}
		return jsonStringArraySize(value), true
	case []any:
		if value == nil {
			return len("null"), true
		}
		size := 2
		for i, item := range value {
			itemSize, ok := jsonValueSize(item)
			if !ok {
				return 0, false
			}
			if i > 0 {
				size++
			}
			size += itemSize
		}
		return size, true
	case map[string]any:
		return jsonMapSize(value)
	default:
		return 0, false
	}
}

func jsonStringArraySize(values []string) int {
	if values == nil {
		return len("null")
	}
	size := 2
	for i, value := range values {
		if i > 0 {
			size++
		}
		size += jsonStringSize(value)
	}
	return size
}

var jsonInvalidByteSize = func() int {
	encoded, err := json.Marshal("\xff")
	if err != nil || len(encoded) < 3 {
		return 6
	}
	return len(encoded) - 2
}()

func jsonStringSize(value string) int {
	size := 2
	for i := 0; i < len(value); {
		if b := value[i]; b < utf8.RuneSelf {
			switch b {
			case '\\', '"', '\b', '\f', '\n', '\r', '\t':
				size += 2
			case '<', '>', '&':
				size += 6
			default:
				if b < 0x20 {
					size += 6
				} else {
					size++
				}
			}
			i++
			continue
		}
		r, width := utf8.DecodeRuneInString(value[i:])
		if r == utf8.RuneError && width == 1 {
			size += jsonInvalidByteSize
			i++
			continue
		}
		if r == '\u2028' || r == '\u2029' {
			size += 6
		} else {
			size += width
		}
		i += width
	}
	return size
}
