package plugin

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"io"
	"sync"
)

// Bounds of the container walks. Every length read from the file is checked
// against the bytes that remain, so truncated or hostile input stops a walk
// instead of reading out of range.
const (
	maxContainerSegments = 4096
	maxXMPBytes          = 1 << 20
	maxPNGTextBytes      = 64 << 10
)

const (
	exifPrefix      = "Exif\x00\x00"
	xmpPrefix       = "http://ns.adobe.com/xap/1.0/\x00"
	photoshopPrefix = "Photoshop 3.0\x00"
	pngSignature    = "\x89PNG\r\n\x1a\n"
	pngXMPKeyword   = "XML:com.adobe.xmp"
)

// Four-byte container chunk and resource tags as big-endian uint32 values.
const (
	tag8BIM      uint32 = '8'<<24 | 'B'<<16 | 'I'<<8 | 'M'
	pngChunkIEND uint32 = 'I'<<24 | 'E'<<16 | 'N'<<8 | 'D'
	pngChunkEXIf uint32 = 'e'<<24 | 'X'<<16 | 'I'<<8 | 'f'
	pngChunkTEXt uint32 = 't'<<24 | 'E'<<16 | 'X'<<8 | 't'
	pngChunkZTXt uint32 = 'z'<<24 | 'T'<<16 | 'X'<<8 | 't'
	pngChunkITXt uint32 = 'i'<<24 | 'T'<<16 | 'X'<<8 | 't'
	webpTagRIFF  uint32 = 'R'<<24 | 'I'<<16 | 'F'<<8 | 'F'
	webpTagWEBP  uint32 = 'W'<<24 | 'E'<<16 | 'B'<<8 | 'P'
	webpTagEXIF  uint32 = 'E'<<24 | 'X'<<16 | 'I'<<8 | 'F'
	webpTagXMP   uint32 = 'X'<<24 | 'M'<<16 | 'P'<<8 | ' '
)

const pngTextKeyCount = 5

// rawMetadata holds the metadata blocks found in an image file, still encoded.
type rawMetadata struct {
	exif    []byte // TIFF structure
	iptc    []byte // IPTC IIM datasets
	xmp     []byte // XMP packet
	pngText map[string]string
}

func hasPrefixString(b []byte, prefix string) bool {
	return len(b) >= len(prefix) && string(b[:len(prefix)]) == prefix
}

func trimPrefixString(b []byte, prefix string) []byte {
	if hasPrefixString(b, prefix) {
		return b[len(prefix):]
	}
	return b
}

func cutByte(b []byte, sep byte) (before, after []byte, found bool) {
	if i := bytes.IndexByte(b, sep); i >= 0 {
		return b[:i], b[i+1:], true
	}
	return b, nil, false
}

// matchPNGTextKey matches the PNG text keywords this plugin reads (PNG 3rd
// edition, section 11.3.4.2) and returns the canonical constant string without
// allocating from key.
func matchPNGTextKey(key []byte) (string, bool) {
	switch string(key) {
	case "Title":
		return "Title", true
	case "Description":
		return "Description", true
	case "Author":
		return "Author", true
	case "Copyright":
		return "Copyright", true
	case "Creation Time":
		return "Creation Time", true
	}
	return "", false
}

func collectRaw(data []byte, format string) rawMetadata {
	switch format {
	case "jpeg":
		return jpegMetadata(data)
	case "png":
		return pngMetadata(data)
	case "webp":
		return webpMetadata(data)
	}
	return rawMetadata{}
}

// jpegMetadata walks the marker segments before the first scan and keeps the
// first EXIF, XMP and IPTC (Photoshop IRB 0x0404) blocks.
func jpegMetadata(data []byte) rawMetadata {
	var raw rawMetadata
	if len(data) < 4 || data[0] != 0xff || data[1] != 0xd8 {
		return raw
	}
	pos := 2
	for n := 0; n < maxContainerSegments && pos+4 <= len(data); n++ {
		if data[pos] != 0xff {
			return raw
		}
		marker := data[pos+1]
		if marker == 0xff { // fill byte
			pos++
			continue
		}
		if marker == 0xd9 || marker == 0xda { // EOI or start of scan: no metadata follows
			return raw
		}
		if marker == 0x01 || (marker >= 0xd0 && marker <= 0xd7) { // standalone markers
			pos += 2
			continue
		}
		length := int(binary.BigEndian.Uint16(data[pos+2:]))
		if length < 2 || pos+2+length > len(data) {
			return raw
		}
		payload := data[pos+4 : pos+2+length]
		pos += 2 + length
		switch marker {
		case 0xe1:
			if raw.exif == nil && hasPrefixString(payload, exifPrefix) {
				raw.exif = payload[len(exifPrefix):]
			} else if raw.xmp == nil && hasPrefixString(payload, xmpPrefix) {
				raw.xmp = payload[len(xmpPrefix):]
			}
		case 0xed:
			if raw.iptc == nil && hasPrefixString(payload, photoshopPrefix) {
				raw.iptc = photoshopIPTC(payload[len(photoshopPrefix):])
			}
		}
		if raw.exif != nil && raw.xmp != nil && raw.iptc != nil {
			return raw
		}
	}
	return raw
}

