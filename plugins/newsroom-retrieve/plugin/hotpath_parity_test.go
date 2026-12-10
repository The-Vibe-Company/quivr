package plugin

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// The reference helpers below mirror the pre-optimization implementations so
// the paired benchmarks and parity tests can compare against them in-process.

func hotpathReferenceAppendRerankJSONString(out []byte, text string) []byte {
	const hex = "0123456789abcdef"
	original := len(out)
	out = append(out, '"')
	start := 0
	for i := 0; i < len(text); {
		b := text[i]
		if rerankJSONSafeASCII[b] {
			i++
			continue
		}
		if b >= 0x80 {
			r, width := utf8.DecodeRuneInString(text[i:])
			switch {
			case r == utf8.RuneError && width == 1:
				quoted, _ := json.Marshal(text)
				return append(out[:original], quoted...)
			case r == '\u2028' || r == '\u2029':
				out = append(out, text[start:i]...)
				out = append(out, '\\', 'u', '2', '0', '2', hex[r&0xf])
				start = i + width
			}
			i += width
			continue
		}
		out = append(out, text[start:i]...)
		switch b {
		case '"', '\\':
			out = append(out, '\\', b)
		case '\n':
			out = append(out, '\\', 'n')
		case '\r':
			out = append(out, '\\', 'r')
		case '\t':
			out = append(out, '\\', 't')
		case '\b':
			out = append(out, '\\', 'b')
		case '\f':
			out = append(out, '\\', 'f')
		default:
			out = append(out, '\\', 'u', '0', '0', hex[b>>4], hex[b&0xf])
		}
		i++
		start = i
	}
	out = append(out, text[start:]...)
	return append(out, '"')
}

func hotpathReferenceMarshalRerankRequest(cfg configuration, query string, docs []string) []byte {
	capacity := 64 + len(query)
	if cfg.RerankProtocol == "cohere" {
		capacity += len(cfg.RerankModel)
	} else {
		capacity += len(cfg.RerankInstruction)
	}
	for _, doc := range docs {
		capacity += len(doc) + 12
	}
	out := make([]byte, 0, capacity)
	appendString := hotpathReferenceAppendRerankJSONString
	appendDocs := func(dst []byte, docs []string) []byte {
		if docs == nil {
			return append(dst, "null"...)
		}
		dst = append(dst, '[')
		for i, doc := range docs {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = appendString(dst, doc)
		}
		return append(dst, ']')
	}
	if cfg.RerankProtocol == "cohere" {
		out = append(out, `{"model":`...)
		out = appendString(out, cfg.RerankModel)
		out = append(out, `,"query":`...)
		out = appendString(out, query)
		out = append(out, `,"documents":`...)
		out = appendDocs(out, docs)
		out = append(out, `,"top_n":`...)
		out = append(out, fmt.Sprintf("%d", len(docs))...)
	} else {
		out = append(out, `{"query":`...)
		out = appendString(out, query)
		out = append(out, `,"texts":`...)
		out = appendDocs(out, docs)
		out = append(out, `,"truncate":true`...)
		if cfg.RerankInstruction != "" {
			out = append(out, `,"instruction":`...)
			out = appendString(out, cfg.RerankInstruction)
		}
	}
	return append(out, '}')
}

func hotpathReferenceDedupByRecord(cands []quivrplugin.Candidate) []quivrplugin.Candidate {
	seen := make(map[string]bool, len(cands))
	out := make([]quivrplugin.Candidate, 0, len(cands))
	sorted := make([]quivrplugin.Candidate, len(cands))
	copy(sorted, cands)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Score > sorted[j].Score })
	for _, c := range sorted {
		k := recordKey(c)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, c)
	}
	return out
}

func hotpathCandidates(n, records int, seed int64) []quivrplugin.Candidate {
	rng := rand.New(rand.NewSource(seed))
	out := make([]quivrplugin.Candidate, n)
	for i := range out {
		out[i] = quivrplugin.Candidate{
			RecordID:  fmt.Sprintf("rec_%03d", rng.Intn(records)),
			SegmentID: fmt.Sprintf("seg_%04d", i),
			Text:      fmt.Sprintf("dispatch %04d about harbour cranes", i),
			Score:     float64(rng.Intn(8)) * 0.125,
		}
	}
	return out
}

func TestHotpathDedupByRecordParity(t *testing.T) {
	for seed := int64(0); seed < 40; seed++ {
		cands := hotpathCandidates(1+int(seed%160), 1+int(seed%40), seed)
		got := dedupByRecord(cands)
		want := hotpathReferenceDedupByRecord(cands)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("seed %d: dedup output differs\ngot  %#v\nwant %#v", seed, got, want)
		}
	}
}

