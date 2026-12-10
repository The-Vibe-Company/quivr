package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"reflect"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/jackc/pgx/v5"
)

var (
	jsonNullBytes        = []byte("null")
	jsonEmptyObjectBytes = []byte("{}")
)

// prepareBulk stages compatible Publications and Vectors together even when
// their workers share an ingestion window. When only one family is present (or
// for the final coverage upsert in a mixed batch), the trailing write batch is
// returned in preReads so pipeline() can send it in the same pgx.Batch exchange
// as the journal fence and guard reads. Single members and groups with work
// outside that pipeline retain their existing preparation.
func (group *journalGroup) prepareBulk(ctx context.Context, tx pgx.Tx, metadata []versionMetadataWrite) (bool, *pgx.Batch, func(), error) {
	if len(group.entries) < 2 {
		return false, nil, nil, nil
	}
	var publications []content.PublicationCommit
	var publicationMetadata []versionMetadataWrite
	var vectorVersions []string
	var artifacts []content.Embedding
	var generation content.Generation
	for i, e := range group.entries {
		switch e.Kind {
		case content.CommitPublication:
			publications = append(publications, e.Publication)
			publicationMetadata = append(publicationMetadata, metadata[i])
		case content.CommitBaseline:
			// Baseline promotion only needs the fenced pipeline.
		case content.CommitVectors:
			if len(e.Artifacts) == 0 || (len(artifacts) > 0 && !reflect.DeepEqual(e.Generation, generation)) {
				return false, nil, nil, nil
			}
			generation = e.Generation
			for _, artifact := range e.Artifacts {
				if artifact.VersionID != e.Segmentation.VersionID || artifact.SegmentationID != e.Segmentation.ID {
					return true, nil, nil, content.ErrInvalid
				}
			}
			artifacts = append(artifacts, e.Artifacts...)
			vectorVersions = append(vectorVersions, e.Segmentation.VersionID)
		default:
			return false, nil, nil, nil
		}
	}
	if len(artifacts) == 0 && len(publications) == 0 {
		return false, nil, nil, nil
	}
	if len(publications) > 0 && len(artifacts) == 0 {
		preReads := &pgx.Batch{}
		after, err := group.queuePublications(preReads, publications, publicationMetadata)
		if err != nil {
			return true, nil, nil, err
		}
		return true, preReads, after, nil
	}
	if len(publications) > 0 {
		if err := group.preparePublications(ctx, tx, publications, publicationMetadata); err != nil {
			return true, nil, nil, err
		}
	}
	var preReads *pgx.Batch
	if len(artifacts) > 0 {
		_, upsert, err := stageCompactCoverageArtifacts(ctx, tx, group.organization, nil, generation, artifacts)
		if err != nil {
			return true, nil, nil, err
		}
		if !upsert.empty() {
			preReads = &pgx.Batch{}
			upsert.queue(preReads)
		}
		// The pipeline marks route and rebuild dirtiness for every member
		// in its Record observation batch, including on replay.
		for _, version := range vectorVersions {
			group.preparedVectors[version] = true
		}
	}
	return true, preReads, nil, nil
}

const publicationGroupGuardSQL = `SELECT count(*)
 FROM unnest($2::text[],$3::text[],$4::text[],$5::text[],$6::text[]) k(receipt,record,slot,digest,version)
 JOIN ingestion_receipts rc ON (rc.organization,rc.id)=($1,k.receipt)
 JOIN accepted_revisions ar ON (ar.organization,ar.record_id,ar.slot)=($1,k.record,k.slot)
 JOIN records r ON (r.organization,r.id)=($1,k.record)
 WHERE rc.state<>'resolved' AND ar.digest=k.digest AND NOT r.withdrawn
 AND NOT EXISTS(SELECT FROM record_versions v WHERE (v.organization,v.id)=($1,k.version))`

// Verify every publication reservation after the Record locks are acquired
// and before the next exchange can write any shared blobs.
func queuePublicationGroupGuards(batch *pgx.Batch, org string, entries []content.IngestionCommit) {
	var receipts, records, slots, digests, versions []string
	for _, e := range entries {
		if e.Kind == content.CommitPublication {
			w := e.Publication.Work
			receipts, records = append(receipts, w.ReceiptID), append(records, w.RecordID)
			slots, digests, versions = append(slots, w.Slot), append(digests, w.Digest), append(versions, w.VersionID)
		}
	}
	if len(receipts) == 0 {
		return
	}
	batch.Queue(publicationGroupGuardSQL, org, receipts, records, slots, digests, versions).QueryRow(func(row pgx.Row) error {
		var found int
		if err := row.Scan(&found); err != nil {
			return err
		}
		if found != len(receipts) {
			return ErrGenerationChanged
		}
		return nil
	})
}

