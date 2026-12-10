package plugin

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"math/rand/v2"
	"testing"

	xdraw "golang.org/x/image/draw"
)

func TestBoxScaledRenditionQuality(t *testing.T) {
	// A camera-like scene with sensor grain, smooth gradients, hard edges
	// and a saturated region. Crop it to odd dimensions and origin to
	// exercise partial boxes and shared chroma in strided subimages.
	photo := photoLike(1044, 712)
	bounds := photo.Bounds()
	crop := image.Rect(3, 3, 1044, 712)
	sample := func(x, y int) color.YCbCr {
		c := photo.YCbCrAt(x, y)
		if x > 640 && x < 920 && y > 340 && y < 680 {
			c.Cb, c.Cr = 215, 175
		}
		return c
	}

	check := func(t *testing.T, src image.Image) {
		t.Helper()
		for _, edge := range []int{256, 128} {
			w, h := fit(crop.Dx(), crop.Dy(), edge)
			want := image.NewRGBA(image.Rect(0, 0, w, h))
			xdraw.CatmullRom.Scale(want, want.Bounds(), src, src.Bounds(), xdraw.Src, nil)
			got := flatten(src, w, h)
			quality := psnr(want, got)
			t.Logf("edge %d: %.2f dB", edge, quality)
			if quality < 38 {
				t.Errorf("edge %d: PSNR %.2f dB, want at least 38 dB", edge, quality)
			}
		}
	}

	for _, ratio := range []image.YCbCrSubsampleRatio{
		image.YCbCrSubsampleRatio444, image.YCbCrSubsampleRatio422,
		image.YCbCrSubsampleRatio420, image.YCbCrSubsampleRatio440,
		image.YCbCrSubsampleRatio411, image.YCbCrSubsampleRatio410,
	} {
		t.Run(ratio.String(), func(t *testing.T) {
			p := image.NewYCbCr(bounds, ratio)
			for y := range bounds.Dy() {
				for x := range bounds.Dx() {
					c := sample(x, y)
					p.Y[p.YOffset(x, y)] = c.Y
					i := p.COffset(x, y)
					p.Cb[i], p.Cr[i] = c.Cb, c.Cr
				}
			}
			check(t, p.SubImage(crop))
		})
	}
	t.Run("RGBA", func(t *testing.T) {
		p := image.NewRGBA(bounds)
		for y := range bounds.Dy() {
			for x := range bounds.Dx() {
				p.Set(x, y, sample(x, y))
			}
		}
		check(t, p.SubImage(crop))
	})
	t.Run("NRGBA", func(t *testing.T) {
		p := image.NewNRGBA(bounds)
		for y := range bounds.Dy() {
			for x := range bounds.Dx() {
				p.Set(x, y, sample(x, y))
			}
		}
		check(t, p.SubImage(crop))
	})
}

func TestBoxScalePreservesAlphaFallback(t *testing.T) {
	b := image.Rect(0, 0, 137, 121)
	for _, src := range []xdraw.Image{
		image.NewRGBA(b), image.NewNRGBA(b),
	} {
		xdraw.Draw(src, b, image.NewUniform(color.NRGBA{R: 255, A: 128}), image.Point{}, xdraw.Src)
		want := image.NewRGBA(image.Rect(0, 0, 16, 14))
		xdraw.Draw(want, want.Bounds(), image.NewUniform(color.White), image.Point{}, xdraw.Src)
		xdraw.CatmullRom.Scale(want, want.Bounds(), src, b, xdraw.Over, nil)
		got := flatten(src, 16, 14)
		if !bytes.Equal(got.Pix, want.Pix) {
			t.Errorf("%T: transparent rendition differs from Catmull-Rom over white", src)
		}
	}
}

var subsampleRatios = []image.YCbCrSubsampleRatio{
	image.YCbCrSubsampleRatio444, image.YCbCrSubsampleRatio422,
	image.YCbCrSubsampleRatio420, image.YCbCrSubsampleRatio440,
	image.YCbCrSubsampleRatio411, image.YCbCrSubsampleRatio410,
}

// randomYCbCr fills an image over bounds with uniform random samples, so
// saturated chroma drives every channel into both clamps.
func randomYCbCr(bounds image.Rectangle, ratio image.YCbCrSubsampleRatio) *image.YCbCr {
	rng := rand.New(rand.NewPCG(uint64(ratio), 7))
	p := image.NewYCbCr(bounds, ratio)
	for _, plane := range [][]byte{p.Y, p.Cb, p.Cr} {
		for i := range plane {
			plane[i] = uint8(rng.Uint32())
		}
	}
	return p
}

// rgbaOf converts src pixel by pixel with color.YCbCrToRGB.
func rgbaOf(src *image.YCbCr) *image.RGBA {
	b := src.Bounds()
	dst := image.NewRGBA(b)
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			c := src.YCbCrAt(x, y)
			r, g, bl := color.YCbCrToRGB(c.Y, c.Cb, c.Cr)
			dst.SetRGBA(x, y, color.RGBA{r, g, bl, 255})
		}
	}
	return dst
}

