package plugin

import (
	"image"
	"math"
	"runtime"
	"sync"

	xdraw "golang.org/x/image/draw"
)

// scaleRendition resamples src into dst with Catmull-Rom interpolation.
// Downscaling streams source rows through a separable filter split into
// parallel horizontal stripes; each stripe keeps only the active destination
// rows in a small sliding accumulator ring (< 256 KiB) rather than allocating
// a full-frame intermediate buffer.
func scaleRendition(dst *image.RGBA, src image.Image, op xdraw.Op) {
	isOpaque := false
	if op == xdraw.Src {
		switch src.(type) {
		case *image.YCbCr, *image.Gray, *image.Gray16, *image.CMYK:
			isOpaque = true
		}
	}
	scaleCatmullRom(dst, src, op, isOpaque)
}

func scaleCatmullRom(dst *image.RGBA, src image.Image, op xdraw.Op, isOpaque bool) {
	dr, sr := dst.Bounds(), src.Bounds()
	dw, dh := dr.Dx(), dr.Dy()
	sw, sh := sr.Dx(), sr.Dy()
	if dw <= 0 || dh <= 0 || sw <= 0 || sh <= 0 {
		return
	}
	// This plugin never upscales; keep x/image as fallback if called directly
	// with an upscale or unsupported op.
	if dw > sw || dh > sh || (op != xdraw.Src && op != xdraw.Over) {
		xdraw.CatmullRom.Scale(dst, dr, src, sr, op, nil)
		return
	}

	horizontal := buildCatmullRomTaps(dw, sw)
	vertical := buildCatmullRomTaps(dh, sh)

	workers := catmullRomWorkers(sw, sh, dh)
	opaqueSrc := op == xdraw.Src && isOpaque

	if opaqueSrc {
		switch s := src.(type) {
		case *image.YCbCr:
			runStripes(dh, workers, func(firstY, endY int) {
				scaleStripeOpaqueYCbCr(dst, dr, s, sr, firstY, endY, horizontal, vertical)
			})
			return
		case *image.RGBA:
			runStripes(dh, workers, func(firstY, endY int) {
				scaleStripeOpaqueRGBA(dst, dr, s.Pix, s.Stride, s.Rect, sr, firstY, endY, horizontal, vertical)
			})
			return
		case *image.NRGBA:
			runStripes(dh, workers, func(firstY, endY int) {
				scaleStripeOpaqueRGBA(dst, dr, s.Pix, s.Stride, s.Rect, sr, firstY, endY, horizontal, vertical)
			})
			return
		case *image.Gray:
			runStripes(dh, workers, func(firstY, endY int) {
				scaleStripeOpaqueGray(dst, dr, s, sr, firstY, endY, horizontal, vertical)
			})
			return
		}
	}

	// Non-opaque or generic formats (including Over compositing, RGBA/NRGBA
	// with alpha, RGBA64Image, and arbitrary image.Image implementations).
	runStripes(dh, workers, func(firstY, endY int) {
		scaleStripeAlpha(dst, dr, src, sr, op, firstY, endY, horizontal, vertical)
	})
}

func runStripes(dh, workers int, fn func(firstY, endY int)) {
	if workers <= 1 {
		fn(0, dh)
		return
	}
	var wg sync.WaitGroup
	for stripe := range workers - 1 {
		firstY := stripe * dh / workers
		endY := (stripe + 1) * dh / workers
		wg.Go(func() {
			fn(firstY, endY)
		})
	}
	fn((workers-1)*dh/workers, dh)
	wg.Wait()
}

func catmullRomWorkers(sw, sh, dh int) int {
	// Require enough pixels per stripe to amortize goroutine launch and
	// per-stripe halo overhead.
	const minStripeRows = 24
	const minPixelsPerWorker = 128 << 10
	byRows := dh / minStripeRows
	byWork := (sw * sh) / minPixelsPerWorker
	workers := min(runtime.GOMAXPROCS(0), 8, byRows, byWork)
	return max(1, workers)
}

