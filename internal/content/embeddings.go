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

// Bounds of the HNSW build settings a deployment may record. Zero keeps the
// index default for each.
const (
	MinVectorIndexMaxConnections = 4
	MaxVectorIndexMaxConnections = 256
	MinVectorIndexEFConstruction = 4
	MaxVectorIndexEFConstruction = MaxVectorIndexEF
	MaxVectorIndexFlatCutoff     = 100_000_000
)

// MaxShardCount bounds the virtual sub-tenants one generation may split into.
// Zero and one keep a generation in a single tenant.
const MaxShardCount = 64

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
//
// MaxConnections, EFConstruction, FlatSearchCutoff, and VectorCacheMaxObjects
// shape a graph when it is created: they are recorded with a generation and
// leave existing graphs and their named-vector identity unchanged. Zero keeps
// the index default for each.
type VectorIndex struct {
	Quantization    string `json:"quantization"`
	RescoreLimit    int    `json:"rescore_limit,omitempty"`
	EF              int    `json:"ef,omitempty"`
	DynamicEFMin    int    `json:"dynamic_ef_min,omitempty"`
	DynamicEFMax    int    `json:"dynamic_ef_max,omitempty"`
	DynamicEFFactor int    `json:"dynamic_ef_factor,omitempty"`
	// MaxConnections is the HNSW graph degree, the main memory knob.
	MaxConnections int `json:"max_connections,omitempty"`
	// EFConstruction is the candidate list size while building the graph.
	EFConstruction int `json:"ef_construction,omitempty"`
	// FlatSearchCutoff is the filtered match count below which a query
	// scans the matches instead of walking the graph.
	FlatSearchCutoff int `json:"flat_search_cutoff,omitempty"`
	// VectorCacheMaxObjects bounds the vectors the index caches in memory.
	VectorCacheMaxObjects int `json:"vector_cache_max_objects,omitempty"`
	// InitialRescoreLimit is the fallback for creating a graph after its
	// deployment changes quantization. Older generations use RescoreLimit
	// for that fallback and for their historical named-vector identity.
	InitialRescoreLimit int `json:"initial_rescore_limit,omitempty"`
	// ShardCount splits each tenant-backed generation built with this setting
	// into that many virtual sub-tenants, from 2 to MaxShardCount. Zero and
	// one keep the single tenant and are omitted, so an unsharded generation
	// records the same JSON as before. A generation keeps its count for life.
	ShardCount int `json:"shard_count,omitempty"`
	// Crop, when set, stores the vectors of segments with an image region
	// label (visual crops) under a second named vector built with these
	// settings, so the space's primary graph holds no crop. It needs a
	// modality-projected generation, which records region labels. Nil keeps
	// every vector in one graph and is omitted, so a generation without it
	// records the same JSON as before. A generation keeps its setting for life.
	Crop *VectorIndex `json:"crop,omitempty"`
}

// DefaultVectorIndex compresses vectors to 8 bits and enables automatic
// full-precision rescoring.
var DefaultVectorIndex = VectorIndex{Quantization: QuantizationRQ8, RescoreLimit: -1}

