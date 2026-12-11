package weaviate

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/keywords"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

// Publish seeds segments and, for item-keyword generations, writes a separate
// immutable BM25 anchor for the Version. Older generations serve BM25 from
// immutable passage anchors, so their vectors remain in separate objects.
//
// Bulk-class calls for one tenant of a generation wait up to
// publishCoalesceWait to share one PublishDocuments call with concurrent
// siblings; live calls never wait. Either way Publish returns only once the
// Version's own objects are written or have failed.
func (s *Store) Publish(ctx context.Context, g content.Generation, org, corpusID, namespace string, v content.Version, seg content.Segmentation) error {
	if s.publishes.coalesces(ctx) {
		key := publishKey{org: org, corpusID: corpusID, generation: g.ID, collection: g.Collection, shard: coalesceShard(g, v.ID)}
		doc := retrieval.DocumentProjection{Namespace: namespace, Version: v, Segmentation: seg}
		return s.publishes.submit(ctx, key, publishRequest{g: g, org: org, corpusID: corpusID, doc: doc, incompletePersons: retrieval.IncompletePersonsReporter(ctx)})
	}
	return s.publishDirect(ctx, g, org, corpusID, namespace, v, seg)
}

// publishDirect is Publish for one Version, without a window.
func (s *Store) publishDirect(ctx context.Context, g content.Generation, org, corpusID, namespace string, v content.Version, seg content.Segmentation) error {
	ctx, err := versionContext(ctx, g, org, corpusID, v.ID)
	if err != nil {
		return err
	}
	if !className.MatchString(g.Collection) {
		return errors.New("invalid projection route")
	}
	if err := s.ensurePublishSchema(ctx, g, len(v.RecordACL) > 0); err != nil {
		return err
	}
	var legacyModalities []string
	if g.ModalityProjected && v.HasAudioPart() {
		legacyModalities = segmentModalities(seg)
		seg = v.AudioTranscriptProjection(seg)
	}
	s.observeDocumentModalities(g, org, corpusID, v, seg)
	metadata := projectionMetadata(g, v)
	var display segmentDisplay
	if g.ItemKeywordsProjected {
		display = newSegmentDisplay(v, seg)
	}
	texts, _ := content.ProjectionText(v, seg, g.Fields)
	objects := make([]projectionObject, 0, projectionBatch)
	flush := func() error {
		err := s.publishAnchors(ctx, g, org, objects)
		objects = objects[:0]
		return err
	}

	for i := range seg.Segments {
		lastPassageWithItem := g.ItemKeywordsProjected && i == len(seg.Segments)-1
		if len(objects) == projectionBatch || (lastPassageWithItem && len(objects) == projectionBatch-1) {
			if err := flush(); err != nil {
				return err
			}
		}
		object := segmentAnchor(g, org, corpusID, namespace, v, seg, i, texts[i], metadata)
		if g.ItemKeywordsProjected {
			display.add(&object, seg.Segments[i])
		}
		objects = append(objects, object)
	}
	if g.ItemKeywordsProjected {
		item := itemAnchor(g, org, corpusID, namespace, v, seg, metadata)
		item.legacyModalities = legacyModalities
		objects = append(objects, item)
	}
	return flush()
}

// projectionMetadata maps a Version's filterable metadata to the physical
// properties of g; empty unless the generation projects metadata.
func projectionMetadata(g content.Generation, v content.Version) map[string]any {
	metadata := map[string]any{}
	if g.MetadataProjected {
		if g.PersonsProjected {
			metadata[personsCoverageProperty] = true
		}
		values := content.ProjectionMetadata(v, g.Fields)
		for _, f := range projectedMetadataFields(g) {
			if value, ok := values[f.Name]; ok {
				metadata[metadataPropertyFor(g, f)] = metadataValue(value, f.Type)
			}
		}
	}
	return metadata
}

