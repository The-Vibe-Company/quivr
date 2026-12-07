package postgres

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestCommitIngestionOffloadedMetadataIsolatesFailures(t *testing.T) {
	ctx := t.Context()
	pool := queueWorkPool(t, ctx)
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	const org = "metadata-group"
	seedQueueCorpus(t, ctx, pool, org)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO version_metadata_compaction(enabled) VALUES(true);
INSERT INTO projection_generations(id,collection,profile_version,active)
VALUES('fixture-generation','fixture','1',true)`)
	generation, err := (ProjectionStore{Pool: pool}).Generation(ctx, org, "corpus")
	if err != nil {
		t.Fatal(err)
	}
	blobs, objects := newVersionObjectStore(t)
	store := MaterializationStore{Pool: pool, Blobs: blobs}

	rawObject := func(v any) []byte {
		t.Helper()
		input, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		var canonical []byte
		if err := pool.QueryRow(ctx, `SELECT $1::jsonb::text`, string(input)).Scan(&canonical); err != nil {
			t.Fatal(err)
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, canonical); err != nil {
			t.Fatal(err)
		}
		return compact.Bytes()
	}
	good := map[string]any{"long_name": strings.Repeat("imported report ", 24), "z": json.RawMessage(`{"wide":9.321e2,"a":1,"a":"\u2603"}`)}
	corrupt := map[string]any{"source": strings.Repeat("damaged report ", 24)}
	ext := content.Extensions{"example.editorial": {
		SchemaVersion: "1", Data: map[string]any{"notes": strings.Repeat("weather report ", 24)},
	}}
	goodRaw, corruptRaw, extRaw := rawObject(good), rawObject(corrupt), rawObject(ext)
	put := func(org string, raw []byte) content.Blob {
		t.Helper()
		blob, err := blobs.Put(ctx, org, raw)
		if err != nil {
			t.Fatal(err)
		}
		return blob
	}
	goodBlob, corruptBlob := put(org, goodRaw), put(org, corruptRaw)
	goodID := content.StableID("blob", org, goodBlob.SHA256)
	corruptID := content.StableID("blob", org, corruptBlob.SHA256)
	extID := content.StableID("blob", org, content.Hash(extRaw))
	for id, blob := range map[string]content.Blob{goodID: goodBlob, corruptID: corruptBlob} {
		exec(`INSERT INTO content_blobs VALUES($1,$2,$3,$4,$5)`, org, id, blob.Key, blob.SHA256, blob.Size)
	}
	// The catalog declares the original size and checksum. Only a verified
	// GET detects the same-length corruption.
	objects.mu.Lock()
	objects.data["/versions/"+corruptBlob.Key] = bytes.Repeat([]byte("!"), len(corruptRaw))
	objects.mu.Unlock()

	// Even a matching catalog ID in another Organization must not be used.
	foreign := put("other-organization", extRaw)
	exec(`INSERT INTO content_blobs VALUES($1,$2,$3,$4,$5)`, "other-organization", extID, foreign.Key, foreign.SHA256, foreign.Size)

	entries := make([]content.IngestionCommit, 6)
	for i := range entries {
		key := fmt.Sprintf("record-%d", i)
		entries[i] = offloadedCommitEntry(t, ctx, pool, org, content.Command{
			Key: key, Source: content.Source{CorpusID: "corpus", Namespace: "articles", RecordKey: key},
			Content: content.Text{Kind: "text", Text: "A ferry crosses the harbor."},
		}, generation)
		entries[i].Publication.Work.Command.Provenance = good
		entries[i].Publication.Work.Command.Extensions = ext
	}
	entries[1].Publication.Work.Command.Provenance = map[string]any{"z": json.RawMessage(`{"a":"☃","wide":932.1}`), "long_name": good["long_name"]}
	entries[2].Kind = content.CommitMaterialization
	entries[3].Publication.Work.Command.Provenance = map[string]any{"outside_numeric_range": json.Number("1e999999")}
	entries[4].Publication.Work.Command.Provenance = corrupt
	entries[5].Publication.Work.Command.Provenance = corrupt
	outcomes := store.CommitIngestion(ctx, entries)
	if len(outcomes) != len(entries) {
		t.Fatalf("got %d outcomes for %d entries", len(outcomes), len(entries))
	}
	var pgErr *pgconn.PgError
	if !errors.As(outcomes[3], &pgErr) || pgErr.Code != "22003" {
		t.Fatalf("out-of-range JSONB number: %v", outcomes[3])
	}
	for i := 4; i < len(entries); i++ {
		if !errors.Is(outcomes[i], content.ErrArtifactCorrupt) {
			t.Fatalf("corrupt blob dependent %d: %v", i, outcomes[i])
		}
	}
	if gets := objects.gets.Load(); gets != 2 {
		t.Fatalf("expected one GET per existing object (healthy and corrupt), got %d", gets)
	}

	for i, entry := range entries {
		w := entry.Publication.Work
		r, err := (ReceiptStore{Pool: pool}).Receipt(ctx, org, w.ReceiptID)
		if err != nil {
			t.Fatal(err)
		}
		if i >= 3 {
			var exists bool
			err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM record_versions WHERE organization=$1 AND id=$2)`,
				org, w.VersionID).Scan(&exists)
			if err != nil || exists || r.State != "pending" {
				t.Fatalf("member %d left publication state: Version exists %t, receipt %s, error %v", i, exists, r.State, err)
			}
			continue
		}
		if outcomes[i] != nil || r.State != "resolved" {
			t.Fatalf("healthy member %d: %s, %v", i, r.State, outcomes[i])
		}
		var pID, eID, objectKey string
		err = pool.QueryRow(ctx, `SELECT v.provenance_blob_id,v.extensions_blob_id,b.object_key
FROM record_versions v JOIN content_blobs b ON (b.organization,b.blob_id)=(v.organization,v.extensions_blob_id)
WHERE v.organization=$1 AND v.id=$2`, org, w.VersionID).Scan(&pID, &eID, &objectKey)
		extKey := content.Hash([]byte(org)) + "/sha256/" + content.Hash(extRaw)
		if err != nil || pID != goodID || eID != extID || objectKey != extKey {
			t.Fatalf("member %d catalog references: provenance %s, extensions %s, key %s, error %v", i, pID, eID, objectKey, err)
		}
	}
}
