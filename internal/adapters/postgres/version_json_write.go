package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/sync/errgroup"
)

const versionMetadataEnabledSQL = `EXISTS(SELECT 1 FROM version_metadata_compaction WHERE singleton AND enabled)`
const versionMetadataInlineBytes = 256

// versionMetadataStubBytes bounds the inline copy of the common metadata that
// an offloaded extensions object keeps (see versionMetadataStub).
// It stays under the size at which PostgreSQL compresses a column value.
const versionMetadataStubBytes = 1024

// Extension namespaces the stub reads or must never hide.
const (
	commonMetadataNamespace = content.CommonMetadataNamespace
	transcriptNamespace     = "audio-transcribe.transcript"
)

type versionMetadataField struct {
	inline []byte
	blob   *content.Blob
}

func (f versionMetadataField) blobID(org string) *string {
	if f.blob == nil {
		return nil
	}
	id := content.StableID("blob", org, f.blob.SHA256)
	return &id
}

type versionMetadataWrite struct {
	provenance, extensions versionMetadataField
}

func (m versionMetadataWrite) blobs() []content.Blob {
	var blobs []content.Blob
	for _, field := range []versionMetadataField{m.provenance, m.extensions} {
		if field.blob != nil && field.blob.Key != "" {
			blobs = append(blobs, *field.blob)
		}
	}
	return blobs
}

func marshalVersionMetadata(w content.Work) (versionMetadataWrite, error) {
	var m versionMetadataWrite
	provenance, err := json.Marshal(w.Command.Provenance)
	if err != nil {
		return m, err
	}
	extensions := w.Command.Extensions
	if extensions == nil {
		extensions = content.Extensions{}
	}
	rawExtensions, err := json.Marshal(extensions)
	if err != nil {
		return m, err
	}
	m.provenance.inline, m.extensions.inline = provenance, rawExtensions
	return m, nil
}

// offloaded records that raw now lives in blob. Provenance is cleared.
// Extensions keep a stub or a marker that repair has nothing to do.
func (f *versionMetadataField) offloaded(blob *content.Blob, raw []byte, extensions bool) {
	f.inline, f.blob = []byte("{}"), blob
	if extensions {
		f.inline = compactedVersionExtensions(raw)
	}
}

// This marker is only for compaction. Search recognizes the quivr.metadata
// key as a stub, so the marker leaves metadata and transcripts blob-backed.
const unstubbableVersionExtensions = `{"quivr.compaction_unstubbable":true}`

func compactedVersionExtensions(raw []byte) []byte {
	if stub := versionMetadataStub(raw); stub != nil {
		return stub
	}
	return []byte(unstubbableVersionExtensions)
}

// versionMetadataStub returns the inline copy of the common metadata
// extension, {"quivr.metadata": <node>}, that stays in record_versions.extensions
// after the full object moves to extensions_blob_id. Search hydration reads it
// instead of fetching the blob. Full Version reads never use it: a non-NULL
// extensions_blob_id always selects the blob.
//
// A stub also promises that the blob holds nothing else hydration reads, so
// none is made when the object carries a transcript: audio hydration must keep
// reading that blob. None is made over versionMetadataStubBytes either.
// An object without common metadata gets the absence marker
// {"quivr.metadata": null}: the key exists and its data is NULL, as a read of
// the object finds none.
func versionMetadataStub(raw []byte) []byte {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return nil
	}
	node, ok := fields[commonMetadataNamespace]
	if _, transcript := fields[transcriptNamespace]; transcript {
		return nil
	}
	if !ok {
		node = json.RawMessage("null")
	}
	stub, err := json.Marshal(map[string]json.RawMessage{commonMetadataNamespace: node})
	if err != nil || len(stub) > versionMetadataStubBytes {
		return nil
	}
	return stub
}

func (m versionMetadataWrite) canOffload() bool {
	return len(m.provenance.inline) > versionMetadataInlineBytes || len(m.extensions.inline) > versionMetadataInlineBytes
}

// Validate with PostgreSQL before casting. Some valid JSON (such as numbers
// outside the JSONB numeric range) still fails the cast.
const canonicalIngestionMetadataSQL = `WITH eligible AS MATERIALIZED (
 SELECT m.n,m.provenance,m.extensions FROM
 unnest($2::integer[],$3::text[],$4::text[],$5::text[],$6::text[],$7::text[],$8::text[],$9::text[])
 m(n,receipt_id,version_id,record_id,slot,digest,provenance,extensions)
 WHERE ` + versionMetadataEnabledSQL + ` AND ` + publicationMetadataEligibleSQL + `
)
SELECT m.n,
 CASE WHEN p.sql_error_code IS NULL AND e.sql_error_code IS NULL THEN m.provenance::jsonb::text END,
 CASE WHEN p.sql_error_code IS NULL AND e.sql_error_code IS NULL THEN m.extensions::jsonb::text END,
 coalesce(p.sql_error_code,e.sql_error_code,''),coalesce(p.message,e.message,''),
 coalesce(CASE WHEN p.sql_error_code IS NULL THEN e.detail ELSE p.detail END,''),
 coalesce(CASE WHEN p.sql_error_code IS NULL THEN e.hint ELSE p.hint END,'')
FROM eligible m
CROSS JOIN LATERAL pg_input_error_info(m.provenance,'jsonb') p
CROSS JOIN LATERAL pg_input_error_info(m.extensions,'jsonb') e`

