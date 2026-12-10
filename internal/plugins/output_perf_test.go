package plugins

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// outputPerfManifest declares schemas that exercise number handling (integer,
// minimum, multipleOf, const, enum, uniqueItems), nested objects and arrays,
// a version that does not compile, and namespaces needing pointer escapes.
func outputPerfManifest(pluginAPI string) *Manifest {
	return &Manifest{
		ID:            "acme.perf",
		Version:       "1.0.0",
		Compatibility: Compatibility{Engine: ">=0.1.0", PluginAPI: pluginAPI},
		Extensions: map[string]map[string]json.RawMessage{
			"acme.stats": {
				"1": json.RawMessage(`{"type":"object","additionalProperties":false,"required":["pages"],
					"properties":{"pages":{"type":"integer","minimum":0},"ratio":{"type":"number","multipleOf":0.1},
					"big":{"type":"number","maximum":1e300},"one":{"const":1},"pick":{"enum":[1,2.5,1e20,"x"]},
					"tags":{"type":"array","uniqueItems":true},"name":{"type":"string","maxLength":4,"pattern":"^[a-z]*$"},
					"nested":{"type":"object","properties":{"deep":{"type":"array","items":{"type":"integer"}}}},
					"maybe":{"type":["null","boolean"]}}}`),
				"broken": json.RawMessage(`{"type":5}`),
			},
			"acme.notes":  {"1": json.RawMessage(`{"type":"object"}`)},
			"acme/odd~ns": {"1": json.RawMessage(`{"type":"object","required":["x"]}`)},
		},
	}
}

// legacyValidate is the validator before this change, kept verbatim as the
// parity reference: marshal ext.Data, then decode it with json.Number.
func legacyValidate(d *declaredExtensions, exts content.Extensions) error {
	namespaces := make([]string, 0, len(exts))
	for ns := range exts {
		namespaces = append(namespaces, ns)
	}
	sort.Strings(namespaces)
	for _, ns := range namespaces {
		ext := exts[ns]
		path := "/" + pointerToken(ns)
		versions, ok := d.schemas[ns]
		if !ok {
			return &Violation{Kind: content.ErrUnsupported, Code: CodeUndeclaredNamespace, Path: path,
				Detail: fmt.Sprintf("extension namespace %q is not declared by plugin %q; declare it under extensions in quivr-plugin.yaml", ns, d.plugin)}
		}
		schema, ok := versions[ext.SchemaVersion]
		if !ok {
			detail := fmt.Sprintf("schema version %q of %q is not declared", ext.SchemaVersion, ns)
			if err := d.errs[ns+"\x00"+ext.SchemaVersion]; err != nil {
				detail = fmt.Sprintf("schema version %q of %q does not compile: %v", ext.SchemaVersion, ns, err)
			}
			return &Violation{Kind: content.ErrUnsupported, Code: CodeUndeclaredSchemaVersion, Path: path + "/schema_version", Detail: detail}
		}
		data, err := json.Marshal(ext.Data)
		if err != nil {
			return &Violation{Kind: content.ErrInvalid, Code: CodeInvalidExtension, Path: path + "/data", Detail: err.Error()}
		}
		if string(data) == "null" {
			data = []byte("{}")
		}
		if containsNUL(ext.Data) {
			return &Violation{Kind: content.ErrInvalid, Code: CodeInvalidExtension, Path: path + "/data",
				Detail: fmt.Sprintf("%q data contains a NUL character, which the engine cannot store", ns)}
		}
		instance, err := decodeInstance(data)
		if err == nil {
			err = schema.Validate(instance)
		}
		if err != nil {
			detail := err.Error()
			var verr *jsonschema.ValidationError
			if errors.As(err, &verr) {
				if leaves := leafIssues(verr, CodeInvalidExtension, ""); len(leaves) > 0 {
					detail = fmt.Sprintf("at %s: %s", orRoot(leaves[0].Path), leaves[0].Message)
				}
			}
			return &Violation{Kind: content.ErrInvalid, Code: CodeInvalidExtension, Path: path + "/data",
				Detail: fmt.Sprintf("%q data does not match its declared schema version %q: %s", ns, ext.SchemaVersion, detail)}
		}
		if _, ok := ext.Data[commonMetadataPersons]; ok && d.noPersons && ns == content.CommonMetadataNamespace {
			return &Violation{Kind: content.ErrInvalid, Code: CodeInvalidExtension, Path: path + "/data/" + commonMetadataPersons,
				Detail: fmt.Sprintf("%q persons requires a plugin_api range admitting only Plugin API %s or later; plugin %q declares %q",
					ns, FeatureSince(FeatureDepictedPersons), d.plugin, d.pluginAPI)}
		}
	}
	return nil
}

