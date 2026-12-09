package plugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// The joint text pairs the image with what it shows: the title, the caption
// and the compact facts (persons shown, keywords, location, date). Camera and
// attribution facts never reach it, a captionless photo with only camera
// facts gets no joint vector, and a long caption never pushes the facts out.
func TestBuildJointImageTextIsCompactAndDeduplicated(t *testing.T) {
	longCaption := make([]string, 200)
	for n := range longCaption {
		longCaption[n] = "word" + strconv.Itoa(n+1)
	}
	for _, tc := range []struct {
		name  string
		parts []quivrplugin.IngestPart
		want  string
	}{
		{
			name: "captionless photo with only camera facts",
			parts: []quivrplugin.IngestPart{{Key: "metadata", Role: "metadata", Text: "Camera: ExampleCam Model 7\nLens: Example 35mm f/1.4\n" +
				"Exposure: f/2.8, 1/250 s, ISO 200, 35 mm\nImage: JPEG, 6000 x 4000 pixels"}},
			want: "",
		},
		{
			name:  "attribution only",
			parts: []quivrplugin.IngestPart{{Key: "metadata", Role: "metadata", Text: "Creator: Example Photographer\nCredit: Example Studio\nCopyright: (c) Example"}},
			want:  "",
		},
		{
			name: "editorial metadata",
			parts: []quivrplugin.IngestPart{
				{Key: "title", Role: "title", Text: "Harbour at dusk"},
				{Key: "caption", Role: "caption", Text: "Fishing boats moored along the old harbour wall."},
				{Key: "metadata", Role: "metadata", Text: "Persons: Jane Example, John Sample\nKeywords: Harbour, jane example, Boats, harbour\n" +
					"Location: Old Town, Example City\nCaptured: 2013-11-18T05:39:00\nCreator: Example Photographer\nCamera: ExampleCam"},
			},
			want: "title: Harbour at dusk | text: Fishing boats moored along the old harbour wall. Persons: Jane Example, John Sample. " +
				"Keywords: Harbour, Boats. Location: Old Town, Example City. Date: 2013-11-18 <|image|>",
		},
		{
			name: "legacy metadata repeating title and caption keeps every fact",
			parts: []quivrplugin.IngestPart{
				{Key: "title", Role: "title", Text: "Harbour at dusk"},
				{Key: "caption", Role: "caption", Text: strings.Join(longCaption, " ")},
				{Key: "metadata", Role: "metadata", Text: "Title: Harbour at dusk\nHeadline: Harbour at dusk\nCaption: " + strings.Join(longCaption, " ") +
					"\nKeywords: Harbour, dusk\nLocation: Example City, Example Country\nCaptured: 2024-05-01T18:30:00+02:00\nImage: JPEG, 96 x 64 pixels"},
			},
			want: "title: Harbour at dusk | text: " + strings.Join(longCaption[:120-10], " ") +
				". Keywords: Harbour, dusk. Location: Example City, Example Country. Date: 2024-05-01 <|image|>",
		},
		{
			name:  "legacy metadata stands in for missing title and caption parts",
			parts: []quivrplugin.IngestPart{{Key: "metadata", Role: "metadata", Text: "Title: Old title\nHeadline: Harbour at dusk\nCaption: Boats at rest.\nImage: PNG, 40 x 20 pixels"}},
			want:  "title: Harbour at dusk | text: Boats at rest. <|image|>",
		},
		{
			name: "free metadata text from another normalizer is editorial",
			parts: []quivrplugin.IngestPart{
				{Key: "title", Role: "title", Text: "FILES - Lighthouse"},
				{Key: "metadata", Role: "metadata", Text: "A lighthouse on a rocky shore\nLighthouse"},
			},
			want: "title: Lighthouse | text: A lighthouse on a rocky shore <|image|>",
		},
		{
			name:  "keywords without caption",
			parts: []quivrplugin.IngestPart{{Key: "metadata", Role: "metadata", Text: "Keywords: storm, coast"}},
			want:  "title: none | text: Keywords: storm, coast <|image|>",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := buildJointImageText(tc.parts)
			if got != tc.want {
				t.Fatalf("joint text\n got %q\nwant %q", got, tc.want)
			}
			if got != "" && strings.Count(got, "Harbour at dusk") > 1 {
				t.Fatalf("title repeated in joint text: %q", got)
			}
		})
	}
}

