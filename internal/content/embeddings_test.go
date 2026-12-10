package content

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strconv"
	"testing"
)

func FuzzEmbeddingManifestLegacyJSON(f *testing.F) {
	f.Add("plain text", int64(314), int64(27))
	f.Add("\x00\x1b\t\r\n\"\\<>&\u2028\u2029𝄞😀漢é", int64(1<<53+1), int64(-1<<53-1))
	f.Add("\xff\xfe\xed\xa0\x80\xed\xbf\xbf\uFFFD", int64(math.MinInt64), int64(math.MaxInt64))
	f.Add("", int64(0), int64(0))
	f.Fuzz(func(t *testing.T, value string, n, size int64) {
		e := Embedding{
			CorpusID: "corpus" + value, DerivationID: "derivation" + value, ID: "artifact" + value,
			InputBytes: int(n), InputSHA: "input" + value, SourceSHA: "source" + value,
			Organization: "org" + value, PartKey: "part" + value, Producer: "producer" + value,
			SegmentID: "segment" + value, SegmentationID: "segmentation" + value, Recipe: "recipe" + value,
			SliceSHA: "slice" + value, SpaceID: "space" + value, VersionID: "version" + value,
			Manifest: Blob{Key: "manifest" + value, SHA256: "manifest hash" + value, Size: n},
			Payload:  Blob{Key: "payload" + value, SHA256: "payload hash" + value, Size: size},
			File:     &EmbeddingFile{ID: 42}, Ordinal: 5,
		}
		got := embeddingManifest(e)
		e.File, e.Ordinal = nil, 0
		raw, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]any
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		want, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("manifest changed:\n got %s\nwant %s", got, want)
		}
	})
}

