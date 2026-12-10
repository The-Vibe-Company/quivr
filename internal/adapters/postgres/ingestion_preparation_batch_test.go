package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/jackc/pgx/v5"
)

func TestPreparePublicationBatchArgsEdgeCases(t *testing.T) {
	t.Parallel()
	const org = "org-unit"

	sharedSHA := content.Hash([]byte("shared-body"))
	catalogedMetaSHA := content.Hash([]byte(`{"existing":true}`))
	freshMetaSHA := content.Hash([]byte(`{"fresh":true}`))
	manifest1SHA := content.Hash([]byte(`{"m":1}`))
	manifest2SHA := content.Hash([]byte(`{"m":2}`))

	pubs := []content.PublicationCommit{
		{
			Work: content.Work{
				Organization: org, ReceiptID: "rcpt-1", RecordID: "rec-1", Slot: "primary",
				Digest: "d1", VersionID: "ver-1", Order: 1, Position: "p1",
			},
			Publication: content.Publication{
				Normalized: content.Blob{Key: "first/key", SHA256: sharedSHA, Size: 11},
				Manifest:   content.Blob{Key: "m/1", SHA256: manifest1SHA, Size: 7},
				BlobParts: []content.BlobPart{
					{Key: "img", BlobID: "blob-1", Role: "image", Facts: content.BlobPartFacts{Width: 640, Height: 480}},
				},
				Derivatives: []content.Derivative{
					{PartKey: "img", Kind: content.DerivativeImageRendition, Variant: content.VariantThumbnail, MediaType: "image/webp", Width: 320, Height: 240, Producer: "plugin:img@1", Blob: content.Blob{Key: "d/1", SHA256: content.Hash([]byte("thumb")), Size: 99}},
				},
			},
			Segmentation: content.Segmentation{
				ID: "seg-1", VersionID: "ver-1", Recipe: "plugin:core.ingest@1",
				Segments: []content.Segment{{ID: "s1", PartKey: "body", Start: 0, End: 11, Text: "shared-body"}},
			},
		},
		{
			Work: content.Work{
				Organization: org, ReceiptID: "rcpt-2", RecordID: "rec-2", Slot: "primary",
				Digest: "d2", VersionID: "ver-2", Order: 2, Position: "p2",
			},
			Publication: content.Publication{
				// Duplicate SHA with a different key must retain the first supplied key.
				Normalized: content.Blob{Key: "second/key", SHA256: sharedSHA, Size: 11},
				Manifest:   content.Blob{Key: "m/2", SHA256: manifest2SHA, Size: 7},
			},
			Segmentation: content.Segmentation{
				ID: "seg-2", VersionID: "ver-2", Recipe: "plugin:core.ingest@1",
				Provenance: json.RawMessage(`{"p":2}`),
				Segments:   []content.Segment{{ID: "s2", PartKey: "body", Start: 0, End: 5, Text: "hello"}},
			},
		},
	}
	meta := []versionMetadataWrite{
		{
			// Already-cataloged blob (Key == "") must not be inserted into content_blobs,
			// while fresh blob (Key != "") must be inserted; both must populate blob IDs.
			provenance: versionMetadataField{inline: []byte("{}"), blob: &content.Blob{Key: "", SHA256: catalogedMetaSHA, Size: 17}},
			extensions: versionMetadataField{inline: []byte("{}"), blob: &content.Blob{Key: "meta/fresh", SHA256: freshMetaSHA, Size: 14}},
		},
		// Nil inline fields must default to JSON "null" rather than SQL NULL.
		{},
	}

	got, err := preparePublicationBatchArgs(org, pubs, meta)
	if err != nil {
		t.Fatalf("preparePublicationBatchArgs: %v", err)
	}

	blobKeys := got.blobArgs[2].([]string)
	blobHashes := got.blobArgs[3].([]string)
	if slices.Contains(blobKeys, "") {
		t.Fatalf("already-cataloged empty-Key metadata blob leaked into content_blobs: %v", blobKeys)
	}
	wantKeys := []string{"first/key", "m/1", "meta/fresh", "m/2"}
	if !slices.Equal(blobKeys, wantKeys) {
		t.Fatalf("blobKeys = %v, want %v", blobKeys, wantKeys)
	}
	if len(blobHashes) != len(wantKeys) {
		t.Fatalf("blobHashes len = %d, want %d", len(blobHashes), len(wantKeys))
	}

	provBlobs := got.versionArgs[12].([]*string)
	extBlobs := got.versionArgs[13].([]*string)
	if provBlobs[0] == nil || *provBlobs[0] != content.StableID("blob", org, catalogedMetaSHA) {
		t.Fatalf("provenance_blob_id[0] = %v, want stable ID for cataloged blob", provBlobs[0])
	}
	if extBlobs[0] == nil || *extBlobs[0] != content.StableID("blob", org, freshMetaSHA) {
		t.Fatalf("extensions_blob_id[0] = %v, want stable ID for fresh blob", extBlobs[0])
	}

	provenances := got.versionArgs[10].([][]byte)
	extensions := got.versionArgs[11].([][]byte)
	if !bytes.Equal(provenances[1], []byte("null")) || !bytes.Equal(extensions[1], []byte("null")) {
		t.Fatalf("nil metadata defaulted to (%q, %q), want (\"null\", \"null\")", provenances[1], extensions[1])
	}

	segProvs := got.segmentationArgs[5].([][]byte)
	if !bytes.Equal(segProvs[0], []byte("{}")) || !bytes.Equal(segProvs[1], []byte(`{"p":2}`)) {
		t.Fatalf("segProvenances = (%q, %q)", segProvs[0], segProvs[1])
	}
	segHashes := got.segmentationArgs[13].([]string)
	if segHashes[0] != content.Hash([]byte("shared-body")) || segHashes[1] != content.Hash([]byte("hello")) {
		t.Fatalf("segment text hashes mismatch: %v", segHashes)
	}
	if !got.hasMedia || len(got.mediaArgs) != 22 || !slices.Equal(got.mediaArgs[1].([]string), []string{"ver-1"}) {
		t.Fatalf("unexpected bulk media args: hasMedia=%v len=%d", got.hasMedia, len(got.mediaArgs))
	}

	// Mismatched Segmentation.VersionID must fail with content.ErrInvalid.
	pubs[1].Segmentation.VersionID = "wrong-version"
	if _, err := preparePublicationBatchArgs(org, pubs, meta); !errors.Is(err, content.ErrInvalid) {
		t.Fatalf("version mismatch err = %v, want content.ErrInvalid", err)
	}
}

