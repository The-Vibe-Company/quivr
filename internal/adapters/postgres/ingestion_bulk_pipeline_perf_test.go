package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

// legacyPublicationVersionInput and legacyPublicationSegmentationInput mirror
// the previous nested JSONB wire payloads for parity testing and paired
// before/after benchmarks.
type legacyPublicationVersionInput struct {
	ID, RecordID, Slot, Digest, Position, Predecessor, TextBlob, ManifestBlob string
	Order                                                                     int64
	Provenance, Extensions                                                    json.RawMessage
	ProvenanceBlob, ExtensionsBlob                                            *string
	HasMedia                                                                  bool
	Parts                                                                     []legacyPublicationPartInput
}

type legacyPublicationPartInput struct {
	Key, Role, Blob string
	Offset, Length  *int64
}

type legacyPublicationSegmentationInput struct {
	ID, VersionID, Recipe, Digest string
	Provenance                    json.RawMessage
	Segments                      []legacyPublicationSegmentInput
}

type legacyPublicationSegmentInput struct {
	ID, PartKey, TextSHA256 string
	Start, End              int
	Derivation              json.RawMessage
}

type legacyPreparedPublications struct {
	blobArgs           []any
	versionInputs      []legacyPublicationVersionInput
	mediaArgsPerDoc    [][]any
	segmentationInputs []legacyPublicationSegmentationInput
}

func legacyPreparePublications(org string, publications []content.PublicationCommit, metadata []versionMetadataWrite) (legacyPreparedPublications, error) {
	n := len(publications)
	versionInputs := make([]legacyPublicationVersionInput, n)
	segmentationInputs := make([]legacyPublicationSegmentationInput, n)
	var blobs []content.Blob
	var mediaArgs [][]any
	blobID := func(b content.Blob) string { return content.StableID("blob", org, b.SHA256) }
	for i, e := range publications {
		w, p, seg := e.Work, e.Publication, e.Segmentation
		if seg.VersionID != w.VersionID {
			return legacyPreparedPublications{}, content.ErrInvalid
		}
		blobs = append(blobs, p.Normalized, p.Manifest)
		blobs = append(blobs, metadata[i].blobs()...)
		parts := make([]legacyPublicationPartInput, len(p.Parts))
		for j, part := range p.Parts {
			blobs = append(blobs, part.Blob)
			parts[j] = legacyPublicationPartInput{Key: part.Key, Role: part.Role, Blob: blobID(part.Blob), Offset: part.Pack.Offset, Length: part.Pack.Length}
		}
		versionInputs[i] = legacyPublicationVersionInput{
			ID: w.VersionID, RecordID: w.RecordID, Slot: w.Slot, Digest: w.Digest, Order: w.Order,
			Position: w.Position, Predecessor: w.PredecessorID, TextBlob: blobID(p.Normalized), ManifestBlob: blobID(p.Manifest),
			Provenance: metadata[i].provenance.inline, Extensions: metadata[i].extensions.inline,
			ProvenanceBlob: metadata[i].provenance.blobID(org), ExtensionsBlob: metadata[i].extensions.blobID(org),
			HasMedia: len(p.BlobParts) > 0, Parts: parts,
		}
		if len(p.BlobParts) != 0 {
			mediaArgs = append(mediaArgs, versionMediaArgs(org, w.VersionID, p))
		}
		batch, err := prepareSegmentInsertBatch(seg.Segments)
		if err != nil {
			return legacyPreparedPublications{}, err
		}
		provenance := seg.Provenance
		if len(provenance) == 0 {
			provenance = json.RawMessage("{}")
		}
		out := legacyPublicationSegmentationInput{
			ID: seg.ID, VersionID: seg.VersionID, Recipe: seg.Recipe,
			Digest: content.SegmentationDigest(seg), Provenance: provenance,
			Segments: make([]legacyPublicationSegmentInput, len(batch.IDs)),
		}
		for j, id := range batch.IDs {
			out.Segments[j] = legacyPublicationSegmentInput{
				ID: id, PartKey: batch.PartKeys[j], TextSHA256: batch.TextSHA256s[j],
				Start: batch.Starts[j], End: batch.Ends[j], Derivation: json.RawMessage(batch.Derivations[j]),
			}
		}
		segmentationInputs[i] = out
	}
	return legacyPreparedPublications{
		blobArgs:           contentBlobInsertArgs(org, blobs),
		versionInputs:      versionInputs,
		mediaArgsPerDoc:    mediaArgs,
		segmentationInputs: segmentationInputs,
	}, nil
}

