package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"math"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// opaqueImage hides the concrete image type so analyzePixels takes the
// generic img.At path: the pre-optimization reference.
type opaqueImage struct{ image.Image }

func randomRGBA(rng *rand.Rand, r image.Rectangle) *image.RGBA {
	img := image.NewRGBA(r)
	for i := 0; i+3 < len(img.Pix); i += 4 {
		a := uint8(rng.Intn(256))
		img.Pix[i+3] = a
		for c := 0; c < 3; c++ { // premultiplied: channel <= alpha
			img.Pix[i+c] = uint8(rng.Intn(int(a) + 1))
		}
	}
	return img
}

func randomNRGBA(rng *rand.Rand, r image.Rectangle) *image.NRGBA {
	img := image.NewNRGBA(r)
	rng.Read(img.Pix)
	return img
}

func randomYCbCr(rng *rand.Rand, r image.Rectangle, ratio image.YCbCrSubsampleRatio) *image.YCbCr {
	img := image.NewYCbCr(r, ratio)
	rng.Read(img.Y)
	rng.Read(img.Cb)
	rng.Read(img.Cr)
	return img
}

func parityImages(rng *rand.Rand) map[string]image.Image {
	out := map[string]image.Image{}
	for _, r := range []image.Rectangle{image.Rect(0, 0, 97, 61), image.Rect(0, 0, 5, 3), image.Rect(0, 0, 640, 480)} {
		key := r.String()
		out["rgba"+key] = randomRGBA(rng, r)
		out["nrgba"+key] = randomNRGBA(rng, r)
		for _, ratio := range []image.YCbCrSubsampleRatio{
			image.YCbCrSubsampleRatio444, image.YCbCrSubsampleRatio422, image.YCbCrSubsampleRatio420,
			image.YCbCrSubsampleRatio440, image.YCbCrSubsampleRatio411, image.YCbCrSubsampleRatio410,
		} {
			out["ycbcr"+ratio.String()+key] = randomYCbCr(rng, r, ratio)
		}
	}
	// Sub-images have a non-zero origin and a stride wider than the bounds.
	out["rgba-sub"] = randomRGBA(rng, image.Rect(0, 0, 200, 150)).SubImage(image.Rect(13, 7, 190, 141))
	out["nrgba-sub"] = randomNRGBA(rng, image.Rect(0, 0, 200, 150)).SubImage(image.Rect(13, 7, 190, 141))
	out["ycbcr-sub"] = randomYCbCr(rng, image.Rect(0, 0, 200, 150), image.YCbCrSubsampleRatio420).SubImage(image.Rect(13, 7, 190, 141))
	return out
}

func TestAnalyzePixelsFastPathsAreBitIdentical(t *testing.T) {
	rng := rand.New(rand.NewSource(34202))
	for name, img := range parityImages(rng) {
		b := img.Bounds()
		w, h := b.Dx(), b.Dy()
		rects := []image.Rectangle{
			image.Rect(0, 0, w, h),
			image.Rect(0, 0, w/2, h/2),
			image.Rect(w/3, h/4, w, h),
			image.Rect(w+5, h+5, w+9, h+9), // outside: falls back to the full bounds
		}
		for _, rect := range rects {
			got := analyzePixels(img, rect)
			want := analyzePixels(opaqueImage{img}, rect)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("%s %v: fast path stats\n%+v\nwant\n%+v", name, rect, got, want)
			}
		}
		for _, cfg := range []pluginConfig{{RegionMode: "full"}, {RegionMode: "grid", GridRows: 3, GridCols: 2}} {
			for _, pr := range planRegions(w, h, cfg) {
				fast, _ := builtinEncoder{}.embedRegion(context.Background(), decodedImage{img: img, format: "png"}, nil, pr)
				slow, _ := builtinEncoder{}.embedRegion(context.Background(), decodedImage{img: opaqueImage{img}, format: "png"}, nil, pr)
				for i := range fast {
					if math.Float32bits(fast[i]) != math.Float32bits(slow[i]) {
						t.Fatalf("%s %s: vector[%d] = %v, want %v", name, pr.region.Label, i, fast[i], slow[i])
					}
				}
			}
		}
	}
}

