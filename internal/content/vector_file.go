package content

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"io"
	"math"
	"math/bits"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

// MaxVectorFileBytes bounds a vector matrix independently from canonical text
// objects. The reader checks the descriptor before allocating its contents.
const MaxVectorFileBytes int64 = 256 << 20

// EmbeddingFile describes the current immutable file of one derivation group.
// Presence distinguishes missing rows from valid zero-valued vectors. Ordinals
// follow the complete durable segmentation, including partially derived groups.
type EmbeddingFile struct {
	ID             int64  `json:"id,omitempty"`
	Organization   string `json:"organization"`
	CorpusID       string `json:"corpus"`
	VersionID      string `json:"version"`
	SegmentationID string `json:"segmentation"`
	Recipe         string `json:"recipe"`
	SpaceID        string `json:"space"`
	Producer       string `json:"producer"`
	Dimensions     int    `json:"dimensions"`
	RowCount       int    `json:"rows"`
	Presence       []byte `json:"presence"`
	Blob           Blob   `json:"blob"`
}

type EmbeddingFileRepository interface {
	EmbeddingGroup(context.Context, string, string, string) (EmbeddingFile, []Embedding, error)
	// expected is the prior descriptor digest; an empty digest means absent.
	// False means another writer won. No external IO occurs in this transaction.
	SaveEmbeddingGroup(context.Context, EmbeddingFile, VectorSpace, []Embedding, string) (bool, error)
}

// StoredEmbeddingGroup pairs an EmbeddingFile descriptor with its ordered
// compact embedding artifact descriptors.
type StoredEmbeddingGroup struct {
	File      EmbeddingFile
	Artifacts []Embedding
}

// BatchEmbeddingFileRepository is an optional EmbeddingFileRepository
// capability that reads embedding group descriptors for many Segmentations of
// one space at once, keyed by Segmentation ID. Absent groups are omitted.
type BatchEmbeddingFileRepository interface {
	EmbeddingGroups(ctx context.Context, org string, segmentationIDs []string, space string) (map[string]StoredEmbeddingGroup, error)
}

// embeddingFileIDSaver is an EmbeddingFileRepository whose save also reports
// the durable logical file ID its committed descriptor received. A writer then
// returns the rows it committed without reading the group back.
type embeddingFileIDSaver interface {
	// SaveEmbeddingGroupID is SaveEmbeddingGroup that also returns the
	// committed file's ID, meaningful only when saved is true.
	SaveEmbeddingGroupID(context.Context, EmbeddingFile, VectorSpace, []Embedding, string) (fileID int64, saved bool, err error)
}

type vectorFileWriter interface {
	PutVectorFile(context.Context, string, []byte) (Blob, error)
}

type vectorFileReader interface {
	// ReadVectorFile, like Blobs.Read, returns immutable bytes verified
	// against the Blob's size and SHA-256, up to MaxVectorFileBytes.
	ReadVectorFile(context.Context, Blob) ([]byte, error)
}

func Present(bitmap []byte, ordinal int) bool {
	return ordinal >= 0 && ordinal/8 < len(bitmap) && bitmap[ordinal/8]&(1<<uint(ordinal%8)) != 0
}
func MarkPresent(bitmap []byte, ordinal int) { bitmap[ordinal/8] |= 1 << uint(ordinal%8) }

const (
	vectorFileMagic = "QVEC\x00\x00\x00\x01"

	// An IEEE 754 float32 is NaN or +/-Inf iff all 8 exponent bits (bits 30..23)
	// are 1. Adding 1<<23 to (bits & 0x7f800000) carries into bit 31 iff all 8
	// exponent bits are 1; bit 31 starts cleared, so two packed 32-bit lanes in
	// a uint64 cannot carry across the lane boundary.
	float32ExpMask    uint32 = 0x7f800000
	float32ExpMask64  uint64 = 0x7f8000007f800000
	float32ExpAdd64   uint64 = 0x0080000000800000
	float32SignMask64 uint64 = 0x8000000080000000
)

func fileHeader(f EmbeddingFile) EmbeddingFile { f.ID = 0; f.Blob = Blob{}; return f }

