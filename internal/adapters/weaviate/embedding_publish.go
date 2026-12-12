package weaviate

import (
	"cmp"
	"context"
	"errors"
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

// PublishEmbeddings attaches named vectors by publishing a replacement
// snapshot before retiring the unified segment's seed or an older snapshot.
// Legacy passage and item keyword anchors remain immutable.
//
// Bulk-class calls for one tenant of a generation wait up to
// publishCoalesceWait to share one PublishEmbeddingsBatch call with
// concurrent siblings; live calls never wait. Either way PublishEmbeddings
// returns only once the call's own embeddings are written or have failed.
func (s *Store) PublishEmbeddings(ctx context.Context, g content.Generation, org string, data []content.EmbeddingData) error {
	if len(data) > 0 && s.embeddings.coalesces(ctx) {
		key := embeddingKey{org: org, corpusID: data[0].Artifact.CorpusID, generation: g.ID, collection: g.Collection, shard: coalesceShard(g, data[0].Artifact.VersionID)}
		return s.embeddings.submit(ctx, key, embeddingRequest{g: g, org: org, data: data})
	}
	return s.publishEmbeddingsDirect(ctx, g, org, data)
}

// publishEmbeddingsDirect is PublishEmbeddings for one call, without a window.
func (s *Store) publishEmbeddingsDirect(ctx context.Context, g content.Generation, org string, data []content.EmbeddingData) error {
	if !className.MatchString(g.Collection) {
		return errors.New("invalid embedding projection")
	}
	if err := s.ensureItemSchema(ctx, g); err != nil {
		return err
	}
	if err := s.ensureVectors(ctx, g); err != nil {
		return err
	}
	order, bySegment, err := embeddingsBySegment(g, org, data)
	if err != nil {
		return err
	}
	if len(order) == 0 {
		return nil
	}
	if g.Collection == InitialCollection {
		corpusID := data[0].Artifact.CorpusID
		for _, d := range data {
			if d.Artifact.CorpusID != corpusID {
				return errors.New("embedding projection spans tenants")
			}
		}
		if n := generationShardCount(g); n > 1 {
			return s.publishShardedEmbeddings(ctx, g, org, corpusID, data, n)
		}
		var err error
		ctx, err = tenantContext(ctx, g.Collection, org, corpusID, g.ID)
		if err != nil {
			return err
		}
	}
	return s.publishTenantEmbeddings(ctx, g, org, order, bySegment)
}

// publishShardedEmbeddings writes each Version's vectors to its sub-tenant,
// in shard order.
func (s *Store) publishShardedEmbeddings(ctx context.Context, g content.Generation, org, corpusID string, data []content.EmbeddingData, shardCount int) error {
	if slices.ContainsFunc(data, func(d content.EmbeddingData) bool { return d.Artifact.VersionID == "" }) {
		return errors.New("sharded projection write without a version")
	}
	for shard, group := range partitionByShard(data, shardCount, func(d content.EmbeddingData) string { return d.Artifact.VersionID }) {
		if len(group) == 0 {
			continue
		}
		sctx, err := shardContext(ctx, g.Collection, org, corpusID, g.ID, shardCount, shard)
		if err != nil {
			return err
		}
		order, bySegment, err := embeddingsBySegment(g, org, group)
		if err != nil {
			return err
		}
		if err := s.publishTenantEmbeddings(sctx, g, org, order, bySegment); err != nil {
			return err
		}
	}
	return nil
}

// publishTenantEmbeddings writes vectors whose objects all live in ctx's
// tenant.
func (s *Store) publishTenantEmbeddings(ctx context.Context, g content.Generation, org string, order []string, bySegment map[string][]encodedEmbedding) error {
	if !g.ItemKeywordsProjected {
		if err := s.ensureProperties(ctx, g.Collection, []map[string]any{embeddingRevisionProperty()}); err != nil {
			return err
		}
	}
	for segments := range slices.Chunk(order, projectionBatch) {
		if err := s.publishEmbeddingBatch(ctx, g, org, segments, bySegment); err != nil {
			return err
		}
	}
	return nil
}

// embeddingsBySegment validates data for g and groups it into one enriched
// object per segment, in the order segments first appear.
func embeddingsBySegment(g content.Generation, org string, data []content.EmbeddingData) ([]string, map[string][]encodedEmbedding, error) {
	var order []string
	bySegment := map[string][]encodedEmbedding{}
	for _, p := range data {
		e := p.Artifact
		if e.Organization != org || !g.Carries(e.SpaceID) {
			return nil, nil, errors.New("incompatible embedding projection")
		}
		raw, err := content.VectorBytes(p.Vector)
		if err != nil || content.Hash(raw) != e.Payload.SHA256 {
			return nil, nil, errors.New("embedding payload mismatch")
		}
		if _, ok := bySegment[e.SegmentID]; !ok {
			order = append(order, e.SegmentID)
		}
		bySegment[e.SegmentID] = append(bySegment[e.SegmentID], encodedEmbedding{EmbeddingData: p, raw: raw})
	}
	return order, bySegment, nil
}

// encodedEmbedding pairs an embedding with the payload validated against its
// checksum, which is exactly the payload the gRPC write sends.
type encodedEmbedding struct {
	content.EmbeddingData
	raw []byte
}

func (s *Store) embeddingObject(g content.Generation, org, segment string, vectors []encodedEmbedding) (projectionObject, error) {
	keys := make([]string, 0, len(vectors))
	named := make(map[string][]float32, len(vectors))
	encoded := make(map[string][]byte, len(vectors))
	checksums := make(map[string]string, len(vectors))
	for _, p := range vectors {
		name := s.VectorName(g, p.Artifact.SpaceID)
		checksum := p.Artifact.Payload.SHA256
		if old, ok := checksums[name]; ok && old != checksum {
			return projectionObject{}, errors.New("conflicting embedding payloads for named vector")
		}
		checksums[name] = checksum
		named[name] = p.Vector
		encoded[name] = p.raw
		keys = append(keys, p.Artifact.SpaceID+"="+checksum)
	}
	payload := vectors[0].Artifact.Payload.SHA256
	if len(keys) > 1 {
		// Several spaces: the identity covers every payload, by space.
		sort.Strings(keys)
		payload = content.Hash([]byte(strings.Join(keys, "\n")))
	}
	return projectionObject{
		Class: g.Collection, ID: enrichedID(org, g.ID, segment, payload),
		Properties: map[string]any{"segmentId": segment}, Vectors: named, encoded: encoded,
	}, nil
}

// A legacy segment has an anchor and an enriched object. Allow room for
// partial writes and in-flight replacements in the bounded inventory.
const embeddingInventoryLimit = 3 * projectionBatch

func (s *Store) embeddingRows(ctx context.Context, g content.Generation, where filter, order searchOrder, limit int) ([]projectionRow, error) {
	properties := []string{"segmentId", embeddingRevision}
	if g.ItemKeywordsProjected {
		properties = append(properties, itemKind)
	}
	if cropTiered(g) {
		// A replayed identity is verified under the vectors its label chose.
		properties = append(properties, regionLabelProperty)
	}
	rows, err := s.projectionRows(ctx, g.Collection, where, limit, order, properties, true)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if row.SegmentID == "" || row.Revision < 0 {
			return nil, errors.New("invalid embedding inventory")
		}
	}
	return rows, nil
}