func TestBuildJointImageTextBoundsFacts(t *testing.T) {
	var keywords []string
	for n := range 40 {
		keywords = append(keywords, "kw"+strconv.Itoa(n))
	}
	got := buildJointImageText([]quivrplugin.IngestPart{{Key: "metadata", Role: "metadata", Text: "Keywords: " + strings.Join(keywords, ", ")}})
	if !strings.Contains(got, "kw11") || strings.Contains(got, "kw12") {
		t.Fatalf("keywords not capped at %d: %q", maxJointKeywords, got)
	}
	if words := len(strings.Fields(got)); words > maxJointEditorialWords+8 {
		t.Fatalf("joint text has %d words", words)
	}
}

// exifJPEG encodes img as a JPEG whose APP1 EXIF IFD0 carries orientation.
func exifJPEG(t *testing.T, img image.Image, orientation int, order binary.ByteOrder) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	app1 := append([]byte("Exif\x00\x00"), tiffWithOrientation(orientation, order)...)
	seg := []byte{0xFF, 0xE1, 0, 0}
	binary.BigEndian.PutUint16(seg[2:], uint16(len(app1)+2))
	out := append([]byte{}, raw[:2]...)
	out = append(out, seg...)
	out = append(out, app1...)
	return append(out, raw[2:]...)
}

func tiffWithOrientation(orientation int, order binary.ByteOrder) []byte {
	t := make([]byte, 8+2+12+4)
	if order == binary.LittleEndian {
		copy(t, "II")
	} else {
		copy(t, "MM")
	}
	order.PutUint16(t[2:], 42)
	order.PutUint32(t[4:], 8)
	order.PutUint16(t[8:], 1)
	order.PutUint16(t[10:], tagOrientation)
	order.PutUint16(t[12:], 3)
	order.PutUint32(t[14:], 1)
	order.PutUint16(t[18:], uint16(orientation))
	return t
}

func TestExifOrientation(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 8, 4))
	var plain bytes.Buffer
	if err := jpeg.Encode(&plain, img, nil); err != nil {
		t.Fatal(err)
	}
	webpChunk := func(chunk string, body []byte) []byte {
		out := []byte("RIFF\x00\x00\x00\x00WEBP")
		out = append(out, "VP8X"...)
		out = binary.LittleEndian.AppendUint32(out, 10)
		out = append(out, make([]byte, 10)...)
		out = append(out, chunk...)
		out = binary.LittleEndian.AppendUint32(out, uint32(len(body)))
		out = append(out, body...)
		if len(body)%2 == 1 {
			out = append(out, 0)
		}
		return out
	}
	for name, tc := range map[string]struct {
		data []byte
		want int
	}{
		"jpeg big endian":         {exifJPEG(t, img, 6, binary.BigEndian), 6},
		"jpeg little endian":      {exifJPEG(t, img, 8, binary.LittleEndian), 8},
		"jpeg without exif":       {plain.Bytes(), 1},
		"jpeg orientation absurd": {exifJPEG(t, img, 42, binary.BigEndian), 1},
		"webp exif chunk":         {webpChunk("EXIF", tiffWithOrientation(3, binary.LittleEndian)), 3},
		"webp exif with preamble": {webpChunk("EXIF", append([]byte("Exif\x00\x00"), tiffWithOrientation(5, binary.BigEndian)...)), 5},
		"webp without exif":       {webpChunk("ICCP", []byte{1, 2, 3}), 1},
		"truncated jpeg":          {exifJPEG(t, img, 6, binary.BigEndian)[:20], 1},
		"truncated tiff":          {webpChunk("EXIF", []byte("MM\x00\x2a\x00\x00\x00\x08\x00")), 1},
		"png":                     {makeSyntheticPNG(t, 4, 4), 1},
		"empty":                   {nil, 1},
	} {
		if got := exifOrientation(tc.data); got != tc.want {
			t.Errorf("%s: orientation %d, want %d", name, got, tc.want)
		}
	}
}

// Every EXIF orientation lands the stored top-left pixel where a viewer
// shows it, matching the image-metadata renditions.
func TestOrientImageAllEightOrientations(t *testing.T) {
	const w, h = 3, 2
	src := image.NewRGBA(image.Rect(0, 0, w, h))
	marker := color.RGBA{R: 255, A: 255}
	src.SetRGBA(0, 0, marker)
	for o, want := range map[int]struct{ w, h, x, y int }{
		1: {3, 2, 0, 0}, 2: {3, 2, 2, 0}, 3: {3, 2, 2, 1}, 4: {3, 2, 0, 1},
		5: {2, 3, 0, 0}, 6: {2, 3, 1, 0}, 7: {2, 3, 1, 2}, 8: {2, 3, 0, 2},
	} {
		got := orientImage(src, o)
		if b := got.Bounds(); b.Dx() != want.w || b.Dy() != want.h {
			t.Fatalf("orientation %d: %dx%d, want %dx%d", o, b.Dx(), b.Dy(), want.w, want.h)
		}
		if c := color.RGBAModel.Convert(got.At(want.x, want.y)).(color.RGBA); c != marker {
			t.Fatalf("orientation %d: marker not at (%d,%d)", o, want.x, want.y)
		}
	}
}