type catmullRomTap struct {
	first              int
	weights            []float64
	invTotalWeight     float64
	invTotalWeightFFFF float64
	invTotalWeightFF   float64
}

func (t catmullRomTap) end() int {
	return t.first + len(t.weights)
}

func catmullRomAt(t float64) float64 {
	if t < 1 {
		return ((1.5*t)-2.5)*t*t + 1
	}
	return (((-0.5*t)+2.5)*t-4)*t + 2
}

// buildCatmullRomTaps builds the exact same normalized Catmull-Rom filter taps
// as golang.org/x/image/draw's newDistrib, stored as contiguous weight slices.
func buildCatmullRomTaps(dstLen, srcLen int) []catmullRomTap {
	const support = 2.0
	scale := float64(srcLen) / float64(dstLen)
	halfWidth, kernelArgScale := support, 1.0
	if scale > 1 {
		halfWidth *= scale
		kernelArgScale = 1 / scale
	}

	taps := make([]catmullRomTap, dstLen)
	// Estimate capacity to allocate the backing weight slice once.
	estPerTap := int(math.Ceil(2*halfWidth)) + 2
	weights := make([]float64, 0, dstLen*estPerTap)

	for x := range dstLen {
		center := (float64(x)+0.5)*scale - 0.5
		lo := max(0, int(math.Floor(center-halfWidth)))
		hi := min(srcLen, int(math.Ceil(center+halfWidth)))

		start := len(weights)
		first := -1
		last := -1
		totalWeight := 0.0

		for coord := lo; coord < hi; coord++ {
			t := math.Abs((center - float64(coord)) * kernelArgScale)
			var w float64
			if t < support {
				w = catmullRomAt(t)
			}
			if w != 0 {
				if first < 0 {
					first = coord
				}
				last = coord
				totalWeight += w
			}
			if first >= 0 {
				weights = append(weights, w)
			}
		}

		// Trim any trailing zero weights past last non-zero tap.
		if first >= 0 {
			weights = weights[:start+(last-first+1)]
		} else {
			// Degenerate guard: keep nearest sample with weight 1.
			first = min(srcLen-1, max(0, int(math.Round(center))))
			weights = append(weights, 1)
			totalWeight = 1
		}

		inv := 1 / totalWeight
		taps[x] = catmullRomTap{
			first:              first,
			weights:            weights[start:len(weights):len(weights)],
			invTotalWeight:     inv,
			invTotalWeightFFFF: inv / 0xffff,
			invTotalWeightFF:   inv / 0xff,
		}
	}
	return taps
}

// activeRingSlots returns the maximum number of destination rows in
// [firstY, endY) that are simultaneously active for any single source row.
// For Catmull-Rom downscaling (sh >= dh), this is at most 4-5 regardless of
// image height or downscale ratio.
func activeRingSlots(vertical []catmullRomTap, firstY, endY int) int {
	maxActive := 1
	activeStart := firstY
	for dy := firstY; dy < endY; dy++ {
		sy := vertical[dy].first
		for activeStart < dy && vertical[activeStart].end() <= sy {
			activeStart++
		}
		if n := dy - activeStart + 1; n > maxActive {
			maxActive = n
		}
	}
	return maxActive
}

func ftou(f float64) uint16 {
	i := int32(0xffff*f + 0.5)
	if i > 0xffff {
		return 0xffff
	}
	if i > 0 {
		return uint16(i)
	}
	return 0
}

type rgb64 [3]float64
type rgba64 [4]float64

