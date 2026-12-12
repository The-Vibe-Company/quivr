package postgres

import (
	"bytes"
	"crypto/sha256"
)

func requestMatches(previous, digest, canonical []byte) bool {
	return requestMatchesDigest(previous, digest, canonical, sha256.Sum256(canonical))
}

func requestMatchesDigest(previous, digest, canonical []byte, sum [32]byte) bool {
	if len(digest) > 0 {
		return bytes.Equal(digest, sum[:])
	}
	return bytes.Equal(previous, canonical)
}

// The full canonical request always supplies the digest. For compact
// storage PostgreSQL removes just these top-level transport fields from
// the worker command, leaving content, source and provenance unchanged.
func (s SubmissionStore) executionOmissions() []string {
	if s.RetainImportAuditDetail {
		return []string{}
	}
	return []string{"idempotency_key", "source_revision", "source_position"}
}

func (s SubmissionStore) receiptRequest(canonical []byte) (request, command []byte) {
	if s.RetainImportAuditDetail {
		return canonical, canonical
	}
	return []byte{}, []byte("{}")
}
