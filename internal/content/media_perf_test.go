package content

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"math/rand/v2"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// --- Legacy reference implementations for differential parity & benchmarks ---

type legacyTranscriptMetadata struct {
	DurationMS *int64 `json:"duration_ms"`
	Segments   []struct {
		PartKey   string `json:"part_key"`
		StartRune int    `json:"start_rune"`
		EndRune   int    `json:"end_rune"`
		StartMS   *int64 `json:"start_ms"`
		EndMS     *int64 `json:"end_ms"`
	} `json:"segments"`
}

func legacyDecodeTranscript(raw json.RawMessage) legacyTranscriptMetadata {
	var transcript legacyTranscriptMetadata
	if len(raw) > 0 && json.Unmarshal(raw, &transcript) != nil {
		return legacyTranscriptMetadata{}
	}
	return transcript
}

func legacyAudioTranscriptProjection(v Version, seg Segmentation) Segmentation {
	if !v.HasAudioPart() {
		return seg
	}
	raw, _ := json.Marshal(v.Extensions[audioTranscriptExtension].Data)
	transcript := legacyDecodeTranscript(raw)
	cloned := false
	for i, p := range seg.Segments {
		anchor := transcript.audioAnchor(p, true)
		if anchor == nil {
			continue
		}
		if !cloned {
			seg.Segments = slices.Clone(seg.Segments)
			cloned = true
		}
		seg.Segments[i].Derivation.Modality = ModalityAudio
		seg.Segments[i].Derivation.Temporal = anchor
	}
	return seg
}

func (t legacyTranscriptMetadata) audioAnchor(p Segment, playable bool) *TemporalAnchor {
	if p.Start >= p.End || p.Derivation.Region != nil ||
		(p.Derivation.InferredModality() != ModalityText && p.Derivation.Modality != ModalityAudio) {
		return nil
	}
	if p.Derivation.Temporal.Valid() {
		return p.Derivation.Temporal
	}
	ranges := p.Derivation.SourceRanges
	if len(ranges) == 0 {
		ranges = []SourceRange{{PartKey: p.PartKey, Start: p.Start, End: p.End}}
	}
	var anchor *TemporalAnchor
	for _, r := range ranges {
		window := t.rangeAnchor(r, playable)
		if window == nil {
			continue
		}
		if anchor == nil {
			anchor = window
		} else {
			anchor.StartMS = min(anchor.StartMS, window.StartMS)
			anchor.EndMS = max(anchor.EndMS, window.EndMS)
		}
	}
	return anchor
}

func (t legacyTranscriptMetadata) rangeAnchor(r SourceRange, playable bool) *TemporalAnchor {
	if r.Start >= r.End {
		return nil
	}
	knownDuration := t.DurationMS != nil && *t.DurationMS >= 0
	var anchor *TemporalAnchor
	var lastRune int
	var lastMS int64
	for _, span := range t.Segments {
		if span.PartKey != r.PartKey || span.StartRune < 0 || span.EndRune <= span.StartRune ||
			span.StartMS == nil || span.EndMS == nil || *span.StartMS < 0 || *span.EndMS < *span.StartMS ||
			knownDuration && *span.EndMS > *t.DurationMS {
			continue
		}
		if span.EndRune > lastRune {
			lastRune, lastMS = span.EndRune, *span.EndMS
		}
		if r.Start >= span.EndRune || span.StartRune >= r.End {
			continue
		}
		if anchor == nil {
			anchor = &TemporalAnchor{Unit: TemporalUnit, StartMS: *span.StartMS, EndMS: *span.EndMS}
		} else {
			anchor.StartMS = min(anchor.StartMS, *span.StartMS)
			anchor.EndMS = max(anchor.EndMS, *span.EndMS)
		}
	}
	if !playable || !knownDuration {
		return anchor
	}
	if lastRune > 0 && r.End > lastRune {
		if anchor == nil {
			return &TemporalAnchor{Unit: TemporalUnit, StartMS: lastMS, EndMS: *t.DurationMS}
		}
		anchor.EndMS = *t.DurationMS
	}
	if anchor != nil {
		return anchor
	}
	number, found := strings.CutPrefix(r.PartKey, "body-")
	if n, err := strconv.Atoi(number); found && err == nil && n > 0 {
		return &TemporalAnchor{Unit: TemporalUnit, EndMS: *t.DurationMS}
	}
	return nil
}

