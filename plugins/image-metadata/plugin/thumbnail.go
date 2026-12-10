package plugin

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"

	xdraw "golang.org/x/image/draw"
)

// JPEG qualities tried in order until a thumbnail fits its byte cap; when
// even the lowest does not fit, the edge shrinks by a quarter and the
// qualities are tried again.
var thumbnailQualities = []int{85, 75, 65, 55, 45, 35}

const minThumbnailEdge = 16

type thumbnail struct {
	data          []byte
	width, height int
}

// renderThumbnail returns an upright JPEG of img whose long edge is at most
// maxEdge (never upscaled) and whose size is at most maxBytes. Transparent
// pixels are flattened onto white.
func renderThumbnail(img image.Image, orientation, maxEdge, maxBytes int) (thumbnail, error) {
	b := img.Bounds()
	w, h := fit(b.Dx(), b.Dy(), maxEdge)
	return encodeRendition(flatten(img, w, h), orientation, maxBytes)
}

// renditions are an image's thumbnail and, when it has one, its preview,
// each with the reason it was skipped.
type renditions struct {
	thumbnail, preview       thumbnail
	thumbnailErr, previewErr error
	hasPreview               bool
}

// renderRenditions renders the thumbnail and, when wanted, the preview of
// img. The preview is resampled from the full image first and the thumbnail
// from that un-oriented preview buffer, so a 12-40 MP image is resampled
// only once. The thumbnail's size still follows the full image's bounds:
// fitting the rounded preview size again could be one pixel off. Its only
// error is ctx's, once the thumbnail is rendered.
func renderRenditions(ctx context.Context, img image.Image, orientation int, cfg pluginConfig) (renditions, error) {
	var r renditions
	b := img.Bounds()
	source := img
	sourceOpaque := opaque(img)
	var preview *image.RGBA
	if r.hasPreview = wantsPreview(img, cfg.ThumbnailMaxEdge); r.hasPreview {
		pw, ph := fit(b.Dx(), b.Dy(), previewMaxEdge)
		preview = flattenRendition(img, pw, ph, sourceOpaque, sourceOpaque)
		source = preview
	}
	tw, th := fit(b.Dx(), b.Dy(), cfg.ThumbnailMaxEdge)
	// A preview is already composited onto white. Keep the original
	// Catmull-Rom path for its thumbnail if the source had transparency.
	thumb := flattenRendition(source, tw, th, sourceOpaque || preview != nil, sourceOpaque)
	if preview == nil || ctx.Err() != nil {
		r.thumbnail, r.thumbnailErr = encodeRendition(thumb, orientation, cfg.ThumbnailMaxBytes)
		if preview != nil {
			return r, ctx.Err()
		}
		return r, nil
	}
	type previewEncoding struct {
		thumbnail thumbnail
		err       error
	}
	// The worker can publish its result even if cancellation ends the call.
	encoded := make(chan previewEncoding, 1)
	go func() {
		previewResult, err := encodeRenditionContext(ctx, preview, orientation, previewMaxBytes)
		encoded <- previewEncoding{previewResult, err}
	}()
	r.thumbnail, r.thumbnailErr = encodeRendition(thumb, orientation, cfg.ThumbnailMaxBytes)

	select {
	case <-ctx.Done():
		return r, ctx.Err()
	case result := <-encoded:
		if err := ctx.Err(); err != nil {
			return r, err
		}
		r.preview, r.previewErr = result.thumbnail, result.err
	}
	return r, nil
}

// encodeRendition encodes an already resampled rendition upright, lowering
// the JPEG quality and then the edge until it fits maxBytes.
func encodeRendition(scaled *image.RGBA, orientation, maxBytes int) (thumbnail, error) {
	return encodeRenditionContext(context.Background(), scaled, orientation, maxBytes)
}

func encodeRenditionContext(ctx context.Context, scaled *image.RGBA, orientation, maxBytes int) (thumbnail, error) {
	w, h := scaled.Bounds().Dx(), scaled.Bounds().Dy()
	for {
		if err := ctx.Err(); err != nil {
			return thumbnail{}, err
		}
		upright := orient(scaled, orientation)
		for _, q := range thumbnailQualities {
			if err := ctx.Err(); err != nil {
				return thumbnail{}, err
			}
			var buf bytes.Buffer
			if err := jpeg.Encode(&buf, upright, &jpeg.Options{Quality: q}); err != nil {
				return thumbnail{}, fmt.Errorf("the thumbnail cannot be encoded: %v", err)
			}
			if buf.Len() <= maxBytes {
				ub := upright.Bounds()
				return thumbnail{data: buf.Bytes(), width: ub.Dx(), height: ub.Dy()}, nil
			}
		}
		if err := ctx.Err(); err != nil {
			return thumbnail{}, err
		}
		edge := max(w, h) * 3 / 4
		if edge < minThumbnailEdge {
			return thumbnail{}, fmt.Errorf("no thumbnail fits in %d bytes", maxBytes)
		}
		// Later rounds shrink the previous rendition, not the full image.
		w, h = fit(w, h, edge)
		scaled = flatten(scaled, w, h)
	}
}