func TestVectorBytesAndReadVectorParity(t *testing.T) {
	// Representative IEEE 754 float32 bit patterns covering signed zeros,
	// subnormals, normal boundaries, MaxFloat32, and ordinary values.
	finiteBits := []uint32{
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
		0x7f7ffffe, // +MaxFloat32 - 1 ulp
		0xff7ffffe, // -MaxFloat32 + 1 ulp
		math.Float32bits(1.5),
		math.Float32bits(-42.25),
	}

	t.Run("empty_helpers", func(t *testing.T) {
		if !putVector(nil, nil) {
			t.Fatal("putVector(nil, nil) = false, want true")
		}
		if !getVector(nil, nil) {
			t.Fatal("getVector(nil, nil) = false, want true")
		}
	})

	t.Run("finite_roundtrip_sizes", func(t *testing.T) {
		for _, n := range []int{1, 2, 3, 4, 5, 7, 8, 13, 14, 15, 16, 17, 1024, MaxDimensions} {
			vec := make([]float32, n)
			wantBits := make([]uint32, n)
			for i := range n {
				b := finiteBits[i%len(finiteBits)]
				wantBits[i] = b
				vec[i] = math.Float32frombits(b)
			}
			raw, err := VectorBytes(vec)
			if err != nil {
				t.Fatalf("VectorBytes(len=%d): %v", n, err)
			}
			if len(raw) != 4*n {
				t.Fatalf("VectorBytes(len=%d) byte len = %d, want %d", n, len(raw), 4*n)
			}
			for i, wb := range wantBits {
				if gb := binary.LittleEndian.Uint32(raw[4*i:]); gb != wb {
					t.Fatalf("len=%d dim=%d encoded bits = 0x%08x, want 0x%08x", n, i, gb, wb)
				}
			}
			got, err := ReadVector(raw)
			if err != nil {
				t.Fatalf("ReadVector(len=%d): %v", n, err)
			}
			if len(got) != n {
				t.Fatalf("ReadVector(len=%d) len = %d, want %d", n, len(got), n)
			}
			for i, wb := range wantBits {
				if gb := math.Float32bits(got[i]); gb != wb {
					t.Fatalf("len=%d dim=%d decoded bits = 0x%08x, want 0x%08x", n, i, gb, wb)
				}
			}
		}
	})

	t.Run("non_finite_rejected", func(t *testing.T) {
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
			{"+max-payload-NaN", 0x7fffffff},
			{"-max-payload-NaN", 0xffffffff},
		}
		base := make([]float32, 13)
		for i := range base {
			base[i] = math.Float32frombits(finiteBits[i%len(finiteBits)])
		}
		baseRaw, err := VectorBytes(base)
		if err != nil {
			t.Fatalf("VectorBytes(base): %v", err)
		}
		for _, pos := range []int{0, 1, 2, 3, 4, 7, 12} {
			for _, nf := range nonFinite {
				bad := slices.Clone(base)
				bad[pos] = math.Float32frombits(nf.bits)
				if _, err := VectorBytes(bad); !errors.Is(err, ErrInvalid) {
					t.Fatalf("VectorBytes accepted %s at dim %d: %v", nf.name, pos, err)
				}
				corrupt := bytes.Clone(baseRaw)
				binary.LittleEndian.PutUint32(corrupt[4*pos:], nf.bits)
				if _, err := ReadVector(corrupt); !errors.Is(err, ErrInvalid) {
					t.Fatalf("ReadVector accepted %s at dim %d: %v", nf.name, pos, err)
				}
			}
		}
	})

	t.Run("exponent_mask_float64_parity", func(t *testing.T) {
		mantissas := []uint32{0, 1, 2, 0x003fffff, 0x00400000, 0x007ffffe, 0x007fffff}
		var dst1 [4]byte
		var out1 [1]float32
		// Adjacent lanes hold MaxFloat32 / -MaxFloat32 / -0.0 to confirm no
		// carry crosses the 32-bit SWAR lane boundary.
		var dst4 [16]byte
		var out4 [4]float32
		neighbors := [4]float32{
			math.Float32frombits(0x7f7fffff),
			math.Float32frombits(0xff7fffff),
			math.Float32frombits(0x80000000),
			math.Float32frombits(0x007fffff),
		}
		for sign := range uint32(2) {
			for exp := range uint32(256) {
				for _, mant := range mantissas {
					bits := (sign << 31) | (exp << 23) | mant
					x := math.Float32frombits(bits)
					wantFinite := !math.IsNaN(float64(x)) && !math.IsInf(float64(x), 0)
					if got := putVector(dst1[:], []float32{x}); got != wantFinite {
						t.Fatalf("scalar putVector(0x%08x) = %v, want %v", bits, got, wantFinite)
					}
					binary.LittleEndian.PutUint32(dst1[:], bits)
					if got := getVector(out1[:], dst1[:]); got != wantFinite {
						t.Fatalf("scalar getVector(0x%08x) = %v, want %v", bits, got, wantFinite)
					}
					if wantFinite && math.Float32bits(out1[0]) != bits {
						t.Fatalf("scalar getVector(0x%08x) wrote 0x%08x", bits, math.Float32bits(out1[0]))
					}
					for lane := range 4 {
						in4 := neighbors
						in4[lane] = x
						if got := putVector(dst4[:], in4[:]); got != wantFinite {
							t.Fatalf("4-wide putVector(0x%08x, lane=%d) = %v, want %v", bits, lane, got, wantFinite)
						}
						for k := range 4 {
							binary.LittleEndian.PutUint32(dst4[4*k:], math.Float32bits(in4[k]))
						}
						if got := getVector(out4[:], dst4[:]); got != wantFinite {
							t.Fatalf("4-wide getVector(0x%08x, lane=%d) = %v, want %v", bits, lane, got, wantFinite)
						}
						if wantFinite && math.Float32bits(out4[lane]) != bits {
							t.Fatalf("4-wide getVector(0x%08x, lane=%d) wrote 0x%08x", bits, lane, math.Float32bits(out4[lane]))
						}
					}
				}
			}
		}
	})

	t.Run("getVector_early_return", func(t *testing.T) {
		raw, err := VectorBytes(makeBenchVector(16))
		if err != nil {
			t.Fatalf("VectorBytes: %v", err)
		}
		binary.LittleEndian.PutUint32(raw[4*5:], 0x7fc00000) // qNaN in 2nd 4-wide chunk
		dst := make([]float32, 16)
		const sentinel float32 = 99.0
		for i := range dst {
			dst[i] = sentinel
		}
		if getVector(dst, raw) {
			t.Fatal("getVector returned true for NaN input")
		}
		for i := 8; i < len(dst); i++ {
			if dst[i] != sentinel {
				t.Fatalf("getVector did not return early: dst[%d] = %v, want untouched %v", i, dst[i], sentinel)
			}
		}
	})

	t.Run("invalid_lengths", func(t *testing.T) {
		if _, err := VectorBytes(nil); !errors.Is(err, ErrInvalid) {
			t.Fatalf("VectorBytes(nil) = %v, want ErrInvalid", err)
		}
		if _, err := VectorBytes(make([]float32, MaxDimensions+1)); !errors.Is(err, ErrInvalid) {
			t.Fatalf("VectorBytes(MaxDimensions+1) = %v, want ErrInvalid", err)
		}
		if _, err := ReadVector(nil); !errors.Is(err, ErrInvalid) {
			t.Fatalf("ReadVector(nil) = %v, want ErrInvalid", err)
		}
		if _, err := ReadVector([]byte{1, 2, 3}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("ReadVector(3 bytes) = %v, want ErrInvalid", err)
		}
		if _, err := ReadVector(make([]byte, 4*(MaxDimensions+1))); !errors.Is(err, ErrInvalid) {
			t.Fatalf("ReadVector(MaxDimensions+1) = %v, want ErrInvalid", err)
		}
	})
}