type legacyVerifiedReader struct {
	body      io.ReadCloser
	want      string
	remaining int64
	hash      hash.Hash
	err       error
}

func newLegacyVerifiedReader(body io.ReadCloser, b Blob) io.ReadCloser {
	return &legacyVerifiedReader{body: body, want: b.SHA256, remaining: b.Size, hash: sha256.New()}
}

func (v *legacyVerifiedReader) Read(p []byte) (int, error) {
	if v.err != nil {
		return 0, v.err
	}
	if int64(len(p)) > v.remaining {
		p = p[:v.remaining]
	}
	n, err := v.body.Read(p)
	v.hash.Write(p[:n])
	v.remaining -= int64(n)
	if v.remaining > 0 {
		if errors.Is(err, io.EOF) {
			v.err = fmt.Errorf("object shorter than its identity: %w", ErrArtifactCorrupt)
			return n, v.err
		}
		return n, err
	}
	var extra [1]byte
	m, probe := io.ReadFull(v.body, extra[:])
	switch {
	case m > 0 || hex.EncodeToString(v.hash.Sum(nil)) != v.want:
		v.err = fmt.Errorf("object differs from its identity: %w", ErrArtifactCorrupt)
		return 0, v.err
	case probe != nil && !errors.Is(probe, io.EOF):
		v.err = fmt.Errorf("object end unreadable: %w", probe)
		return 0, v.err
	}
	v.err = io.EOF
	return n, nil
}

func (v *legacyVerifiedReader) Close() error { return v.body.Close() }

// --- Parity tests ---

func audioVersion(mediaType string, data map[string]any) Version {
	v := Version{
		ID: "version_audio_perf",
		Manifest: Manifest{
			Kind: "manifest",
			Parts: []Part{
				{Key: "source", Role: "audio", Content: Text{Kind: "blob", BlobID: "blob_audio", MediaType: mediaType}},
				{Key: "body-1", Role: "body", Content: Text{Kind: "text", Text: "transcript text"}},
			},
		},
	}
	if data != nil {
		v.Extensions = Extensions{
			audioTranscriptExtension: {SchemaVersion: "1", Data: data},
		}
	}
	return v
}