// photoshopIPTC returns the IPTC-NAA record (resource 0x0404) of a sequence
// of Photoshop image resource blocks.
func photoshopIPTC(b []byte) []byte {
	pos := 0
	for n := 0; n < maxContainerSegments && pos+7 <= len(b); n++ {
		if binary.BigEndian.Uint32(b[pos:]) != tag8BIM {
			return nil
		}
		id := binary.BigEndian.Uint16(b[pos+4:])
		name := 1 + int(b[pos+6]) // Pascal string, padded to an even length
		name += name & 1
		pos += 6 + name
		if pos+4 > len(b) {
			return nil
		}
		size := int64(binary.BigEndian.Uint32(b[pos:]))
		pos += 4
		if size > int64(len(b)-pos) {
			return nil
		}
		if id == 0x0404 {
			return b[pos : pos+int(size)]
		}
		pos += int(size + (size & 1))
	}
	return nil
}

// pngMetadata walks the chunks and keeps eXIf, the XMP iTXt chunk and the
// standard text keywords from tEXt, zTXt and iTXt.
func pngMetadata(data []byte) rawMetadata {
	var raw rawMetadata
	if !hasPrefixString(data, pngSignature) {
		return raw
	}
	pos := len(pngSignature)
	for n := 0; n < maxContainerSegments && pos+12 <= len(data); n++ {
		length := int64(binary.BigEndian.Uint32(data[pos:]))
		kind := binary.BigEndian.Uint32(data[pos+4:])
		if length > int64(len(data)-pos-12) {
			return raw
		}
		payload := data[pos+8 : pos+8+int(length)]
		pos += 12 + int(length)
		switch kind {
		case pngChunkIEND:
			return raw
		case pngChunkEXIf:
			if raw.exif == nil {
				raw.exif = trimPrefixString(payload, exifPrefix)
			}
		case pngChunkTEXt:
			if keyBytes, value, ok := cutByte(payload, 0); ok && len(value) <= maxPNGTextBytes {
				if key, ok := matchPNGTextKey(keyBytes); ok && !raw.hasPNGText(key) {
					raw.setPNGText(key, decodeText(value))
				}
			}
		case pngChunkZTXt:
			if keyBytes, rest, ok := cutByte(payload, 0); ok && len(rest) > 0 && rest[0] == 0 {
				if key, ok := matchPNGTextKey(keyBytes); ok && !raw.hasPNGText(key) {
					if value, ok := inflateText(rest[1:], maxPNGTextBytes); ok {
						raw.setPNGText(key, value)
					}
				}
			}
		case pngChunkITXt:
			raw.addITXt(payload)
		}
		if raw.exif != nil && raw.xmp != nil && len(raw.pngText) == pngTextKeyCount {
			return raw
		}
	}
	return raw
}

func (raw *rawMetadata) hasPNGText(key string) bool {
	if raw.pngText == nil {
		return false
	}
	_, seen := raw.pngText[key]
	return seen
}

func (raw *rawMetadata) setPNGText(key, value string) {
	if raw.pngText == nil {
		raw.pngText = make(map[string]string, pngTextKeyCount)
	}
	raw.pngText[key] = value
}

// addITXt reads keyword, compression flag and method, language tag,
// translated keyword, then UTF-8 text.
func (raw *rawMetadata) addITXt(payload []byte) {
	keyBytes, rest, ok := cutByte(payload, 0)
	if !ok || len(rest) < 2 {
		return
	}
	// Only the first chunk of each key is kept: match the key before scanning
	// the remaining fields or inflating, so unknown/repeated chunks do no work.
	isXMP := string(keyBytes) == pngXMPKeyword
	var key string
	if isXMP {
		if raw.xmp != nil {
			return
		}
	} else {
		key, ok = matchPNGTextKey(keyBytes)
		if !ok || raw.hasPNGText(key) {
			return
		}
	}
	compressed, method := rest[0], rest[1]
	_, rest, ok = cutByte(rest[2:], 0) // language tag
	if !ok {
		return
	}
	_, text, ok := cutByte(rest, 0) // translated keyword
	if !ok {
		return
	}
	if compressed == 1 {
		if method != 0 {
			return
		}
		if isXMP {
			if out, ok := inflate(text, maxXMPBytes); ok {
				raw.xmp = out
			}
			return
		}
		if value, ok := inflateText(text, maxPNGTextBytes); ok {
			raw.setPNGText(key, value)
		}
		return
	}
	if isXMP {
		if int64(len(text)) <= maxXMPBytes {
			raw.xmp = text
		}
		return
	}
	if len(text) <= maxPNGTextBytes {
		raw.setPNGText(key, decodeText(text))
	}
}

