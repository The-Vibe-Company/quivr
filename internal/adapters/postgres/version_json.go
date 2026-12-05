package postgres

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

// A NULL descriptor means the inline value remains authoritative. An empty
// descriptor means a pointer exists but its content_blobs row is missing.
const versionProvenanceBlobSQL = `CASE WHEN v.provenance_blob_id IS NOT NULL THEN
 jsonb_build_object('key',pb.object_key,'sha256',pb.sha256,'size',pb.byte_length) END`
const versionExtensionsBlobSQL = `CASE WHEN v.extensions_blob_id IS NOT NULL THEN
 jsonb_build_object('key',xb.object_key,'sha256',xb.sha256,'size',xb.byte_length) END`
const versionExtensionsJoinSQL = ` LEFT JOIN content_blobs xb ON (xb.organization,xb.blob_id)=(v.organization,v.extensions_blob_id)`
const versionJSONJoinsSQL = ` LEFT JOIN content_blobs pb ON (pb.organization,pb.blob_id)=(v.organization,v.provenance_blob_id)` + versionExtensionsJoinSQL
const versionJSONFieldsSQL = `v.provenance,v.extensions,` + versionProvenanceBlobSQL + `,` + versionExtensionsBlobSQL

type versionJSON struct {
	provenance, extensions         []byte
	provenanceBlob, extensionsBlob []byte
}

func (v *versionJSON) targets() []any {
	return []any{&v.provenance, &v.extensions, &v.provenanceBlob, &v.extensionsBlob}
}

func versionJSONBlob(raw []byte) (*content.Blob, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var blob content.Blob
	if err := json.Unmarshal(raw, &blob); err != nil {
		return nil, err
	}
	return &blob, nil
}

func resolveVersionJSON(ctx context.Context, blobs content.Blobs, inline, descriptor []byte) ([]byte, error) {
	blob, err := versionJSONBlob(descriptor)
	if err != nil {
		return nil, err
	}
	if blob == nil {
		return inline, nil
	}
	if blob.Key == "" || blobs == nil {
		return nil, content.ErrArtifactMissing
	}
	return blobs.Read(ctx, *blob)
}

func (v versionJSON) resolve(ctx context.Context, blobs content.Blobs) (provenance, extensions []byte, err error) {
	provenance, err = resolveVersionJSON(ctx, blobs, v.provenance, v.provenanceBlob)
	if err != nil {
		return nil, nil, fmt.Errorf("read version provenance: %w", err)
	}
	extensions, err = resolveVersionJSON(ctx, blobs, v.extensions, v.extensionsBlob)
	if err != nil {
		return nil, nil, fmt.Errorf("read version extensions: %w", err)
	}
	return provenance, extensions, nil
}