func makeBulkPublicationFixture(n, segmentsPerDoc int, withMedia bool) ([]content.PublicationCommit, []versionMetadataWrite) {
	pubs := make([]content.PublicationCommit, n)
	meta := make([]versionMetadataWrite, n)
	sharedMetaSHA := content.Hash([]byte(`{"shared":"existing-catalog-provenance"}`))
	sharedMetaBlob := &content.Blob{Key: "", SHA256: sharedMetaSHA, Size: 40} // already cataloged (Key == "")
	newMetaSHA := content.Hash([]byte(`{"fresh":"new-offloaded-extensions"}`))
	newMetaBlob := &content.Blob{Key: "org/sha256/" + newMetaSHA, SHA256: newMetaSHA, Size: 38}
	for i := range n {
		vid := fmt.Sprintf("ver-%03d", i)
		rid := fmt.Sprintf("rec-%03d", i)
		recKey := fmt.Sprintf("key-%03d", i)
		text := fmt.Sprintf("Bulk article %d covering maritime ferries, harbor schedules, and coastal weather.", i)
		textSHA := content.Hash([]byte(text))
		manifestSHA := content.Hash([]byte(fmt.Sprintf(`{"parts":[{"key":"body","i":%d}]}`, i)))
		off := int64(i * 64)
		length := int64(len(text))

		p := content.Publication{
			Normalized: content.Blob{Key: "org/text/" + textSHA, SHA256: textSHA, Size: int64(len(text))},
			Manifest:   content.Blob{Key: "org/manifest/" + manifestSHA, SHA256: manifestSHA, Size: 48},
			Parts: []content.PartBlob{
				{Key: "body", Role: "body", Blob: content.Blob{Key: "org/text/" + textSHA, SHA256: textSHA, Size: int64(len(text))}, Pack: content.PackRange{Offset: &off, Length: &length}},
				{Key: "title", Role: "title", Blob: content.Blob{Key: fmt.Sprintf("org/title/%03d", i%8), SHA256: content.Hash([]byte(fmt.Sprintf("title-%d", i%8))), Size: 16}},
			},
		}
		if withMedia {
			p.BlobParts = []content.BlobPart{
				{Key: "image-0", BlobID: fmt.Sprintf("blob-img-%03d", i), Role: "image", Facts: content.BlobPartFacts{Width: 1920, Height: 1080, ExifOrientation: 1, OrientationNormalized: true}},
				{Key: "thumb-src", BlobID: fmt.Sprintf("blob-vid-%03d", i), Role: "video", ParentKey: "image-0", Facts: content.BlobPartFacts{Width: 1280, Height: 720}},
			}
			p.Derivatives = []content.Derivative{
				{PartKey: "image-0", Kind: content.DerivativeImageRendition, Variant: content.VariantThumbnail, MediaType: "image/webp", Width: 512, Height: 288, Producer: "plugin:media@1", Blob: content.Blob{Key: fmt.Sprintf("org/deriv/t-%03d", i), SHA256: content.Hash([]byte(fmt.Sprintf("t-%d", i))), Size: 12345}},
				{PartKey: "image-0", Kind: content.DerivativeImageRendition, Variant: content.VariantPreview, MediaType: "image/webp", Width: 1024, Height: 576, Producer: "plugin:media@1", Blob: content.Blob{Key: fmt.Sprintf("org/deriv/p-%03d", i), SHA256: content.Hash([]byte(fmt.Sprintf("p-%d", i))), Size: 45678}},
			}
		}

		segs := make([]content.Segment, segmentsPerDoc)
		for j := range segmentsPerDoc {
			segText := fmt.Sprintf("Segment %d of document %d with searchable lexical tokens.", j, i)
			deriv := content.SegmentDerivation{
				Ordinal:          j,
				Modality:         "text",
				ModelInputSHA256: content.Hash([]byte(segText)),
				ModelTokens:      12,
			}
			if withMedia && j == segmentsPerDoc-1 {
				deriv.Modality = "image"
				deriv.Region = &content.ImageRegion{CoordinateSystem: "normalized", X: 0.1, Y: 0.2, Width: 0.5, Height: 0.5, Label: "harbor"}
			}
			segs[j] = content.Segment{
				ID:         fmt.Sprintf("seg-%03d-%02d", i, j),
				PartKey:    "body",
				Start:      j * 16,
				End:        (j + 1) * 16,
				Text:       segText,
				Derivation: deriv,
			}
		}
		var segProv json.RawMessage
		if i%2 == 0 {
			segProv = json.RawMessage(`{"producer":"plugin:core.ingest@1"}`)
		}
		pubs[i] = content.PublicationCommit{
			Work: content.Work{
				Organization: "org-bulk",
				ReceiptID:    fmt.Sprintf("rcpt-%03d", i),
				RecordID:     rid,
				Slot:         "primary",
				Digest:       fmt.Sprintf("dig-%03d", i),
				VersionID:    vid,
				Order:        int64(i + 1),
				Position:     fmt.Sprintf("pos-%03d", i),
				PredecessorID: func() string {
					if i%3 == 0 {
						return ""
					}
					return fmt.Sprintf("prev-%03d", i)
				}(),
				Command: content.Command{
					Key:    recKey,
					Source: content.Source{CorpusID: "corpus-1", Namespace: "articles", RecordKey: recKey},
				},
			},
			Publication: p,
			Segmentation: content.Segmentation{
				ID:         fmt.Sprintf("segmentation-%03d", i),
				VersionID:  vid,
				Recipe:     "plugin:core.ingest@1.0.0",
				Provenance: segProv,
				Segments:   segs,
			},
			Generation: content.Generation{ID: "gen-1", SpaceID: "space-1"},
		}
		switch i % 3 {
		case 0:
			meta[i] = versionMetadataWrite{
				provenance: versionMetadataField{inline: []byte(`{"batch":1}`)},
				extensions: versionMetadataField{inline: []byte(`{"ext":{"v":1}}`)},
			}
		case 1:
			meta[i] = versionMetadataWrite{
				provenance: versionMetadataField{inline: []byte("{}"), blob: sharedMetaBlob},
				extensions: versionMetadataField{inline: []byte("{}"), blob: newMetaBlob},
			}
		case 2:
			// Nil inline fields must serialize as JSON null rather than SQL NULL.
			meta[i] = versionMetadataWrite{}
		}
	}
	return pubs, meta
}