// legacyExtensionsKey and legacyNewDeclaredExtensions are the cache before
// this change: a Mutex and the canonical JSON of the declared schemas.
func legacyExtensionsKey(m *Manifest) ([sha256.Size]byte, bool) {
	h := sha256.New()
	if m == nil {
		h.Write([]byte{0})
	} else {
		declared, err := json.Marshal(m.Extensions)
		if err != nil {
			return [sha256.Size]byte{}, false
		}
		id, _ := json.Marshal(m.ID)
		pluginAPI, _ := json.Marshal(m.Compatibility.PluginAPI)
		h.Write([]byte{1})
		h.Write(id)
		h.Write(pluginAPI)
		h.Write(declared)
	}
	var key [sha256.Size]byte
	h.Sum(key[:0])
	return key, true
}

var legacyCompiled = struct {
	sync.Mutex
	byKey map[[sha256.Size]byte]*declaredExtensions
}{byKey: map[[sha256.Size]byte]*declaredExtensions{}}

func legacyNewDeclaredExtensions(m *Manifest) *declaredExtensions {
	key, ok := legacyExtensionsKey(m)
	if !ok {
		return compileDeclaredExtensions(m)
	}
	legacyCompiled.Lock()
	d, hit := legacyCompiled.byKey[key]
	legacyCompiled.Unlock()
	if hit {
		return d
	}
	d = compileDeclaredExtensions(m)
	legacyCompiled.Lock()
	legacyCompiled.byKey[key] = d
	legacyCompiled.Unlock()
	return d
}

// decodedExtensions decodes extensions exactly as normalizer output does.
func decodedExtensions(t testing.TB, raw string) content.Extensions {
	t.Helper()
	var exts content.Extensions
	if err := json.Unmarshal([]byte(raw), &exts); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return exts
}

func one(ns, version string, data map[string]any) content.Extensions {
	return content.Extensions{ns: {SchemaVersion: version, Data: data}}
}

func sameViolation(t *testing.T, name string, got, want error) {
	t.Helper()
	if (got == nil) != (want == nil) {
		t.Fatalf("%s: got %v, want %v", name, got, want)
	}
	if got == nil {
		return
	}
	var g, w *Violation
	if !errors.As(got, &g) || !errors.As(want, &w) {
		t.Fatalf("%s: not violations: %T %T", name, got, want)
	}
	if !reflect.DeepEqual(*g, *w) {
		t.Fatalf("%s:\n got  %+v\n want %+v", name, *g, *w)
	}
}