func TestHotpathRerankRequestPayloadParity(t *testing.T) {
	doc := buildRerankDoc(longArticle(), 2000, false)
	docs := []string{doc, "", "plain", "quote \" backslash \\ tab\t newline\n", "été — 🧪 \u2028 \u2029", "\xff\xfe malformed"}
	queries := []string{"", "réouverture du port: grues et pénurie", "a\u2028b\u2029c", "\xff"}
	for _, protocol := range []string{"tei", "cohere"} {
		cfg := configuration{RerankProtocol: protocol, RerankInstruction: "be precise <&>", RerankModel: "model<&>"}
		for _, q := range queries {
			for _, ds := range [][]string{nil, {}, docs, docs[:1]} {
				got := marshalRerankRequest(cfg, q, ds)
				want := hotpathReferenceMarshalRerankRequest(cfg, q, ds)
				if !bytes.Equal(got, want) {
					t.Fatalf("%s q=%q docs=%d:\n got %q\nwant %q", protocol, q, len(ds), got, want)
				}
			}
		}
	}
}

func TestHotpathRerankRequestPayloadMatchesStdlib(t *testing.T) {
	doc := buildRerankDoc(longArticle(), 2000, false)
	docs := []string{doc, "", "quote \" backslash \\ tab\t newline\n", "été — 🧪 \u2028 \u2029", "\xff\xfe malformed"}
	for _, q := range []string{"", "réouverture du port", "a\u2028b\u2029c", "\xff"} {
		for _, ds := range [][]string{nil, {}, docs} {
			tei := configuration{RerankProtocol: "tei", RerankInstruction: "inst"}
			legacyTEI := struct {
				Query       string   `json:"query"`
				Texts       []string `json:"texts"`
				Truncate    bool     `json:"truncate"`
				Instruction string   `json:"instruction,omitempty"`
			}{q, ds, true, "inst"}
			want, _ := json.Marshal(legacyTEI)
			if got := marshalRerankRequest(tei, q, ds); !bytes.Equal(got, want) {
				t.Fatalf("tei q=%q docs=%d:\n got %q\nwant %q", q, len(ds), got, want)
			}
			cohere := configuration{RerankProtocol: "cohere", RerankModel: "m"}
			legacyCohere := struct {
				Model     string   `json:"model"`
				Query     string   `json:"query"`
				Documents []string `json:"documents"`
				TopN      int      `json:"top_n"`
			}{"m", q, ds, len(ds)}
			want, _ = json.Marshal(legacyCohere)
			if got := marshalRerankRequest(cohere, q, ds); !bytes.Equal(got, want) {
				t.Fatalf("cohere q=%q docs=%d:\n got %q\nwant %q", q, len(ds), got, want)
			}
		}
	}
}

func TestHotpathOwnedRerankBodyStreamsAndReplays(t *testing.T) {
	cfg := configuration{RerankProtocol: "tei", RerankInstruction: "inst"}
	body := marshalRerankRequest(cfg, "harbour cranes", []string{"alpha", "beta"})
	reader := newRerankRequestBody(body)
	var first bytes.Buffer
	if _, err := first.ReadFrom(reader); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first.Bytes(), body) {
		t.Fatalf("streamed body = %q, want %q", first.Bytes(), body)
	}
	if n, err := reader.Read(make([]byte, 8)); n != 0 || err == nil {
		t.Fatalf("exhausted body read = (%d, %v), want (0, EOF)", n, err)
	}
	replay := newRerankRequestBody(body)
	var second bytes.Buffer
	if _, err := second.ReadFrom(replay); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(second.Bytes(), body) {
		t.Fatalf("replayed body = %q, want %q", second.Bytes(), body)
	}

	var gotLen int64
	var gotBody []byte
	transport := rerankTestTransport(func(req *http.Request) (*http.Response, error) {
		gotLen = req.ContentLength
		if req.GetBody == nil {
			t.Error("request body is not replayable")
		} else if rc, err := req.GetBody(); err != nil {
			t.Error(err)
		} else {
			defer rc.Close()
			gotBody, _ = io.ReadAll(io.LimitReader(rc, int64(len(body))+1))
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`[{"index":0,"score":0.5},{"index":1,"score":0.5}]`))}, nil
	})
	ret := retriever{client: &http.Client{Transport: transport}}
	if _, err := ret.callRerankerScores(t.Context(), cfg, "harbour cranes", []string{"alpha", "beta"}); err != nil {
		t.Fatal(err)
	}
	if gotLen != int64(len(body)) {
		t.Fatalf("ContentLength = %d, want %d", gotLen, len(body))
	}
	if !bytes.Equal(gotBody, body) {
		t.Fatalf("replayed request body = %q, want %q", gotBody, body)
	}
}

