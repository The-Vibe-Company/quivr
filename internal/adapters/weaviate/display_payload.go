package weaviate

import (
	"context"
	"encoding/json"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

const displayPayload = "displayPayload"
const compactDisplayPayload = "compactDisplayPayload"

func displayPayloadProperty(name string) map[string]any {
	// Weaviate only builds null-state and length indexes for searchable
	// or filterable properties, even when a collection enables them.
	return map[string]any{
		"name": name, "dataType": []string{"text"},
		"indexSearchable": false, "indexFilterable": false, "indexRangeFilters": false,
	}
}

type segmentDisplay struct {
	title    string
	metadata json.RawMessage
	lead     content.Segment
}

func newSegmentDisplay(v content.Version, seg content.Segmentation) segmentDisplay {
	d := segmentDisplay{title: content.Title(content.Command{Manifest: &v.Manifest})}
	if data := v.Extensions[content.CommonMetadataNamespace].Data; len(data) > 0 {
		d.metadata, _ = json.Marshal(data)
	}
	for _, p := range seg.Segments {
		if p.Text == "" || p.Derivation.Region != nil {
			continue
		}
		if d.lead.ID == "" || p.Derivation.Ordinal < d.lead.Derivation.Ordinal ||
			(p.Derivation.Ordinal == d.lead.Derivation.Ordinal && p.ID < d.lead.ID) {
			d.lead = p
		}
	}
	return d
}

func (d segmentDisplay) add(object *projectionObject, seg content.Segmentation, i int) {
	p := seg.Segments[i]
	payload := content.DisplayPayload{
		Title: d.title, CommonMetadata: d.metadata,
		Ordinal: p.Derivation.Ordinal, TotalPassages: len(seg.Segments), PartKey: p.PartKey,
		Start: p.Start, End: p.End, Region: p.Derivation.Region,
	}
	if p.Derivation.Ordinal > 0 && p.ID != d.lead.ID {
		payload.LeadSegmentID = d.lead.ID
	}
	if raw, err := json.Marshal(payload); err == nil {
		object.Properties[compactDisplayPayload] = string(raw)
	}
}

func (r itemRow) attachDisplay(c *content.Candidate) {
	if c.VersionID != "" && c.VersionID != r.VersionID {
		return
	}
	var payload content.DisplayPayload
	if r.CompactDisplay != "" && json.Unmarshal([]byte(r.CompactDisplay), &payload) == nil {
		payload.GenerationID, payload.VersionID, payload.SegmentID = r.GenerationID, r.VersionID, r.SegmentID
		payload.RecordID, payload.SegmentationID = r.RecordID, r.SegmentationID
		payload.LeadText = ""
		c.DisplayPayload, c.Text = &payload, r.Text
		return
	}
	if r.Display != "" {
		var legacy content.DisplayPayload
		if json.Unmarshal([]byte(r.Display), &legacy) == nil {
			c.DisplayPayload, c.Text = &legacy, r.Text
		}
	}
}

const displayReadBatch = 128

// Read the display copy in the ranked reply when its window is small.
func (s *Store) searchRankedPassages(ctx context.Context, collection string, branch searchBranch, where filter, depth int) ([]itemRow, error) {
	if depth <= displayReadBatch && s.hasProperties(collection, []string{displayPayload}) {
		rows, err := s.searchRows(ctx, collection, branch, where, searchOrder{}, depth, true, false, true)
		if err == nil || ctx.Err() != nil {
			return rows, err
		}
		// A reader may still be reaching a replica with the previous schema.
		// Repeat the ranked query with mandatory properties under the same deadline.
	}
	return s.searchRows(ctx, collection, branch, where, searchOrder{}, depth, true, false)
}

func (s *Store) ensureDisplaySchema(ctx context.Context, collection string) error {
	return s.ensurePropertiesLazy(ctx, collection, []string{displayPayload, compactDisplayPayload}, func() []map[string]any {
		// Add the legacy property first so old readers can still search.
		return []map[string]any{displayPayloadProperty(displayPayload), displayPayloadProperty(compactDisplayPayload)}
	})
}

const displaySchemaRefresh = 30 * time.Second

// Writers reconcile the additive property. Search processes can outlive a
// worker deployment, so remember an absent property only for a bounded time.
func (s *Store) noteDisplaySchema(collection string, present bool) {
	s.metadataMu.Lock()
	defer s.metadataMu.Unlock()
	if present {
		if s.metadataProperties == nil {
			s.metadataProperties = make(map[string]bool)
		}
		s.metadataProperties[collection+"/"+displayPayload] = true
		return
	}
	s.scheduleDisplayProbe(collection, time.Now())
}

func (s *Store) scheduleDisplayProbe(collection string, now time.Time) {
	if s.displaySchemaProbe == nil {
		s.displaySchemaProbe = make(map[string]time.Time)
	}
	s.displaySchemaProbe[collection] = now.Add(displaySchemaRefresh)
}

func (s *Store) displayAvailable(ctx context.Context, collection string) bool {
	s.metadataMu.Lock()
	legacy := s.metadataProperties[collection+"/"+displayPayload]
	if s.metadataProperties[collection+"/"+compactDisplayPayload] {
		s.metadataMu.Unlock()
		return true
	}
	now := time.Now()
	if now.Before(s.displaySchemaProbe[collection]) {
		s.metadataMu.Unlock()
		return legacy
	}
	s.scheduleDisplayProbe(collection, now)
	s.metadataMu.Unlock()

	var schema projectionPropertyNames
	if _, err := s.call(ctx, "GET", "/v1/schema/"+collection, nil, &schema); err != nil {
		return legacy
	}
	for _, prop := range schema.Properties {
		if prop.Name == displayPayload {
			s.noteDisplaySchema(collection, true)
			legacy = true
		}
		if prop.Name == compactDisplayPayload {
			s.noteCompactDisplaySchema(collection, true)
		}
	}
	return legacy
}

func (s *Store) noteCompactDisplaySchema(collection string, present bool) {
	if !present {
		return
	}
	s.metadataMu.Lock()
	defer s.metadataMu.Unlock()
	if s.metadataProperties == nil {
		s.metadataProperties = make(map[string]bool)
	}
	s.metadataProperties[collection+"/"+compactDisplayPayload] = true
}

// loadCandidateDisplay reads only the ranked candidates, after the broad
// passage scans and fusion. An absent or unreadable copy leaves the candidate
// eligible for the canonical hydration path.
func (s *Store) loadCandidateDisplay(ctx context.Context, collection, org string, candidates []content.Candidate) {
	for start := 0; start < len(candidates); start += displayReadBatch {
		batch := candidates[start:min(start+displayReadBatch, len(candidates))]
		ids := make([]string, 0, len(batch))
		generations := make([]string, 0, len(batch))
		seen := make(map[string]bool)
		for _, c := range batch {
			if c.DisplayPayload != nil {
				continue
			}
			ids = append(ids, c.SegmentID)
			if !seen[c.GenerationID] {
				generations = append(generations, c.GenerationID)
				seen[c.GenerationID] = true
			}
		}
		if len(ids) == 0 {
			continue
		}
		where := and(containsAny("segmentId", ids), equal(itemKind, segmentKind))
		if tenantFrom(ctx) == "" {
			where = and(where, equal("organization", org), containsAny("generationId", generations))
		}
		rows, err := s.searchRows(ctx, collection, searchBranch{}, where, searchOrder{}, len(ids), true, true, true)
		if err != nil {
			continue
		}
		copies := make(map[candidateID]itemRow, len(rows))
		for _, r := range rows {
			if r.Display != "" || r.CompactDisplay != "" {
				copies[rowCandidateKey(r, false)] = r
			}
		}
		for i := range batch {
			c := &batch[i]
			if c.DisplayPayload == nil {
				copies[candidateKey(*c, false)].attachDisplay(c)
			}
		}
	}
}

// Fetch each referenced lead once for the selected hits of a route.
// Hydration checks the expected lead ID and both passage digests in PostgreSQL.
func (s *Store) loadCandidateLeads(ctx context.Context, routes []retrieval.Route, org string, candidates []content.Candidate) {
	for _, route := range routes {
		g := route.Generation
		if !g.ItemKeywordsProjected {
			continue
		}
		tctx, err := tenantContext(ctx, g.Collection, org, route.CorpusID, g.ID)
		if err != nil {
			continue
		}
		type leadKey struct{ record, version, segmentation, segment string }
		byLead := make(map[leadKey][]*content.DisplayPayload)
		var ids []string
		for _, c := range candidates {
			d := c.DisplayPayload
			if c.GenerationID != g.ID || d == nil || d.LeadSegmentID == "" || d.LeadText != "" {
				continue
			}
			key := leadKey{d.RecordID, d.VersionID, d.SegmentationID, d.LeadSegmentID}
			if len(byLead[key]) == 0 {
				ids = append(ids, key.segment)
			}
			byLead[key] = append(byLead[key], d)
		}
		for start := 0; start < len(ids); start += displayReadBatch {
			batch := ids[start:min(start+displayReadBatch, len(ids))]
			where := and(generationFilter(tctx, org, g.ID), equal(itemKind, segmentKind),
				containsAny("segmentId", batch), routeVisibility(ctx, route.CorpusID))
			if tenantFrom(tctx) == "" {
				where = and(where, equal("corpusId", route.CorpusID))
			}
			rows, err := s.searchRows(tctx, g.Collection, searchBranch{}, where, searchOrder{}, 2*len(batch), true, true, true)
			if err != nil {
				continue
			}
			for _, row := range rows {
				if row.GenerationID != g.ID {
					continue
				}
				key := leadKey{row.RecordID, row.VersionID, row.SegmentationID, row.SegmentID}
				for _, d := range byLead[key] {
					d.LeadText = row.Text
				}
			}
		}
	}
}