// TestDeclaredExtensionsValidateParity proves the direct path reports exactly
// what the marshal/decode round trip reported: the same code, path, kind and
// message, for JSON-decoded data and for arbitrary Go values alike.
func TestDeclaredExtensionsValidateParity(t *testing.T) {
	decoded := map[string]string{
		"valid":                  `{"acme.stats":{"schema_version":"1","data":{"pages":3,"ratio":0.3,"one":1,"pick":1e20,"tags":[1,"1",[1],{"a":1}],"name":"ab","nested":{"deep":[1,2,3.0]},"maybe":null}}}`,
		"integer as 3.0":         `{"acme.stats":{"schema_version":"1","data":{"pages":3.0}}}`,
		"integer as 1e3":         `{"acme.stats":{"schema_version":"1","data":{"pages":1e3}}}`,
		"non-integer":            `{"acme.stats":{"schema_version":"1","data":{"pages":1.5}}}`,
		"below minimum":          `{"acme.stats":{"schema_version":"1","data":{"pages":-1}}}`,
		"huge below minimum":     `{"acme.stats":{"schema_version":"1","data":{"pages":-1e21}}}`,
		"multipleOf ok":          `{"acme.stats":{"schema_version":"1","data":{"pages":0,"ratio":0.7}}}`,
		"multipleOf failure":     `{"acme.stats":{"schema_version":"1","data":{"pages":0,"ratio":0.75}}}`,
		"maximum":                `{"acme.stats":{"schema_version":"1","data":{"pages":0,"big":1.5e300}}}`,
		"const":                  `{"acme.stats":{"schema_version":"1","data":{"pages":0,"one":1.0000001}}}`,
		"const equal":            `{"acme.stats":{"schema_version":"1","data":{"pages":0,"one":1.0}}}`,
		"enum":                   `{"acme.stats":{"schema_version":"1","data":{"pages":0,"pick":3}}}`,
		"enum 1e20 spelled out":  `{"acme.stats":{"schema_version":"1","data":{"pages":0,"pick":100000000000000000000}}}`,
		"uniqueItems 1 vs 1.0":   `{"acme.stats":{"schema_version":"1","data":{"pages":0,"tags":[1,1.0]}}}`,
		"uniqueItems many":       `{"acme.stats":{"schema_version":"1","data":{"pages":0,"tags":[1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,2e0]}}}`,
		"string too long":        `{"acme.stats":{"schema_version":"1","data":{"pages":0,"name":"éééééé"}}}`,
		"pattern":                `{"acme.stats":{"schema_version":"1","data":{"pages":0,"name":"A"}}}`,
		"nested item":            `{"acme.stats":{"schema_version":"1","data":{"pages":0,"nested":{"deep":[1,"2"]}}}}`,
		"type list":              `{"acme.stats":{"schema_version":"1","data":{"pages":0,"maybe":0}}}`,
		"additional property":    `{"acme.stats":{"schema_version":"1","data":{"pages":0,"extra":true}}}`,
		"missing required":       `{"acme.stats":{"schema_version":"1","data":{}}}`,
		"null data":              `{"acme.stats":{"schema_version":"1","data":null}}`,
		"absent data":            `{"acme.notes":{"schema_version":"1"}}`,
		"NUL in value":           `{"acme.notes":{"schema_version":"1","data":{"a":["x\u0000y"]}}}`,
		"NUL in key":             `{"acme.notes":{"schema_version":"1","data":{"a":{"k\u0000":1}}}}`,
		"NUL beats schema error": `{"acme.stats":{"schema_version":"1","data":{"pages":-1,"name":"\u0000"}}}`,
		"undeclared namespace":   `{"acme.unknown":{"schema_version":"1","data":{}}}`,
		"undeclared version":     `{"acme.stats":{"schema_version":"9","data":{}}}`,
		"version not compiling":  `{"acme.stats":{"schema_version":"broken","data":{}}}`,
		"escaped namespace":      `{"acme/odd~ns":{"schema_version":"1","data":{"y":1}}}`,
		"escaped namespace NUL":  `{"acme/odd~ns":{"schema_version":"1","data":{"x":"\u0000"}}}`,
		"first sorted wins":      `{"acme.stats":{"schema_version":"1","data":{"pages":-1}},"acme.notes":{"schema_version":"9"},"acme.zzz":{"schema_version":"1"}}`,
		"later namespace fails":  `{"acme.notes":{"schema_version":"1","data":{}},"acme.stats":{"schema_version":"1","data":{"pages":-1}}}`,
		"many valid namespaces":  `{"acme.notes":{"schema_version":"1","data":{"a":[1,{"b":null}]}},"acme.stats":{"schema_version":"1","data":{"pages":1}},"quivr.metadata":{"schema_version":"1","data":{"language":"en"}}}`,
		"common metadata":        `{"quivr.metadata":{"schema_version":"1","data":{"language":"en","source_type":"image"}}}`,
		"common metadata bad":    `{"quivr.metadata":{"schema_version":"1","data":{"language":5}}}`,
		"persons":                `{"quivr.metadata":{"schema_version":"1","data":{"source_type":"image","persons":["Jane Example"]}}}`,
		"persons invalid":        `{"quivr.metadata":{"schema_version":"1","data":{"persons":[{"name":"Jane"}]}}}`,
		"persons too many":       `{"quivr.metadata":{"schema_version":"1","data":{"persons":[` + strings.Repeat(`"x",`, 32) + `"x"]}}}`,
	}
	type goCase struct {
		name string
		exts content.Extensions
	}
	nan := math.NaN()
	goCases := []goCase{
		{"nil data", one("acme.stats", "1", nil)},
		{"empty data", one("acme.notes", "1", map[string]any{})},
		{"nil data, no schema match", one("acme/odd~ns", "1", nil)},
		{"int", one("acme.stats", "1", map[string]any{"pages": 3})},
		{"negative int", one("acme.stats", "1", map[string]any{"pages": -3})},
		{"float32", one("acme.stats", "1", map[string]any{"pages": 0, "ratio": float32(0.1)})},
		{"uint8", one("acme.stats", "1", map[string]any{"pages": uint8(7)})},
		{"[]string", one("acme.stats", "1", map[string]any{"pages": 0, "tags": []string{"a", "a"}})},
		{"map[string]string", one("acme.notes", "1", map[string]any{"a": map[string]string{"b": "c"}})},
		{"struct", one("acme.notes", "1", map[string]any{"a": struct{ B int }{1}})},
		{"nested nil map", one("acme.stats", "1", map[string]any{"pages": 0, "nested": map[string]any(nil)})},
		{"nested nil slice", one("acme.stats", "1", map[string]any{"pages": 0, "tags": []any(nil)})},
		{"NaN", one("acme.stats", "1", map[string]any{"pages": nan})},
		{"Inf", one("acme.notes", "1", map[string]any{"a": []any{math.Inf(-1)}})},
		{"NaN beats NUL", one("acme.notes", "1", map[string]any{"a": "\x00", "b": []any{nan}})},
		{"channel", one("acme.notes", "1", map[string]any{"a": make(chan int)})},
		{"json.Number", one("acme.stats", "1", map[string]any{"pages": json.Number("12")})},
		{"json.Number exponent", one("acme.stats", "1", map[string]any{"pages": json.Number("-1E+2")})},
		{"json.Number empty", one("acme.stats", "1", map[string]any{"pages": json.Number("")})},
		{"json.Number malformed", one("acme.stats", "1", map[string]any{"pages": json.Number("12abc")})},
		{"json.Number leading zero", one("acme.stats", "1", map[string]any{"pages": json.Number("012")})},
		{"json.Number dangling", one("acme.stats", "1", map[string]any{"pages": json.Number("1e")})},
		{"invalid UTF-8 value", one("acme.stats", "1", map[string]any{"pages": 0, "name": "a\xffb"})},
		{"invalid UTF-8 key", one("acme.notes", "1", map[string]any{"\xff": 1})},
		{"invalid UTF-8 nested key", one("acme.notes", "1", map[string]any{"a": map[string]any{"\xfe": 1}})},
		{"raw message", one("acme.notes", "1", map[string]any{"a": json.RawMessage(`{"b":1}`)})},
		{"top-level NUL key", one("acme.notes", "1", map[string]any{"\x00": true})},
		{"float64 -0", one("acme.stats", "1", map[string]any{"pages": math.Copysign(0, -1)})},
		{"float64 tiny", one("acme.stats", "1", map[string]any{"pages": 0, "ratio": 1e-7})},
		{"persons as []string", one(content.CommonMetadataNamespace, "1", map[string]any{"persons": []string{"Jane"}})},
	}
	for _, api := range []string{">=0.1.0 <0.2.0", ">=0.25.0 <0.26.0", ">=0.24.0 <0.26.0"} {
		d := compileDeclaredExtensions(outputPerfManifest(api))
		run := func(name string, exts content.Extensions) {
			t.Run(api+"/"+name, func(t *testing.T) {
				want := legacyValidate(d, exts)
				got := d.Validate(context.Background(), exts)
				sameViolation(t, name, got, want)
			})
		}
		for name, raw := range decoded {
			run(name, decodedExtensions(t, raw))
		}
		for _, c := range goCases {
			run(c.name, c.exts)
		}
		run("empty extensions", content.Extensions{})
		run("nil extensions", nil)
	}
	// A nil manifest only knows common metadata.
	d := compileDeclaredExtensions(nil)
	for name, raw := range decoded {
		exts := decodedExtensions(t, raw)
		sameViolation(t, "nil manifest/"+name, d.Validate(context.Background(), exts), legacyValidate(d, exts))
	}
}

