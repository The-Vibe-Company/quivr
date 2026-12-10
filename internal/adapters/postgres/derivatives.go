package postgres

import (
	"context"
	"encoding/json"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/jackc/pgx/v5"
)

// insertVersionMediaSQL records the Blob Parts and derivatives of one Version.
// A Blob Part takes its media type, length and checksum from the verified Blob
// it references, never from the Manifest. A derivative is written only with
// the Blob Part row this statement wrote (the foreign key also requires it),
// so a part dropped for an unverified Blob drops its derivatives too. Rows are
// immutable facts, so a replay inserts nothing.
const insertVersionMediaSQL = `WITH blob_parts AS (
 INSERT INTO version_blob_parts(organization,version_id,part_key,blob_id,role,media_type,byte_length,sha256,width,height,exif_orientation,orientation_normalized,parent_key)
 SELECT $1,$2,p.part_key,p.blob_id,p.role,b.media_type,b.byte_length,b.sha256,nullif(p.width,0),nullif(p.height,0),nullif(p.orientation,0)::smallint,p.normalized,nullif(p.parent_key,'')
 FROM unnest($3::text[],$4::text[],$5::text[],$6::text[],$7::int[],$8::int[],$9::int[],$10::bool[]) p(part_key,blob_id,role,parent_key,width,height,orientation,normalized)
 JOIN verified_blobs b ON b.organization=$1 AND b.blob_id=p.blob_id
 ON CONFLICT DO NOTHING
 RETURNING part_key,media_type
), derivatives AS (
 INSERT INTO version_derivatives(organization,version_id,part_key,kind,variant,object_key,media_type,byte_length,sha256,width,height,producer)
 SELECT $1,$2,d.part_key,d.kind,d.variant,d.object_key,d.media_type,d.byte_length,d.sha256,d.width,d.height,d.producer
 FROM unnest($11::text[],$12::text[],$13::text[],$14::text[],$15::text[],$16::bigint[],$17::text[],$18::int[],$19::int[],$20::text[]) d(part_key,kind,variant,object_key,media_type,byte_length,sha256,width,height,producer)
 JOIN blob_parts p ON p.part_key=d.part_key
 ON CONFLICT DO NOTHING
) UPDATE record_versions SET has_image_parts=EXISTS (
 SELECT 1 FROM blob_parts WHERE lower(media_type) LIKE 'image/%'
) WHERE organization=$1 AND id=$2`

// insertVersionMedia records a publication's Blob Parts and derivatives in the
// caller's transaction, so they commit atomically with the Version.
func insertVersionMedia(ctx context.Context, tx pgx.Tx, org, versionID string, p content.Publication) error {
	if len(p.BlobParts) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, insertVersionMediaSQL, versionMediaArgs(org, versionID, p)...)
	return err
}

func versionMediaArgs(org, versionID string, p content.Publication) []any {
	n := len(p.BlobParts)
	keys, blobs, roles, parents := make([]string, n), make([]string, n), make([]string, n), make([]string, n)
	widths, heights, orientations, normalized := make([]int32, n), make([]int32, n), make([]int32, n), make([]bool, n)
	for i, b := range p.BlobParts {
		keys[i], blobs[i], roles[i], parents[i] = b.Key, b.BlobID, b.Role, b.ParentKey
		widths[i], heights[i], orientations[i] = int32(b.Facts.Width), int32(b.Facts.Height), int32(b.Facts.ExifOrientation)
		normalized[i] = b.Facts.OrientationNormalized
	}
	m := len(p.Derivatives)
	dKeys, kinds, variants, objects, types, sums, producers := make([]string, m), make([]string, m), make([]string, m), make([]string, m), make([]string, m), make([]string, m), make([]string, m)
	sizes, dWidths, dHeights := make([]int64, m), make([]int32, m), make([]int32, m)
	for i, d := range p.Derivatives {
		dKeys[i], kinds[i], variants[i], objects[i], types[i], sums[i], producers[i] = d.PartKey, d.Kind, d.Variant, d.Blob.Key, d.MediaType, d.Blob.SHA256, d.Producer
		sizes[i], dWidths[i], dHeights[i] = d.Blob.Size, int32(d.Width), int32(d.Height)
	}
	return []any{org, versionID, keys, blobs, roles, parents, widths, heights, orientations, normalized,
		dKeys, kinds, variants, objects, types, sizes, sums, dWidths, dHeights, producers}
}