func TestAudioTranscriptProjectionEdgeCasesParity(t *testing.T) {
	type customSpan struct {
		PartKey   string `json:"part_key"`
		StartRune int    `json:"start_rune"`
		EndRune   int    `json:"end_rune"`
		StartMS   int64  `json:"start_ms"`
		EndMS     int64  `json:"end_ms"`
	}

	existingAnchor := &TemporalAnchor{Unit: TemporalUnit, StartMS: 777, EndMS: 888}
	region := &ImageRegion{CoordinateSystem: "normalized_bbox", X: 0, Y: 0, Width: 1, Height: 1}

	baseSegments := []Segment{
		{ID: "s0", PartKey: "body-1", Start: 0, End: 5},
		{ID: "s1", PartKey: "body-1", Start: 4, End: 12},
		{ID: "s2", PartKey: "body-1", Start: 12, End: 18}, // gap
		{ID: "s3", PartKey: "body-1", Start: 20, End: 35}, // crosses cutoff
		{ID: "s4", PartKey: "body-1", Start: 40, End: 60}, // after cutoff
		{ID: "s5", PartKey: "body-2", Start: 0, End: 10},  // body-N fallback
		{ID: "s6", PartKey: "body-0", Start: 0, End: 10},  // non-positive body-N
		{ID: "s7", PartKey: "body--1", Start: 0, End: 10},
		{ID: "s8", PartKey: "body-abc", Start: 0, End: 10},
		{ID: "s9", PartKey: "title", Start: 0, End: 10},
		{ID: "s10", PartKey: "", Start: 0, End: 5},       // empty part key
		{ID: "s11", PartKey: "body-1", Start: 5, End: 5}, // zero-width
		{ID: "s12", PartKey: "body-1", Start: 0, End: 5, Derivation: SegmentDerivation{Temporal: existingAnchor}},
		{ID: "s13", PartKey: "body-1", Start: 0, End: 5, Derivation: SegmentDerivation{Region: region}},
		{ID: "s14", PartKey: "body-1", Start: 0, End: 5, Derivation: SegmentDerivation{Modality: ModalityVideo}},
		{ID: "s15", PartKey: "body-1", Start: 0, End: 5, Derivation: SegmentDerivation{Modality: ModalityAudio}},
		{
			ID: "s16", PartKey: "title", Start: 0, End: 10,
			Derivation: SegmentDerivation{
				SourceRanges: []SourceRange{
					{PartKey: "title", Start: 0, End: 10},
					{PartKey: "body-1", Start: 4, End: 35},
					{PartKey: "body-2", Start: 0, End: 5},
				},
			},
		},
	}

	cases := []struct {
		name      string
		mediaType string
		data      map[string]any
		segments  []Segment
	}{
		{
			name:      "unsorted and overlapping spans with duplicate end_rune tie",
			mediaType: "audio/mpeg",
			data: map[string]any{
				"duration_ms": float64(10000),
				"extra_field": "ignored",
				"segments": []any{
					// Duplicate max end_rune=30: first input (end_ms=2500) must win lastMS over second (end_ms=2900).
					map[string]any{"part_key": "body-1", "start_rune": float64(25), "end_rune": float64(30), "start_ms": float64(2000), "end_ms": float64(2500)},
					map[string]any{"part_key": "body-1", "start_rune": float64(22), "end_rune": float64(30), "start_ms": float64(1900), "end_ms": float64(2900)},
					// Enclosing nested span covering [0, 28) with earlier start_ms and larger end_ms.
					map[string]any{"part_key": "body-1", "start_rune": float64(0), "end_rune": float64(28), "start_ms": float64(50), "end_ms": float64(4000)},
					// Inner smaller span with later start_ms and smaller end_ms.
					map[string]any{"part_key": "body-1", "start_rune": float64(5), "end_rune": float64(10), "start_ms": float64(300), "end_ms": float64(600)},
					// Empty part key span.
					map[string]any{"part_key": "", "start_rune": float64(0), "end_rune": float64(3), "start_ms": float64(10), "end_ms": float64(20)},
					// Invalid spans mixed in.
					map[string]any{"part_key": "body-1", "start_rune": float64(-1), "end_rune": float64(5), "start_ms": float64(0), "end_ms": float64(10)},
					map[string]any{"part_key": "body-1", "start_rune": float64(5), "end_rune": float64(5), "start_ms": float64(0), "end_ms": float64(10)},
					map[string]any{"part_key": "body-1", "start_rune": float64(0), "end_rune": float64(5), "start_ms": nil, "end_ms": float64(10)},
					map[string]any{"part_key": "body-1", "start_rune": float64(0), "end_rune": float64(5), "start_ms": float64(500), "end_ms": float64(400)},
					map[string]any{"part_key": "body-1", "start_rune": float64(0), "end_rune": float64(5), "start_ms": float64(0), "end_ms": float64(10001)},
					nil,
				},
			},
			segments: baseSegments,
		},
		{
			name:      "mixed Go integer types and json.Number and typed map slice",
			mediaType: "Audio/OGG",
			data: map[string]any{
				"duration_ms": json.Number("8500"),
				"segments": []map[string]any{
					{"part_key": "body-1", "start_rune": int(0), "end_rune": int32(6), "start_ms": int64(100), "end_ms": uint64(350)},
					{"part_key": "body-1", "start_rune": uint(6), "end_rune": uint16(12), "start_ms": uint32(350), "end_ms": json.Number("900")},
					{"part_key": "body-1", "start_rune": int8(20), "end_rune": int16(25), "start_ms": uint8(10), "end_ms": int64(2200)},
					nil,
				},
			},
			segments: baseSegments,
		},
		{
			name:      "zero duration_ms with zero-ms spans and body-N fallback",
			mediaType: "audio/wav",
			data: map[string]any{
				"duration_ms": float64(0),
				"segments": []any{
					map[string]any{"part_key": "body-1", "start_rune": float64(0), "end_rune": float64(5), "start_ms": float64(0), "end_ms": float64(0)},
					map[string]any{"part_key": "body-1", "start_rune": float64(5), "end_rune": float64(10), "start_ms": float64(0), "end_ms": float64(1)},
				},
			},
			segments: baseSegments,
		},
		{
			name:      "negative duration_ms disables duration bound and tail extension",
			mediaType: "audio/mpeg",
			data: map[string]any{
				"duration_ms": float64(-10),
				"segments": []any{
					map[string]any{"part_key": "body-1", "start_rune": float64(0), "end_rune": float64(10), "start_ms": float64(100), "end_ms": float64(500)},
				},
			},
			segments: baseSegments,
		},
		{
			name:      "nil duration_ms",
			mediaType: "audio/mpeg",
			data: map[string]any{
				"duration_ms": nil,
				"segments": []any{
					map[string]any{"part_key": "body-1", "start_rune": float64(0), "end_rune": float64(10), "start_ms": float64(100), "end_ms": float64(500)},
				},
			},
			segments: baseSegments,
		},
		{
			name:      "nil extension data still promotes pre-anchored segments",
			mediaType: "audio/mpeg",
			data:      nil,
			segments:  baseSegments,
		},
		{
			name:      "fallback: custom struct slice",
			mediaType: "audio/mpeg",
			data: map[string]any{
				"duration_ms": int64(5000),
				"segments": []customSpan{
					{PartKey: "body-1", StartRune: 0, EndRune: 10, StartMS: 100, EndMS: 500},
				},
			},
			segments: baseSegments,
		},
		{
			name:      "fallback: case-folded keys",
			mediaType: "audio/mpeg",
			data: map[string]any{
				"Duration_MS": float64(5000),
				"Segments": []any{
					map[string]any{"Part_Key": "body-1", "Start_Rune": float64(0), "End_Rune": float64(10), "Start_MS": float64(100), "End_MS": float64(500)},
				},
			},
			segments: baseSegments,
		},
		{
			name:      "fallback: float32 numeric type",
			mediaType: "audio/mpeg",
			data: map[string]any{
				"duration_ms": float32(5000),
				"segments": []any{
					map[string]any{"part_key": "body-1", "start_rune": float32(0), "end_rune": float32(10), "start_ms": float32(100), "end_ms": float32(500)},
				},
			},
			segments: baseSegments,
		},
		{
			name:      "fallback: fractional float64 invalidates transcript",
			mediaType: "audio/mpeg",
			data: map[string]any{
				"duration_ms": float64(5000.5),
				"segments": []any{
					map[string]any{"part_key": "body-1", "start_rune": float64(0), "end_rune": float64(10), "start_ms": float64(100), "end_ms": float64(500)},
				},
			},
			segments: baseSegments,
		},
		{
			name:      "fallback: NaN duration invalidates transcript",
			mediaType: "audio/mpeg",
			data: map[string]any{
				"duration_ms": math.NaN(),
				"segments": []any{
					map[string]any{"part_key": "body-1", "start_rune": float64(0), "end_rune": float64(10), "start_ms": float64(100), "end_ms": float64(500)},
				},
			},
			segments: baseSegments,
		},
		{
			name:      "fallback: wrong type in segment invalidates entire transcript",
			mediaType: "audio/mpeg",
			data: map[string]any{
				"duration_ms": float64(5000),
				"segments": []any{
					map[string]any{"part_key": "body-1", "start_rune": float64(0), "end_rune": float64(10), "start_ms": float64(100), "end_ms": float64(500)},
					map[string]any{"part_key": "body-1", "start_rune": float64(10), "end_rune": float64(10), "start_ms": "bad", "end_ms": float64(600)},
				},
			},
			segments: baseSegments,
		},
		{
			name:      "fallback: non-slice segments invalidates transcript",
			mediaType: "audio/mpeg",
			data: map[string]any{
				"duration_ms": float64(5000),
				"segments":    "not-an-array",
			},
			segments: baseSegments,
		},
		{
			name:      "fallback: large float64 beyond 2^53",
			mediaType: "audio/mpeg",
			data: map[string]any{
				"duration_ms": float64(-1 << 63),
				"segments": []any{
					map[string]any{"part_key": "body-1", "start_rune": float64(0), "end_rune": float64(10), "start_ms": float64(100), "end_ms": float64(500)},
				},
			},
			segments: baseSegments,
		},
		{
			name:      "fallback: invalid json.Number leading zero",
			mediaType: "audio/mpeg",
			data: map[string]any{
				"duration_ms": json.Number("05000"),
				"segments": []any{
					map[string]any{"part_key": "body-1", "start_rune": float64(0), "end_rune": float64(10), "start_ms": float64(100), "end_ms": float64(500)},
				},
			},
			segments: baseSegments,
		},
		{
			name:      "non-audio version untouched",
			mediaType: "video/mp4",
			data: map[string]any{
				"duration_ms": float64(5000),
				"segments": []any{
					map[string]any{"part_key": "body-1", "start_rune": float64(0), "end_rune": float64(10), "start_ms": float64(100), "end_ms": float64(500)},
				},
			},
			segments: baseSegments,
		},
		{
			name:      "empty segmentation untouched",
			mediaType: "audio/mpeg",
			data: map[string]any{
				"duration_ms": float64(5000),
				"segments": []any{
					map[string]any{"part_key": "body-1", "start_rune": float64(0), "end_rune": float64(10), "start_ms": float64(100), "end_ms": float64(500)},
				},
			},
			segments: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := audioVersion(tc.mediaType, tc.data)
			seg := Segmentation{ID: "seg_1", VersionID: v.ID, Segments: slices.Clone(tc.segments)}
			want := legacyAudioTranscriptProjection(v, Segmentation{ID: "seg_1", VersionID: v.ID, Segments: slices.Clone(tc.segments)})
			got := v.AudioTranscriptProjection(seg)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("AudioTranscriptProjection mismatch:\ngot:  %+v\nwant: %+v", got.Segments, want.Segments)
			}
		})
	}
}

