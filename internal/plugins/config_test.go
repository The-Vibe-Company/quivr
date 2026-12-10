package plugins_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/plugins"
)

func TestValidateConfigurationAgainstTheManifestSchema(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(fixtures, "manifests/valid/full.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	m := plugins.Validate(raw).Manifest
	if issues := plugins.ValidateConfiguration(m, []byte(`{"max_pages": 3, "keep_blob_part": true}`)); len(issues) != 0 {
		t.Fatalf("valid configuration rejected: %+v", issues)
	}
	issues := plugins.ValidateConfiguration(m, []byte(`{"max_pages": 0, "unknown": 1}`))
	if !reflect.DeepEqual(codes(issues), []string{plugins.CodeInvalidConfiguration}) || len(issues) != 2 {
		t.Fatalf("issues %+v", issues)
	}
	paths := []string{issues[0].Path, issues[1].Path}
	sort.Strings(paths)
	if !reflect.DeepEqual(paths, []string{"/configuration", "/configuration/max_pages"}) {
		t.Fatalf("paths %v: %+v", paths, issues)
	}
	if issues := plugins.ValidateConfiguration(m, []byte(`[]`)); len(issues) != 1 {
		t.Fatalf("non-object accepted: %+v", issues)
	}
	minimal, err := os.ReadFile(filepath.Join(fixtures, "manifests/valid/minimal.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if issues := plugins.ValidateConfiguration(plugins.Validate(minimal).Manifest, []byte(`{"anything": true}`)); len(issues) != 0 {
		t.Fatalf("manifest without a configuration schema must accept any object: %+v", issues)
	}
}

func TestValidateConfigurationSchemaErrorsAndChanges(t *testing.T) {
	t.Run("nested pointer paths preserved across calls", func(t *testing.T) {
		m := &plugins.Manifest{
			ID:      "acme.nested",
			Version: "1.0.0",
			Configuration: &plugins.Configuration{
				Schema: json.RawMessage(`{
					"type": "object",
					"additionalProperties": false,
					"required": ["nested"],
					"properties": {
						"nested": {
							"type": "object",
							"additionalProperties": false,
							"required": ["limit"],
							"properties": {
								"limit": {"type": "integer", "minimum": 1}
							}
						}
					}
				}`),
			},
		}
		bad := []byte(`{"nested": {"limit": 0}, "extra": true}`)
		first := plugins.ValidateConfiguration(m, bad)
		second := plugins.ValidateConfiguration(m, bad)
		if !reflect.DeepEqual(first, second) {
			t.Fatalf("repeated validation differed:\nfirst:  %+v\nsecond: %+v", first, second)
		}
		if !reflect.DeepEqual(codes(first), []string{plugins.CodeInvalidConfiguration}) || len(first) != 2 {
			t.Fatalf("issues %+v", first)
		}
		paths := []string{first[0].Path, first[1].Path}
		sort.Strings(paths)
		if !reflect.DeepEqual(paths, []string{"/configuration", "/configuration/nested/limit"}) {
			t.Fatalf("paths %v: %+v", paths, first)
		}
		if issues := plugins.ValidateConfiguration(m, []byte(`not-json`)); len(issues) != 1 || issues[0].Code != plugins.CodeInvalidConfiguration || issues[0].Path != "/configuration" || !strings.HasPrefix(issues[0].Message, "not JSON: ") {
			t.Fatalf("invalid json config: %+v", issues)
		}
	})

	t.Run("invalid config schemas return exact cached issues", func(t *testing.T) {
		cases := []struct {
			name   string
			schema json.RawMessage
		}{
			{"malformed JSON", json.RawMessage(`{`)},
			{"empty schema", json.RawMessage(``)},
			{"invalid schema keyword type", json.RawMessage(`{"type": 123}`)},
			{"external schema ref", json.RawMessage(`{"$ref": "https://example.invalid/ext.json"}`)},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				m := &plugins.Manifest{
					ID:            "acme.bad-schema",
					Version:       "1.0.0",
					Configuration: &plugins.Configuration{Schema: tc.schema},
				}
				first := plugins.ValidateConfiguration(m, []byte(`{}`))
				second := plugins.ValidateConfiguration(m, []byte(`{}`))
				if len(first) != 1 || first[0].Code != plugins.CodeInvalidConfigSchema || first[0].Path != "/configuration/schema" || first[0].Message == "" {
					t.Fatalf("first issues: %+v", first)
				}
				if !reflect.DeepEqual(first, second) {
					t.Fatalf("repeated invalid schema differed:\nfirst:  %+v\nsecond: %+v", first, second)
				}
			})
		}
	})

	t.Run("reloaded manifest with changed schema under same identity", func(t *testing.T) {
		strict := &plugins.Manifest{
			ID:      "acme.reload",
			Version: "1.0.0",
			Configuration: &plugins.Configuration{
				Schema: json.RawMessage(`{"type":"object","properties":{"max_pages":{"type":"integer","minimum":1}},"required":["max_pages"]}`),
			},
		}
		relaxed := &plugins.Manifest{
			ID:      "acme.reload",
			Version: "1.0.0",
			Configuration: &plugins.Configuration{
				Schema: json.RawMessage(`{"type":"object","properties":{"max_pages":{"type":"integer","minimum":0}},"required":["max_pages"]}`),
			},
		}
		strictAgain := &plugins.Manifest{
			ID:      "acme.reload",
			Version: "1.0.0",
			Configuration: &plugins.Configuration{
				Schema: json.RawMessage(`{"type":"object","properties":{"max_pages":{"type":"integer","minimum":1}},"required":["max_pages"]}`),
			},
		}
		cfg := []byte(`{"max_pages": 0}`)
		if issues := plugins.ValidateConfiguration(strict, cfg); len(issues) != 1 || issues[0].Code != plugins.CodeInvalidConfiguration || issues[0].Path != "/configuration/max_pages" {
			t.Fatalf("strict: %+v", issues)
		}
		if issues := plugins.ValidateConfiguration(relaxed, cfg); len(issues) != 0 {
			t.Fatalf("relaxed: %+v", issues)
		}
		if issues := plugins.ValidateConfiguration(strictAgain, cfg); len(issues) != 1 || issues[0].Code != plugins.CodeInvalidConfiguration || issues[0].Path != "/configuration/max_pages" {
			t.Fatalf("strictAgain: %+v", issues)
		}
	})
}