// insertPublicationVersionMediaSQL records the Blob Parts and derivatives for
// every media-bearing Version in a bulk publication group in one statement,
// preserving exact per-Version verified_blobs filtering, derivative FK scoping,
// and has_image_parts updates in deterministic PK lock order.
const insertPublicationVersionMediaSQL = `WITH blob_parts AS (
 INSERT INTO version_blob_parts(organization,version_id,part_key,blob_id,role,media_type,byte_length,sha256,width,height,exif_orientation,orientation_normalized,parent_key)
 SELECT $1,p.version_id,p.part_key,p.blob_id,p.role,b.media_type,b.byte_length,b.sha256,nullif(p.width,0),nullif(p.height,0),nullif(p.orientation,0)::smallint,p.normalized,nullif(p.parent_key,'')
 FROM unnest($3::text[],$4::text[],$5::text[],$6::text[],$7::text[],$8::int[],$9::int[],$10::int[],$11::bool[]) p(version_id,part_key,blob_id,role,parent_key,width,height,orientation,normalized)
 JOIN verified_blobs b ON b.organization=$1 AND b.blob_id=p.blob_id
 ORDER BY p.version_id,p.part_key
 ON CONFLICT DO NOTHING
 RETURNING version_id,part_key,media_type
), derivatives AS (
 INSERT INTO version_derivatives(organization,version_id,part_key,kind,variant,object_key,media_type,byte_length,sha256,width,height,producer)
 SELECT $1,d.version_id,d.part_key,d.kind,d.variant,d.object_key,d.media_type,d.byte_length,d.sha256,d.width,d.height,d.producer
 FROM unnest($12::text[],$13::text[],$14::text[],$15::text[],$16::text[],$17::text[],$18::bigint[],$19::text[],$20::int[],$21::int[],$22::text[]) d(version_id,part_key,kind,variant,object_key,media_type,byte_length,sha256,width,height,producer)
 JOIN blob_parts p ON (p.version_id,p.part_key)=(d.version_id,d.part_key)
 ORDER BY d.version_id,d.part_key,d.kind,d.variant
 ON CONFLICT DO NOTHING
) UPDATE record_versions v SET has_image_parts=EXISTS (
 SELECT 1 FROM blob_parts bp WHERE bp.version_id=v.id AND lower(bp.media_type) LIKE 'image/%'
) WHERE v.organization=$1 AND v.id=ANY($2::text[])`

