package content

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

func TestVectorFileIntegrityAndSparseRows(t *testing.T) {
	f := EmbeddingFile{Organization: "org", VersionID: "version", SegmentationID: "cuts", SpaceID: "space", Producer: "plugin:p@1", Dimensions: 2, RowCount: 3, Presence: []byte{5}}
	raw, err := EncodeEmbeddingFile(f, [][]float32{{1, -2}, nil, {3, 4}})
	if err != nil {
		t.Fatal(err)
	}
	vectors, err := DecodeEmbeddingFile(f, raw)
	if err != nil || len(vectors) != 3 || vectors[0][1] != -2 || vectors[1] != nil || vectors[2][0] != 3 {
		t.Fatalf("sparse vector rows: %v %v", vectors, err)
	}
	// Rows are independent to callers even when decoded together.
	if grown := append(vectors[0], 9); grown[2] != 9 || vectors[2][0] != 3 {
		t.Fatalf("appending to a row changed its neighbour: %v", vectors)
	}
	if _, err := EncodeEmbeddingFile(f, [][]float32{{1, float32(math.NaN())}, nil, {3, 4}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("non-finite vector encoded: %v", err)
	}
	matrix := len(raw) - 3*2*4
	corrupt := func(offset int, value uint32) []byte {
		b := bytes.Clone(raw)
		binary.LittleEndian.PutUint32(b[matrix+offset:], value)
		return b
	}
	for _, tc := range []struct {
		name  string
		file  EmbeddingFile
		bytes []byte
	}{
		{"truncated", f, raw[:len(raw)-1]},
		{"NaN in a present row", f, corrupt(4, math.Float32bits(float32(math.NaN())))},
		{"infinity in the last row", f, corrupt(20, math.Float32bits(float32(math.Inf(-1))))},
		{"bytes in an absent row", f, corrupt(8, 1)},
		{"wrong owner", EmbeddingFile{Organization: "other", VersionID: "version", SegmentationID: "cuts", SpaceID: "space", Producer: "plugin:p@1", Dimensions: 2, RowCount: 3, Presence: []byte{5}}, raw},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := DecodeEmbeddingFile(tc.file, tc.bytes); !errors.Is(err, ErrArtifactCorrupt) {
				t.Fatalf("invalid file accepted: %v", err)
			}
		})
	}
}

