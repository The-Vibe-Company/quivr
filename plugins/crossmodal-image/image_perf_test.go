package main

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"image/png"
	"math/rand"
	"reflect"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// crossmodalImagePerfNonSubImage hides any SubImage method on the wrapped image
// to exercise cropToPNG's draw.Draw fallback path.
type crossmodalImagePerfNonSubImage struct {
	img image.Image
}

func (n crossmodalImagePerfNonSubImage) ColorModel() color.Model { return n.img.ColorModel() }
func (n crossmodalImagePerfNonSubImage) Bounds() image.Rectangle { return n.img.Bounds() }
func (n crossmodalImagePerfNonSubImage) At(x, y int) color.Color { return n.img.At(x, y) }

// crossmodalImagePerfBrokenSubImage implements SubImage but returns nil or an
// empty/mismatched rectangle to verify cropToPNG falls back cleanly.
type crossmodalImagePerfBrokenSubImage struct {
	image.Image
	mode int
}

func (b crossmodalImagePerfBrokenSubImage) SubImage(image.Rectangle) image.Image {
	switch b.mode {
	case 0:
		return nil
	case 1:
		return &image.NRGBA{}
	default:
		return image.NewNRGBA(image.Rect(0, 0, 1, 1))
	}
}

type crossmodalImagePerfRawChunk struct {
	kind    string
	payload []byte
}

func crossmodalImagePerfLegacyCropToPNG(img image.Image, rect image.Rectangle) ([]byte, error) {
	if img == nil {
		return nil, nil
	}
	b := img.Bounds()
	shifted := rect.Add(b.Min).Intersect(b)
	if shifted.Empty() {
		shifted = b
	}
	dst := image.NewNRGBA(image.Rect(0, 0, shifted.Dx(), shifted.Dy()))
	draw.Draw(dst, dst.Bounds(), img, shifted.Min, draw.Src)
	var buf bytes.Buffer
	if err := png.Encode(&buf, dst); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func crossmodalImagePerfLegacyParsePNGTextChunks(data []byte) map[string]string {
	const sig = "\x89PNG\r\n\x1a\n"
	if len(data) < len(sig) || string(data[:len(sig)]) != sig {
		return nil
	}
	chunks := map[string]string{}
	pos := len(sig)
	for pos+12 <= len(data) && len(chunks) < 16 {
		length := int(binary.BigEndian.Uint32(data[pos : pos+4]))
		kind := string(data[pos+4 : pos+8])
		pos += 8
		if length < 0 || pos+length+4 > len(data) {
			break
		}
		payload := data[pos : pos+length]
		pos += length + 4
		if kind == "tEXt" && length <= 4096 {
			if nul := bytes.IndexByte(payload, 0); nul > 0 && nul < len(payload)-1 {
				k := strings.TrimSpace(string(payload[:nul]))
				v := strings.TrimSpace(string(payload[nul+1:]))
				if k != "" && v != "" && utf8.ValidString(k) && utf8.ValidString(v) && !strings.ContainsRune(v, 0) {
					chunks[k] = v
				}
			}
		}
		if kind == "IEND" {
			break
		}
	}
	if len(chunks) == 0 {
		return nil
	}
	return chunks
}

func crossmodalImagePerfLegacyDecodeImage(data []byte, mediaType string) (decodedImage, error) {
	if len(data) == 0 {
		return decodedImage{}, quivrplugin.TerminalIngestError("invalid_image", "image payload is empty")
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return decodedImage{}, quivrplugin.TerminalIngestError("invalid_image", "cannot decode image header")
	}
	if cfg.Width < 1 || cfg.Height < 1 {
		return decodedImage{}, quivrplugin.TerminalIngestError("invalid_image", "image dimensions must be positive")
	}
	if cfg.Width > maxImageDimension || cfg.Height > maxImageDimension || int64(cfg.Width)*int64(cfg.Height) > maxImagePixels {
		return decodedImage{}, quivrplugin.TerminalIngestError("image_too_large", "image dimensions exceed the decoded pixel limit")
	}
	img, format, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return decodedImage{}, quivrplugin.TerminalIngestError("invalid_image", "cannot decode image bytes")
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w < 1 || h < 1 {
		return decodedImage{}, quivrplugin.TerminalIngestError("invalid_image", "image dimensions must be positive")
	}
	out := decodedImage{
		img:       img,
		width:     w,
		height:    h,
		format:    format,
		mediaType: mediaType,
	}
	if format == "png" {
		out.textChunks = crossmodalImagePerfLegacyParsePNGTextChunks(data)
	}
	return out, nil
}

func crossmodalImagePerfStructuredNRGBA(w, h int, translucent bool) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			a := uint8(255)
			if translucent {
				switch (x + y) % 5 {
				case 0:
					a = 0
				case 1:
					a = 64
				case 2:
					a = 160
				case 3:
					a = 254
				default:
					a = 255
				}
			}
			img.SetNRGBA(x, y, color.NRGBA{
				R: uint8((x*255)/max(1, w) + (y%16)*2),
				G: uint8((y*255)/max(1, h) + (x%8)*3),
				B: uint8(((x ^ y) * 7) & 0xff),
				A: a,
			})
		}
	}
	return img
}

