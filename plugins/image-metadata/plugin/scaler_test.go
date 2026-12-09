package plugin

import (
	"image"
	"image/color"
	"testing"
	"unsafe"

	xdraw "golang.org/x/image/draw"
)

// genericImage wraps an image.Image without exposing RGBA64Image so tests
// exercise the generic At().RGBA() fallback path.
type genericImage struct{ inner image.Image }

func (g genericImage) ColorModel() color.Model { return g.inner.ColorModel() }
func (g genericImage) Bounds() image.Rectangle { return g.inner.Bounds() }
func (g genericImage) At(x, y int) color.Color { return g.inner.At(x, y) }

func maxChannelDelta(t *testing.T, want, got *image.RGBA) int {
	t.Helper()
	if want.Bounds() != got.Bounds() {
		t.Fatalf("bounds mismatch: got %v, want %v", got.Bounds(), want.Bounds())
	}
	b := want.Bounds()
	maxDelta := 0
	for y := b.Min.Y; y < b.Max.Y; y++ {
		wi := want.PixOffset(b.Min.X, y)
		gi := got.PixOffset(b.Min.X, y)
		rowBytes := b.Dx() * 4
		for i := range rowBytes {
			d := int(want.Pix[wi+i]) - int(got.Pix[gi+i])
			if d < 0 {
				d = -d
			}
			if d > maxDelta {
				maxDelta = d
			}
		}
	}
	return maxDelta
}

