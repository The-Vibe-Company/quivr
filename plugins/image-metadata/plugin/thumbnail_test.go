package plugin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"testing"

	xdraw "golang.org/x/image/draw"
)

var (
	red   = color.NRGBA{R: 230, G: 20, B: 20, A: 255}
	blue  = color.NRGBA{R: 20, G: 20, B: 230, A: 255}
	white = color.NRGBA{R: 255, G: 255, B: 255, A: 255}
)

func decodeThumbnail(t *testing.T, th thumbnail) image.Image {
	t.Helper()
	img, err := jpeg.Decode(bytes.NewReader(th.data))
	if err != nil {
		t.Fatalf("thumbnail is not a JPEG: %v", err)
	}
	if b := img.Bounds(); b.Dx() != th.width || b.Dy() != th.height {
		t.Fatalf("thumbnail declares %dx%d, decodes as %v", th.width, th.height, b)
	}
	return img
}

func near(c color.Color, want color.NRGBA) bool {
	r, g, b, _ := c.RGBA()
	d := func(a uint32, w uint8) bool { v := int(a>>8) - int(w); return v > -40 && v < 40 }
	return d(r, want.R) && d(g, want.G) && d(b, want.B)
}

// Every EXIF orientation renders upright: the stored top-left red block ends
// in the visual corner the orientation names, and 5-8 swap the edges.
func TestThumbnailOrientation(t *testing.T) {
	// 64x32 stored image, red in its top-left 16x16 block, blue elsewhere.
	stored := fillImage(64, 32, func(x, y int) color.NRGBA {
		if x < 16 && y < 16 {
			return red
		}
		return blue
	})
	for _, tc := range []struct {
		orientation int
		w, h        int
		corner      image.Point // visual position of the stored top-left pixel
	}{
		{1, 64, 32, image.Pt(0, 0)},
		{2, 64, 32, image.Pt(63, 0)},
		{3, 64, 32, image.Pt(63, 31)},
		{4, 64, 32, image.Pt(0, 31)},
		{5, 32, 64, image.Pt(0, 0)},
		{6, 32, 64, image.Pt(31, 0)},
		{7, 32, 64, image.Pt(31, 63)},
		{8, 32, 64, image.Pt(0, 63)},
	} {
		th, err := renderThumbnail(stored, tc.orientation, 512, 256<<10)
		if err != nil {
			t.Fatalf("orientation %d: %v", tc.orientation, err)
		}
		img := decodeThumbnail(t, th)
		if th.width != tc.w || th.height != tc.h {
			t.Fatalf("orientation %d: %dx%d, want %dx%d", tc.orientation, th.width, th.height, tc.w, tc.h)
		}
		// Sample 4 px inside the corner, away from JPEG block edges.
		inset := func(v, size int) int {
			if v == 0 {
				return 4
			}
			return size - 5
		}
		at := image.Pt(inset(tc.corner.X, tc.w), inset(tc.corner.Y, tc.h))
		opposite := image.Pt(tc.w-1-at.X, tc.h-1-at.Y)
		if !near(img.At(at.X, at.Y), red) || !near(img.At(opposite.X, opposite.Y), blue) {
			t.Fatalf("orientation %d: red block not at %v (got %v there, %v opposite)", tc.orientation, at, img.At(at.X, at.Y), img.At(opposite.X, opposite.Y))
		}
	}
}

// A thumbnail stays within its edge and byte caps, never upscales, and
// flattens transparency onto white.
func TestThumbnailBounds(t *testing.T) {
	transparent := fillImage(20, 10, solid(color.NRGBA{}))
	for _, tc := range []struct {
		name           string
		img            image.Image
		edge, maxBytes int
		wantW, wantH   int
		check          func(*testing.T, image.Image)
	}{
		{name: "landscape is downscaled to the edge", img: fillImage(600, 450, noise), edge: 512, maxBytes: 512 << 10, wantW: 512, wantH: 384},
		{name: "portrait long edge", img: fillImage(300, 900, gray), edge: 512, maxBytes: 256 << 10, wantW: 171, wantH: 512},
		{name: "small image is not upscaled", img: fillImage(30, 20, gray), edge: 512, maxBytes: 256 << 10, wantW: 30, wantH: 20},
		{name: "transparent pixels become white", img: transparent, edge: 512, maxBytes: 256 << 10, wantW: 20, wantH: 10,
			check: func(t *testing.T, img image.Image) {
				if !near(img.At(10, 5), white) {
					t.Fatalf("transparent pixel rendered as %v", img.At(10, 5))
				}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			th, err := renderThumbnail(tc.img, 1, tc.edge, tc.maxBytes)
			if err != nil {
				t.Fatal(err)
			}
			img := decodeThumbnail(t, th)
			if th.width != tc.wantW || th.height != tc.wantH || len(th.data) > tc.maxBytes {
				t.Fatalf("got %dx%d in %d bytes, want %dx%d within %d bytes", th.width, th.height, len(th.data), tc.wantW, tc.wantH, tc.maxBytes)
			}
			if tc.check != nil {
				tc.check(t, img)
			}
		})
	}
	// The byte cap wins over the edge: quality, then the edge, is lowered.
	th, err := renderThumbnail(fillImage(400, 400, noise), 1, 512, 16<<10)
	if err != nil {
		t.Fatal(err)
	}
	decodeThumbnail(t, th)
	if len(th.data) > 16<<10 || th.width >= 400 || th.width != th.height {
		t.Fatalf("got %dx%d in %d bytes, want a smaller square within 16 KiB", th.width, th.height, len(th.data))
	}
}