func scatterRGB(ring []rgb64, hRow []rgb64, vertical []catmullRomTap, sy, activeStart, activeEnd, ringSlots, dw int) {
	switch activeEnd - activeStart {
	case 4:
		dy0, dy1, dy2, dy3 := activeStart, activeStart+1, activeStart+2, activeStart+3
		w0 := vertical[dy0].weights[sy-vertical[dy0].first]
		w1 := vertical[dy1].weights[sy-vertical[dy1].first]
		w2 := vertical[dy2].weights[sy-vertical[dy2].first]
		w3 := vertical[dy3].weights[sy-vertical[dy3].first]
		r0 := ring[(dy0%ringSlots)*dw:][:dw]
		r1 := ring[(dy1%ringSlots)*dw:][:dw]
		r2 := ring[(dy2%ringSlots)*dw:][:dw]
		r3 := ring[(dy3%ringSlots)*dw:][:dw]
		_ = r0[dw-1]
		_ = r1[dw-1]
		_ = r2[dw-1]
		_ = r3[dw-1]
		for x, h := range hRow {
			h0, h1, h2 := h[0], h[1], h[2]
			r0[x][0] += h0 * w0
			r0[x][1] += h1 * w0
			r0[x][2] += h2 * w0
			r1[x][0] += h0 * w1
			r1[x][1] += h1 * w1
			r1[x][2] += h2 * w1
			r2[x][0] += h0 * w2
			r2[x][1] += h1 * w2
			r2[x][2] += h2 * w2
			r3[x][0] += h0 * w3
			r3[x][1] += h1 * w3
			r3[x][2] += h2 * w3
		}
	default:
		for dy := activeStart; dy < activeEnd; dy++ {
			w := vertical[dy].weights[sy-vertical[dy].first]
			if w == 0 {
				continue
			}
			r := ring[(dy%ringSlots)*dw:][:dw]
			_ = r[dw-1]
			for x, h := range hRow {
				r[x][0] += h[0] * w
				r[x][1] += h[1] * w
				r[x][2] += h[2] * w
			}
		}
	}
}

func finalizeRGB(dst *image.RGBA, dr image.Rectangle, row []rgb64, dy int, invTotalWeight float64) {
	dw := len(row)
	d := dst.PixOffset(dr.Min.X, dr.Min.Y+dy)
	pix := dst.Pix[d : d+4*dw]
	_ = pix[4*dw-1]
	for x, p := range row {
		j := 4 * x
		pix[j+0] = uint8(ftou(p[0]*invTotalWeight) >> 8)
		pix[j+1] = uint8(ftou(p[1]*invTotalWeight) >> 8)
		pix[j+2] = uint8(ftou(p[2]*invTotalWeight) >> 8)
		pix[j+3] = 255
	}
	clear(row)
}

func scatterRGBA(ring []rgba64, hRow []rgba64, vertical []catmullRomTap, sy, activeStart, activeEnd, ringSlots, dw int) {
	switch activeEnd - activeStart {
	case 4:
		dy0, dy1, dy2, dy3 := activeStart, activeStart+1, activeStart+2, activeStart+3
		w0 := vertical[dy0].weights[sy-vertical[dy0].first]
		w1 := vertical[dy1].weights[sy-vertical[dy1].first]
		w2 := vertical[dy2].weights[sy-vertical[dy2].first]
		w3 := vertical[dy3].weights[sy-vertical[dy3].first]
		r0 := ring[(dy0%ringSlots)*dw:][:dw]
		r1 := ring[(dy1%ringSlots)*dw:][:dw]
		r2 := ring[(dy2%ringSlots)*dw:][:dw]
		r3 := ring[(dy3%ringSlots)*dw:][:dw]
		_ = r0[dw-1]
		_ = r1[dw-1]
		_ = r2[dw-1]
		_ = r3[dw-1]
		for x, h := range hRow {
			h0, h1, h2, h3 := h[0], h[1], h[2], h[3]
			r0[x][0] += h0 * w0
			r0[x][1] += h1 * w0
			r0[x][2] += h2 * w0
			r0[x][3] += h3 * w0
			r1[x][0] += h0 * w1
			r1[x][1] += h1 * w1
			r1[x][2] += h2 * w1
			r1[x][3] += h3 * w1
			r2[x][0] += h0 * w2
			r2[x][1] += h1 * w2
			r2[x][2] += h2 * w2
			r2[x][3] += h3 * w2
			r3[x][0] += h0 * w3
			r3[x][1] += h1 * w3
			r3[x][2] += h2 * w3
			r3[x][3] += h3 * w3
		}
	default:
		for dy := activeStart; dy < activeEnd; dy++ {
			w := vertical[dy].weights[sy-vertical[dy].first]
			if w == 0 {
				continue
			}
			r := ring[(dy%ringSlots)*dw:][:dw]
			_ = r[dw-1]
			for x, h := range hRow {
				r[x][0] += h[0] * w
				r[x][1] += h[1] * w
				r[x][2] += h[2] * w
				r[x][3] += h[3] * w
			}
		}
	}
}

