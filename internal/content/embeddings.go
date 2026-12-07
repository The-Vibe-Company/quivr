package content

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"
)

// VectorSpace is a registered vector space: ID is its identity (for a
// plugin space, "<space id>@<space version>"), Manifest its immutable
// description, Dimensions the vector size (0 leaves the size unchecked).
type VectorSpace struct {
	ID         string
	Manifest   json.RawMessage
	Dimensions int
}

// MaxDimensions bounds any vector the engine stores.
const MaxDimensions = 4096

// Space roles of the registry: served spaces answer search, evaluation spaces
// are indexed and compared but never served, retired spaces are no longer
// written to new generations.
const (
	SpaceServed     = "served"
	SpaceEvaluation = "evaluation"
	SpaceRetired    = "retired"
)

// RegisteredSpace is one entry of the vector space registry: the space, its
// owner (an ingestion plugin, or the engine itself when OwnerPluginID is
// empty), its description and its role in this deployment.
type RegisteredSpace struct {
	VectorSpace
	// Name and Version are the declared space id and version.
	Name, Version                     string
	OwnerPluginID, OwnerPluginVersion string
	Model, Metric                     string
	Indexes, QueryModalities          []string
	Role                              string
	// Index is how the search index stores the space's vectors in
	// generations built from now on; nil records no setting.
	Index *VectorIndex
}

// Quantizations of a vector index: 8-bit, centered 4-bit, or 1-bit
// rotational quantization, or full-precision vectors only.
const (
	QuantizationRQ8  = "rq-8"
	QuantizationRQ4  = "rq-4"
	QuantizationRQ1  = "rq-1"
	QuantizationNone = "none"
)

// MaxVectorIndexEF bounds HNSW query-time ef and its dynamic settings.
const MaxVectorIndexEF = 4096

// These defaults match the HNSW query settings in Weaviate.
const (
	DefaultDynamicEFMin    = 100
	DefaultDynamicEFMax    = 500
	DefaultDynamicEFFactor = 8
)

// VectorIndex is how the search index stores one space's vectors: an HNSW
// graph over vectors compressed by Quantization. A compressed index keeps
// the full-precision vectors on disk. A rescore limit of -1 rescores the whole
// candidate shortlist. Zero disables RQ-8 and RQ-4 rescoring or uses the historical
// RQ-1 rescore default. EF sets HNSW query-time ef. Zero uses
// the index default and -1 selects dynamic ef. DynamicEFMin, DynamicEFMax,
// and DynamicEFFactor configure how Weaviate derives ef from the query limit.
// Zero uses the index default for each dynamic setting.
type VectorIndex struct {
	Quantization    string `json:"quantization"`
	RescoreLimit    int    `json:"rescore_limit,omitempty"`
	EF              int    `json:"ef,omitempty"`
	DynamicEFMin    int    `json:"dynamic_ef_min,omitempty"`
	DynamicEFMax    int    `json:"dynamic_ef_max,omitempty"`
	DynamicEFFactor int    `json:"dynamic_ef_factor,omitempty"`
	// InitialRescoreLimit is the fallback for creating a graph after its
	// deployment changes quantization. Older generations use RescoreLimit
	// for that fallback and for their historical named-vector identity.
	InitialRescoreLimit int `json:"initial_rescore_limit,omitempty"`
}

// DefaultVectorIndex compresses vectors to 8 bits and enables automatic
// full-precision rescoring.
var DefaultVectorIndex = VectorIndex{Quantization: QuantizationRQ8, RescoreLimit: -1}