func TestValidateConfigurationCacheOverflow(t *testing.T) {
	// Exceed the 256-entry cache bound to exercise overflow clearing and
	// subsequent recompilation without stale entries.
	const total = 300
	manifests := make([]*plugins.Manifest, total)
	for i := range total {
		manifests[i] = &plugins.Manifest{
			ID:      "acme.overflow",
			Version: "1.0.0",
			Configuration: &plugins.Configuration{
				Schema: json.RawMessage(fmt.Sprintf(`{"type":"object","additionalProperties":false,"required":["v"],"properties":{"v":{"type":"integer","minimum":%d}}}`, i+1)),
			},
		}
	}
	for i, m := range manifests {
		valid := fmt.Appendf(nil, `{"v": %d}`, i+1)
		if issues := plugins.ValidateConfiguration(m, valid); len(issues) != 0 {
			t.Fatalf("schema %d valid rejected: %+v", i, issues)
		}
		invalid := fmt.Appendf(nil, `{"v": %d}`, i)
		issues := plugins.ValidateConfiguration(m, invalid)
		if len(issues) != 1 || issues[0].Code != plugins.CodeInvalidConfiguration || issues[0].Path != "/configuration/v" {
			t.Fatalf("schema %d invalid: %+v", i, issues)
		}
	}
	// Re-validate the earliest schema after overflow eviction.
	if issues := plugins.ValidateConfiguration(manifests[0], []byte(`{"v": 1}`)); len(issues) != 0 {
		t.Fatalf("post-overflow valid rejected: %+v", issues)
	}
	if issues := plugins.ValidateConfiguration(manifests[0], []byte(`{"v": 0}`)); len(issues) != 1 || issues[0].Code != plugins.CodeInvalidConfiguration || issues[0].Path != "/configuration/v" {
		t.Fatalf("post-overflow invalid: %+v", issues)
	}
}