func finalizeRGBA(dst *image.RGBA, dr image.Rectangle, op xdraw.Op, row []rgba64, dy int, invTotalWeight float64) {
	dw := len(row)
	d := dst.PixOffset(dr.Min.X, dr.Min.Y+dy)
	pix := dst.Pix[d : d+4*dw]
	_ = pix[4*dw-1]
	if op == xdraw.Src {
		for x, p := range row {
			pr, pg, pb, pa := p[0], p[1], p[2], p[3]
			if pr > pa {
				pr = pa
			}
			if pg > pa {
				pg = pa
			}
			if pb > pa {
				pb = pa
			}
			j := 4 * x
			pix[j+0] = uint8(ftou(pr*invTotalWeight) >> 8)
			pix[j+1] = uint8(ftou(pg*invTotalWeight) >> 8)
			pix[j+2] = uint8(ftou(pb*invTotalWeight) >> 8)
			pix[j+3] = uint8(ftou(pa*invTotalWeight) >> 8)
		}
	} else {
		for x, p := range row {
			pr, pg, pb, pa := p[0], p[1], p[2], p[3]
			if pr > pa {
				pr = pa
			}
			if pg > pa {
				pg = pa
			}
			if pb > pa {
				pb = pa
			}
			pr0 := uint32(ftou(pr * invTotalWeight))
			pg0 := uint32(ftou(pg * invTotalWeight))
			pb0 := uint32(ftou(pb * invTotalWeight))
			pa0 := uint32(ftou(pa * invTotalWeight))
			pa1 := (0xffff - pa0) * 0x101
			j := 4 * x
			pix[j+0] = uint8((uint32(pix[j+0])*pa1/0xffff + pr0) >> 8)
			pix[j+1] = uint8((uint32(pix[j+1])*pa1/0xffff + pg0) >> 8)
			pix[j+2] = uint8((uint32(pix[j+2])*pa1/0xffff + pb0) >> 8)
			pix[j+3] = uint8((uint32(pix[j+3])*pa1/0xffff + pa0) >> 8)
		}
	}
	clear(row)
}

func ycbcrToRGB16(y, cb, cr uint8) [3]uint16 {
	yy1 := int(y) * 0x10101
	cb1 := int(cb) - 128
	cr1 := int(cr) - 128
	r := (yy1 + 91881*cr1) >> 8
	g := (yy1 - 22554*cb1 - 46802*cr1) >> 8
	b := (yy1 + 116130*cb1) >> 8
	if r < 0 {
		r = 0
	} else if r > 0xffff {
		r = 0xffff
	}
	if g < 0 {
		g = 0
	} else if g > 0xffff {
		g = 0xffff
	}
	if b < 0 {
		b = 0
	} else if b > 0xffff {
		b = 0xffff
	}
	return [3]uint16{uint16(r), uint16(g), uint16(b)}
}