// Some outcomes are pinned outright, not only relative to the old path.
func TestDeclaredExtensionsValidatePinned(t *testing.T) {
	d := compileDeclaredExtensions(outputPerfManifest(">=0.1.0 <0.2.0"))
	for _, tc := range []struct {
		name, raw, code, path, detail string
	}{
		{"accepts", `{"acme.stats":{"schema_version":"1","data":{"pages":3.0}}}`, "", "", ""},
		{"NUL", `{"acme/odd~ns":{"schema_version":"1","data":{"x":"\u0000"}}}`, CodeInvalidExtension, "/acme~1odd~0ns/data", "NUL character"},
		{"namespace", `{"acme.zzz":{"schema_version":"1"},"acme.aaa":{"schema_version":"1"}}`, CodeUndeclaredNamespace, "/acme.aaa", `"acme.aaa" is not declared`},
		{"version", `{"acme.stats":{"schema_version":"2"}}`, CodeUndeclaredSchemaVersion, "/acme.stats/schema_version", `"2" of "acme.stats" is not declared`},
		{"broken", `{"acme.stats":{"schema_version":"broken"}}`, CodeUndeclaredSchemaVersion, "/acme.stats/schema_version", "does not compile"},
		{"schema", `{"acme.stats":{"schema_version":"1","data":{"pages":1.5}}}`, CodeInvalidExtension, "/acme.stats/data", "at /pages:"},
		{"null data", `{"acme.stats":{"schema_version":"1","data":null}}`, CodeInvalidExtension, "/acme.stats/data", "at /:"},
		{"persons gated", `{"quivr.metadata":{"schema_version":"1","data":{"persons":["Jane"]}}}`, CodeInvalidExtension, "/quivr.metadata/data/persons", "requires a plugin_api range"},
	} {
		err := d.Validate(context.Background(), decodedExtensions(t, tc.raw))
		if tc.code == "" {
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			continue
		}
		var v *Violation
		if !errors.As(err, &v) || v.Code != tc.code || v.Path != tc.path || !strings.Contains(v.Detail, tc.detail) {
			t.Fatalf("%s: got %+v, want %s at %s mentioning %q", tc.name, v, tc.code, tc.path, tc.detail)
		}
	}
	if pure, _ := jsonSafeObject(map[string]any{"a": []any{1.0, "x", nil, true, map[string]any{}, json.Number("1")}}); !pure {
		t.Fatal("decoded JSON values must take the direct path")
	}
	for _, s := range []string{"0", "-0", "1.5", "1e9", "1E-9", "-12.5e+3"} {
		if !validJSONNumber(s) || !json.Valid([]byte(s)) {
			t.Fatalf("%q should be a JSON number", s)
		}
	}
	for _, s := range []string{"", "-", "01", "1.", ".5", "1e", "1e+", "+1", "1 ", "NaN", "0x1"} {
		if validJSONNumber(s) {
			t.Fatalf("%q should not be a JSON number", s)
		}
	}
}

