package plugins

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

// The legacy* functions below are verbatim copies of the validation code this
// file's optimizations replaced. Parity tests compare every verdict, Issue
// code, path and message against them; the paired benchmarks measure them.

func legacyCheckEmbedQueryOutput(raw []byte, space string, m *Manifest) []Issue {
	if len(raw) > EmbedQueryMaxResponseBytes {
		return []Issue{{Code: CodeResponseTooLarge, Message: fmt.Sprintf("the response is %d bytes; an embed_query answer is at most %d", len(raw), EmbedQueryMaxResponseBytes)}}
	}
	if issues := ValidateDocument("ingestion-embed-query-response.schema.json", raw); len(issues) > 0 {
		return issues
	}
	var answer struct {
		Vector []float64 `json:"vector"`
	}
	if err := json.Unmarshal(raw, &answer); err != nil {
		return []Issue{{Code: CodeSchema, Path: "/vector", Message: err.Error()}}
	}
	if issue := legacyCheckVector("/vector", space, answer.Vector, m); issue != nil {
		return []Issue{*issue}
	}
	return nil
}

func legacyCheckVector[T float32 | float64](path, space string, vector []T, m *Manifest) *Issue {
	declared, ok := DeclaredSpace(m, space)
	if !ok {
		return &Issue{Code: CodeUnrequestedSpace, Path: path, Message: fmt.Sprintf("space %q is not declared by the manifest", space)}
	}
	if len(vector) != declared.Dimensions {
		return &Issue{Code: CodeDimensionMismatch, Path: path,
			Message: fmt.Sprintf("%d numbers; space %q declares %d dimensions", len(vector), space, declared.Dimensions)}
	}
	zero := true
	for i, x := range vector {
		f64 := float64(x)
		if math.IsNaN(f64) || math.IsInf(float64(float32(x)), 0) {
			return &Issue{Code: CodeInvalidVector, Path: fmt.Sprintf("%s/%d", path, i), Message: fmt.Sprintf("%v does not fit a finite 32-bit float", x)}
		}
		if x != 0 {
			zero = false
		}
	}
	if zero && declared.Metric == "cosine" {
		return &Issue{Code: CodeInvalidVector, Path: path, Message: fmt.Sprintf("an all-zero vector has no direction, so space %q (cosine) cannot rank it", space)}
	}
	return nil
}

func legacyVectorIssues(path string, vectors map[string][]float32, requested []string, m *Manifest) []Issue {
	if len(requested) == 1 && len(vectors) == 1 {
		id := requested[0]
		if vec, ok := vectors[id]; ok {
			if issue := legacyCheckVector(path+"/"+pointerToken(id), id, vec, m); issue != nil {
				return []Issue{*issue}
			}
			return nil
		}
	}
	var issues []Issue
	wanted := make(map[string]bool, len(requested))
	for _, id := range requested {
		wanted[id] = true
		if _, ok := vectors[id]; !ok {
			issues = append(issues, Issue{Code: CodeMissingVector, Path: path,
				Message: fmt.Sprintf("no vector for space %q; return one vector for every requested space (%v)", id, requested)})
		}
	}
	ids := make([]string, 0, len(vectors))
	for id := range vectors {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if !wanted[id] {
			issues = append(issues, Issue{Code: CodeUnrequestedSpace, Path: path + "/" + pointerToken(id),
				Message: fmt.Sprintf("a vector for space %q, which the request does not ask for (requested: %v)", id, requested)})
			continue
		}
		if issue := legacyCheckVector(path+"/"+pointerToken(id), id, vectors[id], m); issue != nil {
			issues = append(issues, *issue)
		}
	}
	return issues
}

func legacyLexicalTextIssue(text string) (string, string) {
	if strings.ContainsRune(text, 0) || !utf8.ValidString(text) {
		return CodeInvalidLexicalText, "the lexical text contains a NUL character or invalid UTF-8, which the engine cannot index"
	} else if n := utf8.RuneCountInString(text); n > MaxLexicalTextRunes {
		return CodeLexicalTextTooLarge, fmt.Sprintf("the lexical text has %d code points; the engine indexes at most %d", n, MaxLexicalTextRunes)
	}
	return "", ""
}

func legacyProvenanceIssue(raw json.RawMessage) (string, string) {
	var provenance any
	_ = json.Unmarshal(raw, &provenance)
	compact, _ := json.Marshal(provenance)
	switch {
	case len(compact) > MaxProvenanceBytes:
		return CodeProvenanceTooLarge, fmt.Sprintf("the provenance serializes to %d bytes of JSON; the engine stores at most %d", len(compact), MaxProvenanceBytes)
	case containsNUL(provenance):
		return CodeInvalidProvenance, "the provenance contains a NUL character, which the engine cannot store"
	}
	return "", ""
}