func crossmodalImagePerfStructuredRGBA(w, h int, translucent bool) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			a := uint8(255)
			if translucent {
				a = uint8(((x*3 + y*5) % 256))
			}
			r := uint8((int((x*255)/max(1, w)) * int(a)) / 255)
			g := uint8((int((y*255)/max(1, h)) * int(a)) / 255)
			bl := uint8((int(((x^y)*11)&0xff) * int(a)) / 255)
			img.SetRGBA(x, y, color.RGBA{R: r, G: g, B: bl, A: a})
		}
	}
	return img
}

func crossmodalImagePerfStructuredGray(w, h int) *image.Gray {
	img := image.NewGray(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetGray(x, y, color.Gray{Y: uint8((x*3 + y*5) & 0xff)})
		}
	}
	return img
}

func crossmodalImagePerfStructuredPaletted(w, h, nColors int, translucent bool) *image.Paletted {
	pal := make(color.Palette, nColors)
	for i := range pal {
		a := uint8(255)
		if translucent && i%3 == 0 {
			a = uint8((i * 37) & 0xff)
		}
		pal[i] = color.NRGBA{
			R: uint8((i * 53) & 0xff),
			G: uint8((i * 97) & 0xff),
			B: uint8((i * 149) & 0xff),
			A: a,
		}
	}
	img := image.NewPaletted(image.Rect(0, 0, w, h), pal)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetColorIndex(x, y, uint8((x/4+y/4)%nColors))
		}
	}
	return img
}

func crossmodalImagePerfStructuredYCbCr(w, h int, ratio image.YCbCrSubsampleRatio) *image.YCbCr {
	img := image.NewYCbCr(image.Rect(0, 0, w, h), ratio)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			yi := img.YOffset(x, y)
			ci := img.COffset(x, y)
			img.Y[yi] = uint8((x*255)/max(1, w) + (y % 13))
			img.Cb[ci] = uint8(64 + ((x + y) % 128))
			img.Cr[ci] = uint8(96 + ((x*2 + y) % 128))
		}
	}
	return img
}

func crossmodalImagePerfStructuredCMYK(w, h int) *image.CMYK {
	img := image.NewCMYK(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetCMYK(x, y, color.CMYK{
				C: uint8((x * 5) & 0xff),
				M: uint8((y * 7) & 0xff),
				Y: uint8(((x + y) * 3) & 0xff),
				K: uint8((x ^ y) & 0x7f),
			})
		}
	}
	return img
}

func crossmodalImagePerfStructuredAlpha(w, h int) *image.Alpha {
	img := image.NewAlpha(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetAlpha(x, y, color.Alpha{A: uint8((x*7 + y*11) & 0xff)})
		}
	}
	return img
}

func crossmodalImagePerfAppendChunk(dst []byte, kind string, payload []byte) []byte {
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(payload)))
	dst = append(dst, lenBuf[:]...)
	kindStart := len(dst)
	dst = append(dst, kind[0], kind[1], kind[2], kind[3])
	dst = append(dst, payload...)
	crc := crc32.ChecksumIEEE(dst[kindStart:])
	var crcBuf [4]byte
	binary.BigEndian.PutUint32(crcBuf[:], crc)
	return append(dst, crcBuf[:]...)
}

func crossmodalImagePerfMakeIHDRHeader(w, h uint32, depth, colorType, comp, filt, interlace byte, corruptCRC bool) []byte {
	var body [13]byte
	binary.BigEndian.PutUint32(body[0:4], w)
	binary.BigEndian.PutUint32(body[4:8], h)
	body[8] = depth
	body[9] = colorType
	body[10] = comp
	body[11] = filt
	body[12] = interlace
	out := append([]byte(nil), "\x89PNG\r\n\x1a\n"...)
	out = crossmodalImagePerfAppendChunk(out, "IHDR", body[:])
	if corruptCRC {
		out[len(out)-1] ^= 0xff
	}
	return out
}

func crossmodalImagePerfMakePNGWithChunks(tb testing.TB, img image.Image, extraBeforeIEND []crossmodalImagePerfRawChunk, extraAfterIEND []crossmodalImagePerfRawChunk) []byte {
	tb.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		tb.Fatal(err)
	}
	raw := buf.Bytes()
	if len(extraBeforeIEND) == 0 && len(extraAfterIEND) == 0 {
		return raw
	}
	out := make([]byte, 0, len(raw)+256)
	out = append(out, raw[:len(raw)-12]...)
	for _, c := range extraBeforeIEND {
		out = crossmodalImagePerfAppendChunk(out, c.kind, c.payload)
	}
	out = append(out, raw[len(raw)-12:]...)
	for _, c := range extraAfterIEND {
		out = crossmodalImagePerfAppendChunk(out, c.kind, c.payload)
	}
	return out
}