// fit scales w x h down so its long edge is at most edge, keeping the aspect
// ratio; it never scales up.
func fit(w, h, edge int) (int, int) {
	if w <= edge && h <= edge {
		return w, h
	}
	if w >= h {
		return edge, max(1, (h*edge+w/2)/w)
	}
	return max(1, (w*edge+h/2)/h), edge
}

// flatten draws img onto an opaque white w x h canvas, resampling with
// Catmull-Rom when the size changes. An image that cannot hold transparency,
// or holds none, is drawn directly: compositing it over white changes nothing.
func flatten(img image.Image, w, h int) *image.RGBA {
	isOpaque := opaque(img)
	return flattenRendition(img, w, h, isOpaque, isOpaque)
}

func flattenRendition(img image.Image, w, h int, isOpaque, allowBox bool) *image.RGBA {
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	op := xdraw.Src
	if !isOpaque {
		xdraw.Draw(dst, dst.Bounds(), image.NewUniform(color.White), image.Point{}, xdraw.Src)
		op = xdraw.Over
	}
	b := img.Bounds()
	if b.Dx() == w && b.Dy() == h {
		xdraw.Draw(dst, dst.Bounds(), img, b.Min, op)
	} else if !allowBox || !scaleOpaqueBoxes(dst, img) {
		scaleCatmullRom(dst, img, op, isOpaque)
	}
	return dst
}

// opaque reports whether every pixel of img is fully opaque: always for the
// models without alpha, otherwise as the image itself reports it.
func opaque(img image.Image) bool {
	switch img := img.(type) {
	case *image.YCbCr, *image.Gray, *image.Gray16, *image.CMYK:
		return true
	case interface{ Opaque() bool }:
		return img.Opaque()
	}
	return false
}

// orient applies an EXIF orientation (1-8) so the result displays upright:
// 2 mirrors horizontally, 3 rotates 180°, 4 mirrors vertically, 5 transposes,
// 6 rotates 90° clockwise, 7 transverses and 8 rotates 90° counter-clockwise.
// The orientation is resolved once into the source pixel of the destination
// origin and the source steps of one destination column and row, so the
// copy loop does not branch on it per pixel.
func orient(src *image.RGBA, orientation int) *image.RGBA {
	if orientation < 2 || orientation > 8 {
		return src
	}
	sb := src.Bounds()
	w, h := sb.Dx(), sb.Dy()
	dw, dh := w, h
	if orientation >= 5 {
		dw, dh = h, w
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	if w == 0 || h == 0 {
		return dst
	}
	// at is the Pix offset of stored pixel (x, y), relative to sb.Min.
	at := func(x, y int) int { return src.PixOffset(sb.Min.X+x, sb.Min.Y+y) }
	right, down := 4, src.Stride
	var origin, stepX, stepY int
	switch orientation {
	case 2:
		origin, stepX, stepY = at(w-1, 0), -right, down
	case 3:
		origin, stepX, stepY = at(w-1, h-1), -right, -down
	case 4:
		origin, stepX, stepY = at(0, h-1), right, -down
	case 5:
		origin, stepX, stepY = at(0, 0), down, right
	case 6:
		origin, stepX, stepY = at(0, h-1), -down, right
	case 7:
		origin, stepX, stepY = at(w-1, h-1), -down, -right
	case 8:
		origin, stepX, stepY = at(w-1, 0), down, -right
	}
	for y := range dh {
		row := dst.Pix[y*dst.Stride:][:4*dw]
		si := origin + y*stepY
		if stepX == right {
			copy(row, src.Pix[si:si+4*dw])
			continue
		}
		for di := 0; di < len(row); di += 4 {
			s := src.Pix[si : si+4 : si+4]
			d := row[di : di+4 : di+4]
			d[0], d[1], d[2], d[3] = s[0], s[1], s[2], s[3]
			si += stepX
		}
	}
	return dst
}