// photoLike is a deterministic decoded camera JPEG: 4:2:0 YCbCr with smooth
// sky and ground gradients, hard-edged objects and fine sensor-like grain.
func photoLike(w, h int) *image.YCbCr {
	img := image.NewYCbCr(image.Rect(0, 0, w, h), image.YCbCrSubsampleRatio420)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			fx, fy := float64(x)/float64(w), float64(y)/float64(h)
			v := 60 + 150*fy
			if fy > 0.6 {
				v = 90 - 40*(fy-0.6) + 25*fx
			}
			// Objects with hard edges: a sun disc, a building and a mast.
			if dx, dy := fx-0.75, fy-0.2; dx*dx+dy*dy*2.25 < 0.004 {
				v = 235
			}
			if fx > 0.15 && fx < 0.35 && fy > 0.35 && fy < 0.62 {
				v = 40 + 30*float64((x/12+y/18)%2)
			}
			if fx > 0.55 && fx < 0.555 && fy > 0.1 && fy < 0.62 {
				v = 20
			}
			g := noise(x, y)
			v += float64(g.R%9) - 4
			img.Y[img.YOffset(x, y)] = uint8(min(255, max(0, v)))
		}
	}
	for y := 0; y < (h+1)/2; y++ {
		for x := 0; x < (w+1)/2; x++ {
			i := y*img.CStride + x
			img.Cb[i] = uint8(150 - 40*y*2/h)
			img.Cr[i] = uint8(110 + 30*x*2/w)
		}
	}
	return img
}

// psnr is the peak signal-to-noise ratio of b against a, over RGB, in dB.
func psnr(a, b *image.RGBA) float64 {
	var sum float64
	for i := 0; i < len(a.Pix); i += 4 {
		for c := 0; c < 3; c++ {
			d := float64(a.Pix[i+c]) - float64(b.Pix[i+c])
			sum += d * d
		}
	}
	mse := sum / float64(len(a.Pix)/4*3)
	if mse == 0 {
		return math.Inf(1)
	}
	return 10 * math.Log10(255*255/mse)
}

