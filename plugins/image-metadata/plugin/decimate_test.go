package plugin

import (
	"bytes"
	"image"
	"image/color"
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