func TestCheckCoverage(t *testing.T) {
	makeSeg := func(recipe string, ids ...string) Segmentation {
		segs := make([]Segment, len(ids))
		for i, id := range ids {
			segs[i] = Segment{ID: id}
		}
		return Segmentation{ID: "seg-1", Recipe: recipe, Segments: segs}
	}
	makeData := func(pairs ...[2]string) []EmbeddingData {
		out := make([]EmbeddingData, len(pairs))
		for i, p := range pairs {
			out[i] = EmbeddingData{Artifact: Embedding{SegmentID: p[0], SpaceID: p[1]}}
		}
		return out
	}

	legacyGen := Generation{ID: "g-legacy", SpaceID: "sp-served"}
	projectedSingleGen := Generation{
		ID:              "g-single",
		SpaceID:         "sp-served",
		SpacesProjected: true,
		Spaces: []GenerationSpace{
			{ID: "sp-served", Role: SpaceServed, OwnerPluginID: "alpha"},
		},
	}
	multiGen := Generation{
		ID:              "g-multi",
		SpaceID:         "sp-alpha",
		SpacesProjected: true,
		Spaces: []GenerationSpace{
			{ID: "sp-alpha", Role: SpaceServed, OwnerPluginID: "alpha"},
			{ID: "sp-eval", Role: SpaceEvaluation, OwnerPluginID: "alpha"},
			{ID: "sp-beta", Role: SpaceServed, OwnerPluginID: "beta"},
		},
	}
	noServedGen := Generation{
		ID:              "g-noserved",
		SpaceID:         "sp-alpha",
		SpacesProjected: true,
		Spaces: []GenerationSpace{
			{ID: "sp-eval", Role: SpaceEvaluation, OwnerPluginID: "alpha"},
		},
	}

	cases := []struct {
		name    string
		seg     Segmentation
		gen     Generation
		data    []EmbeddingData
		wantErr bool
	}{
		{
			name: "empty_seg_empty_data",
			seg:  makeSeg("default"),
			gen:  legacyGen,
			data: nil,
		},
		{
			name:    "empty_seg_non_empty_data",
			seg:     makeSeg("default"),
			gen:     legacyGen,
			data:    makeData([2]string{"s1", "sp-served"}),
			wantErr: true,
		},
		{
			name: "legacy_single_space_valid",
			seg:  makeSeg("default", "s1", "s2"),
			gen:  legacyGen,
			data: makeData([2]string{"s1", "sp-served"}, [2]string{"s2", "sp-served"}),
		},
		{
			name:    "legacy_single_space_missing_segment",
			seg:     makeSeg("default", "s1", "s2"),
			gen:     legacyGen,
			data:    makeData([2]string{"s1", "sp-served"}),
			wantErr: true,
		},
		{
			name:    "legacy_single_space_duplicate_segment",
			seg:     makeSeg("default", "s1", "s2"),
			gen:     legacyGen,
			data:    makeData([2]string{"s1", "sp-served"}, [2]string{"s1", "sp-served"}),
			wantErr: true,
		},
		{
			name:    "legacy_single_space_extra_data",
			seg:     makeSeg("default", "s1"),
			gen:     legacyGen,
			data:    makeData([2]string{"s1", "sp-served"}, [2]string{"s1", "sp-served"}),
			wantErr: true,
		},
		{
			name:    "legacy_single_space_unknown_segment",
			seg:     makeSeg("default", "s1"),
			gen:     legacyGen,
			data:    makeData([2]string{"s2", "sp-served"}),
			wantErr: true,
		},
		{
			name:    "legacy_single_space_wrong_space",
			seg:     makeSeg("default", "s1"),
			gen:     legacyGen,
			data:    makeData([2]string{"s1", "sp-other"}),
			wantErr: true,
		},
		{
			name: "legacy_duplicate_seg_ids_deduped",
			seg:  makeSeg("default", "s1", "s1"),
			gen:  legacyGen,
			data: makeData([2]string{"s1", "sp-served"}),
		},
		{
			name: "projected_single_space_valid",
			seg:  makeSeg("plugin:alpha@1", "s1", "s2"),
			gen:  projectedSingleGen,
			data: makeData([2]string{"s1", "sp-served"}, [2]string{"s2", "sp-served"}),
		},
		{
			name:    "projected_single_space_wrong_owner_plugin",
			seg:     makeSeg("plugin:beta@1", "s1"),
			gen:     projectedSingleGen,
			data:    makeData([2]string{"s1", "sp-served"}),
			wantErr: true,
		},
		{
			name:    "projected_single_space_no_served_space",
			seg:     makeSeg("plugin:alpha@1", "s1"),
			gen:     noServedGen,
			data:    makeData([2]string{"s1", "sp-eval"}),
			wantErr: true,
		},
		{
			name: "multi_space_served_only",
			seg:  makeSeg("plugin:alpha@1", "s1", "s2"),
			gen:  multiGen,
			data: makeData([2]string{"s1", "sp-alpha"}, [2]string{"s2", "sp-alpha"}),
		},
		{
			name: "multi_space_served_plus_partial_eval",
			seg:  makeSeg("plugin:alpha@1", "s1", "s2"),
			gen:  multiGen,
			data: makeData([2]string{"s1", "sp-alpha"}, [2]string{"s2", "sp-alpha"}, [2]string{"s1", "sp-eval"}),
		},
		{
			name: "multi_space_beta_owner_served",
			seg:  makeSeg("plugin:beta@2", "s1", "s2"),
			gen:  multiGen,
			data: makeData([2]string{"s1", "sp-beta"}, [2]string{"s2", "sp-beta"}, [2]string{"s2", "sp-eval"}),
		},
		{
			name:    "multi_space_missing_served_present_in_eval",
			seg:     makeSeg("plugin:alpha@1", "s1", "s2"),
			gen:     multiGen,
			data:    makeData([2]string{"s1", "sp-alpha"}, [2]string{"s1", "sp-eval"}, [2]string{"s2", "sp-eval"}),
			wantErr: true,
		},
		{
			name:    "multi_space_duplicate_eval_pair",
			seg:     makeSeg("plugin:alpha@1", "s1", "s2"),
			gen:     multiGen,
			data:    makeData([2]string{"s1", "sp-alpha"}, [2]string{"s2", "sp-alpha"}, [2]string{"s1", "sp-eval"}, [2]string{"s1", "sp-eval"}),
			wantErr: true,
		},
		{
			name:    "multi_space_unknown_space",
			seg:     makeSeg("plugin:alpha@1", "s1"),
			gen:     multiGen,
			data:    makeData([2]string{"s1", "sp-alpha"}, [2]string{"s1", "sp-unknown"}),
			wantErr: true,
		},
		{
			name:    "multi_space_unknown_segment",
			seg:     makeSeg("plugin:alpha@1", "s1"),
			gen:     multiGen,
			data:    makeData([2]string{"s1", "sp-alpha"}, [2]string{"s-extra", "sp-eval"}),
			wantErr: true,
		},
		{
			name:    "multi_space_unowned_plugin",
			seg:     makeSeg("plugin:gamma@1", "s1"),
			gen:     multiGen,
			data:    makeData([2]string{"s1", "sp-alpha"}),
			wantErr: true,
		},
		{
			name:    "multi_space_exceeds_cartesian_product",
			seg:     makeSeg("plugin:alpha@1", "s1"),
			gen:     multiGen,
			data:    makeData([2]string{"s1", "sp-alpha"}, [2]string{"s1", "sp-eval"}, [2]string{"s1", "sp-beta"}, [2]string{"s1", "sp-alpha"}),
			wantErr: true,
		},
		{
			name: "projected_empty_spaces_falls_back_to_space_id",
			seg:  makeSeg("default", "s1"),
			gen:  Generation{ID: "g-proj-empty", SpaceID: "sp-served", SpacesProjected: true},
			data: makeData([2]string{"s1", "sp-served"}),
		},
		{
			name: "unprojected_with_spaces_uses_space_id",
			seg:  makeSeg("default", "s1"),
			gen: Generation{
				ID:              "g-unproj",
				SpaceID:         "sp-served",
				SpacesProjected: false,
				Spaces: []GenerationSpace{
					{ID: "sp-other-1", Role: SpaceEvaluation},
					{ID: "sp-other-2", Role: SpaceEvaluation},
				},
			},
			data: makeData([2]string{"s1", "sp-served"}),
		},
		{
			name: "multi_space_duplicate_space_ids_in_generation",
			seg:  makeSeg("plugin:alpha@1", "s1", "s2"),
			gen: Generation{
				ID:              "g-dupsp",
				SpaceID:         "sp-alpha",
				SpacesProjected: true,
				Spaces: []GenerationSpace{
					{ID: "sp-alpha", Role: SpaceServed, OwnerPluginID: "alpha"},
					{ID: "sp-alpha", Role: SpaceEvaluation, OwnerPluginID: "beta"},
					{ID: "sp-eval", Role: SpaceEvaluation, OwnerPluginID: "alpha"},
				},
			},
			data: makeData([2]string{"s1", "sp-alpha"}, [2]string{"s2", "sp-alpha"}, [2]string{"s1", "sp-eval"}),
		},
	}

	// Also exercise the >64 spaces fallback path in CheckCoverage.
	manySpaces := make([]GenerationSpace, 65)
	manySpaces[0] = GenerationSpace{ID: "sp-0", Role: SpaceServed, OwnerPluginID: "alpha"}
	for i := 1; i < len(manySpaces); i++ {
		manySpaces[i] = GenerationSpace{ID: "sp-" + strconv.Itoa(i), Role: SpaceEvaluation, OwnerPluginID: "alpha"}
	}
	manyGen := Generation{ID: "g-many", SpaceID: "sp-0", SpacesProjected: true, Spaces: manySpaces}
	cases = append(cases,
		struct {
			name    string
			seg     Segmentation
			gen     Generation
			data    []EmbeddingData
			wantErr bool
		}{
			name: "many_spaces_valid",
			seg:  makeSeg("plugin:alpha@1", "s1", "s2"),
			gen:  manyGen,
			data: makeData([2]string{"s1", "sp-0"}, [2]string{"s2", "sp-0"}, [2]string{"s1", "sp-64"}),
		},
		struct {
			name    string
			seg     Segmentation
			gen     Generation
			data    []EmbeddingData
			wantErr bool
		}{
			name:    "many_spaces_duplicate_pair",
			seg:     makeSeg("plugin:alpha@1", "s1"),
			gen:     manyGen,
			data:    makeData([2]string{"s1", "sp-0"}, [2]string{"s1", "sp-64"}, [2]string{"s1", "sp-64"}),
			wantErr: true,
		},
		struct {
			name    string
			seg     Segmentation
			gen     Generation
			data    []EmbeddingData
			wantErr bool
		}{
			name:    "many_spaces_missing_served",
			seg:     makeSeg("plugin:alpha@1", "s1", "s2"),
			gen:     manyGen,
			data:    makeData([2]string{"s1", "sp-0"}, [2]string{"s2", "sp-64"}),
			wantErr: true,
		},
		struct {
			name    string
			seg     Segmentation
			gen     Generation
			data    []EmbeddingData
			wantErr bool
		}{
			name:    "many_spaces_unknown_space",
			seg:     makeSeg("plugin:alpha@1", "s1"),
			gen:     manyGen,
			data:    makeData([2]string{"s1", "sp-0"}, [2]string{"s1", "sp-999"}),
			wantErr: true,
		},
	)

	// Reference CheckCoverage matching the original semantics for parity checks.
	refCheckCoverage := func(seg Segmentation, g Generation, data []EmbeddingData) error {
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

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckCoverage(tc.seg, tc.gen, tc.data)
			refErr := refCheckCoverage(tc.seg, tc.gen, tc.data)
			if !errors.Is(err, refErr) {
				t.Fatalf("CheckCoverage() = %v, reference = %v", err, refErr)
			}
			if tc.wantErr {
				if !errors.Is(err, ErrInvalid) {
					t.Fatalf("CheckCoverage() = %v, want ErrInvalid", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("CheckCoverage() = %v, want nil", err)
			}
		})
	}
}

