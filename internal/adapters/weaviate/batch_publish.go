package weaviate

import (
	"context"
	"errors"
	"slices"

	"golang.org/x/sync/errgroup"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

// gRPC batching bounds for unified document publication. REST retains
// projectionBatch (100) for both lookups and inserts.
const (
	grpcInsertBatch     = 250
	grpcInsertMaxBytes  = 16 << 20
	grpcClassifyBatch   = 250
	embeddingBatch      = 250
	classifyConcurrency = 4
)

// documentPlan holds the objects a document leaves in an item-keyword
// generation once Publish and PublishEmbeddings have both run: per segment the
// enriched snapshot, or the seed when the segment has no embedding, then the
// item anchor.
type documentPlan struct {
	objects  []projectionObject
	segments []string
	itemID   string
	// legacy publishes the document through Publish and PublishEmbeddings,
	// which reconcile any state a previous attempt or another writer left.
	legacy bool
}

// PublishDocuments projects several Versions of one Corpus. For an
// item-keyword generation it writes each document's final objects directly:
// one identity lookup per chunk of documents, then batched inserts of up to
// projectionBatch objects, with no seeds to write, read back or retire. A
// document with any projected object is reconciled as Publish and
// PublishEmbeddings would: an exact replay is verified in place, any other
// state is published through them. Other generations batch their immutable
// anchors and then their embeddings.
func (s *Store) PublishDocuments(ctx context.Context, g content.Generation, org, corpusID string, docs []retrieval.DocumentProjection) error {
	if len(docs) == 0 {
		return nil
	}
	s.observeBatchModalities(g, org, corpusID, docs)
	if len(docs) == 1 && s.publishes.coalesces(ctx) {
		key := publishKey{org: org, corpusID: corpusID, generation: g.ID, collection: g.Collection, shard: coalesceShard(g, docs[0].Version.ID)}
		return s.publishes.submit(ctx, key, publishRequest{g: g, org: org, corpusID: corpusID, doc: docs[0], incompletePersons: retrieval.IncompletePersonsReporter(ctx)})
	}
	return s.publishDocumentsDirect(ctx, g, org, corpusID, docs)
}

func (s *Store) publishDocumentsDirect(ctx context.Context, g content.Generation, org, corpusID string, docs []retrieval.DocumentProjection) error {
	if n := generationShardCount(g); n > 1 {
		return s.publishShardedDocuments(ctx, g, org, corpusID, docs, n)
	}
	tctx, err := tenantContext(ctx, g.Collection, org, corpusID, g.ID)
	if err != nil {
		return err
	}
	return s.publishTenantDocuments(ctx, tctx, g, org, corpusID, docs)
}

// publishShardedDocuments publishes each sub-tenant's documents as one batch,
// sub-tenants in parallel. The first error in shard order is returned, so the
// outcome does not depend on completion order.
func (s *Store) publishShardedDocuments(ctx context.Context, g content.Generation, org, corpusID string, docs []retrieval.DocumentProjection, shardCount int) error {
	if slices.ContainsFunc(docs, func(d retrieval.DocumentProjection) bool { return d.Version.ID == "" }) {
		return errors.New("sharded projection write without a version")
	}
	groups := partitionByShard(docs, shardCount, func(d retrieval.DocumentProjection) string { return d.Version.ID })
	errs := make([]error, shardCount)
	var writers errgroup.Group
	writers.SetLimit(bulkWriteConcurrency)
	for shard, group := range groups {
		if len(group) == 0 {
			continue
		}
		writers.Go(func() error {
			tctx, err := shardContext(ctx, g.Collection, org, corpusID, g.ID, shardCount, shard)
			if err == nil {
				err = s.publishTenantDocuments(ctx, tctx, g, org, corpusID, group)
			}
			errs[shard] = err
			return nil
		})
	}
	_ = writers.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// publishTenantDocuments publishes documents that all live in tctx's tenant.
func (s *Store) publishTenantDocuments(ctx, tctx context.Context, g content.Generation, org, corpusID string, docs []retrieval.DocumentProjection) error {
	var err error
	if !className.MatchString(g.Collection) {
		return errors.New("invalid projection route")
	}
	acl := slices.ContainsFunc(docs, func(d retrieval.DocumentProjection) bool { return len(d.Version.RecordACL) > 0 })
	if err := s.ensurePublishSchema(tctx, g, acl); err != nil {
		return err
	}
	if !g.ItemKeywordsProjected {
		return s.publishLegacyDocuments(ctx, tctx, g, org, corpusID, docs)
	}
	plans := make([]documentPlan, len(docs))
	embedded := false
	for i, d := range docs {
		if plans[i], err = s.planDocument(g, org, corpusID, d); err != nil {
			return err
		}
		embedded = embedded || len(d.Embeddings) > 0
	}
	if embedded {
		if err := s.ensureVectors(tctx, g); err != nil {
			return err
		}
	}
	// A segment or Version repeated in the batch is published after the
	// first occurrence, as a replay of it.
	owned := map[string]bool{}
	for i := range plans {
		plan := &plans[i]
		if plan.legacy {
			continue
		}
		if owned[plan.itemID] || slices.ContainsFunc(plan.segments, func(id string) bool { return owned[id] }) {
			plan.legacy = true
			continue
		}
		owned[plan.itemID] = true
		for _, id := range plan.segments {
			owned[id] = true
		}
	}
	fresh, replayed, err := s.classifyDocuments(tctx, g, org, plans)
	if err != nil {
		return err
	}
	if err := s.insertDocuments(tctx, plans, fresh); err != nil {
		return err
	}
	if len(replayed) > 0 {
		var objects []projectionObject
		for _, i := range replayed {
			objects = append(objects, plans[i].objects...)
		}
		if err := s.verifyDocumentReplay(tctx, objects); err != nil {
			if ctxErr := tctx.Err(); ctxErr != nil {
				return ctxErr
			}
			// Objects written before a property existed differ only in
			// ways the per-document path tolerates; let it decide.
			for _, i := range replayed {
				plans[i].legacy = true
			}
		}
	}
	for i, plan := range plans {
		if !plan.legacy {
			continue
		}
		d := docs[i]
		if err := s.publishDirect(ctx, g, org, corpusID, d.Namespace, d.Version, d.Segmentation); err != nil {
			return err
		}
		if len(d.Embeddings) > 0 {
			if err := s.publishEmbeddingsDirect(ctx, g, org, d.Embeddings); err != nil {
				return err
			}
		}
	}
	return nil
}

var errDocumentReplayMismatch = errors.New("document replay verification mismatch")

// A replay may find an immutable object created before display copies were
// projected. Preserve its identity and still verify every existing property
// and vector the batch would write. PublishDocuments supplies a single
// collection and tenant.
func (s *Store) verifyDocumentReplay(ctx context.Context, objects []projectionObject) error {
	if s.grpc == nil {
		return s.verifyDocumentReplayREST(ctx, objects)
	}
	for window := range slices.Chunk(objects, grpcClassifyBatch) {
		if err := s.grpcVerifyDocumentReplay(ctx, window); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// Search can omit an unindexed object or exceed its response
			// cap. Keep the identity reads authoritative on any uncertainty.
			if err := s.verifyDocumentReplayREST(ctx, window); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) verifyDocumentReplayREST(ctx context.Context, objects []projectionObject) error {
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(verifyConcurrency)
	for _, object := range objects {
		goRecover(gctx, g, "verify_document_replay", func() error {
			stored, found, err := s.object(gctx, object.Class, object.ID)
			if err != nil {
				return err
			}
			if !found || !sameProperties(stored.Properties, replayDisplayProperties(stored.Properties, object.Properties)) || !sameVectors(stored.Vectors, object) {
				return errDocumentReplayMismatch
			}
			return nil
		})
	}
	return g.Wait()
}

// planDocument builds a document's final objects from the same anchors and
// enrichment Publish and PublishEmbeddings write, so either path leaves the
// same objects. Embeddings the batch cannot place leave the document to them.
func (s *Store) planDocument(g content.Generation, org, corpusID string, d retrieval.DocumentProjection) (documentPlan, error) {
	order, bySegment, err := embeddingsBySegment(g, org, d.Embeddings)
	if err != nil {
		return documentPlan{}, err
	}
	v, seg := d.Version, d.Segmentation
	if g.ModalityProjected {
		seg = v.AudioTranscriptProjection(seg)
	}
	plan := documentPlan{objects: make([]projectionObject, 0, len(seg.Segments)+1), segments: make([]string, 0, len(seg.Segments))}
	if g.Collection == InitialCollection && slices.ContainsFunc(d.Embeddings, func(e content.EmbeddingData) bool { return e.Artifact.CorpusID != corpusID }) {
		// PublishEmbeddings routes these by their own Corpus.
		plan.legacy = true
	}
	if generationShardCount(g) > 1 && slices.ContainsFunc(d.Embeddings, func(e content.EmbeddingData) bool { return e.Artifact.VersionID != v.ID }) {
		// A sharded generation keeps vectors in their Version's sub-tenant;
		// PublishEmbeddings routes vectors naming another Version there.
		plan.legacy = true
	}
	metadata := projectionMetadata(g, v)
	display := newSegmentDisplay(v, seg)
	texts, _ := content.ProjectionText(v, seg, g.Fields)
	placed := 0
	seen := make(map[string]struct{}, len(seg.Segments))
	for i, p := range seg.Segments {
		if _, ok := seen[p.ID]; ok {
			plan.legacy = true
		}
		seen[p.ID] = struct{}{}
		plan.segments = append(plan.segments, p.ID)
		object := segmentAnchor(g, org, corpusID, d.Namespace, v, seg, i, texts[i], metadata)
		if vectors, ok := bySegment[p.ID]; ok {
			enriched, err := s.embeddingObject(g, org, p.ID, vectors)
			if err != nil {
				return documentPlan{}, err
			}
			enrichFromAnchor(g, &enriched, object.Properties)
			s.placeCropVectors(g, &enriched, anchorRegionLabel(object.Properties))
			object = enriched
			placed++
		}
		display.add(&object, seg.Segments[i])
		plan.objects = append(plan.objects, object)
	}
	if placed != len(order) {
		// An embedding of a segment outside the segmentation needs the
		// anchor lookup PublishEmbeddings performs.
		plan.legacy = true
	}
	item := itemAnchor(g, org, corpusID, d.Namespace, v, seg, metadata)
	plan.itemID = item.ID
	plan.objects = append(plan.objects, item)
	return plan, nil
}

// classifyDocuments looks up every projected object of the planned documents,
// one query per chunk of segments, and returns the documents with nothing
// projected and those whose objects are exactly the planned ones. Any other
// document is left to the per-document path.
func (s *Store) classifyDocuments(ctx context.Context, g content.Generation, org string, plans []documentPlan) (fresh, replayed []int, err error) {
	chunkLimit := projectionBatch
	if s.grpc != nil {
		chunkLimit = grpcClassifyBatch
	}
	type classifyGroup struct {
		chunk    []int
		segments int
	}
	var groups []classifyGroup
	var chunk []int
	segments := 0
	flush := func() {
		if len(chunk) == 0 {
			return
		}
		groups = append(groups, classifyGroup{chunk: chunk, segments: segments})
		chunk, segments = nil, 0
	}
	for i, plan := range plans {
		if plan.legacy {
			continue
		}
		if len(chunk) > 0 && (segments+len(plan.segments) > chunkLimit || len(chunk) == chunkLimit) {
			flush()
		}
		chunk = append(chunk, i)
		segments += len(plan.segments)
	}
	flush()
	if len(groups) == 0 {
		return nil, nil, nil
	}
	if len(groups) == 1 || s.grpc == nil {
		for _, grp := range groups {
			f, r, err := s.classifyChunk(ctx, g, org, plans, grp.chunk, grp.segments)
			if err != nil {
				return nil, nil, err
			}
			fresh, replayed = append(fresh, f...), append(replayed, r...)
		}
		return fresh, replayed, nil
	}
	type chunkOutcome struct {
		fresh, replayed []int
	}
	outcomes := make([]chunkOutcome, len(groups))
	eg, ectx := errgroup.WithContext(ctx)
	eg.SetLimit(min(len(groups), classifyConcurrency))
	for idx, grp := range groups {
		eg.Go(func() error {
			f, r, err := s.classifyChunk(ectx, g, org, plans, grp.chunk, grp.segments)
			if err != nil {
				return err
			}
			outcomes[idx] = chunkOutcome{fresh: f, replayed: r}
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return nil, nil, err
	}
	for _, o := range outcomes {
		fresh = append(fresh, o.fresh...)
		replayed = append(replayed, o.replayed...)
	}
	return fresh, replayed, nil
}

func (s *Store) classifyChunk(ctx context.Context, g content.Generation, org string, plans []documentPlan, chunk []int, segments int) (fresh, replayed []int, err error) {
	owner := make(map[string]int, segments+len(chunk))
	itemIDs := make([]string, 0, len(chunk))
	segmentIDs := make([]string, 0, segments)
	for _, i := range chunk {
		owner[plans[i].itemID] = i
		itemIDs = append(itemIDs, plans[i].itemID)
		for _, id := range plans[i].segments {
			owner[id] = i
			segmentIDs = append(segmentIDs, id)
		}
	}
	// Item anchors are found by identity; every object of a segment, seed,
	// snapshot or legacy passage, by its segment.
	where := containsAny("id", itemIDs)
	if len(segmentIDs) > 0 {
		where = or(where, and(generationFilter(ctx, org, g.ID), containsAny("segmentId", segmentIDs)))
	}
	// A replay returns every planned object; room beyond that covers seeds
	// and older snapshots. A full page may hide some, so defer to the
	// per-document path.
	limit := max(embeddingInventoryLimit, 2*(segments+len(chunk)))
	rows, err := s.projectionRows(ctx, g.Collection, where, limit, searchOrder{}, []string{"segmentId"}, false)
	if err != nil {
		return nil, nil, err
	}
	if len(rows) >= limit {
		for _, i := range chunk {
			plans[i].legacy = true
		}
		return nil, nil, nil
	}
	found := make(map[int]map[string]bool, len(chunk))
	for _, row := range rows {
		i, ok := owner[row.Additional.ID]
		if !ok || row.SegmentID != "" {
			i, ok = owner[row.SegmentID]
		}
		if !ok {
			return nil, nil, errors.New("projection lookup returned an unrequested object")
		}
		if found[i] == nil {
			found[i] = map[string]bool{}
		}
		found[i][row.Additional.ID] = true
	}
	for _, i := range chunk {
		ids, ok := found[i]
		if !ok {
			fresh = append(fresh, i)
			continue
		}
		exact := len(ids) == len(plans[i].objects)
		for _, object := range plans[i].objects {
			exact = exact && ids[object.ID]
		}
		if exact {
			replayed = append(replayed, i)
		} else {
			plans[i].legacy = true
		}
	}
	return fresh, replayed, nil
}

// estimatedObjectBytes returns a conservative encoded-size estimate for one
// projectionObject so large gRPC batches stay safely within server message limits.
func estimatedObjectBytes(o projectionObject) int {
	size := 256 + len(o.ID) + len(o.Class) + len(o.Tenant)
	for name, vec := range o.Vectors {
		size += len(name)
		if raw, ok := o.encoded[name]; ok {
			size += len(raw)
		} else {
			size += len(vec) * 4
		}
	}
	for k, v := range o.Properties {
		size += len(k)
		switch val := v.(type) {
		case string:
			size += len(val)
		case []string:
			for _, item := range val {
				size += len(item)
			}
		default:
			size += 16
		}
	}
	return size
}

// insertDocuments writes the fresh documents' objects in batches of up to
// grpcInsertBatch (250, bounded by grpcInsertMaxBytes) over gRPC or
// projectionBatch (100) over REST, keeping a document in one batch when it
// fits and its item anchor beside its last segment otherwise.
func (s *Store) insertDocuments(ctx context.Context, plans []documentPlan, fresh []int) error {
	if len(fresh) == 0 {
		return nil
	}
	limit := projectionBatch
	maxBytes := 0
	if s.grpc != nil {
		limit = grpcInsertBatch
		maxBytes = grpcInsertMaxBytes
	}
	var chunks [][]projectionObject
	batch := make([]projectionObject, 0, min(limit, len(fresh)*3))
	batchBytes := 0
	flush := func() {
		if len(batch) == 0 {
			return
		}
		chunks = append(chunks, batch)
		batch = nil
		batchBytes = 0
	}
	sliceBytes := func(objs []projectionObject) int {
		if maxBytes == 0 {
			return 0
		}
		total := 0
		for _, o := range objs {
			total += estimatedObjectBytes(o)
		}
		return total
	}
	for _, i := range fresh {
		objects := plans[i].objects
		objBytes := sliceBytes(objects)
		if len(batch) > 0 && (len(batch)+len(objects) > limit || (maxBytes > 0 && batchBytes+objBytes > maxBytes)) {
			flush()
		}
		for len(objects) > limit {
			n := limit
			if len(objects)-n == 1 {
				n--
			}
			chunks = append(chunks, objects[:n])
			objects = objects[n:]
		}
		if len(objects) > 0 {
			if batch == nil {
				batch = make([]projectionObject, 0, min(limit, max(len(objects), projectionBatch)))
			}
			batch = append(batch, objects...)
			batchBytes += sliceBytes(objects)
		}
	}
	flush()
	if len(chunks) == 0 {
		return nil
	}
	if len(chunks) == 1 || s.grpc == nil {
		for _, chunk := range chunks {
			if err := s.insertBatch(ctx, chunk); err != nil {
				return err
			}
		}
		return nil
	}
	eg, ectx := errgroup.WithContext(ctx)
	eg.SetLimit(min(len(chunks), bulkWriteConcurrency))
	for _, chunk := range chunks {
		eg.Go(func() error {
			return s.insertBatch(ectx, chunk)
		})
	}
	return eg.Wait()
}

// publishLegacyDocuments batches the immutable passage anchors of every
// document, then their separate embedding objects. These generations never
// retire an anchor, so batching changes no object.
func (s *Store) publishLegacyDocuments(ctx, tctx context.Context, g content.Generation, org, corpusID string, docs []retrieval.DocumentProjection) error {
	objects := make([]projectionObject, 0, projectionBatch)
	flush := func() error {
		err := s.publishAnchors(tctx, g, org, objects)
		objects = objects[:0]
		return err
	}
	data := make([][]content.EmbeddingData, len(docs))
	for i, d := range docs {
		data[i] = d.Embeddings
		if g.ModalityProjected {
			d.Segmentation = d.Version.AudioTranscriptProjection(d.Segmentation)
		}
		metadata := projectionMetadata(g, d.Version)
		texts, _ := content.ProjectionText(d.Version, d.Segmentation, g.Fields)
		for j := range d.Segmentation.Segments {
			if len(objects) == projectionBatch {
				if err := flush(); err != nil {
					return err
				}
			}
			objects = append(objects, segmentAnchor(g, org, corpusID, d.Namespace, d.Version, d.Segmentation, j, texts[j], metadata))
		}
	}
	if err := flush(); err != nil {
		return err
	}
	for _, err := range s.PublishEmbeddingsBatch(ctx, g, org, data) {
		if err != nil {
			return err
		}
	}
	return nil
}

// embeddingGroup coalesces the embeddings of documents routed to one tenant.
// embeddingTenant is the tenant a batch group writes to: a Corpus's tenant
// and, for a sharded generation, one of its sub-tenants.
type embeddingTenant struct {
	corpusID string
	shard    int
}

type embeddingGroup struct {
	ctx       context.Context
	order     []string
	bySegment map[string][]encodedEmbedding
	owner     map[string]int
}

// embeddingProgress records, per document, the segments whose chunk has not
// settled yet, so a cancellation fails only the documents it interrupted.
type embeddingProgress struct {
	remaining []int
	errs      []error
}

// settle records each segment's outcome and keeps the first error per document.
func (p *embeddingProgress) settle(group *embeddingGroup, segments []string, err error) {
	for _, id := range segments {
		i := group.owner[id]
		p.remaining[i]--
		if p.errs[i] == nil {
			p.errs[i] = err
		}
	}
}

// PublishEmbeddingsBatch attaches the embeddings of several documents in
// chunks of projectionBatch segments, so one inventory, anchor read, insert and
// seed retirement serve many documents. A document repeating a segment of an
// earlier one publishes alone, after them.
func (s *Store) PublishEmbeddingsBatch(ctx context.Context, g content.Generation, org string, docs [][]content.EmbeddingData) []error {
	errs := make([]error, len(docs))
	// Every document with embeddings is incomplete until its work settles.
	progress := &embeddingProgress{remaining: make([]int, len(docs)), errs: errs}
	for i, data := range docs {
		if len(data) > 0 {
			progress.remaining[i] = 1
		}
	}
	fail := func(err error) []error {
		for i := range docs {
			if progress.remaining[i] > 0 && errs[i] == nil {
				errs[i] = err
			}
		}
		return errs
	}
	if !slices.ContainsFunc(docs, func(data []content.EmbeddingData) bool { return len(data) > 0 }) {
		return errs
	}
	if !className.MatchString(g.Collection) {
		return fail(errors.New("invalid embedding projection"))
	}
	if err := s.ensureItemSchema(ctx, g); err != nil {
		return fail(err)
	}
	if err := s.ensureVectors(ctx, g); err != nil {
		return fail(err)
	}
	if !g.ItemKeywordsProjected {
		if err := s.ensureProperties(ctx, g.Collection, []map[string]any{embeddingRevisionProperty()}); err != nil {
			return fail(err)
		}
	}
	var groups []*embeddingGroup
	byCorpus := map[embeddingTenant]*embeddingGroup{}
	shardCount := generationShardCount(g)
	var alone []int
	for i, data := range docs {
		if len(data) == 0 {
			continue
		}
		order, bySegment, err := embeddingsBySegment(g, org, data)
		if err != nil {
			errs[i] = err
			continue
		}
		corpusID := ""
		if g.Collection == InitialCollection {
			corpusID = data[0].Artifact.CorpusID
			if slices.ContainsFunc(data, func(d content.EmbeddingData) bool { return d.Artifact.CorpusID != corpusID }) {
				errs[i] = errors.New("embedding projection spans tenants")
				continue
			}
		}
		tenant := embeddingTenant{corpusID: corpusID}
		if shardCount > 1 {
			version := data[0].Artifact.VersionID
			if slices.ContainsFunc(data, func(d content.EmbeddingData) bool { return d.Artifact.VersionID != version }) {
				// Its Versions may live in several sub-tenants; the
				// single-document path splits them.
				alone = append(alone, i)
				continue
			}
			if version == "" {
				errs[i] = errors.New("sharded projection write without a version")
				continue
			}
			tenant.shard = versionShard(version, shardCount)
		}
		group := byCorpus[tenant]
		if group == nil {
			tctx, err := shardContext(ctx, g.Collection, org, corpusID, g.ID, shardCount, tenant.shard)
			if err != nil {
				errs[i] = err
				continue
			}
			group = &embeddingGroup{ctx: tctx, bySegment: map[string][]encodedEmbedding{}, owner: map[string]int{}}
			byCorpus[tenant] = group
			groups = append(groups, group)
		}
		if slices.ContainsFunc(order, func(id string) bool { _, ok := group.owner[id]; return ok }) {
			// Two documents cannot share one enriched object per segment.
			alone = append(alone, i)
			continue
		}
		progress.remaining[i] = len(order)
		for _, id := range order {
			group.owner[id] = i
			group.bySegment[id] = bySegment[id]
		}
		group.order = append(group.order, order...)
	}
	if shardCount > 1 && len(groups) > 1 {
		// Sub-tenant groups write in parallel. Their documents are
		// disjoint, so each settles only its own progress entries; only a
		// cancelled ctx fails a group, and so the rest.
		groupErrs := make([]error, len(groups))
		var writers errgroup.Group
		writers.SetLimit(min(len(groups), bulkWriteConcurrency))
		for i, group := range groups {
			writers.Go(func() error {
				groupErrs[i] = s.publishEmbeddingChunks(ctx, g, org, group, progress)
				return nil
			})
		}
		_ = writers.Wait()
		for _, err := range groupErrs {
			if err != nil {
				return fail(err)
			}
		}
	} else {
		for _, group := range groups {
			if err := s.publishEmbeddingChunks(ctx, g, org, group, progress); err != nil {
				return fail(err)
			}
		}
	}
	for _, i := range alone {
		errs[i] = s.publishEmbeddingsDirect(ctx, g, org, docs[i])
		progress.remaining[i] = 0
	}
	return errs
}

func (s *Store) publishEmbeddingChunks(ctx context.Context, g content.Generation, org string, group *embeddingGroup, progress *embeddingProgress) error {
	settle := func(segments []string, err error) {
		progress.settle(group, segments, err)
	}
	if len(group.order) <= embeddingBatch || s.grpc == nil {
		for segments := range slices.Chunk(group.order, embeddingBatch) {
			if err := s.publishEmbeddingChunk(ctx, g, org, group, segments, settle); err != nil {
				return err
			}
		}
		return nil
	}

	type outcome struct {
		segments []string
		err      error
	}
	count := (len(group.order) + embeddingBatch - 1) / embeddingBatch
	outcomes := make([][]outcome, count)
	var writers errgroup.Group
	writers.SetLimit(min(count, bulkWriteConcurrency))
	for i := range count {
		start := i * embeddingBatch
		segments := group.order[start:min(start+embeddingBatch, len(group.order))]
		writers.Go(func() error {
			return s.publishEmbeddingChunk(ctx, g, org, group, segments, func(segments []string, err error) {
				outcomes[i] = append(outcomes[i], outcome{segments: segments, err: err})
			})
		})
	}
	err := writers.Wait()
	// A document can straddle chunks. Apply settled results in input order
	// so the earliest chunk's error wins, regardless of completion order.
	for _, chunk := range outcomes {
		for _, result := range chunk {
			settle(result.segments, result.err)
		}
	}
	return err
}

// publishEmbeddingChunk publishes one chunk of segments. A missing anchor
// fails the whole chunk before anything is written, so the chunk is split by
// document until the error is attributed to the documents it concerns. Other
// errors reach every document of the chunk; a cancelled ctx is returned.
func (s *Store) publishEmbeddingChunk(ctx context.Context, g content.Generation, org string, group *embeddingGroup, segments []string, settle func([]string, error)) error {
	if err := ctx.Err(); err != nil {
		settle(segments, err)
		return err
	}
	err := s.publishEmbeddingBatch(group.ctx, g, org, segments, group.bySegment)
	if err == nil {
		settle(segments, nil)
		return nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		settle(segments, ctxErr)
		return ctxErr
	}
	var docs []int
	for _, id := range segments {
		if i := group.owner[id]; !slices.Contains(docs, i) {
			docs = append(docs, i)
		}
	}
	if !errors.Is(err, retrieval.ErrProjectionMissing) || len(docs) == 1 {
		settle(segments, err)
		return nil
	}
	first := docs[:len(docs)/2]
	var left, right []string
	for _, id := range segments {
		if slices.Contains(first, group.owner[id]) {
			left = append(left, id)
		} else {
			right = append(right, id)
		}
	}
	if err := s.publishEmbeddingChunk(ctx, g, org, group, left, settle); err != nil {
		settle(right, err)
		return err
	}
	return s.publishEmbeddingChunk(ctx, g, org, group, right, settle)
}

var (
	_ retrieval.UnifiedBatchProjection   = (*Store)(nil)
	_ retrieval.EmbeddingBatchProjection = (*Store)(nil)
)