// The Parts consume the inserted Version identities through RETURNING.
// Flat typed arrays avoid per-Version JSONB struct marshaling in Go and
// jsonb_to_record/jsonb_to_recordset decoding in PostgreSQL.
const insertPublicationVersionsSQL = `WITH stamp AS (SELECT clock_timestamp() AS published_at), versions AS (
 INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,source_position,predecessor_id,text_blob_id,manifest_blob_id,
 provenance,extensions,quarantined,processing,error_code,materialized_at,provenance_blob_id,extensions_blob_id,has_image_parts,image_parts_materialized_at)
 SELECT $1,v.id,v.record_id,v.slot,v.digest,v.acceptance_order,v.source_position,nullif(v.predecessor_id,''),v.text_blob_id,v.manifest_blob_id,
 v.provenance,v.extensions,false,'queued','',stamp.published_at,v.provenance_blob_id,v.extensions_blob_id,CASE WHEN NOT v.has_media THEN false END,stamp.published_at
 FROM unnest($2::text[],$3::text[],$4::text[],$5::text[],$6::bigint[],$7::text[],$8::text[],$9::text[],$10::text[],$11::jsonb[],$12::jsonb[],$13::text[],$14::text[],$15::boolean[])
 AS v(id,record_id,slot,digest,acceptance_order,source_position,predecessor_id,text_blob_id,manifest_blob_id,provenance,extensions,provenance_blob_id,extensions_blob_id,has_media)
 CROSS JOIN stamp ORDER BY v.id
 ON CONFLICT(organization,id) DO NOTHING RETURNING id
), parts AS (
 INSERT INTO version_parts(organization,version_id,part_key,role,blob_id,pack_offset,pack_length)
 SELECT $1,v.id,p.part_key,p.role,p.blob_id,p.pack_offset,p.pack_length
 FROM versions v
 JOIN unnest($16::text[],$17::text[],$18::text[],$19::text[],$20::bigint[],$21::bigint[])
 AS p(version_id,part_key,role,blob_id,pack_offset,pack_length) ON p.version_id=v.id
 ORDER BY v.id,p.part_key
) SELECT count(*) FROM versions`

// A collision takes the established per-member path, which handles matching
// segmentation replays and derives the summary from the rows actually stored.
// When every header and every segment inserts cleanly (complete=true), the
// modality_mask computed from segments_input matches the persisted rows
// exactly, avoiding a second segments scan and segmentations UPDATE per batch.
const insertPublicationSegmentationsSQL = `WITH headers_input AS MATERIALIZED (
 SELECT * FROM unnest($2::text[],$3::text[],$4::text[],$5::text[],$6::jsonb[],$7::integer[])
 AS h(id,version_id,recipe,digest,provenance,segment_count)
), segments_input AS MATERIALIZED (
 SELECT * FROM unnest($8::text[],$9::text[],$10::text[],$11::text[],$12::integer[],$13::integer[],$14::text[],$15::jsonb[])
 WITH ORDINALITY AS s(id,segmentation_id,version_id,part_key,start_offset,end_offset,text_sha256,derivation,pos)
), lead AS (
 SELECT DISTINCT ON (segmentation_id) segmentation_id,id,text_sha256 FROM segments_input
 WHERE derivation->'region' IS NULL
 ORDER BY segmentation_id,coalesce((derivation->>'ordinal')::integer,0),id,pos
), masks AS (
 SELECT sg.segmentation_id,bit_or(` + segmentModalityBitSQL + `) AS mask
 FROM segments_input sg
 GROUP BY sg.segmentation_id
), headers AS (
 INSERT INTO segmentations(organization,id,version_id,recipe,digest,provenance,segment_count,lead_segment_id,lead_text_sha256,modality_mask)
 SELECT $1,h.id,h.version_id,h.recipe,h.digest,h.provenance,h.segment_count,l.id,l.text_sha256,coalesce(m.mask,0)
 FROM headers_input h
 LEFT JOIN lead l ON l.segmentation_id=h.id
 LEFT JOIN masks m ON m.segmentation_id=h.id
 ORDER BY h.id
 ON CONFLICT(organization,id) DO NOTHING RETURNING id
), rows AS (
 INSERT INTO segments(organization,id,segmentation_id,version_id,part_key,start_offset,end_offset,text_sha256,derivation)
 SELECT $1,s.id,s.segmentation_id,s.version_id,s.part_key,s.start_offset,s.end_offset,s.text_sha256,s.derivation
 FROM segments_input s JOIN headers h ON h.id=s.segmentation_id ORDER BY s.id,s.pos
 ON CONFLICT(organization,id) DO NOTHING RETURNING id
) SELECT (SELECT count(*) FROM headers)=(SELECT count(*) FROM headers_input)
 AND (SELECT count(*) FROM rows)=(SELECT count(*) FROM segments_input)`