// solidWebP is a lossless VP8L WebP of one color: five single-symbol prefix
// codes, so the pixels take no bits.
func solidWebP(w, h int, c color.RGBA) []byte {
	var bits []bool
	put := func(v uint32, n int) {
		for i := range n {
			bits = append(bits, v>>i&1 == 1)
		}
	}
	put(0x2f, 8)
	put(uint32(w-1), 14)
	put(uint32(h-1), 14)
	put(0, 1) // alpha unused
	put(0, 3) // version
	put(0, 1) // no transform
	put(0, 1) // no color cache
	put(0, 1) // no meta prefix codes
	for _, symbol := range []uint8{c.G, c.R, c.B, c.A, 0} {
		put(1, 1) // simple code
		put(0, 1) // one symbol
		put(1, 1) // 8-bit symbol
		put(uint32(symbol), 8)
	}
	data := make([]byte, (len(bits)+7)/8)
	for i, b := range bits {
		if b {
			data[i/8] |= 1 << (i % 8)
		}
	}
	chunk := append([]byte("VP8L"), binary.LittleEndian.AppendUint32(nil, uint32(len(data)))...)
	chunk = append(chunk, data...)
	if len(data)%2 == 1 {
		chunk = append(chunk, 0)
	}
	out := append([]byte("RIFF"), binary.LittleEndian.AppendUint32(nil, uint32(4+len(chunk)))...)
	out = append(out, "WEBP"...)
	return append(out, chunk...)
}

// halvesImage is red on its left half and blue on its right half.
func halvesImage(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			c := color.RGBA{R: 230, G: 20, B: 20, A: 255}
			if x >= w/2 {
				c = color.RGBA{R: 20, G: 20, B: 230, A: 255}
			}
			img.SetRGBA(x, y, c)
		}
	}
	return img
}

