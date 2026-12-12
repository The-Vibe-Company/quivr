package weaviate

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"golang.org/x/sync/errgroup"
)

const (
	displayPayload         = "displayPayload"
	compactDisplayProperty = "compactDisplayPayload"
)

type compactDisplayPayload struct {
	CommonMetadata json.RawMessage `json:"cm,omitempty"`
	LeadSegmentID  string          `json:"l,omitempty"`
}

// segmentDisplay holds a document's compact display copies. Every passage
// of a document carries one of at most two payloads, which differ only by
// the lead reference, so both are encoded once per document and stored as
// boxed values: add then costs a map write per passage, not a marshal.
type segmentDisplay struct {
	leadID string
	// Either payload is nil when it would be empty, so the passage
	// carries no compact copy.
	shared, withLead any
}

func newSegmentDisplay(v content.Version, seg content.Segmentation) segmentDisplay {
	var metadata json.RawMessage
	if data := v.Extensions[content.CommonMetadataNamespace].Data; len(data) > 0 {
		metadata, _ = json.Marshal(data)
	}
	var lead *content.Segment
	for i := range seg.Segments {
		p := &seg.Segments[i]
		if p.Text == "" || p.Derivation.Region != nil {
			continue
		}
		if lead == nil || lead.ID == "" || p.Derivation.Ordinal < lead.Derivation.Ordinal ||
			(p.Derivation.Ordinal == lead.Derivation.Ordinal && p.ID < lead.ID) {
			lead = p
		}
	}
	d := segmentDisplay{shared: encodeCompactDisplay(compactDisplayPayload{CommonMetadata: metadata})}
	if lead != nil {
		d.leadID = lead.ID
	}
	if d.leadID == "" {
		d.withLead = d.shared
	} else {
		d.withLead = encodeCompactDisplay(compactDisplayPayload{CommonMetadata: metadata, LeadSegmentID: d.leadID})
	}
	return d
}

// encodeCompactDisplay returns the stored property value, or nil when the
// payload is empty or cannot be encoded.
func encodeCompactDisplay(payload compactDisplayPayload) any {
	if len(payload.CommonMetadata) == 0 && payload.LeadSegmentID == "" {
		return nil
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil
	}
	return string(raw)
}

// visualCropSegment reports whether a segment is a localized visual crop.
// The four corner crops of an image repeat the document's common metadata,
// which its text, full-frame and joint segments already carry, so writing it
// again on every crop only inflates the hot objects bucket. A labelled region
// smaller than the whole frame is localized too, while an unlabelled or
// full-frame region keeps the copy.
func visualCropSegment(p content.Segment) bool {
	region := p.Derivation.Region
	if region == nil {
		return false
	}
	if strings.HasPrefix(region.Label, "visual_crop_") {
		return true
	}
	fullFrame := region.X == 0 && region.Y == 0 && region.Width == 1 && region.Height == 1
	return region.Label != "" && !fullFrame
}

func (d *segmentDisplay) add(object *projectionObject, p content.Segment) {
	if visualCropSegment(p) {
		return
	}
	payload := d.shared
	if p.Derivation.Ordinal > 0 && p.ID != d.leadID {
		payload = d.withLead
	}
	if payload != nil {
		object.Properties[compactDisplayProperty] = payload
	}
}

func markPassageTextRead(rows []itemRow, text bool) []itemRow {
	if text {
		for i := range rows {
			rows[i].passageTextRead = true
		}
	}
	return rows
}

func (r itemRow) rememberDisplay(rows map[displayRowID]itemRow) {
	if r.hasDisplay() {
		rows[displayRowKey(r)] = r
	}
}

func (r itemRow) hasDisplay() bool {
	return r.Display != "" || r.CompactDisplay != "" || r.hasPassageCopy()
}