func crossmodalImagePerfAssertPixelsEqual(t *testing.T, label string, gotPNG, wantPNG []byte) {
	t.Helper()
	gotImg, err := png.Decode(bytes.NewReader(gotPNG))
	if err != nil {
		t.Fatalf("%s: png.Decode(got): %v", label, err)
	}
	wantImg, err := png.Decode(bytes.NewReader(wantPNG))
	if err != nil {
		t.Fatalf("%s: png.Decode(want): %v", label, err)
	}
	gb, wb := gotImg.Bounds(), wantImg.Bounds()
	if gb != wb || gb.Min != (image.Point{}) {
		t.Fatalf("%s: bounds got=%v want=%v", label, gb, wb)
	}
	for y := wb.Min.Y; y < wb.Max.Y; y++ {
		for x := wb.Min.X; x < wb.Max.X; x++ {
			gr, gg, gbl, ga := gotImg.At(x, y).RGBA()
			wr, wg, wbl, wa := wantImg.At(x, y).RGBA()
			if gr != wr || gg != wg || gbl != wbl || ga != wa {
				t.Fatalf("%s: pixel (%d,%d) got RGBA=(%d,%d,%d,%d), want (%d,%d,%d,%d)",
					label, x, y, gr, gg, gbl, ga, wr, wg, wbl, wa)
			}
		}
	}
}

func TestCrossmodalImagePerfCropToPNGPixelParity(t *testing.T) {
	rng := rand.New(rand.NewSource(34897))
	cases := []struct {
		name string
		img  image.Image
	}{
		{"nrgba-opaque", crossmodalImagePerfStructuredNRGBA(64, 48, false)},
		{"nrgba-translucent", crossmodalImagePerfStructuredNRGBA(64, 48, true)},
		{"nrgba-random", randomNRGBA(rng, image.Rect(0, 0, 53, 37))},
		{"rgba-opaque", crossmodalImagePerfStructuredRGBA(64, 48, false)},
		{"rgba-translucent", crossmodalImagePerfStructuredRGBA(64, 48, true)},
		{"rgba-random", randomRGBA(rng, image.Rect(0, 0, 53, 37))},
		{"gray", crossmodalImagePerfStructuredGray(64, 48)},
		{"paletted-2", crossmodalImagePerfStructuredPaletted(48, 36, 2, false)},
		{"paletted-4", crossmodalImagePerfStructuredPaletted(48, 36, 4, true)},
		{"paletted-16", crossmodalImagePerfStructuredPaletted(48, 36, 16, false)},
		{"paletted-256", crossmodalImagePerfStructuredPaletted(48, 36, 256, true)},
		{"ycbcr-444", crossmodalImagePerfStructuredYCbCr(64, 48, image.YCbCrSubsampleRatio444)},
		{"ycbcr-422", crossmodalImagePerfStructuredYCbCr(64, 48, image.YCbCrSubsampleRatio422)},
		{"ycbcr-420", crossmodalImagePerfStructuredYCbCr(64, 48, image.YCbCrSubsampleRatio420)},
		{"ycbcr-440", crossmodalImagePerfStructuredYCbCr(64, 48, image.YCbCrSubsampleRatio440)},
		{"ycbcr-411", crossmodalImagePerfStructuredYCbCr(64, 48, image.YCbCrSubsampleRatio411)},
		{"ycbcr-410", crossmodalImagePerfStructuredYCbCr(64, 48, image.YCbCrSubsampleRatio410)},
		{"cmyk", crossmodalImagePerfStructuredCMYK(48, 36)},
		{"alpha", crossmodalImagePerfStructuredAlpha(48, 36)},
		// Non-zero origin SubImages.
		{"nrgba-sub", crossmodalImagePerfStructuredNRGBA(90, 70, true).SubImage(image.Rect(11, 9, 77, 63))},
		{"rgba-sub", crossmodalImagePerfStructuredRGBA(90, 70, true).SubImage(image.Rect(11, 9, 77, 63))},
		{"gray-sub", crossmodalImagePerfStructuredGray(90, 70).SubImage(image.Rect(11, 9, 77, 63))},
		{"paletted-sub", crossmodalImagePerfStructuredPaletted(90, 70, 64, true).SubImage(image.Rect(11, 9, 77, 63))},
		{"ycbcr-sub", crossmodalImagePerfStructuredYCbCr(90, 70, image.YCbCrSubsampleRatio420).SubImage(image.Rect(11, 9, 77, 63))},
		// Non-SubImage and broken SubImage fallbacks.
		{"non-subimage-nrgba", crossmodalImagePerfNonSubImage{img: crossmodalImagePerfStructuredNRGBA(64, 48, true)}},
		{"non-subimage-sub-origin", crossmodalImagePerfNonSubImage{img: crossmodalImagePerfStructuredRGBA(90, 70, false).SubImage(image.Rect(7, 5, 67, 55))}},
		{"broken-subimage-nil", crossmodalImagePerfBrokenSubImage{Image: crossmodalImagePerfStructuredNRGBA(40, 30, false), mode: 0}},
		{"broken-subimage-empty", crossmodalImagePerfBrokenSubImage{Image: crossmodalImagePerfStructuredNRGBA(40, 30, false), mode: 1}},
		{"broken-subimage-wrong-size", crossmodalImagePerfBrokenSubImage{Image: crossmodalImagePerfStructuredNRGBA(40, 30, false), mode: 2}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := tc.img.Bounds()
			w, h := b.Dx(), b.Dy()
			rects := []image.Rectangle{
				image.Rect(0, 0, w, h),             // full bounds
				image.Rect(0, 0, w/2, h/2),         // top-left quadrant
				image.Rect(w/4, h/3, (3*w)/4, h),   // interior + right/bottom
				image.Rect(w/2, h/2, w+20, h+20),   // partially out of bounds (clipped)
				image.Rect(w+10, h+10, w+20, h+20), // completely out of bounds -> full fallback
				image.Rect(5, 5, 5, 5),             // empty -> full fallback
				image.Rect(w-1, h-1, w, h),         // 1x1 pixel crop
			}
			for _, r := range rects {
				got, err := cropToPNG(tc.img, r)
				if err != nil {
					t.Fatalf("cropToPNG(%v): %v", r, err)
				}
				want, err := crossmodalImagePerfLegacyCropToPNG(tc.img, r)
				if err != nil {
					t.Fatalf("legacy cropToPNG(%v): %v", r, err)
				}
				crossmodalImagePerfAssertPixelsEqual(t, tc.name+" "+r.String(), got, want)
			}
		})
	}
}