func decodeItem(t *testing.T, item map[string]any) image.Image {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(item["data"].(string))
	if err != nil {
		t.Fatal(err)
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	return img
}

// WebP crops are cut from decoded pixels (never five copies of the full
// frame), and an original with an EXIF rotation is cropped upright.
func TestImageCropsDecodeWebPAndHonourExifOrientation(t *testing.T) {
	if _, _, err := image.Decode(bytes.NewReader(solidWebP(4, 4, color.RGBA{G: 255, A: 255}))); err != nil {
		t.Fatalf("test WebP does not decode: %v", err)
	}
	provider := &imageProvider{}
	server := httptest.NewServer(provider)
	defer server.Close()
	c, err := parseConfiguration([]byte(`{"format":"openai","base_url":"` + server.URL + `","auth":"bearer","model":"test-model","dimensions":8,"enable_images":true,"image_crop_mode":"quads_70"}`))
	if err != nil {
		t.Fatal(err)
	}
	h := imageHandler(t, c, nil)
	webpBytes := solidWebP(200, 100, color.RGBA{R: 10, G: 200, B: 30, A: 255})
	// Stored 200x100, left red / right blue; orientation 6 shows it 100x200
	// with red on top and blue at the bottom.
	rotated := exifJPEG(t, halvesImage(200, 100), 6, binary.BigEndian)
	req := ingestRequest(c, "", false)
	req.Parts = []quivrplugin.IngestPart{}
	req.Spaces = []string{c.spaceID()}
	req.BlobParts = []quivrplugin.IngestBlobPart{fileBlob(t, "photo-webp", "image/webp", webpBytes)}
	if got := invokeIngestion(t, h, c, "segment_and_embed", req); got.Code != 200 {
		t.Fatalf("webp: %d %s", got.Code, got.Body)
	}
	pure, _ := imageItemsByKind(t, provider)
	if len(pure) != 5 {
		t.Fatalf("webp: %d items, want full frame + 4 crops", len(pure))
	}
	for n, item := range pure[1:] {
		img := decodeItem(t, item)
		if b := img.Bounds(); b.Dx() != 140 || b.Dy() != 70 || item["media_type"] != "image/jpeg" {
			t.Fatalf("webp crop %d is %dx%d %v, want a 140x70 JPEG crop", n, b.Dx(), b.Dy(), item["media_type"])
		}
	}

	provider.mu.Lock()
	provider.images = nil
	provider.mu.Unlock()
	req.BlobParts = []quivrplugin.IngestBlobPart{fileBlob(t, "photo-rotated", "image/jpeg", rotated)}
	if got := invokeIngestion(t, h, c, "segment_and_embed", req); got.Code != 200 {
		t.Fatalf("rotated: %d %s", got.Code, got.Body)
	}
	pure, _ = imageItemsByKind(t, provider)
	if len(pure) != 5 {
		t.Fatalf("rotated: %d items, want 5", len(pure))
	}
	isRed := func(c color.Color) bool { r, _, b, _ := c.RGBA(); return r > 2*b }
	isBlue := func(c color.Color) bool { r, _, b, _ := c.RGBA(); return b > 2*r }
	tl, bl := decodeItem(t, pure[1]), decodeItem(t, pure[3])
	if b := tl.Bounds(); b.Dx() != 70 || b.Dy() != 140 {
		t.Fatalf("rotated crop is %dx%d, want an upright 70x140", b.Dx(), b.Dy())
	}
	if !isRed(tl.At(35, 5)) || !isBlue(bl.At(35, 135)) {
		t.Fatalf("rotated crops are not upright: top-left crop top %v, bottom-left crop bottom %v", tl.At(35, 5), bl.At(35, 135))
	}
}

// Owns encoded byte parity with the pre-pooling path. Check retained crops
// after more encodes have had a chance to reuse their scratch.
func TestCropEncodingByteParity(t *testing.T) {
	pattern := func(w, h int) *image.RGBA {
		img := image.NewRGBA(image.Rect(0, 0, w, h))
		for y := range h {
			for x := range w {
				img.SetRGBA(x, y, color.RGBA{R: uint8(x*3 + y), G: uint8(x + y*5), B: uint8(x ^ y), A: 255})
			}
		}
		return img
	}
	src := pattern(233, 117)
	var pngSource bytes.Buffer
	if err := png.Encode(&pngSource, src); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, mediaType string
		raw             []byte
		sha256          string
	}{
		{"rotated JPEG", "image/jpeg", exifJPEG(t, src, 6, binary.BigEndian), "119fb7b05d47e2fa6f2e49c331fc45ba3e267c4f61734b6feb190bbf6be5776b"},
		{"PNG", "image/png", pngSource.Bytes(), "df217f36a0802174ef4a59b6794e4719aa492e19109a95a3459ebeb32832089d"},
		{"WebP", "image/webp", solidWebP(233, 117, color.RGBA{R: 10, G: 200, B: 30, A: 255}), "2e8528fbb098acd06480e99e0e85102bcfd4b17a623e25262eda46d6d7fcf75f"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decoded, format, err := image.Decode(bytes.NewReader(tc.raw))
			if err != nil {
				t.Fatal(err)
			}
			upright := orientImage(decoded, exifOrientation(tc.raw))
			crops := encodeImageCrops(upright, format, tc.raw, tc.mediaType, quads70Crops)
			other := pattern(74, 49)
			encodeImageCrops(other, "png", pngSource.Bytes(), "image/png", quads70Crops)
			encodeImageCrops(other, "jpeg", tc.raw, "image/jpeg", quads70Crops)
			digest := sha256.New()
			for _, crop := range crops {
				digest.Write(crop.data)
			}
			if got := hex.EncodeToString(digest.Sum(nil)); got != tc.sha256 {
				t.Fatalf("encoded quad SHA-256 = %s, want %s", got, tc.sha256)
			}
		})
	}
}

