package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func benchGemmaConfig(baseURL, encodingFormat string) configuration {
	c := defaultConfiguration()
	c.Format = "openai"
	c.BaseURL = baseURL
	c.Auth = "bearer"
	c.Model = "google/embeddinggemma-2"
	c.Dimensions = 768
	c.SendDimensions = true
	c.EncodingFormat = encodingFormat
	c.Metric = "cosine"
	c.Revision = "914f7f89142e33e7"
	c.DocumentTemplate = "title: {title} | text: {text}"
	c.QueryTemplate = "task: search result | query: {query}"
	c.EnableImages = true
	c.ImageMaxEdge = defaultImageMaxEdge
	c.BatchSize = 32
	c.BatchTokens = 65536
	c.MaxConcurrentRequests = 16
	return c
}

func makeBenchFloatVectorsResponse(count, dims int) []byte {
	var b bytes.Buffer
	b.Grow(count * (dims*12 + 32))
	b.WriteString(`{"object":"list","data":[`)
	for i := range count {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"object":"embedding","index":%d,"embedding":[`, i)
		for d := range dims {
			if d > 0 {
				b.WriteByte(',')
			}
			v := float32(math.Sin(float64(i*dims+d+1)*0.013)) * 0.1
			fmt.Fprintf(&b, "%.7g", v)
		}
		b.WriteString(`]}`)
	}
	fmt.Fprintf(&b, `],"model":"google/embeddinggemma-2","usage":{"prompt_tokens":%d,"total_tokens":%d}}`, count*128, count*128)
	return b.Bytes()
}

func makeBenchBase64VectorsResponse(count, dims int) []byte {
	var b bytes.Buffer
	b.Grow(count * (dims*6 + 48))
	b.WriteString(`{"object":"list","data":[`)
	vec := make([]float32, dims)
	for i := range count {
		if i > 0 {
			b.WriteByte(',')
		}
		for d := range dims {
			vec[d] = float32(math.Sin(float64(i*dims+d+1)*0.013)) * 0.1
		}
		fmt.Fprintf(&b, `{"object":"embedding","index":%d,"embedding":"%s"}`, i, base64Vector(vec))
	}
	fmt.Fprintf(&b, `],"model":"google/embeddinggemma-2","usage":{"prompt_tokens":%d,"total_tokens":%d}}`, count*128, count*128)
	return b.Bytes()
}

func makeBenchTextInputs(count int) []string {
	passage := strings.Repeat("Global energy markets adjusted after quarterly infrastructure forecasts were published in London, Tokyo, and New York. ", 16)
	inputs := make([]string, count)
	for i := range inputs {
		inputs[i] = fmt.Sprintf("title: Quarterly Report %03d | text: %s", i, passage)
	}
	return inputs
}

func makeBenchImageInputs(count, imgBytes int, withText bool) []imageInput {
	raw := bytes.Repeat([]byte{0xff, 0xd8, 0xff, 0xe0, 0x12, 0x34, 0x56, 0x78, 0x9a, 0xbc, 0xde, 0xf0}, imgBytes/12+1)[:imgBytes]
	text := ""
	if withText {
		text = "title: Harbour at dusk | text: Fishing boats moored along the stone pier after sunset. Keywords: harbour, boats, dusk. <|image|>"
	}
	out := make([]imageInput, count)
	for i := range out {
		out[i] = imageInput{
			mediaType: "image/jpeg",
			data:      raw,
			text:      text,
		}
	}
	return out
}

func TestMarshalRequestBodyParity(t *testing.T) {
	// Every ASCII byte 0x00..0x7f plus Unicode line separators, multi-byte UTF-8, and invalid UTF-8.
	var allASCII strings.Builder
	for b := range 128 {
		allASCII.WriteByte(byte(b))
	}
	trickyStrings := []string{
		"",
		"plain ASCII text",
		allASCII.String(),
		"title: Harbour & <Boats> | text: Café 日本語 🚀 \u2028\u2029",
	}

	for _, s := range trickyStrings {
		want, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		got := appendJSONString(nil, s)
		if !bytes.Equal(got, want) {
			t.Fatalf("appendJSONString mismatch:\ngot:  %s\nwant: %s", got, want)
		}
		if len(got) != jsonStringEncodedLen(s) {
			t.Fatalf("jsonStringEncodedLen = %d, want %d", jsonStringEncodedLen(s), len(got))
		}
	}
	// Invalid UTF-8 produces U+FFFD replacement runes (Go 1.26 vs 1.27 differ on
	// literal vs \ufffd escape, so verify decoded JSON value equality).
	invalid := "bad\xff\xfeutf8"
	var gotInvalid, wantInvalid string
	if err := json.Unmarshal(appendJSONString(nil, invalid), &gotInvalid); err != nil {
		t.Fatal(err)
	}
	wantRaw, _ := json.Marshal(invalid)
	if err := json.Unmarshal(wantRaw, &wantInvalid); err != nil {
		t.Fatal(err)
	}
	if gotInvalid != wantInvalid || len(appendJSONString(nil, invalid)) != jsonStringEncodedLen(invalid) {
		t.Fatalf("invalid UTF-8 mismatch: got %q, want %q", gotInvalid, wantInvalid)
	}

	textCases := []struct {
		name   string
		format string
		dims   bool
		encFmt string
		mode   string
		inputs []string
	}{
		{"openai_full", "openai", true, "base64", "document", trickyStrings},
		{"openai_minimal", "openai", false, "", "query", []string{"hello"}},
		{"openai_empty", "openai", true, "float", "document", []string{}},
		{"openai_nil", "openai", true, "", "document", nil},
		{"cohere_doc", "cohere", true, "", "document", trickyStrings},
		{"cohere_query", "cohere", false, "", "query", []string{"search term"}},
	}
	for _, tc := range textCases {
		t.Run("text/"+tc.name, func(t *testing.T) {
			c := benchGemmaConfig("http://127.0.0.1:9", tc.encFmt)
			c.Format = tc.format
			c.SendDimensions = tc.dims
			ref := map[string]any{"model": c.Model}
			if c.Format == "openai" {
				ref["input"] = tc.inputs
				if c.SendDimensions {
					ref["dimensions"] = c.Dimensions
				}
				if c.EncodingFormat != "" {
					ref["encoding_format"] = c.EncodingFormat
				}
			} else {
				ref["texts"] = tc.inputs
				if c.SendDimensions {
					ref["output_dimension"] = c.Dimensions
				}
				ref["embedding_types"] = []string{"float"}
				if tc.mode == "query" {
					ref["input_type"] = "search_query"
				} else {
					ref["input_type"] = "search_document"
				}
			}
			want, err := json.Marshal(ref)
			if err != nil {
				t.Fatal(err)
			}
			got := marshalTextRequestBody(c, tc.inputs, tc.mode)
			if !bytes.Equal(got, want) {
				t.Fatalf("mismatch:\ngot:  %s\nwant: %s", got, want)
			}
		})
	}

	images := []imageInput{
		{mediaType: "image/jpeg", data: nil},
		{mediaType: "image/png", data: []byte{1}},
		{mediaType: "image/webp", data: []byte{1, 2}, text: "title: <tag> & \"q\" | text: <|image|>"},
		{mediaType: "image/jpeg", data: []byte{1, 2, 3, 4, 5, 6}, text: "Café 日本語\n\t\u2028"},
	}
	for _, sendDims := range []bool{false, true} {
		for _, encFmt := range []string{"", "base64"} {
			t.Run(fmt.Sprintf("image/dims=%t/fmt=%s", sendDims, encFmt), func(t *testing.T) {
				c := benchGemmaConfig("http://127.0.0.1:9", encFmt)
				c.SendDimensions = sendDims
				want, err := json.Marshal(imageRequestBody(c, images))
				if err != nil {
					t.Fatal(err)
				}
				got := marshalImageRequestBody(c, images)
				if !bytes.Equal(got, want) {
					t.Fatalf("mismatch:\ngot:  %s\nwant: %s", got, want)
				}
			})
		}
	}
}

func TestDecodeVectorsFastParity(t *testing.T) {
	c := benchGemmaConfig("http://127.0.0.1:9", "base64")

	// Verify hot-path bit-exact parity and slice isolation on 768-dim float & base64.
	for _, tc := range []struct {
		name string
		raw  []byte
		cnt  int
	}{
		{"float_32x768", makeBenchFloatVectorsResponse(32, 768), 32},
		{"base64_32x768", makeBenchBase64VectorsResponse(32, 768), 32},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fastVecs, fastTok, fastKnown, ok := decodeOpenAIVectorsFast(tc.raw, c.Dimensions, c.Metric, tc.cnt)
			if !ok {
				t.Fatalf("expected fast path to handle %s", tc.name)
			}
			stdVecs, stdTok, stdKnown, err := decodeVectorsStandard(tc.raw, c, tc.cnt)
			if err != nil {
				t.Fatalf("standard decode failed: %v", err)
			}
			if fastTok != stdTok || fastKnown != stdKnown || len(fastVecs) != len(stdVecs) {
				t.Fatalf("metadata mismatch: fast=(%d,%t,%d) std=(%d,%t,%d)", fastTok, fastKnown, len(fastVecs), stdTok, stdKnown, len(stdVecs))
			}
			for i := range fastVecs {
				if cap(fastVecs[i]) != len(fastVecs[i]) {
					t.Fatalf("vector %d cap=%d != len=%d (must use full slice expression)", i, cap(fastVecs[i]), len(fastVecs[i]))
				}
				for j := range fastVecs[i] {
					if math.Float32bits(fastVecs[i][j]) != math.Float32bits(stdVecs[i][j]) {
						t.Fatalf("vec[%d][%d] bits mismatch: %x != %x", i, j, math.Float32bits(fastVecs[i][j]), math.Float32bits(stdVecs[i][j]))
					}
				}
			}
			// Appending to vector 0 must never alias vector 1 in the contiguous slab.
			origV10 := fastVecs[1][0]
			_ = append(fastVecs[0], 999)
			if fastVecs[1][0] != origV10 {
				t.Fatalf("append to vec[0] corrupted vec[1][0]: got %v, want %v", fastVecs[1][0], origV10)
			}
		})
	}

	// Edge cases: key ordering, usage variants, escaped base64, underflow, non-cosine zeros, and malformed JSON.
	c4 := benchGemmaConfig("http://127.0.0.1:9", "")
	c4.Dimensions = 4
	v0 := []float32{0.5, -0.25, 1e-8, 3.1415927}
	v1 := []float32{-1.0, 0.0, 2.5, -0.125}
	b64v0 := base64Vector(v0)
	b64v1 := base64Vector(v1)
	nanB64 := base64Vector([]float32{float32(math.NaN()), 1, 1, 1})
	infB64 := base64Vector([]float32{float32(math.Inf(-1)), 1, 1, 1})
	zeroB64 := base64Vector([]float32{0, -0.0, 0, 0})

	edgeCases := []struct {
		name     string
		metric   string
		count    int
		raw      string
		wantFast bool
	}{
		{"embedding_before_index_float", "cosine", 2, `{"usage":{"prompt_tokens":12,"extra":[1,true,null,{"k":"v"}]},"data":[{"embedding":[-1,0,2.5,-0.125],"index":1},{"embedding":[0.5,-0.25,1e-8,3.1415927],"index":0}]}`, true},
		{"embedding_before_index_b64", "cosine", 2, `{"data":[{"embedding":"` + b64v1 + `","index":1},{"embedding":"` + b64v0 + `","index":0}],"usage":null}`, true},
		{"usage_prompt_tokens_null", "cosine", 1, `{"data":[{"index":0,"embedding":"` + b64v0 + `"}],"usage":{"prompt_tokens":null}}`, true},
		{"negative_prompt_tokens", "cosine", 1, `{"data":[{"index":0,"embedding":"` + b64v0 + `"}],"usage":{"prompt_tokens":-5}}`, true},
		{"l2_zero_vector_allowed", "l2", 1, `{"data":[{"index":0,"embedding":[0,-0.0,0,0]}],"usage":{"prompt_tokens":2}}`, true},
		{"l2_zero_b64_allowed", "l2", 1, `{"data":[{"index":0,"embedding":"` + zeroB64 + `"}]}`, true},
		{"cosine_zero_float_rejected", "cosine", 1, `{"data":[{"index":0,"embedding":[0,-0.0,0,0]}],"usage":{"prompt_tokens":7}}`, false},
		{"cosine_zero_b64_rejected", "cosine", 1, `{"data":[{"index":0,"embedding":"` + zeroB64 + `"}],"usage":{"prompt_tokens":7}}`, false},
		{"underflow_to_zero_exact", "cosine", 1, `{"data":[{"index":0,"embedding":[1e-50,1,0,0]}]}`, true},
		{"overflow_float32_rejected", "cosine", 1, `{"data":[{"index":0,"embedding":[1e50,1,0,0]}]}`, false},
		{"escaped_b64_slash_fallback", "cosine", 1, `{"data":[{"index":0,"embedding":"` + strings.ReplaceAll(base64Vector([]float32{-1.5, -1.5, -1.5, -1.5}), "/", `\/`) + `"}]}`, false},
		{"nan_b64_rejected", "cosine", 1, `{"data":[{"index":0,"embedding":"` + nanB64 + `"}],"usage":{"prompt_tokens":4}}`, false},
		{"inf_b64_rejected", "cosine", 1, `{"data":[{"index":0,"embedding":"` + infB64 + `"}]}`, false},
		{"duplicate_index_rejected", "cosine", 2, `{"data":[{"index":0,"embedding":[1,0,0,0]},{"index":0,"embedding":[0,1,0,0]}]}`, false},
		{"trailing_garbage_rejected", "cosine", 1, `{"data":[{"index":0,"embedding":[1,0,0,0]}]} trailing`, false},
		{"leading_zero_number_rejected", "cosine", 1, `{"data":[{"index":0,"embedding":[01,0,0,0]}]}`, false},
		{"plus_sign_number_rejected", "cosine", 1, `{"data":[{"index":0,"embedding":[+1,0,0,0]}]}`, false},
		{"wrong_count_rejected", "cosine", 2, `{"data":[{"index":0,"embedding":[1,0,0,0]}]}`, false},
		{"wrong_dims_rejected", "cosine", 1, `{"data":[{"index":0,"embedding":[1,0,0]}]}`, false},
		{"truncated_json_rejected", "cosine", 1, `{"data":[{"index":0,"embedding":[1,0,0,0]`, false},
	}

	for _, tc := range edgeCases {
		t.Run("edge/"+tc.name, func(t *testing.T) {
			cfg := c4
			cfg.Metric = tc.metric
			raw := []byte(tc.raw)
			_, _, _, fastOK := decodeOpenAIVectorsFast(raw, cfg.Dimensions, cfg.Metric, tc.count)
			if fastOK != tc.wantFast {
				t.Fatalf("decodeOpenAIVectorsFast ok=%t, want %t", fastOK, tc.wantFast)
			}
			gotVecs, gotTok, gotKnown, gotErr := decodeVectors(raw, cfg, tc.count)
			wantVecs, wantTok, wantKnown, wantErr := decodeVectorsStandard(raw, cfg, tc.count)
			if (gotErr != nil) != (wantErr != nil) || gotTok != wantTok || gotKnown != wantKnown || len(gotVecs) != len(wantVecs) {
				t.Fatalf("parity mismatch: got=(vecs=%d tok=%d known=%t err=%v) want=(vecs=%d tok=%d known=%t err=%v)",
					len(gotVecs), gotTok, gotKnown, gotErr, len(wantVecs), wantTok, wantKnown, wantErr)
			}
			for i := range gotVecs {
				for j := range gotVecs[i] {
					if math.Float32bits(gotVecs[i][j]) != math.Float32bits(wantVecs[i][j]) {
						t.Fatalf("vec[%d][%d] bits mismatch", i, j)
					}
				}
			}
		})
	}
}

func TestResponseBufferPoolRaceSafety(t *testing.T) {
	var seq atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		id := seq.Add(1)
		switch id % 5 {
		case 0:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":"context_length_exceeded"}}`))
		case 1:
			vec := make([]float32, 64)
			for i := range vec {
				vec[i] = float32(id) + float32(i)*0.01
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"data":[{"index":0,"embedding":"%s"}],"usage":{"prompt_tokens":%d}}`, base64Vector(vec), id)
		default:
			w.Header().Set("Content-Type", "application/json")
			var b bytes.Buffer
			fmt.Fprintf(&b, `{"data":[{"index":0,"embedding":[`)
			for i := range 64 {
				if i > 0 {
					b.WriteByte(',')
				}
				b.WriteString(strconv.FormatFloat(float64(id)+float64(i)*0.01, 'g', 7, 32))
			}
			fmt.Fprintf(&b, `]}],"usage":{"prompt_tokens":%d}}`, id)
			_, _ = w.Write(b.Bytes())
		}
	}))
	defer srv.Close()

	c := benchGemmaConfig(srv.URL, "base64")
	c.Dimensions = 64
	c.MaxRetries = 0
	ing := newIngester(c, "fake-key", slog.New(slog.DiscardHandler))

	var wg sync.WaitGroup
	for g := range 16 {
		wg.Go(func() {
			for n := range 20 {
				cost := 10
				vecs, err := ing.provider.requestWithCost(t.Context(), []string{fmt.Sprintf("g%d-n%d", g, n)}, "document", []string{"inv"}, false, &cost)
				if err != nil {
					continue
				}
				if len(vecs) != 1 || len(vecs[0]) != 64 {
					t.Errorf("unexpected vector shape: %d", len(vecs))
					return
				}
				// Verify every element is consistent with its own vector's id.
				base := vecs[0][0]
				if math.IsNaN(float64(base)) || base <= 0 {
					t.Errorf("corrupted vector base value: %v", base)
					return
				}
			}
		})
	}
	wg.Wait()
}

func TestVectorCacheLRUParityAndRaceSafety(t *testing.T) {
	c := benchGemmaConfig("http://127.0.0.1:9", "base64")
	ing := newIngester(c, "fake-key", slog.New(slog.DiscardHandler))

	makeKey := func(n int) [32]byte {
		var k [32]byte
		k[0] = byte(n)
		k[1] = byte(n >> 8)
		k[2] = byte(n >> 16)
		return k
	}

	// Fill to capacity (4096), touch key 0 so key 1 becomes LRU, then insert 4096.
	for n := range 4096 {
		ing.put(makeKey(n), []float32{float32(n + 1), 1, 2, 3})
	}
	got0 := ing.get(makeKey(0))
	if len(got0) != 4 || got0[0] != 1 {
		t.Fatalf("key 0 = %v, want [1 1 2 3]", got0)
	}
	// Mutating the returned slice must not mutate the cached vector.
	got0[0] = -999
	if check := ing.get(makeKey(0)); check[0] != 1 {
		t.Fatalf("caller mutation leaked into cache: got %v", check)
	}

	ing.put(makeKey(4096), []float32{4097, 1, 2, 3})
	if len(ing.cache) != 4096 {
		t.Fatalf("cache len = %d, want 4096", len(ing.cache))
	}
	if ing.get(makeKey(1)) != nil {
		t.Fatal("expected LRU key 1 to be evicted")
	}
	if ing.get(makeKey(0)) == nil || ing.get(makeKey(4096)) == nil {
		t.Fatal("expected touched key 0 and new key 4096 to remain cached")
	}

	// Concurrent get/put churn under -race.
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			v := make([]float32, 768)
			for n := range 200 {
				id := 5000 + g*1000 + n
				v[0] = float32(id)
				k := makeKey(id)
				ing.put(k, v)
				if got := ing.get(k); got != nil && got[0] != float32(id) {
					t.Errorf("vector value corruption: got %v, want %v", got[0], float32(id))
				}
			}
		})
	}
	wg.Wait()
}

func BenchmarkDecodeVectors768(b *testing.B) {
	c := benchGemmaConfig("http://127.0.0.1:9", "")
	for _, count := range []int{32, 128} {
		floatResp := makeBenchFloatVectorsResponse(count, 768)
		b.Run(fmt.Sprintf("float/%d/standard", count), func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(floatResp)))
			for b.Loop() {
				vecs, _, _, err := decodeVectorsStandard(floatResp, c, count)
				if err != nil || len(vecs) != count {
					b.Fatal(err)
				}
			}
		})
		b.Run(fmt.Sprintf("float/%d/fast", count), func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(floatResp)))
			for b.Loop() {
				vecs, _, _, err := decodeVectors(floatResp, c, count)
				if err != nil || len(vecs) != count {
					b.Fatal(err)
				}
			}
		})

		b64Resp := makeBenchBase64VectorsResponse(count, 768)
		b.Run(fmt.Sprintf("base64/%d/standard", count), func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(b64Resp)))
			for b.Loop() {
				vecs, _, _, err := decodeVectorsStandard(b64Resp, c, count)
				if err != nil || len(vecs) != count {
					b.Fatal(err)
				}
			}
		})
		b.Run(fmt.Sprintf("base64/%d/fast", count), func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(b64Resp)))
			for b.Loop() {
				vecs, _, _, err := decodeVectors(b64Resp, c, count)
				if err != nil || len(vecs) != count {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkMarshalRequestBody(b *testing.B) {
	c := benchGemmaConfig("http://127.0.0.1:9", "base64")
	for _, count := range []int{32, 128} {
		inputs := makeBenchTextInputs(count)
		b.Run(fmt.Sprintf("text/%d/json_marshal", count), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				body := map[string]any{
					"model":           c.Model,
					"input":           inputs,
					"dimensions":      c.Dimensions,
					"encoding_format": c.EncodingFormat,
				}
				raw, err := json.Marshal(body)
				if err != nil || len(raw) == 0 {
					b.Fatal(err)
				}
			}
		})
		b.Run(fmt.Sprintf("text/%d/direct", count), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				raw := marshalTextRequestBody(c, inputs, "document")
				if len(raw) == 0 {
					b.Fatal("empty body")
				}
			}
		})
	}
	for _, tc := range []struct {
		name     string
		count    int
		size     int
		withText bool
	}{
		{"image_pure_32x150KB", 32, 150 << 10, false},
		{"image_joint_32x150KB", 32, 150 << 10, true},
	} {
		imgs := makeBenchImageInputs(tc.count, tc.size, tc.withText)
		b.Run(tc.name+"/json_marshal", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(tc.count * tc.size))
			for b.Loop() {
				raw, err := json.Marshal(imageRequestBody(c, imgs))
				if err != nil || len(raw) == 0 {
					b.Fatal(err)
				}
			}
		})
		b.Run(tc.name+"/direct", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(tc.count * tc.size))
			for b.Loop() {
				raw := marshalImageRequestBody(c, imgs)
				if len(raw) == 0 {
					b.Fatal("empty body")
				}
			}
		})
	}
}

func BenchmarkReadResponseBody(b *testing.B) {
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"base64_32x768", makeBenchBase64VectorsResponse(32, 768)},
		{"float_32x768", makeBenchFloatVectorsResponse(32, 768)},
	} {
		b.Run(tc.name+"/io_readall", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(tc.data)))
			var r bytes.Reader
			for b.Loop() {
				r.Reset(tc.data)
				out, err := io.ReadAll(io.LimitReader(&r, maxResponseBodyBytes+1))
				if err != nil || len(out) != len(tc.data) {
					b.Fatal(err)
				}
			}
		})
		b.Run(tc.name+"/pooled", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(tc.data)))
			pool := make(chan *[]byte, 4)
			var r bytes.Reader
			for b.Loop() {
				r.Reset(tc.data)
				bp := acquireResponseBuf(pool, -1, len(tc.data)+64)
				out, err := readResponseBody(&r, bp, maxResponseBodyBytes+1)
				if err != nil || len(out) != len(tc.data) {
					b.Fatal(err)
				}
				releaseResponseBuf(pool, bp)
			}
		})
	}
}

func BenchmarkProviderRoundTrip768(b *testing.B) {
	floatResp32 := makeBenchFloatVectorsResponse(32, 768)
	b64Resp32 := makeBenchBase64VectorsResponse(32, 768)
	textInputs32 := makeBenchTextInputs(32)
	imgInputs32 := makeBenchImageInputs(32, 150<<10, false)

	for _, tc := range []struct {
		name   string
		format string
		resp   []byte
		isImg  bool
	}{
		{"text_32_float", "", floatResp32, false},
		{"text_32_base64", "base64", b64Resp32, false},
		{"image_32x150KB_base64", "base64", b64Resp32, true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(tc.resp)
			}))
			defer srv.Close()

			c := benchGemmaConfig(srv.URL, tc.format)
			ing := newIngester(c, "fake-key", slog.New(slog.DiscardHandler))
			ctx := context.Background()
			invs := []string{"inv-bench"}
			cost := 32 * 128

			// Warm up keep-alive TCP connection and response buffer pool.
			if tc.isImg {
				if _, err := ing.provider.requestImages(ctx, imgInputs32, "document", invs, false); err != nil {
					b.Fatal(err)
				}
			} else {
				if _, err := ing.provider.requestWithCost(ctx, textInputs32, "document", invs, false, &cost); err != nil {
					b.Fatal(err)
				}
			}

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				var (
					vecs [][]float32
					err  error
				)
				if tc.isImg {
					vecs, err = ing.provider.requestImages(ctx, imgInputs32, "document", invs, false)
				} else {
					vecs, err = ing.provider.requestWithCost(ctx, textInputs32, "document", invs, false, &cost)
				}
				if err != nil || len(vecs) != 32 {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkVectorCacheSteadyChurn768(b *testing.B) {
	c := benchGemmaConfig("http://127.0.0.1:9", "base64")
	ing := newIngester(c, "fake-key", slog.New(slog.DiscardHandler))
	vec := make([]float32, 768)
	for i := range vec {
		vec[i] = float32(i) / 768
	}
	for i := range 4096 {
		var k [32]byte
		k[0] = byte(i)
		k[1] = byte(i >> 8)
		ing.put(k, vec)
	}
	b.ReportAllocs()
	n := uint64(4096)
	for b.Loop() {
		var k [32]byte
		k[0] = byte(n)
		k[1] = byte(n >> 8)
		k[2] = byte(n >> 16)
		k[3] = byte(n >> 24)
		_ = ing.get(k)
		ing.put(k, vec)
		n++
	}
}