func decodeYCbCrRow(dst [][3]uint16, src *image.YCbCr, sr image.Rectangle, sy int, colOffsets []int) {
	sw := sr.Dx()
	yRow := src.Y[src.YOffset(sr.Min.X, sr.Min.Y+sy):][:sw]
	cBase := src.COffset(sr.Min.X, sr.Min.Y+sy)
	cbRow := src.Cb[cBase:]
	crRow := src.Cr[cBase:]

	if colOffsets != nil {
		_ = dst[sw-1]
		for x := range sw {
			c := colOffsets[x]
			dst[x] = ycbcrToRGB16(yRow[x], cbRow[c], crRow[c])
		}
		return
	}

	switch src.SubsampleRatio {
	case image.YCbCrSubsampleRatio444, image.YCbCrSubsampleRatio440:
		cbRow = cbRow[:sw]
		crRow = crRow[:sw]
		_ = dst[sw-1]
		for x := range sw {
			dst[x] = ycbcrToRGB16(yRow[x], cbRow[x], crRow[x])
		}
	case image.YCbCrSubsampleRatio420, image.YCbCrSubsampleRatio422:
		_ = dst[sw-1]
		x := 0
		c := 0
		if sr.Min.X&1 != 0 && sw > 0 {
			dst[0] = ycbcrToRGB16(yRow[0], cbRow[0], crRow[0])
			x = 1
			c = 1
		}
		for ; x+1 < sw; x, c = x+2, c+1 {
			cb1 := int(cbRow[c]) - 128
			cr1 := int(crRow[c]) - 128
			dr := 91881 * cr1
			dg := -22554*cb1 - 46802*cr1
			db := 116130 * cb1

			yy0 := int(yRow[x]) * 0x10101
			r0 := (yy0 + dr) >> 8
			g0 := (yy0 + dg) >> 8
			b0 := (yy0 + db) >> 8
			if r0 < 0 {
				r0 = 0
			} else if r0 > 0xffff {
				r0 = 0xffff
			}
			if g0 < 0 {
				g0 = 0
			} else if g0 > 0xffff {
				g0 = 0xffff
			}
			if b0 < 0 {
				b0 = 0
			} else if b0 > 0xffff {
				b0 = 0xffff
			}
			dst[x] = [3]uint16{uint16(r0), uint16(g0), uint16(b0)}

			yy1 := int(yRow[x+1]) * 0x10101
			r1 := (yy1 + dr) >> 8
			g1 := (yy1 + dg) >> 8
			b1 := (yy1 + db) >> 8
			if r1 < 0 {
				r1 = 0
			} else if r1 > 0xffff {
				r1 = 0xffff
			}
			if g1 < 0 {
				g1 = 0
			} else if g1 > 0xffff {
				g1 = 0xffff
			}
			if b1 < 0 {
				b1 = 0
			} else if b1 > 0xffff {
				b1 = 0xffff
			}
			dst[x+1] = [3]uint16{uint16(r1), uint16(g1), uint16(b1)}
		}
		if x < sw {
			dst[x] = ycbcrToRGB16(yRow[x], cbRow[c], crRow[c])
		}
	default:
		_ = dst[sw-1]
		for x := range sw {
			ci := src.COffset(sr.Min.X+x, sr.Min.Y+sy)
			dst[x] = ycbcrToRGB16(yRow[x], src.Cb[ci], src.Cr[ci])
		}
	}
}

