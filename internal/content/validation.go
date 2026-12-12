package content

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// validateManifest enforces the semantic Manifest constraints the JSON Schema
// cannot express: the structural rules of CheckManifest, plus verified
// same-Organization Blob Parts and schema-validated Part extensions. Role
// semantics beyond preservation belong to the processing profile, which blocks
// rather than rejects an unsupported combination.
func (s Service) validateManifest(ctx context.Context, org string, m *Manifest) error {
	return CheckManifest(m, func(i int) error {
		p := m.Parts[i]
		if p.Content.Kind == "blob" {
			checksum, err := s.verifyPartBlob(ctx, org, p.Content)
			if err != nil {
				return err
			}
			// Preserve the verified checksum in the immutable canonical Manifest.
			m.Parts[i].Content.BlobSHA256 = checksum
		}
		return s.validateExtensions(ctx, p.Extensions)
	})
}

// ManifestViolation is a structural Manifest rejection. Its public code
// resolves through Kind (ErrInvalid or ErrUnsupported) with publicerr.Code, and
// Error reports only that code so logs never echo submitted keys; Detail
// carries the actionable explanation for tooling such as the Plugin Contract
// Runner.
type ManifestViolation struct {
	Kind   error
	Detail string
}

func (v *ManifestViolation) Error() string { return v.Kind.Error() }

func (v *ManifestViolation) Unwrap() error { return v.Kind }

func violation(kind error, format string, args ...any) error {
	return &ManifestViolation{Kind: kind, Detail: fmt.Sprintf(format, args...)}
}

// CheckManifest applies the engine's structural Manifest rules that JSON Schema
// cannot express: a bounded non-empty Part list, unique Part keys, valid text,
// known content kinds, an acyclic same-Manifest parent hierarchy, complete
// Relation targets and a bounded non-text structure. part, when non-nil, runs
// once per Part in order, after that Part's own structural checks; acceptance
// uses it for Blob verification and extension validation. Errors are
// *ManifestViolation wrapping ErrInvalid or ErrUnsupported (or part's error). The Plugin Contract Runner
// reuses this function so "passes the runner" means "the engine accepts it".
func CheckManifest(m *Manifest, part func(i int) error) error {
	if len(m.Parts) == 0 {
		return violation(ErrInvalid, "a Manifest needs at least one Part")
	}
	if len(m.Parts) > maxManifestParts {
		return violation(ErrUnsupported, "%d Parts exceed the limit of %d", len(m.Parts), maxManifestParts)
	}
	byKey := make(map[string]int, len(m.Parts))
	for i := range m.Parts {
		p := &m.Parts[i]
		if p.Key == "" || p.Role == "" {
			return violation(ErrInvalid, "Part %d needs a key and a role", i)
		}
		if _, exists := byKey[p.Key]; exists {
			return violation(ErrInvalid, "duplicate Part key %q", p.Key)
		}
		byKey[p.Key] = i
		switch p.Content.Kind {
		case "text":
			if p.Content.Text == "" || !ValidText(p.Content.Text) {
				return violation(ErrInvalid, "Part %q text must be non-empty valid UTF-8 without NUL", p.Key)
			}
		case "blob":
		default:
			return violation(ErrUnsupported, "Part %q has unsupported content kind %q", p.Key, p.Content.Kind)
		}
		if part != nil {
			if err := part(i); err != nil {
				return err
			}
		}
	}
	return checkManifestTail(m, byKey)
}

// Parent-walk visit states for checkManifestTail.
const (
	walkUnvisited uint8 = iota
	walkOnPath          // on the ancestor chain currently being walked
	walkRooted          // ancestor chain verified to end at a root
)

// checkManifestTail validates the parent hierarchy, Relations and structure
// budget. Each Part's ancestor chain is walked at most once overall: a chain
// that reaches a root marks every node on it rooted, so later walks stop
// there, and revisiting a node of the current walk is the cycle the per-Part
// walk would report first.
func checkManifestTail(m *Manifest, byKey map[string]int) error {
	var state [maxManifestParts]uint8 // CheckManifest bounds len(m.Parts).
	for i := range m.Parts {
		p := &m.Parts[i]
		if p.ParentKey == "" {
			continue
		}
		if p.ParentKey == p.Key {
			return violation(ErrInvalid, "Part %q is its own parent", p.Key)
		}
		first, ok := byKey[p.ParentKey]
		if !ok {
			return violation(ErrInvalid, "Part %q names unknown parent %q", p.Key, p.ParentKey)
		}
		for cur := first; state[cur] != walkRooted; {
			if state[cur] == walkOnPath {
				return violation(ErrInvalid, "parent cycle through Part %q", m.Parts[cur].Key)
			}
			state[cur] = walkOnPath
			next := m.Parts[cur].ParentKey
			if next == "" {
				break
			}
			if cur, ok = byKey[next]; !ok {
				return violation(ErrInvalid, "Part %q names unknown parent %q", p.Key, p.ParentKey)
			}
		}
		for cur := first; state[cur] == walkOnPath; {
			state[cur] = walkRooted
			if next := m.Parts[cur].ParentKey; next != "" {
				cur = byKey[next]
			}
		}
	}
	for i, r := range m.Relations {
		if r.Type == "" || r.Target.CorpusID == "" || r.Target.Namespace == "" || r.Target.RecordKey == "" {
			return violation(ErrInvalid, "Relation %d needs a type and a complete target", i)
		}
	}
	if !boundedManifestStructure(m) {
		return violation(ErrUnsupported, "Manifest structure exceeds %d bytes", maxGenericJSONBytes)
	}
	return nil
}

