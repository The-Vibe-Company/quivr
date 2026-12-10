package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"image"
	"image/draw"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"math"
	"sync"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

const (
	maxImageDimension = 16384
	maxImagePixels    = 64_000_000

	pngSignatureUint64 uint64 = 0x89504e470d0a1a0a
	pngChunkIHDR       uint32 = 'I'<<24 | 'H'<<16 | 'D'<<8 | 'R'
	pngChunkTEXT       uint32 = 't'<<24 | 'E'<<16 | 'X'<<8 | 't'
	pngChunkIEND       uint32 = 'I'<<24 | 'E'<<16 | 'N'<<8 | 'D'
	pngIHDRMinLen             = 33 // 8-byte signature + 4 len + 4 type + 13 IHDR + 4 CRC
	maxPNGTextChunks          = 16
	maxPNGTextChunkLen        = 4096

	// Bound pooled encoder row buffers, output scratch buffers, and pixel
	// conversion buffers so unusually large crops cannot retain multi-megabyte
	// backing arrays in sync.Pool.
	maxPooledPNGWidth      = 4096
	maxPooledPNGBufCap     = 1 << 20
	maxPooledScratchPixCap = 2 << 20
)

type subImager interface {
	SubImage(r image.Rectangle) image.Image
}

type pngEncoderBufferPool struct {
	pool sync.Pool
}

func (p *pngEncoderBufferPool) Get() *png.EncoderBuffer {
	if v := p.pool.Get(); v != nil {
		return v.(*png.EncoderBuffer)
	}
	return nil
}

func (p *pngEncoderBufferPool) Put(b *png.EncoderBuffer) {
	if b != nil {
		p.pool.Put(b)
	}
}

var (
	cropPNGBufferPool = &pngEncoderBufferPool{}
	cropPNGEncoder    = png.Encoder{
		CompressionLevel: png.BestSpeed,
		BufferPool:       cropPNGBufferPool,
	}
	cropPNGEncoderUnpooled = png.Encoder{
		CompressionLevel: png.BestSpeed,
	}
	cropPNGOutPool = sync.Pool{
		New: func() any {
			return new(bytes.Buffer)
		},
	}
	cropScratchPixPool sync.Pool
)

func acquireScratchPix(w, h int) (*[]byte, bool) {
	if w <= 0 || h <= 0 || int64(w) > (maxPooledScratchPixCap/4)/int64(h) {
		return nil, false
	}
	size := w * h * 4
	if v := cropScratchPixPool.Get(); v != nil {
		bp := v.(*[]byte)
		if cap(*bp) >= size {
			*bp = (*bp)[:size]
			return bp, true
		}
	}
	b := make([]byte, size)
	return &b, true
}

func releaseScratchPix(bp *[]byte, pooled bool) {
	if pooled && bp != nil && cap(*bp) <= maxPooledScratchPixCap {
		cropScratchPixPool.Put(bp)
	}
}

type decodedImage struct {
	img        image.Image
	width      int
	height     int
	format     string
	mediaType  string
	textChunks map[string]string
}

type plannedRegion struct {
	region quivrplugin.ImageRegion
	rect   image.Rectangle
}

func decodeImage(data []byte, mediaType string) (decodedImage, error) {
	if len(data) == 0 {
		return decodedImage{}, quivrplugin.TerminalIngestError("invalid_image", "image payload is empty")
	}
	var img image.Image
	var format string
	if w, h, ok := parsePNGDimensions(data); ok {
		if w > maxImageDimension || h > maxImageDimension || int64(w)*int64(h) > maxImagePixels {
			return decodedImage{}, quivrplugin.TerminalIngestError("image_too_large", "image dimensions exceed the decoded pixel limit")
		}
		var r bytes.Reader
		r.Reset(data)
		var err error
		img, err = png.Decode(&r)
		if err != nil {
			return decodedImage{}, quivrplugin.TerminalIngestError("invalid_image", "cannot decode image bytes")
		}
		format = "png"
	} else {
		var r bytes.Reader
		r.Reset(data)
		cfg, _, err := image.DecodeConfig(&r)
		if err != nil {
			return decodedImage{}, quivrplugin.TerminalIngestError("invalid_image", "cannot decode image header")
		}
		if cfg.Width < 1 || cfg.Height < 1 {
			return decodedImage{}, quivrplugin.TerminalIngestError("invalid_image", "image dimensions must be positive")
		}
		if cfg.Width > maxImageDimension || cfg.Height > maxImageDimension || int64(cfg.Width)*int64(cfg.Height) > maxImagePixels {
			return decodedImage{}, quivrplugin.TerminalIngestError("image_too_large", "image dimensions exceed the decoded pixel limit")
		}
		r.Reset(data)
		img, format, err = image.Decode(&r)
		if err != nil {
			return decodedImage{}, quivrplugin.TerminalIngestError("invalid_image", "cannot decode image bytes")
		}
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
		out.textChunks = parsePNGTextChunks(data)
	}
	return out, nil
}

