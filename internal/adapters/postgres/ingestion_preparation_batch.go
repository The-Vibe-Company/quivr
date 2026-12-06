package postgres

import (
	"context"
	"encoding/json"
	"reflect"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/jackc/pgx/v5"
)

// prepareBulk stages compatible Publications and Vectors together even when
// their workers share an ingestion window. The pipeline rechecks mutable
// state after taking the journal fence. Single members and groups with
// work outside that pipeline retain their existing preparation.
func (group *journalGroup) prepareBulk(ctx context.Context, tx pgx.Tx, metadata []versionMetadataWrite) (bool, error) {
	if len(group.entries) < 2 {
		return false, nil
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
				return false, nil
			}
			generation = e.Generation
			for _, artifact := range e.Artifacts {
				if artifact.VersionID != e.Segmentation.VersionID || artifact.SegmentationID != e.Segmentation.ID {
					return true, content.ErrInvalid
				}
			}
			artifacts = append(artifacts, e.Artifacts...)
			vectorVersions = append(vectorVersions, e.Segmentation.VersionID)
		default:
			return false, nil
		}
	}
	if len(artifacts) == 0 && len(publications) == 0 {
		return false, nil
	}
	if len(publications) > 0 {
		if err := group.preparePublications(ctx, tx, publications, publicationMetadata); err != nil {
			return true, err
		}
	}
	if len(artifacts) > 0 {
		if _, err := insertCompactCoverageBatch(ctx, tx, group.organization, generation, artifacts); err != nil {
			return true, err
		}
		// The pipeline marks route and rebuild dirtiness for every member
		// in its Record observation batch, including on replay.
		for _, version := range vectorVersions {
			group.preparedVectors[version] = true
		}
	}
	return true, nil
}

type publicationVersionInput struct {
	ID, RecordID, Slot, Digest, Position, Predecessor, TextBlob, ManifestBlob string
	Order                                                                     int64
	Provenance, Extensions                                                    json.RawMessage
	ProvenanceBlob, ExtensionsBlob                                            *string
	HasMedia                                                                  bool
	Parts                                                                     []publicationPartInput
}

type publicationPartInput struct {
	Key, Role, Blob string
	Offset, Length  *int64
}

type publicationSegmentationInput struct {
	ID, VersionID, Recipe, Digest string
	Provenance                    json.RawMessage
	Segments                      []publicationSegmentInput
}