func TestDecodeEmbeddingFileValidationContracts(t *testing.T) {
	// 13 dims exercises both the 4-wide SWAR loop (3*4=12) and the odd scalar tail.
	boundaryBits := []uint32{
		0x00000000, // +0.0
		0x80000000, // -0.0
		0x00000001, // +SmallestNonzeroFloat32 (subnormal)
		0x80000001, // -SmallestNonzeroFloat32 (subnormal)
		0x007fffff, // +max subnormal
		0x807fffff, // -max subnormal
		0x00800000, // +min normal
		0x80800000, // -min normal
		0x7f7fffff, // +MaxFloat32 (adjacent to +Inf)
		0xff7fffff, // -MaxFloat32 (adjacent to -Inf)
		math.Float32bits(1.5),
		math.Float32bits(-42.25),
		0x7f7ffffe, // tail finite value
	}
	boundaryVec := make([]float32, len(boundaryBits))
	for i, u := range boundaryBits {
		boundaryVec[i] = math.Float32frombits(u)
	}
	zeroVec := make([]float32, len(boundaryBits))

	f := EmbeddingFile{
		Organization:   "org",
		CorpusID:       "corpus",
		VersionID:      "version",
		SegmentationID: "cuts",
		Recipe:         "recipe",
		SpaceID:        "space",
		Producer:       "plugin:p@1",
		Dimensions:     len(boundaryBits),
		RowCount:       3,
		Presence:       []byte{0b101}, // row 0 and row 2 present, row 1 absent
	}
	raw, err := EncodeEmbeddingFile(f, [][]float32{boundaryVec, nil, zeroVec})
	if err != nil {
		t.Fatalf("encode finite boundary vectors: %v", err)
	}
	decoded, err := DecodeEmbeddingFile(f, raw)
	if err != nil {
		t.Fatalf("decode finite boundary vectors: %v", err)
	}
	if decoded[1] != nil {
		t.Fatalf("absent row decoded as non-nil: %v", decoded[1])
	}
	for i, wantBits := range boundaryBits {
		if gotBits := math.Float32bits(decoded[0][i]); gotBits != wantBits {
			t.Fatalf("dim %d bits = 0x%08x, want 0x%08x", i, gotBits, wantBits)
		}
		if gotBits := math.Float32bits(decoded[2][i]); gotBits != 0 {
			t.Fatalf("zero vector dim %d bits = 0x%08x, want 0", i, gotBits)
		}
	}
	if _, err := embeddingFileMatrix(f, raw); err != nil {
		t.Fatalf("embeddingFileMatrix rejected valid boundary file: %v", err)
	}

	// Non-finite values must be rejected in every SWAR lane and in the scalar tail
	// by EncodeEmbeddingFile, DecodeEmbeddingFile, and embeddingFileMatrix.
	matrixStart := len(raw) - f.RowCount*f.Dimensions*4
	nonFinite := []struct {
		name string
		bits uint32
	}{
		{"+Inf", 0x7f800000},
		{"-Inf", 0xff800000},
		{"+qNaN", 0x7fc00000},
		{"-qNaN", 0xffc00000},
		{"+sNaN", 0x7f800001},
		{"-sNaN", 0xff800001},
		{"max-payload-NaN", 0xffffffff},
	}
	for _, pos := range []int{0, 1, 7, 12} {
		for _, nf := range nonFinite {
			badVec := slices.Clone(boundaryVec)
			badVec[pos] = math.Float32frombits(nf.bits)
			if _, err := EncodeEmbeddingFile(f, [][]float32{badVec, nil, zeroVec}); !errors.Is(err, ErrInvalid) {
				t.Fatalf("EncodeEmbeddingFile accepted %s at dim %d: %v", nf.name, pos, err)
			}
			corrupt := bytes.Clone(raw)
			binary.LittleEndian.PutUint32(corrupt[matrixStart+pos*4:], nf.bits)
			if _, err := DecodeEmbeddingFile(f, corrupt); !errors.Is(err, ErrArtifactCorrupt) {
				t.Fatalf("DecodeEmbeddingFile accepted %s at dim %d: %v", nf.name, pos, err)
			}
			if _, err := embeddingFileMatrix(f, corrupt); !errors.Is(err, ErrArtifactCorrupt) {
				t.Fatalf("embeddingFileMatrix accepted %s at dim %d: %v", nf.name, pos, err)
			}
		}
	}

	// Wide odd-dimension absent row (17 dims = 68 bytes) exercises the 32-byte,
	// 8-byte, and 4-byte loops of isZeroBytes.
	wide := f
	wide.Dimensions = 17
	wide.RowCount = 2
	wide.Presence = []byte{0b01} // row 0 present, row 1 absent
	wideRaw, err := EncodeEmbeddingFile(wide, [][]float32{make([]float32, 17), nil})
	if err != nil {
		t.Fatalf("encode wide sparse file: %v", err)
	}
	absentStart := len(wideRaw) - 17*4
	for _, byteOff := range []int{0, 7, 31, 32, 63, 64, 67} {
		corrupt := bytes.Clone(wideRaw)
		corrupt[absentStart+byteOff] = 0x01
		if _, err := DecodeEmbeddingFile(wide, corrupt); !errors.Is(err, ErrArtifactCorrupt) {
			t.Fatalf("DecodeEmbeddingFile accepted non-zero absent byte at offset %d: %v", byteOff, err)
		}
		if _, err := embeddingFileMatrix(wide, corrupt); !errors.Is(err, ErrArtifactCorrupt) {
			t.Fatalf("embeddingFileMatrix accepted non-zero absent byte at offset %d: %v", byteOff, err)
		}
	}

	// Header JSON with non-zero ID or non-empty Blob, or descriptor field drift,
	// must be rejected just as reflect.DeepEqual(header, fileHeader(f)) did.
	rebuildHeader := func(h EmbeddingFile) []byte {
		hb, err := json.Marshal(h)
		if err != nil {
			t.Fatal(err)
		}
		out := make([]byte, 12+len(hb)+f.RowCount*f.Dimensions*4)
		copy(out, vectorFileMagic)
		binary.LittleEndian.PutUint32(out[8:], uint32(len(hb)))
		copy(out[12:], hb)
		copy(out[12+len(hb):], raw[matrixStart:])
		return out
	}
	withID := fileHeader(f)
	withID.ID = 9
	withBlob := fileHeader(f)
	withBlob.Blob = Blob{Key: "unexpected"}
	for _, tc := range []struct {
		name string
		file EmbeddingFile
		raw  []byte
	}{
		{"header carries ID", f, rebuildHeader(withID)},
		{"header carries Blob", f, rebuildHeader(withBlob)},
		{"corpus mismatch", func() EmbeddingFile { c := f; c.CorpusID = "other"; return c }(), raw},
		{"recipe mismatch", func() EmbeddingFile { c := f; c.Recipe = "other"; return c }(), raw},
		{"presence mismatch", func() EmbeddingFile { c := f; c.Presence = []byte{0b111}; return c }(), raw},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := DecodeEmbeddingFile(tc.file, tc.raw); !errors.Is(err, ErrArtifactCorrupt) {
				t.Fatalf("DecodeEmbeddingFile accepted %s: %v", tc.name, err)
			}
		})
	}
}

