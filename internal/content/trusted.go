package content

import (
	"context"
	"encoding/json"
	"errors"

	"golang.org/x/sync/errgroup"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

// trustedVersionsReadConcurrency bounds the Manifest objects one batch reads
// at once; each is at most maxCanonicalBlobBytes.
const trustedVersionsReadConcurrency = 64

// TrustedRecord reads within an Organization established by durable worker
// input. HTTP callers must use Record with their authenticated Scope instead.
func (s Service) TrustedRecord(ctx context.Context, org, id string) (Record, error) {
	return s.record(ctx, corpus.Scope{Organization: org, Corpora: []string{"*"}}, id)
}

// TrustedVersion reads canonical content within the Organization and Corpus
// established by durable work. Relations retain that same Corpus visibility.
func (s Service) TrustedVersion(ctx context.Context, org, corpusID, recordID, id string) (Version, error) {
	return s.version(ctx, corpus.Scope{Organization: org, Corpora: []string{corpusID}}, recordID, id)
}

// TrustedVersionsContent reads the canonical content of many Versions within
// the Organization and Corpus established by durable work, keyed by Version
// ID: one database read, then bounded concurrent reads of each Version’s
// Manifest and any external metadata. Blobs.Read verifies their SHA-256.
//
// It is the derivation fast path of TrustedVersion. It does not read the
// normalized text object, which is a function of the verified Manifest, nor
// resolve Relations or read availability, processing and diagnostics: those
// fields stay zero. A requested Version absent from the result is missing,
// outside the Corpus, or needs an object that is missing, corrupt or
// undecodable; callers read it with TrustedVersion to get the error it
// returns for that Version. A VersionReader without batched reads yields an
// empty result.
func (s Service) TrustedVersionsContent(ctx context.Context, org, corpusID string, ids []string) (map[string]Version, error) {
	out := map[string]Version{}
	reader, ok := s.Versions.(canonicalVersionReader)
	if !ok || len(ids) == 0 {
		return out, nil
	}
	stored, err := reader.CanonicalVersions(ctx, org, ids)
	if err != nil {
		return nil, err
	}
	scope := corpus.Scope{Organization: org, Corpora: []string{corpusID}}
	versions := make([]Version, len(stored))
	read := make([]bool, len(stored))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(trustedVersionsReadConcurrency)
	for i, v := range stored {
		if gctx.Err() != nil {
			break // a read failed or ctx ended: launch no further reads
		}
		if !scope.Contains(v.CorpusID) {
			continue
		}
		g.Go(func() error {
			data, err := s.Blobs.Read(gctx, v.ManifestBlob)
			if errors.Is(err, ErrArtifactMissing) || errors.Is(err, ErrArtifactCorrupt) {
				return nil
			}
			if err != nil {
				return err
			}
			var manifest Manifest
			if json.Unmarshal(data, &manifest) != nil {
				return nil
			}
			v, err = s.resolveVersionMetadata(gctx, org, v)
			if errors.Is(err, ErrArtifactMissing) || errors.Is(err, ErrArtifactCorrupt) {
				return nil
			}
			if err != nil {
				return err
			}
			versions[i], read[i] = canonicalVersion(v.RecordID, v.ID, v, manifest), true
			return nil
		})
	}
	if err = g.Wait(); err != nil {
		return nil, err
	}
	// A cancelled ctx stops the loop without failing a read: never return
	// that partial batch as complete.
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	for i, v := range versions {
		if read[i] {
			out[v.ID] = v
		}
	}
	return out, nil
}

// TrustedAccept ingests from an already authorized connector target. It keeps
// validation and idempotency shared with Accept, without manufacturing grants.
func (s Service) TrustedAccept(ctx context.Context, org, corpusID string, c Command) (Receipt, error) {
	return s.accept(ctx, corpus.Scope{Organization: org, Corpora: []string{corpusID}}, c, true)
}

// TrustedWithdraw fences an identity from the connector's own Corpus.
func (s Service) TrustedWithdraw(ctx context.Context, org, corpusID string, w Withdrawal) (Receipt, error) {
	return s.withdraw(ctx, corpus.Scope{Organization: org, Corpora: []string{corpusID}}, w, true)
}
