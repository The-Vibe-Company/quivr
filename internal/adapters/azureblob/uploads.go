package azureblob

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/url"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/streaming"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/bloberror"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blockblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/sas"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/service"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	"github.com/The-Vibe-Company/quivr/internal/uploads"
)

// The signed upload targets a staging key outside the engine's object keyspace.
// The client never receives write permission for the verified object.
const stagingPrefix = "upload-staging/"

func (s *Store) PresignPut(ctx context.Context, key string, size int64, digest, mediaType string, ttl time.Duration) (string, map[string]string, error) {
	if key == "" || size < 1 || size > uploads.MaxUploadBytes || mediaType == "" {
		return "", nil, errors.New("invalid transfer expectation")
	}
	if sum, err := hex.DecodeString(digest); err != nil || len(sum) != 32 {
		return "", nil, errors.New("invalid transfer checksum")
	}
	signed, _, err := s.sign(ctx, stagingPrefix+key, ttl, sas.BlobPermissions{Create: true})
	if err != nil {
		return "", nil, err
	}
	return signed, map[string]string{
		"Content-Type":   mediaType,
		"If-None-Match":  "*",
		"X-Ms-Blob-Type": "BlockBlob",
	}, nil
}

func (s *Store) PresignGet(ctx context.Context, key string, ttl time.Duration) (string, time.Time, error) {
	return s.sign(ctx, key, ttl, sas.BlobPermissions{Read: true})
}

func (s *Store) sign(ctx context.Context, key string, ttl time.Duration, permissions sas.BlobPermissions) (string, time.Time, error) {
	if key == "" || ttl < time.Second || ttl > 24*time.Hour {
		return "", time.Time{}, errors.New("invalid signed reference request")
	}
	expires := time.Now().UTC().Add(ttl).Truncate(time.Second)
	credential, err := s.signingCredential(ctx, expires)
	if err != nil {
		return "", time.Time{}, err
	}
	if !time.Now().Before(expires) {
		return "", time.Time{}, errors.New("signed reference expired during creation")
	}
	query, err := (sas.BlobSignatureValues{
		Protocol: sas.ProtocolHTTPS, ExpiryTime: expires, Permissions: permissions.String(),
		ContainerName: s.name, BlobName: key,
	}).SignWithUserDelegation(credential)
	if err != nil {
		return "", time.Time{}, errors.New("Azure Blob signed reference unavailable")
	}
	// The SDK escapes the whole blob name as one path segment, including slashes.
	return s.baseBlobURL + url.PathEscape(key) + "?" + query.Encode(), expires, nil
}

type delegationKey struct {
	credential *service.UserDelegationCredential
	expiry     time.Time
}

const (
	delegationSkew            = 5 * time.Minute
	delegationRefreshWindow   = 15 * time.Minute
	delegationLifetime        = time.Hour
	delegationFailureCooldown = 30 * time.Second
)

func (s *Store) signingCredential(ctx context.Context, expires time.Time) (*service.UserDelegationCredential, error) {
	minExpiry := expires.Add(delegationSkew)
	if cached := s.delegation.Load(); cached != nil && cached.expiry.After(minExpiry) {
		if cached.expiry.Sub(s.now()) < delegationRefreshWindow {
			s.refreshDelegationAsync()
		}
		return cached.credential, nil
	}
	return s.renewDelegation(ctx, expires, minExpiry)
}

func (s *Store) renewDelegation(ctx context.Context, expires, minExpiry time.Time) (*service.UserDelegationCredential, error) {
	s.delegationMu.Lock()
	defer s.delegationMu.Unlock()
	// Another signer may have refreshed the key while we waited for the lock.
	if cached := s.delegation.Load(); cached != nil && cached.expiry.After(minExpiry) {
		return cached.credential, nil
	}
	return s.fetchDelegationLocked(ctx, expires)
}

// refreshDelegationAsync serves the cached key immediately and renews it in
// the background. Only one refresh may run at a time, failures cool down, and
// Close waits for any refresh to exit.
func (s *Store) refreshDelegationAsync() {
	if s.now().UnixNano() < s.nextRefreshAfter.Load() {
		return
	}
	if !s.refreshing.CompareAndSwap(false, true) {
		return
	}
	s.refreshMu.Lock()
	if s.closed {
		s.refreshMu.Unlock()
		s.refreshing.Store(false)
		return
	}
	s.refreshWG.Add(1)
	s.refreshMu.Unlock()
	go func() {
		defer s.refreshWG.Done()
		defer s.refreshing.Store(false)
		ctx, cancel := context.WithTimeout(s.lifecycle, requestTimeout)
		defer cancel()
		now := s.now()
		if _, err := s.renewDelegation(ctx, now, now.Add(delegationRefreshWindow)); err != nil {
			s.nextRefreshAfter.Store(s.now().Add(delegationFailureCooldown).UnixNano())
		}
	}()
}