// Concurrent Versions cropping and pairing text on one ingester share its
// cache and batchers without races (run with -race).
func TestConcurrentCropAndJointIngestionIsRaceFree(t *testing.T) {
	provider := &imageProvider{}
	server := httptest.NewServer(provider)
	defer server.Close()
	c, err := parseConfiguration([]byte(`{"format":"openai","base_url":"` + server.URL + `","auth":"bearer","model":"test-model","dimensions":8,"enable_images":true,"image_crop_mode":"quads_70","emit_joint_image_vector":true,"batch_wait_ms":5}`))
	if err != nil {
		t.Fatal(err)
	}
	h := imageHandler(t, c, nil)
	blobs := []quivrplugin.IngestBlobPart{
		fileBlob(t, "webp", "image/webp", solidWebP(64, 48, color.RGBA{R: 200, G: 100, B: 50, A: 255})),
		fileBlob(t, "rotated", "image/jpeg", exifJPEG(t, halvesImage(64, 48), 8, binary.LittleEndian)),
	}
	// Requests are signed up front: signing sets the test environment.
	var requests []*http.Request
	for n := range 16 {
		req := ingestRequest(c, "", false)
		req.InvocationID = "inv-race-" + strconv.Itoa(n)
		req.Spaces = []string{c.spaceID()}
		req.Parts = []quivrplugin.IngestPart{
			{Key: "title", Role: "title", Text: "Harbour " + strconv.Itoa(n%4)},
			{Key: "metadata", Role: "metadata", Text: "Persons: Jane Example\nKeywords: harbour\nCamera: ExampleCam"},
		}
		req.BlobParts = blobs
		body, _ := json.Marshal(req)
		r := httptest.NewRequest("POST", "/v0/contributions/ingestion/segment_and_embed", bytes.NewReader(body))
		signTestRequest(t, c.PluginID, r, body)
		requests = append(requests, r)
	}
	var wg sync.WaitGroup
	errs := make(chan string, len(requests))
	for _, r := range requests {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			if rec.Code != 200 {
				errs <- rec.Body.String()
				return
			}
			var answer ingestAnswer
			if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
				errs <- err.Error()
				return
			}
			images := 0
			for _, s := range answer.Segments {
				if s.Modality == "image" {
					images++
				}
			}
			if images != 12 {
				errs <- "image segments " + strconv.Itoa(images)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}
}

// Block the first text response until the next text batch and the image reach
// the provider. Distinct vectors make a completion-order mixup observable.
func TestSegmentAndEmbedOverlapsTextBatchesAndImage(t *testing.T) {
	for _, wait := range []int{0, 5} {
		t.Run("batch_wait_"+strconv.Itoa(wait), func(t *testing.T) {
			arrived := make(chan int, 3)
			releaseFirst := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct{ Input []json.RawMessage }
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Input) != 1 {
					http.Error(w, "one input expected", http.StatusBadRequest)
					return
				}
				var text string
				lane := 2 // image
				if json.Unmarshal(body.Input[0], &text) == nil {
					lane = 0
					if strings.Contains(text, "bbbb") {
						lane = 1
					}
				}
				arrived <- lane
				if lane == 0 {
					select {
					case <-releaseFirst:
					case <-r.Context().Done():
						return
					}
				}
				var vector [8]int
				vector[lane] = 1
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": []map[string]any{{"index": 0, "embedding": vector}},
				})
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()

			c := testConfig("openai", server.URL)
			c.EnableImages, c.ImageMaxEdge = true, defaultImageMaxEdge
			c.BatchWaitMS, c.BatchSize, c.MaxTokens = wait, 1, 18
			ing := newIngester(c, "fake-key", slog.New(slog.DiscardHandler))
			req := ingestRequest(c, "aaaaaaaaaabbbbbbbbbb", true)
			req.BlobParts = []quivrplugin.IngestBlobPart{fileBlob(t, "photo", "image/jpeg", exifJPEG(t, halvesImage(64, 48), 1, binary.BigEndian))}
			type outcome struct {
				segments []quivrplugin.Segment
				err      error
			}
			done := make(chan outcome, 1)
			go func() {
				segments, err := ing.SegmentAndEmbed(ctx, req)
				done <- outcome{segments, err}
			}()
			var seen [3]bool
			for range seen {
				select {
				case lane := <-arrived:
					seen[lane] = true
				case out := <-done:
					t.Fatalf("ingestion returned before all requests arrived: %v", out.err)
				case <-ctx.Done():
					t.Fatalf("requests did not overlap: saw text 1, text 2, image = %v", seen)
				}
			}
			close(releaseFirst)
			out := <-done
			if out.err != nil || len(out.segments) != len(seen) || !seen[0] || !seen[1] || !seen[2] {
				t.Fatalf("ingestion got %d segments, observed requests %v: %v", len(out.segments), seen, out.err)
			}
			for n, segment := range out.segments {
				vector := segment.Vectors[c.spaceID()]
				if len(vector) != 8 || vector[n] != 1 {
					t.Fatalf("segment %d has vector %v, want unit vector at index %d", n, vector, n)
				}
			}
		})
	}
}
