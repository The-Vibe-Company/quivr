package weaviate

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

type hybridLeanSchemaTransport struct {
	properties map[string]hybridLeanPropertyFlags
}

type hybridLeanPropertyFlags struct {
	Name       string `json:"name"`
	Filterable *bool  `json:"indexFilterable"`
	Searchable *bool  `json:"indexSearchable"`
}

func (t *hybridLeanSchemaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body := `{}`
	switch {
	case req.Method == http.MethodGet && req.URL.Path == "/v1/schema/HybridLean":
		properties := make([]hybridLeanPropertyFlags, 0, len(t.properties))
		for _, prop := range t.properties {
			properties = append(properties, prop)
		}
		raw, err := json.Marshal(map[string]any{"properties": properties})
		if err != nil {
			return nil, err
		}
		body = string(raw)
	case req.Method == http.MethodPost && req.URL.Path == "/v1/schema/HybridLean/properties":
		var flags hybridLeanPropertyFlags
		if err := json.NewDecoder(req.Body).Decode(&flags); err != nil {
			return nil, err
		}
		t.properties[flags.Name] = flags
	default:
		return nil, fmt.Errorf("unexpected schema request: %s %s", req.Method, req.URL.Path)
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// Weaviate defaults omitted text flags to true. Check the wire schema so an
// omitted false still fails the payload-only contract.
func TestHybridLeanSchemaPropertyFlags(t *testing.T) {
	transport := &hybridLeanSchemaTransport{properties: make(map[string]hybridLeanPropertyFlags)}
	store := New("http://index.invalid")
	store.Client.Transport = transport
	gen := content.Generation{Collection: "HybridLean", ItemKeywordsProjected: true}
	if err := store.ensureItemSchema(t.Context(), gen); err != nil {
		t.Fatal(err)
	}
	if err := store.ensureDisplaySchema(t.Context(), gen.Collection); err != nil {
		t.Fatal(err)
	}
	for _, want := range []struct {
		name       string
		filterable bool
	}{
		{"itemKind", true},
		{"recordId", true},
		{"embeddingRevision", false},
		{"passageText", false},
		{compactDisplayProperty, false},
	} {
		got := transport.properties[want.name]
		if got.Filterable == nil || *got.Filterable != want.filterable {
			t.Errorf("%s: want explicit indexFilterable=%t", want.name, want.filterable)
		}
		if got.Searchable == nil || *got.Searchable {
			t.Errorf("%s: want explicit indexSearchable=false", want.name)
		}
	}
}

// BenchmarkHybridLeanGroupedDenseCandidates isolates the client work after
// decoding dense rows. Four passages compete for each Version in the same
// Generation, using the conversion and winner selection from itemDense.
func BenchmarkHybridLeanGroupedDenseCandidates(b *testing.B) {
	for _, groups := range []int{50, 150} {
		b.Run(fmt.Sprintf("groups=%d", groups), func(b *testing.B) {
			const passagesPerGroup = 4
			rows := make([]itemRow, groups*passagesPerGroup)
			for i := range rows {
				rows[i] = itemRow{
					SegmentID:    "segment-" + strconv.Itoa(i),
					GenerationID: "generation",
					VersionID:    "version-" + strconv.Itoa(i%groups),
					distanceVal:  0.1 + float64(i)/1000,
					hasDistance:  true,
				}
			}

			b.ReportAllocs()
			for b.Loop() {
				candidates := make(map[candidateID]content.Candidate, groups)
				for _, row := range rows {
					keepBest(candidates, row.candidate(true), true)
				}
				if len(candidates) != groups {
					b.Fatalf("got %d candidate groups, want %d", len(candidates), groups)
				}
			}
		})
	}
}

// GraphQL returns the optional display object as a JSON string alongside
// the passage. A row from an older generation carries neither display copy.
func TestDisplayPayloadGraphQLRows(t *testing.T) {
	const reply = `{"data":{"Get":{"Passages":[
		{"segmentId":"s1","generationId":"generation","versionId":"v1","passageText":"écho","displayPayload":"{\"segmentId\":\"s1\",\"title\":\"Survey\"}"},
		{"segmentId":"s2","generationId":"generation","versionId":"v2","passageText":"opening","compactDisplayPayload":"{\"cm\":{\"language\":\"en\"},\"l\":\"lead\"}"},
		{"segmentId":"s3","generationId":"generation","versionId":"v3","passageText":"no copy","compactDisplayPayload":""},
		{"segmentId":"s4","generationId":"generation","versionId":"v4","passageText":"no copy","displayPayload":null}
	]}}}`
	rows, err := decodeItemRows(strings.NewReader(reply), "Passages", true, true, 4)
	if err != nil || len(rows) != 4 {
		t.Fatalf("decoded %d/4 rows: %v", len(rows), err)
	}
	markPassageTextRead(rows, true)
	candidates := make([]content.Candidate, len(rows))
	for i, row := range rows {
		candidates[i] = row.candidate(false)
		if candidates[i].DisplayPayload != nil {
			t.Fatalf("ranking decoded display for %s", candidates[i].SegmentID)
		}
		row.attachDisplay(&candidates[i])
	}
	legacy, compact := candidates[0], candidates[1]
	if legacy.DisplayPayload == nil || legacy.DisplayPayload.SegmentID != "s1" ||
		legacy.DisplayPayload.Title != "Survey" || legacy.Text != "écho" {
		t.Fatalf("legacy projection decoded incorrectly: %+v", legacy)
	}
	if d := compact.DisplayPayload; d == nil || !d.Compact || d.LeadSegmentID != "lead" ||
		string(d.CommonMetadata) != `{"language":"en"}` || compact.Text != "opening" {
		t.Fatalf("compact projection decoded incorrectly: %+v / %+v", compact, d)
	}
	for i, id := range []string{"s3", "s4"} {
		hit := candidates[i+2]
		if d := hit.DisplayPayload; hit.SegmentID != id || hit.Text != "no copy" ||
			d == nil || !d.Compact || d.VersionID != hit.VersionID || len(d.CommonMetadata) != 0 || d.LeadSegmentID != "" {
			t.Fatalf("%s: expected a passage and Version ID without optional display: %+v / %+v", id, hit, d)
		}
	}
}

func TestSearchDiscoversDisplayPropertyAddedByWorker(t *testing.T) {
	transport := &hybridLeanSchemaTransport{properties: make(map[string]hybridLeanPropertyFlags)}
	reader, writer := New("http://index.invalid"), New("http://index.invalid")
	reader.Client.Transport, writer.Client.Transport = transport, transport
	gen := content.Generation{Collection: "HybridLean", ItemKeywordsProjected: true}
	if err := reader.ensureItemSchema(t.Context(), gen); err != nil {
		t.Fatal(err)
	}
	if reader.displayAvailable(t.Context(), gen.Collection) {
		t.Fatal("display property appeared before publication")
	}
	if err := writer.ensureDisplaySchema(t.Context(), gen.Collection); err != nil {
		t.Fatal(err)
	}
	// Advance the expiry without waiting for a real timer.
	reader.displaySchemaProbe[gen.Collection] = time.Now().Add(-time.Minute)
	if !reader.displayAvailable(t.Context(), gen.Collection) {
		t.Fatal("running reader could not discover the published display property")
	}
}