func legacySourceSegmentIdentity(s IngestionSegment) string {
	if s.Temporal != nil {
		frame := int64(-1)
		if s.Temporal.FrameIndex != nil {
			frame = *s.Temporal.FrameIndex
		}
		identity := fmt.Sprintf("%s\x00temporal\x00%s\x00%d\x00%d\x00%d\x00%s", s.PartKey, s.Modality, s.Temporal.StartMS, s.Temporal.EndMS, frame, s.Temporal.DerivativeVariant)
		if s.Region != nil || s.Start != 0 || s.End != 0 || len(s.SourceRanges) > 0 {
			s.Temporal = nil
			identity += "\x00" + legacySourceSegmentIdentity(s)
		}
		return identity
	}
	if s.Region != nil {
		return fmt.Sprintf("%s\x00region\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s",
			s.PartKey, s.Region.CoordinateSystem,
			canonicalFloat(s.Region.X), canonicalFloat(s.Region.Y),
			canonicalFloat(s.Region.Width), canonicalFloat(s.Region.Height),
			s.Region.Label)
	}
	if len(s.SourceRanges) == 0 {
		return fmt.Sprintf("%s\x00%d\x00%d", s.PartKey, s.Start, s.End)
	}
	var b strings.Builder
	for _, r := range s.SourceRanges {
		fmt.Fprintf(&b, "%s\x00%d\x00%d\x00", r.PartKey, r.Start, r.End)
	}
	return b.String()
}

func legacySourceRangeIssues(path string, segment IngestionSegment, parts map[string]int, partOrder map[string]int) []Issue {
	var issues []Issue
	if segment.SourceRanges[0].PartKey != segment.PartKey || segment.SourceRanges[0].Start != segment.Start || segment.SourceRanges[0].End != segment.End {
		issues = append(issues, Issue{Code: CodeSourceRangeAnchor, Path: path + "/0",
			Message: fmt.Sprintf("the legacy anchor [%d, %d) of Part %q must equal the first source range", segment.Start, segment.End, segment.PartKey)})
	}
	seen := map[string]int{}
	lastPart := -1
	lastEnd := map[string]int{}
	packedRunes := 0
	validRanges := 0
	for i, r := range segment.SourceRanges {
		rangePath := fmt.Sprintf("%s/%d", path, i)
		length, known := parts[r.PartKey]
		if !known {
			issues = append(issues, Issue{Code: CodeUnknownPartKey, Path: rangePath + "/part_key",
				Message: fmt.Sprintf("Part key %q is not a Part of the request", r.PartKey)})
			continue
		}
		if r.Start >= r.End {
			issues = append(issues, Issue{Code: CodeSourceRangeEmpty, Path: rangePath,
				Message: fmt.Sprintf("source range [%d, %d) of Part %q must be non-empty", r.Start, r.End, r.PartKey)})
		} else if r.Start < 0 || r.End > length {
			issues = append(issues, Issue{Code: CodeOffsetOutOfRange, Path: rangePath,
				Message: fmt.Sprintf("source range [%d, %d) is outside Part %q, which has %d code points", r.Start, r.End, r.PartKey, length)})
		} else if r.End-r.Start > MaxSourceRangeRunes {
			issues = append(issues, Issue{Code: CodeSourceRangeTooLarge, Path: rangePath,
				Message: fmt.Sprintf("source range spans %d code points; at most %d are allowed", r.End-r.Start, MaxSourceRangeRunes)})
		} else {
			if validRanges > 0 {
				packedRunes += utf8.RuneCountInString(segment.SourceSeparator)
			}
			packedRunes += r.End - r.Start
			validRanges++
		}
		identity := fmt.Sprintf("%s\x00%d\x00%d", r.PartKey, r.Start, r.End)
		if first, duplicate := seen[identity]; duplicate {
			issues = append(issues, Issue{Code: CodeDuplicateSourceRange, Path: rangePath,
				Message: fmt.Sprintf("source range repeats /%s/%d", path, first)})
			continue
		} else {
			seen[identity] = i
		}
		order := partOrder[r.PartKey]
		if order < lastPart || (order == lastPart && r.Start < lastEnd[r.PartKey]) {
			issues = append(issues, Issue{Code: CodeSourceRangeOrder, Path: rangePath,
				Message: "source ranges must follow request Part order and be increasing without overlap within a Part"})
		}
		if order > lastPart {
			lastPart = order
		}
		if r.End > lastEnd[r.PartKey] {
			lastEnd[r.PartKey] = r.End
		}
	}
	if packedRunes > MaxPackedTextRunes {
		issues = append(issues, Issue{Code: CodePackedTextTooLarge, Path: path,
			Message: fmt.Sprintf("joined source ranges span %d code points including separators; at most %d are allowed", packedRunes, MaxPackedTextRunes)})
	}
	return issues
}