func TestCrossmodalImagePerfCropToPNGEdgeCasesAndConcurrency(t *testing.T) {
	if out, err := cropToPNG(nil, image.Rect(0, 0, 10, 10)); out != nil || err != nil {
		t.Fatalf("nil image: got (%v, %v), want (nil, nil)", out, err)
	}
	if _, err := cropToPNG(image.NewNRGBA(image.Rectangle{}), image.Rect(0, 0, 10, 10)); err == nil {
		t.Fatal("empty image: expected error, got nil")
	}

	// Verify returned slices never alias pooled buffers across calls.
	imgA := crossmodalImagePerfStructuredNRGBA(64, 64, false)
	imgB := crossmodalImagePerfStructuredNRGBA(64, 64, true)
	outA1, err := cropToPNG(imgA, image.Rect(0, 0, 32, 32))
	if err != nil {
		t.Fatal(err)
	}
	snapA1 := bytes.Clone(outA1)
	for i := range outA1 {
		outA1[i] ^= 0xff // clobber caller-owned slice
	}
	outB, err := cropToPNG(imgB, image.Rect(16, 16, 48, 48))
	if err != nil {
		t.Fatal(err)
	}
	outA2, err := cropToPNG(imgA, image.Rect(0, 0, 32, 32))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(outA2, snapA1) {
		t.Fatal("mutating a previous cropToPNG result affected subsequent output")
	}
	wantB, err := crossmodalImagePerfLegacyCropToPNG(imgB, image.Rect(16, 16, 48, 48))
	if err != nil {
		t.Fatal(err)
	}
	crossmodalImagePerfAssertPixelsEqual(t, "post-clobber-B", outB, wantB)

	// Verify oversized crop (> maxPooledPNGBufCap) produces valid exact pixels
	// without corrupting subsequent pooled crops.
	rng := rand.New(rand.NewSource(99))
	largeImg := randomNRGBA(rng, image.Rect(0, 0, 700, 600)) // ~1.68MB incompressible PNG > 1MiB cap
	largeGot, err := cropToPNG(largeImg, image.Rect(0, 0, 700, 600))
	if err != nil {
		t.Fatal(err)
	}
	if len(largeGot) <= maxPooledPNGBufCap {
		t.Fatalf("expected incompressible test PNG > %d bytes, got %d", maxPooledPNGBufCap, len(largeGot))
	}
	largeWant, err := crossmodalImagePerfLegacyCropToPNG(largeImg, image.Rect(0, 0, 700, 600))
	if err != nil {
		t.Fatal(err)
	}
	crossmodalImagePerfAssertPixelsEqual(t, "oversized-crop", largeGot, largeWant)

	// Concurrent stress test under -race across mixed image types and rects.
	imgs := []image.Image{
		crossmodalImagePerfStructuredNRGBA(128, 96, true),
		crossmodalImagePerfStructuredRGBA(128, 96, true),
		crossmodalImagePerfStructuredGray(128, 96),
		crossmodalImagePerfStructuredPaletted(128, 96, 32, true),
		crossmodalImagePerfStructuredYCbCr(128, 96, image.YCbCrSubsampleRatio420),
		crossmodalImagePerfNonSubImage{img: crossmodalImagePerfStructuredNRGBA(128, 96, false)},
	}
	rect := image.Rect(17, 13, 111, 83)
	wants := make([][]byte, len(imgs))
	for i, img := range imgs {
		w, err := crossmodalImagePerfLegacyCropToPNG(img, rect)
		if err != nil {
			t.Fatal(err)
		}
		wants[i] = w
	}
	var wg sync.WaitGroup
	errCh := make(chan string, 64)
	for g := range 12 {
		wg.Go(func() {
			for iter := range 10 {
				idx := (g + iter) % len(imgs)
				got, err := cropToPNG(imgs[idx], rect)
				if err != nil {
					errCh <- err.Error()
					return
				}
				gotDec, err := png.Decode(bytes.NewReader(got))
				if err != nil {
					errCh <- err.Error()
					return
				}
				wantDec, _ := png.Decode(bytes.NewReader(wants[idx]))
				if gotDec.Bounds() != wantDec.Bounds() {
					errCh <- "bounds mismatch"
					return
				}
				// Spot-check corners and center.
				for _, pt := range []image.Point{{0, 0}, {40, 30}, {gotDec.Bounds().Max.X - 1, gotDec.Bounds().Max.Y - 1}} {
					r1, g1, b1, a1 := gotDec.At(pt.X, pt.Y).RGBA()
					r2, g2, b2, a2 := wantDec.At(pt.X, pt.Y).RGBA()
					if r1 != r2 || g1 != g2 || b1 != b2 || a1 != a2 {
						errCh <- "pixel mismatch"
						return
					}
				}
			}
		})
	}
	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Fatalf("concurrent cropToPNG error: %s", msg)
	}
}