// The validator check itself does not allocate for decoded JSON data.
func TestJSONSafeObjectDoesNotAllocate(t *testing.T) {
	data := decodedExtensions(t, `{"a":{"schema_version":"1","data":{"x":[1,"y",{"z":null,"w":true}],"v":2.5}}}`)["a"].Data
	if n := testing.AllocsPerRun(100, func() { jsonSafeObject(data) }); n != 0 {
		t.Fatalf("jsonSafeObject allocates %v times", n)
	}
}

// The cache key changes with everything a compiled validator depends on and
// with nothing else.
func TestExtensionsKey(t *testing.T) {
	base := outputPerfManifest(">=0.1.0 <0.2.0")
	key := extensionsKey(base)
	if key != extensionsKey(outputPerfManifest(">=0.1.0 <0.2.0")) {
		t.Fatal("equal manifests must share a key")
	}
	if extensionsKey(nil) == extensionsKey(&Manifest{}) {
		t.Fatal("no manifest and an empty manifest must differ")
	}
	variants := map[string]func(m *Manifest){
		"id":         func(m *Manifest) { m.ID = "acme.other" },
		"plugin_api": func(m *Manifest) { m.Compatibility.PluginAPI = ">=0.25.0 <0.26.0" },
		"schema":     func(m *Manifest) { m.Extensions["acme.notes"]["1"] = json.RawMessage(`{"type":"array"}`) },
		"version":    func(m *Manifest) { m.Extensions["acme.notes"]["2"] = json.RawMessage(`{"type":"object"}`) },
		"namespace":  func(m *Manifest) { m.Extensions["acme.more"] = map[string]json.RawMessage{} },
		"moved version": func(m *Manifest) {
			m.Extensions["acme.notes"]["11"] = m.Extensions["acme.notes"]["1"]
			delete(m.Extensions["acme.notes"], "1")
		},
		"id/api boundary": func(m *Manifest) { m.ID, m.Compatibility.PluginAPI = m.ID+">=0.1.0", " <0.2.0" },
	}
	seen := map[[sha256.Size]byte]string{key: "base"}
	for name, mutate := range variants {
		m := outputPerfManifest(">=0.1.0 <0.2.0")
		mutate(m)
		k := extensionsKey(m)
		if prev, dup := seen[k]; dup {
			t.Fatalf("%s shares a key with %s", name, prev)
		}
		seen[k] = name
	}
	// A cache hit returns the same compiled validator.
	if newDeclaredExtensions(base) != newDeclaredExtensions(outputPerfManifest(">=0.1.0 <0.2.0")) {
		t.Fatal("equal manifests must share a compiled validator")
	}
}

