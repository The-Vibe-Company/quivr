package plugin

import (
	"image"
	"sync"

	xdraw "golang.org/x/image/draw"
)

type scaleSize struct{ dw, dh, sw, sh int }

type renditionScaler struct {
	size   scaleSize
	scaler xdraw.Scaler
	busy   sync.Mutex
}

var renditionScalers struct {
	sync.Mutex
	recent [4]*renditionScaler
}

func scaleRendition(dst *image.RGBA, src image.Image, op xdraw.Op) {
	if op == xdraw.Src && scaleOpaqueBoxes(dst, src) {
		return
	}
	dr, sr := dst.Bounds(), src.Bounds()
	size := scaleSize{dr.Dx(), dr.Dy(), sr.Dx(), sr.Dy()}
	// x/image uses 32 bytes of scratch per destination column and source
	// row. Reuse at most four moderate-sized scalers. Large renditions
	// continue to use request-local scratch.
	if size.dw*size.sh > 384<<10 || max(size.sw, size.sh) > 1024 {
		xdraw.CatmullRom.Scale(dst, dr, src, sr, op, nil)
		return
	}
	scaler := cachedRenditionScaler(size)
	// A busy scaler keeps its scratch for its current caller. Use the
	// direct path for concurrent calls rather than queueing large images.
	if !scaler.busy.TryLock() {
		xdraw.CatmullRom.Scale(dst, dr, src, sr, op, nil)
		return
	}
	defer scaler.busy.Unlock()
	scaler.scaler.Scale(dst, dr, src, sr, op, nil)
}

func cachedRenditionScaler(size scaleSize) *renditionScaler {
	renditionScalers.Lock()
	defer renditionScalers.Unlock()
	recent := renditionScalers.recent[:]
	for i, s := range recent {
		if s != nil && s.size == size {
			copy(recent[1:i+1], recent[:i])
			recent[0] = s
			return s
		}
	}
	s := &renditionScaler{size: size, scaler: xdraw.CatmullRom.NewScaler(size.dw, size.dh, size.sw, size.sh)}
	copy(recent[1:], recent)
	recent[0] = s
	return s
}