// boundedManifestStructure bounds the non-text shape of a Manifest (Part keys,
// roles, parents, Blob references and extensions, plus Relations) independently
// of text size, which acceptance and processing bound separately.
func boundedManifestStructure(m *Manifest) bool {
	parts := make([]Part, len(m.Parts))
	for i, p := range m.Parts {
		p.Content.Text = ""
		parts[i] = p
	}
	return boundedJSON(struct {
		Parts     []Part     `json:"parts"`
		Relations []Relation `json:"relations,omitempty"`
	}{Parts: parts, Relations: m.Relations})
}

// validateSourceBlobIDs requires every client-declared provenance Blob reference
// to be a verified Blob in the same Organization, so a Manifest cannot forge an
// original source reference that the inline-text path would reject.
func (s Service) validateSourceBlobIDs(ctx context.Context, org string, provenance map[string]any) error {
	raw, ok := provenance["source_blob_ids"]
	if !ok {
		return nil
	}
	ids, ok := raw.([]any)
	if !ok {
		return ErrInvalid
	}
	for _, value := range ids {
		id, ok := value.(string)
		if !ok || id == "" {
			return ErrInvalid
		}
		if s.BlobSource == nil {
			return ErrUnverifiedBlob
		}
		verified, err := s.BlobSource.VerifiedBlob(ctx, org, id)
		if err != nil && !errors.Is(err, ErrUnverifiedBlob) {
			return err
		}
		if err != nil || verified.ID != id {
			return ErrUnverifiedBlob
		}
	}
	return nil
}

// verifyCompanions checks the companions of a routed blob command: at most
// MaxCompanions Blob Parts with role companion, distinct keys other than
// source, and verified same-Organization Blobs whose checksums it records.
func (s Service) verifyCompanions(ctx context.Context, org string, companions []Part) ([]Part, error) {
	if len(companions) == 0 {
		return nil, nil
	}
	if len(companions) > MaxCompanions {
		return nil, ErrUnsupported
	}
	out := make([]Part, len(companions))
	seen := map[string]bool{"source": true}
	for i, p := range companions {
		if p.Key == "" || seen[p.Key] || p.Role != CompanionRole || p.ParentKey != "" || len(p.Extensions) > 0 || p.Content.Kind != "blob" {
			return nil, ErrInvalid
		}
		seen[p.Key] = true
		checksum, err := s.verifyPartBlob(ctx, org, p.Content)
		if err != nil {
			return nil, err
		}
		out[i] = Part{Key: p.Key, Role: CompanionRole, Content: Text{Kind: "blob", BlobID: p.Content.BlobID, MediaType: p.Content.MediaType, BlobSHA256: checksum}}
	}
	return out, nil
}

// StillVerifiedCompanions returns the companions that are still the verified
// Blobs accepted with them, for a path that publishes them without a
// normalizer. An outage is an error; an unverified companion is left out.
func (s Service) StillVerifiedCompanions(ctx context.Context, org string, companions []Part) ([]Part, error) {
	var out []Part
	for _, p := range companions {
		checksum, err := s.verifyPartBlob(ctx, org, p.Content)
		if errors.Is(err, ErrUnverifiedBlob) || err == nil && checksum != p.Content.BlobSHA256 {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

// verifyPartBlob preserves a verified same-Organization Blob reference without
// reading or reinterpreting its bytes. It returns the verified checksum.
func (s Service) verifyPartBlob(ctx context.Context, org string, ref Text) (string, error) {
	if s.BlobSource == nil || ref.BlobID == "" || ref.MediaType == "" {
		return "", ErrUnverifiedBlob
	}
	verified, err := s.BlobSource.VerifiedBlob(ctx, org, ref.BlobID)
	if err != nil && !errors.Is(err, ErrUnverifiedBlob) {
		return "", err
	}
	if err != nil || verified.ID != ref.BlobID || verified.MediaType != ref.MediaType {
		return "", ErrUnverifiedBlob
	}
	return verified.Blob.SHA256, nil
}

func (s Service) validateExtensions(ctx context.Context, exts Extensions) error {
	return CheckExtensions(ctx, s.Extensions, exts)
}

// boundedJSON keeps source-declared generic JSON within an explicit budget.
func boundedJSON(v any) bool {
	w := budgetWriter{limit: maxGenericJSONBytes + 1} // Encode appends '\n'.
	return json.NewEncoder(&w).Encode(v) == nil && w.n <= w.limit
}

var errJSONBudget = errors.New("content: JSON budget exceeded")

// budgetWriter counts encoded bytes and aborts once they exceed limit, so a
// budget check never retains a copy of the encoding.
type budgetWriter struct{ n, limit int }

func (w *budgetWriter) Write(p []byte) (int, error) {
	w.n += len(p)
	if w.n > w.limit {
		return 0, errJSONBudget
	}
	return len(p), nil
}

// ValidText reports whether s is canonical UTF-8 text that may be stored: valid
// encoding and no NUL. It is the single text predicate shared by acceptance,
// validation and processing.
func ValidText(s string) bool { return utf8.ValidString(s) && strings.IndexByte(s, 0) < 0 }