// An image passage can have no projected text. Only use its Version ID as
// a hint after a passage read; canonical hydration decides whether it is an image.
func (r itemRow) hasPassageCopy() bool {
	return r.Text != "" || (r.passageTextRead && r.VersionID != "")
}

func (r itemRow) attachDisplay(c *content.Candidate) {
	if !r.hasDisplay() || r.SegmentID != c.SegmentID || r.GenerationID != c.GenerationID ||
		(c.VersionID != "" && c.VersionID != r.VersionID) {
		return
	}
	if r.CompactDisplay != "" {
		var payload compactDisplayPayload
		if json.Unmarshal([]byte(r.CompactDisplay), &payload) == nil {
			c.DisplayPayload = &content.DisplayPayload{
				Compact: true, VersionID: r.VersionID, CommonMetadata: payload.CommonMetadata, LeadSegmentID: payload.LeadSegmentID,
			}
			c.Text = r.Text
			return
		}
	}
	var payload content.DisplayPayload
	if r.Display != "" && json.Unmarshal([]byte(r.Display), &payload) == nil {
		c.DisplayPayload, c.Text = &payload, r.Text
	} else if r.hasPassageCopy() {
		c.DisplayPayload = &content.DisplayPayload{Compact: true, VersionID: r.VersionID}
		c.Text = r.Text
	}
}

const (
	inlineDisplayRowLimit  = 200
	displayReadBatch       = 128
	displayReadConcurrency = 4
)

var errDisplayUnavailable = errors.New("projection display property unavailable")

// Read the display copy in the ranked reply when its window is small.
func (s *Store) searchRankedPassages(ctx context.Context, collection string, branch searchBranch, where filter, depth int) ([]itemRow, error) {
	// Ranking fans out to every matching sub-tenant and keeps only the
	// merged top depth. Inline text and display would transfer a full window
	// from each sub-tenant only to discard most of it, so a multi-shard read
	// ranks on identities alone and the final winners read their display.
	if shardFanoutSpans(ctx, where) {
		return s.searchRows(ctx, collection, branch, where, searchOrder{}, depth, true, false)
	}
	expectedRows := depth
	// Grouped replies yield one ranked row per group. The response byte
	// limit still applies to every object on the wire, including runner-ups.
	if branch.groupBy != "" && branch.groupCount > 0 {
		expectedRows = min(depth, branch.groupCount)
	}
	if expectedRows <= inlineDisplayRowLimit {
		// All callers rank ItemKeywordsProjected passages, whose required
		// schema includes passageText and versionId. Display fields are additive.
		fields := s.cachedDisplayFields(collection)
		rows, err := s.searchRows(ctx, collection, branch, where, searchOrder{}, depth, true, true, fields...)
		if err != nil && !errors.Is(err, errGroupByUnavailable) && len(fields) > 0 && ctx.Err() == nil {
			// A replica can lag the optional schema without missing passage text.
			rows, err = s.searchRows(ctx, collection, branch, where, searchOrder{}, depth, true, true)
		}
		if !errors.Is(err, errResponseLimit) || ctx.Err() != nil {
			return rows, err
		}
		// Preserve the ranked window when adding text exceeds its byte budget.
	}
	return s.searchRows(ctx, collection, branch, where, searchOrder{}, depth, true, false)
}

func (s *Store) ensureDisplaySchema(ctx context.Context, collection string) error {
	return s.ensurePropertiesLazy(ctx, collection, []string{compactDisplayProperty}, func() []map[string]any {
		// The display copy does not participate in ranking or filtering.
		return []map[string]any{{
			"name": compactDisplayProperty, "dataType": []string{"text"},
			"indexSearchable": false, "indexFilterable": false, "indexRangeFilters": false,
		}}
	})
}

const displaySchemaRefresh = 30 * time.Second