func makeBenchVector(dim int) []float32 {
	v := make([]float32, dim)
	for i := range v {
		v[i] = float32(i%97)*0.125 - float32(i%13)
	}
	return v
}

func BenchmarkPutVector(b *testing.B) {
	for _, dim := range []int{384, 1024, 1536, 4096} {
		vec := makeBenchVector(dim)
		dst := make([]byte, 4*dim)
		b.Run("dim="+strconv.Itoa(dim), func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(dst)))
			for range b.N {
				if !putVector(dst, vec) {
					b.Fatal("putVector returned false")
				}
			}
		})
	}
}

func BenchmarkGetVector(b *testing.B) {
	for _, dim := range []int{384, 1024, 1536, 4096} {
		vec := makeBenchVector(dim)
		raw, err := VectorBytes(vec)
		if err != nil {
			b.Fatal(err)
		}
		dst := make([]float32, dim)
		b.Run("finite/dim="+strconv.Itoa(dim), func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(raw)))
			for range b.N {
				if !getVector(dst, raw) {
					b.Fatal("getVector returned false")
				}
			}
		})
	}
	// Early-return case: non-finite value near start of a 1536-dim vector.
	vec := makeBenchVector(1536)
	raw, err := VectorBytes(vec)
	if err != nil {
		b.Fatal(err)
	}
	binary.LittleEndian.PutUint32(raw[4*8:], 0x7fc00000) // qNaN at index 8
	dst := make([]float32, 1536)
	b.Run("nonfinite/dim=1536/at=8", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			if getVector(dst, raw) {
				b.Fatal("getVector returned true for NaN")
			}
		}
	})
}