// memoryEmbeddingFiles stores one embedding group the way the PostgreSQL
// repository does: one descriptor whose ID survives updates, artifact rows
// without their per-artifact Manifest, existing rows kept on conflict, and
// reads ordered by ordinal sharing one descriptor.
type memoryEmbeddingFiles struct {
	EmbeddingRepository
	mu         sync.Mutex
	file       *EmbeddingFile
	rows       map[string]Embedding
	nextID     int64
	groupReads int
}

func (m *memoryEmbeddingFiles) EmbeddingGroup(context.Context, string, string, string) (EmbeddingFile, []Embedding, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.groupReads++
	if m.file == nil {
		return EmbeddingFile{}, nil, corpus.ErrNotFound
	}
	f := *m.file
	f.Presence = bytes.Clone(f.Presence)
	out := make([]Embedding, 0, len(m.rows))
	for _, e := range m.rows {
		e.File = &f
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b Embedding) int { return cmp.Compare(a.Ordinal, b.Ordinal) })
	return f, out, nil
}

func (m *memoryEmbeddingFiles) SaveEmbeddingGroupID(_ context.Context, f EmbeddingFile, _ VectorSpace, artifacts []Embedding, expected string) (int64, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	prior := ""
	if m.file != nil {
		prior = m.file.Blob.SHA256
		f.ID = m.file.ID
	} else {
		m.nextID++
		f.ID = m.nextID
		m.rows = map[string]Embedding{}
	}
	if prior != expected {
		return 0, false, nil
	}
	f.Presence = bytes.Clone(f.Presence)
	m.file = &f
	for _, e := range artifacts {
		if _, ok := m.rows[e.SegmentID]; !ok {
			e.File, e.Manifest = nil, Blob{}
			m.rows[e.SegmentID] = e
		}
	}
	return f.ID, true, nil
}

func (m *memoryEmbeddingFiles) SaveEmbeddingGroup(ctx context.Context, f EmbeddingFile, space VectorSpace, artifacts []Embedding, expected string) (bool, error) {
	_, saved, err := m.SaveEmbeddingGroupID(ctx, f, space, artifacts, expected)
	return saved, err
}

// legacyEmbeddingFiles exposes only EmbeddingRepository, as a replay or a
// mock without SaveEmbeddingGroupID does.
type legacyEmbeddingFiles struct{ EmbeddingRepository }

