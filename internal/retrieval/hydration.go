package retrieval

import (
	"context"
	"slices"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

// A hydrationLeg tracks one non-profile request across refill waves. Canonical
// hits are retained alongside the plugin candidates only for attachments.
type hydrationLeg struct {
	request     *plugins.CandidateRequest
	fetched     *fetchedCandidates
	next        int
	wave        []content.Candidate
	indices     []int // nil when this is the only active leg
	out         []plugins.Candidate
	attachments []*content.Hydrated
	records     map[string]bool
}

// advance sizes a refill using the fraction of previously visible results.
// On the last wave all remaining candidates can participate.
func (l *hydrationLeg) advance(batch int, inlineLeads bool) {
	l.wave, l.indices = nil, nil
	if l.fetched == nil {
		return
	}
	unique := l.fetched.unique
	if l.next >= len(unique) || len(l.out) >= l.request.K {
		return
	}
	size := l.request.K - len(l.out)
	if l.next > 0 {
		if len(l.out) == 0 || batch == maxHydrationBatches {
			size = len(unique)
		} else {
			size = max(size, (size*l.next+len(l.out)-1)/len(l.out))
		}
	}
	l.wave = unique[l.next:min(len(unique), l.next+size)]
	l.next += len(l.wave)
	if inlineLeads && l.request.IncludeLead {
		// fetchCandidates owns a distinct slice per leg.
		for i := range l.wave {
			l.wave[i].IncludeLead = true
		}
	}
}

// hydrationWave joins legs by canonical lookup identity. A lone leg already
// contains distinct segments and needs neither a copy nor an index map.
func hydrationWave(legs []hydrationLeg, batch int, inlineLeads bool) ([]content.Candidate, bool) {
	var single []content.Candidate
	total := 0
	for i := range legs {
		legs[i].advance(batch, inlineLeads)
		if wave := legs[i].wave; len(wave) > 0 {
			single = wave
			total += len(wave)
		}
	}
	if len(single) == total {
		return single, false
	}
	combined := make([]content.Candidate, 0, total)
	dedup := make(map[candidateKey]int, total)
	for i := range legs {
		l := &legs[i]
		if len(l.wave) == 0 {
			continue
		}
		l.indices = make([]int, len(l.wave))
		for j, f := range l.wave {
			key := candidateKeyOf(f)
			idx, ok := dedup[key]
			if !ok {
				idx = len(combined)
				dedup[key] = idx
				combined = append(combined, f)
			} else if f.IncludeLead {
				combined[idx].IncludeLead = true
			}
			l.indices[j] = idx
		}
	}
	return combined, len(combined) < total
}

func (l *hydrationLeg) accepts(f content.Candidate, h *content.Hydrated, route *Route, evaluation bool) bool {
	if l.fetched.modalityOmitted.Load() && len(l.fetched.requestedModalities) > 0 &&
		!slices.Contains(l.fetched.requestedModalities, h.Segment.Derivation.InferredModality()) {
		return false
	}
	// A vector hit on a served space must have embedding coverage.
	if l.request.Primitive == plugins.PrimitiveNearVector && (route.Generation.Serves(l.request.Space) || evaluation) && h.EmbeddingID == "" {
		return false
	}
	if l.records != nil {
		if l.records[h.RecordID] {
			return false
		}
		l.records[h.RecordID] = true
	}
	return true
}

// hydrateRound coalesces the wave across all active legs, retaining each
// leg's score and attachment requests. Profile legs already have a result.
func (sv *server) hydrateRound(ctx context.Context, q Request, requests []plugins.CandidateRequest, fetched []*fetchedCandidates, served [][]plugins.Candidate) error {
	withLeads := sv.api.Speaks(plugins.FeatureRichRetrievalCandidates)
	withThumbnails := sv.s.ThumbnailBytes != nil && sv.api.Speaks(plugins.FeatureCandidateThumbnails)
	legs := make([]hydrationLeg, len(requests))
	for i, fc := range fetched {
		if fc == nil {
			continue
		}
		c := &requests[i]
		capacity := min(max(0, c.K), len(fc.unique))
		l := &legs[i]
		l.request, l.fetched = c, fc
		l.out = make([]plugins.Candidate, 0, capacity)
		if (withLeads && c.IncludeLead) || (withThumbnails && c.Thumbnails > 0) {
			l.attachments = make([]*content.Hydrated, 0, capacity)
		}
		if c.GroupBy == plugins.GroupByRecord {
			l.records = make(map[string]bool, capacity)
		}
	}
	inlineLeads := withLeads && sv.s.Hydrator.HydratesLeads()
	for batch := 1; ; batch++ {
		combined, overlap := hydrationWave(legs, batch, inlineLeads)
		if len(combined) == 0 {
			break
		}
		phase := time.Now()
		hydrated, err := sv.hydrate(ctx, combined)
		sv.timing.Hydration += time.Since(phase)
		if err != nil {
			return err
		}
		// Overlapping results share projection work, never scores.
		var projected map[int]plugins.Candidate
		if overlap {
			projected = make(map[int]plugins.Candidate)
		}
		for i := range legs {
			l := &legs[i]
			for j, f := range l.wave {
				idx := j
				if l.indices != nil {
					idx = l.indices[j]
				}
				h := hydrated[idx]
				if h == nil || !l.accepts(f, h, sv.byGeneration[f.GenerationID], q.EvaluationPlugin != "") {
					continue
				}
				candidate, ok := projected[idx]
				if !ok {
					candidate = sv.candidate(h, 0, "")
					if overlap {
						projected[idx] = candidate
					}
				}
				candidate.Score = f.Score
				l.out = append(l.out, candidate)
				if l.attachments != nil {
					l.attachments = append(l.attachments, h)
				}
				sv.chain.addVisibleCandidate(visibilityCandidate(*h, q))
				if len(l.out) == l.request.K {
					break
				}
			}
		}
	}
	var leadOuts [][]plugins.Candidate
	var leadHydrated [][]*content.Hydrated
	var thumbnailLegs []thumbnailLeg
	for i := range legs {
		l := &legs[i]
		if l.fetched == nil {
			continue
		}
		served[i] = l.out
		if len(l.attachments) == 0 {
			continue
		}
		if withLeads && l.request.IncludeLead {
			leadOuts = append(leadOuts, l.out)
			leadHydrated = append(leadHydrated, l.attachments)
		}
		if withThumbnails && l.request.Thumbnails > 0 {
			thumbnailLegs = append(thumbnailLegs, thumbnailLeg{l.out, l.attachments, l.request.Thumbnails})
		}
	}
	return sv.attachRoundExtras(ctx, q, leadOuts, leadHydrated, thumbnailLegs)
}

func (sv *server) attachRoundExtras(ctx context.Context, q Request, leadOuts [][]plugins.Candidate, leadHydrated [][]*content.Hydrated, thumbnailLegs []thumbnailLeg) error {
	switch {
	case len(leadOuts) == 0:
		sv.timing.Hydration += sv.s.attachThumbnailsBatch(ctx, thumbnailLegs)
		return nil
	case len(thumbnailLegs) == 0:
		elapsed, err := sv.attachLeadsBatch(ctx, q, leadOuts, leadHydrated)
		sv.timing.Hydration += elapsed
		return err
	}

	// Both lanes read the hydrated hits and write distinct candidate fields.
	// Join before exposing candidates to the ranker and charge the overlap once.
	start := time.Now()
	group, ctx := errgroup.WithContext(ctx)
	group.Go(func() error {
		return guard(ctx, "candidate.leads", func() error {
			_, err := sv.attachLeadsBatch(ctx, q, leadOuts, leadHydrated)
			return err
		})
	})
	group.Go(func() error {
		return guard(ctx, "candidate.thumbnails", func() error {
			sv.s.attachThumbnailsBatch(ctx, thumbnailLegs)
			return nil
		})
	})
	err := group.Wait()
	sv.timing.Hydration += time.Since(start)
	return err
}

// candidateKey identifies a lookup within a fixed organization and scope.
type candidateKey struct {
	segmentID, generationID, versionID string
	evaluationPlugin, evaluationSpace  string
}

func candidateKeyOf(f content.Candidate) candidateKey {
	return candidateKey{f.SegmentID, f.GenerationID, f.VersionID, f.EvaluationPlugin, f.EvaluationSpace}
}

// A transcript owns each hit independently. Replacing a candidate can
// release the previous result even when other hits from its round survive.
type hydratedCandidate struct {
	value *content.Hydrated
	// Only the exact canonical lookup can reuse this entry. Composed hits
	// and delegated reads leave the key unset.
	key candidateKey
}

func (entry hydratedCandidate) hit() content.Hydrated {
	if entry.value == nil {
		return content.Hydrated{}
	}
	return *entry.value
}

// reserveHits sizes the transcript from the first nonempty batch. The
// caller holds sv.mu while recording the hits.
func (sv *server) reserveHits(n int) {
	if sv.hydrated == nil && n > 0 {
		sv.hydrated = make(map[string]hydratedCandidate, n)
	}
}

type segmentationKey struct {
	versionID, segmentationID, generationID string
	evaluationPlugin, evaluationSpace       string
}

func segmentationKeyOf(h *content.Hydrated, f content.Candidate) segmentationKey {
	return segmentationKey{h.VersionID, h.SegmentationID, h.GenerationID, f.EvaluationPlugin, f.EvaluationSpace}
}

// cachedHydration is called with sv.mu held. A lead found in a later
// round can enrich this result without mutating a hit another leg reads.
func (sv *server) cachedHydration(f content.Candidate, key candidateKey, inlineLeads bool) *content.Hydrated {
	entry, ok := sv.hydrated[f.SegmentID]
	if !ok || entry.key != key {
		return nil
	}
	h := entry.value
	if !f.IncludeLead || !inlineLeads || h.Lead != nil || h.Segment.Derivation.Ordinal <= 0 {
		return h
	}
	lead := sv.leads[segmentationKeyOf(h, f)]
	if lead == nil {
		return nil
	}
	withLead := *h
	withLead.Lead = lead
	return &withLead
}

// hydrationInputs omits lookups resolved by earlier rounds. Delegated
// queries always recheck against current grants. For the common first lookup
// there is no remapping, so both the positions and prior hits are nil.
func (sv *server) hydrationInputs(found []content.Candidate, enforced, inlineLeads bool) (batch []content.Candidate, at []int, out map[int]*content.Hydrated) {
	if enforced {
		return found, nil, nil
	}
	sv.mu.Lock()
	defer sv.mu.Unlock()
	if len(sv.hydrated) == 0 && len(sv.absent) == 0 {
		return found, nil, nil
	}
	out = make(map[int]*content.Hydrated, len(found))
	for i, f := range found {
		key := candidateKeyOf(f)
		if h := sv.cachedHydration(f, key, inlineLeads); h != nil {
			out[i] = h
			continue
		}
		if sv.absent[key] {
			continue
		}
		batch, at = append(batch, f), append(at, i)
	}

	return batch, at, out
}

// hydrate reads candidates from canonical storage in one batch. Within the
// same unrestricted profile invocation, repeated lookups reuse metadata and
// an inline lead resolved for another passage of the same segmentation.
func (sv *server) hydrate(ctx context.Context, found []content.Candidate) (map[int]*content.Hydrated, error) {
	_, enforced := visibility.Principals(ctx)
	inlineLeads := sv.s.Hydrator.HydratesLeads()
	batch, at, out := sv.hydrationInputs(found, enforced, inlineLeads)
	if len(batch) == 0 {
		return out, nil
	}
	if inlineLeads && slices.ContainsFunc(batch, func(f content.Candidate) bool { return f.IncludeLead }) {
		if leads, ok := sv.s.Projection.(LeadPassageProjection); ok {
			// Lead copies are read only within this search's routes and
			// used only when they match their canonical digests.
			routes, org := sv.routes, sv.scope.Organization
			ctx = content.WithLeadPassages(ctx, func(ctx context.Context, requests []content.LeadPassage) (map[int]string, error) {
				return leads.ReadLeadPassages(ctx, routes, org, requests)
			})
		}
	}
	var hydrated map[int]*content.Hydrated
	err := guard(ctx, "content.hydrate", func() (err error) {
		hydrated, err = sv.s.Hydrator.Hydrate(ctx, sv.scope, batch)
		return err
	})
	if err != nil {
		return nil, unavailable(err)
	}
	// A full lookup already returns the right indexes. Retain its map instead
	// of copying every canonical hit into a second map.
	if at == nil {
		out = hydrated
	}
	sv.mu.Lock()
	defer sv.mu.Unlock()
	sv.reserveHits(len(hydrated))
	for j, f := range batch {
		h, ok := hydrated[j]
		if enforced {
			if ok {
				sv.hydrated[h.Segment.ID] = hydratedCandidate{value: h}
			}
			continue
		}
		key := candidateKeyOf(f)
		if !ok {
			if sv.absent == nil {
				sv.absent = make(map[candidateKey]bool)
			}
			sv.absent[key] = true
			// Keep the original transcript entry for ranking or rechecks,
			// but disable further reuse of this lookup.
			if entry, exists := sv.hydrated[f.SegmentID]; exists && entry.key == key {
				entry.key = candidateKey{}
				sv.hydrated[f.SegmentID] = entry
			}
			continue
		}
		// An empty inline lead can mean the candidate is itself the lead.
		// Only a concrete lead can be shared with a different passage.
		if h.Lead != nil && h.Lead.SegmentID != "" && h.SegmentationID != "" && h.VersionID != "" {
			if sv.leads == nil {
				sv.leads = make(map[segmentationKey]*content.Lead)
			}
			sv.leads[segmentationKeyOf(h, f)] = h.Lead
		}
		if entry, exists := sv.hydrated[h.Segment.ID]; exists && entry.key == key && h.Lead == nil {
			h.Lead = entry.value.Lead
		}
		if at != nil {
			out[at[j]] = h
		}
		sv.hydrated[h.Segment.ID] = hydratedCandidate{value: h, key: key}
	}
	return out, nil
}

// candidate preserves the single-Part text/offset contract for older rankers.
func (sv *server) candidate(h *content.Hydrated, score float64, explanation string) plugins.Candidate {
	c := plugins.Candidate{SegmentID: h.Segment.ID, RecordID: h.RecordID, VersionID: h.VersionID, PartKey: h.Segment.PartKey,
		Text: h.Segment.AnchorText(), Start: h.Segment.Start, End: h.Segment.End, Score: score, Explanation: explanation}
	if len(h.Segment.Derivation.SourceRanges) > 0 && sv.api.Speaks(plugins.FeatureMultiPartSegments) {
		c.PassageText = h.Segment.Text
		c.SourceSeparator = h.Segment.Derivation.SourceSeparator
		for _, r := range h.Segment.Derivation.SourceRanges {
			c.SourceRanges = append(c.SourceRanges, plugins.SourceRange{PartKey: r.PartKey, Start: r.Start, End: r.End})
		}
	}
	if h.Segment.Derivation.Region != nil && sv.api.Speaks(plugins.FeatureMultimodalIngestion) {
		r := h.Segment.Derivation.Region
		c.Region = &plugins.ImageRegion{
			CoordinateSystem: r.CoordinateSystem,
			X:                r.X,
			Y:                r.Y,
			Width:            r.Width,
			Height:           r.Height,
			ImageWidth:       r.ImageWidth,
			ImageHeight:      r.ImageHeight,
			Label:            r.Label,
		}
	}
	if sv.api.Speaks(plugins.FeatureMultimodalRetrieval) {
		c.Modality = h.Segment.Derivation.InferredModality()
	}
	if anchor := h.Segment.Derivation.Temporal; sv.api.Speaks(plugins.FeatureCandidateTemporal) && anchor.Valid() {
		c.Temporal = &plugins.CandidateTemporal{Unit: anchor.Unit, StartMS: anchor.StartMS, EndMS: anchor.EndMS}
	}
	if sv.api.Speaks(plugins.FeatureRichRetrievalCandidates) {
		if title := truncateRunes(h.Title, maxCandidateTitleRunes); title != "" {
			c.Title = title
		}
		if len(h.CommonMetadata) > 0 && h.CommonMetadata[0] == '{' && string(h.CommonMetadata) != "{}" {
			c.CommonMetadata = sv.api.CandidateCommonMetadata(h.CommonMetadata)
		}
		ord := max(0, h.Segment.Derivation.Ordinal)
		c.PassageOrdinal = &ord
		if h.TotalPassages > 0 {
			c.TotalPassages = h.TotalPassages
		}
	}
	return c
}

const (
	maxCandidateTitleRunes       = 1024
	maxCandidateLeadPassageRunes = 16384
)

func truncateRunes(s string, maxRunes int) string {
	if s == "" || maxRunes <= 0 {
		return ""
	}
	if len(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes])
}