func scaleStripeOpaqueYCbCr(dst *image.RGBA, dr image.Rectangle, src *image.YCbCr, sr image.Rectangle, firstY, endY int, horizontal, vertical []catmullRomTap) {
	dw := len(horizontal)
	sw := sr.Dx()
	ringSlots := activeRingSlots(vertical, firstY, endY)
	buf := make([]rgb64, (ringSlots+1)*dw)
	ring := buf[:ringSlots*dw]
	hRow := buf[ringSlots*dw:]

	// Keep per-stripe scratch under 256 KiB even for ultra-wide panoramas.
	var srcRow [][3]uint16
	var colOffsets []int
	if sw <= 8192 {
		srcRow = make([][3]uint16, sw)
		needOffsets := sr.Min.X < 0 ||
			(src.SubsampleRatio != image.YCbCrSubsampleRatio444 &&
				src.SubsampleRatio != image.YCbCrSubsampleRatio440 &&
				src.SubsampleRatio != image.YCbCrSubsampleRatio422 &&
				src.SubsampleRatio != image.YCbCrSubsampleRatio420)
		if needOffsets {
			colOffsets = make([]int, sw)
			base := src.COffset(sr.Min.X, sr.Min.Y)
			for x := range sw {
				colOffsets[x] = src.COffset(sr.Min.X+x, sr.Min.Y) - base
			}
		}
	}

	syStart := vertical[firstY].first
	syEnd := vertical[endY-1].end()
	activeStart, activeEnd := firstY, firstY

	for sy := syStart; sy < syEnd; sy++ {
		for activeEnd < endY && vertical[activeEnd].first <= sy {
			activeEnd++
		}
		if activeStart < activeEnd {
			if srcRow != nil {
				decodeYCbCrRow(srcRow, src, sr, sy, colOffsets)
				for x := range dw {
					tap := &horizontal[x]
					ws := tap.weights
					s := srcRow[tap.first : tap.first+len(ws)]
					var r, g, b float64
					for i, w := range ws {
						p := s[i]
						r += float64(p[0]) * w
						g += float64(p[1]) * w
						b += float64(p[2]) * w
					}
					inv := tap.invTotalWeightFFFF
					hRow[x] = rgb64{r * inv, g * inv, b * inv}
				}
			} else {
				yRow := src.Y[src.YOffset(sr.Min.X, sr.Min.Y+sy):][:sw]
				for x := range dw {
					tap := &horizontal[x]
					ws := tap.weights
					var r, g, b float64
					for i, w := range ws {
						sx := tap.first + i
						ci := src.COffset(sr.Min.X+sx, sr.Min.Y+sy)
						p := ycbcrToRGB16(yRow[sx], src.Cb[ci], src.Cr[ci])
						r += float64(p[0]) * w
						g += float64(p[1]) * w
						b += float64(p[2]) * w
					}
					inv := tap.invTotalWeightFFFF
					hRow[x] = rgb64{r * inv, g * inv, b * inv}
				}
			}
			scatterRGB(ring, hRow, vertical, sy, activeStart, activeEnd, ringSlots, dw)
		}
		for activeStart < activeEnd && sy+1 >= vertical[activeStart].end() {
			row := ring[(activeStart%ringSlots)*dw:][:dw]
			finalizeRGB(dst, dr, row, activeStart, vertical[activeStart].invTotalWeight)
			activeStart++
		}
	}
}

func scaleStripeOpaqueRGBA(dst *image.RGBA, dr image.Rectangle, pix []byte, stride int, rect, sr image.Rectangle, firstY, endY int, horizontal, vertical []catmullRomTap) {
	dw := len(horizontal)
	sw := sr.Dx()
	ringSlots := activeRingSlots(vertical, firstY, endY)
	buf := make([]rgb64, (ringSlots+1)*dw)
	ring := buf[:ringSlots*dw]
	hRow := buf[ringSlots*dw:]

	syStart := vertical[firstY].first
	syEnd := vertical[endY-1].end()
	activeStart, activeEnd := firstY, firstY

	xOff := (sr.Min.X - rect.Min.X) * 4
	for sy := syStart; sy < syEnd; sy++ {
		for activeEnd < endY && vertical[activeEnd].first <= sy {
			activeEnd++
		}
		if activeStart < activeEnd {
			rowStart := (sr.Min.Y+sy-rect.Min.Y)*stride + xOff
			row := pix[rowStart : rowStart+4*sw]
			for x := range dw {
				tap := &horizontal[x]
				ws := tap.weights
				s := row[4*tap.first : 4*(tap.first+len(ws))]
				var r, g, b float64
				for i, w := range ws {
					j := 4 * i
					r += float64(s[j+0]) * w
					g += float64(s[j+1]) * w
					b += float64(s[j+2]) * w
				}
				inv := tap.invTotalWeightFF
				hRow[x] = rgb64{r * inv, g * inv, b * inv}
			}
			scatterRGB(ring, hRow, vertical, sy, activeStart, activeEnd, ringSlots, dw)
		}
		for activeStart < activeEnd && sy+1 >= vertical[activeStart].end() {
			row := ring[(activeStart%ringSlots)*dw:][:dw]
			finalizeRGB(dst, dr, row, activeStart, vertical[activeStart].invTotalWeight)
			activeStart++
		}
	}
}

