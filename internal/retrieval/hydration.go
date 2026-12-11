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

// hydrateRound hydrates fetched candidates across all non-profile requests in
// the round wave-by-wave, coalescing overlapping SegmentIDs into one batch
// lookup per wave so Postgres and blob reads are never duplicated across legs.
func (sv *server) hydrateRound(ctx context.Context, q Request, requests []plugins.CandidateRequest, fetched []*fetchedCandidates, served [][]plugins.Candidate) error {
	type legState struct {
		next     int
		out      []plugins.Candidate
		hydrated []content.Hydrated
		records  map[string]bool
	}
	routed := make(map[string]Route, len(sv.routes))
	for _, r := range sv.routes {
		routed[r.Generation.ID] = r
	}
	states := make([]*legState, len(requests))
	active := false
	for i, fc := range fetched {
		if fc == nil {
			continue
		}
		states[i] = &legState{out: []plugins.Candidate{}, hydrated: []content.Hydrated{}, records: map[string]bool{}}
		if len(fc.unique) > 0 && requests[i].K > 0 {
			active = true
		}
	}
	if !active {
		for i, st := range states {
			if st != nil {
				served[i] = st.out
			}
		}
		return nil
	}

	type legWave struct {
		candidates []content.Candidate
		indices    []int
	}

	// Lead passages of opted-in legs resolve inside the wave's own hydration
	// lookup when the repository inlines them.
	inlineLeads := sv.api.Speaks(plugins.FeatureRichRetrievalCandidates) && sv.s.Hydrator.HydratesLeads()
	for batch := 1; ; batch++ {
		waves := make([]legWave, len(requests))
		var combined []content.Candidate
		dedup := map[candidateKey]int{}
		overlap := false
		for i, st := range states {
			if st == nil {
				continue
			}
			unique := fetched[i].unique
			c := requests[i]
			if st.next >= len(unique) || len(st.out) >= c.K {
				continue
			}
			size := c.K - len(st.out)
			if st.next > 0 {
				if len(st.out) == 0 || batch == maxHydrationBatches {
					size = len(unique)
				} else {
					size = max(size, (size*st.next+len(st.out)-1)/len(st.out))
				}
			}
			wave := unique[st.next:min(len(unique), st.next+size)]
			st.next += len(wave)
			idxs := make([]int, len(wave))
			for j, f := range wave {
				key := candidateKeyOf(f)
				idx, ok := dedup[key]
				if !ok {
					idx = len(combined)
					dedup[key] = idx
					combined = append(combined, f)
				} else {
					overlap = true
				}
				if inlineLeads && c.IncludeLead {
					combined[idx].IncludeLead = true
				}
				idxs[j] = idx
			}
			waves[i] = legWave{candidates: wave, indices: idxs}
		}
		if len(combined) == 0 {
			break
		}
		phase := time.Now()
		hydrated, err := sv.hydrate(ctx, combined)
		sv.timing.Hydration += time.Since(phase)
		if err != nil {
			return err
		}
		// Each leg supplies its own score and optional attachments. Reuse
		// the common candidate fields for overlapping hits in this wave.
		var projected map[int]plugins.Candidate
		if overlap {
			projected = make(map[int]plugins.Candidate)
		}
		for i, wave := range waves {
			if len(wave.candidates) == 0 {
				continue
			}
			st := states[i]
			c := requests[i]
			for j, f := range wave.candidates {
				idx := wave.indices[j]
				h, ok := hydrated[idx]
				if !ok {
					continue
				}
				if fetched[i].modalityOmitted.Load() && len(fetched[i].requestedModalities) > 0 &&
					!slices.Contains(fetched[i].requestedModalities, h.Segment.Derivation.InferredModality()) {
					continue
				}
				// A vector hit on the served space counts only with its embedding
				// coverage, as in a semantic search.
				if c.Primitive == plugins.PrimitiveNearVector && (routed[f.GenerationID].Generation.Serves(c.Space) || q.EvaluationPlugin != "") && h.EmbeddingID == "" {
					continue
				}
				if c.GroupBy == plugins.GroupByRecord {
					if st.records[h.RecordID] {
						continue
					}
					st.records[h.RecordID] = true
				}
				candidate, ok := projected[idx]
				if !ok {
					candidate = sv.candidate(h, 0, "")
					if overlap {
						projected[idx] = candidate
					}
				}
				candidate.Score = f.Score
				st.out = append(st.out, candidate)
				st.hydrated = append(st.hydrated, h)
				sv.chain.addVisibleCandidate(visibilityCandidate(h, q))
				if len(st.out) == c.K {
					break
				}
			}
		}
	}
	withLeads := sv.api.Speaks(plugins.FeatureRichRetrievalCandidates)
	withThumbnails := sv.s.ThumbnailBytes != nil && sv.api.Speaks(plugins.FeatureCandidateThumbnails)
	var leadOuts [][]plugins.Candidate
	var leadHydrated [][]content.Hydrated
	var thumbnailLegs []thumbnailLeg
	for i, st := range states {
		if st == nil || len(st.out) == 0 {
			continue
		}
		if withLeads && requests[i].IncludeLead {
			leadOuts = append(leadOuts, st.out)
			leadHydrated = append(leadHydrated, st.hydrated)
		}
		if withThumbnails && requests[i].Thumbnails > 0 {
			thumbnailLegs = append(thumbnailLegs, thumbnailLeg{st.out, st.hydrated, requests[i].Thumbnails})
		}
	}
	if err := sv.attachRoundExtras(ctx, q, leadOuts, leadHydrated, thumbnailLegs); err != nil {
		return err
	}
	for i, st := range states {
		if st != nil {
			served[i] = st.out
		}
	}
	return nil
}

