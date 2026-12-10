package content

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"math/rand/v2"
	"strings"
	"testing"
	"unicode/utf8"
)

// The legacy* functions are the pre-optimization implementations, kept as
// parity oracles for the streaming/zero-alloc replacements.

func legacyStableID(prefix string, values ...string) string {
	b, _ := json.Marshal(values)
	return prefix + "_" + Hash(b)
}

func legacyNewerPosition(incoming, existing string) bool {
	if incoming == "" || existing == "" {
		return true
	}
	a, _ := new(big.Int).SetString(incoming, 10)
	b, _ := new(big.Int).SetString(existing, 10)
	return a.Cmp(b) >= 0
}

func legacyBoundedJSON(v any) bool {
	b, err := json.Marshal(v)
	return err == nil && len(b) <= maxGenericJSONBytes
}

func legacyValidText(s string) bool { return utf8.ValidString(s) && !strings.ContainsRune(s, 0) }

func legacyCheckManifest(m *Manifest, part func(i int) error) error {
	if len(m.Parts) == 0 {
		return violation(ErrInvalid, "a Manifest needs at least one Part")
	}
	if len(m.Parts) > maxManifestParts {
		return violation(ErrUnsupported, "%d Parts exceed the limit of %d", len(m.Parts), maxManifestParts)
	}
	byKey := make(map[string]Part, len(m.Parts))
	for i := range m.Parts {
		p := m.Parts[i]
		if p.Key == "" || p.Role == "" {
			return violation(ErrInvalid, "Part %d needs a key and a role", i)
		}
		if _, exists := byKey[p.Key]; exists {
			return violation(ErrInvalid, "duplicate Part key %q", p.Key)
		}
		byKey[p.Key] = p
		switch p.Content.Kind {
		case "text":
			if p.Content.Text == "" || !legacyValidText(p.Content.Text) {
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
	for _, p := range m.Parts {
		if p.ParentKey == "" {
			continue
		}
		if p.ParentKey == p.Key {
			return violation(ErrInvalid, "Part %q is its own parent", p.Key)
		}
		parent, ok := byKey[p.ParentKey]
		if !ok {
			return violation(ErrInvalid, "Part %q names unknown parent %q", p.Key, p.ParentKey)
		}
		seen := map[string]bool{}
		for {
			if seen[parent.Key] {
				return violation(ErrInvalid, "parent cycle through Part %q", parent.Key)
			}
			seen[parent.Key] = true
			if parent.ParentKey == "" {
				break
			}
			parent, ok = byKey[parent.ParentKey]
			if !ok {
				return violation(ErrInvalid, "Part %q names unknown parent %q", p.Key, p.ParentKey)
			}
		}
	}
	for i, r := range m.Relations {
		if r.Type == "" || r.Target.CorpusID == "" || r.Target.Namespace == "" || r.Target.RecordKey == "" {
			return violation(ErrInvalid, "Relation %d needs a type and a complete target", i)
		}
	}
	parts := make([]Part, len(m.Parts))
	for i, p := range m.Parts {
		p.Content.Text = ""
		parts[i] = p
	}
	if !legacyBoundedJSON(struct {
		Parts     []Part     `json:"parts"`
		Relations []Relation `json:"relations,omitempty"`
	}{Parts: parts, Relations: m.Relations}) {
		return violation(ErrUnsupported, "Manifest structure exceeds %d bytes", maxGenericJSONBytes)
	}
	return nil
}

// --- StableID ---------------------------------------------------------------

var jsonEdgeStrings = []string{
	"", "a", "plain ascii", `"quoted"`, `back\slash`, "<script>&amp;</script>",
	"\x00\x01\x07\x08\x09\x0a\x0b\x0c\x0d\x1e\x1f\x20\x7f",
	"\u2028", "\u2029", "a\u2028b\u2029c", "\u2027\u202a", "héllo wörld", "日本語", "🎉 emoji",
	"\xff", "\xc3", "a\xc3(b", "\xe2\x80", "\xed\xa0\x80", "\xf4\x90\x80\x80", "\xc0\xaf",
	"ok\xffok\xfe", "\uFFFD", strings.Repeat("x", 600), strings.Repeat("<\u2028\xff", 300),
}

func TestStableIDMatchesJSONMarshal(t *testing.T) {
	check := func(prefix string, values []string) {
		t.Helper()
		want, _ := json.Marshal(values)
		if got := appendStableJSON(nil, values); string(got) != string(want) {
			t.Fatalf("appendStableJSON(%q) = %q, want %q", values, got, want)
		}
		if got, want := StableID(prefix, values...), legacyStableID(prefix, values...); got != want {
			t.Fatalf("StableID(%q, %q) = %q, want %q", prefix, values, got, want)
		}
	}
	check("p", nil)
	check("p", []string{})
	check("", nil)
	for _, s := range jsonEdgeStrings {
		check("prefix", []string{s})
		check("x", []string{s, s, ""})
	}
	check("all", jsonEdgeStrings)
	for b := 0; b < 256; b++ {
		check("byte", []string{string([]byte{byte(b)}), "a" + string([]byte{byte(b)}) + "z"})
	}
	for r := rune(0); r < 0x3000; r++ {
		check("rune", []string{string(r)})
	}
	rng := rand.New(rand.NewPCG(1, 2))
	alphabet := []byte("ab\"\\<>&\x00\x1f\x7f\xe2\x80\xa8\xa9\xff\xc3\xa9\xf0\x9f\x8e\x89")
	for i := 0; i < 20000; i++ {
		values := make([]string, rng.IntN(5))
		for j := range values {
			b := make([]byte, rng.IntN(40))
			for k := range b {
				if rng.IntN(4) == 0 {
					b[k] = byte(rng.IntN(256))
				} else {
					b[k] = alphabet[rng.IntN(len(alphabet))]
				}
			}
			values[j] = string(b)
		}
		check("rand", values)
	}
}

func FuzzStableIDParity(f *testing.F) {
	for _, s := range jsonEdgeStrings {
		f.Add("p", s, "")
	}
	f.Fuzz(func(t *testing.T, prefix, a, b string) {
		for _, values := range [][]string{nil, {}, {a}, {a, b}, {b, a, b}} {
			if got, want := StableID(prefix, values...), legacyStableID(prefix, values...); got != want {
				t.Fatalf("StableID(%q, %q) = %q, want %q", prefix, values, got, want)
			}
		}
	})
}

func TestStableIDAllocs(t *testing.T) {
	values := []string{"organization_0123456789", "operation_abcdef", "<needs escaping>\u2028"}
	if n := testing.AllocsPerRun(200, func() { _ = StableID("workflow", values...) }); n > 1 {
		t.Fatalf("StableID allocs = %v, want <= 1", n)
	}
}

// --- NewerPosition -----------------------------------------------------------

func newerPositionOutcome(f func(a, b string) bool, a, b string) (result string) {
	defer func() {
		if r := recover(); r != nil {
			result = "panic"
		}
	}()
	return fmt.Sprint(f(a, b))
}

var positionEdge = []string{
	"", "0", "-0", "+0", "00", "-00", "+000", "1", "-1", "+1", "01", "-01", "+01", "9", "10", "-10",
	"99", "100", "0099", "-0099", "18446744073709551615", "18446744073709551616", "-18446744073709551616",
	"9223372036854775807", "9223372036854775808", "-9223372036854775808", "-9223372036854775809",
	"123456789012345678901234567890", "-123456789012345678901234567890", "000123456789012345678901234567890",
	"+", "-", "--1", "+-1", "-+1", "1-", "1 ", " 1", "1_000", "0x10", "1e3", "1.0", "abc", "١", "+_1",
}

func TestNewerPositionMatchesBigIntCmp(t *testing.T) {
	check := func(a, b string) {
		t.Helper()
		if got, want := newerPositionOutcome(NewerPosition, a, b), newerPositionOutcome(legacyNewerPosition, a, b); got != want {
			t.Fatalf("NewerPosition(%q, %q) = %s, want %s", a, b, got, want)
		}
	}
	for _, a := range positionEdge {
		for _, b := range positionEdge {
			check(a, b)
		}
	}
	rng := rand.New(rand.NewPCG(3, 4))
	digits := func() string {
		var sb strings.Builder
		switch rng.IntN(4) {
		case 0:
			sb.WriteByte('-')
		case 1:
			sb.WriteByte('+')
		}
		for range rng.IntN(3) {
			sb.WriteByte('0')
		}
		for range 1 + rng.IntN(30) {
			sb.WriteByte(byte('0' + rng.IntN(10)))
		}
		return sb.String()
	}
	for i := 0; i < 50000; i++ {
		a, b := digits(), digits()
		check(a, b)
		check(a, a)
		if len(a) > 1 {
			check(a, a[:len(a)-1])
		}
	}
	for i := int64(-300); i <= 300; i++ {
		for j := int64(-300); j <= 300; j += 7 {
			check(fmt.Sprint(i), fmt.Sprint(j))
		}
	}
}

func FuzzNewerPositionParity(f *testing.F) {
	for i, a := range positionEdge {
		f.Add(a, positionEdge[(i*7+3)%len(positionEdge)])
	}
	f.Fuzz(func(t *testing.T, a, b string) {
		if got, want := newerPositionOutcome(NewerPosition, a, b), newerPositionOutcome(legacyNewerPosition, a, b); got != want {
			t.Fatalf("NewerPosition(%q, %q) = %s, want %s", a, b, got, want)
		}
	})
}

func TestNewerPositionAllocs(t *testing.T) {
	if n := testing.AllocsPerRun(200, func() {
		_ = NewerPosition("123456789012345678901234567890", "-000123456789012345678901234567891")
	}); n != 0 {
		t.Fatalf("NewerPosition allocs = %v, want 0", n)
	}
}

// --- CheckManifest / boundedJSON / ValidText ---------------------------------

func describeManifestErr(err error) string {
	var v *ManifestViolation
	if errors.As(err, &v) {
		return fmt.Sprintf("%v|%s", v.Kind, v.Detail)
	}
	return fmt.Sprint(err)
}

func randomManifest(rng *rand.Rand) *Manifest {
	n := 1 + rng.IntN(12)
	if rng.IntN(50) == 0 {
		n = maxManifestParts + rng.IntN(2)
	}
	m := &Manifest{Kind: "document", Parts: make([]Part, n)}
	for i := range m.Parts {
		p := Part{Key: fmt.Sprintf("k%d", i), Role: "body", Content: Text{Kind: "text", Text: "hello"}}
		switch rng.IntN(40) {
		case 0:
			p.Key = fmt.Sprintf("k%d", rng.IntN(n))
		case 1:
			p.Role = ""
		case 2:
			p.Content.Text = "bad\x00"
		case 3:
			p.Content = Text{Kind: "blob", BlobID: "b", MediaType: "x/y"}
		case 4:
			p.Content.Kind = "video"
		}
		switch r := rng.IntN(10); {
		case r < 3:
		case r == 3:
			p.ParentKey = "missing"
		default:
			p.ParentKey = fmt.Sprintf("k%d", rng.IntN(n))
		}
		m.Parts[i] = p
	}
	if rng.IntN(5) == 0 {
		m.Relations = []Relation{{Type: "cites", Target: Source{CorpusID: "c", Namespace: "n", RecordKey: "r"}}}
		if rng.IntN(3) == 0 {
			m.Relations = append(m.Relations, Relation{Type: "cites"})
		}
	}
	if rng.IntN(30) == 0 {
		m.Parts[rng.IntN(n)].Role = strings.Repeat("r", maxGenericJSONBytes-rng.IntN(2*n*120))
	}
	return m
}

func TestCheckManifestMatchesLegacy(t *testing.T) {
	rng := rand.New(rand.NewPCG(5, 6))
	for i := 0; i < 30000; i++ {
		m := randomManifest(rng)
		var gotCalls, wantCalls []int
		failAt := -1
		if rng.IntN(10) == 0 {
			failAt = rng.IntN(len(m.Parts))
		}
		hook := func(calls *[]int) func(int) error {
			return func(i int) error {
				*calls = append(*calls, i)
				if i == failAt {
					return errors.New("part hook")
				}
				return nil
			}
		}
		got := describeManifestErr(CheckManifest(m, hook(&gotCalls)))
		want := describeManifestErr(legacyCheckManifest(m, hook(&wantCalls)))
		if got != want || fmt.Sprint(gotCalls) != fmt.Sprint(wantCalls) {
			t.Fatalf("case %d: CheckManifest = %q calls %v, want %q calls %v\nparts: %+v", i, got, gotCalls, want, wantCalls, m.Parts)
		}
	}
}

func TestCheckManifestDeepChainAndCycle(t *testing.T) {
	chain := func(cycle bool) *Manifest {
		m := &Manifest{Parts: make([]Part, maxManifestParts)}
		for i := range m.Parts {
			m.Parts[i] = Part{Key: fmt.Sprintf("p%03d", i), Role: "r", Content: Text{Kind: "blob"}}
			if i > 0 {
				m.Parts[i].ParentKey = fmt.Sprintf("p%03d", i-1)
			}
		}
		if cycle {
			m.Parts[0].ParentKey = m.Parts[len(m.Parts)-1].Key
		}
		return m
	}
	for _, cycle := range []bool{false, true} {
		m := chain(cycle)
		if got, want := describeManifestErr(CheckManifest(m, nil)), describeManifestErr(legacyCheckManifest(m, nil)); got != want {
			t.Fatalf("cycle=%v: got %q want %q", cycle, got, want)
		}
	}
}

func TestBoundedJSONMatchesLegacy(t *testing.T) {
	for n := maxGenericJSONBytes - 8; n <= maxGenericJSONBytes+8; n++ {
		s := strings.Repeat("a", n-2) // a JSON string of exactly n bytes
		for _, v := range []any{s, []string{s[1:]}, json.RawMessage(`"` + s[2:] + `"`)} {
			if got, want := boundedJSON(v), legacyBoundedJSON(v); got != want {
				t.Fatalf("n=%d %T: got %v want %v", n, v, got, want)
			}
		}
	}
	for _, v := range []any{nil, map[string]any{"<": "&"}, make(chan int), json.RawMessage(`{bad`), Extensions{}, strings.Repeat("<", maxGenericJSONBytes/6)} {
		if got, want := boundedJSON(v), legacyBoundedJSON(v); got != want {
			t.Fatalf("%T: got %v want %v", v, got, want)
		}
	}
}

func TestValidTextMatchesLegacy(t *testing.T) {
	for _, s := range append(jsonEdgeStrings, "\x00", "a\x00", "\u0100\x00", "é") {
		if got, want := ValidText(s), legacyValidText(s); got != want {
			t.Fatalf("ValidText(%q) = %v want %v", s, got, want)
		}
	}
}

// --- Paired benchmarks (legacy vs current) -----------------------------------

var (
	benchSink   string
	benchBool   bool
	benchErr    error
	benchValues = []string{"org_01HZYX3J5W8K2M4N6P7Q9R0S1T", "seg_8f14e45fceea167a5a36dedd4bea2543", "space_text-embedding-3-large", "7d793037a0760186574b0282f2f435e7", "producer/v1"}
)

func BenchmarkStableID(b *testing.B) {
	b.Run("legacy", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			benchSink = legacyStableID("embedding-derivation", benchValues...)
		}
	})
	b.Run("stream", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			benchSink = StableID("embedding-derivation", benchValues...)
		}
	})
}