func TestCatmullRomDownscalePixelParity(t *testing.T) {
	// Exercise multi-stripe parallelism (> 128 KiB source pixels and > 24 dst rows),
	// odd origins/dimensions, subsampled chroma layouts, alpha blending, and
	// every supported source type.
	photo := photoLike(645, 487)
	bounds := photo.Bounds()
	crop := image.Rect(3, 5, 645, 487) // 642x482 odd-origin crop

	sampleYCbCr := func(x, y int) color.YCbCr {
		c := photo.YCbCrAt(x, y)
		if x > 320 && x < 540 && y > 180 && y < 420 {
			c.Cb, c.Cr = 215, 175
		}
		return c
	}

	assertParity := func(t *testing.T, src image.Image, dw, dh int, op xdraw.Op, isOpaque bool) {
		t.Helper()
		want := image.NewRGBA(image.Rect(0, 0, dw, dh))
		got := image.NewRGBA(image.Rect(0, 0, dw, dh))
		if op == xdraw.Over {
			bg := image.NewUniform(color.RGBA{R: 240, G: 245, B: 250, A: 255})
			xdraw.Draw(want, want.Bounds(), bg, image.Point{}, xdraw.Src)
			xdraw.Draw(got, got.Bounds(), bg, image.Point{}, xdraw.Src)
		}
		xdraw.CatmullRom.Scale(want, want.Bounds(), src, src.Bounds(), op, nil)
		scaleCatmullRom(got, src, op, isOpaque)
		if delta := maxChannelDelta(t, want, got); delta > 1 {
			t.Fatalf("%T (%v -> %dx%d, op=%v, opaque=%t): max channel delta = %d, want <= 1",
				src, src.Bounds(), dw, dh, op, isOpaque, delta)
		}
	}

	for _, ratio := range []image.YCbCrSubsampleRatio{
		image.YCbCrSubsampleRatio444, image.YCbCrSubsampleRatio422,
		image.YCbCrSubsampleRatio420, image.YCbCrSubsampleRatio440,
		image.YCbCrSubsampleRatio411, image.YCbCrSubsampleRatio410,
	} {
		t.Run("YCbCr_"+ratio.String(), func(t *testing.T) {
			p := image.NewYCbCr(bounds, ratio)
			for y := range bounds.Dy() {
				for x := range bounds.Dx() {
					c := sampleYCbCr(x, y)
					p.Y[p.YOffset(x, y)] = c.Y
					ci := p.COffset(x, y)
					p.Cb[ci], p.Cr[ci] = c.Cb, c.Cr
				}
			}
			sub := p.SubImage(crop)
			assertParity(t, sub, 256, 192, xdraw.Src, true)
			assertParity(t, sub, 301, 227, xdraw.Src, true)
			assertParity(t, sub, 256, 192, xdraw.Over, false)
		})
	}

	t.Run("RGBA_opaque_and_alpha", func(t *testing.T) {
		p := image.NewRGBA(bounds)
		for y := range bounds.Dy() {
			for x := range bounds.Dx() {
				p.Set(x, y, sampleYCbCr(x, y))
			}
		}
		sub := p.SubImage(crop)
		assertParity(t, sub, 256, 192, xdraw.Src, true)
		assertParity(t, sub, 256, 192, xdraw.Src, false)

		alpha := image.NewRGBA(bounds)
		for y := range bounds.Dy() {
			for x := range bounds.Dx() {
				a := uint8(32 + (x+y)%224)
				c := noise(x, y)
				alpha.SetRGBA(x, y, color.RGBA{
					R: uint8(uint16(c.R) * uint16(a) / 255),
					G: uint8(uint16(c.G) * uint16(a) / 255),
					B: uint8(uint16(c.B) * uint16(a) / 255),
					A: a,
				})
			}
		}
		aSub := alpha.SubImage(crop)
		assertParity(t, aSub, 256, 192, xdraw.Src, false)
		assertParity(t, aSub, 256, 192, xdraw.Over, false)
	})

	t.Run("NRGBA_opaque_and_alpha", func(t *testing.T) {
		p := image.NewNRGBA(bounds)
		for y := range bounds.Dy() {
			for x := range bounds.Dx() {
				p.Set(x, y, sampleYCbCr(x, y))
			}
		}
		sub := p.SubImage(crop)
		assertParity(t, sub, 256, 192, xdraw.Src, true)

		alpha := alphaNRGBA(bounds.Dx(), bounds.Dy()).SubImage(crop)
		assertParity(t, alpha, 256, 192, xdraw.Src, false)
		assertParity(t, alpha, 256, 192, xdraw.Over, false)
	})

	t.Run("Gray", func(t *testing.T) {
		p := image.NewGray(bounds)
		for y := range bounds.Dy() {
			for x := range bounds.Dx() {
				p.SetGray(x, y, color.Gray{Y: photo.Y[photo.YOffset(x, y)]})
			}
		}
		assertParity(t, p.SubImage(crop), 256, 192, xdraw.Src, true)
	})

	t.Run("NRGBA64_and_generic_image", func(t *testing.T) {
		p := image.NewNRGBA64(bounds)
		for y := range bounds.Dy() {
			for x := range bounds.Dx() {
				c := noise(x, y)
				p.SetNRGBA64(x, y, color.NRGBA64{
					R: uint16(c.R) * 0x101,
					G: uint16(c.G) * 0x101,
					B: uint16(c.B) * 0x101,
					A: uint16(64+(x+y)%192) * 0x101,
				})
			}
		}
		sub := p.SubImage(crop)
		assertParity(t, sub, 256, 192, xdraw.Over, false)
		assertParity(t, genericImage{sub}, 256, 192, xdraw.Over, false)
	})

	t.Run("non_zero_dst_origin_and_edge_sizes", func(t *testing.T) {
		sub := photo.SubImage(crop)
		for _, sz := range [][2]int{{1, 1}, {2, 1}, {1, 2}, {17, 13}, {642, 482}} {
			dr := image.Rect(7, 11, 7+sz[0], 11+sz[1])
			want := image.NewRGBA(dr)
			got := image.NewRGBA(dr)
			xdraw.CatmullRom.Scale(want, dr, sub, sub.Bounds(), xdraw.Src, nil)
			scaleRendition(got, sub, xdraw.Src)
			if delta := maxChannelDelta(t, want, got); delta > 1 {
				t.Fatalf("size %dx%d: max channel delta = %d, want <= 1", sz[0], sz[1], delta)
			}
		}
	})

	t.Run("upscale_fallback", func(t *testing.T) {
		small := photoLike(32, 24)
		want := image.NewRGBA(image.Rect(0, 0, 64, 48))
		got := image.NewRGBA(image.Rect(0, 0, 64, 48))
		xdraw.CatmullRom.Scale(want, want.Bounds(), small, small.Bounds(), xdraw.Src, nil)
		scaleRendition(got, small, xdraw.Src)
		if delta := maxChannelDelta(t, want, got); delta > 1 {
			t.Fatalf("upscale fallback: max channel delta = %d, want <= 1", delta)
		}
	})
}