func publicationVersionMediaArgs(org string, publications []content.PublicationCommit) ([]any, bool) {
	var totalVersions, totalParts, totalDerivatives int
	for _, e := range publications {
		if len(e.Publication.BlobParts) == 0 {
			continue
		}
		totalVersions++
		totalParts += len(e.Publication.BlobParts)
		totalDerivatives += len(e.Publication.Derivatives)
	}
	if totalVersions == 0 {
		return nil, false
	}
	versionIDs := make([]string, 0, totalVersions)
	bpVersions := make([]string, 0, totalParts)
	bpKeys := make([]string, 0, totalParts)
	bpBlobs := make([]string, 0, totalParts)
	bpRoles := make([]string, 0, totalParts)
	bpParents := make([]string, 0, totalParts)
	bpWidths := make([]int32, 0, totalParts)
	bpHeights := make([]int32, 0, totalParts)
	bpOrientations := make([]int32, 0, totalParts)
	bpNormalized := make([]bool, 0, totalParts)

	dVersions := make([]string, 0, totalDerivatives)
	dKeys := make([]string, 0, totalDerivatives)
	dKinds := make([]string, 0, totalDerivatives)
	dVariants := make([]string, 0, totalDerivatives)
	dObjects := make([]string, 0, totalDerivatives)
	dTypes := make([]string, 0, totalDerivatives)
	dSizes := make([]int64, 0, totalDerivatives)
	dSums := make([]string, 0, totalDerivatives)
	dWidths := make([]int32, 0, totalDerivatives)
	dHeights := make([]int32, 0, totalDerivatives)
	dProducers := make([]string, 0, totalDerivatives)

	for _, e := range publications {
		p := e.Publication
		if len(p.BlobParts) == 0 {
			continue
		}
		vid := e.Work.VersionID
		versionIDs = append(versionIDs, vid)
		for _, b := range p.BlobParts {
			bpVersions = append(bpVersions, vid)
			bpKeys = append(bpKeys, b.Key)
			bpBlobs = append(bpBlobs, b.BlobID)
			bpRoles = append(bpRoles, b.Role)
			bpParents = append(bpParents, b.ParentKey)
			bpWidths = append(bpWidths, int32(b.Facts.Width))
			bpHeights = append(bpHeights, int32(b.Facts.Height))
			bpOrientations = append(bpOrientations, int32(b.Facts.ExifOrientation))
			bpNormalized = append(bpNormalized, b.Facts.OrientationNormalized)
		}
		for _, d := range p.Derivatives {
			dVersions = append(dVersions, vid)
			dKeys = append(dKeys, d.PartKey)
			dKinds = append(dKinds, d.Kind)
			dVariants = append(dVariants, d.Variant)
			dObjects = append(dObjects, d.Blob.Key)
			dTypes = append(dTypes, d.MediaType)
			dSizes = append(dSizes, d.Blob.Size)
			dSums = append(dSums, d.Blob.SHA256)
			dWidths = append(dWidths, int32(d.Width))
			dHeights = append(dHeights, int32(d.Height))
			dProducers = append(dProducers, d.Producer)
		}
	}
	return []any{
		org, versionIDs,
		bpVersions, bpKeys, bpBlobs, bpRoles, bpParents, bpWidths, bpHeights, bpOrientations, bpNormalized,
		dVersions, dKeys, dKinds, dVariants, dObjects, dTypes, dSizes, dSums, dWidths, dHeights, dProducers,
	}, true
}