func prepareIngestionMetadata(ctx context.Context, db querier, blobs content.Blobs, org string, entries []content.IngestionCommit, outcomes []error) ([]versionMetadataWrite, error) {
	metadata := make([]versionMetadataWrite, len(entries))
	var indexes []int32
	var receipts, versions, records, slots, digests, provenance, extensions []string
	for i, entry := range entries {
		if entry.Kind != content.CommitPublication && entry.Kind != content.CommitMaterialization {
			continue
		}
		w := entry.Publication.Work
		m, err := marshalVersionMetadata(w)
		metadata[i], outcomes[i] = m, err
		if err != nil || !m.canOffload() {
			continue
		}
		indexes = append(indexes, int32(i))
		receipts, versions = append(receipts, w.ReceiptID), append(versions, w.VersionID)
		records, slots, digests = append(records, w.RecordID), append(slots, w.Slot), append(digests, w.Digest)
		provenance, extensions = append(provenance, string(m.provenance.inline)), append(extensions, string(m.extensions.inline))
	}
	if len(indexes) == 0 {
		return metadata, nil
	}
	rows, err := db.Query(ctx, canonicalIngestionMetadataSQL, org, indexes, receipts, versions, records, slots, digests, provenance, extensions)
	if err != nil {
		return nil, err
	}
	var eligible []int
	var i int
	var p, e []byte
	var code, message, detail, hint string
	if _, err := pgx.ForEachRow(rows, []any{&i, &p, &e, &code, &message, &detail, &hint}, func() error {
		if code != "" {
			outcomes[i] = &pgconn.PgError{Code: code, Message: message, Detail: detail, Hint: hint, Severity: "ERROR", SeverityUnlocalized: "ERROR"}
		} else {
			metadata[i].provenance.inline, metadata[i].extensions.inline = p, e
			eligible = append(eligible, i)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return metadata, offloadIngestionMetadata(ctx, db, blobs, org, entries, metadata, outcomes, eligible)
}

type ingestionMetadataUpload struct {
	raw      []byte
	sha      string
	values   context.Context
	existing *content.Blob
	blob     content.Blob
	err      error
}

func offloadIngestionMetadata(ctx context.Context, db querier, blobs content.Blobs, org string, entries []content.IngestionCommit, metadata []versionMetadataWrite, outcomes []error, eligible []int) error {
	uploads := make(map[string]*ingestionMetadataUpload)
	var ids []string
	fields := make([][2]*ingestionMetadataUpload, len(entries))
	for _, i := range eligible {
		for j, field := range []versionMetadataField{metadata[i].provenance, metadata[i].extensions} {
			raw, err := compactVersionMetadata(field.inline)
			if err != nil {
				outcomes[i] = err
				break
			}
			if raw == nil {
				continue
			}
			sha := content.Hash(raw)
			id := content.StableID("blob", org, sha)
			upload := uploads[id]
			if upload == nil {
				upload = &ingestionMetadataUpload{raw: raw, sha: sha, values: entries[i].Context}
				uploads[id] = upload
				ids = append(ids, id)
			}
			fields[i][j] = upload
		}
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := db.Query(ctx, `SELECT b.blob_id,b.object_key,b.sha256,b.byte_length
FROM unnest($2::text[]) ids(id) JOIN content_blobs b ON (b.organization,b.blob_id)=($1,ids.id)`, org, ids)
	if err != nil {
		return err
	}
	var id string
	var blob content.Blob
	if _, err := pgx.ForEachRow(rows, []any{&id, &blob.Key, &blob.SHA256, &blob.Size}, func() error {
		existing := blob
		uploads[id].existing = &existing
		return nil
	}); err != nil {
		return err
	}
	var group errgroup.Group
	group.SetLimit(16)
	for _, id := range ids {
		upload := uploads[id]
		group.Go(func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			// A failed object only affects entries that reference its hash.
			upload.blob, upload.err = ensureVersionMetadataBlob(ingestionMemberContext{ctx, upload.values}, blobs, org, upload.sha, upload.raw, upload.existing)
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, i := range eligible {
		if outcomes[i] != nil {
			continue
		}
		for j, field := range []*versionMetadataField{&metadata[i].provenance, &metadata[i].extensions} {
			if upload := fields[i][j]; upload != nil {
				if upload.err != nil {
					outcomes[i] = upload.err
					break
				}
				field.offloaded(&upload.blob, upload.raw, j == 1)
			}
		}
	}
	return nil
}

func prepareVersionMetadata(ctx context.Context, db querier, blobs content.Blobs, w content.Work, pending map[string]content.Blob, enabled func() (bool, error)) (versionMetadataWrite, error) {
	m, err := marshalVersionMetadata(w)
	if err != nil || !m.canOffload() {
		return m, err
	}
	offload, err := enabled()
	if err != nil || !offload {
		return m, err
	}
	// Normalize numeric literals and object ordering the same way as the
	// historical JSONB read before hashing.
	var provenance, extensions []byte
	if err = db.QueryRow(ctx, `SELECT $1::jsonb::text, $2::jsonb::text`, string(m.provenance.inline), string(m.extensions.inline)).Scan(&provenance, &extensions); err != nil {
		return m, err
	}
	if pending == nil {
		pending = make(map[string]content.Blob)
	}
	return offloadVersionMetadata(ctx, db, blobs, w.Organization, provenance, extensions, pending)
}

func offloadVersionMetadata(ctx context.Context, db querier, blobs content.Blobs, org string, provenance, extensions []byte, pending map[string]content.Blob) (versionMetadataWrite, error) {
	m := versionMetadataWrite{provenance: versionMetadataField{inline: provenance}, extensions: versionMetadataField{inline: extensions}}
	for i, f := range []*versionMetadataField{&m.provenance, &m.extensions} {
		raw, err := compactVersionMetadata(f.inline)
		if err != nil {
			return m, err
		}
		if raw == nil {
			continue
		}
		sha := content.Hash(raw)
		id := content.StableID("blob", org, sha)
		if blob, ok := pending[id]; ok {
			f.offloaded(&blob, raw, i == 1)
			continue
		}
		blob, err := storeVersionMetadataBlob(ctx, db, blobs, org, id, sha, raw)
		if err != nil {
			return m, err
		}
		f.offloaded(&blob, raw, i == 1)
		pending[id] = blob
	}
	return m, nil
}

func compactVersionMetadata(raw []byte) ([]byte, error) {
	if len(raw) <= versionMetadataInlineBytes {
		return nil, nil
	}
	var canonical bytes.Buffer
	if err := json.Compact(&canonical, raw); err != nil {
		return nil, err
	}
	if canonical.Len() <= versionMetadataInlineBytes || canonical.Len() > maxVersionMetadataBlobBytes {
		return nil, nil
	}
	return canonical.Bytes(), nil
}

func storeVersionMetadataBlob(ctx context.Context, db querier, blobs content.Blobs, org, id, sha string, raw []byte) (content.Blob, error) {
	if blobs == nil {
		return content.Blob{}, fmt.Errorf("version metadata blob store unavailable: %w", content.ErrArtifactMissing)
	}
	var blob content.Blob
	err := db.QueryRow(ctx, `SELECT object_key,sha256,byte_length FROM content_blobs WHERE organization=$1 AND blob_id=$2`,
		org, id).Scan(&blob.Key, &blob.SHA256, &blob.Size)
	if errors.Is(err, pgx.ErrNoRows) {
		return ensureVersionMetadataBlob(ctx, blobs, org, sha, raw, nil)
	}
	if err != nil {
		return content.Blob{}, err
	}
	return ensureVersionMetadataBlob(ctx, blobs, org, sha, raw, &blob)
}

func ensureVersionMetadataBlob(ctx context.Context, blobs content.Blobs, org, sha string, raw []byte, existing *content.Blob) (content.Blob, error) {
	if blobs == nil {
		return content.Blob{}, fmt.Errorf("version metadata blob store unavailable: %w", content.ErrArtifactMissing)
	}
	var blob content.Blob
	if existing != nil {
		blob = *existing
	} else {
		var err error
		blob, err = blobs.Put(ctx, org, raw)
		if err != nil {
			return content.Blob{}, fmt.Errorf("write version metadata: %w", err)
		}
	}
	if blob.Key == "" || blob.SHA256 != sha || blob.Size != int64(len(raw)) {
		return content.Blob{}, content.ErrArtifactCorrupt
	}
	if existing != nil {
		// Verify the shared bytes before discarding the inline copy.
		if _, err := blobs.Read(ctx, blob); err != nil {
			return content.Blob{}, fmt.Errorf("verify shared version metadata: %w", err)
		}
		blob.Key = "" // the catalog already has this verified object's key
	}
	return blob, nil
}

// The canonical object stores accept up to 2 MiB. Leave larger legacy
// values inline, where PostgreSQL already supports them.
const maxVersionMetadataBlobBytes = 2 << 20
