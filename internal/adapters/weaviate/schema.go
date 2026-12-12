package weaviate

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"sync"

	"golang.org/x/sync/semaphore"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/keywords"
)

var className = regexp.MustCompile(`^[A-Z][A-Za-z0-9_]*$`)

const (
	itemKind    = "itemKind"
	segmentKind = "segment"
	passageText = "passageText"
)

// lexicalProperty holds an ingestion plugin's keyword-search text.
const lexicalProperty = "lexicalText"

// sourceNamespaceProperty holds the Record's Source Namespace for filtering.
const sourceNamespaceProperty = "sourceNamespace"

// projectionPluginProperty identifies the ingestion plugin that made a
// plugin segmentation. Empty for legacy anchors projected before ownership
// was recorded.
const projectionPluginProperty = "projectionPlugin"

// sourceMediaTypeProperty records the source Blob media type used to route a
// plugin segmentation. Plugin recipes with no recorded type use text/plain.
const sourceMediaTypeProperty = "sourceMediaType"

// searchable declares a text property keyword search scores (BM25).
func searchable(name string) map[string]any {
	return map[string]any{"name": name, "dataType": []string{"text"}, "tokenization": "word", "indexFilterable": false, "indexSearchable": true}
}

// filterable declares an exact-match text property that search never scores.
func filterable(name string) map[string]any {
	return map[string]any{"name": name, "dataType": []string{"text"}, "tokenization": "field", "indexFilterable": true, "indexSearchable": false}
}

var legacyAnchorFields = []string{projectionPluginProperty, sourceMediaTypeProperty, sourceNamespaceProperty, lexicalProperty}

func legacyAnchorProperties() []map[string]any {
	return []map[string]any{
		filterable(projectionPluginProperty), filterable(sourceMediaTypeProperty),
		filterable(sourceNamespaceProperty), searchable(lexicalProperty),
	}
}

type collectionSchema struct {
	VectorConfig map[string]any `json:"vectorConfig"`
	MultiTenancy struct {
		Enabled              bool `json:"enabled"`
		AutoTenantCreation   bool `json:"autoTenantCreation"`
		AutoTenantActivation bool `json:"autoTenantActivation"`
	} `json:"multiTenancyConfig"`
	projectionPropertyNames
}

// Bootstrap creates the collection or reconciles its legacy properties and
// default vector under the same schema lock.
func (s *Store) Bootstrap(ctx context.Context, collection string) error {
	if !className.MatchString(collection) {
		return errors.New("invalid projection route")
	}
	if s.LockVectorSchema != nil {
		release, err := s.LockVectorSchema(ctx, collection)
		if err != nil {
			return err
		}
		defer release()
	}
	var existing collectionSchema
	status, err := s.call(ctx, "GET", "/v1/schema/"+collection, nil, &existing)
	if err != nil {
		if status == http.StatusNotFound {
			return s.createCollection(ctx, collection)
		}
		return err
	}
	if collection == InitialCollection && (!existing.MultiTenancy.Enabled || existing.MultiTenancy.AutoTenantCreation || !existing.MultiTenancy.AutoTenantActivation) {
		return errors.New("projection tenant configuration differs")
	}
	present := existing.propertySet()
	// A collection created before source routing, named spaces, or lexical
	// plugin metadata gains the missing properties. Older objects lack a
	// value, so their immutable anchors keep their original bytes.
	for _, property := range legacyAnchorProperties() {
		if present[property["name"].(string)] {
			continue
		}
		if _, err := s.call(ctx, "POST", "/v1/schema/"+collection+"/properties", property, nil); err != nil {
			return err
		}
	}
	return s.reconcileLegacyVector(ctx, collection, existing)
}

func (s *Store) createCollection(ctx context.Context, collection string) error {
	properties := []any{}
	for _, name := range []string{"organization", "corpusId", "generationId", "segmentId", "versionId", "segmentationId", projectionPluginProperty, sourceMediaTypeProperty, sourceNamespaceProperty} {
		property := filterable(name)
		if collection == InitialCollection && (name == "organization" || name == "corpusId" || name == "generationId") {
			// Retain these values for canonical hydration and replay checks.
			property["indexFilterable"] = false
		}
		if name == "segmentationId" {
			// Read back for hydration only; no query filters on it, so a new
			// collection skips its inverted index.
			property["indexFilterable"] = false
		}
		properties = append(properties, property)
	}
	for _, name := range []string{"title", "body", lexicalProperty} {
		properties = append(properties, searchable(name))
	}
	filterStrategy, centerRQ1 := s.newVectorCapabilities(ctx, s.DefaultIndex)
	schema := map[string]any{
		"class":               collection,
		"properties":          properties,
		"vectorConfig":        map[string]any{legacyVector: vectorConfig("cosine", s.DefaultIndex, filterStrategy, centerRQ1)},
		"invertedIndexConfig": map[string]any{"stopwords": map[string]any{"preset": "none"}, "indexNullState": true},
		"replicationConfig":   map[string]any{"factor": 1},
	}
	if collection == InitialCollection {
		// A read already admitted before archive may still reach its shard.
		// Canonical routing rejects new reads while the Corpus is archived.
		schema["multiTenancyConfig"] = map[string]bool{"enabled": true, "autoTenantCreation": false, "autoTenantActivation": true}
	}
	_, err := s.call(ctx, "POST", "/v1/schema", schema, nil)
	return err
}

