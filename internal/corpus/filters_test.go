package corpus_test

import (
	"errors"
	"math"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

// Owns predicate validation/type compatibility. No existing source-only filter
// test sees typed values, bounds or missing-field exclusion.
func TestMetadataPredicatesResolveAgainstFilterableFields(t *testing.T) {
	fields := []corpus.Field{{Name: "urgency", Type: "number", Roles: []string{"filter"}}, {Name: "headline", Type: "string", Roles: []string{"search"}}}
	lower, upper := -1.5, 0.0
	filters := []corpus.MetadataFilter{{Field: "metadata.language", AnyOf: []any{"en", "fr"}}, {Field: "urgency", NumberRange: &corpus.NumberRange{Gte: &lower, Lte: &upper}}}
	got, missing, err := corpus.ResolveFilters(filters, fields)
	if err != nil || len(missing) != 0 || len(got) != 2 || got[0].Type != "string" || got[1].Type != "number" {
		t.Fatalf("resolve = %+v missing %v err %v", got, missing, err)
	}
	if bounds := got[1].NumberRange; bounds == nil || bounds.Gte == nil || *bounds.Gte != -1.5 || bounds.Lte == nil || *bounds.Lte != 0 {
		t.Fatalf("resolved bounds = %+v, want [-1.5, 0]", bounds)
	}
	nonFinite := math.Inf(1)
	_, missing, err = corpus.ResolveFilters([]corpus.MetadataFilter{{Field: "headline", AnyOf: []any{"title"}}, {Field: "absent", AnyOf: []any{true}}}, fields)
	if err != nil || len(missing) != 2 || missing[0] != "headline" || missing[1] != "absent" {
		t.Fatalf("exclusion = %v %v", missing, err)
	}
	for _, f := range []corpus.MetadataFilter{
		{Field: "urgency", NumberRange: &corpus.NumberRange{}},
		{Field: "urgency", NumberRange: &corpus.NumberRange{Gte: &nonFinite}},
		{Field: "urgency", NumberRange: &corpus.NumberRange{Gte: &upper, Lte: &lower}},
		{Field: "urgency", Gte: "2026-01-01T00:00:00Z", NumberRange: &corpus.NumberRange{Lte: &upper}},
		{Field: "metadata.language", NumberRange: &corpus.NumberRange{Lte: &upper}},
		{Field: "urgency", AnyOf: []any{"2"}}, {Field: "metadata.language"}, {Field: "metadata.language", AnyOf: []any{map[string]any{"raw": "x"}}},
		{Field: "metadata.published_at", Gte: "2026-02-30T00:00:00Z"}, {Field: "metadata.language", Gte: "2026-01-01T00:00:00Z"},
		{Field: "metadata.published_at", Gte: "2026-02-01T00:00:00Z", Lte: "2026-01-01T00:00:00Z"},
	} {
		if _, _, err := corpus.ResolveFilters([]corpus.MetadataFilter{f}, fields); !errors.Is(err, corpus.ErrInvalidFilter) {
			t.Errorf("%+v error %v", f, err)
		}
	}
}

// Owns the common filter vocabulary: every quivr.metadata key a search hit
// returns as common_metadata is filterable under its literal external name.
func TestCommonFilterFieldsCoverPersons(t *testing.T) {
	var persons *corpus.Field
	for _, f := range corpus.CommonFilterFields() {
		if f.Name == "metadata.persons" {
			persons = &f
		}
	}
	if persons == nil || persons.Type != "string_array" || persons.SourcePointer != "/extensions/quivr.metadata/data/persons" || !persons.Filterable() {
		t.Fatalf("metadata.persons = %+v, want a filterable string_array read from quivr.metadata", persons)
	}
	got, missing, err := corpus.ResolveFilters([]corpus.MetadataFilter{{Field: "metadata.persons", AnyOf: []any{"Ada Lovelace"}}}, nil)
	if err != nil || len(missing) != 0 || len(got) != 1 || got[0].Type != "string_array" {
		t.Fatalf("resolve metadata.persons = %+v missing %v err %v", got, missing, err)
	}
}

// Owns the date predicate semantics a facet drill-down relies on: bounds are
// inclusive and compared in UTC milliseconds, so a bucket from its start to one
// millisecond before the next start holds the whole bucket, and any_of equality
// on a bucket start holds only that instant.
func TestDateBucketBoundsNormalizeToInclusiveUTCMilliseconds(t *testing.T) {
	for in, want := range map[string]string{
		"2026-12-01T00:00:00Z":          "2026-12-01T00:00:00.000Z",
		"2026-12-31T23:59:59.999Z":      "2026-12-31T23:59:59.999Z",
		"2026-12-31T23:59:59.9999Z":     "2026-12-31T23:59:59.999Z",
		"2027-01-01T01:00:00.000+01:00": "2027-01-01T00:00:00.000Z",
	} {
		if got, ok := corpus.FilterDate(in); !ok || got != want {
			t.Errorf("FilterDate(%q) = %q %v, want %q", in, got, ok, want)
		}
	}
	fields := []corpus.Field{}
	_, _, err := corpus.ResolveFilters([]corpus.MetadataFilter{{Field: "metadata.published_at", Gte: "2026-12-01T00:00:00.000Z", Lte: "2026-12-31T23:59:59.999Z"}}, fields)
	if err != nil {
		t.Errorf("December bucket range refused: %v", err)
	}
}