func TestBulkPublicationPreparationParity(t *testing.T) {
	t.Parallel()
	const org = "org-bulk"

	// Verify SQL invariants on the flat UNNEST bulk statements.
	for _, check := range []struct {
		name      string
		sql       string
		fragments []string
	}{
		{
			name: "insertPublicationVersionsSQL",
			sql:  insertPublicationVersionsSQL,
			fragments: []string{
				"FROM unnest($2::text[],$3::text[],$4::text[],$5::text[],$6::bigint[],$7::text[],$8::text[],$9::text[],$10::text[],$11::jsonb[],$12::jsonb[],$13::text[],$14::text[],$15::boolean[])",
				"ORDER BY v.id",
				"ON CONFLICT(organization,id) DO NOTHING RETURNING id",
				"JOIN unnest($16::text[],$17::text[],$18::text[],$19::text[],$20::bigint[],$21::bigint[])",
				"ORDER BY v.id,p.part_key",
			},
		},
		{
			name: "insertPublicationVersionMediaSQL",
			sql:  insertPublicationVersionMediaSQL,
			fragments: []string{
				"INSERT INTO version_blob_parts(",
				"JOIN verified_blobs b ON b.organization=$1 AND b.blob_id=p.blob_id",
				"ORDER BY p.version_id,p.part_key",
				"RETURNING version_id,part_key,media_type",
				"INSERT INTO version_derivatives(",
				"JOIN blob_parts p ON (p.version_id,p.part_key)=(d.version_id,d.part_key)",
				"ORDER BY d.version_id,d.part_key,d.kind,d.variant",
				"UPDATE record_versions v SET has_image_parts=EXISTS (",
				"WHERE v.organization=$1 AND v.id=ANY($2::text[])",
			},
		},
		{
			name: "insertPublicationSegmentationsSQL",
			sql:  insertPublicationSegmentationsSQL,
			fragments: []string{
				"FROM unnest($2::text[],$3::text[],$4::text[],$5::text[],$6::jsonb[],$7::integer[])",
				"FROM unnest($8::text[],$9::text[],$10::text[],$11::text[],$12::integer[],$13::integer[],$14::text[],$15::jsonb[])",
				"WITH ORDINALITY AS s(",
				"bit_or(" + segmentModalityBitSQL + ") AS mask",
				"lead_segment_id,lead_text_sha256,modality_mask)",
				"coalesce(m.mask,0)",
				"ORDER BY h.id",
				"ORDER BY s.id,s.pos",
			},
		},
	} {
		for _, frag := range check.fragments {
			if !strings.Contains(check.sql, frag) {
				t.Errorf("%s missing expected fragment %q", check.name, frag)
			}
		}
	}

	for _, withMedia := range []bool{false, true} {
		t.Run(fmt.Sprintf("withMedia=%v", withMedia), func(t *testing.T) {
			t.Parallel()
			typeMap := pgtype.NewMap()
			pubs, meta := makeBulkPublicationFixture(content.MaxIngestionCommitGroup, 6, withMedia)
			legacy, err := legacyPreparePublications(org, pubs, meta)
			if err != nil {
				t.Fatalf("legacyPreparePublications: %v", err)
			}
			got, err := preparePublicationBatchArgs(org, pubs, meta)
			if err != nil {
				t.Fatalf("preparePublicationBatchArgs: %v", err)
			}

			// 1. Blob UNNEST arrays must match byte-for-byte, including Key=="" filtering.
			if got.blobArgs[0] != legacy.blobArgs[0] ||
				!slices.Equal(got.blobArgs[1].([]string), legacy.blobArgs[1].([]string)) ||
				!slices.Equal(got.blobArgs[2].([]string), legacy.blobArgs[2].([]string)) ||
				!slices.Equal(got.blobArgs[3].([]string), legacy.blobArgs[3].([]string)) ||
				!slices.Equal(got.blobArgs[4].([]int64), legacy.blobArgs[4].([]int64)) {
				t.Fatalf("blob args mismatch:\ngot:  %#v\nwant: %#v", got.blobArgs, legacy.blobArgs)
			}
			for _, key := range got.blobArgs[2].([]string) {
				if key == "" {
					t.Fatal("already-cataloged blob with empty Key leaked into content_blobs insert")
				}
			}

			// 2. Version and part UNNEST arrays must match every field of legacyPublicationVersionInput.
			vIDs := got.versionArgs[1].([]string)
			vRecordIDs := got.versionArgs[2].([]string)
			vSlots := got.versionArgs[3].([]string)
			vDigests := got.versionArgs[4].([]string)
			vOrders := got.versionArgs[5].([]int64)
			vPositions := got.versionArgs[6].([]string)
			vPredecessors := got.versionArgs[7].([]string)
			vTextBlobs := got.versionArgs[8].([]string)
			vManifestBlobs := got.versionArgs[9].([]string)
			vProvenances := got.versionArgs[10].([][]byte)
			vExtensions := got.versionArgs[11].([][]byte)
			vProvBlobs := got.versionArgs[12].([]*string)
			vExtBlobs := got.versionArgs[13].([]*string)
			vHasMedia := got.versionArgs[14].([]bool)
			pVersionIDs := got.versionArgs[15].([]string)
			pKeys := got.versionArgs[16].([]string)
			pRoles := got.versionArgs[17].([]string)
			pBlobs := got.versionArgs[18].([]string)
			pOffsets := got.versionArgs[19].([]*int64)
			pLengths := got.versionArgs[20].([]*int64)

			partIdx := 0
			for i, want := range legacy.versionInputs {
				if vIDs[i] != want.ID || vRecordIDs[i] != want.RecordID || vSlots[i] != want.Slot ||
					vDigests[i] != want.Digest || vOrders[i] != want.Order || vPositions[i] != want.Position ||
					vPredecessors[i] != want.Predecessor || vTextBlobs[i] != want.TextBlob ||
					vManifestBlobs[i] != want.ManifestBlob || vHasMedia[i] != want.HasMedia {
					t.Fatalf("version %d field mismatch", i)
				}
				wantProv := []byte(want.Provenance)
				if len(wantProv) == 0 {
					wantProv = []byte("null")
				}
				wantExt := []byte(want.Extensions)
				if len(wantExt) == 0 {
					wantExt = []byte("null")
				}
				if !bytes.Equal(vProvenances[i], wantProv) || !bytes.Equal(vExtensions[i], wantExt) {
					t.Fatalf("version %d json mismatch: got (%s,%s) want (%s,%s)", i, vProvenances[i], vExtensions[i], wantProv, wantExt)
				}
				if (vProvBlobs[i] == nil) != (want.ProvenanceBlob == nil) || (vProvBlobs[i] != nil && *vProvBlobs[i] != *want.ProvenanceBlob) {
					t.Fatalf("version %d provenance blob mismatch", i)
				}
				if (vExtBlobs[i] == nil) != (want.ExtensionsBlob == nil) || (vExtBlobs[i] != nil && *vExtBlobs[i] != *want.ExtensionsBlob) {
					t.Fatalf("version %d extensions blob mismatch", i)
				}
				for _, wp := range want.Parts {
					if pVersionIDs[partIdx] != want.ID || pKeys[partIdx] != wp.Key || pRoles[partIdx] != wp.Role || pBlobs[partIdx] != wp.Blob ||
						(pOffsets[partIdx] == nil) != (wp.Offset == nil) || (pOffsets[partIdx] != nil && *pOffsets[partIdx] != *wp.Offset) ||
						(pLengths[partIdx] == nil) != (wp.Length == nil) || (pLengths[partIdx] != nil && *pLengths[partIdx] != *wp.Length) {
						t.Fatalf("version %d part %d mismatch", i, partIdx)
					}
					partIdx++
				}
			}
			if partIdx != len(pVersionIDs) {
				t.Fatalf("parts count=%d, want %d", len(pVersionIDs), partIdx)
			}

			// 3. Bulk media UNNEST args must match the flattened per-version media args.
			if got.hasMedia != withMedia {
				t.Fatalf("hasMedia=%v, want %v", got.hasMedia, withMedia)
			}
			if withMedia {
				if len(got.mediaArgs) != 22 {
					t.Fatalf("mediaArgs len=%d, want 22", len(got.mediaArgs))
				}
				mVersions := got.mediaArgs[1].([]string)
				if len(mVersions) != len(legacy.mediaArgsPerDoc) {
					t.Fatalf("media versions=%d, want %d", len(mVersions), len(legacy.mediaArgsPerDoc))
				}
				bpIdx, dIdx := 0, 0
				for i, perDoc := range legacy.mediaArgsPerDoc {
					vid := perDoc[1].(string)
					if mVersions[i] != vid {
						t.Fatalf("media version[%d]=%q, want %q", i, mVersions[i], vid)
					}
					for j, key := range perDoc[2].([]string) {
						if got.mediaArgs[2].([]string)[bpIdx] != vid || got.mediaArgs[3].([]string)[bpIdx] != key ||
							got.mediaArgs[4].([]string)[bpIdx] != perDoc[3].([]string)[j] ||
							got.mediaArgs[5].([]string)[bpIdx] != perDoc[4].([]string)[j] ||
							got.mediaArgs[6].([]string)[bpIdx] != perDoc[5].([]string)[j] ||
							got.mediaArgs[7].([]int32)[bpIdx] != perDoc[6].([]int32)[j] ||
							got.mediaArgs[8].([]int32)[bpIdx] != perDoc[7].([]int32)[j] ||
							got.mediaArgs[9].([]int32)[bpIdx] != perDoc[8].([]int32)[j] ||
							got.mediaArgs[10].([]bool)[bpIdx] != perDoc[9].([]bool)[j] {
							t.Fatalf("blob part mismatch at doc %d part %d", i, j)
						}
						bpIdx++
					}
					for j, key := range perDoc[10].([]string) {
						if got.mediaArgs[11].([]string)[dIdx] != vid || got.mediaArgs[12].([]string)[dIdx] != key ||
							got.mediaArgs[13].([]string)[dIdx] != perDoc[11].([]string)[j] ||
							got.mediaArgs[14].([]string)[dIdx] != perDoc[12].([]string)[j] ||
							got.mediaArgs[15].([]string)[dIdx] != perDoc[13].([]string)[j] ||
							got.mediaArgs[16].([]string)[dIdx] != perDoc[14].([]string)[j] ||
							got.mediaArgs[17].([]int64)[dIdx] != perDoc[15].([]int64)[j] ||
							got.mediaArgs[18].([]string)[dIdx] != perDoc[16].([]string)[j] ||
							got.mediaArgs[19].([]int32)[dIdx] != perDoc[17].([]int32)[j] ||
							got.mediaArgs[20].([]int32)[dIdx] != perDoc[18].([]int32)[j] ||
							got.mediaArgs[21].([]string)[dIdx] != perDoc[19].([]string)[j] {
							t.Fatalf("derivative mismatch at doc %d deriv %d", i, j)
						}
						dIdx++
					}
				}
			}

			// 4. Segmentation and segment UNNEST arrays must match every field byte-for-byte.
			sIDs := got.segmentationArgs[1].([]string)
			sVersionIDs := got.segmentationArgs[2].([]string)
			sRecipes := got.segmentationArgs[3].([]string)
			sDigests := got.segmentationArgs[4].([]string)
			sProvs := got.segmentationArgs[5].([][]byte)
			sCounts := got.segmentationArgs[6].([]int32)
			rIDs := got.segmentationArgs[7].([]string)
			rSegIDs := got.segmentationArgs[8].([]string)
			rVersionIDs := got.segmentationArgs[9].([]string)
			rPartKeys := got.segmentationArgs[10].([]string)
			rStarts := got.segmentationArgs[11].([]int32)
			rEnds := got.segmentationArgs[12].([]int32)
			rHashes := got.segmentationArgs[13].([]string)
			rDerivs := got.segmentationArgs[14].([][]byte)

			rowIdx := 0
			for i, want := range legacy.segmentationInputs {
				if sIDs[i] != want.ID || sVersionIDs[i] != want.VersionID || sRecipes[i] != want.Recipe ||
					sDigests[i] != want.Digest || !bytes.Equal(sProvs[i], want.Provenance) || int(sCounts[i]) != len(want.Segments) {
					t.Fatalf("segmentation header %d mismatch", i)
				}
				for _, ws := range want.Segments {
					if rIDs[rowIdx] != ws.ID || rSegIDs[rowIdx] != want.ID || rVersionIDs[rowIdx] != want.VersionID ||
						rPartKeys[rowIdx] != ws.PartKey || int(rStarts[rowIdx]) != ws.Start || int(rEnds[rowIdx]) != ws.End ||
						rHashes[rowIdx] != ws.TextSHA256 || !bytes.Equal(rDerivs[rowIdx], ws.Derivation) {
						t.Fatalf("segment %d mismatch", rowIdx)
					}
					rowIdx++
				}
			}
			if rowIdx != len(rIDs) {
				t.Fatalf("segment count=%d, want %d", len(rIDs), rowIdx)
			}

			// 5. Verify pgx encodes every jsonb[] parameter cleanly in both binary & text formats.
			for _, arg := range []any{vProvenances, vExtensions, sProvs, rDerivs} {
				for _, format := range []int16{pgx.BinaryFormatCode, pgx.TextFormatCode} {
					plan := typeMap.PlanEncode(pgtype.JSONBArrayOID, format, arg)
					if plan == nil {
						t.Fatalf("pgx returned nil encode plan for %T format=%d", arg, format)
					}
					if _, err := plan.Encode(arg, nil); err != nil {
						t.Fatalf("pgx encode failed for %T format=%d: %v", arg, format, err)
					}
				}
			}
		})
	}

	t.Run("mismatched_version_returns_ErrInvalid", func(t *testing.T) {
		t.Parallel()
		pubs, meta := makeBulkPublicationFixture(2, 1, false)
		pubs[1].Segmentation.VersionID = "other-version"
		if _, err := preparePublicationBatchArgs(org, pubs, meta); !errors.Is(err, content.ErrInvalid) {
			t.Fatalf("err = %v, want content.ErrInvalid", err)
		}
	})
}

