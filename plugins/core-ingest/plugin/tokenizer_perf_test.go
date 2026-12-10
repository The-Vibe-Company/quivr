package plugin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Every top-level helper in this file is prefixed coreIngestTokenizerPerf so it
// cannot collide with the other test files of the package.

// coreIngestTokenizerPerfServer answers each request with len(request)
// identical compact encodings of argv[1] tokens, precomputed so the benchmark
// measures the Go side of the exchange rather than Python.
const coreIngestTokenizerPerfServer = `
import json, sys
tokens = int(sys.argv[1])
entry = json.dumps(dict(tokens=tokens, offsets=[[i, i + 1] for i in range(tokens)]), separators=(',', ':')).encode()
out = sys.stdout.buffer
out.write(b'ready\n'); out.flush()
cache = {}
for line in sys.stdin.buffer:
    n = line.count(b'"special":')
    if n not in cache: cache[n] = b'[' + b','.join([entry] * n) + b']\n'
    out.write(cache[n]); out.flush()
`

var (
	coreIngestTokenizerPerfSink    []Encoding
	coreIngestTokenizerPerfSinkErr error
)

func coreIngestTokenizerPerfFake(tb testing.TB, tokens int) *Server {
	tb.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		tb.Skip("python3 required")
	}
	s := &Server{Config: TokenizerConfig{Python: python, Model: strconv.Itoa(tokens)}, source: coreIngestTokenizerPerfServer, timeout: 10 * time.Second}
	tb.Cleanup(s.Close)
	return s
}

// coreIngestTokenizerPerfInputs mirrors a segment_and_embed model-input batch:
// count passages flagged special plus one plain title.
func coreIngestTokenizerPerfInputs(count, words int) []TokenInput {
	body := strings.TrimSpace(strings.Repeat("harbour policy zone ", words/3+1))
	input := make([]TokenInput, 0, count+1)
	for range count {
		input = append(input, TokenInput{Text: "passage: " + body, Special: true})
	}
	return append(input, TokenInput{Text: "harbour title"})
}

func coreIngestTokenizerPerfRun(b *testing.B, s *Server, input []TokenInput) {
	b.Helper()
	ctx := context.Background()
	if _, err := s.Encode(ctx, input); err != nil { // warm the process
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		coreIngestTokenizerPerfSink, coreIngestTokenizerPerfSinkErr = s.Encode(ctx, input)
	}
	b.StopTimer()
	if coreIngestTokenizerPerfSinkErr != nil || len(coreIngestTokenizerPerfSink) != len(input) {
		b.Fatal("unexpected response", coreIngestTokenizerPerfSinkErr, len(coreIngestTokenizerPerfSink))
	}
}

// BenchmarkCoreIngestTokenizerPerfQuery is the two-input query token check.
func BenchmarkCoreIngestTokenizerPerfQuery(b *testing.B) {
	coreIngestTokenizerPerfRun(b, coreIngestTokenizerPerfFake(b, 8), []TokenInput{{Text: "harbour policy"}, {Text: "query: harbour policy", Special: true}})
}

// BenchmarkCoreIngestTokenizerPerfIngestBatch is a full model-input batch:
// 256 passages of ~400 tokens, a ~1.3 MB response.
func BenchmarkCoreIngestTokenizerPerfIngestBatch(b *testing.B) {
	coreIngestTokenizerPerfRun(b, coreIngestTokenizerPerfFake(b, 400), coreIngestTokenizerPerfInputs(256, 300))
}

// BenchmarkCoreIngestTokenizerPerfPinned runs the same batch through the
// pinned tokenizer when QUIVR_CORE_INGEST_CONFIG names a prepared one.
func BenchmarkCoreIngestTokenizerPerfPinned(b *testing.B) {
	path := os.Getenv("QUIVR_CORE_INGEST_CONFIG")
	if path == "" {
		b.Skip("set QUIVR_CORE_INGEST_CONFIG to benchmark the pinned tokenizer")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		b.Fatal(err)
	}
	var c configuration
	if err = json.Unmarshal(raw, &c); err != nil {
		b.Fatal(err)
	}
	s := &Server{Config: c.Tokenizer}
	b.Cleanup(s.Close)
	for _, tc := range []struct {
		name  string
		input []TokenInput
	}{
		{"query", []TokenInput{{Text: "harbour policy"}, {Text: "query: harbour policy", Special: true}}},
		{"batch", coreIngestTokenizerPerfInputs(256, 300)},
	} {
		b.Run(tc.name, func(b *testing.B) { coreIngestTokenizerPerfRun(b, s, tc.input) })
	}
}