func TestCatmullRomDownscaleParityWithEXIFOrientation(t *testing.T) {
	// 1200x800 photo downscaled to 512x341 (~2.34x, below 4x box threshold so
	// it exercises the striped Catmull-Rom downscaler directly) across all 8
	// EXIF orientations.
	src := photoLike(1200, 800)
	dw, dh := fit(src.Bounds().Dx(), src.Bounds().Dy(), defaultThumbnailMaxEdge)

	refScaled := image.NewRGBA(image.Rect(0, 0, dw, dh))
	xdraw.CatmullRom.Scale(refScaled, refScaled.Bounds(), src, src.Bounds(), xdraw.Src, nil)

	gotScaled := flatten(src, dw, dh)
	if gotScaled.Bounds() != refScaled.Bounds() {
		t.Fatalf("scaled bounds %v != %v", gotScaled.Bounds(), refScaled.Bounds())
	}

	for orientation := 1; orientation <= 8; orientation++ {
		want := orient(refScaled, orientation)
		got := orient(gotScaled, orientation)
		if want.Bounds() != got.Bounds() {
			t.Fatalf("orientation %d: bounds %v != %v", orientation, got.Bounds(), want.Bounds())
		}
		if delta := maxChannelDelta(t, want, got); delta > 1 {
			t.Fatalf("orientation %d: max channel delta = %d, want <= 1", orientation, delta)
		}
		// End-to-end thumbnail rendering preserves identical upright dimensions.
		th, err := renderThumbnail(src, orientation, defaultThumbnailMaxEdge, defaultThumbnailMaxBytes)
		if err != nil {
			t.Fatalf("orientation %d: renderThumbnail failed: %v", orientation, err)
		}
		if th.width != want.Bounds().Dx() || th.height != want.Bounds().Dy() {
			t.Fatalf("orientation %d: rendered %dx%d, want %dx%d",
				orientation, th.width, th.height, want.Bounds().Dx(), want.Bounds().Dy())
		}
	}
}