func scaleStripeOpaqueGray(dst *image.RGBA, dr image.Rectangle, src *image.Gray, sr image.Rectangle, firstY, endY int, horizontal, vertical []catmullRomTap) {
	dw := len(horizontal)
	sw := sr.Dx()
	ringSlots := activeRingSlots(vertical, firstY, endY)
	buf := make([]rgb64, (ringSlots+1)*dw)
	ring := buf[:ringSlots*dw]
	hRow := buf[ringSlots*dw:]

	syStart := vertical[firstY].first
	syEnd := vertical[endY-1].end()
	activeStart, activeEnd := firstY, firstY

	for sy := syStart; sy < syEnd; sy++ {
		for activeEnd < endY && vertical[activeEnd].first <= sy {
			activeEnd++
		}
		if activeStart < activeEnd {
			rowStart := src.PixOffset(sr.Min.X, sr.Min.Y+sy)
			row := src.Pix[rowStart : rowStart+sw]
			for x := range dw {
				tap := &horizontal[x]
				ws := tap.weights
				s := row[tap.first : tap.first+len(ws)]
				var v float64
				for i, w := range ws {
					v += float64(s[i]) * w
				}
				g := v * tap.invTotalWeightFF
				hRow[x] = rgb64{g, g, g}
			}
			scatterRGB(ring, hRow, vertical, sy, activeStart, activeEnd, ringSlots, dw)
		}
		for activeStart < activeEnd && sy+1 >= vertical[activeStart].end() {
			row := ring[(activeStart%ringSlots)*dw:][:dw]
			finalizeRGB(dst, dr, row, activeStart, vertical[activeStart].invTotalWeight)
			activeStart++
		}
	}
}