type publicationSegmentInput struct {
	ID, PartKey, TextSHA256 string
	Start, End              int
	Derivation              json.RawMessage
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
const insertPublicationVersionsSQL = `WITH input AS MATERIALIZED (
 SELECT d.doc,x.* FROM unnest($2::jsonb[]) d(doc)
 CROSS JOIN LATERAL jsonb_to_record(d.doc) AS x(
 "ID" text,"RecordID" text,"Slot" text,"Digest" text,"Order" bigint,"Position" text,
 "Predecessor" text,"TextBlob" text,"ManifestBlob" text,"ProvenanceBlob" text,"ExtensionsBlob" text,"HasMedia" boolean)
), stamp AS (SELECT clock_timestamp() AS published_at), versions AS (
 INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,source_position,predecessor_id,text_blob_id,manifest_blob_id,
 provenance,extensions,quarantined,processing,error_code,materialized_at,provenance_blob_id,extensions_blob_id,has_image_parts,image_parts_materialized_at)
 SELECT $1,"ID","RecordID","Slot","Digest","Order","Position",nullif("Predecessor",''),"TextBlob","ManifestBlob",
 doc->'Provenance',doc->'Extensions',false,'queued','',stamp.published_at,"ProvenanceBlob","ExtensionsBlob",CASE WHEN NOT "HasMedia" THEN false END,stamp.published_at
 FROM input CROSS JOIN stamp ORDER BY "ID"
 ON CONFLICT(organization,id) DO NOTHING RETURNING id
), parts AS (
 INSERT INTO version_parts(organization,version_id,part_key,role,blob_id,pack_offset,pack_length)
 SELECT $1,v.id,p."Key",p."Role",p."Blob",p."Offset",p."Length"
 FROM versions v JOIN input i ON i."ID"=v.id
 CROSS JOIN LATERAL jsonb_to_recordset(i.doc->'Parts') AS p("Key" text,"Role" text,"Blob" text,"Offset" bigint,"Length" bigint)
) SELECT count(*) FROM versions`

// A collision takes the established per-member path, which handles matching
// segmentation replays and derives the summary from the rows actually stored.
const insertPublicationSegmentationsSQL = `WITH input AS MATERIALIZED (
 SELECT d.doc,x.* FROM unnest($2::jsonb[]) d(doc)
 CROSS JOIN LATERAL jsonb_to_record(d.doc) AS x("ID" text,"VersionID" text,"Recipe" text,"Digest" text)
), segments_input AS MATERIALIZED (
 SELECT h."ID" AS segmentation_id,h."VersionID" AS version_id,s.*
 FROM input h CROSS JOIN LATERAL jsonb_array_elements(h.doc->'Segments') WITH ORDINALITY x(doc,pos)
 CROSS JOIN LATERAL jsonb_to_record(x.doc) AS s("ID" text,"PartKey" text,"Start" integer,"End" integer,"TextSHA256" text,"Derivation" jsonb)
 ORDER BY x.pos
), lead AS (
 SELECT DISTINCT ON (segmentation_id) segmentation_id,"ID","TextSHA256" FROM segments_input
 WHERE "Derivation"->'region' IS NULL
 ORDER BY segmentation_id,coalesce(("Derivation"->>'ordinal')::integer,0),"ID"
), headers AS (
 INSERT INTO segmentations(organization,id,version_id,recipe,digest,provenance,segment_count,lead_segment_id,lead_text_sha256)
 SELECT $1,h."ID",h."VersionID",h."Recipe",h."Digest",h.doc->'Provenance',jsonb_array_length(h.doc->'Segments'),l."ID",l."TextSHA256"
 FROM input h LEFT JOIN lead l ON l.segmentation_id=h."ID" ORDER BY h."ID"
 ON CONFLICT(organization,id) DO NOTHING RETURNING id
), rows AS (
 INSERT INTO segments(organization,id,segmentation_id,version_id,part_key,start_offset,end_offset,text_sha256,derivation)
 SELECT $1,s."ID",s.segmentation_id,s.version_id,s."PartKey",s."Start",s."End",s."TextSHA256",s."Derivation"
 FROM segments_input s JOIN headers h ON h.id=s.segmentation_id ORDER BY s."ID"
 ON CONFLICT(organization,id) DO NOTHING RETURNING id
) SELECT (SELECT count(*) FROM headers)=(SELECT count(*) FROM input)
 AND (SELECT count(*) FROM rows)=(SELECT count(*) FROM segments_input)`

func (group *journalGroup) preparePublications(ctx context.Context, tx pgx.Tx, publications []content.PublicationCommit, metadata []versionMetadataWrite) error {
	org := group.organization
	n := len(publications)
	versionInputs := make([]publicationVersionInput, n)
	segmentationInputs := make([]publicationSegmentationInput, n)
	var blobs []content.Blob
	blobID := func(b content.Blob) string { return content.StableID("blob", org, b.SHA256) }
	for i, e := range publications {
		w, p, seg := e.Work, e.Publication, e.Segmentation
		if seg.VersionID != w.VersionID {
			return content.ErrInvalid
		}
		blobs = append(blobs, p.Normalized, p.Manifest)
		blobs = append(blobs, metadata[i].blobs()...)
		parts := make([]publicationPartInput, len(p.Parts))
		for j, part := range p.Parts {
			blobs = append(blobs, part.Blob)
			parts[j] = publicationPartInput{Key: part.Key, Role: part.Role, Blob: blobID(part.Blob), Offset: part.Pack.Offset, Length: part.Pack.Length}
		}
		versionInputs[i] = publicationVersionInput{
			ID: w.VersionID, RecordID: w.RecordID, Slot: w.Slot, Digest: w.Digest, Order: w.Order,
			Position: w.Position, Predecessor: w.PredecessorID, TextBlob: blobID(p.Normalized), ManifestBlob: blobID(p.Manifest),
			Provenance: metadata[i].provenance.inline, Extensions: metadata[i].extensions.inline,
			ProvenanceBlob: metadata[i].provenance.blobID(org), ExtensionsBlob: metadata[i].extensions.blobID(org),
			HasMedia: len(p.BlobParts) > 0, Parts: parts,
		}
		input, err := publicationSegmentation(seg)
		if err != nil {
			return err
		}
		segmentationInputs[i] = input
	}

	writes := &pgx.Batch{}
	writes.Queue(insertContentBlobsSQL, contentBlobInsertArgs(org, blobs)...)
	writes.Queue(insertPublicationVersionsSQL, org, versionInputs).QueryRow(func(row pgx.Row) error {
		var found int
		if err := row.Scan(&found); err != nil {
			return err
		}
		if found != n {
			return ErrGenerationChanged
		}
		return nil
	})
	for _, e := range publications {
		if p := e.Publication; len(p.BlobParts) != 0 {
			writes.Queue(insertVersionMediaSQL, versionMediaArgs(org, e.Work.VersionID, p)...)
		}
	}
	writes.Queue(insertPublicationSegmentationsSQL, org, segmentationInputs).QueryRow(func(row pgx.Row) error {
		var complete bool
		if err := row.Scan(&complete); err != nil {
			return err
		}
		if !complete {
			return ErrGenerationChanged
		}
		return nil
	})
	if err := tx.SendBatch(ctx, writes).Close(); err != nil {
		return err
	}
	for _, version := range versionInputs {
		group.segmented[version.ID] = true
	}
	return nil
}

func publicationSegmentation(seg content.Segmentation) (publicationSegmentationInput, error) {
	batch, err := prepareSegmentInsertBatch(seg.Segments)
	if err != nil {
		return publicationSegmentationInput{}, err
	}
	provenance := seg.Provenance
	if len(provenance) == 0 {
		provenance = json.RawMessage("{}")
	}
	out := publicationSegmentationInput{ID: seg.ID, VersionID: seg.VersionID, Recipe: seg.Recipe,
		Digest: content.SegmentationDigest(seg), Provenance: provenance, Segments: make([]publicationSegmentInput, len(batch.IDs))}
	for i, id := range batch.IDs {
		out.Segments[i] = publicationSegmentInput{ID: id, PartKey: batch.PartKeys[i], TextSHA256: batch.TextSHA256s[i],
			Start: batch.Starts[i], End: batch.Ends[i], Derivation: json.RawMessage(batch.Derivations[i])}
	}
	return out, nil
}
