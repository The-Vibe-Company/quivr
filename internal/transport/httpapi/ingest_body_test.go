package httpapi

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestStreamedBatchPreservesBytesAcrossReads(t *testing.T) {
	// With a seven-byte pattern, both the UTF-8 characters and the text
	// offsets straddle read boundaries. The batch exceeds a single record.
	payload := buildBatchPayload(t, 2, strings.Repeat("é日ab", 125_000))
	req := httptest.NewRequest(http.MethodPost, "/v0/records/batch", io.NopCloser(bytes.NewReader(payload)))
	req.Header.Set("Content-Type", "application/json")
	api := &API{ingestAdmission: NewIngestAdmission(IngestAdmissionConfig{})}
	w := httptest.NewRecorder()
	got, lease, ok := api.acquireIngestPayload(w, req, maxBatchBytes)
	if !ok {
		t.Fatalf("streamed batch rejected with HTTP %d", w.Code)
	}
	defer lease.Release()
	if !bytes.Equal(got, payload) {
		t.Fatalf("streamed batch changed during reading, got %d bytes, want %d unchanged", len(got), len(payload))
	}
}