// fakePipelineBatchRecord captures one pgx.Batch sent to fakePipelineTx.
type fakePipelineBatchRecord struct {
	sqls   []string
	args   [][]any
	closed bool
}

// fakePipelineTx is a deterministic, single-goroutine pgx.Tx double that
// executes queued pgx.Batch callbacks in exact pgx order and verifies that
// every BatchResults is closed cleanly.
type fakePipelineTx struct {
	pgx.Tx

	batches      []*fakePipelineBatchRecord
	execs        []string
	committed    bool
	rolledBack   bool
	commitErr    error
	queryHandler func(sql string, args []any) (pgx.Rows, error)
}

func (tx *fakePipelineTx) SendBatch(_ context.Context, b *pgx.Batch) pgx.BatchResults {
	rec := &fakePipelineBatchRecord{
		sqls: make([]string, len(b.QueuedQueries)),
		args: make([][]any, len(b.QueuedQueries)),
	}
	for i, q := range b.QueuedQueries {
		rec.sqls[i] = q.SQL
		rec.args[i] = q.Arguments
	}
	tx.batches = append(tx.batches, rec)
	return &fakePipelineBatchResults{tx: tx, batch: b, rec: rec}
}

func (tx *fakePipelineTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	tx.execs = append(tx.execs, sql)
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func (tx *fakePipelineTx) Commit(_ context.Context) error {
	if tx.commitErr != nil {
		return tx.commitErr
	}
	tx.committed = true
	return nil
}

func (tx *fakePipelineTx) Rollback(_ context.Context) error {
	tx.rolledBack = true
	return nil
}

type fakePipelineBatchResults struct {
	tx    *fakePipelineTx
	batch *pgx.Batch
	rec   *fakePipelineBatchRecord
	idx   int
	err   error
}

func (br *fakePipelineBatchResults) Exec() (pgconn.CommandTag, error) {
	if br.err != nil {
		return pgconn.CommandTag{}, br.err
	}
	if br.idx >= len(br.batch.QueuedQueries) {
		return pgconn.CommandTag{}, errors.New("no more batch queries")
	}
	q := br.batch.QueuedQueries[br.idx]
	br.idx++
	if br.tx.queryHandler != nil {
		rows, err := br.tx.queryHandler(q.SQL, q.Arguments)
		if rows != nil {
			rows.Close()
		}
		if err != nil {
			br.err = err
			return pgconn.CommandTag{}, err
		}
	}
	return pgconn.NewCommandTag("OK"), nil
}

func (br *fakePipelineBatchResults) Query() (pgx.Rows, error) {
	if br.err != nil {
		return nil, br.err
	}
	if br.idx >= len(br.batch.QueuedQueries) {
		return nil, errors.New("no more batch queries")
	}
	q := br.batch.QueuedQueries[br.idx]
	br.idx++
	if br.tx.queryHandler == nil {
		return &fakeSliceRows{idx: -1}, nil
	}
	rows, err := br.tx.queryHandler(q.SQL, q.Arguments)
	if err != nil {
		br.err = err
		return nil, err
	}
	return rows, nil
}

func (br *fakePipelineBatchResults) QueryRow() pgx.Row {
	rows, err := br.Query()
	return &fakeRowFromRows{rows: rows, err: err}
}

func (br *fakePipelineBatchResults) Close() error {
	if br.rec.closed {
		return br.err
	}
	for br.err == nil && br.idx < len(br.batch.QueuedQueries) {
		q := br.batch.QueuedQueries[br.idx]
		if q.Fn != nil {
			if err := q.Fn(br); err != nil {
				br.err = err
			}
		} else {
			_, _ = br.Exec()
		}
	}
	br.rec.closed = true
	return br.err
}

type fakeSliceRows struct {
	pgx.Rows
	rows [][]any
	idx  int
	err  error
}

func (r *fakeSliceRows) Next() bool {
	if r.err != nil {
		return false
	}
	r.idx++
	return r.idx < len(r.rows)
}

func (r *fakeSliceRows) Scan(dest ...any) error {
	if r.idx < 0 || r.idx >= len(r.rows) {
		return pgx.ErrNoRows
	}
	row := r.rows[r.idx]
	if len(dest) != len(row) {
		return fmt.Errorf("scan dest len %d != row len %d", len(dest), len(row))
	}
	for i, d := range dest {
		if d == nil {
			continue
		}
		v := row[i]
		switch ptr := d.(type) {
		case *int:
			*ptr = v.(int)
		case *int64:
			*ptr = v.(int64)
		case *bool:
			*ptr = v.(bool)
		case *string:
			*ptr = v.(string)
		case **string:
			if v == nil {
				*ptr = nil
			} else {
				s := v.(string)
				*ptr = &s
			}
		case **bool:
			if v == nil {
				*ptr = nil
			} else {
				b := v.(bool)
				*ptr = &b
			}
		case *[]byte:
			if v == nil {
				*ptr = nil
			} else {
				*ptr = slices.Clone(v.([]byte))
			}
		default:
			return fmt.Errorf("unsupported fake scan dest %T", d)
		}
	}
	return nil
}

func (r *fakeSliceRows) Err() error { return r.err }
func (r *fakeSliceRows) Close()     {}

type fakeRowFromRows struct {
	rows pgx.Rows
	err  error
}

func (r *fakeRowFromRows) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if r.rows == nil || !r.rows.Next() {
		if r.rows != nil {
			if err := r.rows.Err(); err != nil {
				r.rows.Close()
				return err
			}
			r.rows.Close()
		}
		return pgx.ErrNoRows
	}
	err := r.rows.Scan(dest...)
	r.rows.Close()
	return err
}

