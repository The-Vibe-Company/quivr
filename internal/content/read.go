package content

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

func (s Service) Receipt(ctx context.Context, scope corpus.Scope, id string) (Receipt, error) {
	if err := scope.Require(corpus.ActionContentReceipt); err != nil {
		return Receipt{}, err
	}
	r, err := s.Receipts.Receipt(ctx, scope.Organization, id)
	if err == nil && !scope.Contains(r.Source.CorpusID) {
		return Receipt{}, corpus.ErrNotFound
	}
	return r, err
}

func (s Service) Record(ctx context.Context, scope corpus.Scope, id string) (Record, error) {
	if err := scope.Require(corpus.ActionContentRecord); err != nil {
		return Record{}, err
	}
	r, err := s.record(ctx, scope, id)
	if err == nil {
		err = s.visibleCorpus(ctx, scope.Organization, r.Source.CorpusID)
	}
	if err != nil {
		return Record{}, err
	}
	return r, nil
}

func (s Service) record(ctx context.Context, scope corpus.Scope, id string) (Record, error) {
	r, err := s.RecordStore.Record(ctx, scope.Organization, id)
	return scopedRecord(scope, r, err)
}

// scopedRecord answers a stored Record read as the caller's scope sees it: a
// Record outside its Corpora is absent. Single and batched reads share it.
func scopedRecord(scope corpus.Scope, r Record, err error) (Record, error) {
	if err == nil && !scope.Contains(r.Source.CorpusID) {
		return Record{}, corpus.ErrNotFound
	}
	return r, err
}

func (s Service) Version(ctx context.Context, scope corpus.Scope, recordID, id string) (Version, error) {
	if err := scope.Require(corpus.ActionContentVersion); err != nil {
		return Version{}, err
	}
	stored, err := s.storedVersion(ctx, scope, recordID, id)
	if err == nil {
		err = s.visibleCorpus(ctx, scope.Organization, stored.CorpusID)
	}
	if err != nil {
		return Version{}, err
	}
	return s.versionFromStored(ctx, scope, recordID, id, stored)
}

// Public content reads respect archive visibility. Trusted workers still read
// retained content so archiving cannot consume or strand their pending work.
func (s Service) visibleCorpus(ctx context.Context, org, id string) error {
	if s.Corpora == nil {
		return nil
	}
	c, err := s.Corpora.Read(ctx, org, id)
	if err == nil && c.Archived {
		return corpus.ErrNotFound
	}
	return err
}

func (s Service) version(ctx context.Context, scope corpus.Scope, recordID, id string) (Version, error) {
	stored, err := s.storedVersion(ctx, scope, recordID, id)
	if err != nil {
		return Version{}, err
	}
	return s.versionFromStored(ctx, scope, recordID, id, stored)
}

func (s Service) storedVersion(ctx context.Context, scope corpus.Scope, recordID, id string) (StoredVersion, error) {
	stored, err := s.Versions.Version(ctx, scope.Organization, recordID, id)
	return scopedVersion(scope, stored, err)
}

// scopedVersion answers a stored Version read as the caller's scope sees it:
// a Version outside its Corpora is absent. Single and batched reads share it.
func scopedVersion(scope corpus.Scope, stored StoredVersion, err error) (StoredVersion, error) {
	if err != nil {
		return StoredVersion{}, err
	}
	if !scope.Contains(stored.CorpusID) {
		return StoredVersion{}, corpus.ErrNotFound
	}
	return stored, nil
}

func (s Service) versionFromStored(ctx context.Context, scope corpus.Scope, recordID, id string, stored StoredVersion) (Version, error) {
	stored, manifest, err := s.readVersionArtifacts(ctx, scope.Organization, stored)
	if err != nil {
		return Version{}, err
	}
	return s.finishVersion(ctx, scope, recordID, id, stored, manifest)
}