func (s *Store) fetchDelegationLocked(ctx context.Context, expires time.Time) (*service.UserDelegationCredential, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := s.now().UTC()
	keyExpiry := now.Add(delegationLifetime)
	if later := expires.Add(2 * delegationSkew); later.After(keyExpiry) {
		keyExpiry = later
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	s.recordCall(telemetry.OpDelegationKey)
	credential, err := s.fetchDelegation(ctx, service.KeyInfo{
		Start: ptr(now.Add(-delegationSkew).Format(sas.TimeFormat)), Expiry: ptr(keyExpiry.Format(sas.TimeFormat)),
	})
	if err != nil {
		return nil, errors.New("Azure Blob user delegation key unavailable")
	}
	s.delegation.Store(&delegationKey{credential: credential, expiry: keyExpiry})
	return credential, nil
}

// HasUpload checks whether a replay can proceed directly to verification.
// Check staging first because promotion creates the destination before cleanup
// removes staging. Presence only suppresses a new upload grant.
func (s *Store) HasUpload(ctx context.Context, key string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	for _, object := range []string{stagingPrefix + key, key} {
		s.recordCall(telemetry.OpHeadObject)
		_, err := s.container.NewBlobClient(object).GetProperties(ctx, nil)
		if err == nil {
			return true, nil
		}
		if !bloberror.HasCode(err, bloberror.BlobNotFound) {
			return false, errors.New("Azure Blob upload presence unavailable")
		}
	}
	return false, nil
}

// Verify validates the staged type, length and SHA-256 before publishing
// an immutable object. Terminal outcomes schedule best-effort staging cleanup.
func (s *Store) Verify(ctx context.Context, key string, size int64, digest, mediaType string) (err error) {
	if key == "" || size < 1 || size > uploads.MaxUploadBytes || mediaType == "" {
		return errors.New("invalid transfer expectation")
	}
	staged := content.Blob{Key: stagingPrefix + key, Size: size, SHA256: digest}
	etag, promoteErr := s.promote(ctx, staged, key, mediaType)
	defer func() {
		if etag == nil || (err != nil && !errors.Is(err, uploads.ErrVerificationMismatch)) {
			return
		}
		s.deleteStagingAsync(context.WithoutCancel(ctx), staged.Key, etag)
	}()

	if promoteErr == nil {
		return nil
	}
	// Cleanup after a previous confirmation, a concurrent verifier, or a
	// lost commit response can leave only the verified object. Prove its bytes
	// before reporting success, even if a retained grant recreated staging.
	storedErr := s.verifyStored(ctx, content.Blob{Key: key, Size: size, SHA256: digest}, mediaType)
	switch {
	case storedErr == nil:
		return nil
	case errors.Is(storedErr, content.ErrArtifactCorrupt),
		errors.Is(storedErr, content.ErrArtifactMissing) && errors.Is(promoteErr, content.ErrArtifactCorrupt):
		return uploads.ErrVerificationMismatch
	default:
		return errors.New("verified Azure Blob unavailable")
	}
}

// Limit concurrent best-effort deletions so a storage outage cannot build a
// backlog of goroutines. The staging lifecycle rule catches skipped deletes.
func (s *Store) deleteStagingAsync(ctx context.Context, key string, etag *azcore.ETag) {
	select {
	case s.stagingDeletes <- struct{}{}:
	default:
		return
	}
	go func() {
		defer func() { <-s.stagingDeletes }()
		if err := s.delete(ctx, key, &blob.DeleteOptions{
			DeleteSnapshots:  ptr(blob.DeleteSnapshotsOptionTypeInclude),
			AccessConditions: &blob.AccessConditions{ModifiedAccessConditions: &blob.ModifiedAccessConditions{IfMatch: etag}},
		}); err != nil {
			slog.WarnContext(ctx, "could not delete Azure Blob upload staging", "event", "quivr.azureblob.staging_cleanup_failed", "error", err)
		}
	}()
}

// Bound memory per concurrent verifier. Larger uploads stream through SHA-256
// without retaining their bytes in the process.
const singlePutLimit = 2 << 20

func (s *Store) promote(ctx context.Context, staged content.Blob, key, mediaType string) (*azcore.ETag, error) {
	source, etag, err := s.openVerified(ctx, staged, mediaType)
	if err != nil {
		return etag, err
	}
	defer source.Close()

	target := s.container.NewBlockBlobClient(key)
	headers := &blob.HTTPHeaders{BlobContentType: &mediaType}
	metadata := map[string]*string{"sha256": &staged.SHA256}
	if staged.Size <= singlePutLimit {
		data := make([]byte, staged.Size)
		if _, err := io.ReadFull(source, data); err != nil {
			return etag, err
		}
		checksum := md5.Sum(data)
		writeCtx, cancel := context.WithTimeout(ctx, transferTimeout(staged.Size))
		defer cancel()
		s.recordCall(telemetry.OpPutObject)
		result, err := target.Upload(writeCtx, streaming.NopCloser(bytes.NewReader(data)), &blockblob.UploadOptions{
			HTTPHeaders:             headers,
			Metadata:                metadata,
			TransactionalValidation: blob.TransferValidationTypeMD5(checksum[:]),
			AccessConditions:        createOnly(),
		})
		if err == nil && !bytes.Equal(result.ContentMD5, checksum[:]) {
			err = errors.New("Azure Blob PUT returned an unexpected checksum")
		}
		return etag, err
	}

	if etag == nil || *etag == "" || *etag == azcore.ETagAny {
		return nil, errors.New("Azure Blob staging generation unavailable")
	}
	if _, err := io.Copy(io.Discard, source); err != nil {
		return etag, err
	}

	// The copy is synchronous and conditional on the exact generation read.
	// A retained grant can recreate staging after deletion, so a key alone
	// cannot identify the bytes that passed SHA-256 verification.
	timeout := transferTimeout(staged.Size)
	writeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	signed, _, err := s.sign(writeCtx, staged.Key, timeout+time.Minute, sas.BlobPermissions{Read: true})
	if err != nil {
		return etag, err
	}
	s.recordCall(telemetry.OpPutObject)
	_, err = target.UploadBlobFromURL(writeCtx, signed, &blockblob.UploadBlobFromURLOptions{
		HTTPHeaders:                    headers,
		Metadata:                       metadata,
		AccessConditions:               createOnly(),
		CopySourceBlobProperties:       ptr(false),
		SourceModifiedAccessConditions: &blob.SourceModifiedAccessConditions{SourceIfMatch: etag},
	})
	return etag, err
}