func TestPipelinedPoolTxClosedGuards(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ptx := &pipelinedPoolTx{closed: true}
	sp := &pipelinedSavepointTx{parent: ptx, name: "_quivr_sp_1"}

	for name, tx := range map[string]pgx.Tx{"poolTx": ptx, "savepointTx": sp} {
		if _, err := tx.Begin(ctx); !errors.Is(err, pgx.ErrTxClosed) {
			t.Errorf("%s.Begin = %v, want ErrTxClosed", name, err)
		}
		if err := tx.Commit(ctx); !errors.Is(err, pgx.ErrTxClosed) {
			t.Errorf("%s.Commit = %v, want ErrTxClosed", name, err)
		}
		if err := tx.Rollback(ctx); !errors.Is(err, pgx.ErrTxClosed) {
			t.Errorf("%s.Rollback = %v, want ErrTxClosed", name, err)
		}
		if _, err := tx.Exec(ctx, "SELECT 1"); !errors.Is(err, pgx.ErrTxClosed) {
			t.Errorf("%s.Exec = %v, want ErrTxClosed", name, err)
		}
		if _, err := tx.Query(ctx, "SELECT 1"); !errors.Is(err, pgx.ErrTxClosed) {
			t.Errorf("%s.Query = %v, want ErrTxClosed", name, err)
		}
		if err := tx.QueryRow(ctx, "SELECT 1").Scan(); !errors.Is(err, pgx.ErrTxClosed) {
			t.Errorf("%s.QueryRow.Scan = %v, want ErrTxClosed", name, err)
		}
		if err := tx.SendBatch(ctx, &pgx.Batch{}).Close(); !errors.Is(err, pgx.ErrTxClosed) {
			t.Errorf("%s.SendBatch.Close = %v, want ErrTxClosed", name, err)
		}
		if _, err := tx.CopyFrom(ctx, pgx.Identifier{"t"}, nil, nil); !errors.Is(err, pgx.ErrTxClosed) {
			t.Errorf("%s.CopyFrom = %v, want ErrTxClosed", name, err)
		}
		if _, err := tx.Prepare(ctx, "p", "SELECT 1"); !errors.Is(err, pgx.ErrTxClosed) {
			t.Errorf("%s.Prepare = %v, want ErrTxClosed", name, err)
		}
	}
}