// The thumbnail cascaded from the preview is visually the one resampled from
// the full image, and keeps the size fitted from the full image's bounds.
func TestCascadedThumbnailMatchesDirectDownscale(t *testing.T) {
	img := photoLike(2000, 1500)
	b := img.Bounds()
	tw, th := fit(b.Dx(), b.Dy(), defaultThumbnailMaxEdge)
	direct := image.NewRGBA(image.Rect(0, 0, tw, th))
	xdraw.CatmullRom.Scale(direct, direct.Bounds(), img, b, xdraw.Src, nil)
	pw, ph := fit(b.Dx(), b.Dy(), previewMaxEdge)
	cascaded := flatten(flatten(img, pw, ph), tw, th)
	quality := psnr(direct, cascaded)
	t.Logf("cascaded thumbnail: %.2f dB", quality)
	if quality < 38 {
		t.Fatalf("cascaded thumbnail PSNR %.1f dB, want at least 38 dB", quality)
	}
	// 1100x815 fits a 1024x759 preview, whose own fit is 512x380: the
	// thumbnail follows the full image, 512x379.
	small := photoLike(1100, 815)
	cfg, _ := decodeConfig(nil)
	r, err := renderRenditions(t.Context(), small, 1, cfg)
	if err != nil || r.thumbnailErr != nil || r.previewErr != nil || !r.hasPreview {
		t.Fatalf("renditions: %v, %v, %v, preview %t", err, r.thumbnailErr, r.previewErr, r.hasPreview)
	}
	if r.thumbnail.width != 512 || r.thumbnail.height != 379 || r.preview.width != 1024 || r.preview.height != 759 {
		t.Fatalf("thumbnail %dx%d and preview %dx%d, want 512x379 and 1024x759", r.thumbnail.width, r.thumbnail.height, r.preview.width, r.preview.height)
	}
	// Opaque images skip the white canvas; compositing over it is the same.
	over := image.NewRGBA(image.Rect(0, 0, 512, 379))
	xdraw.Draw(over, over.Bounds(), image.NewUniform(color.White), image.Point{}, xdraw.Src)
	xdraw.CatmullRom.Scale(over, over.Bounds(), small, small.Bounds(), xdraw.Over, nil)
	if got := psnr(over, flatten(small, 512, 379)); got < 60 {
		t.Fatalf("drawing an opaque image directly differs from compositing it: PSNR %.1f dB", got)
	}
	// A transparent source must keep the original scaling path for both
	// renditions, even though the preview is opaque after compositing.
	transparent := fillImage(529, 521, func(x, y int) color.NRGBA {
		c := noise(x, y)
		c.A = uint8(x + y)
		return c
	})
	cfg.ThumbnailMaxEdge = 128
	r, err = renderRenditions(t.Context(), transparent, 6, cfg)
	if err != nil || r.thumbnailErr != nil || r.previewErr != nil || !r.hasPreview {
		t.Fatalf("transparent renditions: %v, %v, %v, preview %t", err, r.thumbnailErr, r.previewErr, r.hasPreview)
	}
	box := transparent.Bounds()
	preview := image.NewRGBA(box)
	xdraw.Draw(preview, box, image.NewUniform(color.White), image.Point{}, xdraw.Src)
	xdraw.Draw(preview, box, transparent, box.Min, xdraw.Over)
	tw, th = fit(box.Dx(), box.Dy(), cfg.ThumbnailMaxEdge)
	thumb := image.NewRGBA(image.Rect(0, 0, tw, th))
	xdraw.CatmullRom.Scale(thumb, thumb.Bounds(), preview, box, xdraw.Src, nil)
	wantThumb, _ := encodeRendition(thumb, 6, cfg.ThumbnailMaxBytes)
	wantPreview, _ := encodeRendition(preview, 6, previewMaxBytes)
	if !bytes.Equal(r.thumbnail.data, wantThumb.data) || !bytes.Equal(r.preview.data, wantPreview.data) {
		t.Fatal("transparent source changed thumbnail or preview JPEG bytes")
	}
}