func TestEmbedRegionsParallelMatchesSequential(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	img := randomNRGBA(rng, image.Rect(0, 0, 211, 157))
	decoded := decodedImage{img: img, width: 211, height: 157, format: "png", mediaType: "image/png"}
	regions := planRegions(decoded.width, decoded.height, pluginConfig{RegionMode: "grid", GridRows: 4, GridCols: 4})
	encoders := map[string]crossModalEncoder{visionSpaceID: builtinEncoder{}}
	spaces := []string{visionSpaceID}
	seq, err := embedRegions(context.Background(), encoders, spaces, decoded, nil, regions, 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, workers := range []int{2, 4, 64} {
		par, err := embedRegions(context.Background(), encoders, spaces, decoded, nil, regions, workers)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(par, seq) {
			t.Fatalf("workers=%d: parallel vectors differ from sequential", workers)
		}
		for i, v := range par {
			var n float64
			for _, x := range v[visionSpaceID] {
				n += float64(x) * float64(x)
			}
			if math.Abs(n-1) > 1e-5 {
				t.Fatalf("region %d not L2-normalized: |v|^2=%v", i, n)
			}
		}
	}

	// End to end: segment order and vectors are deterministic.
	pngData := makePNG(t, 64, 48, func(x, y int) color.NRGBA {
		return color.NRGBA{R: uint8(x * 4), G: uint8(y * 5), B: uint8(x ^ y), A: 255}
	}, nil)
	cfg := json.RawMessage(`{"region_mode":"grid","grid_rows":4,"grid_cols":4}`)
	run := func() []quivrplugin.Segment {
		segs, err := crossModalPlugin{}.SegmentAndEmbed(context.Background(), &quivrplugin.IngestRequest{
			Configuration: cfg,
			BlobParts:     []quivrplugin.IngestBlobPart{writeTempBlob(t, "grid.png", pngData)},
			Spaces:        []string{visionSpaceID},
		})
		if err != nil {
			t.Fatal(err)
		}
		return segs
	}
	first := run()
	if len(first) != 17 || first[0].Region.Label != "full" || first[1].Region.Label != "grid:0,0" || first[16].Region.Label != "grid:3,3" {
		t.Fatalf("unexpected segment order: %d segments", len(first))
	}
	for range 5 {
		if again := run(); !reflect.DeepEqual(again, first) {
			t.Fatal("grid segments are not deterministic across runs")
		}
	}
}

// scriptedEncoder fails chosen regions after a per-region delay.
type scriptedEncoder struct {
	fail    map[string]error
	delay   map[string]time.Duration
	started atomic.Int32
}

func (e *scriptedEncoder) embedRegion(ctx context.Context, _ decodedImage, _ []byte, pr plannedRegion) ([]float32, error) {
	e.started.Add(1)
	select {
	case <-time.After(e.delay[pr.region.Label]):
	case <-ctx.Done():
		return nil, errors.New("cancelled " + pr.region.Label)
	}
	if err := e.fail[pr.region.Label]; err != nil {
		return nil, err
	}
	return []float32{1}, nil
}

func (e *scriptedEncoder) embedQuery(context.Context, string) ([]float32, error) { return nil, nil }

func TestEmbedRegionsReturnsSequentialError(t *testing.T) {
	regions := planRegions(40, 40, pluginConfig{RegionMode: "grid", GridRows: 4, GridCols: 4})
	errEarly := errors.New("early region failed")
	errLate := errors.New("late region failed")
	enc := &scriptedEncoder{
		// grid:0,3 is region 4; grid:0,1 is region 2 and fails last in time.
		fail:  map[string]error{"grid:0,1": errEarly, "grid:0,3": errLate},
		delay: map[string]time.Duration{"grid:0,1": 30 * time.Millisecond, "grid:0,2": time.Second},
	}
	_, err := embedRegions(context.Background(), map[string]crossModalEncoder{"s": enc}, []string{"s"}, decodedImage{}, nil, regions, 4)
	if err != errEarly {
		t.Fatalf("err = %v, want the lowest-index region error %v", err, errEarly)
	}
	if n := enc.started.Load(); n > 6 {
		t.Fatalf("dispatched %d regions after a failure, want no dispatch past the failed region", n)
	}
}

func TestHTTPFullFrameSendsOriginalBytesAndCropsGrid(t *testing.T) {
	var mu sync.Mutex
	got := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input struct {
				DataURI string                  `json:"data_uri"`
				Region  quivrplugin.ImageRegion `json:"region"`
			} `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		got[body.Input.Region.Label] = body.Input.DataURI
		mu.Unlock()
		vec := make([]float64, vectorDims)
		vec[0] = 1
		_ = json.NewEncoder(w).Encode(map[string]any{"vector": vec})
	}))
	defer srv.Close()

	pngData := makePNG(t, 16, 16, func(x, y int) color.NRGBA {
		return color.NRGBA{R: uint8(x * 16), G: uint8(y * 16), B: 7, A: 255}
	}, map[string]string{"Title": "kept in the original bytes"})
	cfg := json.RawMessage(`{"backend":"http","base_url":"` + srv.URL + `","region_mode":"grid","grid_rows":2,"grid_cols":2}`)
	segs, err := crossModalPlugin{}.SegmentAndEmbed(context.Background(), &quivrplugin.IngestRequest{
		Configuration: cfg,
		BlobParts:     []quivrplugin.IngestBlobPart{writeTempBlob(t, "full.png", pngData)},
		Spaces:        []string{externalSpaceID},
	})
	if err != nil {
		t.Fatal(err)
	}
	wantLabels := []string{"full", "grid:0,0", "grid:0,1", "grid:1,0", "grid:1,1"}
	for i, s := range segs {
		if s.Region.Label != wantLabels[i] {
			t.Fatalf("segment %d label %q, want %q", i, s.Region.Label, wantLabels[i])
		}
	}
	if want := "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngData); got["full"] != want {
		t.Fatal("full-frame region must send the original image bytes uncropped")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(got["grid:1,1"], "data:image/png;base64,"))
	if err != nil {
		t.Fatal(err)
	}
	crop, err := png.Decode(bytes.NewReader(raw))
	if err != nil || crop.Bounds().Dx() != 8 || crop.Bounds().Dy() != 8 {
		t.Fatalf("grid region must send an 8x8 PNG crop: err=%v", err)
	}
}

func TestHTTPEncodersSharePooledClientWithoutRedirects(t *testing.T) {
	cfg := pluginConfig{Backend: "http", BaseURL: "http://127.0.0.1:1", Auth: "none"}
	a, _, _ := newEncoderForSpace(cfg, externalSpaceID)
	b, _, _ := newEncoderForSpace(cfg, externalSpaceID)
	ca, cb := a.(*httpEncoder).client, b.(*httpEncoder).client
	if ca != cb || ca != sharedHTTPClient {
		t.Fatal("http encoders must share the pooled client")
	}
	if tr, ok := ca.Transport.(*http.Transport); !ok || tr.MaxIdleConnsPerHost != 32 {
		t.Fatal("pooled transport must keep 32 idle connections per host")
	}
	redirected := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elsewhere" {
			redirected = true
			return
		}
		http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	enc, _, _ := newEncoderForSpace(pluginConfig{Backend: "http", BaseURL: srv.URL, Auth: "none", QueryRequestTimeoutMS: 2000}, externalSpaceID)
	if _, err := enc.embedQuery(context.Background(), "x"); err == nil || redirected {
		t.Fatalf("redirects must not be followed: err=%v redirected=%v", err, redirected)
	}
}

func BenchmarkAnalyzePixels(b *testing.B) {
	rng := rand.New(rand.NewSource(1))
	r := image.Rect(0, 0, 1024, 768)
	for _, tc := range []struct {
		name string
		img  image.Image
	}{
		{"rgba", randomRGBA(rng, r)},
		{"nrgba", randomNRGBA(rng, r)},
		{"ycbcr420", randomYCbCr(rng, r, image.YCbCrSubsampleRatio420)},
	} {
		b.Run(tc.name+"/generic", func(b *testing.B) {
			b.ReportAllocs()
			img := opaqueImage{tc.img}
			for b.Loop() {
				analyzePixels(img, r)
			}
		})
		b.Run(tc.name+"/fast", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				analyzePixels(tc.img, r)
			}
		})
	}
}

func benchVectorServer(latency time.Duration) *httptest.Server {
	vec := make([]float64, vectorDims)
	vec[0] = 1
	resp, _ := json.Marshal(map[string]any{"vector": vec})
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = bytes.NewBuffer(nil).ReadFrom(r.Body)
		time.Sleep(latency)
		_, _ = w.Write(resp)
	}))
}

func benchPNG(b *testing.B, w, h int) []byte {
	rng := rand.New(rand.NewSource(2))
	var buf bytes.Buffer
	if err := png.Encode(&buf, randomNRGBA(rng, image.Rect(0, 0, w, h))); err != nil {
		b.Fatal(err)
	}
	return buf.Bytes()
}

// BenchmarkHTTPFullFrameRegion pairs the old full-frame path (re-crop and
// re-encode the whole image as PNG) with sending the original bytes.
func BenchmarkHTTPFullFrameRegion(b *testing.B) {
	srv := benchVectorServer(0)
	defer srv.Close()
	data := benchPNG(b, 1024, 768)
	decoded, err := decodeImage(data, "image/png")
	if err != nil {
		b.Fatal(err)
	}
	full := planRegions(decoded.width, decoded.height, pluginConfig{RegionMode: "full"})[0]
	enc := &httpEncoder{baseURL: srv.URL, auth: "none", model: httpModelID, client: sharedHTTPClient}
	b.Run("crop", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := enc.embedRegion(context.Background(), decoded, nil, full); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("raw", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := enc.embedRegion(context.Background(), decoded, data, full); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// BenchmarkHTTPGridEmbed pairs the old sequential grid loop on a fresh
// default-transport client with 4-way parallel embedding on the pooled client
// against a backend with 2ms latency (4x4 grid: 17 regions).
func BenchmarkHTTPGridEmbed(b *testing.B) {
	srv := benchVectorServer(2 * time.Millisecond)
	defer srv.Close()
	data := benchPNG(b, 256, 256)
	decoded, err := decodeImage(data, "image/png")
	if err != nil {
		b.Fatal(err)
	}
	regions := planRegions(decoded.width, decoded.height, pluginConfig{RegionMode: "grid", GridRows: 4, GridCols: 4})
	spaces := []string{externalSpaceID}
	run := func(b *testing.B, client *http.Client, workers int, raw []byte) {
		b.ReportAllocs()
		for b.Loop() {
			enc := &httpEncoder{baseURL: srv.URL, auth: "none", model: httpModelID, client: client}
			if _, err := embedRegions(context.Background(), map[string]crossModalEncoder{externalSpaceID: enc}, spaces, decoded, raw, regions, workers); err != nil {
				b.Fatal(err)
			}
		}
	}
	b.Run("sequential", func(b *testing.B) {
		run(b, &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, 1, nil)
	})
	b.Run("parallel4", func(b *testing.B) { run(b, sharedHTTPClient, regionEmbedWorkers, data) })
}