// unnumberedEmbeddingFiles saves but cannot report the file ID.
type unnumberedEmbeddingFiles struct{ *memoryEmbeddingFiles }

func (u unnumberedEmbeddingFiles) SaveEmbeddingGroupID(ctx context.Context, f EmbeddingFile, space VectorSpace, artifacts []Embedding, expected string) (int64, bool, error) {
	_, saved, err := u.memoryEmbeddingFiles.SaveEmbeddingGroupID(ctx, f, space, artifacts, expected)
	return 0, saved, err
}

// countingBlobs is a content-addressed object store counting verified reads.
type countingBlobs struct {
	mu      sync.Mutex
	objects map[string][]byte
	reads   int
}

func (c *countingBlobs) Put(_ context.Context, org string, raw []byte) (Blob, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	b := virtualBlob(org, raw)
	if c.objects == nil {
		c.objects = map[string][]byte{}
	}
	c.objects[b.Key] = bytes.Clone(raw)
	return b, nil
}

func (c *countingBlobs) Read(_ context.Context, b Blob) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reads++
	raw, ok := c.objects[b.Key]
	if !ok {
		return nil, ErrArtifactMissing
	}
	if Hash(raw) != b.SHA256 || int64(len(raw)) != b.Size {
		return nil, ErrArtifactCorrupt
	}
	return raw, nil
}

func embeddingGroupFixture(t testing.TB, segments int) (Segmentation, VectorSpace, []EmbeddingData) {
	t.Helper()
	var text []byte
	inputs := make([]SegmentInput, segments)
	for i := range inputs {
		start := len(text)
		text = append(text, "passage "+strconv.Itoa(i)...)
		inputs[i] = SegmentInput{PartKey: "body", Start: start, End: len(text)}
		text = append(text, ' ')
	}
	v := Version{RecordID: "record", ID: "version", Manifest: Manifest{Parts: []Part{{Key: "body", Role: "body", Content: Text{Kind: "text", Text: string(text)}}}}}
	seg, err := PluginSegmentation("org", v, "plugin:p@1", nil, inputs)
	if err != nil {
		t.Fatal(err)
	}
	space := VectorSpace{ID: "p.space@1", Manifest: json.RawMessage(`{"space":"p"}`), Dimensions: 4}
	data := make([]EmbeddingData, len(seg.Segments))
	for i, p := range seg.Segments {
		data[i] = EmbeddingData{Artifact: EmbeddingInput("org", "corpus", v, seg, p, space, "plugin:p@1"), Vector: []float32{float32(i), -float32(i), 0.5, float32(i) * 0.25}}
	}
	return seg, space, data
}