func TestAudioTranscriptProjectionRandomizedParity(t *testing.T) {
	rng := rand.New(rand.NewPCG(20261210, 34725))
	partKeys := []string{"body-1", "body-2", "body-0", "title", "other", ""}

	for trial := range 200 {
		var durVal any
		switch rng.IntN(5) {
		case 0:
			durVal = nil
		case 1:
			durVal = float64(-5)
		case 2:
			durVal = float64(0)
		default:
			durVal = float64(rng.IntN(20000) + 100)
		}

		numSpans := rng.IntN(60)
		singlePart := trial%2 == 0
		nested := trial%3 == 0
		rawSpans := make([]any, 0, numSpans)
		cursor := 0
		for range numSpans {
			pk := "body-1"
			if !singlePart {
				pk = partKeys[rng.IntN(len(partKeys))]
			}
			var sr, er int
			var sms, ems any
			if nested {
				sr = rng.IntN(200) - 5 // include occasional negative start_rune
				er = sr + rng.IntN(80) - 2
				s := int64(rng.IntN(12000) - 50)
				e := s + int64(rng.IntN(4000)-50)
				sms, ems = float64(s), float64(e)
			} else {
				sr = cursor + rng.IntN(5)
				er = sr + rng.IntN(15) + 1
				cursor = er
				s := int64(sr * 50)
				e := int64(er * 50)
				sms, ems = float64(s), float64(e)
			}
			if rng.IntN(20) == 0 {
				sms = nil
			}
			rawSpans = append(rawSpans, map[string]any{
				"part_key":   pk,
				"start_rune": float64(sr),
				"end_rune":   float64(er),
				"start_ms":   sms,
				"end_ms":     ems,
			})
		}
		if trial%4 == 0 {
			rng.Shuffle(len(rawSpans), func(i, j int) { rawSpans[i], rawSpans[j] = rawSpans[j], rawSpans[i] })
		}

		data := map[string]any{"segments": rawSpans}
		if durVal != nil || rng.IntN(2) == 0 {
			data["duration_ms"] = durVal
		}
		v := audioVersion("audio/mpeg", data)

		numSegs := rng.IntN(30) + 1
		segs := make([]Segment, numSegs)
		for i := range segs {
			pk := "body-1"
			if !singlePart || rng.IntN(4) == 0 {
				pk = partKeys[rng.IntN(len(partKeys))]
			}
			s := rng.IntN(260) - 5
			e := s + rng.IntN(60)
			seg := Segment{ID: fmt.Sprintf("seg_%d", i), PartKey: pk, Start: s, End: e}
			if rng.IntN(4) == 0 {
				rc := rng.IntN(3) + 1
				ranges := make([]SourceRange, rc)
				for k := range ranges {
					rs := rng.IntN(260) - 5
					ranges[k] = SourceRange{
						PartKey: partKeys[rng.IntN(len(partKeys))],
						Start:   rs,
						End:     rs + rng.IntN(50),
					}
				}
				seg.Derivation.SourceRanges = ranges
			}
			segs[i] = seg
		}

		want := legacyAudioTranscriptProjection(v, Segmentation{ID: "s", VersionID: v.ID, Segments: slices.Clone(segs)})
		got := v.AudioTranscriptProjection(Segmentation{ID: "s", VersionID: v.ID, Segments: slices.Clone(segs)})
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("trial %d AudioTranscriptProjection mismatch:\ngot:  %+v\nwant: %+v", trial, got.Segments, want.Segments)
		}

		// Also verify decodeTranscript(raw).audioAnchor parity for playable=false and playable=true.
		raw, err := json.Marshal(data)
		if err != nil {
			t.Fatalf("trial %d marshal: %v", trial, err)
		}
		gotT := decodeTranscript(raw)
		wantT := legacyDecodeTranscript(raw)
		if (gotT.DurationMS == nil) != (wantT.DurationMS == nil) ||
			(gotT.DurationMS != nil && *gotT.DurationMS != *wantT.DurationMS) {
			t.Fatalf("trial %d DurationMS mismatch: got %v, want %v", trial, gotT.DurationMS, wantT.DurationMS)
		}
		for _, playable := range []bool{false, true} {
			for i, p := range segs {
				ga := gotT.audioAnchor(p, playable)
				wa := wantT.audioAnchor(p, playable)
				if !reflect.DeepEqual(ga, wa) {
					t.Fatalf("trial %d seg %d playable=%v anchor mismatch: got %+v, want %+v", trial, i, playable, ga, wa)
				}
			}
		}
	}
}