// segmentAnchor is the lexical object Publish writes for segment i: an
// immutable passage anchor, or the seed of a unified segment for an
// item-keyword generation.
func segmentAnchor(g content.Generation, org, corpusID, namespace string, v content.Version, seg content.Segmentation, i int, text content.SegmentText, metadata map[string]any) projectionObject {
	p := seg.Segments[i]
	properties := map[string]any{"organization": org, "corpusId": corpusID, "generationId": g.ID, "versionId": v.ID, "segmentationId": seg.ID, "segmentId": p.ID, sourceNamespaceProperty: namespace, "body": text.Body, "title": text.Title}
	addRecordACL(properties, v.RecordACL)
	if g.ItemKeywordsProjected {
		delete(properties, "body")
		delete(properties, "title")
		properties[itemKind] = segmentKind
		properties[passageText] = p.Text
		properties["recordId"] = v.RecordID
	}
	for key, value := range metadata {
		properties[key] = value
	}
	if pluginID := content.PluginOfRecipe(seg.Recipe); pluginID != "" {
		mediaType := v.SourceMediaType
		if mediaType == "" {
			mediaType = "text/plain"
		}
		properties[projectionPluginProperty] = pluginID
		properties[sourceMediaTypeProperty] = mediaType
	}
	if g.SpacesProjected && p.Derivation.LexicalText != "" {
		properties[lexicalProperty] = p.Derivation.LexicalText
	}
	if g.ModalityProjected {
		properties[modalityProperty] = p.Derivation.InferredModality()
		if r := p.Derivation.Region; r != nil && r.Label != "" {
			properties[regionLabelProperty] = r.Label
		}
	}
	return projectionObject{Class: g.Collection, ID: objectID(org, g.ID, p.ID), Properties: properties}
}

func itemAnchor(g content.Generation, org, corpusID, namespace string, v content.Version, seg content.Segmentation, metadata map[string]any) projectionObject {
	props := map[string]any{"organization": org, "corpusId": corpusID, "generationId": g.ID, "versionId": v.ID, "recordId": v.RecordID, sourceNamespaceProperty: namespace, itemKind: "item"}
	addRecordACL(props, v.RecordACL)
	if g.ModalityProjected {
		modalities := segmentModalities(seg)
		if v.HasAudioPart() && !slices.Contains(modalities, content.ModalityAudio) {
			modalities = append(modalities, content.ModalityAudio)
			slices.Sort(modalities)
		}
		// An empty list reads back absent.
		if len(modalities) > 0 {
			props[modalitiesProperty] = modalities
		}
	}
	for k, value := range metadata {
		props[k] = value
	}
	values := content.ItemText(v, g.Fields)
	for _, f := range content.ItemFields(g.Fields) {
		if text := values[f.Name]; text != "" {
			props[itemProperty(f)] = text
			if a, ok := keywords.Lookup(f.Analyzer); ok {
				props[analyzedProperty(f, a)] = a.Analyze(text)
			}
		}
	}
	id := uuidOf(content.StableID("item-keywords", org, g.ID, v.ID))
	props[catalogIndexed] = catalogDateSupported(v.AcceptedAt) && catalogMetadataDatesSupported(g, metadata)
	if v.AcceptedAt != nil {
		props[catalogAcceptedAt] = v.AcceptedAt.UTC().Format(time.RFC3339Nano)
	}
	return projectionObject{Class: g.Collection, ID: id, Properties: props}
}

// segmentModalities lists the distinct modalities of a segmentation, sorted.
func segmentModalities(seg content.Segmentation) []string {
	var out []string
	for _, p := range seg.Segments {
		if m := p.Derivation.InferredModality(); !slices.Contains(out, m) {
			out = append(out, m)
		}
	}
	slices.Sort(out)
	return out
}