// Validate checks quantization, rescoring, and HNSW query settings.
func (x VectorIndex) Validate() error {
	switch x.Quantization {
	case QuantizationRQ8, QuantizationRQ4, QuantizationRQ1, QuantizationNone:
	default:
		return fmt.Errorf("quantization must be %s, %s, %s or %s", QuantizationRQ8, QuantizationRQ4, QuantizationRQ1, QuantizationNone)
	}
	if x.RescoreLimit < -1 {
		return errors.New("rescore_limit must be -1 (automatic), 0, or positive")
	}
	if x.RescoreLimit != 0 && x.Quantization == QuantizationNone {
		return errors.New("rescore_limit needs a quantization to rescore")
	}
	if x.EF < -1 || x.EF > MaxVectorIndexEF {
		return fmt.Errorf("ef must be -1 (dynamic), 0 (default), or between 1 and %d", MaxVectorIndexEF)
	}
	for _, setting := range []struct {
		key   string
		value int
	}{
		{"dynamic_ef_min", x.DynamicEFMin},
		{"dynamic_ef_max", x.DynamicEFMax},
		{"dynamic_ef_factor", x.DynamicEFFactor},
	} {
		if setting.value < 0 || setting.value > MaxVectorIndexEF {
			return fmt.Errorf("%s must be 0 (default) or between 1 and %d", setting.key, MaxVectorIndexEF)
		}
	}
	minEF, maxEF := x.DynamicEFMin, x.DynamicEFMax
	if minEF == 0 {
		minEF = DefaultDynamicEFMin
	}
	if maxEF == 0 {
		maxEF = DefaultDynamicEFMax
	}
	if minEF > maxEF {
		return errors.New("dynamic_ef_min must be less than or equal to dynamic_ef_max")
	}
	return nil
}

type Embedding struct {
	ID             string         `json:"embedding_artifact_id"`
	DerivationID   string         `json:"derivation_id"`
	Organization   string         `json:"organization_id"`
	CorpusID       string         `json:"corpus_id"`
	VersionID      string         `json:"version_id"`
	SegmentID      string         `json:"segment_id"`
	PartKey        string         `json:"part_key"`
	SegmentationID string         `json:"segmentation_id"`
	Recipe         string         `json:"segmentation_recipe"`
	SourceSHA      string         `json:"normalized_content_sha256"`
	SliceSHA       string         `json:"slice_sha256"`
	InputSHA       string         `json:"input_sha256"`
	InputBytes     int            `json:"input_bytes"`
	SpaceID        string         `json:"vector_space_id"`
	Producer       string         `json:"producer"`
	Payload        Blob           `json:"payload"`
	Manifest       Blob           `json:"manifest"`
	File           *EmbeddingFile `json:"vector_file,omitempty"`
	Ordinal        int            `json:"vector_ordinal,omitempty"`
}
type EmbeddingRepository interface {
	EmbeddingFileRepository
	EnrichmentProgress(context.Context, string, string, string, string) error
	// CountEnrichmentTimeout records that an enrichment call for a Version
	// ended at the plugin's deadline and returns how many have.
	CountEnrichmentTimeout(ctx context.Context, org, versionID string) (int, error)
	// BlockEnrichment stops a Version's enrichment with a structured reason,
	// listed in the Version's diagnostics.
	BlockEnrichment(ctx context.Context, org, versionID string, reason Diagnostic) error
	CommitEnrichment(context.Context, string, Segmentation, Generation, []Embedding) error
	// EnrichmentEligible reports whether a Version is its Record's current,
	// eligible Version, the only kind search can serve.
	EnrichmentEligible(ctx context.Context, org, versionID string) (bool, error)
}

// EnrichmentEligible reports whether enrichment of a Version can still serve search.
func (s Service) EnrichmentEligible(ctx context.Context, org, versionID string) (bool, error) {
	if org == "" || versionID == "" {
		return false, ErrInvalid
	}
	return s.Embeddings.EnrichmentEligible(ctx, org, versionID)
}

// VectorBytes encodes a vector as little-endian float32s. Every value must be
// finite; a space's own model checks, such as unit norm, stay with its owner.
func VectorBytes(vector []float32) ([]byte, error) {
	if len(vector) == 0 || len(vector) > MaxDimensions {
		return nil, ErrInvalid
	}
	raw := make([]byte, 4*len(vector))
	if !putVector(raw, vector) {
		return nil, ErrInvalid
	}
	return raw, nil
}

// putVector writes vector as little-endian float32 into dst, which holds
// exactly 4*len(vector) bytes, and reports whether every value is finite.
func putVector(dst []byte, vector []float32) bool {
	for i, x := range vector {
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return false
		}
		binary.LittleEndian.PutUint32(dst[4*i:], math.Float32bits(x))
	}
	return true
}