// --- fixtures ---

func ingestionPerfManifest(dims int, metric string) *Manifest {
	return &Manifest{
		ID:            "acme.embedder",
		Version:       "1.0.0",
		Compatibility: Compatibility{Engine: ">=0.1.0 <0.3.0", PluginAPI: ">=0.23.0 <0.24.0"},
		Contributions: Contributions{Ingestion: &Ingestion{Spaces: map[string]VectorSpace{
			"acme.small": {Version: "1", Model: "m", Dimensions: dims, Metric: metric, Indexes: []string{"text"}, QueryModalities: []string{"text"}},
			"acme.dot":   {Version: "1", Model: "m", Dimensions: dims, Metric: "dot", Indexes: []string{"text"}, QueryModalities: []string{"text"}},
		}}},
	}
}

func embedQueryBody(dims int) []byte {
	var b strings.Builder
	b.WriteString(`{"vector":[`)
	for i := range dims {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(math.Round(math.Sin(float64(i+1))*1e6)/1e6, 'g', -1, 64))
	}
	b.WriteString(`]}`)
	return []byte(b.String())
}

func sameIngestionIssues(t *testing.T, label string, got, want []Issue) {
	t.Helper()
	if len(got) == 0 && len(want) == 0 {
		return
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s:\n got  %+v\n want %+v", label, got, want)
	}
}

// --- parity tests ---

func TestEmbedQuerySinglePassParity(t *testing.T) {
	vec4 := `[0.25,-0.5,0.75,0.125]`
	cases := []string{
		`{"vector":` + vec4 + `}`,
		" \n\t{ \"vector\" : [ 0.25 , -0.5 ,0.75, 0.125 ] } \r\n",
		`{"\u0076ector":` + vec4 + `}`,
		`{"vector":[0,0,0,0]}`,
		`{"vector":[0,-0,0.0,0e10]}`,
		`{"vector":[1e39,1,1,1]}`,
		`{"vector":[-1e39,1,1,1]}`,
		`{"vector":[1e400,1,1,1]}`,
		`{"vector":[1e-400,1,1,1]}`,
		`{"vector":[3.4028234663852886e38,1,1,1]}`,
		`{"vector":[3.4028235677973366e38,1,1,1]}`,
		`{"vector":[1,2,3]}`,
		`{"vector":[1,2,3,4,5]}`,
		`{"vector":[]}`,
		`{"vector":[1,2,3,"4"]}`,
		`{"vector":[1,2,3,null]}`,
		`{"vector":[1,2,3,true]}`,
		`{"vector":[1,2,3,4],"extra":1}`,
		`{"extra":1,"vector":[1,2,3,4]}`,
		`{"vector":[1,2,3,4],"vector":[5,6,7,8]}`,
		`{"vector":[0,0,0,0],"vector":[5,6,7,8]}`,
		`{}`,
		`[]`,
		`null`,
		``,
		`{"vector":[1,2,3,4]`,
		`{"vector":[1,2,3,4]}x`,
		`{"vector":[1,2,3,4]}{}`,
		`{"vector":[01,2,3,4]}`,
		`{"vector":[1.,2,3,4]}`,
		`{"vector":[+1,2,3,4]}`,
		`{"vector":[1,2,3,4,]}`,
		`{"vector":[NaN,2,3,4]}`,
		`{"vector":{"a":1}}`,
		`{"vector":1}`,
		`{"Vector":[1,2,3,4]}`,
		"\xef\xbb\xbf{\"vector\":[1,2,3,4]}",
		`{"vector":[1E2,2e-2,3E+2,-4.5e0]}`,
	}
	cases = append(cases, string(embedQueryBody(4096)), string(embedQueryBody(4097)), `{"vector":[`+strings.Repeat("1,", 4096)+`1]}`)
	oversize := append([]byte(`{"vector":[1`), make([]byte, EmbedQueryMaxResponseBytes)...)
	cases = append(cases, string(oversize))
	manifests := map[string]*Manifest{
		"cosine4": ingestionPerfManifest(4, "cosine"),
		"dot4":    ingestionPerfManifest(4, "dot"),
		"big":     ingestionPerfManifest(4096, "cosine"),
		"nil":     nil,
	}
	for name, m := range manifests {
		for _, space := range []string{"acme.small", "acme.dot", "acme.unknown"} {
			for i, raw := range cases {
				label := fmt.Sprintf("%s/%s/case%d", name, space, i)
				sameIngestionIssues(t, label, CheckEmbedQueryOutput([]byte(raw), space, m), legacyCheckEmbedQueryOutput([]byte(raw), space, m))
			}
		}
	}
	// The strict decoder must accept the canonical shape (no fallback).
	if _, ok := decodeEmbedQueryStrict(embedQueryBody(768)); !ok {
		t.Fatal("strict decoder rejected a canonical 768-dim answer")
	}
}