func TestCrossmodalImagePerfParsePNGTextChunksParityAndBounds(t *testing.T) {
	baseImg := crossmodalImagePerfStructuredNRGBA(16, 16, false)
	validPNG := crossmodalImagePerfMakePNGWithChunks(t, baseImg, []crossmodalImagePerfRawChunk{
		{kind: "tEXt", payload: []byte("  Title \x00  Coastal Beacon  ")},
		{kind: "tEXt", payload: []byte("Description\x00red\tmarker")},
		{kind: "tEXt", payload: []byte("Title\x00Updated Beacon")}, // overwrite existing key
		{kind: "tEXt", payload: []byte("NoNulSeparator")},
		{kind: "tEXt", payload: []byte("\x00empty-key")},
		{kind: "tEXt", payload: []byte("empty-val\x00")},
		{kind: "tEXt", payload: []byte("   \x00whitespace-key")},
		{kind: "tEXt", payload: []byte("whitespace-val\x00   \t\n")},
		{kind: "tEXt", payload: []byte("bad-utf8-key\xff\x00val")},
		{kind: "tEXt", payload: []byte("bad-utf8-val\x00val\xfe")},
		{kind: "tEXt", payload: []byte("embedded-nul\x00abc\x00def")},
		{kind: "tEXt", payload: append([]byte("exact4096\x00"), bytes.Repeat([]byte("a"), 4096-len("exact4096\x00"))...)},
		{kind: "tEXt", payload: append([]byte("over4096\x00"), bytes.Repeat([]byte("b"), 4097-len("over4096\x00"))...)},
	}, []crossmodalImagePerfRawChunk{
		{kind: "tEXt", payload: []byte("AfterIEND\x00must-be-ignored")},
	})

	// 20 valid tEXt chunks -> capped at 16.
	manyChunks := make([]crossmodalImagePerfRawChunk, 20)
	for i := range manyChunks {
		manyChunks[i] = crossmodalImagePerfRawChunk{
			kind:    "tEXt",
			payload: []byte("k" + string(rune('a'+i)) + "\x00val"),
		}
	}
	cappedPNG := crossmodalImagePerfMakePNGWithChunks(t, baseImg, manyChunks, nil)
	plainPNG := crossmodalImagePerfMakePNGWithChunks(t, baseImg, nil, nil)

	// Bounds edge cases: overflow lengths, truncated headers/payloads/CRCs.
	sig := []byte("\x89PNG\r\n\x1a\n")
	makeRaw := func(length uint32, kind string, tail []byte) []byte {
		b := append([]byte(nil), sig...)
		var hdr [8]byte
		binary.BigEndian.PutUint32(hdr[0:4], length)
		copy(hdr[4:8], kind)
		b = append(b, hdr[:]...)
		return append(b, tail...)
	}
	exactText := crossmodalImagePerfAppendChunk(append([]byte(nil), sig...), "tEXt", []byte("Key\x00Val"))

	inputs := []struct {
		name string
		data []byte
	}{
		{"nil", nil},
		{"empty", []byte{}},
		{"short-7", []byte("\x89PNG\r\n\x1a")},
		{"sig-only", sig},
		{"sig-plus-11", append(append([]byte(nil), sig...), make([]byte, 11)...)},
		{"non-png", []byte("not-a-png-payload-at-all")},
		{"plain-png", plainPNG},
		{"valid-mixed-text", validPNG},
		{"capped-20-text", cappedPNG},
		{"exact-boundary", exactText},
		{"missing-1-crc-byte", exactText[:len(exactText)-1]},
		{"missing-all-crc", exactText[:len(exactText)-4]},
		{"overflow-uint32-max", makeRaw(0xffffffff, "tEXt", []byte("k\x00v1234"))},
		{"overflow-int32-sign", makeRaw(0x80000000, "tEXt", []byte("k\x00v1234"))},
		{"overflow-int32-max", makeRaw(0x7fffffff, "tEXt", []byte("k\x00v1234"))},
		{"truncated-payload", makeRaw(100, "tEXt", []byte("k\x00short"))},
	}

	for _, tc := range inputs {
		t.Run(tc.name, func(t *testing.T) {
			got := parsePNGTextChunks(tc.data)
			want := crossmodalImagePerfLegacyParsePNGTextChunks(tc.data)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("parsePNGTextChunks mismatch:\ngot  = %#v\nwant = %#v", got, want)
			}
		})
	}

	// Deterministic zero-alloc assertions for scan paths with no valid tEXt chunks.
	invalidOnlyPNG := crossmodalImagePerfMakePNGWithChunks(t, baseImg, []crossmodalImagePerfRawChunk{
		{kind: "tEXt", payload: []byte("   \x00blank-key")},
		{kind: "tEXt", payload: []byte("bad\x00with\x00nul")},
		{kind: "tEXt", payload: []byte("bad-utf8\xff\x00value")},
	}, nil)
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"plain-png", plainPNG},
		{"invalid-text-only", invalidOnlyPNG},
		{"non-png", []byte("not-a-png")},
	} {
		allocs := testing.AllocsPerRun(100, func() {
			if m := parsePNGTextChunks(tc.data); m != nil {
				t.Fatalf("%s: expected nil map, got %v", tc.name, m)
			}
		})
		if allocs != 0 {
			t.Fatalf("parsePNGTextChunks(%s) allocated %.1f times/op, want 0", tc.name, allocs)
		}
	}
}