type preparedPublicationBatch struct {
	blobArgs         []any
	versionArgs      []any
	mediaArgs        []any
	hasMedia         bool
	segmentationArgs []any
	versionIDs       []string
	segmentationIDs  []string
	digests          []string
}

func preparePublicationBatchArgs(org string, publications []content.PublicationCommit, metadata []versionMetadataWrite) (preparedPublicationBatch, error) {
	n := len(publications)
	var totalParts, totalSegments int
	for _, e := range publications {
		if e.Segmentation.VersionID != e.Work.VersionID {
			return preparedPublicationBatch{}, content.ErrInvalid
		}
		totalParts += len(e.Publication.Parts)
		totalSegments += len(e.Segmentation.Segments)
	}

	blobCap := n*2 + totalParts
	blobIDBySHA := make(map[string]string, blobCap)
	insertedSHA := make(map[string]bool, blobCap)
	blobIDs := make([]string, 0, blobCap)
	blobKeys := make([]string, 0, blobCap)
	blobHashes := make([]string, 0, blobCap)
	blobSizes := make([]int64, 0, blobCap)

	lookupBlobID := func(sha string) string {
		if id, ok := blobIDBySHA[sha]; ok {
			return id
		}
		id := content.StableID("blob", org, sha)
		blobIDBySHA[sha] = id
		return id
	}
	recordBlob := func(b content.Blob) string {
		id := lookupBlobID(b.SHA256)
		if !insertedSHA[b.SHA256] {
			insertedSHA[b.SHA256] = true
			blobIDs = append(blobIDs, id)
			blobKeys = append(blobKeys, b.Key)
			blobHashes = append(blobHashes, b.SHA256)
			blobSizes = append(blobSizes, b.Size)
		}
		return id
	}
	metadataBlobID := func(f versionMetadataField) *string {
		if f.blob == nil {
			return nil
		}
		var id string
		if f.blob.Key != "" {
			id = recordBlob(*f.blob)
		} else {
			id = lookupBlobID(f.blob.SHA256)
		}
		return &id
	}

	versionIDs := make([]string, n)
	recordIDs := make([]string, n)
	slots := make([]string, n)
	digests := make([]string, n)
	orders := make([]int64, n)
	positions := make([]string, n)
	predecessors := make([]string, n)
	textBlobs := make([]string, n)
	manifestBlobs := make([]string, n)
	provenances := make([][]byte, n)
	extensions := make([][]byte, n)
	provenanceBlobs := make([]*string, n)
	extensionsBlobs := make([]*string, n)
	hasMedia := make([]bool, n)

	partVersionIDs := make([]string, 0, totalParts)
	partKeys := make([]string, 0, totalParts)
	partRoles := make([]string, 0, totalParts)
	partBlobs := make([]string, 0, totalParts)
	partOffsets := make([]*int64, 0, totalParts)
	partLengths := make([]*int64, 0, totalParts)

	segIDs := make([]string, n)
	segVersionIDs := make([]string, n)
	segRecipes := make([]string, n)
	segDigests := make([]string, n)
	segProvenances := make([][]byte, n)
	segCounts := make([]int32, n)

	rowIDs := make([]string, 0, totalSegments)
	rowSegIDs := make([]string, 0, totalSegments)
	rowVersionIDs := make([]string, 0, totalSegments)
	rowPartKeys := make([]string, 0, totalSegments)
	rowStarts := make([]int32, 0, totalSegments)
	rowEnds := make([]int32, 0, totalSegments)
	rowTextSHA256s := make([]string, 0, totalSegments)
	rowDerivations := make([][]byte, 0, totalSegments)

	hasher := sha256.New()
	var sum [sha256.Size]byte
	var hexBuf [sha256.Size * 2]byte
	hashString := func(s string) string {
		hasher.Reset()
		_, _ = io.WriteString(hasher, s)
		hasher.Sum(sum[:0])
		hex.Encode(hexBuf[:], sum[:])
		return string(hexBuf[:])
	}

	for i, e := range publications {
		w, p, seg := e.Work, e.Publication, e.Segmentation
		textBlobID := recordBlob(p.Normalized)
		manifestBlobID := recordBlob(p.Manifest)
		provBlobID := metadataBlobID(metadata[i].provenance)
		extBlobID := metadataBlobID(metadata[i].extensions)

		for _, part := range p.Parts {
			partVersionIDs = append(partVersionIDs, w.VersionID)
			partKeys = append(partKeys, part.Key)
			partRoles = append(partRoles, part.Role)
			partBlobs = append(partBlobs, recordBlob(part.Blob))
			partOffsets = append(partOffsets, part.Pack.Offset)
			partLengths = append(partLengths, part.Pack.Length)
		}

		prov := metadata[i].provenance.inline
		if len(prov) == 0 {
			prov = jsonNullBytes
		}
		ext := metadata[i].extensions.inline
		if len(ext) == 0 {
			ext = jsonNullBytes
		}

		versionIDs[i] = w.VersionID
		recordIDs[i] = w.RecordID
		slots[i] = w.Slot
		digests[i] = w.Digest
		orders[i] = w.Order
		positions[i] = w.Position
		predecessors[i] = w.PredecessorID
		textBlobs[i] = textBlobID
		manifestBlobs[i] = manifestBlobID
		provenances[i] = prov
		extensions[i] = ext
		provenanceBlobs[i] = provBlobID
		extensionsBlobs[i] = extBlobID
		hasMedia[i] = len(p.BlobParts) > 0

		segProv := seg.Provenance
		if len(segProv) == 0 {
			segProv = jsonEmptyObjectBytes
		}
		segIDs[i] = seg.ID
		segVersionIDs[i] = seg.VersionID
		segRecipes[i] = seg.Recipe
		segDigests[i] = content.SegmentationDigest(seg)
		segProvenances[i] = segProv
		segCounts[i] = int32(len(seg.Segments))

		for _, s := range seg.Segments {
			derivation, err := compactSegmentDerivation(s.Derivation)
			if err != nil {
				return preparedPublicationBatch{}, err
			}
			rowIDs = append(rowIDs, s.ID)
			rowSegIDs = append(rowSegIDs, seg.ID)
			rowVersionIDs = append(rowVersionIDs, seg.VersionID)
			rowPartKeys = append(rowPartKeys, s.PartKey)
			rowStarts = append(rowStarts, int32(s.Start))
			rowEnds = append(rowEnds, int32(s.End))
			rowTextSHA256s = append(rowTextSHA256s, hashString(s.Text))
			rowDerivations = append(rowDerivations, derivation)
		}
	}

	mediaArgs, anyMedia := publicationVersionMediaArgs(org, publications)
	return preparedPublicationBatch{
		blobArgs: []any{org, blobIDs, blobKeys, blobHashes, blobSizes},
		versionArgs: []any{
			org, versionIDs, recordIDs, slots, digests, orders, positions, predecessors,
			textBlobs, manifestBlobs, provenances, extensions, provenanceBlobs, extensionsBlobs, hasMedia,
			partVersionIDs, partKeys, partRoles, partBlobs, partOffsets, partLengths,
		},
		mediaArgs: mediaArgs,
		hasMedia:  anyMedia,
		segmentationArgs: []any{
			org, segIDs, segVersionIDs, segRecipes, segDigests, segProvenances, segCounts,
			rowIDs, rowSegIDs, rowVersionIDs, rowPartKeys, rowStarts, rowEnds, rowTextSHA256s, rowDerivations,
		},
		versionIDs:      versionIDs,
		segmentationIDs: segIDs,
		digests:         segDigests,
	}, nil
}