func TestEmbedQueryRandomParity(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	m := ingestionPerfManifest(8, "cosine")
	for i := range 2000 {
		var b strings.Builder
		b.WriteString(`{"vector":[`)
		n := 6 + rng.IntN(4)
		for j := range n {
			if j > 0 {
				b.WriteString(",")
				if rng.IntN(4) == 0 {
					b.WriteString(" ")
				}
			}
			switch rng.IntN(6) {
			case 0:
				b.WriteString("0")
			case 1:
				fmt.Fprintf(&b, "%de%d", rng.IntN(100)-50, rng.IntN(90)-45)
			case 2:
				b.WriteString(strconv.FormatFloat(rng.NormFloat64()*math.Pow(10, float64(rng.IntN(80)-40)), 'g', -1, 64))
			default:
				b.WriteString(strconv.FormatFloat(rng.Float64()-0.5, 'f', rng.IntN(9), 64))
			}
		}
		b.WriteString(`]}`)
		raw := []byte(b.String())
		sameIngestionIssues(t, fmt.Sprintf("random%d %s", i, raw), CheckEmbedQueryOutput(raw, "acme.small", m), legacyCheckEmbedQueryOutput(raw, "acme.small", m))
	}
}

func provenanceCases() []string {
	cases := []string{
		`{}`,
		`{ }`,
		`{"a":1}`,
		` { "a" : 1 , "b" : [ 1 , 2 , { } ] } `,
		`{"tokens":128,"template":"title: {title} | text: {text}","model":"gemma"}`,
		`{"html":"<b>&amp;</b>","x":">"}`,
		`{"ls":"a\u2028b","ps":"\u2029","raw":"` + "\u2028\u2029" + `"}`,
		`{"nul":"a\u0000b"}`,
		`{"nul\u0000key":1}`,
		`{"esc":"\"quoted\" \\ \/ \n \t"}`,
		`{"uni":"héllo wörld 日本語 🎉"}`,
		"{\"bad\":\"\xff\xfe\"}",
		"{\"bad\xff\":1}",
		`{"dup":1,"dup":2}`,
		`{"dup":"long value here","dup":2}`,
		`{"a":{"dup":1,"dup":"x"}}`,
		`{"a":{"k":1},"b":{"k":1}}`,
		`{"k":[1],"k":2}`,
		`{"a":[{"k":1}],"b":[[1]],"a":3}`,
		`{"k":{"k":{"k":1}}}`,
		`{"n":[1.0,1.50,1e3,1E+3,1e-3,-0,-0.0,0.000001,0.0000001,1e20,1e21,123456789012345678,1234567890123456,123456789012345,-123456789012345,9007199254740993,1.7976931348623157e308,5e-324,1e-7,12.5e-9]}`,
		`{"big":1e400}`,
		`{"neg":-1e400}`,
		`{"tiny":1e-400}`,
		`{"lits":[true,false,null,[],{}]}`,
		`{"deep":[[[[[[[[[[{"x":[[[1]]]}]]]]]]]]]]}`,
		`{"a":"` + strings.Repeat("x", MaxProvenanceBytes-8) + `"}`,
		`{"a":"` + strings.Repeat("x", MaxProvenanceBytes-7) + `"}`,
		`{"a":"` + strings.Repeat("x", MaxProvenanceBytes-6) + `"}`,
		`{"a":"` + strings.Repeat("<", MaxProvenanceBytes/6) + `"}`,
		`{"a":"` + strings.Repeat("x", MaxProvenanceBytes) + `\u0000"}`,
		`{"a":"\u0000` + strings.Repeat("x", MaxProvenanceBytes) + `"}`,
		`{"a":   ` + strings.Repeat(" ", MaxProvenanceBytes) + `1}`,
		`{"a":[` + strings.Repeat("1.0,", MaxProvenanceBytes/4) + `1]}`,
		`{"a":[` + strings.Repeat("1e-9,", MaxProvenanceBytes/4) + `1]}`,
	}
	var many strings.Builder
	many.WriteString("{")
	for i := range 200 {
		if i > 0 {
			many.WriteString(",")
		}
		fmt.Fprintf(&many, `"k%03d":%d`, i, i)
	}
	many.WriteString("}")
	cases = append(cases, many.String(), strings.Replace(many.String(), `"k199"`, `"k000"`, 1))
	cases = append(cases, strings.Repeat("[", 600)+strings.Repeat("]", 600))
	cases = append(cases, `{"a":`+strings.Repeat("[", 600)+strings.Repeat("]", 600)+`}`)
	return cases
}