func TestCrossmodalImagePerfDecodeImagePNGHeaderParity(t *testing.T) {
	// Valid PNGs across multiple color models.
	pngNRGBA := crossmodalImagePerfMakePNGWithChunks(t, crossmodalImagePerfStructuredNRGBA(24, 18, true), []crossmodalImagePerfRawChunk{
		{kind: "tEXt", payload: []byte("Title\x00sample")},
	}, nil)
	pngGray := crossmodalImagePerfMakePNGWithChunks(t, crossmodalImagePerfStructuredGray(20, 14), nil, nil)
	pngPal := crossmodalImagePerfMakePNGWithChunks(t, crossmodalImagePerfStructuredPaletted(20, 14, 16, true), nil, nil)

	// Valid JPEG and GIF (must fall back cleanly to image.DecodeConfig/Decode).
	var jpgBuf bytes.Buffer
	if err := jpeg.Encode(&jpgBuf, crossmodalImagePerfStructuredRGBA(24, 18, false), nil); err != nil {
		t.Fatal(err)
	}
	var gifBuf bytes.Buffer
	if err := gif.Encode(&gifBuf, crossmodalImagePerfStructuredPaletted(24, 18, 16, false), nil); err != nil {
		t.Fatal(err)
	}

	validCases := []struct {
		name      string
		mediaType string
		data      []byte
	}{
		{"png-nrgba", "image/png", pngNRGBA},
		{"png-gray", "image/png", pngGray},
		{"png-paletted", "image/png", pngPal},
		{"jpeg", "image/jpeg", jpgBuf.Bytes()},
		{"gif", "image/gif", gifBuf.Bytes()},
	}
	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decodeImage(tc.data, tc.mediaType)
			if err != nil {
				t.Fatalf("decodeImage: %v", err)
			}
			want, err := crossmodalImagePerfLegacyDecodeImage(tc.data, tc.mediaType)
			if err != nil {
				t.Fatalf("legacy decodeImage: %v", err)
			}
			if got.width != want.width || got.height != want.height || got.format != want.format || got.mediaType != want.mediaType {
				t.Fatalf("metadata mismatch: got=(%d,%d,%s,%s) want=(%d,%d,%s,%s)",
					got.width, got.height, got.format, got.mediaType,
					want.width, want.height, want.format, want.mediaType)
			}
			if !reflect.DeepEqual(got.textChunks, want.textChunks) {
				t.Fatalf("textChunks mismatch: got=%v want=%v", got.textChunks, want.textChunks)
			}
		})
	}

	// Oversized and malformed PNG header cases.
	errorCases := []struct {
		name     string
		data     []byte
		wantCode string
	}{
		{"bomb-20000x20000", crossmodalImagePerfMakeIHDRHeader(20000, 20000, 8, 2, 0, 0, 0, false), "image_too_large"},
		{"bomb-width-over-max", crossmodalImagePerfMakeIHDRHeader(maxImageDimension+1, 10, 8, 6, 0, 0, 0, false), "image_too_large"},
		{"bomb-pixels-over-max", crossmodalImagePerfMakeIHDRHeader(8001, 8001, 8, 6, 0, 0, 0, false), "image_too_large"},
		{"bad-crc", crossmodalImagePerfMakeIHDRHeader(100, 100, 8, 2, 0, 0, 0, true), "invalid_image"},
		{"zero-width", crossmodalImagePerfMakeIHDRHeader(0, 100, 8, 2, 0, 0, 0, false), "invalid_image"},
		{"zero-height", crossmodalImagePerfMakeIHDRHeader(100, 0, 8, 2, 0, 0, 0, false), "invalid_image"},
		{"sign-bit-width", crossmodalImagePerfMakeIHDRHeader(0x80000000, 10, 8, 2, 0, 0, 0, false), "invalid_image"},
		{"bad-depth-colortype", crossmodalImagePerfMakeIHDRHeader(100, 100, 1, 2, 0, 0, 0, false), "invalid_image"},
		{"bad-compression", crossmodalImagePerfMakeIHDRHeader(100, 100, 8, 2, 1, 0, 0, false), "invalid_image"},
		{"bad-filter", crossmodalImagePerfMakeIHDRHeader(100, 100, 8, 2, 0, 1, 0, false), "invalid_image"},
		{"bad-interlace", crossmodalImagePerfMakeIHDRHeader(100, 100, 8, 2, 0, 0, 2, false), "invalid_image"},
		{"truncated-ihdr", crossmodalImagePerfMakeIHDRHeader(100, 100, 8, 2, 0, 0, 0, false)[:20], "invalid_image"},
		{"valid-ihdr-missing-idat", crossmodalImagePerfMakeIHDRHeader(100, 100, 8, 2, 0, 0, 0, false), "invalid_image"},
	}
	for _, tc := range errorCases {
		t.Run(tc.name, func(t *testing.T) {
			_, gotErr := decodeImage(tc.data, "image/png")
			_, wantErr := crossmodalImagePerfLegacyDecodeImage(tc.data, "image/png")
			if gotErr == nil || !strings.Contains(gotErr.Error(), tc.wantCode) {
				t.Fatalf("decodeImage err = %v, want substring %q", gotErr, tc.wantCode)
			}
			if wantErr == nil || !strings.Contains(wantErr.Error(), tc.wantCode) {
				t.Fatalf("legacy decodeImage err = %v, want substring %q", wantErr, tc.wantCode)
			}
		})
	}

	// parsePNGDimensions must be zero-alloc.
	bombHdr := crossmodalImagePerfMakeIHDRHeader(20000, 20000, 8, 2, 0, 0, 0, false)
	for _, tc := range []struct {
		name string
		data []byte
		ok   bool
	}{
		{"valid-png", pngNRGBA, true},
		{"bomb-header", bombHdr, true},
		{"jpeg", jpgBuf.Bytes(), false},
	} {
		allocs := testing.AllocsPerRun(100, func() {
			_, _, ok := parsePNGDimensions(tc.data)
			if ok != tc.ok {
				t.Fatalf("parsePNGDimensions(%s) ok=%v, want %v", tc.name, ok, tc.ok)
			}
		})
		if allocs != 0 {
			t.Fatalf("parsePNGDimensions(%s) allocated %.1f times/op, want 0", tc.name, allocs)
		}
	}
}