// publishAnchors leaves matching anchors untouched, including anchors written
// before routing properties were introduced. Batch upserts can change the
// document ID of an existing anchor, so on replay inspect only IDs that exist.
func (s *Store) publishAnchors(ctx context.Context, g content.Generation, org string, objects []projectionObject) error {
	if len(objects) == 0 {
		return nil
	}
	ids := make([]string, len(objects))
	for i, object := range objects {
		ids[i] = object.ID
	}
	rows, err := s.projectionRows(ctx, g.Collection, containsAny("id", ids), len(ids), searchOrder{}, nil, false)
	if err != nil {
		return err
	}
	exists := make(map[string]bool, len(rows))
	for _, row := range rows {
		exists[row.Additional.ID] = true
	}
	// A unified snapshot replaces the seed after enrichment. Find it by
	// segment when the seed ID is absent, so Publish replay does not restore it.
	var segments []string
	for _, object := range objects {
		if !exists[object.ID] && object.Properties[itemKind] == segmentKind {
			segments = append(segments, object.Properties["segmentId"].(string))
		}
	}
	snapshots := map[string]projectionRow{}
	if len(segments) > 0 {
		scope := and(generationFilter(ctx, org, g.ID), equal(itemKind, segmentKind))
		rows, err := s.projectionRows(ctx, g.Collection, and(scope, containsAny("segmentId", segments)),
			embeddingInventoryLimit, searchOrder{}, []string{"segmentId", embeddingRevision}, true)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if best, ok := snapshots[row.SegmentID]; !ok || compareEmbeddings(row, best) > 0 {
				snapshots[row.SegmentID] = row
			}
		}
		if len(rows) == embeddingInventoryLimit {
			for _, segment := range segments {
				if _, ok := snapshots[segment]; ok {
					continue
				}
				matched, err := s.projectionRows(ctx, g.Collection, and(scope, equal("segmentId", segment)),
					1, searchOrder{field: embeddingRevision, desc: true}, []string{"segmentId"}, false)
				if err != nil {
					return err
				}
				if len(matched) > 0 {
					snapshots[segment] = matched[0]
				}
			}
		}
	}
	pending := objects[:0]
	for _, object := range objects {
		id := object.ID
		if object.Properties[itemKind] == segmentKind {
			if row, ok := snapshots[object.Properties["segmentId"].(string)]; ok {
				id = row.Additional.ID
			}
		}
		if exists[object.ID] || id != object.ID {
			// Only stored properties are compared; never transfer vectors.
			stored, found, err := s.anchorProperties(ctx, g.Collection, id)
			if err != nil {
				return err
			}
			if found {
				if object.Properties[personsCoverageProperty] == true {
					for _, key := range []string{personsCoverageProperty, personsProperty} {
						want, expected := object.Properties[key]
						if !expected {
							continue
						}
						value := stored.Properties[key]
						if value == nil {
							// Preserve anchors published by an older writer and
							// report the missing proof even for a Version with no persons.
							delete(object.Properties, key)
							if report := retrieval.IncompletePersonsReporter(ctx); report != nil {
								report(object.Properties["versionId"].(string))
							}
						} else if !sameMetadata(value, want) {
							return errors.New("immutable persons projection mismatch")
						}
					}
				}
				item := object.Properties[itemKind] == "item"
				// Objects a previous binary wrote may lack properties added
				// since; their immutable bytes stay as written.
				tolerated := []string{modalitiesProperty}
				if item && stored.Properties[catalogIndexed] == nil {
					tolerated = append(tolerated, catalogIndexed, catalogAcceptedAt)
				}
				if !item {
					tolerated = []string{sourceNamespaceProperty, projectionPluginProperty, sourceMediaTypeProperty, modalityProperty, regionLabelProperty, displayPayload, compactDisplayProperty}
				}
				for _, key := range tolerated {
					if stored.Properties[key] == nil {
						delete(object.Properties, key)
					}
				}
				// A replay can encounter a legacy passage at this segment ID.
				// Its separate vectors still reference the legacy layout.
				if object.Properties[itemKind] == segmentKind && stored.Properties[itemKind] == "passage" {
					object.Properties[itemKind] = "passage"
				}
				if object.Properties[modalityProperty] == content.ModalityAudio && stored.Properties[modalityProperty] == content.ModalityText {
					object.Properties[modalityProperty] = content.ModalityText
				}
				if len(object.legacyModalities) > 0 && sameMetadata(stored.Properties[modalitiesProperty], object.legacyModalities) {
					object.Properties[modalitiesProperty] = object.legacyModalities
				}
				if sameProperties(stored.Properties, object.Properties) {
					continue
				}
				if item {
					return errors.New("immutable item projection mismatch")
				}
				if object.Properties[itemKind] == segmentKind {
					return errors.New("unified segment projection mismatch")
				}
			} else if object.Properties[itemKind] == segmentKind {
				// Embedding publication may have retired the selected
				// snapshot. Reconcile its successor on the next attempt.
				return retrieval.ErrProjectionMissing
			}
		}
		pending = append(pending, object)
	}
	return s.insertBatch(ctx, pending)
}