func (sv *server) attachRoundExtras(ctx context.Context, q Request, leadOuts [][]plugins.Candidate, leadHydrated [][]content.Hydrated, thumbnailLegs []thumbnailLeg) error {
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

type hydratedCandidate struct {
	content.Hydrated
	// Only the exact canonical lookup can reuse this entry. Composed hits
	// and delegated reads leave the key unset.
	key candidateKey
}

type segmentationKey struct {
	versionID, segmentationID, generationID string
	evaluationPlugin, evaluationSpace       string
}

func segmentationKeyOf(h content.Hydrated, f content.Candidate) segmentationKey {
	return segmentationKey{h.VersionID, h.SegmentationID, h.GenerationID, f.EvaluationPlugin, f.EvaluationSpace}
}

// hydrate reads candidates from canonical storage in one batch. Within the
// same unrestricted profile invocation, repeated lookups reuse metadata and
// an inline lead resolved for another passage of the same segmentation.
func (sv *server) hydrate(ctx context.Context, found []content.Candidate) (map[int]content.Hydrated, error) {
	out := make(map[int]content.Hydrated, len(found))
	_, enforced := visibility.Principals(ctx)
	var batch []content.Candidate
	var at []int
	inlineLeads := sv.s.Hydrator.HydratesLeads()
	sv.mu.Lock()
	for i, f := range found {
		if !enforced {
			key := candidateKeyOf(f)
			if entry, cached := sv.hydrated[f.SegmentID]; cached && entry.key == key {
				h := entry.Hydrated
				if f.IncludeLead && inlineLeads && h.Lead == nil && h.Segment.Derivation.Ordinal > 0 {
					h.Lead = sv.leads[segmentationKeyOf(h, f)]
				}
				if !f.IncludeLead || !inlineLeads || h.Lead != nil || h.Segment.Derivation.Ordinal <= 0 {
					out[i] = h
					continue
				}
			}
			if sv.absent[key] {
				continue
			}
		}
		batch, at = append(batch, f), append(at, i)
	}
	sv.mu.Unlock()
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
	var hydrated map[int]content.Hydrated
	err := guard(ctx, "content.hydrate", func() (err error) {
		hydrated, err = sv.s.Hydrator.Hydrate(ctx, sv.scope, batch)
		return err
	})
	if err != nil {
		return nil, unavailable(err)
	}
	sv.mu.Lock()
	defer sv.mu.Unlock()
	for j, f := range batch {
		h, ok := hydrated[j]
		if enforced {
			if ok {
				out[at[j]] = h
				sv.hydrated[h.Segment.ID] = hydratedCandidate{Hydrated: h}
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
		if entry := sv.hydrated[h.Segment.ID]; entry.key == key && h.Lead == nil {
			h.Lead = entry.Lead
		}
		out[at[j]] = h
		sv.hydrated[h.Segment.ID] = hydratedCandidate{Hydrated: h, key: key}
	}
	return out, nil
}

// candidate preserves the single-Part text/offset contract for older rankers.
func (sv *server) candidate(h content.Hydrated, score float64, explanation string) plugins.Candidate {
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
func (sv *server) attachLeads(ctx context.Context, q Request, out []plugins.Candidate, hydrated []content.Hydrated) (time.Duration, error) {
	if len(out) == 0 || len(out) != len(hydrated) {
		return 0, nil
	}
	return sv.attachLeadsBatch(ctx, q, [][]plugins.Candidate{out}, [][]content.Hydrated{hydrated})
}

func (sv *server) attachLeadsBatch(ctx context.Context, q Request, outs [][]plugins.Candidate, hydrateds [][]content.Hydrated) (time.Duration, error) {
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