// parsePNGDimensions validates a PNG signature and IHDR chunk directly over
// data without allocating a decoder or buffered reader. It returns ok=false for
// non-PNG payloads or any malformed/unsupported IHDR so callers can fall back
// to image.DecodeConfig.
func parsePNGDimensions(data []byte) (int, int, bool) {
	if len(data) < pngIHDRMinLen {
		return 0, 0, false
	}
	if binary.BigEndian.Uint64(data[0:8]) != pngSignatureUint64 {
		return 0, 0, false
	}
	if binary.BigEndian.Uint32(data[8:12]) != 13 || binary.BigEndian.Uint32(data[12:16]) != pngChunkIHDR {
		return 0, 0, false
	}
	if data[26] != 0 || data[27] != 0 || (data[28] != 0 && data[28] != 1) {
		return 0, 0, false
	}
	if !validPNGDepthColorType(data[24], data[25]) {
		return 0, 0, false
	}
	w := int32(binary.BigEndian.Uint32(data[16:20]))
	h := int32(binary.BigEndian.Uint32(data[20:24]))
	if w <= 0 || h <= 0 {
		return 0, 0, false
	}
	if int64(w)*int64(h) > math.MaxInt/8 {
		return 0, 0, false
	}
	if crc32.ChecksumIEEE(data[12:29]) != binary.BigEndian.Uint32(data[29:33]) {
		return 0, 0, false
	}
	return int(w), int(h), true
}

func validPNGDepthColorType(depth, colorType byte) bool {
	switch depth {
	case 1, 2, 4:
		return colorType == 0 || colorType == 3
	case 8:
		return colorType == 0 || colorType == 2 || colorType == 3 || colorType == 4 || colorType == 6
	case 16:
		return colorType == 0 || colorType == 2 || colorType == 4 || colorType == 6
	default:
		return false
	}
}

// parsePNGTextChunks extracts standard uncompressed PNG tEXt metadata chunks
// (for example Title, Description, Keywords).
func parsePNGTextChunks(data []byte) map[string]string {
	if len(data) < 8 || binary.BigEndian.Uint64(data[:8]) != pngSignatureUint64 {
		return nil
	}
	var chunks map[string]string
	pos := 8
	for len(data)-pos >= 12 && len(chunks) < maxPNGTextChunks {
		hdr := data[pos : pos+8]
		length := binary.BigEndian.Uint32(hdr[0:4])
		chunkType := binary.BigEndian.Uint32(hdr[4:8])
		pos += 8
		if uint64(length) > uint64(len(data)-pos-4) {
			break
		}
		payloadEnd := pos + int(length)
		payload := data[pos:payloadEnd]
		pos = payloadEnd + 4 // payload + CRC
		if chunkType == pngChunkTEXT && length <= maxPNGTextChunkLen {
			if nul := bytes.IndexByte(payload, 0); nul > 0 && nul < len(payload)-1 {
				kb := bytes.TrimSpace(payload[:nul])
				vb := bytes.TrimSpace(payload[nul+1:])
				if len(kb) > 0 && len(vb) > 0 && utf8.Valid(kb) && utf8.Valid(vb) && bytes.IndexByte(vb, 0) < 0 {
					if chunks == nil {
						chunks = make(map[string]string)
					}
					chunks[string(kb)] = string(vb)
				}
			}
		}
		if chunkType == pngChunkIEND {
			break
		}
	}
	return chunks
}