func BenchmarkVectorBytes(b *testing.B) {
	for _, dim := range []int{384, 1024, 1536, 4096} {
		vec := makeBenchVector(dim)
		b.Run("dim="+strconv.Itoa(dim), func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(4 * dim))
			for range b.N {
				raw, err := VectorBytes(vec)
				if err != nil || len(raw) != 4*dim {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkReadVector(b *testing.B) {
	for _, dim := range []int{384, 1024, 1536, 4096} {
		raw, err := VectorBytes(makeBenchVector(dim))
		if err != nil {
			b.Fatal(err)
		}
		b.Run("dim="+strconv.Itoa(dim), func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(raw)))
			for range b.N {
				v, err := ReadVector(raw)
				if err != nil || len(v) != dim {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkCheckCoverage(b *testing.B) {
	buildFixture := func(numSpaces, numSegs int) (Segmentation, Generation, []EmbeddingData) {
		segs := make([]Segment, numSegs)
		for i := range numSegs {
			segs[i] = Segment{ID: "seg-" + strconv.Itoa(i)}
		}
		seg := Segmentation{ID: "segmentation-1", Recipe: "plugin:embedder@1", Segments: segs}
		g := Generation{ID: "gen-1", SpaceID: "space-0"}
		if numSpaces > 1 {
			g.SpacesProjected = true
			g.Spaces = make([]GenerationSpace, numSpaces)
			for s := range numSpaces {
				role := SpaceEvaluation
				if s == 0 {
					role = SpaceServed
				}
				g.Spaces[s] = GenerationSpace{ID: "space-" + strconv.Itoa(s), Role: role, OwnerPluginID: "embedder"}
			}
		}
		data := make([]EmbeddingData, 0, numSpaces*numSegs)
		for s := range numSpaces {
			spaceID := "space-" + strconv.Itoa(s)
			for i := range numSegs {
				data = append(data, EmbeddingData{
					Artifact: Embedding{SegmentID: segs[i].ID, SpaceID: spaceID},
				})
			}
		}
		return seg, g, data
	}

	for _, tc := range []struct {
		name   string
		spaces int
		segs   int
	}{
		{"single_space/segs=16", 1, 16},
		{"single_space/segs=128", 1, 128},
		{"single_space/segs=1024", 1, 1024},
		{"multi_space/spaces=3/segs=16", 3, 16},
		{"multi_space/spaces=3/segs=128", 3, 128},
		{"multi_space/spaces=3/segs=1024", 3, 1024},
	} {
		seg, g, data := buildFixture(tc.spaces, tc.segs)
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				if err := CheckCoverage(seg, g, data); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
