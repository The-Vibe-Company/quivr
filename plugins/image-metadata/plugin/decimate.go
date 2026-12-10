package plugin

import (
	"image"
	"image/color"
	"math"
	"runtime"
	"sync"

	xdraw "golang.org/x/image/draw"
)

type rgb [3]float32

// scaleOpaqueBoxes streams box-filtered rows into a separable Catmull-Rom
// filter. Each stripe buffers only the horizontal results needed for one
// output row. Its source halo overlaps adjacent stripes, which write
// disjoint destination rows.
func scaleOpaqueBoxes(dst *image.RGBA, src image.Image) bool {
	sw, sh := src.Bounds().Dx(), src.Bounds().Dy()
	dw, dh := dst.Bounds().Dx(), dst.Bounds().Dy()
	// Preserve at least two intermediate samples per output pixel on each
	// axis. Below a 4x reduction there is no room for a 2x box.
	if dw == 0 || dh == 0 || sw/4 < dw || sh/4 < dh {
		return false
	}
	factor := 2
	if sw/8 >= dw && sh/8 >= dh {
		factor = 4
	}

	var box func([]rgb, int)
	switch src := src.(type) {
	case *image.YCbCr:
		b := src.Bounds()
		// With 4:2:0 and 4:2:2 chroma, each pair of columns starting on a
		// non-negative even x shares one chroma sample; the boxes start on
		// even columns, so the pairs never straddle two boxes.
		if (src.SubsampleRatio == image.YCbCrSubsampleRatio420 ||
			src.SubsampleRatio == image.YCbCrSubsampleRatio422) && b.Min.X >= 0 && b.Min.X%2 == 0 {
			box = func(out []rgb, y int) { boxYCbCrShared(out, src, y, factor) }
			break
		}
		// COffset accounts for the chroma phase of all six subsampling
		// layouts, including a subimage starting on an odd coordinate.
		columns := make([]int, sw)
		for x := range columns {
			columns[x] = src.COffset(b.Min.X+x, b.Min.Y)
		}
		box = func(out []rgb, y int) { boxYCbCr(out, src, columns, y, factor) }
	case *image.RGBA:
		box = func(out []rgb, y int) { boxRGB(out, src.Pix, src.Stride, sw, sh, y, factor) }
	case *image.NRGBA:
		box = func(out []rgb, y int) { boxRGB(out, src.Pix, src.Stride, sw, sh, y, factor) }
	default:
		return false
	}

	horizontal := boxWeights(sw, dw, factor)
	vertical := boxWeights(sh, dh, factor)
	workers := min(runtime.GOMAXPROCS(0), 4, dh)
	var wg sync.WaitGroup
	for stripe := range workers - 1 {
		wg.Go(func() {
			scaleBoxStripe(dst, stripe*dh/workers, (stripe+1)*dh/workers, horizontal, vertical, (sw+factor-1)/factor, factor, box)
		})
	}
	scaleBoxStripe(dst, (workers-1)*dh/workers, dh, horizontal, vertical, (sw+factor-1)/factor, factor, box)
	wg.Wait()
	return true
}

func boxRGB(out []rgb, pix []byte, stride, w, h, y, factor int) {
	rows := min(factor, h-y)
	for i := range out {
		x := i * factor
		cols := min(factor, w-x)
		var r, g, b int
		for dy := range rows {
			start := (y+dy)*stride + 4*x
			row := pix[start : start+4*cols]
			for j := 0; j < len(row); j += 4 {
				r += int(row[j])
				g += int(row[j+1])
				b += int(row[j+2])
			}
		}
		inv := 1 / float32(rows*cols)
		out[i] = rgb{float32(r) * inv, float32(g) * inv, float32(b) * inv}
	}
}

func boxYCbCr(out []rgb, src *image.YCbCr, columns []int, y, factor int) {
	b := src.Bounds()
	rows := min(factor, b.Dy()-y)
	var luma, cb, cr [4][]byte
	for dy := range rows {
		start := (y + dy) * src.YStride
		luma[dy] = src.Y[start : start+b.Dx()]
		start = src.COffset(b.Min.X, b.Min.Y+y+dy)
		cb[dy], cr[dy] = src.Cb[start:], src.Cr[start:]
	}
	for i := range out {
		x := i * factor
		cols := min(factor, b.Dx()-x)
		var r, g, b int
		for dy := range rows {
			for dx := x; dx < x+cols; dx++ {
				c := columns[dx]
				rr, gg, bb := color.YCbCrToRGB(luma[dy][dx], cb[dy][c], cr[dy][c])
				r += int(rr)
				g += int(gg)
				b += int(bb)
			}
		}
		inv := 1 / float32(rows*cols)
		out[i] = rgb{float32(r) * inv, float32(g) * inv, float32(b) * inv}
	}
}