// coreIngestTokenizerPerfDecodeCases are responses the compact fast path must
// either decode exactly like encoding/json or hand over to it.
var coreIngestTokenizerPerfDecodeCases = []string{
	`[]`,
	`[{"tokens":0,"offsets":[]}]`,
	`[{"tokens":2,"offsets":[[0,0],[0,5]]},{"tokens":1,"offsets":[[3,4]]}]`,
	`[{"tokens":999999999,"offsets":[[999999999,0]]}]`,
	`[{"tokens":1000000000,"offsets":[[0,1]]}]`,
	`[{"tokens":2, "offsets":[[0,1]]}]`,
	`[{"tokens": 2, "offsets": [[0, 1], [1, 2]]}]`,
	`[{"offsets":[[0,1]],"tokens":1}]`,
	`[{"Tokens":1,"Offsets":[[0,1]]}]`,
	`[{"tokens":1,"offsets":[[0,1]],"extra":true}]`,
	`[{"tokens":1,"offsets":[[0,1,2]]}]`,
	`[{"tokens":1,"offsets":[[0]]}]`,
	`[{"tokens":1,"offsets":null}]`,
	`[{"tokens":-1,"offsets":[[-1,2]]}]`,
	`[{"tokens":1.0,"offsets":[[0,1]]}]`,
	`[{"tokens":1e2,"offsets":[[0,1]]}]`,
	`[{"tokens":01,"offsets":[[0,1]]}]`,
	`[{"tokens":1,"offsets":[[0,1]]}] `,
	` [{"tokens":1,"offsets":[[0,1]]}]`,
	`[{"tokens":1,"offsets":[[0,1]]},]`,
	`[{"tokens":1,"offsets":[[0,1],]}]`,
	`[{"tokens":1,"offsets":[[0,1]]}`,
	`[{"tokens":1,"offsets":[[0,1]`,
	`[{"tokens":1,"offsets":[[0,`,
	`[{"tokens":`,
	`[`,
	``,
	`null`,
	`[null]`,
	`{}`,
	`[{}]`,
	`[{"tokens":99999999999999999999,"offsets":[]}]`,
}

func coreIngestTokenizerPerfCheckDecode(t *testing.T, line []byte) {
	t.Helper()
	var want []Encoding
	wantErr := json.Unmarshal(line, &want)
	got, err := decodeEncodings(line, 4)
	if (err == nil) != (wantErr == nil) || (wantErr == nil && !reflect.DeepEqual(got, want)) {
		t.Fatalf("%q: decoded %#v, %v; encoding/json %#v, %v", line, got, err, want, wantErr)
	}
	if fast, ok := parseCompactEncodings(line, 4); ok && (wantErr != nil || !reflect.DeepEqual(fast, want)) {
		t.Fatalf("%q: compact path accepted %#v; encoding/json %#v, %v", line, fast, want, wantErr)
	}
}

func TestCoreIngestTokenizerPerfDecodeMatchesEncodingJSON(t *testing.T) {
	for _, line := range coreIngestTokenizerPerfDecodeCases {
		coreIngestTokenizerPerfCheckDecode(t, []byte(line))
	}
	// The helper's own compact output always takes the fast path.
	for _, line := range []string{`[]`, `[{"tokens":0,"offsets":[]}]`, `[{"tokens":2,"offsets":[[0,0],[0,5]]},{"tokens":1,"offsets":[[3,4]]}]`} {
		if _, ok := parseCompactEncodings([]byte(line), 0); !ok {
			t.Fatalf("%q: compact output left the fast path", line)
		}
	}
	// Decoded offsets never alias the response bytes.
	line := []byte(`[{"tokens":1,"offsets":[[1,2]]}]`)
	got, err := decodeEncodings(line, 1)
	copy(line, bytes.Repeat([]byte{'9'}, len(line)))
	if err != nil || !reflect.DeepEqual(got, []Encoding{{Tokens: 1, Offsets: [][2]int{{1, 2}}}}) {
		t.Fatal("decoded encodings changed with the response buffer", got, err)
	}
}

func FuzzCoreIngestTokenizerPerfDecode(f *testing.F) {
	for _, line := range coreIngestTokenizerPerfDecodeCases {
		f.Add([]byte(line))
	}
	f.Fuzz(func(t *testing.T, line []byte) { coreIngestTokenizerPerfCheckDecode(t, line) })
}

