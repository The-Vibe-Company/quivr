// Package content owns durable acceptance and immutable Version publication.
package content

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/big"
	"runtime/debug"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/internal/audit"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/publicerr"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

var (
	ErrConflict       = publicerr.IdempotencyConflict
	ErrUnsupported    = publicerr.UnsupportedContent
	ErrInvalid        = publicerr.InvalidInput
	ErrUnverifiedBlob = publicerr.UnverifiedBlob
	// ErrArtifactMissing and ErrArtifactCorrupt report durable object-storage
	// integrity failures, distinct from transient unavailability.
	ErrArtifactMissing = errors.New("durable_artifact_missing")
	ErrArtifactCorrupt = errors.New("durable_artifact_corrupt")
)

// maxCanonicalBlobBytes bounds a single canonical object the content service reads.
const maxCanonicalBlobBytes = 2 << 20

// maxGenericJSONBytes bounds source-declared generic JSON (extensions and the
// non-text Manifest structure) before it is durably accepted.
const maxGenericJSONBytes = 64 << 10

// maxManifestParts bounds the number of Parts in one explicit Manifest.
const maxManifestParts = 256

type Source struct {
	CorpusID  string `json:"corpus_id"`
	Namespace string `json:"namespace"`
	RecordKey string `json:"record_key"`
}

// Text carries either inline text or a verified Blob reference. A Blob reference
// is resolved to its immutable bytes before acceptance; the stored Command is
// then always inline text so downstream canonical publication is unchanged.
type Text struct {
	Kind      string `json:"kind"`
	Text      string `json:"text,omitempty"`
	BlobID    string `json:"blob_id,omitempty"`
	MediaType string `json:"media_type,omitempty"`
	// BlobSHA256 records the verified checksum of a preserved Blob Part. It is
	// canonical internal provenance and is not part of the public transport shape.
	BlobSHA256 string `json:"blob_sha256,omitempty"`
}

// Extension is one namespaced, schema-versioned source object. Source data is
// distinct from computed Derivations and Annotations.
type Extension struct {
	SchemaVersion string         `json:"schema_version"`
	Data          map[string]any `json:"data"`
}

// Extensions maps plugin namespaces to their declared schema-versioned payload.
type Extensions map[string]Extension

// Part is a typed, hierarchical component of an explicit Manifest. A Blob Part
// preserves a verified same-Organization Blob reference without extracting or
// reinterpreting its bytes.
type Part struct {
	Key        string     `json:"key"`
	ParentKey  string     `json:"parent_key,omitempty"`
	Role       string     `json:"role"`
	Content    Text       `json:"content"`
	Extensions Extensions `json:"extensions,omitempty"`
}

// Relation is a source-provided link to an independently identified Record in
// the same Organization. Expansion resolves the target's current eligible
// Version without mutating this reference.
type Relation struct {
	Type                 string `json:"type"`
	Target               Source `json:"target"`
	SourceTargetRevision string `json:"source_target_revision,omitempty"`
}

// Manifest is the atomically published, immutable description of a Record
// Version's Parts and Relations.
type Manifest struct {
	Kind      string     `json:"kind"`
	Parts     []Part     `json:"parts"`
	Relations []Relation `json:"relations,omitempty"`
}

// VerifiedBlob is an Organization-scoped verified Blob identity.
type VerifiedBlob struct {
	ID        string
	Blob      Blob
	MediaType string
}

// BlobSource resolves a verified Blob reference within an Organization.
type BlobSource interface {
	VerifiedBlob(context.Context, string, string) (VerifiedBlob, error)
}

// RelationResolver expands immutable Record-target Relations against canonical
// currentness, availability and authorization. It never mutates the Manifest.
type RelationResolver interface {
	Resolve(context.Context, corpus.Scope, []Relation) ([]ResolvedRelation, error)
}

type Command struct {
	// ConnectorInstanceID is set only by trusted acquisition, outside canonical
	// request bytes. Client-supplied producer provenance is never attribution.
	ConnectorInstanceID string `json:"-"`
	// SourceMediaType is engine-owned acceptance metadata, stored apart from
	// the canonical command so existing receipt replays keep their identity.
	SourceMediaType string    `json:"-"`
	ACL             []string  `json:"record_acl,omitempty"`
	Key             string    `json:"idempotency_key"`
	Source          Source    `json:"source"`
	Revision        string    `json:"source_revision,omitempty"`
	Position        string    `json:"source_position,omitempty"`
	Content         Text      `json:"content"`
	Manifest        *Manifest `json:"manifest,omitempty"`
	// Companions are verified Blobs submitted beside the source Blob of a
	// routed blob command, such as the media file a metadata document
	// describes (ADR 0011). They are part of the Version identity, and the
	// normalized Manifest publishes each as a Blob Part.
	Companions []Part         `json:"companions,omitempty"`
	Extensions Extensions     `json:"extensions,omitempty"`
	Provenance map[string]any `json:"provenance,omitempty"`
}

// CompanionRole is the role of an attachment submitted beside the single
// source attachment of raw connector input (Plugin API 0.26.0).
const CompanionRole = "companion"

// MaxCompanions bounds the companions of one source Blob.
const MaxCompanions = 4

// RawInputAttachment is the shape of one attachment of raw connector input.
type RawInputAttachment struct {
	Key, Role, ParentKey string
	Extensions           bool
}

// CheckRawInput judges the attachments of attachment-only connector input:
// the source attachment (key and role source) first, then, when companions
// are allowed, at most MaxCompanions attachments with role companion and
// distinct keys. None has a parent or Part extensions.
func CheckRawInput(attachments []RawInputAttachment, companions bool) error {
	if len(attachments) == 0 || attachments[0].Key != "source" || attachments[0].Role != "source" {
		return violation(ErrUnsupported, "attachment-only input starts with one attachment with key and role source")
	}
	if !companions && len(attachments) > 1 {
		return violation(ErrUnsupported, "attachment-only input requires exactly one source attachment; companion attachments need Plugin API 0.26.0")
	}
	if len(attachments) > 1+MaxCompanions {
		return violation(ErrUnsupported, "attachment-only input carries at most %d companion attachments", MaxCompanions)
	}
	seen := map[string]bool{}
	for i, at := range attachments {
		if at.ParentKey != "" || at.Extensions {
			return violation(ErrUnsupported, "attachment %q of attachment-only input has a parent or Part extensions", at.Key)
		}
		if i > 0 && (at.Role != CompanionRole || at.Key == "" || at.Key == "source" || seen[at.Key]) {
			return violation(ErrUnsupported, "attachment %d of attachment-only input must have role companion and its own key", i)
		}
		seen[at.Key] = true
	}
	return nil
}

// Withdrawal is an absorbing command that fences a Record identity. It shares
// the Source identity vocabulary with ingestion but uses its own receipt route
// family and never publishes a Version.
type Withdrawal struct {
	Key    string `json:"idempotency_key"`
	Source Source `json:"source"`
	Reason string `json:"reason,omitempty"`
}
type Processing struct {
	State string `json:"state"`
	Phase string `json:"phase,omitempty"`
}
type Availability struct {
	State      string `json:"state"`
	Current    bool   `json:"is_current"`
	Searchable bool   `json:"searchable"`
}