// attachLeads attaches the opening (ordinal 0) text segment of each served
// candidate whose passage_ordinal > 0. A lead hydrated inline with its hit
// (content.LeadHydrator) is used as is; others are located and hydrated here,
// reusing the search's hydration cache and enforcing every canonical
// authorization, currentness, and routing fence.
// It returns the hydration time spent rather than mutating sv.timing so callers
// running in concurrent round goroutines (such as serveProfile) stay race-free.
func (sv *server) attachLeads(ctx context.Context, q Request, out []plugins.Candidate, hydrated []*content.Hydrated) (time.Duration, error) {
	if len(out) == 0 || len(out) != len(hydrated) {
		return 0, nil
	}
	return sv.attachLeadsBatch(ctx, q, [][]plugins.Candidate{out}, [][]*content.Hydrated{hydrated})
}

func (sv *server) attachLeadsBatch(ctx context.Context, q Request, outs [][]plugins.Candidate, hydrateds [][]*content.Hydrated) (time.Duration, error) {
	if len(outs) == 0 || len(outs) != len(hydrateds) {
		return 0, nil
	}
	setLead := func(c *plugins.Candidate, text string) {
		if text = truncateRunes(text, maxCandidateLeadPassageRunes); text != "" {
			c.LeadPassage = text
		}
	}
	var refs []content.LeadSegmentRef
	seenSeg := map[string]bool{}
	for leg, hydrated := range hydrateds {
		if len(outs[leg]) == 0 || len(outs[leg]) != len(hydrated) {
			continue
		}
		for i, h := range hydrated {
			if h.Segment.Derivation.Ordinal <= 0 {
				continue
			}
			if h.Lead != nil {
				if h.Lead.SegmentID != "" && h.Lead.SegmentID != h.Segment.ID {
					setLead(&outs[leg][i], h.Lead.Text)
				}
				continue
			}
			if h.SegmentationID == "" || h.VersionID == "" || seenSeg[h.SegmentationID] {
				continue
			}
			seenSeg[h.SegmentationID] = true
			refs = append(refs, content.LeadSegmentRef{VersionID: h.VersionID, SegmentationID: h.SegmentationID})
		}
	}
	if len(refs) == 0 {
		return 0, nil
	}
	var elapsed time.Duration
	phase := time.Now()
	var leadIDs map[string]string
	err := guard(ctx, "content.lead_segments", func() (err error) {
		leadIDs, err = sv.s.Hydrator.LeadSegments(ctx, sv.scope, refs)
		return err
	})
	elapsed += time.Since(phase)
	if err != nil {
		return elapsed, unavailable(err)
	}
	if len(leadIDs) == 0 {
		return elapsed, nil
	}
	var batch []content.Candidate
	segToLeadIdx := map[string]int{}
	for leg, hydrated := range hydrateds {
		if len(outs[leg]) == 0 || len(outs[leg]) != len(hydrated) {
			continue
		}
		for _, h := range hydrated {
			if h.Segment.Derivation.Ordinal <= 0 || h.Lead != nil {
				continue
			}
			leadID, ok := leadIDs[h.SegmentationID]
			if !ok || leadID == "" || leadID == h.Segment.ID {
				continue
			}
			if _, queued := segToLeadIdx[h.SegmentationID]; queued {
				continue
			}
			segToLeadIdx[h.SegmentationID] = len(batch)
			batch = append(batch, content.Candidate{
				SegmentID:        leadID,
				GenerationID:     h.GenerationID,
				EvaluationPlugin: q.EvaluationPlugin,
				EvaluationSpace:  q.Space,
			})
		}
	}
	if len(batch) == 0 {
		return elapsed, nil
	}
	phase = time.Now()
	leadHydrated, err := sv.hydrate(ctx, batch)
	elapsed += time.Since(phase)
	if err != nil {
		return elapsed, err
	}
	for leg, hydrated := range hydrateds {
		out := outs[leg]
		if len(out) == 0 || len(out) != len(hydrated) {
			continue
		}
		for i, h := range hydrated {
			if h.Segment.Derivation.Ordinal <= 0 || h.Lead != nil {
				continue
			}
			idx, ok := segToLeadIdx[h.SegmentationID]
			if !ok {
				continue
			}
			lh, ok := leadHydrated[idx]
			if !ok || lh.Segment.ID == h.Segment.ID {
				continue
			}
			setLead(&out[i], lh.Segment.Text)
		}
	}
	return elapsed, nil
}