func TestVerifiedReaderParityAndEdgeCases(t *testing.T) {
	payloads := [][]byte{
		{},
		[]byte("x"),
		bytes.Repeat([]byte("audio-frame-"), 17),
		bytes.Repeat([]byte("0123456789abcdef"), 512),
	}
	bufSizes := []int{1, 7, 64, 4096, 16384}

	readWithBuf := func(r io.ReadCloser, bufSize int) ([]byte, error) {
		defer r.Close()
		var out []byte
		buf := make([]byte, bufSize)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				out = append(out, buf[:n]...)
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					return out, nil
				}
				return out, err
			}
		}
	}

	for _, payload := range payloads {
		blob := Blob{SHA256: Hash(payload), Size: int64(len(payload))}
		for _, bs := range bufSizes {
			got, err := readWithBuf(VerifiedReader(io.NopCloser(bytes.NewReader(payload)), blob), bs)
			if err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("exact len=%d buf=%d: got len=%d err=%v", len(payload), bs, len(got), err)
			}
		}

		// Uppercase hex must fail (matching lowercase hex.EncodeToString behavior).
		upperBlob := Blob{SHA256: strings.ToUpper(blob.SHA256), Size: blob.Size}
		if _, err := io.ReadAll(VerifiedReader(io.NopCloser(bytes.NewReader(payload)), upperBlob)); !errors.Is(err, ErrArtifactCorrupt) {
			t.Fatalf("uppercase sha256 len=%d: got %v, want ErrArtifactCorrupt", len(payload), err)
		}

		// Wrong-length hex must fail.
		for _, badWant := range []string{"", "deadbeef", blob.SHA256 + "00"} {
			badBlob := Blob{SHA256: badWant, Size: blob.Size}
			if _, err := io.ReadAll(VerifiedReader(io.NopCloser(bytes.NewReader(payload)), badBlob)); !errors.Is(err, ErrArtifactCorrupt) {
				t.Fatalf("bad want %q len=%d: got %v, want ErrArtifactCorrupt", badWant, len(payload), err)
			}
		}

		// Bit flips at start, middle, end must withhold final bytes and return ErrArtifactCorrupt.
		if len(payload) > 0 {
			for _, pos := range []int{0, len(payload) / 2, len(payload) - 1} {
				altered := bytes.Clone(payload)
				altered[pos] ^= 0x80
				got, err := io.ReadAll(VerifiedReader(io.NopCloser(bytes.NewReader(altered)), blob))
				if !errors.Is(err, ErrArtifactCorrupt) || len(got) >= len(payload) {
					t.Fatalf("altered len=%d pos=%d: got %d bytes, err=%v", len(payload), pos, len(got), err)
				}
			}
		}

		// End-probe failure with mismatched digest still returns ErrArtifactCorrupt (same precedence as legacy).
		if len(payload) > 0 {
			altered := bytes.Clone(payload)
			altered[0] ^= 1
			probeErr := errors.New("socket closed")
			gotNew, errNew := io.ReadAll(VerifiedReader(io.NopCloser(io.MultiReader(bytes.NewReader(altered), failingReader{probeErr})), blob))
			gotOld, errOld := io.ReadAll(newLegacyVerifiedReader(io.NopCloser(io.MultiReader(bytes.NewReader(altered), failingReader{probeErr})), blob))
			if !errors.Is(errNew, ErrArtifactCorrupt) || !errors.Is(errOld, ErrArtifactCorrupt) || len(gotNew) != len(gotOld) {
				t.Fatalf("altered+probeErr mismatch: new=(%d,%v) old=(%d,%v)", len(gotNew), errNew, len(gotOld), errOld)
			}
		}

		// Subsequent reads after EOF must keep returning io.EOF.
		vr := VerifiedReader(io.NopCloser(bytes.NewReader(payload)), blob)
		if _, err := io.ReadAll(vr); err != nil {
			t.Fatalf("readall len=%d: %v", len(payload), err)
		}
		var b [1]byte
		if n, err := vr.Read(b[:]); n != 0 || !errors.Is(err, io.EOF) {
			t.Fatalf("post-EOF read len=%d: n=%d err=%v", len(payload), n, err)
		}
	}

	// Verify VerifiedReader.Read itself performs zero allocations on the happy path.
	data := bytes.Repeat([]byte("harbour "), 512)
	blob := Blob{SHA256: Hash(data), Size: int64(len(data))}
	buf := make([]byte, len(data))
	var reader bytes.Reader
	body := io.NopCloser(&reader)
	vr := &verifiedReader{body: body, want: blob.SHA256, hash: sha256.New()}
	allocs := testing.AllocsPerRun(50, func() {
		reader.Reset(data)
		vr.remaining = blob.Size
		vr.err = nil
		vr.hash.Reset()
		for {
			_, err := vr.Read(buf)
			if errors.Is(err, io.EOF) {
				return
			}
			if err != nil {
				t.Fatalf("unexpected read err: %v", err)
			}
		}
	})
	if allocs != 0 {
		t.Fatalf("VerifiedReader.Read allocated %.1f times/op, want 0", allocs)
	}
}