func TestCatmullRomPerStripeScratchBudget(t *testing.T) {
	// Verify every stripe keeps its working buffers strictly under 256 KiB
	// on 4 MP, 12 MP, 24 MP, and 40 MP images downscaled to preview/thumbnail
	// edges, and verify vertical tap bounds are monotonically non-decreasing.
	const maxStripeScratch = 256 << 10
	sizes := []struct {
		name   string
		sw, sh int
		edge   int
	}{
		{"4MP_preview", 2304, 1728, previewMaxEdge},
		{"12MP_preview", 4000, 3000, previewMaxEdge},
		{"24MP_preview", 6000, 4000, previewMaxEdge},
		{"40MP_preview", 8000, 5000, previewMaxEdge},
		{"12MP_thumb", 4000, 3000, defaultThumbnailMaxEdge},
	}
	for _, tc := range sizes {
		dw, dh := fit(tc.sw, tc.sh, tc.edge)
		vertical := buildCatmullRomTaps(dh, tc.sh)
		for y := 1; y < len(vertical); y++ {
			if vertical[y].first < vertical[y-1].first || vertical[y].end() < vertical[y-1].end() {
				t.Fatalf("%s: non-monotonic vertical taps at y=%d: [%d,%d) after [%d,%d)",
					tc.name, y, vertical[y].first, vertical[y].end(), vertical[y-1].first, vertical[y-1].end())
			}
		}
		workers := catmullRomWorkers(tc.sw, tc.sh, dh)
		for stripe := range workers {
			firstY := stripe * dh / workers
			endY := (stripe + 1) * dh / workers
			slots := activeRingSlots(vertical, firstY, endY)
			if slots > 5 {
				t.Fatalf("%s stripe %d: activeRingSlots = %d, want <= 5", tc.name, stripe, slots)
			}
			opaqueScratch := (slots+1)*dw*int(unsafe.Sizeof(rgb64{})) + min(tc.sw, 8192)*int(unsafe.Sizeof([3]uint16{}))
			alphaScratch := (slots + 1) * dw * int(unsafe.Sizeof(rgba64{}))
			if tc.sw <= 6144 {
				alphaScratch += tc.sw * int(unsafe.Sizeof([4]uint16{}))
			}
			if opaqueScratch >= maxStripeScratch {
				t.Fatalf("%s stripe %d: opaque scratch = %d B >= 256 KiB", tc.name, stripe, opaqueScratch)
			}
			if alphaScratch >= maxStripeScratch {
				t.Fatalf("%s stripe %d: alpha scratch = %d B >= 256 KiB", tc.name, stripe, alphaScratch)
			}
		}
	}
}

func BenchmarkCatmullRomDownscale(b *testing.B) {
	cases := []struct {
		name string
		src  image.Image
		edge int
		op   xdraw.Op
	}{
		{name: "4MP_YCbCr_to_1024", src: photoLike(2304, 1728), edge: previewMaxEdge, op: xdraw.Src},
		{name: "12MP_YCbCr_to_1024", src: photoLike(4000, 3000), edge: previewMaxEdge, op: xdraw.Src},
		{name: "4MP_RGBA_to_1024", src: rgbaFromYCbCr(photoLike(2304, 1728)), edge: previewMaxEdge, op: xdraw.Src},
		{name: "12MP_NRGBA_alpha_to_1024", src: alphaNRGBA(4000, 3000), edge: previewMaxEdge, op: xdraw.Over},
	}
	for _, tc := range cases {
		sb := tc.src.Bounds()
		dw, dh := fit(sb.Dx(), sb.Dy(), tc.edge)
		dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if tc.op == xdraw.Over {
					xdraw.Draw(dst, dst.Bounds(), image.NewUniform(color.White), image.Point{}, xdraw.Src)
				}
				scaleRendition(dst, tc.src, tc.op)
			}
		})
	}
}

func BenchmarkRenditionsSizes(b *testing.B) {
	cfg, _ := decodeConfig(nil)
	for _, tc := range []struct {
		name string
		w, h int
	}{
		{name: "4MP", w: 2304, h: 1728},
		{name: "12MP", w: 4000, h: 3000},
	} {
		img := photoLike(tc.w, tc.h)
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := renderRenditions(b.Context(), img, 6, cfg); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func rgbaFromYCbCr(src *image.YCbCr) *image.RGBA {
	b := src.Bounds()
	dst := image.NewRGBA(b)
	xdraw.Draw(dst, b, src, b.Min, xdraw.Src)
	return dst
}

func alphaNRGBA(w, h int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		row := img.Pix[y*img.Stride:]
		for x := range w {
			i := 4 * x
			row[i+0] = uint8((x * 255) / max(1, w-1))
			row[i+1] = uint8((y * 255) / max(1, h-1))
			row[i+2] = uint8((x ^ y) & 0xff)
			row[i+3] = uint8(64 + ((x + y) % 192))
		}
	}
	return img
}