// SaveEmbeddingGroup returns the rows it committed without reading the group
// or its vector file back, and those rows equal what the readback returns,
// including the durable file ID coverage uses. A repository that cannot report
// the ID keeps the readback.
func TestSaveEmbeddingGroupReturnsCommittedRowsWithoutReadback(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		partial bool
	}{{"fresh", false}, {"adopts a stored partial group", true}} {
		t.Run(tc.name, func(t *testing.T) {
			type run struct {
				files *memoryEmbeddingFiles
				blobs *countingBlobs
				svc   Service
			}
			newRun := func(wrap func(*memoryEmbeddingFiles) EmbeddingRepository) run {
				files, blobs := &memoryEmbeddingFiles{nextID: 41}, &countingBlobs{}
				return run{files, blobs, Service{Embeddings: wrap(files), Blobs: blobs}}
			}
			fast := newRun(func(m *memoryEmbeddingFiles) EmbeddingRepository { return m })
			legacy := newRun(func(m *memoryEmbeddingFiles) EmbeddingRepository { return legacyEmbeddingFiles{m} })
			unnumbered := newRun(func(m *memoryEmbeddingFiles) EmbeddingRepository { return unnumberedEmbeddingFiles{m} })
			results := map[string][]EmbeddingData{}
			for name, r := range map[string]run{"fast": fast, "legacy": legacy, "unnumbered": unnumbered} {
				seg, space, data := embeddingGroupFixture(t, 5)
				priorReads := 0
				if tc.partial {
					if _, err := r.svc.SaveEmbeddingGroup(ctx, seg, space, data[1:3]); err != nil {
						t.Fatal(err)
					}
					priorReads = 1 // adopting the stored rows reads their file once
				}
				groupReads, reads := r.files.groupReads, r.blobs.reads
				got, err := r.svc.SaveEmbeddingGroup(ctx, seg, space, data)
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				groupReads, reads = r.files.groupReads-groupReads, r.blobs.reads-reads
				wantGroupReads, wantReads := 2, priorReads+1
				if name == "fast" {
					wantGroupReads, wantReads = 1, priorReads
				}
				if groupReads != wantGroupReads || reads != wantReads {
					t.Fatalf("%s: %d group reads and %d object reads, want %d and %d", name, groupReads, reads, wantGroupReads, wantReads)
				}
				for i, d := range got {
					if d.Artifact.File == nil || d.Artifact.File.ID != 42 || d.Artifact.File != got[0].Artifact.File || d.Artifact.Ordinal != i {
						t.Fatalf("%s: row %d descriptor %+v", name, i, d.Artifact.File)
					}
				}
				// Rows are independent of the caller's vectors and of each other.
				for i := range data {
					data[i].Vector[0] = 99
				}
				if grown := append(got[0].Vector, 7); got[0].Vector[0] == 99 || grown[4] != 7 || got[1].Vector[0] != 1 {
					t.Fatalf("%s: returned vectors alias caller memory or neighbours: %v", name, got)
				}
				results[name] = got
			}
			if !reflect.DeepEqual(results["fast"], results["legacy"]) {
				t.Fatalf("zero-readback rows differ from readback:\n%+v\n%+v", results["fast"], results["legacy"])
			}
			if !reflect.DeepEqual(results["unnumbered"], results["legacy"]) {
				t.Fatal("ID-less save did not fall back to the readback")
			}
		})
	}
}

// SaveEmbeddingGroup trusts a batch prefetch snapshot of the group only on
// its first attempt: a hit skips the repository read, and after a CAS miss
// proves the snapshot stale the retry reads the repository and adopts what
// another writer stored instead of spinning to ErrConflict.
func TestSaveEmbeddingGroupHonorsPrefetchOnlyOnFirstAttempt(t *testing.T) {
	seg, space, data := embeddingGroupFixture(t, 4)
	absent := WithDerivationPrefetch(context.Background(), &DerivationPrefetch{
		queriedEmbs: map[embPrefetchKey]struct{}{{org: "org", spaceID: space.ID, segmentationID: seg.ID}: {}},
		embs:        map[embPrefetchKey]StoredEmbeddingGroup{},
	})
	absentSegmentation := WithDerivationPrefetch(context.Background(), &DerivationPrefetch{
		queriedSegs: map[segPrefetchKey]struct{}{{org: "org", versionID: seg.VersionID, recipe: seg.Recipe}: {}},
	})
	for _, tc := range []struct {
		name    string
		ctx     context.Context
		invalid bool
	}{
		{name: "group absent", ctx: absent},
		{name: "segmentation absent", ctx: absentSegmentation},
		{name: "invalid candidate after a segmentation miss", ctx: absentSegmentation, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files, blobs := &memoryEmbeddingFiles{}, &countingBlobs{}
			svc := Service{Embeddings: files, Blobs: blobs}
			// Fresh output can save without rereading since prefetch found no
			// group, directly or because its segmentation was absent.
			got, err := svc.SaveEmbeddingGroup(tc.ctx, seg, space, data[1:3])
			if err != nil || files.groupReads != 0 || len(got) != 2 {
				t.Fatalf("first save: group reads=%d rows=%d, want 0 reads and 2 rows: %v", files.groupReads, len(got), err)
			}
			// The same snapshot has become stale. Retry against canonical
			// rows on a CAS miss or if a candidate row cannot be encoded.
			input := data
			if tc.invalid {
				input = append([]EmbeddingData(nil), data...)
				input[1].Vector = nil
			}
			got, err = svc.SaveEmbeddingGroup(tc.ctx, seg, space, input)
			if err != nil || files.groupReads != 1 || len(got) != len(data) || len(files.rows) != len(data) {
				t.Fatalf("stale prefetch: reads=%d rows=%d stored=%d, want 1 read and %d rows: %v",
					files.groupReads, len(got), len(files.rows), len(data), err)
			}
		})
	}
}