func makeCompactArtifactsFixture(org string, fileIDs []int64, rowCount int) ([]content.Embedding, map[int64]fakeCompactFile) {
	files := make(map[int64]fakeCompactFile, len(fileIDs))
	artifacts := make([]content.Embedding, 0, len(fileIDs)*2)
	for i, fid := range fileIDs {
		files[fid] = fakeCompactFile{id: fid, orgID: 11, rowCount: rowCount}
		for ord := range 2 {
			segID := fmt.Sprintf("seg-%d-%d", fid, ord)
			inSHA := content.Hash([]byte(segID))
			producer := "plugin:core.ingest@1"
			artifacts = append(artifacts, content.Embedding{
				ID:             content.Hash([]byte(fmt.Sprintf("art-%d-%d", fid, ord))),
				Organization:   org,
				VersionID:      fmt.Sprintf("ver-%03d", i),
				SegmentationID: fmt.Sprintf("segmentation-%03d", i),
				SegmentID:      segID,
				SpaceID:        "space-1",
				Producer:       producer,
				InputSHA:       inSHA,
				DerivationID:   content.StableID("embedding-derivation", org, segID, "space-1", inSHA, producer),
				Ordinal:        ord,
				File:           &content.EmbeddingFile{ID: fid, RowCount: rowCount},
			})
		}
	}
	return artifacts, files
}

func TestStageCompactCoveragePipelineAndErrorPrecedence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const org = "org-compact"
	g := content.Generation{ID: "gen-1", SpaceID: "space-1"}

	newHandler := func(artifacts []content.Embedding, files map[int64]fakeCompactFile, skipOrd int, tamperIdx int) func(string, []any) (pgx.Rows, error) {
		return func(sql string, args []any) (pgx.Rows, error) {
			switch sql {
			case validateCompactCoverageSQL, validateCompactCoverageBatchSQL:
				rows := make([][]any, 0, len(artifacts))
				for i, a := range artifacts {
					ord := i + 1
					if ord == skipOrd {
						continue
					}
					id := a.ID
					if i == tamperIdx {
						id = "tampered-id"
					}
					rows = append(rows, []any{ord, id, a.Producer, a.InputSHA})
				}
				return &fakeSliceRows{rows: rows, idx: -1}, nil
			case lockCompactCoverageSingleSQL:
				fid := args[0].(int64)
				f, ok := files[fid]
				if !ok {
					return &fakeSliceRows{idx: -1}, nil
				}
				return &fakeSliceRows{rows: [][]any{{f.orgID, f.rowCount}}, idx: -1}, nil
			case loadCompactCoverageSingleByFileSQL:
				fid := args[0].(int64)
				f, ok := files[fid]
				if !ok || f.previous == nil {
					return &fakeSliceRows{idx: -1}, nil
				}
				return &fakeSliceRows{rows: [][]any{{f.previous}}, idx: -1}, nil
			case lockCompactCoverageFilesSQL:
				fids := slices.Clone(args[0].([]int64))
				slices.Sort(fids)
				var rows [][]any
				for _, fid := range fids {
					if f, ok := files[fid]; ok {
						rows = append(rows, []any{f.id, f.orgID, f.rowCount})
					}
				}
				return &fakeSliceRows{rows: rows, idx: -1}, nil
			case loadCompactCoverageByFilesSQL:
				fids := args[0].([]int64)
				var rows [][]any
				for _, fid := range fids {
					if f, ok := files[fid]; ok && f.previous != nil {
						rows = append(rows, []any{f.id, f.previous})
					}
				}
				return &fakeSliceRows{rows: rows, idx: -1}, nil
			default:
				return nil, fmt.Errorf("unexpected SQL in compact coverage pipeline: %s", sql)
			}
		}
	}

	t.Run("multi_file_pipelines_3_reads_into_1_batch_and_upserts_only_dirty", func(t *testing.T) {
		t.Parallel()
		// Pass unsorted file IDs to verify ascending FOR UPDATE lock ordering.
		artifacts, files := makeCompactArtifactsFixture(org, []int64{30, 10, 20}, 8)
		files[20] = fakeCompactFile{id: 20, orgID: 11, rowCount: 8, previous: []byte{0x03}} // already covered -> skipped
		tx := &fakePipelineTx{queryHandler: newHandler(artifacts, files, -1, -1)}

		inserted, err := insertCompactCoverageBatch(ctx, tx, org, g, artifacts)
		if err != nil {
			t.Fatalf("insertCompactCoverageBatch: %v", err)
		}
		if inserted != 4 {
			t.Fatalf("inserted=%d, want 4", inserted)
		}
		if len(tx.batches) != 1 || !tx.batches[0].closed {
			t.Fatalf("batches=%d closed=%v, want 1 closed batch", len(tx.batches), len(tx.batches) > 0 && tx.batches[0].closed)
		}
		wantSQLs := []string{validateCompactCoverageBatchSQL, lockCompactCoverageFilesSQL, loadCompactCoverageByFilesSQL}
		if !slices.Equal(tx.batches[0].sqls, wantSQLs) {
			t.Fatalf("batch SQL order = %v, want validate->lock->load", tx.batches[0].sqls)
		}
		if gotLockIDs := tx.batches[0].args[1][0].([]int64); !slices.Equal(gotLockIDs, []int64{10, 20, 30}) {
			t.Fatalf("lock order = %v, want ascending [10 20 30]", gotLockIDs)
		}
		if len(tx.execs) != 1 || tx.execs[0] != upsertCompactCoverageBatchSQL {
			t.Fatalf("execs = %v, want single batch upsert", tx.execs)
		}
	})

	t.Run("single_file_replay_takes_1_exchange_and_skips_upsert", func(t *testing.T) {
		t.Parallel()
		artifacts, files := makeCompactArtifactsFixture(org, []int64{42}, 8)
		files[42] = fakeCompactFile{id: 42, orgID: 11, rowCount: 8, previous: []byte{0x03}}
		seg := content.Segmentation{ID: artifacts[0].SegmentationID, VersionID: artifacts[0].VersionID}
		tx := &fakePipelineTx{queryHandler: newHandler(artifacts, files, -1, -1)}

		inserted, err := insertCompactCoverage(ctx, tx, org, seg, g, artifacts)
		if err != nil || inserted != 0 {
			t.Fatalf("inserted=%d err=%v, want 0 nil", inserted, err)
		}
		if len(tx.batches) != 1 || !tx.batches[0].closed || len(tx.execs) != 0 {
			t.Fatalf("batches=%d execs=%d, want 1 closed batch and 0 execs", len(tx.batches), len(tx.execs))
		}
		wantSQLs := []string{validateCompactCoverageSQL, lockCompactCoverageSingleSQL, loadCompactCoverageSingleByFileSQL}
		if !slices.Equal(tx.batches[0].sqls, wantSQLs) {
			t.Fatalf("single-file batch SQL order mismatch")
		}
	})

	t.Run("error_precedence_and_clean_batch_close", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name      string
			skipOrd   int
			tamperIdx int
			mutate    func(map[int64]fakeCompactFile)
			wantErr   error
		}{
			{name: "missing_artifact_row", skipOrd: 2, tamperIdx: -1, wantErr: pgx.ErrNoRows},
			{name: "tampered_artifact_id", skipOrd: -1, tamperIdx: 1, wantErr: content.ErrConflict},
			{
				name: "missing_file_row", skipOrd: -1, tamperIdx: -1,
				mutate:  func(m map[int64]fakeCompactFile) { delete(m, 20) },
				wantErr: pgx.ErrNoRows,
			},
			{
				name: "row_count_mismatch", skipOrd: -1, tamperIdx: -1,
				mutate:  func(m map[int64]fakeCompactFile) { f := m[20]; f.rowCount = 24; m[20] = f },
				wantErr: content.ErrInvalid,
			},
			{
				name: "previous_bitmap_length_conflict", skipOrd: -1, tamperIdx: -1,
				mutate:  func(m map[int64]fakeCompactFile) { f := m[20]; f.previous = []byte{0x01, 0x02}; m[20] = f },
				wantErr: content.ErrConflict,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				artifacts, files := makeCompactArtifactsFixture(org, []int64{10, 20}, 8)
				if tc.mutate != nil {
					tc.mutate(files)
				}
				tx := &fakePipelineTx{queryHandler: newHandler(artifacts, files, tc.skipOrd, tc.tamperIdx)}
				_, err := insertCompactCoverageBatch(ctx, tx, org, g, artifacts)
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				if len(tx.batches) != 1 || !tx.batches[0].closed {
					t.Fatalf("batch was not cleanly closed on error path: %+v", tx.batches)
				}
				if len(tx.execs) != 0 {
					t.Fatalf("unexpected upsert exec on error path: %v", tx.execs)
				}
			})
		}
	})
}