func BenchmarkCrossmodalImagePerfCropToPNG(b *testing.B) {
	cases := []struct {
		name string
		img  image.Image
		rect image.Rectangle
	}{
		{"nrgba-512x512-crop256", crossmodalImagePerfStructuredNRGBA(512, 512, true), image.Rect(128, 128, 384, 384)},
		{"nrgba-1024x768-crop512", crossmodalImagePerfStructuredNRGBA(1024, 768, false), image.Rect(256, 128, 768, 640)},
		{"rgba-1024x768-crop512", crossmodalImagePerfStructuredRGBA(1024, 768, false), image.Rect(256, 128, 768, 640)},
		{"gray-1024x768-crop512", crossmodalImagePerfStructuredGray(1024, 768), image.Rect(256, 128, 768, 640)},
		{"paletted-1024x768-crop512", crossmodalImagePerfStructuredPaletted(1024, 768, 128, false), image.Rect(256, 128, 768, 640)},
		{"ycbcr420-1024x768-crop512", crossmodalImagePerfStructuredYCbCr(1024, 768, image.YCbCrSubsampleRatio420), image.Rect(256, 128, 768, 640)},
		{"non-subimage-512x512-crop256", crossmodalImagePerfNonSubImage{img: crossmodalImagePerfStructuredNRGBA(512, 512, false)}, image.Rect(128, 128, 384, 384)},
	}
	for _, tc := range cases {
		b.Run(tc.name+"/legacy", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				out, err := crossmodalImagePerfLegacyCropToPNG(tc.img, tc.rect)
				if err != nil || len(out) == 0 {
					b.Fatal(err)
				}
			}
		})
		b.Run(tc.name+"/optimized", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				out, err := cropToPNG(tc.img, tc.rect)
				if err != nil || len(out) == 0 {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkCrossmodalImagePerfParsePNGTextChunks(b *testing.B) {
	largeImg := crossmodalImagePerfStructuredNRGBA(512, 512, false)
	plainPNG := crossmodalImagePerfMakePNGWithChunks(b, largeImg, nil, nil)
	invalidTextPNG := crossmodalImagePerfMakePNGWithChunks(b, largeImg, []crossmodalImagePerfRawChunk{
		{kind: "tEXt", payload: []byte("   \x00blank")},
		{kind: "tEXt", payload: []byte("embedded\x00a\x00b")},
	}, nil)
	withTextPNG := crossmodalImagePerfMakePNGWithChunks(b, largeImg, []crossmodalImagePerfRawChunk{
		{kind: "tEXt", payload: []byte("Title\x00Coastal Signal Beacon")},
		{kind: "tEXt", payload: []byte("Description\x00High contrast coastal horizon marker")},
		{kind: "tEXt", payload: []byte("Keywords\x00beacon,coast,horizon,marker")},
	}, nil)

	cases := []struct {
		name string
		data []byte
	}{
		{"no-text-chunks", plainPNG},
		{"invalid-text-chunks", invalidTextPNG},
		{"with-text-chunks", withTextPNG},
	}
	for _, tc := range cases {
		b.Run(tc.name+"/legacy", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = crossmodalImagePerfLegacyParsePNGTextChunks(tc.data)
			}
		})
		b.Run(tc.name+"/optimized", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = parsePNGTextChunks(tc.data)
			}
		})
	}
}

