package quivrplugin

import (
	"encoding/json"
	"math/rand"
	"reflect"
	"strings"
	"testing"
)

func TestCommonMetadataExtensionFiltersBeforeCappingLists(t *testing.T) {
	values := make([]string, 0, 102)
	for i := 0; i < 50; i++ {
		values = append(values, "")
	}
	values = append(values, "late value")
	for i := 0; i < 51; i++ {
		values = append(values, "value")
	}

	ext := CommonMetadataExtension(CommonMetadata{Tags: values})
	got, ok := ext.Data["tags"].([]string)
	if !ok {
		t.Fatalf("tags has type %T, want []string", ext.Data["tags"])
	}
	if len(got) != 50 || got[0] != "late value" {
		t.Fatalf("tags = %v, want 50 non-empty values beginning with the late value", got)
	}
	for _, value := range got {
		if strings.TrimSpace(value) == "" {
			t.Fatalf("blank tag survived filtering: %q", value)
		}
	}
}

func TestCommonMetadataExtensionStaysWithinGenericJSONLimit(t *testing.T) {
	values := make([]string, 50)
	for i := range values {
		values[i] = strings.Repeat("界", 200)
	}
	ext := CommonMetadataExtension(CommonMetadata{
		Language:   "en",
		SourceType: "document",
		Source:     strings.Repeat("source", 200),
		Author:     values,
		Subjects:   values,
		Tags:       values,
		Country:    values,
		Place:      values,
	})
	commonOnly, err := json.Marshal(map[string]Extension{CommonMetadataNamespace: ext})
	if err != nil {
		t.Fatal(err)
	}
	const documentedCommonBudget = 8 << 10
	if len(commonOnly) > documentedCommonBudget {
		t.Fatalf("common metadata is %d bytes, exceeds the documented 8 KiB helper budget", len(commonOnly))
	}
	combined, err := json.Marshal(map[string]Extension{
		CommonMetadataNamespace: ext,
		"connector.rss":         {SchemaVersion: "1", Data: map[string]any{"payload": strings.Repeat("x", 48<<10)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(combined) > 64<<10 {
		t.Fatalf("common and 48 KiB connector metadata are %d bytes, exceeds the engine's 64 KiB generic JSON limit", len(combined))
	}
}

// Persons (Plugin API 0.25) is bounded to 32 names of 256 runes, blanks are
// dropped, and the wire key round-trips into CommonMetadata.
func TestCommonMetadataExtensionPersonsRoundTrip(t *testing.T) {
	persons := []string{" ", "  Jane Example ", strings.Repeat("é", 300)}
	for i := 0; i < 40; i++ {
		persons = append(persons, "Person")
	}
	ext := CommonMetadataExtension(CommonMetadata{SourceType: "image", Persons: persons})
	got, ok := ext.Data["persons"].([]string)
	if !ok {
		t.Fatalf("persons has type %T, want []string", ext.Data["persons"])
	}
	if len(got) != 32 || got[0] != "Jane Example" || got[1] != strings.Repeat("é", 256) {
		t.Fatalf("persons = %d values %q, want 32 bounded values", len(got), got)
	}
	raw, err := json.Marshal(ext.Data)
	if err != nil {
		t.Fatal(err)
	}
	var back CommonMetadata
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.SourceType != "image" || len(back.Persons) != 32 || back.Persons[0] != "Jane Example" {
		t.Fatalf("round trip = %+v", back)
	}
	if ext := CommonMetadataExtension(CommonMetadata{SourceType: "image", Persons: []string{" "}}); ext.Data["persons"] != nil {
		t.Fatalf("blank persons emitted: %v", ext.Data["persons"])
	}
	if b, _ := json.Marshal(CommonMetadata{SourceType: "image"}); string(b) != `{"source_type":"image"}` {
		t.Fatalf("empty persons serialized: %s", b)
	}
}

// The 8 KiB budget trims the other lists before the depicted persons.
func TestCommonMetadataExtensionTrimsPersonsLast(t *testing.T) {
	values := make([]string, 50)
	for i := range values {
		values[i] = strings.Repeat("界", 200)
	}
	persons := []string{"Jane Example", "John Sample"}
	ext := CommonMetadataExtension(CommonMetadata{Author: values, Subjects: values, Tags: values, Place: values, Persons: persons})
	if got, _ := ext.Data["persons"].([]string); strings.Join(got, "|") != "Jane Example|John Sample" {
		t.Fatalf("persons = %v, want both names kept", got)
	}
	if size := commonMetadataJSONSize(ext.Data); size > commonMetadataJSONBudget {
		t.Fatalf("common metadata is %d bytes", size)
	}
}

func legacyBoundedString(value string, maxRunes int) string {
	value = strings.TrimSpace(value)
	runes := []rune(value)
	if len(runes) > maxRunes {
		runes = runes[:maxRunes]
	}
	return string(runes)
}

func TestBoundedStringMatchesRuneTruncation(t *testing.T) {
	cases := []struct {
		value    string
		maxRunes int
	}{
		{"", 5},
		{"  hello  ", 5},
		{"hello", 5},
		{"hello!", 5},
		{"ééééé", 5},
		{"éééééé", 5},
		{"界界界界界", 5},
		{"界界界界界界", 5},
		{"a𝄞b𝄞c𝄞", 4},
		{"é", 0},
		{"éé", 1},
		{"\u00a0trim\u00a0", 5},
	}
	for _, tc := range cases {
		want := legacyBoundedString(tc.value, tc.maxRunes)
		if got := boundedString(tc.value, tc.maxRunes); got != want {
			t.Fatalf("boundedString(%q, %d) = %q, want %q", tc.value, tc.maxRunes, got, want)
		}
	}
}

func TestBoundedStringDoesNotAllocate(t *testing.T) {
	short := strings.Repeat("a", maxCommonMetadataRunes)
	if allocs := testing.AllocsPerRun(1000, func() {
		benchmarkStringSink = boundedString(short, maxCommonMetadataRunes)
	}); allocs != 0 {
		t.Fatalf("short boundedString allocated %v times, want 0", allocs)
	}
	long := strings.Repeat("界", maxCommonMetadataRunes+50)
	if allocs := testing.AllocsPerRun(1000, func() {
		benchmarkStringSink = boundedString(long, maxCommonMetadataRunes)
	}); allocs != 0 {
		t.Fatalf("truncating boundedString allocated %v times, want 0", allocs)
	}
}

func legacyCommonMetadataJSONSize(data map[string]any) int {
	b, err := json.Marshal(map[string]Extension{
		CommonMetadataNamespace: {SchemaVersion: CommonMetadataVersion, Data: data},
	})
	if err != nil {
		panic(err)
	}
	return len(b)
}

func TestCommonMetadataJSONSizeMatchesMarshal(t *testing.T) {
	cases := []struct {
		name string
		data map[string]any
	}{
		{"nil", nil},
		{"empty", map[string]any{}},
		{"scalars", map[string]any{"language": "en", "source_type": "document"}},
		{"escapes", map[string]any{"value": "\"\\<>&\b\f\n\r\t\x00\x1f\x7fé界𝄞\u2028\u2029"}},
		{"invalid utf8", map[string]any{"value": "\xff\xfe\x80"}},
		{"keys", map[string]any{"<&>\u2028": "v", "quote\"key": "v", "invalid\xff": "v"}},
		{"nil list", map[string]any{"tags": []string(nil)}},
		{"empty list", map[string]any{"tags": []string{}}},
		{"lists", map[string]any{"tags": []string{"a", "<b>", "é", "\xff"}}},
		{"nested", map[string]any{"nested": []any{"a", []string{"b", "<c>"}, map[string]any{"k": "v"}, nil}}},
		{"nil nested map", map[string]any{"nested": map[string]any(nil)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := legacyCommonMetadataJSONSize(tc.data)
			if got := commonMetadataJSONSize(tc.data); got != want {
				t.Fatalf("commonMetadataJSONSize = %d, json.Marshal = %d", got, want)
			}
		})
	}
}

func TestCommonMetadataJSONSizeRandomizedMatchesMarshal(t *testing.T) {
	r := rand.New(rand.NewSource(34684))
	randomString := func() string {
		parts := []string{
			"a", "Z", "0", " ", "<", ">", "&", "\"", "\\", "\b", "\f", "\n", "\r", "\t",
			"\x00", "\x1f", "\x7f", "é", "界", "𝄞", "\u2028", "\u2029", "\xff", "\x80",
		}
		var b strings.Builder
		for i := 0; i < r.Intn(16); i++ {
			if r.Intn(8) == 0 {
				b.WriteByte(byte(r.Intn(256)))
				continue
			}
			b.WriteString(parts[r.Intn(len(parts))])
		}
		return b.String()
	}
	for i := 0; i < 500; i++ {
		data := make(map[string]any, 5)
		for j := 0; j < r.Intn(5); j++ {
			key := randomString()
			switch r.Intn(5) {
			case 0:
				data[key] = randomString()
			case 1:
				values := make([]string, r.Intn(5))
				for k := range values {
					values[k] = randomString()
				}
				data[key] = values
			case 2:
				items := make([]any, r.Intn(4))
				for k := range items {
					items[k] = randomString()
				}
				data[key] = items
			case 3:
				data[key] = nil
			default:
				data[key] = map[string]any{"nested": randomString()}
			}
		}
		want := legacyCommonMetadataJSONSize(data)
		if got := commonMetadataJSONSize(data); got != want {
			t.Fatalf("iteration %d: commonMetadataJSONSize = %d, json.Marshal = %d for %#v", i, got, want, data)
		}
	}
}

func cloneCommonMetadataData(data map[string]any) map[string]any {
	clone := make(map[string]any, len(data))
	for key, value := range data {
		if values, ok := value.([]string); ok {
			clone[key] = append([]string(nil), values...)
			continue
		}
		clone[key] = value
	}
	return clone
}

func oversizedCommonMetadataData() map[string]any {
	hugeList := func() []string {
		values := make([]string, maxCommonMetadataValues)
		for i := range values {
			values[i] = strings.Repeat("界", maxCommonMetadataRunes)
		}
		return values
	}
	return map[string]any{
		"language":     "en",
		"published_at": "2026-01-01",
		"source_type":  "document",
		"source":       strings.Repeat("source", maxCommonMetadataRunes),
		"author":       hugeList(),
		"subjects":     hugeList(),
		"tags":         hugeList(),
		"country":      hugeList(),
		"place":        hugeList(),
		"persons":      []string{"Jane Example", "John Sample"},
	}
}

func legacyBoundCommonMetadataJSON(data map[string]any) {
	for legacyCommonMetadataJSONSize(data) > commonMetadataJSONBudget {
		removed := false
		for _, key := range commonMetadataListKeys {
			values, ok := data[key].([]string)
			if !ok || len(values) == 0 {
				continue
			}
			if len(values) == 1 {
				delete(data, key)
			} else {
				data[key] = values[:len(values)-1]
			}
			removed = true
			break
		}
		if !removed {
			return
		}
	}
}

func TestBoundCommonMetadataJSONMatchesFullMarshalTrimming(t *testing.T) {
	source := oversizedCommonMetadataData()
	got := cloneCommonMetadataData(source)
	want := cloneCommonMetadataData(source)
	boundCommonMetadataJSON(got)
	legacyBoundCommonMetadataJSON(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("incremental trimming differs from json.Marshal trimming:\ngot  %#v\nwant %#v", got, want)
	}
	wantSize := legacyCommonMetadataJSONSize(got)
	if wantSize > commonMetadataJSONBudget {
		t.Fatalf("trimmed metadata is %d bytes, exceeds %d", wantSize, commonMetadataJSONBudget)
	}
	if gotSize := commonMetadataJSONSize(got); gotSize != wantSize {
		t.Fatalf("incremental size = %d, json.Marshal = %d", gotSize, wantSize)
	}
}

func TestBoundCommonMetadataJSONTrimsListsInPriorityOrder(t *testing.T) {
	hugeList := func(size int) []string {
		values := make([]string, size)
		for i := range values {
			values[i] = strings.Repeat("界", maxCommonMetadataRunes)
		}
		return values
	}
	cases := []struct {
		name string
		data map[string]any
	}{
		{"author first", map[string]any{"author": hugeList(50), "subjects": hugeList(2), "tags": hugeList(2)}},
		{"subjects after author", map[string]any{"author": hugeList(1), "subjects": hugeList(50), "tags": hugeList(50)}},
		{"tags late", map[string]any{"author": hugeList(1), "subjects": hugeList(1), "tags": hugeList(50), "country": hugeList(50)}},
		{"persons last", map[string]any{"author": hugeList(50), "subjects": hugeList(50), "tags": hugeList(50), "country": hugeList(50), "place": hugeList(50), "persons": []string{"Jane Example", "John Sample"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := cloneCommonMetadataData(tc.data)
			want := cloneCommonMetadataData(tc.data)
			boundCommonMetadataJSON(got)
			legacyBoundCommonMetadataJSON(want)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("trimmed data differs from json.Marshal baseline:\ngot  %#v\nwant %#v", got, want)
			}
			if gotSize := commonMetadataJSONSize(got); gotSize > commonMetadataJSONBudget {
				t.Fatalf("trimmed metadata is %d bytes", gotSize)
			}
		})
	}
}

var (
	benchmarkStringSink string
	benchmarkIntSink    int
	benchmarkMapSink    map[string]any
)

func BenchmarkBoundedStringFastPath(b *testing.B) {
	value := strings.Repeat("a", maxCommonMetadataRunes)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		benchmarkStringSink = boundedString(value, maxCommonMetadataRunes)
	}
}

func BenchmarkBoundedStringFastPathLegacy(b *testing.B) {
	value := strings.Repeat("a", maxCommonMetadataRunes)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		benchmarkStringSink = legacyBoundedString(value, maxCommonMetadataRunes)
	}
}

func BenchmarkBoundedStringTruncate(b *testing.B) {
	value := strings.Repeat("界", maxCommonMetadataRunes+50)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		benchmarkStringSink = boundedString(value, maxCommonMetadataRunes)
	}
}

func BenchmarkBoundedStringTruncateLegacy(b *testing.B) {
	value := strings.Repeat("界", maxCommonMetadataRunes+50)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		benchmarkStringSink = legacyBoundedString(value, maxCommonMetadataRunes)
	}
}

func BenchmarkCommonMetadataJSONSize(b *testing.B) {
	data := oversizedCommonMetadataData()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		benchmarkIntSink = commonMetadataJSONSize(data)
	}
}

func BenchmarkCommonMetadataJSONSizeMarshal(b *testing.B) {
	data := oversizedCommonMetadataData()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		benchmarkIntSink = legacyCommonMetadataJSONSize(data)
	}
}

func BenchmarkBoundCommonMetadataJSON(b *testing.B) {
	source := oversizedCommonMetadataData()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		data := cloneCommonMetadataData(source)
		b.StartTimer()
		boundCommonMetadataJSON(data)
		benchmarkMapSink = data
	}
}

func BenchmarkBoundCommonMetadataJSONLegacy(b *testing.B) {
	source := oversizedCommonMetadataData()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		data := cloneCommonMetadataData(source)
		b.StartTimer()
		legacyBoundCommonMetadataJSON(data)
		benchmarkMapSink = data
	}
}