func TestProvenanceCompactParity(t *testing.T) {
	for i, raw := range provenanceCases() {
		gotCode, gotMsg := provenanceIssue(json.RawMessage(raw))
		wantCode, wantMsg := legacyProvenanceIssue(json.RawMessage(raw))
		if gotCode != wantCode || gotMsg != wantMsg {
			t.Errorf("case %d %.80q: got (%q, %q) want (%q, %q)", i, raw, gotCode, gotMsg, wantCode, wantMsg)
		}
		if n, ok := compactProvenanceLen([]byte(raw)); ok {
			var v any
			_ = json.Unmarshal([]byte(raw), &v)
			compact, _ := json.Marshal(v)
			if n != len(compact) {
				t.Errorf("case %d %.80q: compact length %d, json.Marshal %d", i, raw, n, len(compact))
			}
		}
	}
	// The fast path must cover the common shapes and the fallback triggers.
	for _, raw := range []string{`{"tokens":128,"template":"<t>"}`, `{"n":[1.5,1e-9,-0]}`, `{"a":{"k":1},"b":{"k":1}}`} {
		if _, ok := compactProvenanceLen([]byte(raw)); !ok {
			t.Errorf("%s: fast path declined", raw)
		}
	}
	for _, raw := range []string{`{"a":"\u0000"}`, `{"a":"\n"}`, `{"d":1,"d":2}`, "{\"a\":\"\xff\"}", `{"a":1e400}`} {
		if _, ok := compactProvenanceLen([]byte(raw)); ok {
			t.Errorf("%s: fast path must fall back", raw)
		}
	}
}

func randomProvenanceValue(rng *rand.Rand, depth int, b *strings.Builder) {
	kind := rng.IntN(8)
	if depth > 3 && kind >= 6 {
		kind = rng.IntN(6)
	}
	switch kind {
	case 0:
		b.WriteString([]string{"true", "false", "null"}[rng.IntN(3)])
	case 1:
		b.WriteString(strconv.Itoa(rng.IntN(2_000_000) - 1_000_000))
	case 2:
		b.WriteString(strconv.FormatFloat(rng.NormFloat64()*math.Pow(10, float64(rng.IntN(60)-30)), []byte("gef")[rng.IntN(3)], -1, 64))
	case 3:
		fmt.Fprintf(b, "%d.%0*de%d", rng.IntN(100), rng.IntN(4)+1, rng.IntN(1000), rng.IntN(60)-30)
	case 4, 5:
		b.WriteByte('"')
		pieces := []string{"a", "Z", " ", "<", ">", "&", "é", "日", "🎉", "\u2028", "\u2029", "/", `\"`, `\n`, `\u0041`, `\u0000`, "\xff"}
		n := rng.IntN(8)
		for range n {
			p := pieces[rng.IntN(len(pieces))]
			// Keep most strings on the fast path.
			if strings.ContainsAny(p, "\\\xff") && rng.IntN(4) != 0 {
				p = "q"
			}
			b.WriteString(p)
		}
		b.WriteByte('"')
	case 6:
		b.WriteByte('[')
		n := rng.IntN(4)
		for i := range n {
			if i > 0 {
				b.WriteString([]string{",", " , ", ",\n"}[rng.IntN(3)])
			}
			randomProvenanceValue(rng, depth+1, b)
		}
		b.WriteByte(']')
	default:
		randomProvenanceObject(rng, depth+1, b)
	}
}

func randomProvenanceObject(rng *rand.Rand, depth int, b *strings.Builder) {
	b.WriteByte('{')
	n := rng.IntN(5)
	for i := range n {
		if i > 0 {
			b.WriteString([]string{",", " , "}[rng.IntN(2)])
		}
		fmt.Fprintf(b, `"%s":`, []string{"a", "b", "c", "tok<", "é", "a"}[rng.IntN(6)])
		randomProvenanceValue(rng, depth, b)
	}
	b.WriteByte('}')
}