// modalityProperty holds the modality a segment object addresses ("text",
// "image", "video" or "audio") and modalitiesProperty the sorted distinct
// modalities of an item anchor's segments, both for filtering. Only
// modality-projected generations write them.
const (
	modalityProperty   = "modality"
	modalitiesProperty = "modalities"
)

var modalityPropertyNames = []string{modalityProperty, modalitiesProperty}

// modalityProperties declares the exact-match keyword properties a
// modality-projected generation filters on.
func modalityProperties() []map[string]any {
	list := filterable(modalitiesProperty)
	list["dataType"] = []string{"text[]"}
	return []map[string]any{filterable(modalityProperty), list}
}

// regionLabelProperty holds the label of the image region a segment object
// addresses (for example a full frame or one crop of it), for filtering.
// Only modality-projected generations write it; objects without a region
// carry none.
const regionLabelProperty = "regionLabel"

var regionPropertyNames = []string{regionLabelProperty}

func regionProperties() []map[string]any {
	return []map[string]any{filterable(regionLabelProperty)}
}

// ensureModalitySchema reconciles the modality and region properties before
// a modality-projected generation writes or filters on them.
func (s *Store) ensureModalitySchema(ctx context.Context, g content.Generation) error {
	if !g.ModalityProjected {
		return nil
	}
	if err := s.ensurePropertiesLazy(ctx, g.Collection, modalityPropertyNames, modalityProperties); err != nil {
		return err
	}
	return s.ensurePropertiesLazy(ctx, g.Collection, regionPropertyNames, regionProperties)
}

const embeddingRevision = "embeddingRevision"

func embeddingRevisionProperty() map[string]any {
	return map[string]any{"name": embeddingRevision, "dataType": []string{"int"}, "indexFilterable": false, "indexSearchable": false}
}

const maxCachedItemProperties = 1024

// Role order and nil values are part of the serialized field identity.
type itemPropertyKey struct {
	name, sourcePointer, fieldType, analyzer string
	partRole, partKeyPrefix, valuePointer    string
	roles                                    [2]string
	roleCount, boost                         int
	hasRoles, hasBoost                       bool
}

var itemProperties = struct {
	sync.RWMutex
	names map[itemPropertyKey]string
}{names: make(map[itemPropertyKey]string)}

func itemProperty(f corpus.Field) string {
	// Valid configurations have at most two distinct roles. Keep the
	// original hash for historical fields that don't fit the cache key.
	if len(f.Roles) > 2 {
		return hashItemProperty(f)
	}
	key := itemPropertyKey{
		name: f.Name, sourcePointer: f.SourcePointer, fieldType: f.Type, analyzer: f.Analyzer,
		partRole: f.PartRole, partKeyPrefix: f.PartKeyPrefix, valuePointer: f.ValuePointer,
		roleCount: len(f.Roles), hasRoles: f.Roles != nil, hasBoost: f.Boost != nil,
	}
	copy(key.roles[:], f.Roles)
	if f.Boost != nil {
		key.boost = *f.Boost
	}
	itemProperties.RLock()
	name, ok := itemProperties.names[key]
	itemProperties.RUnlock()
	if ok {
		return name
	}
	name = hashItemProperty(f)
	itemProperties.Lock()
	if len(itemProperties.names) < maxCachedItemProperties {
		itemProperties.names[key] = name
	}
	itemProperties.Unlock()
	return name
}

func hashItemProperty(f corpus.Field) string {
	b, _ := json.Marshal(f)
	return "k_" + content.Hash(b)[:32]
}

// analyzedProperty stores the field's keyword copy written by its analyzer.
func analyzedProperty(f corpus.Field, a keywords.Analyzer) string {
	return itemProperty(f) + "_" + a.Property
}

// ensurePublishSchema reconciles the additive properties a Version's lexical
// objects need, record ACL properties only when the Version restricts access.
func (s *Store) ensurePublishSchema(ctx context.Context, g content.Generation, acl bool) error {
	if acl {
		if err := s.ensurePropertiesLazy(ctx, g.Collection, visibilityPropertyNames, visibilityProperties); err != nil {
			return err
		}
	}
	if err := s.ensureItemSchema(ctx, g); err != nil {
		return err
	}
	if g.ItemKeywordsProjected {
		if err := s.ensureDisplaySchema(ctx, g.Collection); err != nil {
			return err
		}
	}
	return s.ensureMetadata(ctx, g)
}