func TestCoreIngestTokenizerPerfRequestMatchesMarshal(t *testing.T) {
	for _, input := range [][]TokenInput{
		{},
		{{Text: ""}},
		{{Text: "a<b>&c\u2028\u2029\"\\\n\t\x00\x7f", Special: true}, {Text: "\xff\xfe invalid utf-8 \xc3"}},
		coreIngestTokenizerPerfInputs(512-1, 30),
	} {
		b, err := request(input)
		if err != nil {
			t.Fatal(err)
		}
		want, _ := json.Marshal(input)
		if !bytes.Equal(b.Bytes(), append(want, '\n')) {
			t.Fatalf("request line %q; json.Marshal %q", b.Bytes(), want)
		}
		releaseRequest(b)
	}
	// Limits report the same sizes as before: the serialized size excludes '\n'.
	escaped := []TokenInput{{Text: strings.Repeat("<", Parameters.MaxSerializedBatchBytes/6+1)}}
	want, _ := json.Marshal(escaped)
	var refusal *Refusal
	if _, err := request(escaped); !errors.As(err, &refusal) || !strings.Contains(refusal.Message, " "+strconv.Itoa(len(want))+" bytes") {
		t.Fatal("serialized limit", err)
	}
	raw := []TokenInput{{Text: strings.Repeat("a", Parameters.MaxModelBatchBytes/2)}, {Text: strings.Repeat("a", Parameters.MaxModelBatchBytes/2+1)}}
	if _, err := request(raw); !errors.As(err, &refusal) || !strings.Contains(refusal.Message, " "+strconv.Itoa(Parameters.MaxModelBatchBytes+1)+" bytes") {
		t.Fatal("raw limit", err)
	}
	if _, err := request(make([]TokenInput, 513)); !errors.As(err, &refusal) || refusal.Code != "segmentation_limit" {
		t.Fatal("item limit", err)
	}
}

func TestCoreIngestTokenizerPerfReadLine(t *testing.T) {
	long := strings.Repeat("x", 100)
	for _, tc := range []struct {
		name, stream, want string
		limit              int
		err                bool
	}{
		{"in place", "ready\nnext\n", "ready", 16, false},
		{"empty line", "\n", "", 16, false},
		{"spans the buffer", long + "\n", long, 100, false},
		{"over the limit in place", "123456\n", "", 5, true},
		{"over the limit across chunks", long + "\n", "", 99, true},
		{"unterminated", "abc", "", 16, true},
		{"unterminated long", long, "", 200, true},
		{"empty stream", "", "", 16, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var scratch []byte
			r := bufio.NewReaderSize(strings.NewReader(tc.stream), 16)
			got, err := readLine(r, tc.limit, &scratch)
			if (err != nil) != tc.err || (!tc.err && string(got) != tc.want) {
				t.Fatalf("got %q, %v", got, err)
			}
			if tc.name == "unterminated" && !errors.Is(err, io.EOF) {
				t.Fatal("unterminated stream must report EOF", err)
			}
		})
	}
	// The scratch buffer is reused across long lines.
	var scratch []byte
	r := bufio.NewReaderSize(strings.NewReader(long+"\n"+strings.Repeat("y", 50)+"\n"), 16)
	if got, err := readLine(r, 1000, &scratch); err != nil || string(got) != long {
		t.Fatal(got, err)
	}
	first := &scratch[0]
	if got, err := readLine(r, 1000, &scratch); err != nil || string(got) != strings.Repeat("y", 50) || &scratch[0] != first {
		t.Fatal("long line did not reuse the scratch buffer", err)
	}
}

// Responses larger than the stdout buffer, then small ones read in place,
// leave earlier results intact and keep the process.
func TestCoreIngestTokenizerPerfLargeResponses(t *testing.T) {
	s := coreIngestTokenizerPerfFake(t, 3000)
	s.maxResponse = defaultMaxResponse
	ctx := context.Background()
	large, err := s.Encode(ctx, coreIngestTokenizerPerfInputs(80, 3))
	if err != nil || len(large) != 81 {
		t.Fatal(err, len(large))
	}
	small, err := s.Encode(ctx, []TokenInput{{Text: "a"}})
	if err != nil || len(small) != 1 {
		t.Fatal(err)
	}
	again, err := s.Encode(ctx, coreIngestTokenizerPerfInputs(80, 3))
	if err != nil || !reflect.DeepEqual(again, large) {
		t.Fatal("large responses differ", err)
	}
	for _, e := range large {
		if e.Tokens != 3000 || len(e.Offsets) != 3000 || e.Offsets[2999] != [2]int{2999, 3000} {
			t.Fatal("large response corrupted", e.Tokens, len(e.Offsets))
		}
	}
	if s.spawns != 1 {
		t.Fatal("spawned", s.spawns)
	}
}