func TestProvenanceRandomParity(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 11))
	fast := 0
	for i := range 5000 {
		var b strings.Builder
		randomProvenanceObject(rng, 0, &b)
		raw := []byte(b.String())
		if !json.Valid(raw) {
			continue
		}
		if _, ok := compactProvenanceLen(raw); ok {
			fast++
		}
		gotCode, gotMsg := provenanceIssue(raw)
		wantCode, wantMsg := legacyProvenanceIssue(raw)
		if gotCode != wantCode || gotMsg != wantMsg {
			t.Fatalf("random %d %s: got (%q, %q) want (%q, %q)", i, raw, gotCode, gotMsg, wantCode, wantMsg)
		}
		if n, ok := compactProvenanceLen(raw); ok {
			var v any
			_ = json.Unmarshal(raw, &v)
			compact, _ := json.Marshal(v)
			if n != len(compact) {
				t.Fatalf("random %d %s: compact length %d, json.Marshal %d", i, raw, n, len(compact))
			}
		}
	}
	if fast < 1000 {
		t.Fatalf("only %d random documents took the fast path", fast)
	}
}

func FuzzProvenanceCompactParity(f *testing.F) {
	for _, raw := range provenanceCases() {
		if len(raw) < 512 {
			f.Add([]byte(raw))
		}
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		if !json.Valid(raw) {
			return
		}
		gotCode, gotMsg := provenanceIssue(raw)
		wantCode, wantMsg := legacyProvenanceIssue(raw)
		if gotCode != wantCode || gotMsg != wantMsg {
			t.Fatalf("%q: got (%q, %q) want (%q, %q)", raw, gotCode, gotMsg, wantCode, wantMsg)
		}
	})
}

func TestLexicalTextSinglePassParity(t *testing.T) {
	cases := []string{
		"", "a", "hello world", "héllo 日本語 🎉", "a\x00b", "\x00", "\xff", "abc\xc3", "\xc3\x28", "\xed\xa0\x80",
		"\xf4\x90\x80\x80", "ok\u2028", string(utf8.RuneError), "\xef\xbf\xbd",
		strings.Repeat("x", MaxLexicalTextRunes), strings.Repeat("x", MaxLexicalTextRunes+1),
		strings.Repeat("é", MaxLexicalTextRunes), strings.Repeat("é", MaxLexicalTextRunes+1),
		strings.Repeat("x", MaxLexicalTextRunes+5) + "\x00", strings.Repeat("🎉", MaxLexicalTextRunes+1) + "\xff",
	}
	for i, text := range cases {
		gotCode, gotMsg := lexicalTextIssue(text)
		wantCode, wantMsg := legacyLexicalTextIssue(text)
		if gotCode != wantCode || gotMsg != wantMsg {
			t.Errorf("case %d: got (%q, %q) want (%q, %q)", i, gotCode, gotMsg, wantCode, wantMsg)
		}
		n, clean := scanIndexableText(text)
		wantClean := !strings.ContainsRune(text, 0) && utf8.ValidString(text)
		if clean != wantClean || (clean && n != utf8.RuneCountInString(text)) {
			t.Errorf("case %d: scanIndexableText = (%d, %v)", i, n, clean)
		}
	}
}

func TestSourceRangeIssuesParity(t *testing.T) {
	parts := map[string]int{"title": 10, "body": 5000, "tail": 300, "a\x001": 50}
	partOrder := map[string]int{"title": 0, "body": 1, "tail": 2, "a\x001": 3}
	keys := []string{"title", "body", "tail", "a\x001", "ghost", "a"}
	rng := rand.New(rand.NewPCG(3, 5))
	for i := range 5000 {
		n := 1 + rng.IntN(8)
		if i%500 == 0 {
			n = 300
		}
		ranges := make([]SourceRange, n)
		for j := range ranges {
			start := rng.IntN(60) - 3
			if rng.IntN(5) == 0 {
				start = rng.IntN(5000)
			}
			end := start + rng.IntN(40) - 3
			if rng.IntN(10) == 0 {
				end = start + MaxSourceRangeRunes + rng.IntN(3) - 1
			}
			ranges[j] = SourceRange{PartKey: keys[rng.IntN(len(keys))], Start: start, End: end}
			if j > 0 && rng.IntN(6) == 0 {
				ranges[j] = ranges[rng.IntN(j)]
			}
		}
		seg := IngestionSegment{PartKey: ranges[0].PartKey, Start: ranges[0].Start, End: ranges[0].End, SourceRanges: ranges,
			SourceSeparator: []string{"", " ", "\n\n", "—é"}[rng.IntN(4)]}
		if rng.IntN(5) == 0 {
			seg.Start++
		}
		path := "/segments/" + strconv.Itoa(i) + "/source_ranges"
		sameIngestionIssues(t, fmt.Sprintf("ranges %d", i), sourceRangeIssues(path, seg, parts, partOrder), legacySourceRangeIssues(path, seg, parts, partOrder))
		if got, want := sourceSegmentIdentity(seg), legacySourceSegmentIdentity(seg); got != want {
			t.Fatalf("identity %d: %q != %q", i, got, want)
		}
		plain := IngestionSegment{PartKey: seg.PartKey, Start: seg.Start, End: seg.End}
		if got, want := sourceSegmentIdentity(plain), legacySourceSegmentIdentity(plain); got != want {
			t.Fatalf("plain identity %d: %q != %q", i, got, want)
		}
	}
}