func (s *Store) publishEmbeddingBatch(ctx context.Context, g content.Generation, org string, segments []string, bySegment map[string][]encodedEmbedding) error {
	scope := generationFilter(ctx, org, g.ID)
	inventoryLimit := max(embeddingInventoryLimit, 3*len(segments))
	inventory := func(segments []string) ([]projectionRow, error) {
		return s.embeddingRows(ctx, g, and(scope, containsAny("segmentId", segments)), searchOrder{}, inventoryLimit)
	}
	rows, err := inventory(segments)
	if err != nil {
		return err
	}
	full := len(rows) >= inventoryLimit
	rowsBySegment := make(map[string][]projectionRow, len(segments))
	for _, row := range rows {
		rowsBySegment[row.SegmentID] = append(rowsBySegment[row.SegmentID], row)
	}

	type pendingSpec struct {
		object    projectionObject
		anchorID  string
		replacing bool
		revision  int64
	}
	var replacements []string
	specs := make([]pendingSpec, 0, len(segments))
	anchorIDs := make([]string, 0, len(segments))
	var existing []projectionObject
	for _, segment := range segments {
		object, err := s.embeddingObject(g, org, segment, bySegment[segment])
		if err != nil {
			return err
		}
		anchorID := objectID(org, g.ID, segment)
		rows := rowsBySegment[segment]
		if full {
			// Read the highest revisions for each segment independently when
			// the bounded inventory could have omitted them.
			rows, err = s.embeddingRows(ctx, g, and(scope, equal("segmentId", segment)), searchOrder{field: embeddingRevision, desc: true}, embeddingInventoryLimit)
			if err != nil {
				return err
			}
		}
		var revision int64
		var found, replacing, hasSeed bool
		var snapshot projectionRow
		label := ""
		for _, row := range rows {
			switch row.Additional.ID {
			case anchorID:
				hasSeed = row.Kind == segmentKind
			case object.ID:
				found = true
				label = row.RegionLabel
			default:
				replacing = true
				revision = max(revision, row.Revision)
			}
			if row.Additional.ID != anchorID && row.Kind == segmentKind &&
				(snapshot.Additional.ID == "" || compareEmbeddings(row, snapshot) > 0) {
				snapshot = row
			}
		}
		if replacing || hasSeed {
			replacements = append(replacements, segment)
		}
		if full && len(rows) >= embeddingInventoryLimit && !found {
			// An older object with the requested ID may be beyond the page.
			var stored storedObject
			if stored, found, err = s.object(ctx, g.Collection, object.ID); err != nil {
				return err
			}
			label = anchorRegionLabel(stored.Properties)
		}
		if found {
			s.placeCropVectors(g, &object, label)
			existing = append(existing, object)
			continue
		}
		if snapshot.Additional.ID != "" {
			anchorID = snapshot.Additional.ID
		}
		if replacing && revision >= math.MaxInt32 {
			return errors.New("embedding revision exhausted")
		}
		specs = append(specs, pendingSpec{object: object, anchorID: anchorID, replacing: replacing, revision: revision})
		anchorIDs = append(anchorIDs, anchorID)
	}
	anchors, err := s.fetchAnchors(ctx, g, anchorIDs)
	if err != nil {
		return err
	}
	pending := make([]projectionObject, 0, len(specs))
	for _, spec := range specs {
		anchor, projected := anchors[spec.anchorID]
		if !projected {
			return retrieval.ErrProjectionMissing
		}
		object := spec.object
		enrichFromAnchor(g, &object, anchor.Properties)
		s.placeCropVectors(g, &object, anchorRegionLabel(anchor.Properties))
		if spec.replacing {
			object.Properties[embeddingRevision] = spec.revision + 1
		}
		pending = append(pending, object)
	}
	if err := s.insertBatch(ctx, pending); err != nil {
		return err
	}
	// Verify replayed identities before destructive cleanup so a corrupt
	// winner cannot trigger deletion of older objects. A replayed identity
	// is never rewritten: Weaviate would re-key its docID and tombstone it.
	if err := s.verifyEmbeddingReplay(ctx, existing); err != nil {
		return err
	}
	if len(replacements) > 0 {
		// Read the replacements together after the write. Concurrent publishers
		// can see different sets, so each may only delete objects that lose to a
		// higher-ranked object. This prevents writers from deleting both replacements.
		rows, err = inventory(replacements)
		if err != nil {
			return err
		}
		if len(rows) >= inventoryLimit {
			for _, segment := range replacements {
				if err := s.removeStaleEnrichedOverflow(ctx, g, org, scope, segment); err != nil {
					return err
				}
			}
		} else if err := s.removeStaleEnriched(ctx, g, org, rows); err != nil {
			return err
		}
		// Re-verify after cleanup so a superseded replayed identity that was
		// just retired cannot return nil and commit deleted vectors.
		if err := s.verifyEmbeddingReplay(ctx, existing); err != nil {
			return err
		}
	}
	return nil
}