// BenchmarkSaveEmbeddingGroup compares the readback a repository without
// SaveEmbeddingGroupID needs with the zero-readback save, in memory: the
// difference is the post-save group read, the vector file GET, its SHA-256
// and per-row artifact verification. Object storage latency comes on top.
func BenchmarkSaveEmbeddingGroup(b *testing.B) {
	ctx := context.Background()
	for _, rows := range []int{32, 512} {
		for _, mode := range []string{"readback", "zero-readback"} {
			b.Run(mode+"/rows="+strconv.Itoa(rows), func(b *testing.B) {
				seg, space, data := embeddingGroupFixture(b, rows)
				b.ReportAllocs()
				b.ResetTimer()
				var reads, groupReads int
				for range b.N {
					files, blobs := &memoryEmbeddingFiles{}, &countingBlobs{}
					var repo EmbeddingRepository = files
					if mode == "readback" {
						repo = legacyEmbeddingFiles{files}
					}
					if _, err := (Service{Embeddings: repo, Blobs: blobs}).SaveEmbeddingGroup(ctx, seg, space, data); err != nil {
						b.Fatal(err)
					}
					reads += blobs.reads
					groupReads += files.groupReads
				}
				b.ReportMetric(float64(reads)/float64(b.N), "object-reads/op")
				b.ReportMetric(float64(groupReads)/float64(b.N), "group-reads/op")
			})
		}
	}
}

func BenchmarkDecodeEmbeddingFile(b *testing.B) {
	cases := []struct {
		name       string
		rows       int
		dimensions int
		sparse     bool
	}{
		{name: "dense/rows=16/dim=768", rows: 16, dimensions: 768, sparse: false},
		{name: "sparse/rows=16/dim=768", rows: 16, dimensions: 768, sparse: true},
		{name: "dense/rows=64/dim=1024", rows: 64, dimensions: 1024, sparse: false},
		{name: "sparse/rows=64/dim=1536", rows: 64, dimensions: 1536, sparse: true},
	}
	for _, tc := range cases {
		f := EmbeddingFile{
			Organization:   "org",
			VersionID:      "version",
			SegmentationID: "cuts",
			SpaceID:        "space",
			Producer:       "plugin:p@1",
			Dimensions:     tc.dimensions,
			RowCount:       tc.rows,
			Presence:       make([]byte, (tc.rows+7)/8),
		}
		vectors := make([][]float32, tc.rows)
		backing := make([]float32, tc.rows*tc.dimensions)
		for i := range vectors {
			if tc.sparse && i%4 == 1 {
				continue
			}
			MarkPresent(f.Presence, i)
			v := backing[i*tc.dimensions : (i+1)*tc.dimensions : (i+1)*tc.dimensions]
			for j := range v {
				v[j] = float32(i%97)*0.25 - float32(j%13)*0.125
			}
			vectors[i] = v
		}
		raw, err := EncodeEmbeddingFile(f, vectors)
		if err != nil {
			b.Fatal(err)
		}
		b.Run("decode/"+tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(raw)))
			for range b.N {
				decoded, err := DecodeEmbeddingFile(f, raw)
				if err != nil || len(decoded) != tc.rows {
					b.Fatal(err)
				}
			}
		})
		b.Run("validate/"+tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(raw)))
			for range b.N {
				matrix, err := embeddingFileMatrix(f, raw)
				if err != nil || len(matrix) == 0 {
					b.Fatal(err)
				}
			}
		})
	}
}