// External metadata and canonical content are independent once the Version
// is authorized. Keep metadata error precedence when both reads fail.
func (s Service) readVersionArtifacts(ctx context.Context, org string, stored StoredVersion) (StoredVersion, Manifest, error) {
	if stored.ProvenanceBlob == nil && stored.ExtensionsBlob == nil {
		manifest, err := s.versionManifest(ctx, org, stored)
		return stored, manifest, err
	}
	readCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()
	var manifest Manifest
	var manifestErr error
	wg.Go(func() {
		defer recoverLookupRead(readCtx, "version manifest", &manifestErr)
		manifest, manifestErr = s.versionManifest(readCtx, org, stored)
	})
	v, err := s.resolveVersionMetadata(ctx, org, stored)
	if err != nil {
		return v, Manifest{}, err
	}
	wg.Wait()
	return v, manifest, manifestErr
}

// versionBlobShare is the inverse of the largest share of BlobCache one Version
// Blob may be admitted at: a larger Manifest or text that is not already
// resident is read, single-flighted but uncached, so a few large Versions
// never flush the blobs hydration reads.
const versionBlobShare = 16

// versionBlob reads one Blob of a Version through BlobCache. Its text is all a
// Version read uses: only entries a flight may share with hydration are built
// with their text facts.
func (s Service) versionBlob(ctx context.Context, key blobCacheKey) (*blobCacheEntry, error) {
	c := s.BlobCache
	if c == nil || !key.cacheable() {
		data, err := s.Blobs.Read(ctx, Blob{Key: key.key, SHA256: key.sha256, Size: key.size})
		if err != nil {
			return nil, err
		}
		return &blobCacheEntry{key: key, text: string(data)}, nil
	}
	if e := c.get(key); e != nil {
		return e, nil
	}
	if key.size <= c.maxBytes/versionBlobShare {
		return s.Hydrator().readBlob(ctx, key)
	}
	return c.flights.do(ctx, key, func(ctx context.Context) (*blobCacheEntry, error) {
		if e := c.resident(key); e != nil {
			return e, nil
		}
		data, err := s.Blobs.Read(ctx, Blob{Key: key.key, SHA256: key.sha256, Size: key.size})
		if err != nil {
			return nil, err
		}
		return newBlobEntry(key, string(data)), nil
	})
}

func (s Service) resolveVersionMetadata(ctx context.Context, org string, v StoredVersion) (StoredVersion, error) {
	var extErr error
	if v.ProvenanceBlob != nil && v.ExtensionsBlob != nil {
		// The two objects are independent. Keep provenance error precedence
		// while allowing its failure to cancel the concurrent extensions read.
		extensionsCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		var wg sync.WaitGroup
		wg.Go(func() {
			defer recoverLookupRead(extensionsCtx, "version extensions", &extErr)
			extErr = s.readVersionMetadata(extensionsCtx, org, v.ExtensionsBlob, &v.Extensions)
		})
		provenanceErr := s.readVersionMetadata(ctx, org, v.ProvenanceBlob, &v.Provenance)
		if provenanceErr != nil {
			cancel()
		}
		wg.Wait()
		if provenanceErr != nil {
			return v, fmt.Errorf("read version provenance: %w", provenanceErr)
		}
	} else {
		if err := s.readVersionMetadata(ctx, org, v.ProvenanceBlob, &v.Provenance); err != nil {
			return v, fmt.Errorf("read version provenance: %w", err)
		}
		extErr = s.readVersionMetadata(ctx, org, v.ExtensionsBlob, &v.Extensions)
	}
	if extErr != nil {
		return v, fmt.Errorf("read version extensions: %w", extErr)
	}
	return v, nil
}

func (s Service) readVersionMetadata(ctx context.Context, org string, blob *Blob, dst any) error {
	if blob == nil {
		return nil
	}
	if blob.Key == "" || s.Blobs == nil {
		return ErrArtifactMissing
	}
	entry, err := s.versionBlob(ctx, blobCacheKey{organization: org, key: blob.Key, sha256: blob.SHA256, size: blob.Size})
	if err != nil {
		return err
	}
	if err = json.Unmarshal([]byte(entry.text), dst); err != nil {
		return ErrArtifactCorrupt
	}
	return nil
}