func (group *journalGroup) queuePublications(writes *pgx.Batch, publications []content.PublicationCommit, metadata []versionMetadataWrite) (func(), error) {
	prepared, err := preparePublicationBatchArgs(group.organization, publications, metadata)
	if err != nil {
		return nil, err
	}
	n := len(publications)
	if group.digests == nil {
		group.digests = make(map[string]string, n)
	}
	for i, segID := range prepared.segmentationIDs {
		group.digests[segID] = prepared.digests[i]
	}
	writes.Queue(insertContentBlobsSQL, prepared.blobArgs...)
	writes.Queue(insertPublicationVersionsSQL, prepared.versionArgs...).QueryRow(func(row pgx.Row) error {
		var found int
		if err := row.Scan(&found); err != nil {
			return err
		}
		if found != n {
			return ErrGenerationChanged
		}
		return nil
	})
	if prepared.hasMedia {
		writes.Queue(insertPublicationVersionMediaSQL, prepared.mediaArgs...)
	}
	writes.Queue(insertPublicationSegmentationsSQL, prepared.segmentationArgs...).QueryRow(func(row pgx.Row) error {
		var complete bool
		if err := row.Scan(&complete); err != nil {
			return err
		}
		if !complete {
			return ErrGenerationChanged
		}
		return nil
	})
	return func() {
		for _, id := range prepared.versionIDs {
			group.segmented[id] = true
		}
		for _, segID := range prepared.segmentationIDs {
			group.modalitySummarized[segID] = true
		}
	}, nil
}

func (group *journalGroup) preparePublications(ctx context.Context, tx pgx.Tx, publications []content.PublicationCommit, metadata []versionMetadataWrite) error {
	writes := &pgx.Batch{}
	after, err := group.queuePublications(writes, publications, metadata)
	if err != nil {
		return err
	}
	if err := tx.SendBatch(ctx, writes).Close(); err != nil {
		return err
	}
	after()
	return nil
}