func BenchmarkNewerPosition(b *testing.B) {
	const a, c = "1734567890123456789", "1734567890123456788"
	b.Run("legacy", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			benchBool = legacyNewerPosition(a, c)
		}
	})
	b.Run("direct", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			benchBool = NewerPosition(a, c)
		}
	})
}

func benchManifest(n int) *Manifest {
	m := &Manifest{Kind: "document", Parts: make([]Part, n)}
	for i := range m.Parts {
		m.Parts[i] = Part{Key: fmt.Sprintf("part-%03d", i), Role: "section", Content: Text{Kind: "text", Text: "body text"}}
		if i > 0 {
			m.Parts[i].ParentKey = fmt.Sprintf("part-%03d", i-1) // worst case: one deep chain
		}
	}
	return m
}

func BenchmarkCheckManifest(b *testing.B) {
	for _, n := range []int{16, maxManifestParts} {
		m := benchManifest(n)
		b.Run(fmt.Sprintf("legacy/parts=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				benchErr = legacyCheckManifest(m, nil)
			}
		})
		b.Run(fmt.Sprintf("linear/parts=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				benchErr = CheckManifest(m, nil)
			}
		})
	}
}

func BenchmarkBoundedJSON(b *testing.B) {
	v := map[string]any{"title": strings.Repeat("x", 4096), "tags": []string{"a", "b", "c"}}
	b.Run("legacy", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			benchBool = legacyBoundedJSON(v)
		}
	})
	b.Run("counting", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			benchBool = boundedJSON(v)
		}
	})
}

func BenchmarkValidText(b *testing.B) {
	s := strings.Repeat("plain text with some ünïcode ", 64)
	b.Run("legacy", func(b *testing.B) {
		for b.Loop() {
			benchBool = legacyValidText(s)
		}
	})
	b.Run("indexbyte", func(b *testing.B) {
		for b.Loop() {
			benchBool = ValidText(s)
		}
	})
}