func TestHotpathRerankKeepAliveReusesConnections(t *testing.T) {
	var newConns atomic.Int64
	var requested atomic.Int64
	docs := make([]string, 8)
	for i := range docs {
		docs[i] = fmt.Sprintf("passage %02d about harbour cranes", i)
	}
	response := make([]byte, 0, 512)
	response = append(response, '[')
	for i := range docs {
		if i > 0 {
			response = append(response, ',')
		}
		response = append(response, fmt.Sprintf(`{"index":%d,"score":0.5,"raw_score":%d}`, i, i)...)
	}
	response = append(response, ']')

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		requested.Add(1)
		_, _ = w.Write(response)
	})
	srv := httptest.NewUnstartedServer(handler)
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	cfg := configuration{RerankEndpoint: srv.URL, RerankProtocol: "tei"}
	ret := retriever{client: newRerankHTTPClient()}
	if _, err := ret.callRerankerScores(t.Context(), cfg, "harbour cranes", docs); err != nil {
		t.Fatal(err)
	}
	before := newConns.Load()
	for range 5 {
		if _, err := ret.callRerankerScores(t.Context(), cfg, "harbour cranes", docs); err != nil {
			t.Fatal(err)
		}
	}
	if got := newConns.Load() - before; got != 0 {
		t.Fatalf("keep-alive opened %d new connections over 5 sequential requests", got)
	}
	if requested.Load() != 6 {
		t.Fatalf("server saw %d requests, want 6", requested.Load())
	}
}

func BenchmarkHotpathMarshalRerankRequest(b *testing.B) {
	doc := buildRerankDoc(longArticle(), 2000, false)
	docs := make([]string, 15)
	for i := range docs {
		docs[i] = doc
	}
	cfg := configuration{RerankProtocol: "tei", RerankInstruction: "Given a newsroom search query, judge whether the news article directly answers the query"}
	query := "réouverture du port: grues et pénurie"
	b.Run("optimized", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = marshalRerankRequest(cfg, query, docs)
		}
	})
	b.Run("reference", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = hotpathReferenceMarshalRerankRequest(cfg, query, docs)
		}
	})
	b.Run("stdlib_json", func(b *testing.B) {
		legacy := struct {
			Query       string   `json:"query"`
			Texts       []string `json:"texts"`
			Truncate    bool     `json:"truncate"`
			Instruction string   `json:"instruction"`
		}{query, docs, true, cfg.RerankInstruction}
		b.ReportAllocs()
		for b.Loop() {
			_, _ = json.Marshal(legacy)
		}
	})
}

func BenchmarkHotpathDedupByRecord(b *testing.B) {
	cands := hotpathCandidates(200, 80, 7)
	b.Run("optimized", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = dedupByRecord(cands)
		}
	})
	b.Run("reference", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = hotpathReferenceDedupByRecord(cands)
		}
	})
}

func BenchmarkHotpathRerankKeepAlive(b *testing.B) {
	docs := make([]string, 40)
	for i := range docs {
		docs[i] = strings.Repeat("harbour cranes ", 64) + fmt.Sprintf("%03d", i)
	}
	var newConns atomic.Int64
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Texts []string `json:"texts"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		out := make([]map[string]any, len(body.Texts))
		for i := range body.Texts {
			out[i] = map[string]any{"index": i, "score": 0.5, "raw_score": float64(i)}
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	srv := httptest.NewUnstartedServer(handler)
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()
	cfg := configuration{RerankEndpoint: srv.URL, RerankProtocol: "tei"}
	ret := retriever{client: newRerankHTTPClient()}
	if _, err := ret.callRerankerScores(b.Context(), cfg, "harbour cranes", docs); err != nil {
		b.Fatal(err)
	}
	before := newConns.Load()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := ret.callRerankerScores(b.Context(), cfg, "harbour cranes", docs); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(newConns.Load()-before)/float64(b.N), "newconns/op")
}

// Concurrent reads of the same candidate slice must keep the deterministic
// dedup order under the race detector.
func TestHotpathConcurrentDedupParity(t *testing.T) {
	var wg sync.WaitGroup
	for seed := int64(0); seed < 16; seed++ {
		wg.Go(func() {
			cands := hotpathCandidates(120, 48, seed)
			want := hotpathReferenceDedupByRecord(cands)
			for range 20 {
				if got := dedupByRecord(cands); !reflect.DeepEqual(got, want) {
					t.Errorf("seed %d: concurrent dedup output differs", seed)
					return
				}
			}
		})
	}
	wg.Wait()
}