// Validate checks quantization, rescoring, and HNSW query and build settings.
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
	if x.MaxConnections != 0 && (x.MaxConnections < MinVectorIndexMaxConnections || x.MaxConnections > MaxVectorIndexMaxConnections) {
		return fmt.Errorf("max_connections must be 0 (default) or between %d and %d", MinVectorIndexMaxConnections, MaxVectorIndexMaxConnections)
	}
	if x.EFConstruction != 0 && (x.EFConstruction < MinVectorIndexEFConstruction || x.EFConstruction > MaxVectorIndexEFConstruction) {
		return fmt.Errorf("ef_construction must be 0 (default) or between %d and %d", MinVectorIndexEFConstruction, MaxVectorIndexEFConstruction)
	}
	if x.FlatSearchCutoff < 0 || x.FlatSearchCutoff > MaxVectorIndexFlatCutoff {
		return fmt.Errorf("flat_search_cutoff must be 0 (default) or between 1 and %d", MaxVectorIndexFlatCutoff)
	}
	if x.VectorCacheMaxObjects < 0 {
		return errors.New("vector_cache_max_objects must be 0 (default) or positive")
	}
	if x.ShardCount < 0 || x.ShardCount > MaxShardCount {
		return fmt.Errorf("shard_count must be 0 or 1 (one tenant), or between 2 and %d", MaxShardCount)
	}
	if x.Crop != nil {
		if x.Crop.ShardCount != 0 || x.Crop.Crop != nil {
			return errors.New("crop cannot set shard_count or crop")
		}
		if err := x.Crop.Validate(); err != nil {
			return fmt.Errorf("crop: %w", err)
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
	if len(vector) == 0 {
		return true
	}
	_ = dst[4*len(vector)-1]
	dst = dst[:4*len(vector)]
	for len(vector) >= 4 && len(dst) >= 16 {
		w0 := uint64(math.Float32bits(vector[0])) | uint64(math.Float32bits(vector[1]))<<32
		w1 := uint64(math.Float32bits(vector[2])) | uint64(math.Float32bits(vector[3]))<<32
		if (((w0&float32ExpMask64)+float32ExpAdd64)|
			((w1&float32ExpMask64)+float32ExpAdd64))&float32SignMask64 != 0 {
			return false
		}
		binary.LittleEndian.PutUint64(dst[0:8], w0)
		binary.LittleEndian.PutUint64(dst[8:16], w1)
		vector = vector[4:]
		dst = dst[16:]
	}
	for len(vector) > 0 && len(dst) >= 4 {
		bits := math.Float32bits(vector[0])
		if bits&float32ExpMask == float32ExpMask {
			return false
		}
		binary.LittleEndian.PutUint32(dst[0:4], bits)
		vector = vector[1:]
		dst = dst[4:]
	}
	return true
}

// getVector decodes little-endian float32 values from src, which holds
// exactly 4*len(dst) bytes, and reports whether every value is finite.
func getVector(dst []float32, src []byte) bool {
	if len(dst) == 0 {
		return true
	}
	_ = src[4*len(dst)-1]
	src = src[:4*len(dst)]
	for len(dst) >= 4 && len(src) >= 16 {
		w0 := binary.LittleEndian.Uint64(src[0:8])
		w1 := binary.LittleEndian.Uint64(src[8:16])
		if (((w0&float32ExpMask64)+float32ExpAdd64)|
			((w1&float32ExpMask64)+float32ExpAdd64))&float32SignMask64 != 0 {
			return false
		}
		dst[0] = math.Float32frombits(uint32(w0))
		dst[1] = math.Float32frombits(uint32(w0 >> 32))
		dst[2] = math.Float32frombits(uint32(w1))
		dst[3] = math.Float32frombits(uint32(w1 >> 32))
		dst = dst[4:]
		src = src[16:]
	}
	for len(dst) > 0 && len(src) >= 4 {
		bits := binary.LittleEndian.Uint32(src[0:4])
		if bits&float32ExpMask == float32ExpMask {
			return false
		}
		dst[0] = math.Float32frombits(bits)
		dst = dst[1:]
		src = src[4:]
	}
	return true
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
	if len(seg.Segments) == 0 {
		if len(data) == 0 {
			return nil
		}
		return ErrInvalid
	}
	servedSpace := g.ServedFor(PluginOfRecipe(seg.Recipe))
	if !g.SpacesProjected || len(g.Spaces) <= 1 {
		onlySpace := g.SpaceID
		if g.SpacesProjected && len(g.Spaces) == 1 {
			onlySpace = g.Spaces[0].ID
		}
		if onlySpace != servedSpace {
			return ErrInvalid
		}
		segments := make(map[string]bool, len(seg.Segments))
		for i := range seg.Segments {
			segments[seg.Segments[i].ID] = false
		}
		if len(data) != len(segments) {
			return ErrInvalid
		}
		for i := range data {
			a := &data[i].Artifact
			if a.SpaceID != onlySpace {
				return ErrInvalid
			}
			alreadySeen, ok := segments[a.SegmentID]
			if !ok || alreadySeen {
				return ErrInvalid
			}
			segments[a.SegmentID] = true
		}
		return nil
	}
	if len(g.Spaces) <= 64 {
		spaces := make(map[string]uint64, len(g.Spaces))
		for i := range g.Spaces {
			id := g.Spaces[i].ID
			if _, exists := spaces[id]; !exists {
				spaces[id] = uint64(1) << len(spaces)
			}
		}
		servedBit, ok := spaces[servedSpace]
		if !ok {
			return ErrInvalid
		}
		segments := make(map[string]uint64, len(seg.Segments))
		for i := range seg.Segments {
			segments[seg.Segments[i].ID] = 0
		}
		if len(data) < len(segments) || (len(data)-1)/len(spaces) >= len(segments) {
			return ErrInvalid
		}
		served := 0
		for i := range data {
			a := &data[i].Artifact
			bit, ok := spaces[a.SpaceID]
			if !ok {
				return ErrInvalid
			}
			mask, ok := segments[a.SegmentID]
			if !ok || mask&bit != 0 {
				return ErrInvalid
			}
			segments[a.SegmentID] = mask | bit
			if bit == servedBit {
				served++
			}
		}
		if served != len(segments) {
			return ErrInvalid
		}
		return nil
	}
	spaces := make(map[string]struct{}, len(g.Spaces))
	for i := range g.Spaces {
		spaces[g.Spaces[i].ID] = struct{}{}
	}
	if _, ok := spaces[servedSpace]; !ok {
		return ErrInvalid
	}
	segments := make(map[string]struct{}, len(seg.Segments))
	for i := range seg.Segments {
		segments[seg.Segments[i].ID] = struct{}{}
	}
	if len(data) < len(segments) || (len(data)-1)/len(spaces) >= len(segments) {
		return ErrInvalid
	}
	seen := make(map[[2]string]struct{}, len(data))
	// Each (segment, servedSpace) pair passes the seen check at most once, so
	// counting served matches equals len(served) without allocating a map.
	served := 0
	for i := range data {
		a := &data[i].Artifact
		key := [2]string{a.SegmentID, a.SpaceID}
		if _, ok := segments[key[0]]; !ok {
			return ErrInvalid
		}
		if _, ok := spaces[key[1]]; !ok {
			return ErrInvalid
		}
		if _, dup := seen[key]; dup {
			return ErrInvalid
		}
		seen[key] = struct{}{}
		if key[1] == servedSpace {
			served++
		}
	}
	if served != len(segments) {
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