func (s *Store) ensureItemSchema(ctx context.Context, g content.Generation) error {
	if err := s.ensureModalitySchema(ctx, g); err != nil {
		return err
	}
	if !g.ItemKeywordsProjected {
		return nil
	}
	itemFields := content.ItemFields(g.Fields)
	names := make([]string, 0, 6+len(itemFields)*2)
	names = append(names, itemKind, "recordId", embeddingRevision, passageText, catalogAcceptedAt, catalogIndexed)
	firstField := len(names)
	for _, f := range itemFields {
		prop := itemProperty(f)
		names = append(names, prop)
		if a, ok := keywords.Lookup(f.Analyzer); ok {
			names = append(names, prop+"_"+a.Property)
		}
	}
	if s.hasProperties(g.Collection, names) {
		return nil
	}
	props := make([]map[string]any, 0, len(names))
	props = append(props, catalogProperties()...)
	props = append(props,
		filterable(itemKind),
		filterable("recordId"),
		embeddingRevisionProperty(),
		map[string]any{"name": passageText, "dataType": []string{"text"}, "indexSearchable": false, "indexFilterable": false},
	)
	for _, name := range names[firstField:] {
		props = append(props, searchable(name))
	}
	return s.ensureProperties(ctx, g.Collection, props)
}

func (s *Store) hasProperties(collection string, names []string) bool {
	s.metadataMu.Lock()
	defer s.metadataMu.Unlock()
	if s.metadataProperties == nil {
		return false
	}
	prefix := collection + "/"
	for _, name := range names {
		if !s.metadataProperties[prefix+name] {
			return false
		}
	}
	return true
}

func (s *Store) ensurePropertiesLazy(ctx context.Context, collection string, names []string, build func() []map[string]any) error {
	if s.hasProperties(collection, names) {
		return nil
	}
	return s.ensureProperties(ctx, collection, build())
}

func (s *Store) missingProperties(collection string, props []map[string]any) []map[string]any {
	if s.metadataProperties == nil {
		s.metadataProperties = map[string]bool{}
	}
	prefix := collection + "/"
	var missing []map[string]any
	for _, p := range props {
		if !s.metadataProperties[prefix+p["name"].(string)] {
			missing = append(missing, p)
		}
	}
	return missing
}

func (s *Store) collectionSchemaLock(collection string) *semaphore.Weighted {
	if s.schemaSync == nil {
		s.schemaSync = map[string]*semaphore.Weighted{}
	}
	sem := s.schemaSync[collection]
	if sem == nil {
		sem = semaphore.NewWeighted(1)
		s.schemaSync[collection] = sem
	}
	return sem
}

type projectionPropertyNames struct {
	Properties []struct {
		Name string `json:"name"`
	} `json:"properties"`
}

func (schema projectionPropertyNames) propertySet() map[string]bool {
	present := make(map[string]bool, len(schema.Properties))
	for _, p := range schema.Properties {
		present[p.Name] = true
	}
	return present
}

// ensureProperties reconciles additive schemas once per process, including concurrent creation.
func (s *Store) ensureProperties(ctx context.Context, collection string, props []map[string]any) error {
	s.metadataMu.Lock()
	missing := s.missingProperties(collection, props)
	if len(missing) == 0 {
		s.metadataMu.Unlock()
		return nil
	}
	sem := s.collectionSchemaLock(collection)
	s.metadataMu.Unlock()

	if err := sem.Acquire(ctx, 1); err != nil {
		return err
	}
	defer sem.Release(1)

	s.metadataMu.Lock()
	missing = s.missingProperties(collection, props)
	s.metadataMu.Unlock()
	if len(missing) == 0 {
		return nil
	}

	var schema projectionPropertyNames
	if _, err := s.call(ctx, "GET", "/v1/schema/"+collection, nil, &schema); err != nil {
		return err
	}
	present := schema.propertySet()
	prefix := collection + "/"
	s.noteDisplaySchema(collection, present[displayPayload], present[compactDisplayProperty])
	for _, p := range missing {
		name := p["name"].(string)
		if !present[name] {
			if err := s.addProperty(ctx, collection, p); err != nil {
				return err
			}
		}
		s.metadataMu.Lock()
		s.metadataProperties[prefix+name] = true
		s.metadataMu.Unlock()
	}
	return nil
}

// Another writer may have added the same property while this process
// waited. Only an observed property makes a failed POST safe to accept.
func (s *Store) addProperty(ctx context.Context, collection string, property map[string]any) error {
	_, err := s.call(ctx, "POST", "/v1/schema/"+collection+"/properties", property, nil)
	if err == nil {
		return nil
	}
	var current projectionPropertyNames
	if _, readErr := s.call(ctx, "GET", "/v1/schema/"+collection, nil, &current); readErr != nil {
		return readErr
	}
	for _, existing := range current.Properties {
		if existing.Name == property["name"] {
			return nil
		}
	}
	return err
}