func BenchmarkCrossmodalImagePerfPNGHeaderCheck(b *testing.B) {
	validPNG := crossmodalImagePerfMakePNGWithChunks(b, crossmodalImagePerfStructuredNRGBA(256, 256, false), nil, nil)
	bombHdr := crossmodalImagePerfMakeIHDRHeader(20000, 20000, 8, 2, 0, 0, 0, false)

	cases := []struct {
		name string
		data []byte
	}{
		{"valid-png", validPNG},
		{"bomb-header", bombHdr},
	}
	for _, tc := range cases {
		b.Run(tc.name+"/legacy", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				cfg, _, err := image.DecodeConfig(bytes.NewReader(tc.data))
				if err != nil || cfg.Width == 0 {
					b.Fatal(err)
				}
			}
		})
		b.Run(tc.name+"/optimized", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				w, _, ok := parsePNGDimensions(tc.data)
				if !ok || w == 0 {
					b.Fatal("expected valid PNG header")
				}
			}
		})
	}
}

func BenchmarkCrossmodalImagePerfDecodeImage(b *testing.B) {
	smallPNG := crossmodalImagePerfMakePNGWithChunks(b, crossmodalImagePerfStructuredNRGBA(64, 64, false), nil, nil)
	bombHdr := crossmodalImagePerfMakeIHDRHeader(20000, 20000, 8, 2, 0, 0, 0, false)

	b.Run("png-64x64/legacy", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := crossmodalImagePerfLegacyDecodeImage(smallPNG, "image/png"); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("png-64x64/optimized", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := decodeImage(smallPNG, "image/png"); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("bomb-reject/legacy", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := crossmodalImagePerfLegacyDecodeImage(bombHdr, "image/png"); err == nil {
				b.Fatal("expected bomb rejection")
			}
		}
	})
	b.Run("bomb-reject/optimized", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := decodeImage(bombHdr, "image/png"); err == nil {
				b.Fatal("expected bomb rejection")
			}
		}
	})
}