// --- Paired Benchmarks ---

func makeTranscriptBenchFixture(numParts, spansPerPart, numSegs int, nested bool) (Version, Segmentation) {
	totalSpans := numParts * spansPerPart
	rawSpans := make([]any, 0, totalSpans)
	maxMS := int64(0)
	for p := range numParts {
		pk := fmt.Sprintf("body-%d", p+1)
		if nested {
			rawSpans = append(rawSpans, map[string]any{
				"part_key":   pk,
				"start_rune": float64(0),
				"end_rune":   float64(spansPerPart * 12),
				"start_ms":   float64(0),
				"end_ms":     float64(spansPerPart * 400),
			})
		}
		for i := range spansPerPart {
			if nested && i == 0 {
				continue
			}
			sr := i * 12
			er := sr + 10
			sms := int64(i * 400)
			ems := sms + 380
			if ems > maxMS {
				maxMS = ems
			}
			rawSpans = append(rawSpans, map[string]any{
				"part_key":   pk,
				"start_rune": float64(sr),
				"end_rune":   float64(er),
				"start_ms":   float64(sms),
				"end_ms":     float64(ems),
			})
		}
	}
	v := audioVersion("audio/mpeg", map[string]any{
		"duration_ms": float64(maxMS + 5000),
		"segments":    rawSpans,
	})
	segs := make([]Segment, numSegs)
	for i := range numSegs {
		pk := fmt.Sprintf("body-%d", (i%numParts)+1)
		spanStep := max(1, spansPerPart/max(1, numSegs/numParts))
		startSpan := (i / numParts) * spanStep
		sr := startSpan * 12
		er := sr + spanStep*12
		segs[i] = Segment{
			ID:      fmt.Sprintf("seg_%d", i),
			PartKey: pk,
			Start:   sr,
			End:     er,
		}
	}
	return v, Segmentation{ID: "seg_bench", VersionID: v.ID, Segments: segs}
}