func TestBulkJournalGroupPipelineExchangesAndSemantics(t *testing.T) {
	t.Parallel()
	const org = "org-bulk"
	routingJSON := []byte(`{"default":"core.ingest"}`)
	spacesJSON := []byte(`[{"id":"space-1","owner_plugin_id":"core.ingest","role":"served"}]`)

	t.Run("64_media_publications_commit_in_4_exchanges_with_1_media_stmt_and_no_modality_rescan", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		pubs, meta := makeBulkPublicationFixture(content.MaxIngestionCommitGroup, 4, true)
		entries := make([]content.IngestionCommit, len(pubs))
		for i, p := range pubs {
			entries[i] = content.IngestionCommit{
				Context: ctx, Kind: content.CommitPublication, Organization: org, RecordID: p.Work.RecordID, Publication: p,
			}
		}

		// Verify lock batch shape with pipelined BEGIN.
		locks := &pgx.Batch{}
		locks.Queue("begin")
		queueJournalGroupLocks(locks, org, entries)
		if locks.QueuedQueries[0].SQL != "begin" || locks.QueuedQueries[1].SQL != lockProjectionRoutingSQL {
			t.Fatalf("locks batch must begin with BEGIN then routing lock")
		}

		tx := &fakePipelineTx{
			queryHandler: func(sql string, args []any) (pgx.Rows, error) {
				switch sql {
				case insertPublicationVersionsSQL:
					return &fakeSliceRows{rows: [][]any{{len(pubs)}}, idx: -1}, nil
				case insertPublicationSegmentationsSQL:
					return &fakeSliceRows{rows: [][]any{{true}}, idx: -1}, nil
				case ingestionPipelineGuardSQL:
					rows := make([][]any, len(entries))
					for i, e := range entries {
						// Alternate routing JSON across half the group to exercise cache hit & miss.
						rt := routingJSON
						if i == len(entries)/2 {
							rt = []byte("null")
						}
						rows[i] = []any{
							i + 1, e.RecordID, "corpus-1", e.Publication.Work.VersionID,
							false, false, false, true, true,
							content.SegmentationDigest(e.Publication.Segmentation), "text/plain",
							rt, "space-1", spacesJSON, false, false,
						}
					}
					return &fakeSliceRows{rows: rows, idx: -1}, nil
				case ingestionPipelineReceiptSQL:
					rows := make([][]any, len(entries))
					for i, e := range entries {
						rows[i] = []any{i + 1, "pending", e.Publication.Work.Digest, true}
					}
					return &fakeSliceRows{rows: rows, idx: -1}, nil
				default:
					return &fakeSliceRows{idx: -1}, nil
				}
			},
		}

		if err := runJournalGroupInTx(ctx, tx, org, nil, meta, entries, func() error { return nil }); err != nil {
			t.Fatalf("runJournalGroupInTx: %v", err)
		}
		if !tx.committed {
			t.Fatal("transaction did not commit")
		}
		// Inside tx: Batch 0 = preparePublications + journalBatch + pipeline READS; Batch 1 = pipeline WRITES.
		// Total PG exchanges including BEGIN+locks (1) and COMMIT (1) = 4 (down from 6).
		if len(tx.batches) != 2 {
			t.Fatalf("tx SendBatch count = %d, want 2 (4 total exchanges with BEGIN+locks and COMMIT)", len(tx.batches))
		}
		for i, b := range tx.batches {
			if !b.closed {
				t.Fatalf("batch %d not closed", i)
			}
		}

		// Verify Batch 0 carries blobs -> versions -> 1 bulk media -> segmentations -> journalBatch -> guards -> receipts.
		readsSQLs := tx.batches[0].sqls
		mediaCount := 0
		for _, s := range readsSQLs {
			if s == insertPublicationVersionMediaSQL {
				mediaCount++
			}
			if s == insertVersionMediaSQL {
				t.Fatal("bulk publication queued per-version insertVersionMediaSQL instead of single bulk insertPublicationVersionMediaSQL")
			}
		}
		if mediaCount != 1 {
			t.Fatalf("bulk media statements = %d, want 1 (down from 64)", mediaCount)
		}
		idxSeg := slices.Index(readsSQLs, insertPublicationSegmentationsSQL)
		idxGuard := slices.Index(readsSQLs, ingestionPipelineGuardSQL)
		if idxSeg < 0 || idxGuard < 0 || idxSeg >= idxGuard {
			t.Fatalf("expected segmentations insert before pipeline guard in combined batch: seg=%d guard=%d", idxSeg, idxGuard)
		}

		// Verify Batch 1 (writes) skips modality_mask rescan, merges segmented_at into record_versions update,
		// and queues projection_purge_candidates AFTER record_versions update.
		writeSQLs := tx.batches[1].sqls
		verUpdateIdx, purgeIdx := -1, -1
		for i, s := range writeSQLs {
			if strings.Contains(s, "UPDATE segmentations s SET modality_mask") {
				t.Fatal("bulk publication unexpectedly re-scanned segments to update segmentations.modality_mask")
			}
			if strings.Contains(s, "UPDATE record_versions v SET") {
				if verUpdateIdx != -1 {
					t.Fatal("bulk publication updated record_versions more than once in pipeline writes")
				}
				verUpdateIdx = i
				if !strings.Contains(s, "segmented_at=") || !strings.Contains(s, "baseline_ready=true") {
					t.Fatalf("merged record_versions update missing segmented_at or baseline_ready: %s", s)
				}
			}
			if strings.Contains(s, "INSERT INTO projection_purge_candidates") {
				purgeIdx = i
			}
		}
		if verUpdateIdx < 0 || purgeIdx < 0 || verUpdateIdx >= purgeIdx {
			t.Fatalf("expected merged record_versions update before projection_purge_candidates: ver=%d purge=%d", verUpdateIdx, purgeIdx)
		}
	})

	t.Run("64_vectors_enrichment_commits_in_5_exchanges_and_skips_upsert_on_replay", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		const n = content.MaxIngestionCommitGroup
		fileIDs := make([]int64, n)
		for i := range n {
			fileIDs[i] = int64(1000 + i)
		}
		allArtifacts, files := makeCompactArtifactsFixture(org, fileIDs, 8)
		g := content.Generation{
			ID:      "gen-1",
			SpaceID: "space-1",
			Spaces:  []content.GenerationSpace{{ID: "space-1", OwnerPluginID: "core.ingest", Role: content.SpaceServed}},
		}
		entries := make([]content.IngestionCommit, n)
		for i := range n {
			a := allArtifacts[i*2 : i*2+2]
			entries[i] = content.IngestionCommit{
				Context:      ctx,
				Kind:         content.CommitVectors,
				Organization: org,
				RecordID:     fmt.Sprintf("rec-%03d", i),
				Segmentation: content.Segmentation{ID: a[0].SegmentationID, VersionID: a[0].VersionID, Recipe: "plugin:core.ingest@1.0.0"},
				Generation:   g,
				Artifacts:    a,
			}
		}

		for _, replay := range []bool{false, true} {
			t.Run(fmt.Sprintf("replay=%v", replay), func(t *testing.T) {
				t.Parallel()
				fCopy := make(map[int64]fakeCompactFile, len(files))
				for k, v := range files {
					if replay {
						v.previous = []byte{0x03}
					}
					fCopy[k] = v
				}
				tx := &fakePipelineTx{
					queryHandler: func(sql string, args []any) (pgx.Rows, error) {
						switch sql {
						case validateCompactCoverageBatchSQL:
							rows := make([][]any, len(allArtifacts))
							for i, a := range allArtifacts {
								rows[i] = []any{i + 1, a.ID, a.Producer, a.InputSHA}
							}
							return &fakeSliceRows{rows: rows, idx: -1}, nil
						case lockCompactCoverageFilesSQL:
							fids := args[0].([]int64)
							rows := make([][]any, 0, len(fids))
							for _, fid := range fids {
								f := fCopy[fid]
								rows = append(rows, []any{f.id, f.orgID, f.rowCount})
							}
							return &fakeSliceRows{rows: rows, idx: -1}, nil
						case loadCompactCoverageByFilesSQL:
							fids := args[0].([]int64)
							var rows [][]any
							for _, fid := range fids {
								if f := fCopy[fid]; f.previous != nil {
									rows = append(rows, []any{f.id, f.previous})
								}
							}
							return &fakeSliceRows{rows: rows, idx: -1}, nil
						case ingestionPipelineGuardSQL:
							rows := make([][]any, len(entries))
							for i, e := range entries {
								rows[i] = []any{
									i + 1, e.RecordID, "corpus-1", e.Segmentation.VersionID,
									false, false, true, true, true,
									content.SegmentationDigest(e.Segmentation), "text/plain",
									[]byte(nil), "space-1", spacesJSON, replay, false,
								}
							}
							return &fakeSliceRows{rows: rows, idx: -1}, nil
						default:
							return &fakeSliceRows{idx: -1}, nil
						}
					},
				}
				if err := runJournalGroupInTx(ctx, tx, org, nil, nil, entries, func() error { return nil }); err != nil {
					t.Fatalf("runJournalGroupInTx: %v", err)
				}
				if !tx.committed {
					t.Fatal("transaction did not commit")
				}
				// Inside tx: Batch 0 = validate+lock+load; Batch 1 = [upsert +] journalBatch + pipeline READS; Batch 2 = pipeline WRITES.
				// Total exchanges including BEGIN+locks (1) and COMMIT (1) = 5 (down from 9).
				if len(tx.batches) != 3 {
					t.Fatalf("tx SendBatch count = %d, want 3 (5 total exchanges with BEGIN+locks and COMMIT)", len(tx.batches))
				}
				hasUpsert := slices.Contains(tx.batches[1].sqls, upsertCompactCoverageBatchSQL)
				if hasUpsert == replay {
					t.Fatalf("hasUpsert=%v for replay=%v", hasUpsert, replay)
				}
			})
		}
	})

	t.Run("collision_in_combined_batch_aborts_before_commit_with_ErrGenerationChanged", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		pubs, meta := makeBulkPublicationFixture(4, 2, false)
		entries := make([]content.IngestionCommit, len(pubs))
		for i, p := range pubs {
			entries[i] = content.IngestionCommit{
				Context: ctx, Kind: content.CommitPublication, Organization: org, RecordID: p.Work.RecordID, Publication: p,
			}
		}
		tx := &fakePipelineTx{
			queryHandler: func(sql string, _ []any) (pgx.Rows, error) {
				switch sql {
				case insertPublicationVersionsSQL:
					return &fakeSliceRows{rows: [][]any{{len(pubs)}}, idx: -1}, nil
				case insertPublicationSegmentationsSQL:
					return &fakeSliceRows{rows: [][]any{{false}}, idx: -1}, nil
				default:
					return &fakeSliceRows{idx: -1}, nil
				}
			},
		}
		err := runJournalGroupInTx(ctx, tx, org, nil, meta, entries, func() error { return nil })
		if !errors.Is(err, ErrGenerationChanged) {
			t.Fatalf("err = %v, want ErrGenerationChanged", err)
		}
		if tx.committed || len(tx.batches) != 1 || !tx.batches[0].closed {
			t.Fatalf("unexpected commit or unclosed batch on collision: committed=%v batches=%d", tx.committed, len(tx.batches))
		}
	})

	t.Run("member_cancellation_before_commit_aborts_cleanly", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		pubs, meta := makeBulkPublicationFixture(2, 1, false)
		entries := make([]content.IngestionCommit, len(pubs))
		for i, p := range pubs {
			entries[i] = content.IngestionCommit{
				Context: ctx, Kind: content.CommitPublication, Organization: org, RecordID: p.Work.RecordID, Publication: p,
			}
		}
		calls := 0
		memberErr := func() error {
			calls++
			if calls == 2 {
				return context.Canceled
			}
			return nil
		}
		tx := &fakePipelineTx{
			queryHandler: func(sql string, _ []any) (pgx.Rows, error) {
				switch sql {
				case insertPublicationVersionsSQL:
					return &fakeSliceRows{rows: [][]any{{len(pubs)}}, idx: -1}, nil
				case insertPublicationSegmentationsSQL:
					return &fakeSliceRows{rows: [][]any{{true}}, idx: -1}, nil
				case ingestionPipelineGuardSQL:
					rows := make([][]any, len(entries))
					for i, e := range entries {
						rows[i] = []any{
							i + 1, e.RecordID, "corpus-1", e.Publication.Work.VersionID,
							false, false, false, true, true,
							content.SegmentationDigest(e.Publication.Segmentation), "text/plain",
							[]byte(nil), "space-1", spacesJSON, false, false,
						}
					}
					return &fakeSliceRows{rows: rows, idx: -1}, nil
				case ingestionPipelineReceiptSQL:
					rows := make([][]any, len(entries))
					for i, e := range entries {
						rows[i] = []any{i + 1, "pending", e.Publication.Work.Digest, true}
					}
					return &fakeSliceRows{rows: rows, idx: -1}, nil
				default:
					return &fakeSliceRows{idx: -1}, nil
				}
			},
		}
		err := runJournalGroupInTx(ctx, tx, org, nil, meta, entries, memberErr)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if tx.committed {
			t.Fatal("cancelled member must never commit")
		}
	})

	t.Run("single_member_unsummarized_publication_still_updates_modality_mask", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		pubs, _ := makeBulkPublicationFixture(1, 2, false)
		entry := content.IngestionCommit{
			Context: ctx, Kind: content.CommitPublication, Organization: org, RecordID: pubs[0].Work.RecordID, Publication: pubs[0],
		}
		group := &journalGroup{
			organization:       org,
			records:            map[string]bool{},
			entries:            []content.IngestionCommit{entry},
			preparedVectors:    map[string]bool{},
			segmented:          map[string]bool{pubs[0].Work.VersionID: true},
			modalitySummarized: map[string]bool{},
		}
		tx := &fakePipelineTx{
			queryHandler: func(sql string, _ []any) (pgx.Rows, error) {
				switch sql {
				case ingestionPipelineGuardSQL:
					return &fakeSliceRows{rows: [][]any{{
						1, entry.RecordID, "corpus-1", pubs[0].Work.VersionID,
						false, false, false, true, true,
						content.SegmentationDigest(pubs[0].Segmentation), "text/plain",
						[]byte(nil), "space-1", spacesJSON, false, false,
					}}, idx: -1}, nil
				case ingestionPipelineReceiptSQL:
					return &fakeSliceRows{rows: [][]any{{1, "pending", pubs[0].Work.Digest, true}}, idx: -1}, nil
				default:
					return &fakeSliceRows{idx: -1}, nil
				}
			},
		}
		ok, err := group.pipeline(ctx, tx, nil, nil)
		if err != nil || !ok {
			t.Fatalf("pipeline: ok=%v err=%v", ok, err)
		}
		foundModalityUpdate := false
		for _, s := range tx.batches[1].sqls {
			if strings.Contains(s, "UPDATE segmentations s SET modality_mask") {
				foundModalityUpdate = true
			}
		}
		if !foundModalityUpdate {
			t.Fatal("unsummarized single-member publication skipped segmentations.modality_mask update")
		}
	})

	t.Run("concurrent_race_stress", func(t *testing.T) {
		t.Parallel()
		pubs, meta := makeBulkPublicationFixture(16, 4, true)
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				for range 10 {
					prepared, err := preparePublicationBatchArgs(org, pubs, meta)
					if err != nil || len(prepared.versionIDs) != len(pubs) || !prepared.hasMedia {
						t.Errorf("concurrent preparePublicationBatchArgs failed: %v", err)
						return
					}
				}
			})
		}
		wg.Wait()
	})
}