// Concurrent encoding produces the same bytes as serial encoding, and
// cancellation keeps the completed thumbnail while dropping the preview.
func TestRenditionEncodingResults(t *testing.T) {
	img := photoLike(519, 349)
	cfg, _ := decodeConfig(nil)
	cfg.ThumbnailMaxEdge = 128
	pw, ph := fit(img.Bounds().Dx(), img.Bounds().Dy(), previewMaxEdge)
	tw, th := fit(img.Bounds().Dx(), img.Bounds().Dy(), cfg.ThumbnailMaxEdge)
	preview := flatten(img, pw, ph)
	thumb := flatten(preview, tw, th)
	for orientation := 1; orientation <= 8; orientation++ {
		wantThumb, err := encodeRendition(thumb, orientation, cfg.ThumbnailMaxBytes)
		if err != nil {
			t.Fatal(err)
		}
		wantPreview, err := encodeRendition(preview, orientation, previewMaxBytes)
		if err != nil {
			t.Fatal(err)
		}
		got, err := renderRenditions(t.Context(), img, orientation, cfg)
		if err != nil || got.thumbnailErr != nil || got.previewErr != nil ||
			!bytes.Equal(got.thumbnail.data, wantThumb.data) || !bytes.Equal(got.preview.data, wantPreview.data) {
			t.Fatalf("orientation %d: parallel and serial encodings differ (errors: %v, %v, %v)",
				orientation, err, got.thumbnailErr, got.previewErr)
		}
	}
	cfg.ThumbnailMaxBytes = 1
	got, err := renderRenditions(t.Context(), img, 6, cfg)
	if err != nil || got.thumbnailErr == nil || got.previewErr != nil || len(got.preview.data) == 0 {
		t.Fatalf("thumbnail failure must preserve preview: %v, %v, %v", err, got.thumbnailErr, got.previewErr)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	got, err = renderRenditions(ctx, img, 6, cfg)
	if !errors.Is(err, context.Canceled) || got.thumbnailErr == nil || got.previewErr != nil || len(got.preview.data) != 0 {
		t.Fatalf("cancellation must preserve thumbnail error and suppress preview: %v, %v, %v",
			err, got.thumbnailErr, got.previewErr)
	}
}

// Rendering a 24 MP camera photo's thumbnail and preview: cascaded from the
// preview, against resampling the full image for each.
func BenchmarkRenditions(b *testing.B) {
	img := photoLike(6000, 4000)
	cfg, _ := decodeConfig(nil)
	b.Run("cascaded", func(b *testing.B) {
		for b.Loop() {
			if _, err := renderRenditions(b.Context(), img, 6, cfg); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("direct", func(b *testing.B) {
		for b.Loop() {
			if _, err := renderThumbnail(img, 6, cfg.ThumbnailMaxEdge, cfg.ThumbnailMaxBytes); err != nil {
				b.Fatal(err)
			}
			if _, err := renderThumbnail(img, 6, previewMaxEdge, previewMaxBytes); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// orientPerPixel is orient with the orientation switch inside the pixel
// loop, kept as the reference the hoisted loop must match.
func orientPerPixel(src *image.RGBA, orientation int) *image.RGBA {
	if orientation < 2 || orientation > 8 {
		return src
	}
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	dw, dh := w, h
	if orientation >= 5 {
		dw, dh = h, w
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < dh; y++ {
		for x := 0; x < dw; x++ {
			var sx, sy int
			switch orientation {
			case 2:
				sx, sy = w-1-x, y
			case 3:
				sx, sy = w-1-x, h-1-y
			case 4:
				sx, sy = x, h-1-y
			case 5:
				sx, sy = y, x
			case 6:
				sx, sy = y, h-1-x
			case 7:
				sx, sy = w-1-y, h-1-x
			case 8:
				sx, sy = w-1-y, x
			}
			si, di := src.PixOffset(sx, sy), dst.PixOffset(x, y)
			copy(dst.Pix[di:di+4], src.Pix[si:si+4])
		}
	}
	return dst
}

func noiseRGBA(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			c := noise(x, y)
			c.A = uint8(x*7 + y*13)
			img.SetRGBA(x, y, color.RGBA(c))
		}
	}
	return img
}

// Every orientation, including the out-of-range ones, is pixel-identical to
// the per-pixel reference, on degenerate, odd and non-square sizes and on a
// subimage with a non-zero origin.
func TestOrientMatchesPerPixel(t *testing.T) {
	for _, size := range []image.Point{{0, 0}, {0, 5}, {1, 1}, {1, 7}, {7, 1}, {2, 3}, {13, 9}, {64, 33}} {
		src := noiseRGBA(size.X, size.Y)
		for orientation := 0; orientation <= 9; orientation++ {
			got, want := orient(src, orientation), orientPerPixel(src, orientation)
			if got.Bounds() != want.Bounds() || !bytes.Equal(got.Pix, want.Pix) {
				t.Errorf("%v orientation %d: differs from the per-pixel reference", size, orientation)
			}
		}
	}
	parent := noiseRGBA(40, 30)
	crop := image.Rect(5, 3, 36, 20)
	sub := parent.SubImage(crop).(*image.RGBA)
	moved := image.NewRGBA(image.Rect(0, 0, crop.Dx(), crop.Dy()))
	xdraw.Draw(moved, moved.Bounds(), sub, crop.Min, xdraw.Src)
	for orientation := 2; orientation <= 8; orientation++ {
		got, want := orient(sub, orientation), orientPerPixel(moved, orientation)
		if got.Bounds() != want.Bounds() || !bytes.Equal(got.Pix, want.Pix) {
			t.Errorf("subimage orientation %d: differs from the per-pixel reference", orientation)
		}
	}
}

// The per-pixel switch against the hoisted loop on a 1024x768 preview.
func BenchmarkOrient(b *testing.B) {
	src := noiseRGBA(1024, 768)
	for _, orientation := range []int{2, 3, 4, 6, 8} {
		b.Run(fmt.Sprintf("orientation=%d/per-pixel", orientation), func(b *testing.B) {
			for b.Loop() {
				orientPerPixel(src, orientation)
			}
		})
		b.Run(fmt.Sprintf("orientation=%d/hoisted", orientation), func(b *testing.B) {
			for b.Loop() {
				orient(src, orientation)
			}
		})
	}
}