func BenchmarkAudioTranscriptProjection(b *testing.B) {
	scenarios := []struct {
		name         string
		numParts     int
		spansPerPart int
		numSegs      int
		nested       bool
	}{
		{"SinglePart_1000Spans_100Segs", 1, 1000, 100, false},
		{"SinglePart_4500Spans_200Segs", 1, 4500, 200, false},
		{"MultiPart_2000Spans_100Segs", 4, 500, 100, false},
		{"NestedOverlapping_1000Spans_100Segs", 1, 1000, 100, true},
	}

	for _, sc := range scenarios {
		v, seg := makeTranscriptBenchFixture(sc.numParts, sc.spansPerPart, sc.numSegs, sc.nested)
		b.Run(sc.name+"/Legacy", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				out := legacyAudioTranscriptProjection(v, seg)
				if len(out.Segments) != len(seg.Segments) {
					b.Fatal("unexpected length")
				}
			}
		})
		b.Run(sc.name+"/New", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				out := v.AudioTranscriptProjection(seg)
				if len(out.Segments) != len(seg.Segments) {
					b.Fatal("unexpected length")
				}
			}
		})
	}
}

func BenchmarkTranscriptRangeAnchor(b *testing.B) {
	for _, tc := range []struct {
		name   string
		spans  int
		nested bool
	}{
		{"Monotonic_4500Spans", 4500, false},
		{"Nested_1000Spans", 1000, true},
	} {
		v, seg := makeTranscriptBenchFixture(1, tc.spans, 200, tc.nested)
		raw, err := json.Marshal(v.Extensions[audioTranscriptExtension].Data)
		if err != nil {
			b.Fatal(err)
		}
		legacyT := legacyDecodeTranscript(raw)
		newT := decodeTranscript(raw)
		ranges := make([]SourceRange, len(seg.Segments))
		for i, s := range seg.Segments {
			ranges[i] = SourceRange{PartKey: s.PartKey, Start: s.Start, End: s.End}
		}

		b.Run(tc.name+"/Legacy", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				for _, r := range ranges {
					if a := legacyT.rangeAnchor(r, true); a == nil {
						b.Fatal("expected anchor")
					}
				}
			}
		})
		b.Run(tc.name+"/New", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				for _, r := range ranges {
					if a := newT.rangeAnchor(r, true); a == nil {
						b.Fatal("expected anchor")
					}
				}
			}
		})
	}
}

func BenchmarkVerifiedReader(b *testing.B) {
	for _, tc := range []struct {
		name string
		size int
	}{
		{"4KB", 4 << 10},
		{"64KB", 64 << 10},
	} {
		payload := bytes.Repeat([]byte("a1b2c3d4e5f6g7h8"), tc.size/16)
		blob := Blob{SHA256: Hash(payload), Size: int64(len(payload))}
		buf := make([]byte, 8<<10)

		b.Run(tc.name+"/Legacy", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(payload)))
			var r bytes.Reader
			body := io.NopCloser(&r)
			for b.Loop() {
				r.Reset(payload)
				vr := newLegacyVerifiedReader(body, blob)
				for {
					_, err := vr.Read(buf)
					if errors.Is(err, io.EOF) {
						break
					}
					if err != nil {
						b.Fatal(err)
					}
				}
			}
		})
		b.Run(tc.name+"/New", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(payload)))
			var r bytes.Reader
			body := io.NopCloser(&r)
			for b.Loop() {
				r.Reset(payload)
				vr := VerifiedReader(body, blob)
				for {
					_, err := vr.Read(buf)
					if errors.Is(err, io.EOF) {
						break
					}
					if err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}