// getVector decodes little-endian float32 values from src, which holds
// exactly 4*len(dst) bytes, and reports whether every value is finite.
func getVector(dst []float32, src []byte) bool {
	finite := true
	for i := range dst {
		x := math.Float32frombits(binary.LittleEndian.Uint32(src[4*i:]))
		finite = finite && !math.IsNaN(float64(x)) && !math.IsInf(float64(x), 0)
		dst[i] = x
	}
	return finite
}

func ReadVector(raw []byte) ([]float32, error) {
	if len(raw) == 0 || len(raw)%4 != 0 || len(raw) > 4*MaxDimensions {
		return nil, ErrInvalid
	}
	v := make([]float32, len(raw)/4)
	if !getVector(v, raw) {
		return v, ErrInvalid
	}
	return v, nil
}
func EmbeddingInput(org, corpusID string, v Version, seg Segmentation, p Segment, space VectorSpace, producer string) Embedding {
	return Embedding{DerivationID: StableID("embedding-derivation", org, p.ID, space.ID, p.Derivation.ModelInputSHA256, producer), Organization: org, CorpusID: corpusID, VersionID: v.ID, SegmentID: p.ID, PartKey: p.PartKey, SegmentationID: seg.ID, Recipe: seg.Recipe, SourceSHA: p.Derivation.NormalizedSHA256, SliceSHA: Hash([]byte(p.Text)), InputSHA: p.Derivation.ModelInputSHA256, InputBytes: len(p.Derivation.ModelInput), SpaceID: space.ID, Producer: producer}
}

// embeddingManifest is hashed into the canonical EmbeddingArtifactId. Field
// order, escaping, and number formatting must match the original JSON map
// round trip. The file and ordinal are storage details outside that identity.
func embeddingManifest(e Embedding) []byte {
	type manifestBlob struct {
		Key    string  `json:"key"`
		SHA256 string  `json:"sha256"`
		Size   float64 `json:"size"`
	}
	blob := func(b Blob) manifestBlob {
		return manifestBlob{manifestString(b.Key), manifestString(b.SHA256), float64(b.Size)}
	}
	b, _ := json.Marshal(struct {
		CorpusID       string       `json:"corpus_id"`
		DerivationID   string       `json:"derivation_id"`
		ID             string       `json:"embedding_artifact_id"`
		InputBytes     float64      `json:"input_bytes"`
		InputSHA       string       `json:"input_sha256"`
		Manifest       manifestBlob `json:"manifest"`
		SourceSHA      string       `json:"normalized_content_sha256"`
		Organization   string       `json:"organization_id"`
		PartKey        string       `json:"part_key"`
		Payload        manifestBlob `json:"payload"`
		Producer       string       `json:"producer"`
		SegmentID      string       `json:"segment_id"`
		SegmentationID string       `json:"segmentation_id"`
		Recipe         string       `json:"segmentation_recipe"`
		SliceSHA       string       `json:"slice_sha256"`
		SpaceID        string       `json:"vector_space_id"`
		VersionID      string       `json:"version_id"`
	}{
		CorpusID:       manifestString(e.CorpusID),
		DerivationID:   manifestString(e.DerivationID),
		ID:             manifestString(e.ID),
		InputBytes:     float64(e.InputBytes),
		InputSHA:       manifestString(e.InputSHA),
		Manifest:       blob(e.Manifest),
		SourceSHA:      manifestString(e.SourceSHA),
		Organization:   manifestString(e.Organization),
		PartKey:        manifestString(e.PartKey),
		Payload:        blob(e.Payload),
		Producer:       manifestString(e.Producer),
		SegmentID:      manifestString(e.SegmentID),
		SegmentationID: manifestString(e.SegmentationID),
		Recipe:         manifestString(e.Recipe),
		SliceSHA:       manifestString(e.SliceSHA),
		SpaceID:        manifestString(e.SpaceID),
		VersionID:      manifestString(e.VersionID),
	})
	return b
}

// The legacy unmarshal turned each escaped invalid byte into a literal U+FFFD
// before the final marshal. Keep that distinction for invalid UTF-8 strings.
func manifestString(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return strings.Map(func(r rune) rune { return r }, s)
}