// BenchmarkBulkPublicationPreparation pairs the legacy nested-JSONB + duplicate
// digest/blob-ID preparation against the flat typed UNNEST preparation (including
// real pgx binary wire encoding of all JSONB parameters).
func BenchmarkBulkPublicationPreparation(b *testing.B) {
	const org = "org-bulk"
	typeMap := pgtype.NewMap()
	for _, tc := range []struct {
		name           string
		docs           int
		segmentsPerDoc int
		withMedia      bool
	}{
		{name: "64_text_articles_8seg", docs: content.MaxIngestionCommitGroup, segmentsPerDoc: 8, withMedia: false},
		{name: "64_media_images_4seg", docs: content.MaxIngestionCommitGroup, segmentsPerDoc: 4, withMedia: true},
	} {
		pubs, meta := makeBulkPublicationFixture(tc.docs, tc.segmentsPerDoc, tc.withMedia)
		b.Run(tc.name+"/legacy_jsonb", func(b *testing.B) {
			b.ReportAllocs()
			var sink int
			var mediaStmts int
			for b.Loop() {
				res, err := legacyPreparePublications(org, pubs, meta)
				if err != nil {
					b.Fatal(err)
				}
				mediaStmts = len(res.mediaArgsPerDoc)
				// Include the real pgx jsonb[] wire encoding of nested structs and the
				// second SegmentationDigest pass previously run by pipeline().
				vPlan := typeMap.PlanEncode(pgtype.JSONBArrayOID, pgx.BinaryFormatCode, res.versionInputs)
				vb, err := vPlan.Encode(res.versionInputs, nil)
				if err != nil {
					b.Fatal(err)
				}
				sPlan := typeMap.PlanEncode(pgtype.JSONBArrayOID, pgx.BinaryFormatCode, res.segmentationInputs)
				sb, err := sPlan.Encode(res.segmentationInputs, nil)
				if err != nil {
					b.Fatal(err)
				}
				sink += len(vb) + len(sb)
				for _, p := range pubs {
					sink += len(content.SegmentationDigest(p.Segmentation))
				}
			}
			b.ReportMetric(float64(mediaStmts), "media-stmts/batch")
			if sink == 0 {
				b.Fatal("unexpected zero work")
			}
		})
		b.Run(tc.name+"/flat_unnest", func(b *testing.B) {
			b.ReportAllocs()
			var sink int
			var mediaStmts int
			for b.Loop() {
				res, err := preparePublicationBatchArgs(org, pubs, meta)
				if err != nil {
					b.Fatal(err)
				}
				if res.hasMedia {
					mediaStmts = 1
				}
				for _, arg := range []any{res.versionArgs[10], res.versionArgs[11], res.segmentationArgs[5], res.segmentationArgs[14]} {
					plan := typeMap.PlanEncode(pgtype.JSONBArrayOID, pgx.BinaryFormatCode, arg)
					buf, err := plan.Encode(arg, nil)
					if err != nil {
						b.Fatal(err)
					}
					sink += len(buf)
				}
				// Pipeline reuses cached res.digests with zero re-hashing.
				for _, d := range res.digests {
					sink += len(d)
				}
			}
			b.ReportMetric(float64(mediaStmts), "media-stmts/batch")
			if sink == 0 {
				b.Fatal("unexpected zero work")
			}
		})
	}
}