func (s *Store) noteDisplaySchema(collection string, legacy, compact bool) {
	s.metadataMu.Lock()
	defer s.metadataMu.Unlock()
	if legacy || compact {
		if s.metadataProperties == nil {
			s.metadataProperties = make(map[string]bool)
		}
		if legacy {
			s.metadataProperties[collection+"/"+displayPayload] = true
		}
		if compact {
			s.metadataProperties[collection+"/"+compactDisplayProperty] = true
		}
		delete(s.displaySchemaProbe, collection)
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

func (s *Store) invalidateDisplaySchema(collection string) {
	s.metadataMu.Lock()
	defer s.metadataMu.Unlock()
	delete(s.metadataProperties, collection+"/"+compactDisplayProperty)
	delete(s.metadataProperties, collection+"/"+displayPayload)
	// A schema read can reach a different replica than Search. Back off
	// before probing so subsequent searches can use the required fields.
	s.scheduleDisplayProbe(collection, time.Now())
}

func (s *Store) cachedDisplayFields(collection string) []string {
	s.metadataMu.Lock()
	defer s.metadataMu.Unlock()
	var fields []string
	for _, field := range [...]string{compactDisplayProperty, displayPayload} {
		if s.metadataProperties[collection+"/"+field] {
			fields = append(fields, field)
		}
	}
	return fields
}

func (s *Store) displayAvailable(ctx context.Context, collection string) bool {
	if len(s.cachedDisplayFields(collection)) > 0 {
		return true
	}
	return s.probeDisplaySchema(ctx, collection, false)
}

// Probe a known legacy schema only when a display read comes back empty.
// This also lets a long-lived reader follow an additive writer rollout.
func (s *Store) probeDisplaySchema(ctx context.Context, collection string, missingLegacy bool) bool {
	s.metadataMu.Lock()
	compact := s.metadataProperties[collection+"/"+compactDisplayProperty]
	legacy := s.metadataProperties[collection+"/"+displayPayload]
	if compact || (legacy && !missingLegacy) {
		s.metadataMu.Unlock()
		return true
	}
	now := time.Now()
	if now.Before(s.displaySchemaProbe[collection]) {
		s.metadataMu.Unlock()
		return false
	}
	s.scheduleDisplayProbe(collection, now)
	s.metadataMu.Unlock()

	var schema projectionPropertyNames
	if _, err := s.call(ctx, "GET", "/v1/schema/"+collection, nil, &schema); err != nil {
		return false
	}
	for _, prop := range schema.Properties {
		legacy = legacy || prop.Name == displayPayload
		compact = compact || prop.Name == compactDisplayProperty
	}
	if !missingLegacy || compact {
		s.noteDisplaySchema(collection, legacy, compact)
	}
	return compact || (legacy && !missingLegacy)
}

// A replay may find either format or a segment written before display
// projection existed. Verify the compact copy whenever the object has one.
func replayDisplayProperties(stored, want map[string]any) map[string]any {
	for _, property := range [...]string{displayPayload, compactDisplayProperty} {
		if stored[property] == nil && want[property] != nil {
			want = maps.Clone(want)
			delete(want, property)
		}
	}
	return want
}

type displayRowID struct {
	candidateID
	versionID string
}

func displayRowKey(r itemRow) displayRowID {
	return displayRowID{rowCandidateKey(r, false), r.VersionID}
}

func displayCandidateKey(c content.Candidate, segmentID string) displayRowID {
	version := c.VersionID
	if version == "" && c.DisplayPayload != nil {
		version = c.DisplayPayload.VersionID
	}
	return displayRowID{candidateID{c.GenerationID, segmentID}, version}
}

func copyDisplayLeads(candidates []content.Candidate, rows map[displayRowID]itemRow) {
	for i := range candidates {
		c := &candidates[i]
		d := c.DisplayPayload
		if d != nil && d.Compact && d.LeadSegmentID != "" {
			d.LeadText = rows[displayCandidateKey(*c, d.LeadSegmentID)].Text
		}
	}
}

func displayIDs(candidates []content.Candidate, rows map[displayRowID]itemRow, leads bool) []displayRowID {
	var ids []displayRowID
	for _, c := range candidates {
		if leads {
			if d := c.DisplayPayload; d != nil && d.Compact && d.LeadSegmentID != "" && d.LeadText == "" {
				ids = append(ids, displayCandidateKey(c, d.LeadSegmentID))
			}
		} else if c.DisplayPayload == nil {
			ids = append(ids, displayCandidateKey(c, c.SegmentID))
		}
	}
	return slices.DeleteFunc(ids, func(id displayRowID) bool { return rows[id].Text != "" })
}

func (s *Store) readDisplayRows(ctx context.Context, collection, org string, ids []displayRowID, fields []string, into map[displayRowID]itemRow) {
	if len(ids) == 0 {
		return
	}
	if len(ids) > 1 {
		// Candidates can share a lead passage. Deduplicate across batches
		// and keep the caller's IDs intact for its schema-refresh retry.
		seen := make(map[displayRowID]struct{}, len(ids))
		unique := make([]displayRowID, 0, len(ids))
		for _, id := range ids {
			if _, exists := seen[id]; !exists {
				seen[id] = struct{}{}
				unique = append(unique, id)
			}
		}
		ids = unique
	}
	if len(ids) <= displayReadBatch {
		mergeDisplayBatch(ids, s.readDisplayBatch(ctx, collection, org, ids, fields), into)
		return
	}

	batches := slices.Collect(slices.Chunk(ids, displayReadBatch))
	results := make([][]itemRow, len(batches))
	var group errgroup.Group
	group.SetLimit(displayReadConcurrency)
	for i, batch := range batches {
		goRecover(ctx, &group, "read_display_batch", func() error {
			results[i] = s.readDisplayBatch(ctx, collection, org, batch, fields)
			return nil
		})
	}
	// Display is best-effort. Merge all successful reads in request order
	// because different batches can return overlapping rows.
	_ = group.Wait()
	for i, batch := range batches {
		mergeDisplayBatch(batch, results[i], into)
	}
}

// displayBatchVersions lists the Versions of a batch's passages, if every
// passage names its Version.
func displayBatchVersions(batch []displayRowID) ([]string, bool) {
	var versions []string
	for _, id := range batch {
		if id.id == "" {
			continue
		}
		if id.versionID == "" {
			return nil, false
		}
		if !slices.Contains(versions, id.versionID) {
			versions = append(versions, id.versionID)
		}
	}
	return versions, len(versions) > 0
}

// A shared collection can contain the same segment in several generations.
// Independent sets are exact only if every generation needs every segment.
// Otherwise, unrelated copies can displace a requested row before the limit.
func sharedDisplayFilter(org string, batch []displayRowID, segments, generations []string) filter {
	organization := equal("organization", org)
	if len(generations) > 1 && len(segments) > 1 {
		byGeneration := make(map[string][]string, len(generations))
		pairs := 0
		for _, id := range batch {
			group := byGeneration[id.generationID]
			if id.id != "" && !slices.Contains(group, id.id) {
				byGeneration[id.generationID] = append(group, id.id)
				pairs++
			}
		}
		if pairs != len(generations)*len(segments) {
			clauses := make([]filter, len(generations))
			for i, generation := range generations {
				clauses[i] = and(equal("generationId", generation), containsAny("segmentId", byGeneration[generation]))
			}
			return and(organization, or(clauses...))
		}
	}
	return and(containsAny("segmentId", segments), organization, containsAny("generationId", generations))
}

func (s *Store) readDisplayBatch(ctx context.Context, collection, org string, batch []displayRowID, fields []string) []itemRow {
	if ctx.Err() != nil {
		return nil
	}
	segments := make([]string, 0, len(batch))
	generations := make([]string, 0, len(batch))
	seenSegments, seenGenerations := map[string]bool{}, map[string]bool{}
	target := 0
	for _, id := range batch {
		// Item anchors carry no segment ID and no display copy.
		if id.id == "" {
			continue
		}
		target++
		if !seenSegments[id.id] {
			segments = append(segments, id.id)
			seenSegments[id.id] = true
		}
		if !seenGenerations[id.generationID] {
			generations = append(generations, id.generationID)
			seenGenerations[id.generationID] = true
		}
	}
	if len(segments) == 0 {
		return nil
	}
	// A non-empty segmentId already identifies a passage or unified segment,
	// so the corpus-wide itemKind bitmap would only be intersected with its
	// much smaller posting list. Legacy vector objects can share a segmentId,
	// so read the kind and apply the same clause in Go. Widening the read
	// when those duplicates crowd the window keeps the old row selection.
	var where filter
	if tenantFrom(ctx) == "" {
		where = sharedDisplayFilter(org, batch, segments, generations)
	} else {
		where = containsAny("segmentId", segments)
	}
	if shardFanoutFrom(ctx) != nil {
		// The passages belong to these Versions: pinning them sends the read
		// only to their sub-tenants of a sharded generation.
		if versions, ok := displayBatchVersions(batch); ok {
			where = and(where, containsAny("versionId", versions))
		}
	}
	limit, maxLimit := target, max(displayReadBatch*8, target*8)
	for {
		rows, err := s.searchRowFields(ctx, collection, searchBranch{}, where, searchOrder{}, limit, true, true, []string{itemKind}, fields)
		if err != nil && ctx.Err() == nil && len(fields) == 2 {
			rows, err = s.searchRowFields(ctx, collection, searchBranch{}, where, searchOrder{}, limit, true, true, []string{itemKind}, []string{displayPayload})
		}
		if err != nil {
			return nil
		}
		raw := len(rows)
		hasKind := slices.ContainsFunc(rows, func(r itemRow) bool { return r.Kind != "" })
		rows = slices.DeleteFunc(rows, func(r itemRow) bool {
			if r.SegmentID == "" {
				return true
			}
			if !hasKind {
				// An older replica may omit the property entirely; keep its
				// rows instead of losing the display text.
				return false
			}
			return r.Kind != segmentKind && r.Kind != "passage"
		})
		if len(rows) > target {
			rows = rows[:target]
		}
		if len(rows) >= target || raw < limit || limit >= maxLimit {
			return rows
		}
		limit = min(limit*2, maxLimit)
	}
}

func mergeDisplayBatch(batch []displayRowID, rows []itemRow, into map[displayRowID]itemRow) {
	if len(rows) == 0 {
		return
	}
	var unversioned map[candidateID]bool
	for _, id := range batch {
		if id.versionID == "" {
			if unversioned == nil {
				unversioned = make(map[candidateID]bool)
			}
			unversioned[id.candidateID] = true
		}
	}
	for _, r := range rows {
		// Item anchors never carry a display copy. Ignore them defensively so
		// a replica that returns one cannot shadow a segment row.
		if r.SegmentID == "" {
			continue
		}
		key := displayRowKey(r)
		into[key] = r
		if unversioned[key.candidateID] {
			into[displayRowID{candidateID: key.candidateID}] = r
		}
	}
}

// Attach display only for the final candidate window. Reuse rows already
// returned by ranking or a display read before requesting missing leads.
func (s *Store) loadCandidateDisplay(ctx context.Context, collection, org string, candidates []content.Candidate, rankedRows map[displayRowID]itemRow, includeLead bool) {
	fields := s.cachedDisplayFields(collection)
	refresh := len(fields) == 0 && s.displayAvailable(ctx, collection)
	if !refresh && slices.Equal(fields, []string{displayPayload}) {
		for _, c := range candidates {
			r := rankedRows[displayCandidateKey(c, c.SegmentID)]
			if r.hasPassageCopy() && r.Display == "" {
				// A compact writer may have replaced the legacy copy. A
				// usable passage must still give the reader a chance to
				// discover the new field and its lead and metadata.
				refresh = s.probeDisplaySchema(ctx, collection, true)
				break
			}
		}
	}
	if refresh {
		fields = s.cachedDisplayFields(collection)
	}
	rows := make(map[displayRowID]itemRow, len(candidates))
	for i := range candidates {
		c := &candidates[i]
		key := displayCandidateKey(*c, c.SegmentID)
		if r, ok := rankedRows[key]; ok {
			if refresh {
				// Prefer the full display read after discovering new fields.
				continue
			}
			r.attachDisplay(c)
			if c.DisplayPayload != nil {
				rows[key] = r
			}
		}
	}
	if includeLead {
		copyDisplayLeads(candidates, rows)
	}
	ids := displayIDs(candidates, rows, false)
	if (len(fields) > 0 || s.grpc != nil) && len(ids) > 0 {
		if includeLead {
			ids = append(ids, displayIDs(candidates, rows, true)...)
		}
		s.readDisplayRows(ctx, collection, org, ids, fields, rows)
		if slices.Equal(fields, []string{displayPayload}) {
			for _, id := range ids {
				if r := rows[id]; r.Text != "" && r.Display == "" && s.probeDisplaySchema(ctx, collection, true) {
					s.readDisplayRows(ctx, collection, org, ids, s.cachedDisplayFields(collection), rows)
					break
				}
			}
		}
		for i := range candidates {
			c := &candidates[i]
			if c.DisplayPayload == nil {
				key := displayCandidateKey(*c, c.SegmentID)
				rows[key].attachDisplay(c)
				if c.DisplayPayload == nil {
					rankedRows[key].attachDisplay(c)
				}
			}
		}
	}
	if includeLead {
		copyDisplayLeads(candidates, rows)
		for _, id := range displayIDs(candidates, rows, true) {
			if r, ok := rankedRows[id]; ok {
				rows[id] = r
			}
		}
		missing := displayIDs(candidates, rows, true)
		if len(missing) > 0 {
			s.readDisplayRows(ctx, collection, org, missing, nil, rows)
		}
		copyDisplayLeads(candidates, rows)
	}
}

var _ retrieval.LeadPassageProjection = (*Store)(nil)

// ReadLeadPassages reads the passage copies of leads with one batched display
// read per route. Each lead names its Version, so a sharded generation reads
// only the sub-tenants holding those Versions. A lead outside routes, or whose
// read fails, is simply absent: hydration then reads the canonical lead.
func (s *Store) ReadLeadPassages(ctx context.Context, routes []retrieval.Route, org string, leads []content.LeadPassage) (map[int]string, error) {
	byRoute := make(map[int][]int)
	for i, l := range leads {
		if l.SegmentID == "" || l.VersionID == "" || l.GenerationID == "" {
			continue
		}
		if at := slices.IndexFunc(routes, func(r retrieval.Route) bool {
			return r.CorpusID == l.CorpusID && r.Generation.ID == l.GenerationID
		}); at >= 0 {
			byRoute[at] = append(byRoute[at], i)
		}
	}
	out := make(map[int]string, len(leads))
	if len(byRoute) == 0 {
		return out, nil
	}
	if slices.ContainsFunc(routes, func(r retrieval.Route) bool { return generationShardCount(r.Generation) > 1 }) {
		ctx = withShardSlots(ctx)
	}
	var mu sync.Mutex
	var group errgroup.Group
	group.SetLimit(maxTenantSearches)
	for at, members := range byRoute {
		route := routes[at]
		goRecover(ctx, &group, "read_lead_passages", func() error {
			rctx, err := withShardFanout(ctx, route.Generation, org, route.CorpusID)
			if err != nil {
				return err
			}
			ids := make([]displayRowID, len(members))
			for j, i := range members {
				ids[j] = displayRowID{candidateID{route.Generation.ID, leads[i].SegmentID}, leads[i].VersionID}
			}
			rows := make(map[displayRowID]itemRow, len(ids))
			s.readDisplayRows(rctx, route.Generation.Collection, org, ids, nil, rows)
			mu.Lock()
			defer mu.Unlock()
			for j, i := range members {
				if text := rows[ids[j]].Text; text != "" {
					out[i] = text
				}
			}
			return nil
		})
	}
	// Copies are best-effort: a failed route only leaves its leads absent.
	_ = group.Wait()
	return out, nil
}

const maxInlineSparseVersions = 64

// maxSpeculativeInlineVersions bounds the versions whose passage window is
// read with text and display copies before it is known to fit. Past 25
// versions the window holds 400 to 512 rows, and on long-document corpora
// (above 16 passages per version, or 8 at 64 versions) it fills: the read
// then transfers megabytes of passage text and display copies only to
// discard them and repeat the scan without text. Larger windows use the
// metadata-only scan and read text just for ambiguous versions.
const maxSpeculativeInlineVersions = 25

// A complete small window needs neither the server's segment-ID sort nor
// another request for ambiguous passages. A full or duplicate window must
// use the canonical sorted scan, whose cutoff affects passage selection.
func (s *Store) smallSparsePassageWindow(ctx context.Context, collection string, where passageFilter, pin filter, versions, limit int) ([]itemRow, bool) {
	// A multi-shard window would read full passage text and display copies
	// from every sub-tenant only to let the merge discard most rows. Fall
	// back to the lean pinned scan; final winners read their display later.
	if shardFanoutSpans(ctx, pin) {
		return nil, false
	}
	if versions > maxInlineSparseVersions || versions > maxSpeculativeInlineVersions || s.grpc == nil {
		return nil, false
	}
	fields := s.cachedDisplayFields(collection)
	// Item anchors carry no text or display copy, so one extra row per
	// version keeps a complete window complete.
	rows, err := s.searchPinnedPassages(ctx, collection, where, pin, searchOrder{}, limit, versions, true, fields...)
	if err != nil && errors.Is(err, errDisplayUnavailable) && len(fields) > 0 && ctx.Err() == nil {
		// A replica can lag the optional schema without missing passage text.
		rows, err = s.searchPinnedPassages(ctx, collection, where, pin, searchOrder{}, limit, versions, true)
	}
	if err != nil || len(rows) >= limit {
		return nil, false
	}
	seen := make(map[candidateID]struct{}, len(rows))
	for _, r := range rows {
		key := rowCandidateKey(r, false)
		if _, dup := seen[key]; dup {
			return nil, false
		}
		seen[key] = struct{}{}
	}
	return rows, true
}

// searchPinnedPassageText is searchPassageText through searchPinnedPassages.
func (s *Store) searchPinnedPassageText(ctx context.Context, collection string, where passageFilter, pin filter, order searchOrder, limit, extraRows int) ([]itemRow, error) {
	if fields := s.cachedDisplayFields(collection); slices.Contains(fields, compactDisplayProperty) {
		rows, err := s.searchPinnedPassages(ctx, collection, where, pin, order, limit, extraRows, true, fields...)
		if err == nil || ctx.Err() != nil {
			return rows, err
		}
	}
	return s.searchPinnedPassages(ctx, collection, where, pin, order, limit, extraRows, true)
}

func (s *Store) searchPassageText(ctx context.Context, collection string, where filter, order searchOrder, limit int) ([]itemRow, error) {
	if fields := s.cachedDisplayFields(collection); slices.Contains(fields, compactDisplayProperty) {
		rows, err := s.searchRows(ctx, collection, searchBranch{}, where, order, limit, true, true, fields...)
		if err == nil || ctx.Err() != nil {
			return rows, err
		}
	}
	return s.searchRows(ctx, collection, searchBranch{}, where, order, limit, true, true)
}