func TestVectorIssuesParity(t *testing.T) {
	m := ingestionPerfManifest(3, "cosine")
	inf := float32(math.Inf(1))
	nan := float32(math.NaN())
	vectorSets := []map[string][]float32{
		{"acme.small": {1, 2, 3}},
		{"acme.small": {0, 0, 0}},
		{"acme.dot": {0, 0, 0}},
		{"acme.small": {1, inf, 3}},
		{"acme.small": {nan, 1, 3}},
		{"acme.small": {1, 2}},
		{"acme.other": {1, 2, 3}},
		{"acme.small": {1, 2, 3}, "acme.dot": {1, 2, 3}},
		{"acme.small": {1, 2, 3}, "acme.dot": {inf, 2, 3}},
		{"a/b~c": {1, 2, 3}},
		{},
		nil,
	}
	requests := [][]string{{"acme.small"}, {"acme.dot"}, {"acme.small", "acme.dot"}, {"a/b~c"}, {}, {"acme.other"}}
	for _, mm := range []*Manifest{m, nil} {
		for vi, vectors := range vectorSets {
			for ri, requested := range requests {
				label := fmt.Sprintf("vectors%d/request%d/nil=%v", vi, ri, mm == nil)
				i := vi*10 + ri
				want := legacyVectorIssues("/segments/"+strconv.Itoa(i)+"/vectors", vectors, requested, mm)
				sameIngestionIssues(t, label+"/segment", segmentVectorIssues(i, vectors, requested, mm), want)
				sameIngestionIssues(t, label+"/plain", vectorIssues("/segments/"+strconv.Itoa(i)+"/vectors", vectors, requested, mm), want)
			}
		}
	}
}

// End to end: a segment_and_embed answer carrying every optimized check keeps
// its exact issues, paths and messages.
func TestSegmentAndEmbedOptimizedIssuePaths(t *testing.T) {
	m := ingestionPerfManifest(2, "cosine")
	view := IngestionRequestView{
		Parts:  []IngestionPart{{Key: "title", Role: "title", Text: "T"}, {Key: "body", Role: "body", Text: strings.Repeat("b", 40)}},
		Spaces: []string{"acme.small"},
	}
	big := strings.Repeat("x", MaxProvenanceBytes)
	raw := `{"segments":[` +
		`{"part_key":"body","start":0,"end":5,"vectors":{"acme.small":[1,2]},"lexical_text":"ok","provenance":{"a":"<&>"}},` +
		`{"part_key":"body","start":5,"end":9,"vectors":{"acme.small":[0,0]},"lexical_text":"a\u0000b"},` +
		`{"part_key":"body","start":9,"end":12,"vectors":{"acme.small":[1e39,1]},"provenance":{"big":"` + big + `"}},` +
		`{"part_key":"body","start":12,"end":14,"vectors":{"acme.small":[1,1]},"provenance":{"n":"\u0000"}},` +
		`{"part_key":"body","start":14,"end":20,"source_ranges":[{"part_key":"body","start":14,"end":20},{"part_key":"body","start":14,"end":20},{"part_key":"ghost","start":0,"end":1}],"vectors":{"acme.small":[1,1]}},` +
		`{"part_key":"body","start":0,"end":5,"vectors":{"acme.small":[1,2,3]}}` +
		`]}`
	issues := CheckSegmentAndEmbedOutput([]byte(raw), view, m)
	want := []Issue{
		{Code: CodeInvalidVector, Path: "/segments/1/vectors/acme.small", Message: `an all-zero vector has no direction, so space "acme.small" (cosine) cannot rank it`},
		{Code: CodeInvalidLexicalText, Path: "/segments/1/lexical_text", Message: "the lexical text contains a NUL character or invalid UTF-8, which the engine cannot index"},
		{Code: CodeInvalidVector, Path: "/segments/2/vectors/acme.small/0", Message: "+Inf does not fit a finite 32-bit float"},
		{Code: CodeProvenanceTooLarge, Path: "/segments/2/provenance", Message: fmt.Sprintf("the provenance serializes to %d bytes of JSON; the engine stores at most %d", MaxProvenanceBytes+10, MaxProvenanceBytes)},
		{Code: CodeInvalidProvenance, Path: "/segments/3/provenance", Message: "the provenance contains a NUL character, which the engine cannot store"},
		{Code: CodeDuplicateSourceRange, Path: "/segments/4/source_ranges/1", Message: "source range repeats //segments/4/source_ranges/0"},
		{Code: CodeUnknownPartKey, Path: "/segments/4/source_ranges/2/part_key", Message: `Part key "ghost" is not a Part of the request`},
		{Code: CodeDuplicateSegment, Path: "/segments/5", Message: `segment [0, 5) of Part "body" repeats /segments/0; return each segment once`},
		{Code: CodeDimensionMismatch, Path: "/segments/5/vectors/acme.small", Message: `3 numbers; space "acme.small" declares 2 dimensions`},
	}
	sameIngestionIssues(t, "end to end", issues, want)
}