// Diagnostic explains why processing needs attention. Plugin, Contribution
// and InvocationID name the external invocation a normalization diagnostic
// concerns.
type Diagnostic struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
	Plugin    string `json:"plugin,omitempty"`
	// PluginVersion and Plan name the plugin version and the Pipeline Plan
	// that work pinned to a plan was stopped on.
	PluginVersion string `json:"plugin_version,omitempty"`
	Plan          string `json:"plan,omitempty"`
	Contribution  string `json:"contribution,omitempty"`
	InvocationID  string `json:"invocation_id,omitempty"`
}
type Receipt struct {
	ID           string        `json:"receipt_id"`
	State        string        `json:"state"`
	Outcome      string        `json:"outcome,omitempty"`
	RecordID     string        `json:"record_id,omitempty"`
	VersionID    string        `json:"version_id,omitempty"`
	Source       Source        `json:"source"`
	Processing   Processing    `json:"processing"`
	Availability *Availability `json:"availability,omitempty"`
	Diagnostics  []Diagnostic  `json:"diagnostics"`
	// NewRevision reports, on the call that accepted the command, that it
	// reserved a revision the Record did not have yet: it will publish a new
	// Version (unless it conflicts). Replays and repeated revisions report
	// false. Internal only; not part of the public Receipt shape.
	NewRevision bool `json:"-"`
}
type Record struct {
	ACL               []string   `json:"-"`
	ID                string     `json:"record_id"`
	Source            Source     `json:"source"`
	Withdrawn         bool       `json:"withdrawn"`
	CurrentVersionID  string     `json:"current_version_id,omitempty"`
	CurrentAcceptedAt *time.Time `json:"-"`
}
type Version struct {
	RecordACL []string `json:"-"`
	// SourceMediaType routes ingestion after normalization.
	SourceMediaType string             `json:"-"`
	RecordID        string             `json:"record_id"`
	ID              string             `json:"version_id"`
	Manifest        Manifest           `json:"manifest"`
	Extensions      Extensions         `json:"extensions,omitempty"`
	Provenance      map[string]any     `json:"provenance,omitempty"`
	Availability    Availability       `json:"availability"`
	Relations       []ResolvedRelation `json:"relations"`
	Processing      Processing         `json:"processing"`
	// Diagnostics explain a quarantine, a normalizer fallback or a recorded
	// normalizer conflict.
	Diagnostics []Diagnostic `json:"diagnostics"`
	// AcceptedAt is when the revision this Version publishes was accepted;
	// nil when no receipt records it.
	AcceptedAt *time.Time `json:"accepted_at,omitempty"`
	// Steps are when each processing step finished; public reads only.
	Steps Steps `json:"-"`
}

// ResolvedRelation is a separate live view of one source Relation. Unavailable
// covers missing, unready, withdrawn and inaccessible without distinguishing
// existence or revealing a resolved target ID.
type ResolvedRelation struct {
	Source          Relation `json:"source_reference"`
	Status          string   `json:"status"`
	TargetRecordID  string   `json:"target_record_id,omitempty"`
	TargetVersionID string   `json:"target_version_id,omitempty"`
}