// replaceVersionMedia is insertVersionMedia for a quarantined Version that is
// published again from a new normalization: its previous facts go first.
func replaceVersionMedia(ctx context.Context, tx pgx.Tx, org, versionID string, p content.Publication) error {
	if _, err := tx.Exec(ctx, `DELETE FROM version_derivatives WHERE organization=$1 AND version_id=$2`, org, versionID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM version_blob_parts WHERE organization=$1 AND version_id=$2`, org, versionID); err != nil {
		return err
	}
	return insertVersionMedia(ctx, tx, org, versionID, p)
}

// partObjectSQL locates the object behind one Record-scoped content read.
// Every fence of a content read applies before any object is touched: the
// Version belongs to the Record, the Record is neither withdrawn nor
// tombstoned, the Version is not quarantined, and the caller's principals
// pass the Record ACL (appended by visibilityPredicate).
const partObjectSQL = `SELECT r.corpus_id,
 CASE WHEN $5='original' THEN bp.media_type ELSE d.media_type END,
 CASE WHEN $5='original' THEN b.object_key ELSE d.object_key END,
 CASE WHEN $5='original' THEN bp.sha256 ELSE d.sha256 END,
 CASE WHEN $5='original' THEN bp.byte_length ELSE d.byte_length END,
 CASE WHEN $5='original' THEN coalesce(bp.width,0) ELSE d.width END,
 CASE WHEN $5='original' THEN coalesce(bp.height,0) ELSE d.height END
FROM record_versions v
JOIN records r ON (r.organization,r.id)=(v.organization,v.record_id)
JOIN version_blob_parts bp ON bp.organization=v.organization AND bp.version_id=v.id AND bp.part_key=$4
JOIN verified_blobs b ON (b.organization,b.blob_id)=(bp.organization,bp.blob_id)
LEFT JOIN version_derivatives d ON d.organization=v.organization AND d.version_id=v.id AND d.part_key=bp.part_key AND d.kind='` + content.DerivativeImageRendition + `' AND d.variant=$5
WHERE v.organization=$1 AND v.record_id=$2 AND v.id=$3 AND NOT v.quarantined AND NOT ` + recordGoneSQL + `
 AND ($5='original' OR d.object_key IS NOT NULL)`

// PartObject implements content.PartContentReader.
func (s VersionStore) PartObject(ctx context.Context, org, recordID, versionID, partKey, variant string) (string, content.PartObject, error) {
	var corpusID string
	var o content.PartObject
	var width, height int32
	args := []any{org, recordID, versionID, partKey, variant}
	acl := visibilityPredicate(ctx, &args, "r")
	err := s.Pool.QueryRow(ctx, partObjectSQL+acl, args...).Scan(&corpusID, &o.MediaType, &o.Blob.Key, &o.Blob.SHA256, &o.Blob.Size, &width, &height)
	o.Width, o.Height = int(width), int(height)
	return corpusID, o, notFound(err)
}

// ingestionMediaSQL reads each Blob Part of a Version with its preferred
// image rendition: the 1024px preview, or else the 512px thumbnail. A visual
// embedder upscales its input to its own working resolution, so the larger
// upright rendition keeps the detail a thumbnail would starve it of. One primary-key range
// scan of each table; no Record fence, since only ingestion of the Version
// itself reads it.
const ingestionMediaSQL = `SELECT bp.part_key,coalesce(bp.width,0),coalesce(bp.height,0),
 coalesce(d.variant,''),coalesce(d.object_key,''),coalesce(d.media_type,''),coalesce(d.byte_length,0),coalesce(d.sha256,''),coalesce(d.width,0),coalesce(d.height,0),coalesce(d.producer,'')
FROM version_blob_parts bp
LEFT JOIN LATERAL (
 SELECT variant,object_key,media_type,byte_length,sha256,width,height,producer FROM version_derivatives
 WHERE organization=bp.organization AND version_id=bp.version_id AND part_key=bp.part_key
  AND kind='` + content.DerivativeImageRendition + `' AND variant IN ('` + content.VariantThumbnail + `','` + content.VariantPreview + `')
 ORDER BY variant='` + content.VariantPreview + `' DESC LIMIT 1
) d ON true
WHERE bp.organization=$1 AND bp.version_id=$2`

var _ content.IngestionMediaReader = VersionStore{}

// IngestionMedia implements content.IngestionMediaReader.
func (s VersionStore) IngestionMedia(ctx context.Context, org, versionID string) (map[string]content.IngestionMedia, error) {
	rows, err := s.Pool.Query(ctx, ingestionMediaSQL, org, versionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]content.IngestionMedia{}
	for rows.Next() {
		var key string
		var width, height, dWidth, dHeight int32
		var d content.Derivative
		if err := rows.Scan(&key, &width, &height, &d.Variant, &d.Blob.Key, &d.MediaType, &d.Blob.Size, &d.Blob.SHA256, &dWidth, &dHeight, &d.Producer); err != nil {
			return nil, err
		}
		m := content.IngestionMedia{Width: int(width), Height: int(height)}
		if d.Blob.Key != "" {
			d.PartKey, d.Kind, d.Width, d.Height = key, content.DerivativeImageRendition, int(dWidth), int(dHeight)
			m.Rendition = &d
		}
		out[key] = m
	}
	return out, rows.Err()
}

// mediaJSON encodes a normalization's media for its column; nil stays NULL.
func mediaJSON(m *content.NormalizedMedia) ([]byte, error) {
	if m.Empty() {
		return nil, nil
	}
	return json.Marshal(m)
}

// scanMedia decodes the media column; NULL is no media.
func scanMedia(raw []byte) (*content.NormalizedMedia, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var m content.NormalizedMedia
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, content.ErrArtifactCorrupt
	}
	if m.Empty() {
		return nil, nil
	}
	return &m, nil
}