// versionManifest reads a Version's Manifest and normalized text Blobs and
// returns the Manifest once the text matches it.
func (s Service) versionManifest(ctx context.Context, org string, stored StoredVersion) (Manifest, error) {
	// Both Blobs are immutable and content addressed, so they are read through
	// BlobCache like hydration's: a repeated Version read costs no Blob round
	// trip, and concurrent cold reads of one Blob share a single one. Only
	// bytes matching the recorded size and SHA-256 are admitted.
	manifestKey := blobCacheKey{organization: org, key: stored.ManifestBlob.Key, sha256: stored.ManifestBlob.SHA256, size: stored.ManifestBlob.Size}
	textKey := blobCacheKey{organization: org, key: stored.TextBlob.Key, sha256: stored.TextBlob.SHA256, size: stored.TextBlob.Size}
	// The Manifest and text Blobs are independent reads: the text one runs
	// beside the Manifest one, so a cold Version costs one Blob round trip
	// instead of two. Errors keep their order: a failed Manifest read wins and
	// stops the text read.
	textCtx, cancelText := context.WithCancel(ctx)
	defer cancelText()
	type blobRead struct {
		entry *blobCacheEntry
		err   error
	}
	textRead := make(chan blobRead, 1)
	go func() {
		// No caller's recovery reaches this goroutine: a panic fails the read.
		defer func() {
			if r := recover(); r != nil {
				textRead <- blobRead{err: fmt.Errorf("text blob read panicked: %T", r)}
			}
		}()
		e, err := s.versionBlob(textCtx, textKey)
		textRead <- blobRead{e, err}
	}()
	manifestEntry, err := s.versionBlob(ctx, manifestKey)
	if err != nil {
		return Manifest{}, err
	}
	var manifest Manifest
	if err = json.Unmarshal([]byte(manifestEntry.text), &manifest); err != nil {
		return Manifest{}, err
	}
	read := <-textRead
	if read.err != nil {
		return Manifest{}, read.err
	}
	if NormalizedText(manifest) != read.entry.text {
		return Manifest{}, errors.New("canonical artifact mismatch")
	}
	return manifest, nil
}

// finishVersion resolves a verified Manifest's Relations and maps the Version.
func (s Service) finishVersion(ctx context.Context, scope corpus.Scope, recordID, id string, stored StoredVersion, manifest Manifest) (Version, error) {
	relations, err := s.resolveRelations(ctx, scope, manifest.Relations)
	if err != nil {
		return Version{}, err
	}
	return versionWithRelations(recordID, id, stored, manifest, relations), nil
}

func versionWithRelations(recordID, id string, stored StoredVersion, manifest Manifest, relations []ResolvedRelation) Version {
	v := canonicalVersion(recordID, id, stored, manifest)
	v.Relations = relations
	if v.Diagnostics == nil {
		v.Diagnostics = []Diagnostic{}
	}
	return v
}

// canonicalVersion maps stored metadata and its verified Manifest to a
// Version, leaving Relations unresolved.
func canonicalVersion(recordID, id string, stored StoredVersion, manifest Manifest) Version {
	return Version{RecordACL: stored.RecordACL, SourceMediaType: stored.SourceMediaType, RecordID: recordID, ID: id, AcceptedAt: stored.AcceptedAt, Steps: stored.Steps, Manifest: manifest, Extensions: stored.Extensions, Provenance: stored.Provenance, Availability: stored.Availability, Processing: stored.Processing, Diagnostics: stored.Diagnostics}
}

// resolveRelations expands source Relations independently of the immutable
// Manifest. A resolver outage is an infrastructure failure, never a silent
// "unavailable" that could be mistaken for a negative trust decision.
func (s Service) resolveRelations(ctx context.Context, scope corpus.Scope, relations []Relation) ([]ResolvedRelation, error) {
	if len(relations) == 0 {
		return []ResolvedRelation{}, nil
	}
	if s.Relations == nil {
		return nil, errors.New("relation resolution unavailable")
	}
	resolved, err := s.Relations.Resolve(ctx, scope, relations)
	if err != nil {
		return nil, err
	}
	if len(resolved) != len(relations) {
		return nil, errors.New("relation resolution incomplete")
	}
	return resolved, nil
}