// Crops with even, odd and negative origins and odd sizes, so chroma pairs
// start in phase, out of phase, and rows and columns end on partial boxes.
var decimationCrops = []image.Rectangle{
	image.Rect(0, 0, 297, 211),
	image.Rect(2, 2, 299, 213),
	image.Rect(3, 1, 300, 212),
	image.Rect(1, 3, 298, 214),
	image.Rect(-4, -3, 293, 208),
	image.Rect(-3, -2, 294, 209),
}

// Box decimation of every subsampling layout is pixel-identical to box
// decimation of the same image converted to RGBA, for both box factors.
func TestBoxYCbCrMatchesRGBA(t *testing.T) {
	for _, ratio := range subsampleRatios {
		parent := randomYCbCr(image.Rect(-6, -5, 306, 220), ratio)
		for _, crop := range decimationCrops {
			src := parent.SubImage(crop).(*image.YCbCr)
			ref := rgbaOf(src)
			// Edge 64 decimates 297x211 by 2 boxes, edge 32 by 4.
			for _, edge := range []int{64, 32} {
				w, h := fit(crop.Dx(), crop.Dy(), edge)
				got := image.NewRGBA(image.Rect(0, 0, w, h))
				want := image.NewRGBA(image.Rect(0, 0, w, h))
				if !scaleOpaqueBoxes(got, src) || !scaleOpaqueBoxes(want, ref) {
					t.Fatalf("%v %v edge %d: box decimation not taken", ratio, crop, edge)
				}
				if !bytes.Equal(got.Pix, want.Pix) {
					t.Errorf("%v %v edge %d: YCbCr decimation differs from RGBA", ratio, crop, edge)
				}
			}
		}
	}
}

// The shared-chroma rows equal the per-pixel rows exactly, sample by sample.
func TestBoxYCbCrSharedMatchesGeneric(t *testing.T) {
	for _, ratio := range []image.YCbCrSubsampleRatio{image.YCbCrSubsampleRatio420, image.YCbCrSubsampleRatio422} {
		parent := randomYCbCr(image.Rect(-6, -5, 306, 220), ratio)
		for _, crop := range decimationCrops {
			if crop.Min.X < 0 || crop.Min.X%2 != 0 {
				continue
			}
			src := parent.SubImage(crop).(*image.YCbCr)
			b := src.Bounds()
			columns := make([]int, b.Dx())
			for x := range columns {
				columns[x] = src.COffset(b.Min.X+x, b.Min.Y)
			}
			for _, factor := range []int{2, 4} {
				width := (b.Dx() + factor - 1) / factor
				got, want := make([]rgb, width), make([]rgb, width)
				for y := 0; y < b.Dy(); y += factor {
					boxYCbCrShared(got, src, y, factor)
					boxYCbCr(want, src, columns, y, factor)
					for i := range got {
						if got[i] != want[i] {
							t.Fatalf("%v %v factor %d row %d box %d: %v, want %v", ratio, crop, factor, y, i, got[i], want[i])
						}
					}
				}
			}
		}
	}
}

// Per-pixel chroma against shared chroma, on all rows of a 12 MP camera
// frame.
func BenchmarkBoxYCbCr(b *testing.B) {
	photo := photoLike(4000, 3000)
	for _, ratio := range []image.YCbCrSubsampleRatio{image.YCbCrSubsampleRatio420, image.YCbCrSubsampleRatio422} {
		src := image.NewYCbCr(photo.Bounds(), ratio)
		for y := range photo.Bounds().Dy() {
			for x := range photo.Bounds().Dx() {
				c := photo.YCbCrAt(x, y)
				src.Y[src.YOffset(x, y)] = c.Y
				i := src.COffset(x, y)
				src.Cb[i], src.Cr[i] = c.Cb, c.Cr
			}
		}
		bounds := src.Bounds()
		columns := make([]int, bounds.Dx())
		for x := range columns {
			columns[x] = src.COffset(x, 0)
		}
		for _, factor := range []int{2, 4} {
			out := make([]rgb, (bounds.Dx()+factor-1)/factor)
			b.Run(fmt.Sprintf("%v/factor=%d/generic", ratio, factor), func(b *testing.B) {
				for b.Loop() {
					for y := 0; y < bounds.Dy(); y += factor {
						boxYCbCr(out, src, columns, y, factor)
					}
				}
			})
			b.Run(fmt.Sprintf("%v/factor=%d/shared", ratio, factor), func(b *testing.B) {
				for b.Loop() {
					for y := 0; y < bounds.Dy(); y += factor {
						boxYCbCrShared(out, src, y, factor)
					}
				}
			})
		}
	}
}
