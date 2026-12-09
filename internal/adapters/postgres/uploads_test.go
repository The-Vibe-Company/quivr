package postgres_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/uploads"
)

func TestUploadSessionsReconcileAndScope(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool := adapterPool(t, ctx)
	store := contentStores(pool)
	org := "adapter-uploads"
	digest := strings.Repeat("a", 64)
	req := uploads.Request{Key: "request-key", SizeBytes: 12, SHA256: digest, MediaType: "text/plain"}

	meta, fresh, err := store.Create(ctx, org, "upload_1", req, "adapter-uploads/object", time.Now().Add(time.Minute))
	if err != nil || !fresh {
		t.Fatal(err, fresh)
	}
	replay, fresh, err := store.Create(ctx, org, "upload_1", req, "adapter-uploads/object", time.Now().Add(time.Minute))
	if err != nil || fresh || replay.ID != meta.ID {
		t.Fatal("replay did not converge", replay, fresh, err)
	}
	changed := req
	changed.SHA256 = strings.Repeat("b", 64)
	if _, _, err = store.Create(ctx, org, "upload_1", changed, "adapter-uploads/object", time.Now().Add(time.Minute)); !errors.Is(err, uploads.ErrConflict) {
		t.Fatal("conflicting expectation was accepted", err)
	}
	if settled, err := store.SaveVerified(ctx, org, meta.ID, "blob_1"); err != nil || settled.State != "verified" || settled.BlobID != "blob_1" {
		t.Fatal("verification did not settle the session", settled, err)
	}
	// A late rollback from another Confirm cannot leave a terminal state.
	if _, err = store.SetState(ctx, org, meta.ID, "awaiting_upload", "verification_unavailable"); err != nil {
		t.Fatal(err)
	}
	if settled, err := store.Get(ctx, org, meta.ID); err != nil || settled.State != "verified" || settled.BlobID != "blob_1" {
		t.Fatal("verified session regressed", settled, err)
	}
	blob, err := store.Blob(ctx, org, "blob_1")
	if err != nil || blob.SHA256 != digest || blob.SizeBytes != 12 {
		t.Fatal(blob, err)
	}
	req.Key = "same-content"
	duplicate, _, err := store.Create(ctx, org, "upload_2", req, "adapter-uploads/duplicate", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if settled, err := store.SaveVerified(ctx, org, duplicate.ID, "blob_1"); err != nil || settled.State != "verified" || settled.BlobID != "blob_1" {
		t.Fatal("duplicate upload did not converge", settled, err)
	}
	if existing, err := store.Blob(ctx, org, "blob_1"); err != nil || existing.ObjectKey != blob.ObjectKey {
		t.Fatal("duplicate upload replaced the published object", existing, err)
	}

	t.Run("direct publication converges with signed uploads", func(t *testing.T) {
		direct := content.VerifiedBlob{ID: "blob_1", MediaType: "text/plain",
			Blob: content.Blob{Key: "adapter-uploads/direct", SHA256: digest, Size: 12}}
		if key, err := store.UploadStore.RegisterVerified(ctx, org, direct); err != nil || key != blob.ObjectKey {
			t.Fatalf("returned winning object key %q: %v", key, err)
		}
		if existing, err := store.VerifiedBlob(ctx, org, direct.ID); err != nil || existing.Blob.Key != blob.ObjectKey {
			t.Fatalf("direct publication replaced the signed object: %+v %v", existing, err)
		}
		direct.Blob.Size++
		if _, err := store.UploadStore.RegisterVerified(ctx, org, direct); !errors.Is(err, uploads.ErrConflict) {
			t.Fatalf("conflicting direct publication: %v", err)
		}
		direct.ID = "blob_direct"
		if key, err := store.UploadStore.RegisterVerified(ctx, org, direct); err != nil || key != direct.Blob.Key {
			t.Fatalf("returned published object key %q: %v", key, err)
		}
		if existing, err := store.VerifiedBlob(ctx, org, direct.ID); err != nil || existing != direct {
			t.Fatalf("direct object was not resolvable: %+v %v", existing, err)
		}
		if _, err := store.VerifiedBlob(ctx, "other-org", direct.ID); !errors.Is(err, content.ErrUnverifiedBlob) {
			t.Fatalf("direct object crossed Organization: %v", err)
		}

		ids := []string{direct.ID, "blob_1", direct.ID, "missing"}
		batch, err := store.VerifiedBlobs(ctx, org, ids)
		original, ok := batch["blob_1"]
		if err != nil || len(batch) != 2 || batch[direct.ID] != direct || !ok ||
			original.Blob != (content.Blob{Key: blob.ObjectKey, SHA256: digest, Size: 12}) || original.ID != "blob_1" || original.MediaType != "text/plain" {
			t.Fatalf("batch did not resolve exactly the published Blobs: %+v %v", batch, err)
		}
		batch, err = store.VerifiedBlobs(ctx, "other-org", ids)
		if err != nil || len(batch) != 0 {
			t.Fatalf("batch crossed Organization: %+v %v", batch, err)
		}
	})

	req.Key = "conflicting-identity"
	req.SizeBytes++
	conflict, _, err := store.Create(ctx, org, "upload_3", req, "adapter-uploads/conflict", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SaveVerified(ctx, org, conflict.ID, "blob_1"); !errors.Is(err, uploads.ErrConflict) {
		t.Fatal("conflicting Blob identity was accepted", err)
	}
	if pending, err := store.Get(ctx, org, conflict.ID); err != nil || pending.State != "awaiting_upload" || pending.BlobID != "" {
		t.Fatal("failed publication changed the session", pending, err)
	}
	if _, err := store.SetState(ctx, org, conflict.ID, "rejected", "verification_failed"); err != nil {
		t.Fatal(err)
	}
	if settled, err := store.SaveVerified(ctx, org, conflict.ID, "blob_2"); err != nil || settled.State != "rejected" || settled.BlobID != "" {
		t.Fatal("a late confirmation overrode rejection", settled, err)
	}
	if _, err := store.Blob(ctx, org, "blob_2"); !errors.Is(err, uploads.ErrNotFound) {
		t.Fatal("a rejected upload published a Blob", err)
	}

	req.Key = "expired-upload"
	expiring, _, err := store.Create(ctx, org, "upload_4", req, "adapter-uploads/expired", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetState(ctx, org, expiring.ID, "expired", "upload_expired"); err != nil {
		t.Fatal(err)
	}
	if observed, err := store.SetState(ctx, org, expiring.ID, "verifying", ""); err != nil || observed.State != "expired" {
		t.Fatal("a stale confirmation reopened an expired session", observed, err)
	}
	if settled, err := store.SaveVerified(ctx, org, expiring.ID, "blob_3"); err != nil || settled.State != "expired" || settled.BlobID != "" {
		t.Fatal("a late confirmation overrode expiry", settled, err)
	}
	if _, err := store.Blob(ctx, org, "blob_3"); !errors.Is(err, uploads.ErrNotFound) {
		t.Fatal("an expired upload published a Blob", err)
	}

	if _, err = store.Blob(ctx, "other-org", "blob_1"); !errors.Is(err, uploads.ErrNotFound) {
		t.Fatal("Blob crossed Organization")
	}
	verified, err := store.VerifiedBlob(ctx, org, "blob_1")
	if err != nil || verified.Blob.SHA256 != digest || verified.MediaType != "text/plain" {
		t.Fatal(verified, err)
	}
	if _, err = store.VerifiedBlob(ctx, org, "absent"); !errors.Is(err, content.ErrUnverifiedBlob) {
		t.Fatal("absent Blob resolved", err)
	}
}