func TestValidateConfigurationConcurrent(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(fixtures, "manifests/valid/full.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	shared := plugins.Validate(raw).Manifest
	badSchema := &plugins.Manifest{
		ID:            "acme.bad-concurrent",
		Version:       "1.0.0",
		Configuration: &plugins.Configuration{Schema: json.RawMessage(`{"$ref": "https://example.invalid/ext.json"}`)},
	}

	const goroutines = 16
	const iterations = 40
	errCh := make(chan error, goroutines)
	var wg sync.WaitGroup
	for g := range goroutines {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range iterations {
				if issues := plugins.ValidateConfiguration(shared, []byte(`{"max_pages": 3, "keep_blob_part": true}`)); len(issues) != 0 {
					errCh <- fmt.Errorf("g%d iter %d: valid rejected: %+v", id, i, issues)
					return
				}
				issues := plugins.ValidateConfiguration(shared, []byte(`{"max_pages": 0, "unknown": 1}`))
				if !reflect.DeepEqual(codes(issues), []string{plugins.CodeInvalidConfiguration}) || len(issues) != 2 {
					errCh <- fmt.Errorf("g%d iter %d: invalid issues: %+v", id, i, issues)
					return
				}
				paths := []string{issues[0].Path, issues[1].Path}
				sort.Strings(paths)
				if !reflect.DeepEqual(paths, []string{"/configuration", "/configuration/max_pages"}) {
					errCh <- fmt.Errorf("g%d iter %d: paths %v", id, i, paths)
					return
				}
				schemaIssues := plugins.ValidateConfiguration(badSchema, []byte(`{}`))
				if len(schemaIssues) != 1 || schemaIssues[0].Code != plugins.CodeInvalidConfigSchema || schemaIssues[0].Path != "/configuration/schema" {
					errCh <- fmt.Errorf("g%d iter %d: bad schema issues: %+v", id, i, schemaIssues)
					return
				}
				// Exercise concurrent misses and cache overflow across goroutines.
				minVal := id*iterations + i + 1
				dyn := &plugins.Manifest{
					ID:      "acme.dyn",
					Version: "1.0.0",
					Configuration: &plugins.Configuration{
						Schema: json.RawMessage(fmt.Sprintf(`{"type":"object","required":["n"],"properties":{"n":{"type":"integer","minimum":%d}}}`, minVal)),
					},
				}
				if dynIssues := plugins.ValidateConfiguration(dyn, fmt.Appendf(nil, `{"n": %d}`, minVal)); len(dynIssues) != 0 {
					errCh <- fmt.Errorf("g%d iter %d: dyn valid rejected: %+v", id, i, dynIssues)
					return
				}
				if dynIssues := plugins.ValidateConfiguration(dyn, fmt.Appendf(nil, `{"n": %d}`, minVal-1)); len(dynIssues) != 1 || dynIssues[0].Code != plugins.CodeInvalidConfiguration || dynIssues[0].Path != "/configuration/n" {
					errCh <- fmt.Errorf("g%d iter %d: dyn invalid: %+v", id, i, dynIssues)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func loadFullManifestForBench(b *testing.B) *plugins.Manifest {
	b.Helper()
	raw, err := os.ReadFile(filepath.Join(fixtures, "manifests/valid/full.yaml"))
	if err != nil {
		b.Fatal(err)
	}
	report := plugins.Validate(raw)
	if !report.Valid || report.Manifest == nil {
		b.Fatalf("invalid full manifest fixture: %+v", report.Errors)
	}
	return report.Manifest
}

func BenchmarkValidateConfigurationValid(b *testing.B) {
	m := loadFullManifestForBench(b)
	cfg := []byte(`{"max_pages": 3, "keep_blob_part": true}`)
	if issues := plugins.ValidateConfiguration(m, cfg); len(issues) != 0 {
		b.Fatalf("fixture invalid: %+v", issues)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if issues := plugins.ValidateConfiguration(m, cfg); len(issues) != 0 {
			b.Fatalf("unexpected issues: %+v", issues)
		}
	}
}

func BenchmarkValidateConfigurationInvalid(b *testing.B) {
	m := loadFullManifestForBench(b)
	cfg := []byte(`{"max_pages": 0, "unknown": 1}`)
	if issues := plugins.ValidateConfiguration(m, cfg); len(issues) != 2 {
		b.Fatalf("fixture unexpected: %+v", issues)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if issues := plugins.ValidateConfiguration(m, cfg); len(issues) != 2 {
			b.Fatalf("unexpected issues: %+v", issues)
		}
	}
}

func BenchmarkValidateConfigurationParallel(b *testing.B) {
	m := loadFullManifestForBench(b)
	cfg := []byte(`{"max_pages": 3, "keep_blob_part": true}`)
	if issues := plugins.ValidateConfiguration(m, cfg); len(issues) != 0 {
		b.Fatalf("fixture invalid: %+v", issues)
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if issues := plugins.ValidateConfiguration(m, cfg); len(issues) != 0 {
				b.Errorf("unexpected issues: %+v", issues)
				return
			}
		}
	})
}

func BenchmarkValidateConfigurationInvalidSchema(b *testing.B) {
	m := &plugins.Manifest{
		ID:            "acme.bad-bench",
		Version:       "1.0.0",
		Configuration: &plugins.Configuration{Schema: json.RawMessage(`{"$ref": "https://example.invalid/ext.json"}`)},
	}
	cfg := []byte(`{}`)
	if issues := plugins.ValidateConfiguration(m, cfg); len(issues) != 1 || issues[0].Code != plugins.CodeInvalidConfigSchema {
		b.Fatalf("fixture unexpected: %+v", issues)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if issues := plugins.ValidateConfiguration(m, cfg); len(issues) != 1 {
			b.Fatalf("unexpected issues: %+v", issues)
		}
	}
}