func planRegions(width, height int, cfg pluginConfig) []plannedRegion {
	full := plannedRegion{
		region: quivrplugin.ImageRegion{
			CoordinateSystem: "normalized_bbox",
			X:                0,
			Y:                0,
			Width:            1,
			Height:           1,
			ImageWidth:       width,
			ImageHeight:      height,
			Label:            "full",
		},
		rect: image.Rect(0, 0, width, height),
	}
	if cfg.RegionMode != "grid" || (cfg.GridRows <= 1 && cfg.GridCols <= 1) {
		return []plannedRegion{full}
	}
	out := make([]plannedRegion, 0, 1+cfg.GridRows*cfg.GridCols)
	out = append(out, full)
	for r := 0; r < cfg.GridRows; r++ {
		y0 := (r * height) / cfg.GridRows
		y1 := ((r + 1) * height) / cfg.GridRows
		if y1 <= y0 {
			continue
		}
		ny := round6(float64(y0) / float64(height))
		nh := clampSpan(ny, round6(float64(y1-y0)/float64(height)))
		if nh <= 0 {
			continue
		}
		for c := 0; c < cfg.GridCols; c++ {
			x0 := (c * width) / cfg.GridCols
			x1 := ((c + 1) * width) / cfg.GridCols
			if x1 <= x0 {
				continue
			}
			nx := round6(float64(x0) / float64(width))
			nw := clampSpan(nx, round6(float64(x1-x0)/float64(width)))
			if nw <= 0 {
				continue
			}
			out = append(out, plannedRegion{
				region: quivrplugin.ImageRegion{
					CoordinateSystem: "normalized_bbox",
					X:                nx,
					Y:                ny,
					Width:            nw,
					Height:           nh,
					ImageWidth:       width,
					ImageHeight:      height,
					Label:            fmt.Sprintf("grid:%d,%d", r, c),
				},
				rect: image.Rect(x0, y0, x1, y1),
			})
		}
	}
	return out
}

func clampSpan(origin, span float64) float64 {
	if origin+span > 1 {
		span = round6(1 - origin)
		for origin+span > 1 && span > 0 {
			span = math.Nextafter(span, 0)
		}
	}
	return span
}

func cropToPNG(img image.Image, rect image.Rectangle) ([]byte, error) {
	if img == nil {
		return nil, nil
	}
	b := img.Bounds()
	shifted := rect.Add(b.Min).Intersect(b)
	if shifted.Empty() {
		shifted = b
	}

	var cropped image.Image
	var scratchPix *[]byte
	var scratchPooled bool
	defer func() {
		releaseScratchPix(scratchPix, scratchPooled)
	}()

	switch src := img.(type) {
	case *image.YCbCr, *image.CMYK:
		// image/png encodes YCbCr and CMYK through its 16-bit fallback path
		// (6 bytes/px + per-pixel interface boxing). Drawing into image.RGBA
		// uses draw.Draw's specialized fast paths and encodes as 8-bit RGB PNG.
		w, h := shifted.Dx(), shifted.Dy()
		var dst *image.RGBA
		if scratchPix, scratchPooled = acquireScratchPix(w, h); scratchPooled {
			dst = &image.RGBA{Pix: *scratchPix, Stride: w * 4, Rect: image.Rect(0, 0, w, h)}
		} else {
			dst = image.NewRGBA(image.Rect(0, 0, w, h))
		}
		draw.Draw(dst, dst.Bounds(), img, shifted.Min, draw.Src)
		cropped = dst
	case subImager:
		if shifted == b {
			cropped = img
		} else if sub := src.SubImage(shifted); sub != nil && sub.Bounds() == shifted && !sub.Bounds().Empty() {
			cropped = sub
		}
	}
	if cropped == nil {
		w, h := shifted.Dx(), shifted.Dy()
		var dst *image.NRGBA
		if scratchPix, scratchPooled = acquireScratchPix(w, h); scratchPooled {
			dst = &image.NRGBA{Pix: *scratchPix, Stride: w * 4, Rect: image.Rect(0, 0, w, h)}
		} else {
			dst = image.NewNRGBA(image.Rect(0, 0, w, h))
		}
		draw.Draw(dst, dst.Bounds(), img, shifted.Min, draw.Src)
		cropped = dst
	}

	return encodeCropPNG(cropped)
}

func encodeCropPNG(m image.Image) ([]byte, error) {
	buf := cropPNGOutPool.Get().(*bytes.Buffer)
	buf.Reset()
	putBack := true
	defer func() {
		if putBack && buf.Cap() <= maxPooledPNGBufCap {
			buf.Reset()
			cropPNGOutPool.Put(buf)
		}
	}()

	enc := &cropPNGEncoder
	if m.Bounds().Dx() > maxPooledPNGWidth {
		enc = &cropPNGEncoderUnpooled
	}
	if err := enc.Encode(buf, m); err != nil {
		return nil, err
	}
	raw := buf.Bytes()
	if buf.Cap() > maxPooledPNGBufCap {
		putBack = false
		if cap(raw) <= len(raw)+len(raw)/2 {
			return raw[:len(raw):len(raw)], nil
		}
		return bytes.Clone(raw), nil
	}
	return bytes.Clone(raw), nil
}

func round6(v float64) float64 {
	return math.Round(v*1e6) / 1e6
}