func scaleStripeAlpha(dst *image.RGBA, dr image.Rectangle, src image.Image, sr image.Rectangle, op xdraw.Op, firstY, endY int, horizontal, vertical []catmullRomTap) {
	dw := len(horizontal)
	sw := sr.Dx()
	ringSlots := activeRingSlots(vertical, firstY, endY)
	buf := make([]rgba64, (ringSlots+1)*dw)
	ring := buf[:ringSlots*dw]
	hRow := buf[ringSlots*dw:]

	// Pre-convert one source row for NRGBA/generic formats so alpha
	// premultiplication or interface calls run once per source pixel instead
	// of once per horizontal tap (~4x fewer conversions), keeping per-stripe
	// scratch under 256 KiB.
	var srcRow [][4]uint16
	if _, isRGBA := src.(*image.RGBA); !isRGBA && sw <= 6144 {
		srcRow = make([][4]uint16, sw)
	}

	syStart := vertical[firstY].first
	syEnd := vertical[endY-1].end()
	activeStart, activeEnd := firstY, firstY

	for sy := syStart; sy < syEnd; sy++ {
		for activeEnd < endY && vertical[activeEnd].first <= sy {
			activeEnd++
		}
		if activeStart < activeEnd {
			switch s := src.(type) {
			case *image.RGBA:
				rowStart := s.PixOffset(sr.Min.X, sr.Min.Y+sy)
				row := s.Pix[rowStart : rowStart+4*sw]
				for x := range dw {
					tap := &horizontal[x]
					ws := tap.weights
					p := row[4*tap.first : 4*(tap.first+len(ws))]
					var r, g, b, a float64
					for i, w := range ws {
						j := 4 * i
						r += float64(p[j+0]) * w
						g += float64(p[j+1]) * w
						b += float64(p[j+2]) * w
						a += float64(p[j+3]) * w
					}
					inv := tap.invTotalWeightFF
					hRow[x] = rgba64{r * inv, g * inv, b * inv, a * inv}
				}
			case *image.NRGBA:
				rowStart := s.PixOffset(sr.Min.X, sr.Min.Y+sy)
				row := s.Pix[rowStart : rowStart+4*sw]
				if srcRow != nil {
					_ = srcRow[sw-1]
					for sx := range sw {
						j := 4 * sx
						au := uint32(row[j+3]) * 0x101
						srcRow[sx] = [4]uint16{
							uint16(uint32(row[j+0]) * au / 0xff),
							uint16(uint32(row[j+1]) * au / 0xff),
							uint16(uint32(row[j+2]) * au / 0xff),
							uint16(au),
						}
					}
					filterRowRGBA16(hRow, srcRow, horizontal)
				} else {
					for x := range dw {
						tap := &horizontal[x]
						ws := tap.weights
						p := row[4*tap.first : 4*(tap.first+len(ws))]
						var r, g, b, a float64
						for i, w := range ws {
							j := 4 * i
							au := uint32(p[j+3]) * 0x101
							r += float64(uint32(p[j+0])*au/0xff) * w
							g += float64(uint32(p[j+1])*au/0xff) * w
							b += float64(uint32(p[j+2])*au/0xff) * w
							a += float64(au) * w
						}
						inv := tap.invTotalWeightFFFF
						hRow[x] = rgba64{r * inv, g * inv, b * inv, a * inv}
					}
				}
			case image.RGBA64Image:
				if srcRow != nil {
					_ = srcRow[sw-1]
					for sx := range sw {
						c := s.RGBA64At(sr.Min.X+sx, sr.Min.Y+sy)
						srcRow[sx] = [4]uint16{c.R, c.G, c.B, c.A}
					}
					filterRowRGBA16(hRow, srcRow, horizontal)
				} else {
					for x := range dw {
						tap := &horizontal[x]
						ws := tap.weights
						var r, g, b, a float64
						for i, w := range ws {
							c := s.RGBA64At(sr.Min.X+tap.first+i, sr.Min.Y+sy)
							r += float64(c.R) * w
							g += float64(c.G) * w
							b += float64(c.B) * w
							a += float64(c.A) * w
						}
						inv := tap.invTotalWeightFFFF
						hRow[x] = rgba64{r * inv, g * inv, b * inv, a * inv}
					}
				}
			default:
				if srcRow != nil {
					_ = srcRow[sw-1]
					for sx := range sw {
						r, g, b, a := src.At(sr.Min.X+sx, sr.Min.Y+sy).RGBA()
						srcRow[sx] = [4]uint16{uint16(r), uint16(g), uint16(b), uint16(a)}
					}
					filterRowRGBA16(hRow, srcRow, horizontal)
				} else {
					for x := range dw {
						tap := &horizontal[x]
						ws := tap.weights
						var r, g, b, a float64
						for i, w := range ws {
							pr, pg, pb, pa := src.At(sr.Min.X+tap.first+i, sr.Min.Y+sy).RGBA()
							r += float64(pr) * w
							g += float64(pg) * w
							b += float64(pb) * w
							a += float64(pa) * w
						}
						inv := tap.invTotalWeightFFFF
						hRow[x] = rgba64{r * inv, g * inv, b * inv, a * inv}
					}
				}
			}
			scatterRGBA(ring, hRow, vertical, sy, activeStart, activeEnd, ringSlots, dw)
		}
		for activeStart < activeEnd && sy+1 >= vertical[activeStart].end() {
			row := ring[(activeStart%ringSlots)*dw:][:dw]
			finalizeRGBA(dst, dr, op, row, activeStart, vertical[activeStart].invTotalWeight)
			activeStart++
		}
	}
}

func filterRowRGBA16(hRow []rgba64, srcRow [][4]uint16, horizontal []catmullRomTap) {
	for x := range horizontal {
		tap := &horizontal[x]
		ws := tap.weights
		s := srcRow[tap.first : tap.first+len(ws)]
		var r, g, b, a float64
		for i, w := range ws {
			p := s[i]
			r += float64(p[0]) * w
			g += float64(p[1]) * w
			b += float64(p[2]) * w
			a += float64(p[3]) * w
		}
		inv := tap.invTotalWeightFFFF
		hRow[x] = rgba64{r * inv, g * inv, b * inv, a * inv}
	}
}