type pooledZlib struct {
	br  bytes.Reader
	zr  io.ReadCloser
	buf []byte
}

var zlibPool = sync.Pool{
	New: func() any {
		return &pooledZlib{}
	},
}

func (p *pooledZlib) reset(b []byte) error {
	p.br.Reset(b)
	if p.zr == nil {
		r, err := zlib.NewReader(&p.br)
		if err != nil {
			return err
		}
		p.zr = r
		return nil
	}
	return p.zr.(zlib.Resetter).Reset(&p.br, nil)
}

func (p *pooledZlib) release() {
	p.br.Reset(nil)
	if cap(p.buf) > maxPNGTextBytes+1 {
		p.buf = nil
	}
	if p.zr != nil {
		zlibPool.Put(p)
	}
}

func readZlibLimited(r io.Reader, buf []byte, limit int64) ([]byte, bool) {
	buf = buf[:0]
	for {
		if len(buf) == cap(buf) {
			if int64(len(buf)) > limit {
				return nil, false
			}
			nextCap := max(cap(buf)*2, 512)
			if int64(nextCap) > limit+1 {
				nextCap = int(limit + 1)
			}
			grown := make([]byte, len(buf), nextCap)
			copy(grown, buf)
			buf = grown
		}
		maxRead := cap(buf)
		if int64(maxRead) > limit+1 {
			maxRead = int(limit + 1)
		}
		n, err := r.Read(buf[len(buf):maxRead])
		buf = buf[:len(buf)+n]
		if int64(len(buf)) > limit {
			return nil, false
		}
		if err == io.EOF {
			return buf, true
		}
		if err != nil {
			return nil, false
		}
	}
}

// inflate decompresses zlib data into an owned slice, refusing output beyond
// limit bytes.
func inflate(b []byte, limit int64) ([]byte, bool) {
	p := zlibPool.Get().(*pooledZlib)
	defer p.release()
	if err := p.reset(b); err != nil {
		return nil, false
	}
	decompressed, ok := readZlibLimited(p.zr, p.buf, limit)
	if !ok {
		return nil, false
	}
	_ = p.zr.Close()
	p.buf = decompressed[:0]
	if len(decompressed) == 0 {
		return []byte{}, true
	}
	out := make([]byte, len(decompressed))
	copy(out, decompressed)
	return out, true
}

// inflateText decompresses zlib text data into a pooled scratch buffer and
// decodes it to a string before releasing the buffer, refusing output beyond
// limit bytes.
func inflateText(b []byte, limit int64) (string, bool) {
	p := zlibPool.Get().(*pooledZlib)
	defer p.release()
	if err := p.reset(b); err != nil {
		return "", false
	}
	out, ok := readZlibLimited(p.zr, p.buf, limit)
	if !ok {
		return "", false
	}
	_ = p.zr.Close()
	p.buf = out[:0]
	return decodeText(out), true
}

// webpMetadata walks the RIFF chunks of an extended WebP file for its EXIF
// and XMP chunks.
func webpMetadata(data []byte) rawMetadata {
	var raw rawMetadata
	if len(data) < 12 || binary.BigEndian.Uint32(data[0:4]) != webpTagRIFF || binary.BigEndian.Uint32(data[8:12]) != webpTagWEBP {
		return raw
	}
	pos := 12
	for n := 0; n < maxContainerSegments && pos+8 <= len(data); n++ {
		kind := binary.BigEndian.Uint32(data[pos:])
		size := int64(binary.LittleEndian.Uint32(data[pos+4:]))
		if size > int64(len(data)-pos-8) {
			return raw
		}
		payload := data[pos+8 : pos+8+int(size)]
		pos += 8 + int(size+(size&1))
		switch kind {
		case webpTagEXIF:
			if raw.exif == nil {
				raw.exif = trimPrefixString(payload, exifPrefix)
			}
		case webpTagXMP:
			if raw.xmp == nil && size <= maxXMPBytes {
				raw.xmp = payload
			}
		}
		if raw.exif != nil && raw.xmp != nil {
			return raw
		}
	}
	return raw
}
