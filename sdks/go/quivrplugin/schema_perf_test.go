package quivrplugin

import (
	"sync"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	jsonschemakind "github.com/santhosh-tekuri/jsonschema/v6/kind"
)

// resetProtocolSchemaCache drops the compiled cache and compiler so a test
// exercises the cold path. Tests in this package run sequentially, so no other
// goroutine observes the reset.
func resetProtocolSchemaCache() {
	compiled = sync.Map{}
	compileOnce = sync.Once{}
	compiler = nil
	compileErr = nil
}

// TestProtocolSchemaConcurrentColdCompile races many goroutines through the
// cold path and proves the double-checked cache compiles each schema once:
// every goroutine must receive the same *jsonschema.Schema pointer.
func TestProtocolSchemaConcurrentColdCompile(t *testing.T) {
	resetProtocolSchemaCache()
	names := []string{
		"plugins/v0/discovery.schema.json",
		"plugins/v0/error.schema.json",
		"plugins/v0/plugin-manifest.schema.json",
	}
	const workers = 64
	type result struct {
		schema *jsonschema.Schema
		err    error
	}
	results := make([][]result, workers)
	var wg sync.WaitGroup
	for worker := range workers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			rows := make([]result, len(names))
			for i, name := range names {
				rows[i].schema, rows[i].err = protocolSchema(name)
			}
			results[worker] = rows
		}(worker)
	}
	wg.Wait()
	for worker, rows := range results {
		for i, row := range rows {
			if row.err != nil {
				t.Fatalf("worker %d %s: %v", worker, names[i], row.err)
			}
		}
	}
	for i, name := range names {
		want := results[0][i].schema
		if want == nil {
			t.Fatalf("%s: nil schema", name)
		}
		for worker := 1; worker < workers; worker++ {
			if got := results[worker][i].schema; got != want {
				t.Fatalf("%s: worker %d compiled a different schema (%p, want %p)", name, worker, got, want)
			}
		}
	}
}

// TestProtocolSchemaErrorIsNotCached preserves lazy error propagation: an
// unknown schema fails on every call and never enters the cache.
func TestProtocolSchemaErrorIsNotCached(t *testing.T) {
	const name = "plugins/v0/missing.schema.json"
	_, first := protocolSchema(name)
	if first == nil {
		t.Fatal("expected an error for an unknown schema")
	}
	_, second := protocolSchema(name)
	if second == nil {
		t.Fatal("expected the error again on a repeated call")
	}
	if first.Error() != second.Error() {
		t.Fatalf("error changed between calls: %q then %q", first, second)
	}
}

// TestFirstLeafFormatting pins the first failing leaf as a JSON Pointer and a
// message with the library's location prefix stripped.
func TestFirstLeafFormatting(t *testing.T) {
	leaf := &jsonschema.ValidationError{
		InstanceLocation: []string{"evaluations", "0"},
		ErrorKind:        &jsonschemakind.Required{Missing: []string{"expression"}},
	}
	root := &jsonschema.ValidationError{
		ErrorKind: &jsonschemakind.Group{},
		Causes:    []*jsonschema.ValidationError{leaf},
	}
	const want = `/evaluations/0: missing property 'expression'`
	if got := firstLeaf(root).Error(); got != want {
		t.Fatalf("firstLeaf = %q, want %q", got, want)
	}
}

// BenchmarkProtocolSchemaCache measures the hot read every plugin RPC takes
// after the first compile. The parallel case should scale with cores because a
// cache hit only calls sync.Map.Load.
func BenchmarkProtocolSchemaCache(b *testing.B) {
	const name = "plugins/v0/error.schema.json"
	if _, err := protocolSchema(name); err != nil {
		b.Fatal(err)
	}
	b.Run("serial", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := protocolSchema(name); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("parallel", func(b *testing.B) {
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if _, err := protocolSchema(name); err != nil {
					b.Error(err)
					return
				}
			}
		})
	})
}
