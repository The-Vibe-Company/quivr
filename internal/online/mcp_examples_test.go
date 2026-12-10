package online

import (
	"bytes"
	"regexp"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

func toolSchema(t *testing.T, name string) *jsonschema.Schema {
	t.Helper()
	for _, tool := range MCPTools {
		if tool.Name != name {
			continue
		}
		doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(tool.InputSchema))
		if err != nil {
			t.Fatal(err)
		}
		c := jsonschema.NewCompiler()
		if err := c.AddResource("tool.json", doc); err != nil {
			t.Fatal(err)
		}
		schema, err := c.Compile("tool.json")
		if err != nil {
			t.Fatal(err)
		}
		return schema
	}
	t.Fatalf("no tool %s", name)
	return nil
}

func valid(t *testing.T, schema *jsonschema.Schema, raw string) error {
	t.Helper()
	v, err := jsonschema.UnmarshalJSON(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	return schema.Validate(v)
}

// Owns the facet drill-down guidance: the argument examples the facets tool
// description gives an agent validate against the schemas of the tools they
// name, and the other tool's shape does not, so the description cannot send an
// agent to the wrong argument path (filter.metadata for search and facets,
// top-level metadata for list_records).
func TestFacetDrilldownExamplesValidateAgainstToolSchemas(t *testing.T) {
	var description string
	for _, tool := range MCPTools {
		if tool.Name == "facets" {
			description = tool.Description
		}
	}
	examples := map[string]string{}
	for _, m := range regexp.MustCompile(`(?m)^(search|list_records) arguments: (\{.*\})$`).FindAllStringSubmatch(description, -1) {
		examples[m[1]] = strings.ReplaceAll(m[2], "<corpus_id>", "corpus_1")
	}
	if len(examples) != 2 {
		t.Fatalf("facets description carries examples %v, want one for search and one for list_records", examples)
	}
	search, list, facets := toolSchema(t, "search"), toolSchema(t, "list_records"), toolSchema(t, "facets")
	if err := valid(t, search, examples["search"]); err != nil {
		t.Errorf("search example: %v", err)
	}
	if err := valid(t, list, examples["list_records"]); err != nil {
		t.Errorf("list_records example: %v", err)
	}
	for tool, raw := range map[string]string{
		"search":       `{"query":"q","corpus_ids":["c"],"filter":{"metadata":[{"field":"metadata.language","any_of":["fr"]}]}}`,
		"list_records": `{"corpus_id":"c","metadata":[{"field":"metadata.language","any_of":["fr"]}]}`,
	} {
		schema := map[string]*jsonschema.Schema{"search": search, "list_records": list}[tool]
		if err := valid(t, schema, raw); err != nil {
			t.Errorf("%s value bucket example: %v", tool, err)
		}
	}
	// Facets takes the same predicate in its own filter.metadata, to count a drilled-down bucket.
	if err := valid(t, facets, `{"corpus_ids":["c"],"fields":[{"field":"metadata.language"}],"filter":{"metadata":[{"field":"metadata.published_at","gte":"2026-12-01T00:00:00.000Z","lte":"2026-12-31T23:59:59.999Z"}]}}`); err != nil {
		t.Errorf("facets drill-down: %v", err)
	}
	// The other tool's shape is refused, which is why the description names both.
	if err := valid(t, list, `{"corpus_id":"c","filter":{"metadata":[{"field":"metadata.published_at","gte":"2026-12-01T00:00:00.000Z"}]}}`); err == nil {
		t.Error("list_records accepted a nested filter.metadata")
	}
	if err := valid(t, search, `{"query":"q","corpus_ids":["c"],"metadata":[{"field":"metadata.language","any_of":["fr"]}]}`); err == nil {
		t.Error("search accepted a top-level metadata")
	}
}
