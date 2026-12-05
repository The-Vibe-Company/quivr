package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/jackc/pgx/v5"
)

const versionMetadataEnabledSQL = `EXISTS(SELECT 1 FROM version_metadata_compaction WHERE singleton AND enabled)`
const versionMetadataInlineBytes = 256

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

func prepareVersionMetadata(ctx context.Context, db querier, blobs content.Blobs, w content.Work, pending map[string]content.Blob, enabled func() (bool, error)) (versionMetadataWrite, error) {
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
	if len(provenance) <= versionMetadataInlineBytes && len(rawExtensions) <= versionMetadataInlineBytes {
		return m, nil
	}
	offload, err := enabled()
	if err != nil || !offload {
		return m, err
	}
	// Normalize numeric literals and object ordering the same way as the
	// historical JSONB read before hashing.
	if err = db.QueryRow(ctx, `SELECT $1::jsonb::text, $2::jsonb::text`, string(provenance), string(rawExtensions)).Scan(&provenance, &rawExtensions); err != nil {
		return m, err
	}
	if pending == nil {
		pending = make(map[string]content.Blob)
	}
	return offloadVersionMetadata(ctx, db, blobs, w.Organization, provenance, rawExtensions, pending)
}

func offloadVersionMetadata(ctx context.Context, db querier, blobs content.Blobs, org string, provenance, extensions []byte, pending map[string]content.Blob) (versionMetadataWrite, error) {
	m := versionMetadataWrite{provenance: versionMetadataField{inline: provenance}, extensions: versionMetadataField{inline: extensions}}
	for _, f := range []*versionMetadataField{&m.provenance, &m.extensions} {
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
			f.inline, f.blob = []byte("{}"), &blob
			continue
		}
		blob, err := storeVersionMetadataBlob(ctx, db, blobs, org, id, sha, raw)
		if err != nil {
			return m, err
		}
		f.inline, f.blob = []byte("{}"), &blob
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
	exists := err == nil
	if errors.Is(err, pgx.ErrNoRows) {
		blob, err = blobs.Put(ctx, org, raw)
		if err != nil {
			return content.Blob{}, fmt.Errorf("write version metadata: %w", err)
		}
	}
	if err != nil {
		return content.Blob{}, err
	}
	if blob.Key == "" || blob.SHA256 != sha || blob.Size != int64(len(raw)) {
		return content.Blob{}, content.ErrArtifactCorrupt
	}
	if exists {
		// Verify the shared bytes before discarding the inline copy.
		if _, err = blobs.Read(ctx, blob); err != nil {
			return content.Blob{}, fmt.Errorf("verify shared version metadata: %w", err)
		}
		blob.Key = "" // the catalog already has this verified object's key
	}
	return blob, nil
}

// The canonical object stores accept up to 2 MiB. Leave larger legacy
// values inline, where PostgreSQL already supports them.
const maxVersionMetadataBlobBytes = 2 << 20