// boxYCbCrShared is boxYCbCr for 4:2:0 and 4:2:2 images whose chroma
// columns pair up from x = 0: column x reads chroma sample x/2 of its row.
// Each chroma sample is read and weighted once for every luma sample that
// shares it, a 2x1 pair or, for 4:2:0, a 2x2 block. The per-pixel
// conversion and clamping are those of color.YCbCrToRGB, so the sums match
// boxYCbCr exactly.
func boxYCbCrShared(out []rgb, src *image.YCbCr, y, factor int) {
	b := src.Bounds()
	w := b.Dx()
	rows := min(factor, b.Dy()-y)
	// Rows sharing a chroma row form a group: luma rows [ends[g-1], ends[g]).
	var luma, cb, cr [4][]byte
	var ends [4]int
	groups, prev := 0, -1
	for dy := range rows {
		start := (y + dy) * src.YStride
		luma[dy] = src.Y[start : start+w]
		if c := src.COffset(b.Min.X, b.Min.Y+y+dy); c != prev {
			n := (w + 1) / 2
			cb[groups], cr[groups] = src.Cb[c:c+n], src.Cr[c:c+n]
			groups++
			prev = c
		}
		ends[groups-1] = dy + 1
	}
	for i := range out {
		x := i * factor
		end := min(x+factor, w)
		var r, g, bl int
		first := 0
		for k := range groups {
			last := ends[k]
			cbRow, crRow := cb[k], cr[k]
			for cx := x; cx < end; cx += 2 {
				cb1 := int32(cbRow[cx>>1]) - 128
				cr1 := int32(crRow[cx>>1]) - 128
				rc := 91881 * cr1
				gc := -22554*cb1 - 46802*cr1
				bc := 116130 * cb1
				pair := cx+1 < end
				for _, row := range luma[first:last] {
					yy := int32(row[cx]) * 0x10101
					r += clamp8(yy + rc)
					g += clamp8(yy + gc)
					bl += clamp8(yy + bc)
					if pair {
						yy = int32(row[cx+1]) * 0x10101
						r += clamp8(yy + rc)
						g += clamp8(yy + gc)
						bl += clamp8(yy + bc)
					}
				}
			}
			first = last
		}
		inv := 1 / float32(rows*(end-x))
		out[i] = rgb{float32(r) * inv, float32(g) * inv, float32(bl) * inv}
	}
}

// clamp8 finishes one channel of color.YCbCrToRGB from its 16.16 sum.
func clamp8(v int32) int {
	if uint32(v)&0xff000000 == 0 {
		return int(v >> 16)
	}
	return int(uint8(^(v >> 31)))
}

type boxTaps struct {
	first   int
	weights []float32
}

func boxWeights(src, dst, factor int) []boxTaps {
	bins := (src + factor - 1) / factor
	kernel := xdraw.CatmullRom
	// Use the original extent for the output spacing so the last partial
	// box of an odd-sized image cannot shift all the output samples.
	scale := float64(src) / float64(dst*factor)
	support := kernel.Support * scale
	taps := make([]boxTaps, dst)
	weights := make([]float32, 0, 4*bins+2*dst)
	for i := range taps {
		center := (float64(i)+0.5)*scale - 0.5
		first := max(0, int(math.Ceil(center-support)))
		end := min(bins, int(math.Floor(center+support))+1)
		start := len(weights)
		var sum float32
		for j := first; j < end; j++ {
			weight := float32(kernel.At(math.Abs(center-float64(j)) / scale))
			weights = append(weights, weight)
			sum += weight
		}
		for j := start; j < len(weights); j++ {
			weights[j] /= sum
		}
		taps[i] = boxTaps{first, weights[start:]}
	}
	return taps
}

func scaleBoxStripe(dst *image.RGBA, first, end int, horizontal, vertical []boxTaps, width, factor int, box func([]rgb, int)) {
	dw := len(horizontal)
	rows := 0
	for _, taps := range vertical[first:end] {
		rows = max(rows, len(taps.weights))
	}
	ring := make([]rgb, rows*dw)
	boxed := make([]rgb, width)
	out := make([]rgb, dw)
	next := vertical[first].first
	for y := first; y < end; y++ {
		taps := vertical[y]
		for ; next < taps.first+len(taps.weights); next++ {
			box(boxed, next*factor)
			row := ring[next%rows*dw:][:dw]
			for x, tap := range horizontal {
				var sum rgb
				for i, w := range tap.weights {
					in := boxed[tap.first+i]
					sum[0] += w * in[0]
					sum[1] += w * in[1]
					sum[2] += w * in[2]
				}
				row[x] = sum
			}
		}
		clear(out)
		for i, w := range taps.weights {
			row := ring[(taps.first+i)%rows*dw:][:dw]
			for x, in := range row {
				p := &out[x]
				p[0] += w * in[0]
				p[1] += w * in[1]
				p[2] += w * in[2]
			}
		}
		pix := dst.Pix[y*dst.Stride:][:4*dw]
		for x, p := range out {
			pix[4*x+0] = uint8(min(255, max(0, p[0]+0.5)))
			pix[4*x+1] = uint8(min(255, max(0, p[1]+0.5)))
			pix[4*x+2] = uint8(min(255, max(0, p[2]+0.5)))
			pix[4*x+3] = 255
		}
	}
}