// CheckCoverage checks that vectors cover a segmentation in a generation:
// each segment has exactly one vector in the served space, and at most one in
// each other space the generation carries, and nothing else.
func CheckCoverage(seg Segmentation, g Generation, data []EmbeddingData) error {
	spaces := map[string]bool{}
	for _, id := range g.VectorSpaces() {
		spaces[id] = true
	}
	segments := map[string]bool{}
	for _, p := range seg.Segments {
		segments[p.ID] = true
	}
	seen := map[[2]string]bool{}
	served := map[string]bool{}
	for _, p := range data {
		key := [2]string{p.Artifact.SegmentID, p.Artifact.SpaceID}
		if !segments[key[0]] || !spaces[key[1]] || seen[key] {
			return ErrInvalid
		}
		seen[key] = true
		if key[1] == g.ServedFor(PluginOfRecipe(seg.Recipe)) {
			served[key[0]] = true
		}
	}
	if len(served) != len(segments) {
		return ErrInvalid
	}
	return nil
}

// EmbeddingData keeps a verified float32 vector associated with its durable artifact.
type EmbeddingData struct {
	Artifact Embedding
	Vector   []float32
}

// CodeEnrichmentTimeout is the diagnostic of a Version whose enrichment
// stopped because the ingestion plugin reached its deadline too many times.
const CodeEnrichmentTimeout = "enrichment_timeout"

// CodeRebuildRequired settles enrichment whose pinned recipe cannot serve the
// routed generation. Lexical readiness is retained until compatible coverage
// becomes serving through a rebuild or an independent serving projection.
const CodeRebuildRequired = "rebuild_required"

// ReconcileServingEnrichment lets canonical storage settle an old recipe and
// durably hand off its serving projection before vectors are published. Stores
// without independent serving work retain ordinary publication.
func (s Service) ReconcileServingEnrichment(ctx context.Context, org string, seg Segmentation, g Generation) (bool, error) {
	if store, ok := s.Embeddings.(interface {
		ReconcileServingEnrichment(context.Context, string, Segmentation, Generation) (bool, error)
	}); ok {
		return store.ReconcileServingEnrichment(ctx, org, seg, g)
	}
	return true, nil
}

func (s Service) EnrichmentProgress(ctx context.Context, org, versionID, state, code string) error {
	if org == "" || versionID == "" {
		return ErrInvalid
	}
	if (state != "idle" || code != "") && (state != "running" || code != "") && (state != "retrying" || code != "enrichment_unavailable") && (state != "blocked" || (code != "derivation_conflict" && code != CodeEnrichmentTimeout)) {
		return ErrInvalid
	}
	return s.Embeddings.EnrichmentProgress(ctx, org, versionID, state, code)
}

// CountEnrichmentTimeout records an enrichment call for a Version that ended
// at the plugin's deadline and returns how many have.
func (s Service) CountEnrichmentTimeout(ctx context.Context, org, versionID string) (int, error) {
	if org == "" || versionID == "" {
		return 0, ErrInvalid
	}
	return s.Embeddings.CountEnrichmentTimeout(ctx, org, versionID)
}

// BlockEnrichment stops the enrichment of a searchable Version with a reason
// that names why, such as work pinned to a plugin that left the active plan.
// The Version stays searchable by keyword.
func (s Service) BlockEnrichment(ctx context.Context, org, versionID string, reason Diagnostic) error {
	if org == "" || versionID == "" || reason.Code == "" || reason.Message == "" {
		return ErrInvalid
	}
	return s.Embeddings.BlockEnrichment(ctx, org, versionID, reason)
}

// CommitEnrichment records the vectors attached to a generation: every
// segment has one in the served space, and each other artifact is in one of
// the generation's spaces, at most one per segment and space.
func (s Service) CommitEnrichment(ctx context.Context, org string, seg Segmentation, g Generation, data []EmbeddingData) error {
	if len(data) == 0 || g.SpaceID == "" {
		return ErrInvalid
	}
	if err := CheckCoverage(seg, g, data); err != nil {
		return err
	}
	artifacts := make([]Embedding, len(data))
	for i, p := range data {
		e := p.Artifact
		if e.Organization != org || e.VersionID != seg.VersionID || e.SegmentationID != seg.ID {
			return ErrInvalid
		}
		raw, err := VectorBytes(p.Vector)
		if err != nil || Hash(raw) != e.Payload.SHA256 {
			return ErrInvalid
		}
		artifacts[i] = e
	}
	return s.Embeddings.CommitEnrichment(ctx, org, seg, g, artifacts)
}