type Blob struct {
	Key    string `json:"key"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// PartBlob names the canonical immutable bytes of one text Part.
type PartBlob struct {
	Key  string
	Role string
	Blob Blob
	Pack PackRange
}

// PackRange addresses a text Part by bytes in the Version's normalized text
// object. Both fields are nil for a legacy standalone Part object.
type PackRange struct {
	Offset, Length *int64
}

// Publication carries the external immutable objects that one atomic canonical
// publication references.
type Publication struct {
	Normalized Blob
	Manifest   Blob
	Parts      []PartBlob
	// BlobParts and Derivatives are recorded in version_blob_parts and
	// version_derivatives in the same transaction as the Version.
	BlobParts   []BlobPart
	Derivatives []Derivative
	// Quarantine, when set, publishes the Version quarantined with this
	// reason in the same transaction, announced by record.quarantined.
	Quarantine *Diagnostic
}

// withMedia attaches what a normalization produced beside its Manifest: the
// facts of its Blob Parts and its verified derivatives of them.
func (p *Publication) withMedia(m *NormalizedMedia) {
	if m.Empty() {
		return
	}
	facts := map[string]BlobPartFacts{}
	for _, f := range m.Parts {
		facts[f.PartKey] = f
	}
	keys := map[string]bool{}
	for i, b := range p.BlobParts {
		keys[b.Key] = true
		if f, ok := facts[b.Key]; ok {
			p.BlobParts[i].Facts = f
		}
	}
	for _, d := range m.Derivatives {
		if keys[d.PartKey] {
			p.Derivatives = append(p.Derivatives, d)
		}
	}
}

type StoredVersion struct {
	RecordACL              []string
	SourceMediaType        string
	RecordID, ID, CorpusID string
	AcceptedAt             *time.Time
	Steps                  Steps
	ManifestBlob, TextBlob Blob
	// Non-nil descriptors are authoritative for the corresponding metadata.
	// The content service resolves them after authorizing the Version.
	ProvenanceBlob, ExtensionsBlob *Blob
	Provenance                     map[string]any
	Extensions                     Extensions
	Availability                   Availability
	Processing                     Processing
	Diagnostics                    []Diagnostic
}
type Work struct {
	Organization, ReceiptID, RecordID, VersionID, Digest, Slot string
	Order                                                      int64
	Position, PredecessorID                                    string
	AcceptedAt                                                 *time.Time
	Command                                                    Command
}

// SubmissionStore commits validated ingestion and withdrawal commands.
type SubmissionStore interface {
	Accept(context.Context, corpus.Scope, Command) (Receipt, error)
	Withdraw(context.Context, corpus.Scope, Withdrawal) (Receipt, error)
}

// ReceiptReader reads the durable outcome of one accepted command.
type ReceiptReader interface {
	Receipt(context.Context, string, string) (Receipt, error)
}

// RecordReader reads a stable Record identity and its current Version pointer.
type RecordReader interface {
	Record(context.Context, string, string) (Record, error)
}

// VersionReader reads immutable canonical content and current availability.
type VersionReader interface {
	Version(context.Context, string, string, string) (StoredVersion, error)
}

// canonicalVersionReader is a VersionReader that also reads the canonical
// metadata of many Versions of one Organization at once. It omits absent or
// invisible Versions and leaves TextBlob, Availability, Processing and
// Diagnostics zero.
type canonicalVersionReader interface {
	CanonicalVersions(ctx context.Context, org string, versionIDs []string) ([]StoredVersion, error)
}

// batchRecordReader is a RecordReader that also reads many Records of one
// Organization at once, under the same visibility as Record. It omits absent
// or invisible Records.
type batchRecordReader interface {
	RecordsByID(ctx context.Context, org string, ids []string) (map[string]Record, error)
}

// lookupRecordReader can also provide the configured Corpus store's visibility
// for the Corpora of the returned Records. A missing map entry needs a read.
type lookupRecordReader interface {
	LookupRecordsByID(ctx context.Context, corpora corpus.Store, org string, ids []string) (map[string]Record, map[string]error, error)
}

// RelationRead is the resolved view or error for one Version's Relations.
type RelationRead struct {
	Relations []ResolvedRelation
	Err       error
}

type batchRelationResolver interface {
	ResolveBatch(context.Context, corpus.Scope, [][]Relation) ([]RelationRead, error)
}

// VersionRef names one Version of one Record.
type VersionRef struct{ RecordID, ID string }

// VersionRead is one Version a batched read found: the Version, or the error
// that reading it alone fails with, as Version would.
type VersionRead struct {
	Version StoredVersion
	Err     error
}

// batchVersionReader is a VersionReader that also reads many Versions of one
// Organization at once, each exactly as Version reads it. It omits absent or
// invisible Versions; a Version it cannot decode fails alone.
type batchVersionReader interface {
	VersionsByID(ctx context.Context, org string, refs []VersionRef) (map[VersionRef]VersionRead, error)
}

// MaterializationStore runs the durable publication step for accepted work.
type MaterializationStore interface {
	Work(context.Context, string, string) (Work, bool, error)
	Progress(context.Context, string, string, string, string) error
	Publish(context.Context, Work, Publication) error
}

// RecordCatalog reads one Corpus's catalog, including withdrawn Records.
// Each page is an independent read; the change journal covers concurrent writes.
type RecordCatalog interface {
	Records(context.Context, string, string, RecordQuery) ([]Record, error)
	CountRecords(context.Context, string, string, RecordQuery) (int64, error)
}
type BlobReader interface {
	// Read returns immutable bytes verified against the Blob's size and SHA-256.
	Read(context.Context, Blob) ([]byte, error)
}

type Blobs interface {
	BlobReader
	Put(context.Context, string, []byte) (Blob, error)
}

type Service struct {
	Corpora         corpus.Store
	Submissions     SubmissionStore
	Receipts        ReceiptReader
	RecordStore     RecordReader
	Versions        VersionReader
	Materialization MaterializationStore
	Catalog         RecordCatalog
	Stats           CorpusStatsReader
	Facets          FacetReader
	Blobs           Blobs
	// BlobCache optionally caches verified immutable canonical text blobs in
	// memory during hydration, keyed by (organization, blob_key, sha256).
	// Authorization, current-version, quarantine, ACL, and Tombstone checks
	// always run in canonical storage regardless of cache hits.
	BlobCache  *HydrationBlobCache
	Baseline   BaselineRepository
	Embeddings EmbeddingRepository
	BlobSource BlobSource
	Relations  RelationResolver
	Extensions ExtensionValidator
	// Routes names the Blob media types an external normalizer handles; nil
	// routes none. Normalizations holds their durable validated output.
	Routes         NormalizerRoutes
	Normalizations NormalizationStore
	// Supersession lets a routed Version skip normalization once its Record
	// was withdrawn or desires another revision; nil never skips.
	Supersession Supersession
	// Parts locates and Streams opens the bytes a Record-scoped content read
	// serves; nil serves none.
	Parts   PartContentReader
	Streams ObjectStreamer
	// Received observes each accepted command that reserved a new revision,
	// by Organization and source namespace (THE-798); nil observes nothing.
	// It must not block: it runs on the request path.
	Received func(organization, sourceNamespace string)
}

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

// LookupEntry names one Record of a batched lookup and, when VersionID is
// set, one of its Versions.
type LookupEntry struct {
	RecordID, VersionID string
}

// LookupResult answers one LookupEntry exactly as Record, then Version, answer
// it: Err is the Record's error, or else the Version's. Version is set only
// when the entry names one and both reads succeed.
type LookupResult struct {
	Record  Record
	Version *Version
	Err     error
}

// lookupReadConcurrency bounds the per-entry reads of one lookup that run at
// the same time: Version artifact groups, and the Record and Version metadata
// reads of a store without batched reads.
const lookupReadConcurrency = 64

// lookupRelationConcurrency bounds the Versions of one lookup resolving their
// Relations at the same time. Each resolution queries the database, so a
// lookup holds at most as many pool connections for them as the per-entry
// reads it replaces did.
const lookupRelationConcurrency = 8

// Lookup reads many entries with the caller's scope and principals, each
// answered as the single Record and Version reads would answer it, through
// the same scope and archive checks. A store with batched reads costs one
// Record and one Version read for the whole lookup; each distinct Corpus's
// archive visibility is read once; and Version Blobs are read concurrently
// through BlobCache. Version metadata is read beside the Records, but no
// Version Blob is read, nor Relation resolved, for an entry whose Record is
// refused or absent. A read that panics answers the entries depending on it
// content_unavailable.
func (s Service) Lookup(ctx context.Context, scope corpus.Scope, entries []LookupEntry) []LookupResult {
	out := make([]LookupResult, len(entries))
	if err := scope.Require(corpus.ActionContentRecord); err != nil {
		for i := range out {
			out[i].Err = err
		}
		return out
	}
	org := scope.Organization
	recordIDs := make([]string, 0, len(entries))
	var refs []VersionRef
	seenRecord, seenRef := map[string]bool{}, map[VersionRef]bool{}
	for _, e := range entries {
		if !seenRecord[e.RecordID] {
			seenRecord[e.RecordID] = true
			recordIDs = append(recordIDs, e.RecordID)
		}
		if ref := (VersionRef{e.RecordID, e.VersionID}); e.VersionID != "" && !seenRef[ref] {
			seenRef[ref] = true
			refs = append(refs, ref)
		}
	}
	versionErr := scope.Require(corpus.ActionContentVersion)
	if versionErr != nil {
		refs = nil
	}
	// The Record and Version metadata reads are independent: they run at once.
	var records map[string]lookupRead[Record]
	var stored map[VersionRef]lookupRead[StoredVersion]
	var wg sync.WaitGroup
	if len(refs) > 0 {
		wg.Go(func() { stored = s.lookupStoredVersions(ctx, org, refs) })
	}
	records, visible := s.lookupRecords(ctx, org, recordIDs)
	wg.Wait()
	for id, r := range records {
		r.value, r.err = scopedRecord(scope, r.value, r.err)
		records[id] = r
	}
	for ref, v := range stored {
		v.value, v.err = scopedVersion(scope, v.value, v.err)
		stored[ref] = v
	}

	// Read only the Corpora whose visibility was not inlined by the Record store.
	corpora := map[string]bool{}
	for _, r := range records {
		if _, known := visible[r.value.Source.CorpusID]; r.err == nil && !known {
			corpora[r.value.Source.CorpusID] = true
		}
	}
	for ref, v := range stored {
		if _, known := visible[v.value.CorpusID]; !known && records[ref.RecordID].err == nil && v.err == nil {
			corpora[v.value.CorpusID] = true
		}
	}
	if len(corpora) > 0 {
		fallback := s.lookupVisibleCorpora(ctx, org, corpora)
		if visible == nil {
			visible = fallback
		} else {
			maps.Copy(visible, fallback)
		}
	}
	recordErr := func(id string) error {
		if r := records[id]; r.err != nil {
			return r.err
		}
		return visible[records[id].value.Source.CorpusID]
	}

	// Versions of readable Records read their Blobs, once per distinct Version.
	versions := map[VersionRef]*lookupRead[Version]{}
	var pending []VersionRef
	for _, ref := range refs {
		if recordErr(ref.RecordID) != nil {
			continue
		}
		v := stored[ref]
		if v.err == nil {
			v.err = visible[v.value.CorpusID]
		}
		versions[ref] = &lookupRead[Version]{err: v.err}
		if v.err == nil {
			pending = append(pending, ref)
		}
	}
	// Resolvers that support lookup-wide batching get one call after all
	// manifests have been verified. Other resolvers keep per-Version outcomes.
	batch, canBatch := s.Relations.(batchRelationResolver)
	relationSlots := make(chan struct{}, lookupRelationConcurrency)
	var resolving sync.WaitGroup
	forEachBounded(len(pending), func(i int) {
		ref := pending[i]
		read := versions[ref]
		defer recoverLookupRead(ctx, "version", &read.err)
		v, manifest, err := s.readVersionArtifacts(ctx, org, stored[ref].value)
		if err != nil {
			read.err = err
			return
		}
		if canBatch || len(manifest.Relations) == 0 {
			read.value = versionWithRelations(ref.RecordID, ref.ID, v, manifest, []ResolvedRelation{})
			return
		}
		resolving.Go(func() {
			defer recoverLookupRead(ctx, "relations", &read.err)
			select {
			case relationSlots <- struct{}{}:
				defer func() { <-relationSlots }()
			case <-ctx.Done():
				read.err = ctx.Err()
				return
			}
			read.value, read.err = s.finishVersion(ctx, scope, ref.RecordID, ref.ID, v, manifest)
		})
	})
	resolving.Wait()
	if canBatch {
		resolveLookupRelations(ctx, scope, batch, pending, versions)
	}

	for i, e := range entries {
		if err := recordErr(e.RecordID); err != nil {
			out[i].Err = err
			continue
		}
		out[i].Record = records[e.RecordID].value
		if e.VersionID == "" {
			continue
		}
		if versionErr != nil {
			out[i] = LookupResult{Err: versionErr}
			continue
		}
		read := versions[VersionRef{e.RecordID, e.VersionID}]
		if read.err != nil {
			out[i] = LookupResult{Err: read.err}
			continue
		}
		v := read.value
		out[i].Version = &v
	}
	return out
}

func resolveLookupRelations(ctx context.Context, scope corpus.Scope, batch batchRelationResolver, refs []VersionRef, versions map[VersionRef]*lookupRead[Version]) {
	var sources [][]Relation
	var related []*lookupRead[Version]
	for _, ref := range refs {
		read := versions[ref]
		if read.err == nil && len(read.value.Manifest.Relations) > 0 {
			sources = append(sources, read.value.Manifest.Relations)
			related = append(related, read)
		}
	}
	if len(sources) == 0 {
		return
	}
	var resolved []RelationRead
	var err error
	func() {
		defer recoverLookupRead(ctx, "relations batch", &err)
		resolved, err = batch.ResolveBatch(ctx, scope, sources)
		if err == nil && len(resolved) != len(sources) {
			err = errors.New("relation resolution incomplete")
		}
	}()
	for i, read := range related {
		read.err = err
		if err != nil {
			continue
		}
		read.err = resolved[i].Err
		if read.err == nil {
			if len(resolved[i].Relations) != len(sources[i]) {
				read.err = errors.New("relation resolution incomplete")
				continue
			}
			read.value.Relations = resolved[i].Relations
		}
	}
}

// lookupRead is the outcome of one read of a lookup.
type lookupRead[T any] struct {
	value T
	err   error
}

// lookupRecords reads the distinct Records ids, in one batch when the store
// can. An absent Record reads corpus.ErrNotFound, as Record does.
func (s Service) lookupRecords(ctx context.Context, org string, ids []string) (map[string]lookupRead[Record], map[string]error) {
	var visible map[string]error
	var read func() (map[string]Record, error)
	if b, ok := s.RecordStore.(lookupRecordReader); ok && s.Corpora != nil {
		read = func() (map[string]Record, error) {
			found, corpora, err := b.LookupRecordsByID(ctx, s.Corpora, org, ids)
			visible = corpora
			return found, err
		}
	} else if b, ok := s.RecordStore.(batchRecordReader); ok {
		read = func() (map[string]Record, error) { return b.RecordsByID(ctx, org, ids) }
	}
	var batch func() (map[string]lookupRead[Record], error)
	if read != nil {
		batch = func() (map[string]lookupRead[Record], error) {
			found, err := read()
			out := make(map[string]lookupRead[Record], len(found))
			for id, r := range found {
				out[id] = lookupRead[Record]{value: r}
			}
			return out, err
		}
	}
	records := lookupMany(ctx, "record", ids, batch, func(id string) (Record, error) {
		return s.RecordStore.Record(ctx, org, id)
	})
	return records, visible
}

// lookupStoredVersions reads the distinct Versions refs, in one batch when the
// store can. An absent Version reads corpus.ErrNotFound, as Version does.
func (s Service) lookupStoredVersions(ctx context.Context, org string, refs []VersionRef) map[VersionRef]lookupRead[StoredVersion] {
	var batch func() (map[VersionRef]lookupRead[StoredVersion], error)
	if b, ok := s.Versions.(batchVersionReader); ok {
		batch = func() (map[VersionRef]lookupRead[StoredVersion], error) {
			found, err := b.VersionsByID(ctx, org, refs)
			out := make(map[VersionRef]lookupRead[StoredVersion], len(found))
			for ref, v := range found {
				out[ref] = lookupRead[StoredVersion]{value: v.Version, err: v.Err}
			}
			return out, err
		}
	}
	return lookupMany(ctx, "version", refs, batch, func(ref VersionRef) (StoredVersion, error) {
		return s.Versions.Version(ctx, org, ref.RecordID, ref.ID)
	})
}

// lookupMany reads the distinct keys with batch when it is set, else with
// single per key on bounded goroutines. A key the batch omits reads
// corpus.ErrNotFound; a failed or panicking batch fails every key, and a
// panicking single read fails its own key, content_unavailable.
func lookupMany[K comparable, V any](ctx context.Context, read string, keys []K, batch func() (map[K]lookupRead[V], error), single func(K) (V, error)) map[K]lookupRead[V] {
	out := make(map[K]lookupRead[V], len(keys))
	if batch != nil {
		var found map[K]lookupRead[V]
		var err error
		func() {
			defer recoverLookupRead(ctx, read+" batch", &err)
			found, err = batch()
		}()
		for _, k := range keys {
			r, ok := found[k]
			switch {
			case err != nil:
				r = lookupRead[V]{err: err}
			case !ok:
				r = lookupRead[V]{err: corpus.ErrNotFound}
			}
			out[k] = r
		}
		return out
	}
	reads := make([]lookupRead[V], len(keys))
	forEachBounded(len(keys), func(i int) {
		defer recoverLookupRead(ctx, read, &reads[i].err)
		reads[i].value, reads[i].err = single(keys[i])
	})
	for i, k := range keys {
		out[k] = reads[i]
	}
	return out
}

// lookupVisibleCorpora reads the archive visibility of each Corpus once, as
// visibleCorpus does: nil when visible.
func (s Service) lookupVisibleCorpora(ctx context.Context, org string, corpora map[string]bool) map[string]error {
	ids := make([]string, 0, len(corpora))
	for id := range corpora {
		ids = append(ids, id)
	}
	errs := make([]error, len(ids))
	forEachBounded(len(ids), func(i int) {
		defer recoverLookupRead(ctx, "corpus", &errs[i])
		errs[i] = s.visibleCorpus(ctx, org, ids[i])
	})
	out := make(map[string]error, len(ids))
	for i, id := range ids {
		out[id] = errs[i]
	}
	return out
}

// forEachBounded runs f(0..n-1) on at most lookupReadConcurrency goroutines
// and waits for all of them.
func forEachBounded(n int, f func(int)) {
	if n == 1 {
		f(0)
		return
	}
	next := make(chan int)
	var wg sync.WaitGroup
	for range min(lookupReadConcurrency, n) {
		wg.Go(func() {
			for i := range next {
				f(i)
			}
		})
	}
	for i := range n {
		next <- i
	}
	close(next)
	wg.Wait()
}

// recoverLookupRead turns a panicking lookup read into content_unavailable:
// no net/http recovery reaches a lookup's read goroutines. Only the panic's
// type and stack are logged, never its value, which may quote Record
// identifiers, content or credentials.
func recoverLookupRead(ctx context.Context, read string, err *error) {
	if r := recover(); r != nil {
		slog.ErrorContext(ctx, "record lookup read panicked",
			"component", "lookup",
			"read", read,
			"panic_type", fmt.Sprintf("%T", r),
			"stack", string(debug.Stack()),
		)
		*err = publicerr.ContentUnavailable
	}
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

// ManifestFor returns the canonical Manifest an accepted Command publishes. An
// inline text or Blob leaf normalizes to the single body Part contract. A
// routed Blob, still a verified reference after acceptance, is described by
// its single source Blob Part: that is the Version identity digest input,
// while publication uses the durable normalizer output instead.
func ManifestFor(c Command) Manifest {
	if c.Content.Kind == "blob" {
		// Companions are submitted input too: they belong to the identity.
		return Manifest{Kind: "manifest", Parts: append([]Part{{Key: "source", Role: "source", Content: c.Content}}, c.Companions...)}
	}
	if c.Manifest != nil {
		m := *c.Manifest
		if m.Kind == "" {
			m.Kind = "manifest"
		}
		return m
	}
	return Manifest{Kind: "manifest", Parts: []Part{{Key: "body", Role: "body", Content: Text{Kind: "text", Text: c.Content.Text}}}}
}

// NormalizedText is the source-faithful concatenation of text Parts used as the
// canonical Version text pointer. It does not replace per-Part coordinates.
func NormalizedText(m Manifest) string {
	return normalizedText(m, nil)
}

func normalizedText(m Manifest, addPart func(Part, int64, int64)) string {
	var b strings.Builder
	b.Grow(normalizedLen(m))
	writeNormalized(&b, m, addPart)
	return b.String()
}

// normalizedBytes is []byte(normalizedText(m, addPart)) built in a single
// exactly sized buffer.
func normalizedBytes(m Manifest, addPart func(Part, int64, int64)) []byte {
	b := bytes.NewBuffer(make([]byte, 0, normalizedLen(m)))
	writeNormalized(b, m, addPart)
	return b.Bytes()
}

// normalizedLen is the byte length of the normalized text of m.
func normalizedLen(m Manifest) int {
	n, written := 0, false
	for _, p := range m.Parts {
		if p.Content.Kind != "text" {
			continue
		}
		if written {
			n++
		}
		n += len(p.Content.Text)
		written = true
	}
	return n
}

func writeNormalized(b interface {
	io.ByteWriter
	io.StringWriter
	Len() int
}, m Manifest, addPart func(Part, int64, int64)) {
	written := false
	for _, p := range m.Parts {
		if p.Content.Kind != "text" {
			continue
		}
		if written {
			_ = b.WriteByte('\n')
		}
		if addPart != nil {
			addPart(p, int64(b.Len()), int64(len(p.Content.Text)))
		}
		_, _ = b.WriteString(p.Content.Text)
		written = true
	}
}

// resolveBlob verifies and reads a same-Organization text Blob's immutable bytes.
func (s Service) resolveBlob(ctx context.Context, org string, ref Text) ([]byte, error) {
	if s.BlobSource == nil || s.Blobs == nil || ref.BlobID == "" || ref.MediaType == "" {
		return nil, ErrUnverifiedBlob
	}
	if !strings.HasPrefix(strings.ToLower(ref.MediaType), "text/") {
		return nil, ErrUnverifiedBlob
	}
	verified, err := s.BlobSource.VerifiedBlob(ctx, org, ref.BlobID)
	if err != nil && !errors.Is(err, ErrUnverifiedBlob) {
		return nil, err
	}
	if err != nil || verified.MediaType != ref.MediaType {
		return nil, ErrUnverifiedBlob
	}
	if verified.Blob.Size < 1 || verified.Blob.Size > maxCanonicalBlobBytes {
		return nil, ErrUnsupported
	}
	data, err := s.Blobs.Read(ctx, verified.Blob)
	if err != nil {
		return nil, err
	}
	// The referenced object must still be the verified bytes; possession of a
	// Blob ID never authorizes altered content.
	if int64(len(data)) != verified.Blob.Size || Hash(data) != verified.Blob.SHA256 {
		return nil, ErrUnverifiedBlob
	}
	if !ValidText(string(data)) {
		return nil, ErrInvalid
	}
	return data, nil
}
func Digest(c Command) string {
	b, _ := json.Marshal(struct {
		Manifest   Manifest   `json:"manifest"`
		Extensions Extensions `json:"extensions,omitempty"`
	}{Manifest: ManifestFor(c), Extensions: c.Extensions})
	return Hash(b)
}
func Hash(b []byte) string { sum := sha256.Sum256(b); return hex.EncodeToString(sum[:]) }

// StableID returns prefix + "_" + hex(SHA-256(json.Marshal(values))). The JSON
// array is encoded directly (byte-for-byte identical to encoding/json, which
// the parity tests pin) into a stack buffer and the identifier is formatted in
// a single allocation.
func StableID(prefix string, values ...string) string {
	var stack [512]byte
	sum := sha256.Sum256(appendStableJSON(stack[:0], values))
	var b strings.Builder
	b.Grow(len(prefix) + 1 + 2*sha256.Size)
	b.WriteString(prefix)
	b.WriteByte('_')
	var digest [2 * sha256.Size]byte
	hex.Encode(digest[:], sum[:])
	b.Write(digest[:])
	return b.String()
}

// appendStableJSON appends json.Marshal(values) for a []string: null for nil,
// otherwise an array of strings escaped exactly as encoding/json does with
// HTML escaping enabled.
func appendStableJSON(dst []byte, values []string) []byte {
	if values == nil {
		return append(dst, "null"...)
	}
	dst = append(dst, '[')
	for i, v := range values {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = appendJSONString(dst, v)
	}
	return append(dst, ']')
}

const lowerHex = "0123456789abcdef"

// jsonInvalidUTF8 is what encoding/json writes for each invalid UTF-8 byte: a
// raw U+FFFD under the jsonv2-backed encoder (the Go 1.27 default) or the
// escape \ufffd under the legacy v1 encoder. Probing once keeps StableID
// byte-identical to json.Marshal under either GOEXPERIMENT setting.
var jsonInvalidUTF8 = func() string {
	b, err := json.Marshal("\xff")
	if err != nil || len(b) < 2 {
		return "\ufffd"
	}
	return string(b[1 : len(b)-1])
}()

// appendJSONString mirrors encoding/json's string encoder (escapeHTML=true):
// ", \\ and \b \f \n \r \t use short escapes, other control bytes and <>&
// use \u00XX, invalid UTF-8 bytes become U+FFFD (see jsonInvalidUTF8), and
// U+2028/U+2029 are escaped.
func appendJSONString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		if c := s[i]; c < utf8.RuneSelf {
			if c >= 0x20 && c != '"' && c != '\\' && c != '<' && c != '>' && c != '&' {
				i++
				continue
			}
			dst = append(dst, s[start:i]...)
			switch c {
			case '\\', '"':
				dst = append(dst, '\\', c)
			case '\b':
				dst = append(dst, '\\', 'b')
			case '\f':
				dst = append(dst, '\\', 'f')
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				dst = append(dst, '\\', 'u', '0', '0', lowerHex[c>>4], lowerHex[c&0xF])
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			dst = append(dst, s[start:i]...)
			dst = append(dst, jsonInvalidUTF8...)
			i++
			start = i
			continue
		}
		if r == '\u2028' || r == '\u2029' {
			dst = append(dst, s[start:i]...)
			dst = append(dst, '\\', 'u', '2', '0', '2', lowerHex[r&0xF])
			i += size
			start = i
			continue
		}
		i += size
	}
	dst = append(dst, s[start:]...)
	return append(dst, '"')
}

// NewerPosition reports whether incoming >= existing as base-10 integers of
// arbitrary precision; an empty position always loses to nothing. Well-formed
// positions ([+-]?[0-9]+) are compared directly on their digits without
// allocating; anything else keeps the historical math/big behavior exactly.
func NewerPosition(incoming, existing string) bool {
	if incoming == "" || existing == "" {
		return true
	}
	aNeg, aMag, aOK := decimalPosition(incoming)
	bNeg, bMag, bOK := decimalPosition(existing)
	if !aOK || !bOK {
		return newerPositionBig(incoming, existing)
	}
	return compareDecimal(aNeg, aMag, bNeg, bMag) >= 0
}

func newerPositionBig(incoming, existing string) bool {
	a, _ := new(big.Int).SetString(incoming, 10)
	b, _ := new(big.Int).SetString(existing, 10)
	return a.Cmp(b) >= 0
}

// decimalPosition splits a signed base-10 integer into its sign and magnitude
// without leading zeros (zero has an empty magnitude and is never negative).
func decimalPosition(s string) (neg bool, mag string, ok bool) {
	switch s[0] {
	case '-':
		neg, s = true, s[1:]
	case '+':
		s = s[1:]
	}
	if s == "" {
		return false, "", false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false, "", false
		}
	}
	for len(s) > 0 && s[0] == '0' {
		s = s[1:]
	}
	return neg && s != "", s, true
}

// compareDecimal compares two sign/magnitude decimals like big.Int.Cmp.
func compareDecimal(aNeg bool, a string, bNeg bool, b string) int {
	if aNeg != bNeg {
		if aNeg {
			return -1
		}
		return 1
	}
	r := 0
	switch {
	case len(a) != len(b):
		r = 1
		if len(a) < len(b) {
			r = -1
		}
	default:
		r = strings.Compare(a, b)
	}
	if aNeg {
		r = -r
	}
	return r
}

// Stage1Normalization holds the materialization inputs and durable outcome
// for one execution of the batched processor.
type Stage1Normalization struct {
	Work     Work
	Pending  bool
	Outcome  *Normalized
	Manifest []byte
	Running  bool
}

// ReceiptProgress uses a replay-safe update when the repository supports one.
func (s Service) ReceiptProgress(ctx context.Context, org, id, state, code string) error {
	return GuardReceiptProgress(s.Materialization).Progress(ctx, org, id, state, code)
}

type guardedReceiptProgress struct {
	MaterializationStore
	progress func(context.Context, string, string, string, string) error
}

func (s guardedReceiptProgress) Progress(ctx context.Context, org, id, state, code string) error {
	return s.progress(ctx, org, id, state, code)
}

// GuardReceiptProgress also supplies the guarded writer to prepared publication.
func GuardReceiptProgress(store MaterializationStore) MaterializationStore {
	if distinct, ok := store.(interface {
		ProgressIfChanged(context.Context, string, string, string, string) error
	}); ok {
		return guardedReceiptProgress{MaterializationStore: store, progress: distinct.ProgressIfChanged}
	}
	return store
}

// Materialize performs I/O outside publication's canonical transaction.
func (s Service) Materialize(ctx context.Context, org, receiptID string) error {
	return s.MaterializeStage1(ctx, org, receiptID, nil)
}

// MaterializeStage1 retains Work when inline normalization is needed.
func (s Service) MaterializeStage1(ctx context.Context, org, receiptID string, stage *Stage1Normalization) error {
	var work Work
	var reads *Stage1Reads
	if stage != nil {
		stage.Pending = false
	}
	if stage != nil && stage.Outcome != nil {
		work = stage.Work
		var done bool
		var err error
		if store, ok := s.Materialization.(interface {
			Stage1Resolved(context.Context, string, string) (bool, error)
		}); ok {
			done, err = store.Stage1Resolved(ctx, org, receiptID)
		} else {
			_, done, err = s.Materialization.Work(ctx, org, receiptID)
		}
		if err != nil || done {
			return err
		}
	} else {
		var done bool
		var err error
		work, done, reads, err = s.loadMaterialization(ctx, org, receiptID, stage != nil)
		if err != nil || done {
			return err
		}
	}

	routed := work.Command.Content.Kind == "blob"
	stageRouted := stage != nil && routed
	if !stageRouted {
		if err := s.ReceiptProgress(ctx, org, receiptID, "running", ""); err != nil {
			return err
		}
	}
	routedOutput := routedPublication{manifest: ManifestFor(work.Command)}
	if routed {
		var err error
		routedOutput, err = s.routedManifest(ctx, &work, reads, stage)
		if errors.Is(err, errWithdrawn) {
			// The canonical transaction resolves a withdrawn Record as a
			// conflict without reading any object.
			return s.publishMaterialized(ctx, org, receiptID, work, Publication{})
		}
		if err != nil {
			code := "blob_verification_unavailable"
			if errors.Is(err, ErrNormalizationPending) {
				if stageRouted && s.Normalizations != nil {
					stage.Work, stage.Pending = work, true
					return err
				}
				code = "normalization_pending"
			}
			_ = s.ReceiptProgress(ctx, org, receiptID, "retrying", code)
			return err
		}
	}
	if stageRouted && !stage.Running {
		if err := s.ReceiptProgress(ctx, org, receiptID, "running", ""); err != nil {
			return err
		}
	}
	publication, err := s.objectsWithManifest(ctx, org, routedOutput.manifest, routedOutput.persisted)
	if err != nil {
		_ = s.ReceiptProgress(ctx, org, receiptID, "retrying", "blob_verification_unavailable")
		return err
	}
	publication.Quarantine = routedOutput.quarantine
	publication.withMedia(routedOutput.media)
	return s.publishMaterialized(ctx, org, receiptID, work, publication)
}

func (s Service) publishMaterialized(ctx context.Context, org, receiptID string, work Work, publication Publication) error {
	if err := s.Materialization.Publish(ctx, work, publication); err != nil {
		_ = s.ReceiptProgress(ctx, org, receiptID, "retrying", "publication_unavailable")
		return errors.New("canonical transaction unavailable")
	}
	return nil
}

// objects stores the immutable objects a publication of manifest references:
// its Manifest and the normalized text object shared by its text Parts.
// Blob Parts remain references to their independently verified source objects.
func (s Service) objects(ctx context.Context, org string, manifest Manifest) (Publication, error) {
	return s.objectsWithManifest(ctx, org, manifest, Blob{})
}

func (s Service) objectsWithManifest(ctx context.Context, org string, manifest Manifest, persisted Blob) (Publication, error) {
	var publication Publication
	text := normalizedBytes(manifest, func(part Part, offset, length int64) {
		publication.Parts = append(publication.Parts, PartBlob{
			Key: part.Key, Role: part.Role, Pack: PackRange{Offset: &offset, Length: &length},
		})
	})
	manifestBlob := persisted
	var manifestErr error
	manifestStored := make(chan struct{})
	if manifestBlob.Key != "" {
		close(manifestStored)
	} else {
		manifestBytes, err := json.Marshal(manifest)
		if err != nil {
			return Publication{}, err
		}
		// The two objects are independent; report a text failure first.
		go func() {
			defer close(manifestStored)
			manifestBlob, manifestErr = s.Blobs.Put(ctx, org, manifestBytes)
		}()
	}
	normalized, err := s.Blobs.Put(ctx, org, text)
	<-manifestStored
	if err != nil {
		return Publication{}, errors.New("canonical text publication unavailable")
	}
	if manifestErr != nil {
		return Publication{}, errors.New("canonical manifest publication unavailable")
	}
	publication.Normalized, publication.Manifest = normalized, manifestBlob
	for i := range publication.Parts {
		publication.Parts[i].Blob = normalized
	}
	publication.BlobParts = blobParts(manifest)
	return publication, nil
}

// ErrRepublicationWithdrawn reports a Record withdrawn before a quarantined
// Version could be published again.
var ErrRepublicationWithdrawn = errors.New("record withdrawn")

// Republication decides again what a Version published quarantined at
// either stage publishes, from its normalization outcome recorded since:
// the objects of the normalized (or fallback) Manifest with the Work carrying
// its provenance and extensions, or, when normalization failed again or the
// Version can no longer be normalized, the reason it stays quarantined. It
// never writes the Version; it is ErrNormalizationPending while no outcome is
// recorded and ErrRepublicationWithdrawn for a withdrawn Record.
func (s Service) Republication(ctx context.Context, org, receiptID string) (Work, Publication, *Diagnostic, error) {
	work, _, err := s.Materialization.Work(ctx, org, receiptID)
	if err != nil {
		return work, Publication{}, nil, err
	}
	if work.Command.Content.Kind != "blob" {
		return work, Publication{}, nil, fmt.Errorf("%w: the Version was not published from a Blob", ErrInvalid)
	}
	output, err := s.routedManifest(ctx, &work, nil, nil)
	switch {
	case errors.Is(err, errWithdrawn):
		return work, Publication{}, nil, ErrRepublicationWithdrawn
	case err != nil:
		return work, Publication{}, nil, err
	case output.quarantine != nil:
		return work, Publication{}, output.quarantine, nil
	}
	publication, err := s.objectsWithManifest(ctx, org, output.manifest, output.persisted)
	publication.withMedia(output.media)
	return work, publication, nil, err
}

// Dispatch names one accepted command that still needs a durable workflow start.
type Dispatch struct{ Organization, ReceiptID, TraceContext string }

// DispatchBatch is an immutable, durable group of receipt intents. Its ID
// survives a lost workflow-start acknowledgement and worker restarts.
type DispatchBatch struct {
	ID        string
	WorkQueue string `json:",omitempty"`
	Receipts  []Dispatch
}

var ErrNoDispatch = errors.New("no_pending_dispatch")

// NormalizerRoutes reports whether a Blob media type is routed to an external
// normalizer.
type NormalizerRoutes interface {
	Routed(ctx context.Context, mediaType string) bool
}

// Supersession reports, before any external normalization, whether a Record
// was withdrawn or whether a Version can no longer become current because the
// Record desires another accepted revision.
type Supersession interface {
	Superseded(ctx context.Context, org, recordID, versionID string) (withdrawn, superseded bool, err error)
}

// Normalization is the bounded provenance of one external normalization,
// published as the Version's provenance.normalization. producer and
// producer_version keep naming the acquirer.
type Normalization struct {
	PluginID       string `json:"plugin_id"`
	PluginVersion  string `json:"plugin_version"`
	PluginAPI      string `json:"plugin_api"`
	Contribution   string `json:"contribution"`
	InvocationID   string `json:"invocation_id,omitempty"`
	IdempotencyKey string `json:"idempotency_key"`
	InputSHA256    string `json:"input_sha256"`
	// Fallback is set when an optional route's plugin failed and the built-in
	// text path produced the published Manifest; InvocationID then names the
	// failed invocation.
	Fallback *NormalizationFallback `json:"fallback,omitempty"`
}

// NormalizationFallback is the failure an optional route fell back from.
type NormalizationFallback struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Normalization outcomes.
const (
	// OutcomeNormalized publishes the plugin's validated Manifest.
	OutcomeNormalized = "normalized"
	// OutcomeFallback publishes the built-in text path's Manifest after
	// an optional route failed.
	OutcomeFallback = "fallback"
	// OutcomeFailed publishes nothing from the plugin: the Version is
	// published quarantined with its submitted input Manifest.
	OutcomeFailed = "failed"
)

// NormalizationFailure is the structured reason of a failed or fallen-back
// normalization.
type NormalizationFailure struct {
	Code      string
	Message   string
	Retryable bool
	// Plan is the Pipeline Plan of work stopped because its normalizer left
	// the active plan and stayed unreachable.
	Plan string
}

// NormalizationConflict records a divergent output for the recorded
// idempotency key. It never replaces the recorded Manifest.
type NormalizationConflict struct {
	InvocationID   string
	ManifestSHA256 string
}

// Normalized is the durable outcome of one Record Version's external
// normalization: its Manifest object (none when failed), its provenance, the
// extensions it produced, and the failure or conflict it records.
type Normalized struct {
	// Outcome is one of the Outcome* values; empty means normalized.
	Outcome     string
	Manifest    Blob
	Provenance  Normalization
	InputBlobID string
	// Extensions are the top-level extensions the plugin produced in its own
	// declared namespaces, published beside the submitted ones.
	Extensions Extensions
	Failure    *NormalizationFailure
	Conflict   *NormalizationConflict
	// Media is what the normalizer produced beside its Manifest, verified
	// and stored by the engine; nil for a fallback or a failure. It is kept
	// in its own column, never in the compact outcome object.
	Media *NormalizedMedia `json:"-"`
}

// Failed reports whether nothing from the plugin may be published.
func (n Normalized) Failed() bool { return n.Outcome == OutcomeFailed }

// Diagnostics are the public diagnostics a normalization outcome contributes
// to its Version: the failure it quarantined or fell back from, and a recorded
// conflict.
func (n Normalized) Diagnostics() []Diagnostic {
	var out []Diagnostic
	p := n.Provenance
	if n.Failure != nil {
		d := Diagnostic{Code: n.Failure.Code, Message: n.Failure.Message, Retryable: n.Failure.Retryable, Plugin: p.PluginID, Contribution: p.Contribution, InvocationID: p.InvocationID}
		if n.Failure.Plan != "" {
			d.Plan, d.PluginVersion = n.Failure.Plan, p.PluginVersion
		}
		out = append(out, d)
	}
	if n.Conflict != nil {
		out = append(out, Diagnostic{Code: CodeNormalizerConflict, Message: "A later invocation with the same idempotency key returned a different output; the recorded output was kept.", Plugin: p.PluginID, Contribution: p.Contribution, InvocationID: n.Conflict.InvocationID})
	}
	return out
}

// Codes of normalization outcomes that do not come from a plugin answer.
const (
	CodeNormalizerConflict      = "normalizer_conflict"
	CodeNormalizerUnrouted      = "normalizer_unrouted"
	CodeNormalizationSuperseded = "normalization_superseded"
)

// NormalizationStore reads the durable normalization outcome of a Record Version.
type NormalizationStore interface {
	Normalized(ctx context.Context, org, versionID string) (Normalized, bool, error)
}

// ErrNormalizationPending means a routed Version has no durable normalization
// outcome yet; publication retries after normalization.
var ErrNormalizationPending = errors.New("normalization_pending")

// ErrNormalizationRoundsExceeded reports a routed receipt that still has no
// outcome after the bounded inline normalization rounds.
var ErrNormalizationRoundsExceeded = errors.New("normalization recorded no outcome")

// RunNormalizationRounds retries materialization after a normalizer records
// an outcome. Both inline processing and older worker steps use this cap.
func RunNormalizationRounds(ctx context.Context, maxRounds int, run func(int) error, normalize func() error) error {
	for round := 0; ; round++ {
		err := run(round)
		if !errors.Is(err, ErrNormalizationPending) {
			return err
		}
		if round >= maxRounds {
			return ErrNormalizationRoundsExceeded
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := normalize(); err != nil {
			return err
		}
	}
}

var errWithdrawn = errors.New("record withdrawn")

// BuiltinManifest is the built-in text path's Manifest for a text Blob: one
// body Part holding the verified bytes, exactly as an unrouted text Blob is
// accepted. It fails with ErrUnverifiedBlob, ErrUnsupported or ErrInvalid when
// the built-in path cannot take the Blob.
func (s Service) BuiltinManifest(ctx context.Context, org string, ref Text) (Manifest, error) {
	data, err := s.resolveBlob(ctx, org, ref)
	if err != nil {
		return Manifest{}, err
	}
	return ManifestFor(Command{Content: Text{Kind: "text", Text: string(data)}}), nil
}

// BuiltinRefusal reports whether err is the built-in text path refusing a
// Blob's bytes, as opposed to an outage.
func BuiltinRefusal(err error) bool {
	return errors.Is(err, ErrUnverifiedBlob) || errors.Is(err, ErrUnsupported) || errors.Is(err, ErrInvalid)
}

type routedPublication struct {
	manifest   Manifest
	media      *NormalizedMedia
	quarantine *Diagnostic
	persisted  Blob
}

// Stage1NormalizationReads lets a durable store batch the reads whose keys
// are already available on Work.
type Stage1NormalizationReads interface {
	LoadStage1(context.Context, string, string, MaterializationStore, Supersession, BlobSource) (Work, bool, *Stage1Reads, bool, error)
	Stage1Reads(context.Context, Work, Supersession, BlobSource) (Stage1Reads, bool, error)
}

type Stage1Reads struct {
	Outcome                                Normalized
	OutcomeErr                             error
	Found, Resolved, Withdrawn, Superseded bool
	Input                                  VerifiedBlob
	InputErr                               error
}

// Stage1Reads rechecks durable eligibility at the normalization step boundary.
// The accepted Work is immutable; receipt state, outcome and desired revision
// may have changed since the first materialization step.
func (s Service) Stage1Reads(ctx context.Context, work Work) (Stage1Reads, bool, error) {
	store, ok := s.Normalizations.(Stage1NormalizationReads)
	if !ok {
		return Stage1Reads{}, false, nil
	}
	return store.Stage1Reads(ctx, work, s.Supersession, s.BlobSource)
}

func (s Service) loadMaterialization(ctx context.Context, org, id string, stage1 bool) (Work, bool, *Stage1Reads, error) {
	if store, ok := s.Normalizations.(Stage1NormalizationReads); ok && stage1 {
		work, done, reads, handled, err := store.LoadStage1(ctx, org, id, s.Materialization, s.Supersession, s.BlobSource)
		if handled || err != nil {
			return work, done, reads, err
		}
	}
	work, done, err := s.Materialization.Work(ctx, org, id)
	return work, done, nil, err
}

// routedManifest uses the durable outcome first, retaining provenance and
// extensions on Work. Pending work can move directly to normalization.
func (s Service) routedManifest(ctx context.Context, work *Work, loaded *Stage1Reads, stage *Stage1Normalization) (routedPublication, error) {
	if stage != nil && stage.Outcome != nil {
		return s.manifestFromOutcome(ctx, work, *stage.Outcome, stage.Manifest)
	}
	if s.Normalizations == nil {
		return routedPublication{}, ErrNormalizationPending
	}
	var reads Stage1Reads
	if loaded != nil {
		reads = *loaded
		if reads.OutcomeErr != nil {
			return routedPublication{}, reads.OutcomeErr
		}
	} else {
		var err error
		reads.Outcome, reads.Found, err = s.Normalizations.Normalized(ctx, work.Organization, work.VersionID)
		if err != nil {
			return routedPublication{}, err
		}
		if !reads.Found && s.Supersession != nil {
			reads.Withdrawn, reads.Superseded, err = s.Supersession.Superseded(ctx, work.Organization, work.RecordID, work.VersionID)
			if err != nil {
				return routedPublication{}, err
			}
		}
	}
	if reads.Found {
		return s.manifestFromOutcome(ctx, work, reads.Outcome, nil)
	}
	return s.manifestWithoutOutcome(ctx, work, reads.Withdrawn, reads.Superseded)
}

func (s Service) manifestFromOutcome(ctx context.Context, work *Work, n Normalized, raw []byte) (routedPublication, error) {
	if n.Failed() {
		diagnostics := n.Diagnostics()
		return routedPublication{manifest: ManifestFor(work.Command), quarantine: &diagnostics[0]}, nil
	}
	// A concurrent writer may have won SaveNormalized. Reuse the bytes
	// only when they verify against the durable outcome's identity.
	if raw == nil || int64(len(raw)) != n.Manifest.Size || Hash(raw) != n.Manifest.SHA256 {
		var err error
		raw, err = s.Blobs.Read(ctx, n.Manifest)
		if err != nil {
			return routedPublication{}, err
		}
	}
	m, err := decodeNormalizedManifest(work, n, raw)
	if err != nil {
		return routedPublication{}, err
	}
	// Legacy manifests may differ from the canonical encoding that
	// publication has always written. Preserve that encoding on replay.
	canonical, err := json.Marshal(m)
	if err != nil {
		return routedPublication{}, err
	}
	out := routedPublication{manifest: m, media: n.Media}
	if bytes.Equal(canonical, raw) {
		out.persisted = n.Manifest
	}
	return out, nil
}

func (s Service) manifestWithoutOutcome(ctx context.Context, work *Work, withdrawn, superseded bool) (routedPublication, error) {
	c := work.Command
	switch {
	case withdrawn:
		return routedPublication{}, errWithdrawn
	case superseded:
		return routedPublication{manifest: ManifestFor(c), quarantine: &Diagnostic{Code: CodeNormalizationSuperseded, Message: "A newer revision of the Record was accepted before this Version was normalized; the normalizer was not invoked."}}, nil
	case s.Routes != nil && s.Routes.Routed(ctx, c.Content.MediaType):
		return routedPublication{}, ErrNormalizationPending
	}
	// The route was removed after acceptance.
	m, err := s.BuiltinManifest(ctx, work.Organization, c.Content)
	if BuiltinRefusal(err) {
		return routedPublication{manifest: ManifestFor(c), quarantine: &Diagnostic{Code: CodeNormalizerUnrouted, Message: fmt.Sprintf("No normalizer route handles %q any more and the built-in text path cannot read this Blob.", c.Content.MediaType)}}, nil
	}
	if err != nil {
		return routedPublication{}, err
	}
	// The built-in path describes no Companion: each is published bare.
	companions, err := s.StillVerifiedCompanions(ctx, work.Organization, c.Companions)
	m.Parts = append(m.Parts, companions...)
	return routedPublication{manifest: m}, err
}

// decodeNormalizedManifest applies recorded normalization metadata to Work.
func decodeNormalizedManifest(work *Work, n Normalized, data []byte) (Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return Manifest{}, fmt.Errorf("normalized manifest: %w", ErrArtifactCorrupt)
	}
	raw, err := json.Marshal(n.Provenance)
	if err != nil {
		return Manifest{}, err
	}
	var normalization map[string]any
	if err = json.Unmarshal(raw, &normalization); err != nil {
		return Manifest{}, err
	}
	provenance := make(map[string]any, len(work.Command.Provenance)+1)
	for k, v := range work.Command.Provenance {
		provenance[k] = v
	}
	provenance["normalization"] = normalization
	work.Command.Provenance = provenance
	if len(n.Extensions) > 0 {
		// Common metadata is shared by acquirers and normalizers. Overlay only
		// the fields supplied by normalization, preserving the source's other
		// values without mutating the accepted command.
		extensions := make(Extensions, len(work.Command.Extensions)+len(n.Extensions))
		for ns, ext := range work.Command.Extensions {
			extensions[ns] = ext
		}
		for ns, ext := range n.Extensions {
			if ns == CommonMetadataNamespace {
				data := make(map[string]any)
				for key, value := range extensions[ns].Data {
					data[key] = value
				}
				for key, value := range ext.Data {
					data[key] = value
				}
				ext.Data = data
			}
			extensions[ns] = ext
		}
		work.Command.Extensions = extensions
	}
	return m, nil
}
