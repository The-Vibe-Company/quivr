package quivrplugin

import (
	"bytes"
	"encoding/json"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"
)

var manifestPerfIntSink int

// manifestPerfLegacyCompactLen is the pre-optimization reference: a temporary
// buffer and json.Compact, falling back to the raw length on invalid JSON.
func manifestPerfLegacyCompactLen(raw json.RawMessage) int {
	if len(raw) == 0 {
		return 0
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return len(raw)
	}
	return buf.Len()
}

// manifestPerfLegacyCompareVersions is the pre-optimization reference:
// strings.Split and strconv.Atoi with errors discarded.
func manifestPerfLegacyCompareVersions(a, b string) int {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < 3; i++ {
		x, _ := strconv.Atoi(as[i])
		y, _ := strconv.Atoi(bs[i])
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	return 0
}

func manifestPerfCompactCases() []json.RawMessage {
	return []json.RawMessage{
		nil,
		{},
		[]byte("null"),
		[]byte("true"),
		[]byte("false"),
		[]byte("0"),
		[]byte("-12.5e+3"),
		[]byte(`"plain"`),
		[]byte(`"space tab\tcarriage\rreturn\nand \\\"quote\\\" stay"`),
		[]byte(`{"a":1,"b":[true,false,null],"c":"x y"}`),
		[]byte(" \t\r\n {\n \"a\" : [ 1 , 2 , \"3 4\" ] , \"b\" : { \"c\" : \"\\\\\" } } \t\r\n "),
		[]byte("{\n  \"unicode\": \"\\u00e9 \u2028 \\\\ \\\"\",\n  \"escaped\": \"a\\\\\\\"b\"\n}\n"),
		[]byte("[ 1, 2, 3 ]"),
		[]byte("{\"nested\":[[[{\"x\":\"keep  spaces\"}]]]}"),
		[]byte("   "),
		[]byte("\n\t\r"),
		[]byte(`{"a": 1} trailing`),
		[]byte(`{"a": }`),
		[]byte(`[1,]`),
		[]byte(`"unterminated`),
		[]byte(`"\q"`),
		[]byte(`{"a":01}`),
		[]byte(`{"a" 1}`),
		[]byte("{\"a\":\"bad\nnewline\"}"),
		[]byte(`{"a": 1}{"b": 2}`),
	}
}

func TestManifestPerfCompactLenParity(t *testing.T) {
	for _, raw := range manifestPerfCompactCases() {
		want := manifestPerfLegacyCompactLen(raw)
		if got := compactLen(raw); got != want {
			t.Fatalf("compactLen(%q) = %d, want %d", raw, got, want)
		}
	}
}

func TestManifestPerfCompactLenRandomParity(t *testing.T) {
	const alphabet = "{}[],:\"0123456789truefalsn-+.eE \t\r\n\\uabcxyz\x00\x7f\xff"
	rng := rand.New(rand.NewPCG(34900, 4641))
	for range 5000 {
		raw := make([]byte, rng.IntN(96))
		for j := range raw {
			raw[j] = alphabet[rng.IntN(len(alphabet))]
		}
		want := manifestPerfLegacyCompactLen(raw)
		if got := compactLen(raw); got != want {
			t.Fatalf("compactLen(%q) = %d, want %d", raw, got, want)
		}
	}
}

func TestManifestPerfCompactLenDoesNotAllocate(t *testing.T) {
	compact := []byte(`{"a":1,"b":[true,false,null],"c":"x y"}`)
	pretty := []byte(" \n {\n  \"a\" : [ 1 , 2 , \"3 4\" ] ,\n  \"b\" : { \"c\" : \"\\\\\" }\n } \t ")
	for _, tc := range []struct {
		name string
		raw  json.RawMessage
	}{
		{"compact", compact},
		{"pretty", pretty},
		{"invalid", []byte(`{"a": }`)},
	} {
		want := manifestPerfLegacyCompactLen(tc.raw)
		if allocs := testing.AllocsPerRun(1000, func() {
			manifestPerfIntSink = compactLen(tc.raw)
		}); allocs != 0 {
			t.Fatalf("%s compactLen allocated %v times, want 0", tc.name, allocs)
		}
		if manifestPerfIntSink != want {
			t.Fatalf("%s compactLen = %d, want %d", tc.name, manifestPerfIntSink, want)
		}
	}
}

func TestManifestPerfCompareVersionsParity(t *testing.T) {
	versions := []string{
		"0.0.0", "0.0.1", "0.1.0", "0.2.0", "0.10.0", "0.23.0", "1.0.0", "2.25.6",
		"00.01.002", "01.2.3", "1.02.3", "1.2.03", "+1.2.3", "-1.2.3", "1.-2.3",
		"1.2.3-alpha", "1.2.3-alpha.1", "1.2.3+build", "1.2.3-rc.1+build.7",
		"1.2.3.4", "1..3", ".2.3", "1.2.", "x.y.z", " 1.2.3", "1. 2.3", "999999999999999999999.2.3",
	}
	for _, a := range versions {
		for _, b := range versions {
			want := manifestPerfLegacyCompareVersions(a, b)
			if got := compareVersions(a, b); got != want {
				t.Fatalf("compareVersions(%q, %q) = %d, want %d", a, b, got, want)
			}
		}
	}
}

func TestManifestPerfCompareVersionsRandomParity(t *testing.T) {
	components := []string{
		"", "0", "00", "000", "1", "01", "2", "9", "10", "23", "99",
		"+1", "-1", "3-alpha", "3-rc.1", "3+build", "3-rc.1+build.7", "x", " 1", "1 ",
		"999999999999999999999",
	}
	rng := rand.New(rand.NewPCG(34900, 34901))
	version := func() string {
		parts := make([]string, 3+rng.IntN(2))
		for i := range parts {
			parts[i] = components[rng.IntN(len(components))]
		}
		return strings.Join(parts, ".")
	}
	for i := range 5000 {
		a, b := version(), version()
		want := manifestPerfLegacyCompareVersions(a, b)
		if got := compareVersions(a, b); got != want {
			t.Fatalf("case %d: compareVersions(%q, %q) = %d, want %d", i, a, b, got, want)
		}
	}
}

func TestManifestPerfCompareVersionsDoesNotAllocate(t *testing.T) {
	const a, b = "0.23.0", "0.18.0"
	if allocs := testing.AllocsPerRun(1000, func() {
		manifestPerfIntSink = compareVersions(a, b)
	}); allocs != 0 {
		t.Fatalf("compareVersions allocated %v times, want 0", allocs)
	}
	if want := manifestPerfLegacyCompareVersions(a, b); manifestPerfIntSink != want {
		t.Fatalf("compareVersions = %d, want %d", manifestPerfIntSink, want)
	}
}

func BenchmarkManifestPerfCompactLenPaired(b *testing.B) {
	raw := json.RawMessage(" \n {\n  \"a\" : [ 1 , 2 , \"3 4\" ] ,\n  \"b\" : { \"c\" : \"\\\\\" }\n } \t ")
	b.Run("current", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			manifestPerfIntSink = compactLen(raw)
		}
	})
	b.Run("legacy", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			manifestPerfIntSink = manifestPerfLegacyCompactLen(raw)
		}
	})
}

func BenchmarkManifestPerfCompareVersionsPaired(b *testing.B) {
	const a, bVersion = "0.23.0", "0.18.0"
	b.Run("current", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			manifestPerfIntSink = compareVersions(a, bVersion)
		}
	})
	b.Run("legacy", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			manifestPerfIntSink = manifestPerfLegacyCompareVersions(a, bVersion)
		}
	})
}