// --- paired benchmarks: legacy (pre-optimization copy) vs current ---

func BenchmarkEmbedQueryOutputPaired(b *testing.B) {
	m := ingestionPerfManifest(768, "cosine")
	raw := embedQueryBody(768)
	if issues := CheckEmbedQueryOutput(raw, "acme.small", m); len(issues) != 0 {
		b.Fatal(issues)
	}
	b.Run("legacy", func(b *testing.B) {
		b.SetBytes(int64(len(raw)))
		b.ReportAllocs()
		for b.Loop() {
			_ = legacyCheckEmbedQueryOutput(raw, "acme.small", m)
		}
	})
	b.Run("single_pass", func(b *testing.B) {
		b.SetBytes(int64(len(raw)))
		b.ReportAllocs()
		for b.Loop() {
			_ = CheckEmbedQueryOutput(raw, "acme.small", m)
		}
	})
}

func BenchmarkProvenanceCheckPaired(b *testing.B) {
	raw := json.RawMessage(`{"tokens":412,"truncated":false,"template":"title: {title} | text: {text}","model":"google/embeddinggemma-2","chunker":{"kind":"sentence","overlap":32,"max_tokens":512,"score":0.875},"offsets":[0,128,256,384,412],"labels":["intro","body","<summary>"]}`)
	b.Run("legacy", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, _ = legacyProvenanceIssue(raw)
		}
	})
	b.Run("zero_roundtrip", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, _ = provenanceIssue(raw)
		}
	})
}

func BenchmarkLexicalTextCheckPaired(b *testing.B) {
	text := strings.Repeat("Vector indexing throughput — débit d'indexation 日本語. ", 60)
	b.Run("legacy", func(b *testing.B) {
		b.SetBytes(int64(len(text)))
		b.ReportAllocs()
		for b.Loop() {
			_, _ = legacyLexicalTextIssue(text)
		}
	})
	b.Run("single_pass", func(b *testing.B) {
		b.SetBytes(int64(len(text)))
		b.ReportAllocs()
		for b.Loop() {
			_, _ = lexicalTextIssue(text)
		}
	})
}

func BenchmarkSourceRangeIssuesPaired(b *testing.B) {
	parts := map[string]int{"title": 40, "body": 20000, "notes": 4000}
	partOrder := map[string]int{"title": 0, "body": 1, "notes": 2}
	ranges := []SourceRange{{PartKey: "title", Start: 0, End: 40}}
	for i := range 24 {
		ranges = append(ranges, SourceRange{PartKey: "body", Start: i * 200, End: i*200 + 150})
	}
	ranges = append(ranges, SourceRange{PartKey: "notes", Start: 0, End: 300})
	seg := IngestionSegment{PartKey: "title", Start: 0, End: 40, SourceRanges: ranges, SourceSeparator: "\n\n"}
	if issues := sourceRangeIssues("/segments/0/source_ranges", seg, parts, partOrder); len(issues) != 0 {
		b.Fatal(issues)
	}
	b.Run("legacy", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = legacySourceRangeIssues("/segments/0/source_ranges", seg, parts, partOrder)
		}
	})
	b.Run("struct_keyed", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = sourceRangeIssues("/segments/0/source_ranges", seg, parts, partOrder)
		}
	})
}

func BenchmarkVectorIssuesPaired(b *testing.B) {
	m := ingestionPerfManifest(768, "cosine")
	vec := make([]float32, 768)
	for i := range vec {
		vec[i] = float32(math.Sin(float64(i + 1)))
	}
	vectors := map[string][]float32{"acme.small": vec}
	requested := []string{"acme.small"}
	b.Run("legacy", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = legacyVectorIssues("/segments/7/vectors", vectors, requested, m)
		}
	})
	b.Run("deferred_path", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = segmentVectorIssues(7, vectors, requested, m)
		}
	})
}