// Concurrent lookups and compiles are race-free (run with -race).
func TestNewDeclaredExtensionsConcurrent(t *testing.T) {
	exts := decodedExtensions(t, `{"acme.stats":{"schema_version":"1","data":{"pages":1}}}`)
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m := outputPerfManifest(fmt.Sprintf(">=0.%d.0 <0.99.0", i%4+1))
			for range 50 {
				if err := newDeclaredExtensions(m).Validate(context.Background(), exts); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

const benchExtensions = `{
	"acme.stats":{"schema_version":"1","data":{"pages":3,"ratio":0.3,"name":"ab","tags":["a","b","c"],"nested":{"deep":[1,2,3,4,5,6,7,8]}}},
	"acme.notes":{"schema_version":"1","data":{"title":"A note","body":"Some longer body text for the note.","refs":[{"id":"x1","score":0.5},{"id":"x2","score":0.25}]}},
	"quivr.metadata":{"schema_version":"1","data":{"language":"en","source_type":"image"}}}`

// BenchmarkDeclaredExtensionsValidate pairs the marshal/decode round trip
// (legacy) with direct validation of decoded data (direct).
func BenchmarkDeclaredExtensionsValidate(b *testing.B) {
	d := compileDeclaredExtensions(outputPerfManifest(">=0.25.0 <0.26.0"))
	cases := map[string]content.Extensions{
		"three": decodedExtensions(b, benchExtensions),
		"one":   decodedExtensions(b, `{"acme.notes":{"schema_version":"1","data":{"title":"A note","refs":[{"id":"x1","score":0.5}]}}}`),
	}
	for _, name := range []string{"one", "three"} {
		exts := cases[name]
		b.Run(name+"/legacy", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if err := legacyValidate(d, exts); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(name+"/direct", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if err := d.Validate(context.Background(), exts); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkNewDeclaredExtensions pairs the cached lookup before (Mutex,
// json.Marshal of every declared schema) and after (RWMutex, raw bytes).
func BenchmarkNewDeclaredExtensions(b *testing.B) {
	m := outputPerfManifest(">=0.25.0 <0.26.0")
	b.Run("legacy", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			legacyNewDeclaredExtensions(m)
		}
	})
	b.Run("direct", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			newDeclaredExtensions(m)
		}
	})
	b.Run("legacy-parallel", func(b *testing.B) {
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				legacyNewDeclaredExtensions(m)
			}
		})
	})
	b.Run("direct-parallel", func(b *testing.B) {
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				newDeclaredExtensions(m)
			}
		})
	})
}