// sameFileHeader compares the immutable header fields of two EmbeddingFile
// descriptors without reflection (every field except ID and Blob).
func sameFileHeader(a, b EmbeddingFile) bool {
	return a.Organization == b.Organization &&
		a.CorpusID == b.CorpusID &&
		a.VersionID == b.VersionID &&
		a.SegmentationID == b.SegmentationID &&
		a.Recipe == b.Recipe &&
		a.SpaceID == b.SpaceID &&
		a.Producer == b.Producer &&
		a.Dimensions == b.Dimensions &&
		a.RowCount == b.RowCount &&
		(a.Presence == nil) == (b.Presence == nil) &&
		bytes.Equal(a.Presence, b.Presence)
}

// isZeroBytes reports whether every byte in b is zero without allocating a
// reference zero buffer.
func isZeroBytes(b []byte) bool {
	for len(b) >= 32 {
		if binary.LittleEndian.Uint64(b[0:8])|
			binary.LittleEndian.Uint64(b[8:16])|
			binary.LittleEndian.Uint64(b[16:24])|
			binary.LittleEndian.Uint64(b[24:32]) != 0 {
			return false
		}
		b = b[32:]
	}
	for len(b) >= 8 {
		if binary.LittleEndian.Uint64(b) != 0 {
			return false
		}
		b = b[8:]
	}
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// encodeVectorRow writes src as little-endian float32 into dst
// (len(dst) == 4*len(src)) and reports whether every value is finite.
func encodeVectorRow(dst []byte, src []float32) bool {
	n := len(src)
	if n == 0 {
		return true
	}
	_ = dst[4*n-1]
	var bad uint64
	i := 0
	for ; i+3 < n; i += 4 {
		s := src[i : i+4]
		w0 := uint64(math.Float32bits(s[0])) | uint64(math.Float32bits(s[1]))<<32
		w1 := uint64(math.Float32bits(s[2])) | uint64(math.Float32bits(s[3]))<<32
		bad |= ((w0 & float32ExpMask64) + float32ExpAdd64) |
			((w1 & float32ExpMask64) + float32ExpAdd64)
		b := dst[4*i : 4*i+16]
		binary.LittleEndian.PutUint64(b[0:8], w0)
		binary.LittleEndian.PutUint64(b[8:16], w1)
	}
	for ; i < n; i++ {
		u := math.Float32bits(src[i])
		if u&float32ExpMask == float32ExpMask {
			return false
		}
		binary.LittleEndian.PutUint32(dst[4*i:], u)
	}
	return bad&float32SignMask64 == 0
}

// decodeVectorRow decodes little-endian float32 values from src into dst
// (len(src) == 4*len(dst)) and reports whether every value is finite.
func decodeVectorRow(dst []float32, src []byte) bool {
	n := len(dst)
	if n == 0 {
		return true
	}
	_ = src[4*n-1]
	var bad uint64
	i := 0
	for ; i+3 < n; i += 4 {
		b := src[4*i : 4*i+16]
		w0 := binary.LittleEndian.Uint64(b[0:8])
		w1 := binary.LittleEndian.Uint64(b[8:16])
		bad |= ((w0 & float32ExpMask64) + float32ExpAdd64) |
			((w1 & float32ExpMask64) + float32ExpAdd64)
		d := dst[i : i+4]
		d[0] = math.Float32frombits(uint32(w0))
		d[1] = math.Float32frombits(uint32(w0 >> 32))
		d[2] = math.Float32frombits(uint32(w1))
		d[3] = math.Float32frombits(uint32(w1 >> 32))
	}
	for ; i < n; i++ {
		u := binary.LittleEndian.Uint32(src[4*i:])
		if u&float32ExpMask == float32ExpMask {
			return false
		}
		dst[i] = math.Float32frombits(u)
	}
	return bad&float32SignMask64 == 0
}

// validateVectorRow reports whether every little-endian float32 in src (whose
// length is a multiple of 4) is finite.
func validateVectorRow(src []byte) bool {
	var bad uint64
	for len(src) >= 32 {
		w0 := binary.LittleEndian.Uint64(src[0:8])
		w1 := binary.LittleEndian.Uint64(src[8:16])
		w2 := binary.LittleEndian.Uint64(src[16:24])
		w3 := binary.LittleEndian.Uint64(src[24:32])
		bad |= ((w0 & float32ExpMask64) + float32ExpAdd64) |
			((w1 & float32ExpMask64) + float32ExpAdd64) |
			((w2 & float32ExpMask64) + float32ExpAdd64) |
			((w3 & float32ExpMask64) + float32ExpAdd64)
		src = src[32:]
	}
	for len(src) >= 8 {
		w := binary.LittleEndian.Uint64(src)
		bad |= (w & float32ExpMask64) + float32ExpAdd64
		src = src[8:]
	}
	if bad&float32SignMask64 != 0 {
		return false
	}
	for len(src) >= 4 {
		u := binary.LittleEndian.Uint32(src)
		if u&float32ExpMask == float32ExpMask {
			return false
		}
		src = src[4:]
	}
	return true
}
func validFileShape(f EmbeddingFile) bool {
	return f.Organization != "" && f.VersionID != "" && f.SegmentationID != "" && f.SpaceID != "" && f.Producer != "" && f.Dimensions > 0 && f.Dimensions <= MaxDimensions && f.RowCount > 0 && int64(f.RowCount) <= MaxVectorFileBytes/(int64(f.Dimensions)*4) && len(f.Presence) == (f.RowCount+7)/8 && (f.RowCount%8 == 0 || f.Presence[len(f.Presence)-1]>>uint(f.RowCount%8) == 0)
}

// EncodeEmbeddingFile writes a v1 header and contiguous little-endian float32
// rows. Metadata appears once per file, not once per vector.
func EncodeEmbeddingFile(f EmbeddingFile, vectors [][]float32) ([]byte, error) {
	if !validFileShape(f) || len(vectors) != f.RowCount {
		return nil, ErrInvalid
	}
	header, err := json.Marshal(fileHeader(f))
	if err != nil || len(header) > 64<<10 {
		return nil, ErrInvalid
	}
	size := int64(12+len(header)) + int64(f.RowCount)*int64(f.Dimensions)*4
	if size > MaxVectorFileBytes {
		return nil, ErrInvalid
	}
	raw := make([]byte, int(size))
	copy(raw, vectorFileMagic)
	binary.LittleEndian.PutUint32(raw[8:], uint32(len(header)))
	copy(raw[12:], header)
	offset := 12 + len(header)
	for i, v := range vectors {
		if Present(f.Presence, i) {
			if len(v) != f.Dimensions {
				return nil, ErrInvalid
			}
			// Validate and write in place: no per-row buffer.
			if !encodeVectorRow(raw[offset:offset+4*f.Dimensions], v) {
				return nil, ErrInvalid
			}
		} else if len(v) != 0 {
			return nil, ErrInvalid
		}
		offset += 4 * f.Dimensions
	}
	return raw, nil
}

func embeddingFileMatrix(f EmbeddingFile, raw []byte) ([]byte, error) {
	matrix, err := embeddingFileHeader(f, raw)
	if err != nil {
		return nil, err
	}
	if !validMatrixRows(f, matrix, nil, nil) {
		return nil, ErrArtifactCorrupt
	}
	return matrix, nil
}

// embeddingFileHeader verifies the file's framing and header and returns its
// unverified row matrix.
func embeddingFileHeader(f EmbeddingFile, raw []byte) ([]byte, error) {
	if !validFileShape(f) || len(raw) < 12 || int64(len(raw)) > MaxVectorFileBytes || string(raw[:8]) != vectorFileMagic {
		return nil, ErrArtifactCorrupt
	}
	n := int(binary.LittleEndian.Uint32(raw[8:]))
	if n > 64<<10 || n > len(raw)-12 || int64(len(raw)-12-n) != int64(f.RowCount)*int64(f.Dimensions)*4 {
		return nil, ErrArtifactCorrupt
	}
	var header EmbeddingFile
	if json.Unmarshal(raw[12:12+n], &header) != nil || header.ID != 0 || header.Blob != (Blob{}) || !sameFileHeader(header, f) {
		return nil, ErrArtifactCorrupt
	}
	return raw[12+n:], nil
}

// validMatrixRows checks that absent rows are zero and present rows finite.
// When decoded is non-nil it receives each present row, sliced in order from
// backing, so verification and decoding share one pass over the matrix.
func validMatrixRows(f EmbeddingFile, matrix []byte, decoded [][]float32, backing []float32) bool {
	width := 4 * f.Dimensions
	next := 0
	for i := range f.RowCount {
		row := matrix[i*width : (i+1)*width]
		if !Present(f.Presence, i) {
			if !isZeroBytes(row) {
				return false
			}
			continue
		}
		if decoded != nil {
			v := backing[next : next+f.Dimensions : next+f.Dimensions]
			next += f.Dimensions
			if !decodeVectorRow(v, row) {
				return false
			}
			decoded[i] = v
			continue
		}
		if !validateVectorRow(row) {
			return false
		}
	}
	return true
}

// DecodeEmbeddingFile verifies a file and returns its rows, nil where absent.
// Present rows share one backing array, each capped at its own row.
func DecodeEmbeddingFile(f EmbeddingFile, raw []byte) ([][]float32, error) {
	matrix, err := embeddingFileHeader(f, raw)
	if err != nil {
		return nil, err
	}
	// validFileShape guarantees no presence bits past RowCount.
	present := 0
	for _, b := range f.Presence {
		present += bits.OnesCount8(b)
	}
	vectors := make([][]float32, f.RowCount)
	if !validMatrixRows(f, matrix, vectors, make([]float32, present*f.Dimensions)) {
		return nil, ErrArtifactCorrupt
	}
	return vectors, nil
}

// Share a byte budget across concurrent reads. Reserve twice the descriptor's
// size for the object buffer and decoding; returned requested vectors belong
// to the caller's already bounded projection batch.
var vectorReadBudget = semaphore.NewWeighted(2 * MaxVectorFileBytes)

func reserveVectorRead(ctx context.Context, f EmbeddingFile) (func(), error) {
	if f.Blob.Size < 0 || f.Blob.Size > MaxVectorFileBytes {
		return nil, ErrArtifactCorrupt
	}
	weight := max(int64(1), 2*f.Blob.Size)
	if err := vectorReadBudget.Acquire(ctx, weight); err != nil {
		return nil, err
	}
	return func() { vectorReadBudget.Release(weight) }, nil
}

func (s Service) readVectorFile(ctx context.Context, f EmbeddingFile) ([][]float32, error) {
	release, err := reserveVectorRead(ctx, f)
	if err != nil {
		return nil, err
	}
	defer release()
	raw, err := s.readVectorFileBytes(ctx, f)
	if err != nil {
		return nil, err
	}
	return DecodeEmbeddingFile(f, raw)
}

func (s Service) readVectorFileBytes(ctx context.Context, f EmbeddingFile) ([]byte, error) {
	if f.Blob.Size < 0 || f.Blob.Size > MaxVectorFileBytes {
		return nil, ErrArtifactCorrupt
	}
	var raw []byte
	var err error
	if reader, ok := s.Blobs.(vectorFileReader); ok {
		raw, err = reader.ReadVectorFile(ctx, f.Blob)
	} else {
		raw, err = s.Blobs.Read(ctx, f.Blob)
	}
	if err != nil {
		return nil, err
	}
	// Both readers return bytes already verified against the Blob's SHA-256
	// (Blobs.Read, vectorFileReader); hashing up to 256 MiB again is overhead.
	if int64(len(raw)) != f.Blob.Size {
		return nil, ErrArtifactCorrupt
	}
	return raw, nil
}

// LoadEmbeddingData reads each referenced file once and verifies each vector's
// content and original public artifact identity.
func (s Service) LoadEmbeddingData(ctx context.Context, artifacts []Embedding) ([]EmbeddingData, error) {
	type fileGroup struct {
		descriptor EmbeddingFile
		indices    []int
	}
	files := map[string]*fileGroup{}
	result := make([]EmbeddingData, len(artifacts))
	for i, e := range artifacts {
		if e.File == nil {
			return nil, ErrArtifactCorrupt
		}
		f := *e.File
		group, ok := files[f.Blob.Key]
		if !ok {
			group = &fileGroup{descriptor: f}
			files[f.Blob.Key] = group
		} else if group.descriptor.Blob != f.Blob || !sameFileHeader(group.descriptor, f) {
			return nil, ErrArtifactCorrupt
		}
		group.indices = append(group.indices, i)
	}
	// Decode only requested rows; do not retain whole decoded matrices across
	// all documents of a rebuild or subscription batch.
	loadGroup := func(loadCtx context.Context, group *fileGroup) error {
		var ids artifactHasher
		f := group.descriptor
		release, err := reserveVectorRead(loadCtx, f)
		if err != nil {
			return err
		}
		defer release()
		raw, err := s.readVectorFileBytes(loadCtx, f)
		if err != nil {
			return err
		}
		matrix, err := embeddingFileMatrix(f, raw)
		if err != nil {
			return err
		}
		backing := make([]float32, len(group.indices)*f.Dimensions)
		for k, i := range group.indices {
			e := artifacts[i]
			if e.Ordinal < 0 || e.Ordinal >= f.RowCount || !Present(f.Presence, e.Ordinal) || e.Organization != f.Organization || e.VersionID != f.VersionID || e.SegmentationID != f.SegmentationID || e.SpaceID != f.SpaceID || e.Producer != f.Producer {
				return ErrArtifactCorrupt
			}
			row := matrix[e.Ordinal*4*f.Dimensions : (e.Ordinal+1)*4*f.Dimensions]
			vector := backing[k*f.Dimensions : (k+1)*f.Dimensions : (k+1)*f.Dimensions]
			ok := decodeVectorRow(vector, row)
			expected := e
			expected.ID = ""
			expected.Manifest = Blob{}
			manifest := embeddingManifest(expected)
			if !ok || Hash(row) != e.Payload.SHA256 || e.ID != ids.id(manifest, row) {
				return ErrArtifactCorrupt
			}
			result[i] = EmbeddingData{e, vector}
		}
		return nil
	}
	if len(files) <= 1 {
		for _, group := range files {
			if err := loadGroup(ctx, group); err != nil {
				return nil, err
			}
		}
		return result, nil
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(min(len(files), 8))
	for _, group := range files {
		if gctx.Err() != nil {
			break
		}
		g.Go(func() error { return loadGroup(gctx, group) })
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return result, nil
}

// LoadEmbeddingGroup recovers the requested space in one file read. Inputs
// describe the pinned producer and complete segmentation, not arbitrary hashes.
func (s Service) LoadEmbeddingGroup(ctx context.Context, inputs []Embedding) ([]EmbeddingData, bool, error) {
	if len(inputs) == 0 {
		return nil, false, ErrInvalid
	}
	var artifacts []Embedding
	var err error
	if group, found, hit := prefetchedEmbeddingGroup(ctx, inputs[0].Organization, inputs[0].SegmentationID, inputs[0].SpaceID); hit {
		if !found {
			return nil, false, nil
		}
		artifacts = group.Artifacts
	} else {
		_, artifacts, err = s.Embeddings.EmbeddingGroup(ctx, inputs[0].Organization, inputs[0].SegmentationID, inputs[0].SpaceID)
	}
	if err == nil {
		bySegment := map[string]Embedding{}
		for _, e := range artifacts {
			bySegment[e.SegmentID] = e
		}
		ordered := make([]Embedding, 0, len(inputs))
		for _, input := range inputs {
			e, ok := bySegment[input.SegmentID]
			if !ok {
				return nil, false, nil
			}
			if e.DerivationID != input.DerivationID {
				return nil, false, ErrConflict
			}
			ordered = append(ordered, e)
		}
		data, err := s.LoadEmbeddingData(ctx, ordered)
		return data, err == nil, err
	}
	if !errors.Is(err, corpus.ErrNotFound) {
		return nil, false, err
	}
	return nil, false, nil
}

// artifactHasher computes embedding artifact IDs, reusing one SHA-256 state
// and digest buffer instead of concatenating prefix, manifest and row.
type artifactHasher struct {
	h   hash.Hash
	sum [sha256.Size]byte
}

const artifactIDPrefix = "quivr/embedding-artifact/v1\x00"

// id is Hash(prefix + manifest + row).
func (a *artifactHasher) id(manifest, row []byte) string {
	if a.h == nil {
		a.h = sha256.New()
	}
	a.h.Reset()
	_, _ = io.WriteString(a.h, artifactIDPrefix)
	_, _ = a.h.Write(manifest)
	_, _ = a.h.Write(row)
	return hex.EncodeToString(a.h.Sum(a.sum[:0]))
}

func virtualBlob(org string, raw []byte) Blob {
	sha := Hash(raw)
	return Blob{Key: Hash([]byte(org)) + "/sha256/" + sha, SHA256: sha, Size: int64(len(raw))}
}

// SaveEmbeddingGroup stores one matrix for a space, adopting canonical partial
// output when another writer has already stored it.
func (s Service) SaveEmbeddingGroup(ctx context.Context, seg Segmentation, space VectorSpace, data []EmbeddingData) ([]EmbeddingData, error) {
	repo := s.Embeddings
	if len(data) == 0 || len(seg.Segments) == 0 {
		return nil, ErrInvalid
	}
	first := data[0].Artifact
	var ids artifactHasher
	var candidateErr error
	for attempt := 0; attempt < 8; attempt++ {
		var old EmbeddingFile
		var stored []Embedding
		var err error
		// Only the first attempt may trust the batch prefetch snapshot: a CAS
		// miss proves it stale, so every retry reads the repository again.
		prefetched, segmentationMiss := false, false
		if attempt == 0 {
			if group, found, hit := prefetchedEmbeddingGroup(ctx, first.Organization, seg.ID, space.ID); hit {
				prefetched = true
				if found {
					old, stored = group.File, group.Artifacts
				} else {
					err = corpus.ErrNotFound
				}
			} else if _, found, hit := prefetchedSegmentation(ctx, first.Organization, seg.VersionID, seg.Recipe); hit && !found {
				// Prefetch found no segmentation, so it had no group key to
				// query. Try the empty-digest CAS. A miss reloads the group.
				prefetched, segmentationMiss = true, true
				err = corpus.ErrNotFound
			}
		}
		if !prefetched {
			old, stored, err = repo.EmbeddingGroup(ctx, first.Organization, seg.ID, space.ID)
		}
		if candidateErr != nil && errors.Is(err, corpus.ErrNotFound) {
			return nil, candidateErr
		}
		if err != nil && !errors.Is(err, corpus.ErrNotFound) {
			return nil, err
		}
		prior := ""
		bySegment := map[string]EmbeddingData{}
		if err == nil {
			if old.Producer != first.Producer {
				if prefetched {
					continue // confirm against the repository before refusing
				}
				return nil, ErrConflict
			}
			prior = old.Blob.SHA256
			loaded, err := s.LoadEmbeddingData(ctx, stored)
			if err != nil {
				if prefetched {
					continue
				}
				return nil, err
			}
			for _, d := range loaded {
				bySegment[d.Artifact.SegmentID] = d
			}
		}
		f, artifacts, vectors, err := s.buildEmbeddingGroup(ctx, seg, space, data, bySegment, &ids)
		if err != nil {
			if segmentationMiss {
				// A writer may have committed after the segmentation
				// prefetch. Its canonical rows can supersede this candidate.
				candidateErr = err
				continue
			}
			return nil, err
		}
		var fileID int64
		var saved bool
		if saver, ok := repo.(embeddingFileIDSaver); ok {
			fileID, saved, err = saver.SaveEmbeddingGroupID(ctx, f, space, artifacts, prior)
		} else {
			saved, err = repo.SaveEmbeddingGroup(ctx, f, space, artifacts, prior)
		}
		if err != nil {
			return nil, err
		}
		if !saved {
			continue
		}
		if fileID > 0 {
			f.ID = fileID
			return committedEmbeddingData(f, artifacts, vectors), nil
		}
		// A repository that cannot report the ID: read back to include the
		// durable logical file ID used for coverage.
		_, artifacts, err = repo.EmbeddingGroup(ctx, f.Organization, seg.ID, space.ID)
		if err != nil {
			return nil, err
		}
		return s.LoadEmbeddingData(ctx, artifacts)
	}
	return nil, ErrConflict
}

func (s Service) buildEmbeddingGroup(ctx context.Context, seg Segmentation, space VectorSpace, data []EmbeddingData, bySegment map[string]EmbeddingData, ids *artifactHasher) (EmbeddingFile, []Embedding, [][]float32, error) {
	first := data[0].Artifact
	for _, d := range data {
		e := d.Artifact
		if e.Organization != first.Organization || e.VersionID != seg.VersionID || e.SegmentationID != seg.ID || e.SpaceID != space.ID || e.Producer != first.Producer || e.CorpusID != first.CorpusID || e.Recipe != seg.Recipe {
			return EmbeddingFile{}, nil, nil, ErrInvalid
		}
		if _, ok := bySegment[e.SegmentID]; ok {
			continue
		}
		raw, err := VectorBytes(d.Vector)
		if err != nil || space.Dimensions > 0 && len(d.Vector) != space.Dimensions {
			return EmbeddingFile{}, nil, nil, ErrInvalid
		}
		e.Payload = virtualBlob(e.Organization, raw)
		e.ID = ""
		e.Manifest = Blob{}
		manifest := embeddingManifest(e)
		e.ID = ids.id(manifest, raw)
		e.Manifest = virtualBlob(e.Organization, manifest)
		bySegment[e.SegmentID] = EmbeddingData{e, d.Vector}
	}
	dimensions := len(data[0].Vector)
	f := EmbeddingFile{Organization: first.Organization, CorpusID: first.CorpusID, VersionID: seg.VersionID, SegmentationID: seg.ID, Recipe: seg.Recipe, SpaceID: space.ID, Producer: first.Producer, Dimensions: dimensions, RowCount: len(seg.Segments), Presence: make([]byte, (len(seg.Segments)+7)/8)}
	vectors := make([][]float32, len(seg.Segments))
	artifacts := make([]Embedding, 0, len(bySegment))
	for i, p := range seg.Segments {
		if d, ok := bySegment[p.ID]; ok {
			if len(d.Vector) != dimensions {
				return EmbeddingFile{}, nil, nil, ErrConflict
			}
			MarkPresent(f.Presence, i)
			vectors[i] = d.Vector
			d.Artifact.Ordinal = i
			artifacts = append(artifacts, d.Artifact)
		}
	}
	if len(artifacts) != len(bySegment) {
		return EmbeddingFile{}, nil, nil, ErrInvalid
	}
	raw, err := EncodeEmbeddingFile(f, vectors)
	if err != nil {
		return EmbeddingFile{}, nil, nil, err
	}
	if writer, ok := s.Blobs.(vectorFileWriter); ok {
		f.Blob, err = writer.PutVectorFile(ctx, f.Organization, raw)
	} else {
		f.Blob, err = s.Blobs.Put(ctx, f.Organization, raw)
	}
	if err != nil {
		return EmbeddingFile{}, nil, nil, err
	}
	return f, artifacts, vectors, nil
}

// committedEmbeddingData returns the rows a successful save committed exactly
// as EmbeddingGroup followed by LoadEmbeddingData reads them back: ordered by
// ordinal, sharing one descriptor carrying the durable file ID, without the
// per-artifact Manifest the repository does not store, and with vectors copied
// out of caller memory into one backing array, each capped at its own row.
// Every other field is part of the artifact ID the readback would verify.
func committedEmbeddingData(f EmbeddingFile, artifacts []Embedding, vectors [][]float32) []EmbeddingData {
	file := &f
	backing := make([]float32, len(artifacts)*f.Dimensions)
	out := make([]EmbeddingData, len(artifacts))
	for i, e := range artifacts {
		v := backing[i*f.Dimensions : (i+1)*f.Dimensions : (i+1)*f.Dimensions]
		copy(v, vectors[e.Ordinal])
		e.Manifest = Blob{}
		e.File = file
		out[i] = EmbeddingData{e, v}
	}
	return out
}
