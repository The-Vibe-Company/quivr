// Package content owns durable acceptance and immutable Version publication.
package content

import (
	"context"
	"errors"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/publicerr"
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