// enrichFromAnchor copies the lexical, routing and metadata properties of the
// anchor an enriched object replaces or accompanies. An enriched object beside
// an immutable anchor is a vector object; one replacing a seed is the segment.
func enrichFromAnchor(g content.Generation, object *projectionObject, anchor map[string]any) {
	for _, key := range lexicalProperties {
		// A legacy anchor may have no value to copy.
		if value, ok := anchor[key]; ok {
			object.Properties[key] = value
		}
	}
	if g.ItemKeywordsProjected && anchor[itemKind] != segmentKind {
		object.Properties[itemKind] = "vector"
	}
	for key, value := range anchor {
		if strings.HasPrefix(key, "m_") {
			object.Properties[key] = value
		}
	}
}

// Embedding revisions order successive replacements. Creation time orders
// older objects without a revision and IDs break ties between concurrent writes.
func compareEmbeddings(a, b projectionRow) int {
	if n := cmp.Compare(a.Revision, b.Revision); n != 0 {
		return n
	}
	if a.Revision == 0 {
		if n := cmp.Compare(a.Additional.Created, b.Additional.Created); n != 0 {
			return n
		}
	}
	return cmp.Compare(a.Additional.ID, b.Additional.ID)
}

func (s *Store) removeStaleEnriched(ctx context.Context, g content.Generation, org string, rows []projectionRow) error {
	winners := make(map[string]projectionRow)
	for _, row := range rows {
		if row.Additional.ID == objectID(org, g.ID, row.SegmentID) {
			continue
		}
		if winner, ok := winners[row.SegmentID]; !ok || compareEmbeddings(row, winner) > 0 {
			winners[row.SegmentID] = row
		}
	}
	// Superseded enriched objects are retired before seeds, matching the
	// order of the former per-object deletes, but in the same ID batches.
	var stale, seeds []string
	for _, row := range rows {
		id := row.Additional.ID
		winner, ok := winners[row.SegmentID]
		if !ok || id == winner.Additional.ID {
			continue
		}
		if id == objectID(org, g.ID, row.SegmentID) {
			if row.Kind == segmentKind && winner.Kind == segmentKind {
				seeds = append(seeds, id)
			}
			continue
		}
		stale = append(stale, id)
	}
	// Delete observed identities only. A filter excluding the winner's ID could
	// match a concurrent insert before Weaviate indexes its ID. An identity
	// another publisher already removed simply does not match.
	return s.removeObserved(ctx, g.Collection, append(stale, seeds...))
}

// An interrupted series of replacements can exceed the shared inventory.
func (s *Store) removeStaleEnrichedOverflow(ctx context.Context, g content.Generation, org string, scope filter, segment string) error {
	where := and(scope, equal("segmentId", segment))
	for {
		rows, err := s.embeddingRows(ctx, g, where, searchOrder{}, embeddingInventoryLimit)
		if err != nil {
			return err
		}
		if err := s.removeStaleEnriched(ctx, g, org, rows); err != nil {
			return err
		}
		if len(rows) < embeddingInventoryLimit {
			return nil
		}
	}
}
