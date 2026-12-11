package content

import (
	"context"
	"math/big"

	"github.com/The-Vibe-Company/quivr/internal/audit"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

func (s Service) Accept(ctx context.Context, scope corpus.Scope, c Command) (Receipt, error) {
	c.ConnectorInstanceID = ""
	if err := scope.Require(corpus.ActionContentAccept); err != nil {
		return Receipt{}, err
	}
	return s.accept(ctx, scope, c, scope.Allows("content:read"))
}

func (s Service) accept(ctx context.Context, scope corpus.Scope, c Command, reveal bool) (Receipt, error) {
	c, err := s.prepareAccept(ctx, scope, c)
	if err != nil {
		return Receipt{}, err
	}
	result, err := s.acceptPrepared(ctx, scope, c)
	if !reveal {
		result.RecordID = ""
		result.VersionID = ""
		result.Availability = nil
	}
	return result, err
}

func (s Service) prepareAccept(ctx context.Context, scope corpus.Scope, c Command) (Command, error) {
	if !scope.Contains(c.Source.CorpusID) {
		return Command{}, corpus.ErrNotFound
	}
	acl, ok := visibility.Normalize(c.ACL)
	if !ok || c.ACL != nil && len(acl) == 0 {
		return Command{}, ErrInvalid
	}
	c.ACL = acl
	if _, forged := c.Provenance["normalization"]; forged {
		// Normalization provenance is engine-owned; only publication writes it.
		return Command{}, ErrInvalid
	}
	c.SourceMediaType = "text/plain"
	if c.Content.Kind == "blob" {
		c.SourceMediaType = c.Content.MediaType
	}
	switch c.Content.Kind {
	case "text":
		if len(c.Companions) > 0 {
			return Command{}, ErrUnsupported
		}
		// Inline text cannot assert Blob provenance; only verified references may.
		if ids, ok := c.Provenance["source_blob_ids"].([]any); ok && len(ids) > 0 {
			return Command{}, ErrUnsupported
		}
	case "blob":
		if s.Routes != nil && s.Routes.Routed(ctx, c.Content.MediaType) {
			// A routed Blob is normalized after acceptance, never read here: the
			// Version identity derives from the verified submitted input.
			checksum, err := s.verifyPartBlob(ctx, scope.Organization, c.Content)
			if err != nil {
				return Command{}, err
			}
			if c.Provenance == nil {
				c.Provenance = map[string]any{}
			}
			ids := []any{c.Content.BlobID}
			companions, err := s.verifyCompanions(ctx, scope.Organization, c.Companions)
			if err != nil {
				return Command{}, err
			}
			for _, p := range companions {
				ids = append(ids, p.Content.BlobID)
			}
			c.Companions = companions
			c.Provenance["source_blob_ids"] = ids
			c.Content = Text{Kind: "blob", BlobID: c.Content.BlobID, MediaType: c.Content.MediaType, BlobSHA256: checksum}
			break
		}
		if len(c.Companions) > 0 {
			// Only a normalizer publishes companions; the built-in text path has none.
			return Command{}, ErrUnsupported
		}
		verified, err := s.resolveBlob(ctx, scope.Organization, c.Content)
		if err != nil {
			return Command{}, err
		}
		if c.Provenance == nil {
			c.Provenance = map[string]any{}
		}
		c.Provenance["source_blob_ids"] = []any{c.Content.BlobID}
		c.Content = Text{Kind: "text", Text: string(verified)}
	case "manifest":
		if c.Manifest == nil {
			return Command{}, ErrInvalid
		}
		if len(c.Companions) > 0 {
			return Command{}, ErrUnsupported
		}
		if err := s.validateManifest(ctx, scope.Organization, c.Manifest); err != nil {
			return Command{}, err
		}
		if err := s.validateSourceBlobIDs(ctx, scope.Organization, c.Provenance); err != nil {
			return Command{}, err
		}
	default:
		return Command{}, ErrUnsupported
	}
	if c.Key == "" || c.Source.CorpusID == "" || c.Source.Namespace == "" || c.Source.RecordKey == "" {
		return Command{}, ErrInvalid
	}
	if c.Content.Kind == "text" && (c.Content.Text == "" || !ValidText(c.Content.Text)) {
		return Command{}, ErrInvalid
	}
	if err := s.validateExtensions(ctx, c.Extensions); err != nil {
		return Command{}, err
	}
	if c.Position != "" {
		n, ok := new(big.Int).SetString(c.Position, 10)
		if !ok || n.Sign() < 0 || len(c.Position) > 1000 {
			return Command{}, ErrInvalid
		}
		c.Position = n.String()
	}
	return c, nil
}

func (s Service) acceptPrepared(ctx context.Context, scope corpus.Scope, c Command) (Receipt, error) {
	result, err := s.Submissions.Accept(ctx, scope, c)
	if err == nil {
		s.received(scope, c, result)
	}
	return result, err
}

func (s Service) received(scope corpus.Scope, c Command, result Receipt) {
	if result.NewRevision && s.Received != nil {
		s.Received(scope.Organization, c.Source.Namespace)
	}
}

// Withdraw durably fences a Record identity. The record may exist already or be
// fenced before any materialization; a later ordinary ingestion of that identity
// is a terminal conflict.
func (s Service) Withdraw(ctx context.Context, scope corpus.Scope, w Withdrawal, prepare ...func() (Withdrawal, error)) (Receipt, error) {
	if err := scope.Require(corpus.ActionContentWithdraw); err != nil {
		return Receipt{}, err
	}
	for _, load := range prepare {
		var err error
		w, err = load()
		if err != nil {
			return Receipt{}, err
		}
	}
	return s.withdraw(ctx, scope, w, scope.Allows("content:read"))
}

func (s Service) withdraw(ctx context.Context, scope corpus.Scope, w Withdrawal, reveal bool) (Receipt, error) {
	if !scope.Contains(w.Source.CorpusID) {
		return Receipt{}, corpus.ErrNotFound
	}
	if w.Key == "" || w.Source.CorpusID == "" || w.Source.Namespace == "" || w.Source.RecordKey == "" || !ValidText(w.Reason) {
		return Receipt{}, ErrInvalid
	}
	result, err := s.Submissions.Withdraw(ctx, scope, w)
	if err == nil {
		audit.RecordTarget(ctx, "record", result.RecordID)
	}
	if !reveal {
		result.RecordID = ""
		result.VersionID = ""
		result.Availability = nil
	}
	return result, err
}
