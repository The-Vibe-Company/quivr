package plugin

import (
	"encoding/binary"
	"math"
)

// Bounds of the TIFF walk: an IFD lists at most maxIFDEntries entries, and a
// value larger than maxEXIFValueBytes is ignored.
const (
	maxIFDEntries     = 512
	maxEXIFValueBytes = 64 << 10
)

// TIFF and EXIF tags this plugin reads (EXIF 2.32 / CIPA DC-008).
const (
	tagImageDescription   = 0x010e
	tagMake               = 0x010f
	tagModel              = 0x0110
	tagOrientation        = 0x0112
	tagDateTime           = 0x0132
	tagArtist             = 0x013b
	tagCopyright          = 0x8298
	tagExifIFD            = 0x8769
	tagExposureTime       = 0x829a
	tagFNumber            = 0x829d
	tagISO                = 0x8827
	tagDateTimeOriginal   = 0x9003
	tagOffsetTimeOriginal = 0x9011
	tagFocalLength        = 0x920a
	tagLensModel          = 0xa434
)

// Per-IFD bitmasks for stack-allocated duplicate-tag deduplication.
const (
	ifd0BitImageDescription uint8 = 1 << iota
	ifd0BitMake
	ifd0BitModel
	ifd0BitOrientation
	ifd0BitDateTime
	ifd0BitArtist
	ifd0BitCopyright
	ifd0BitExifIFD
	ifd0AllBits uint8 = 0xff
)

const (
	exifBitExposureTime uint8 = 1 << iota
	exifBitFNumber
	exifBitISO
	exifBitDateTimeOriginal
	exifBitOffsetTimeOriginal
	exifBitFocalLength
	exifBitLensModel
	exifAllBits uint8 = (1 << 7) - 1
)

var tiffTypeSizes = [13]uint64{
	1:  1, // BYTE
	2:  1, // ASCII
	3:  2, // SHORT
	4:  4, // LONG
	5:  8, // RATIONAL
	6:  1, // SBYTE
	7:  1, // UNDEFINED
	8:  2, // SSHORT
	9:  4, // SLONG
	10: 8, // SRATIONAL
	11: 4, // FLOAT
	12: 8, // DOUBLE
}

type rational struct{ num, den uint32 }

func (r rational) value() (float64, bool) {
	if r.den == 0 || r.num == 0 {
		return 0, false
	}
	return float64(r.num) / float64(r.den), true
}

type exifData struct {
	orientation        int
	make, model, lens  string
	description        string
	artist, copyright  string
	dateTime           string
	dateTimeOriginal   string
	offsetTimeOriginal string
	exposureTime       rational
	fNumber            rational
	focalLength        rational
	iso                int
}

type tiffReader struct {
	b         []byte
	bigEndian bool
}

func (t tiffReader) u16(b []byte) uint16 {
	if t.bigEndian {
		return binary.BigEndian.Uint16(b)
	}
	return binary.LittleEndian.Uint16(b)
}

func (t tiffReader) u32(b []byte) uint32 {
	if t.bigEndian {
		return binary.BigEndian.Uint32(b)
	}
	return binary.LittleEndian.Uint32(b)
}

// parseEXIF reads IFD0 and the EXIF sub-IFD of a TIFF structure. Malformed
// input yields the fields read before the damage.
func parseEXIF(b []byte) exifData {
	var out exifData
	if len(b) < 8 {
		return out
	}
	t := tiffReader{b: b}
	switch binary.BigEndian.Uint32(b[0:4]) {
	case 0x49492a00: // "II*\x00"
		t.bigEndian = false
	case 0x4d4d002a: // "MM\x00*"
		t.bigEndian = true
	default:
		return out
	}
	ifd0 := t.u32(b[4:])
	exifIFD := t.walkIFD0(ifd0, &out)
	if exifIFD == 0 || exifIFD == ifd0 {
		return out
	}
	t.walkExifIFD(exifIFD, &out)
	return out
}

// typeSize is the byte size of one value of a TIFF field type, 0 if unknown.
func typeSize(typ uint16) uint64 {
	if typ < uint16(len(tiffTypeSizes)) {
		return tiffTypeSizes[typ]
	}
	return 0
}

func (t tiffReader) entryValue(e []byte, typ uint16) ([]byte, bool) {
	n := typeSize(typ)
	total := n * uint64(t.u32(e[4:]))
	if n == 0 || total == 0 || total > maxEXIFValueBytes {
		return nil, false
	}
	if total <= 4 {
		return e[8 : 8+total], true
	}
	at := uint64(t.u32(e[8:]))
	if at+total > uint64(len(t.b)) {
		return nil, false
	}
	return t.b[at : at+total], true
}

func (t tiffReader) walkIFD0(offset uint32, out *exifData) uint32 {
	size := uint64(len(t.b))
	if offset < 8 || uint64(offset)+2 > size {
		return 0
	}
	count := min(int(t.u16(t.b[offset:])), maxIFDEntries)
	var exifIFD uint32
	var seen uint8
	for i := 0; i < count; i++ {
		entry := uint64(offset) + 2 + uint64(i)*12
		if entry+12 > size {
			return exifIFD
		}
		e := t.b[entry : entry+12]
		tag := t.u16(e[0:])
		var bit uint8
		switch tag {
		case tagImageDescription:
			bit = ifd0BitImageDescription
		case tagMake:
			bit = ifd0BitMake
		case tagModel:
			bit = ifd0BitModel
		case tagOrientation:
			bit = ifd0BitOrientation
		case tagDateTime:
			bit = ifd0BitDateTime
		case tagArtist:
			bit = ifd0BitArtist
		case tagCopyright:
			bit = ifd0BitCopyright
		case tagExifIFD:
			bit = ifd0BitExifIFD
		default:
			continue
		}
		// Only the first entry of a tag is visited: mark seen before reading
		// the value so duplicates (even after an invalid first entry) are skipped.
		if seen&bit != 0 {
			continue
		}
		seen |= bit
		typ := t.u16(e[2:])
		if value, ok := t.entryValue(e, typ); ok {
			switch tag {
			case tagImageDescription:
				out.description = t.ascii(typ, value)
			case tagMake:
				out.make = t.ascii(typ, value)
			case tagModel:
				out.model = t.ascii(typ, value)
			case tagOrientation:
				if v, ok := t.uint(typ, value); ok && v >= 1 && v <= 8 {
					out.orientation = int(v)
				}
			case tagDateTime:
				out.dateTime = t.ascii(typ, value)
			case tagArtist:
				out.artist = t.ascii(typ, value)
			case tagCopyright:
				out.copyright = t.ascii(typ, value)
			case tagExifIFD:
				if v, ok := t.uint(typ, value); ok {
					exifIFD = uint32(v)
				}
			}
		}
		if seen == ifd0AllBits {
			return exifIFD
		}
	}
	return exifIFD
}

func (t tiffReader) walkExifIFD(offset uint32, out *exifData) {
	size := uint64(len(t.b))
	if offset < 8 || uint64(offset)+2 > size {
		return
	}
	count := min(int(t.u16(t.b[offset:])), maxIFDEntries)
	var seen uint8
	for i := 0; i < count; i++ {
		entry := uint64(offset) + 2 + uint64(i)*12
		if entry+12 > size {
			return
		}
		e := t.b[entry : entry+12]
		tag := t.u16(e[0:])
		var bit uint8
		switch tag {
		case tagExposureTime:
			bit = exifBitExposureTime
		case tagFNumber:
			bit = exifBitFNumber
		case tagISO:
			bit = exifBitISO
		case tagDateTimeOriginal:
			bit = exifBitDateTimeOriginal
		case tagOffsetTimeOriginal:
			bit = exifBitOffsetTimeOriginal
		case tagFocalLength:
			bit = exifBitFocalLength
		case tagLensModel:
			bit = exifBitLensModel
		default:
			continue
		}
		if seen&bit != 0 {
			continue
		}
		seen |= bit
		typ := t.u16(e[2:])
		if value, ok := t.entryValue(e, typ); ok {
			switch tag {
			case tagExposureTime:
				out.exposureTime = t.rational(typ, value)
			case tagFNumber:
				out.fNumber = t.rational(typ, value)
			case tagISO:
				if v, ok := t.uint(typ, value); ok && v > 0 && v <= 1_000_000 {
					out.iso = int(v)
				}
			case tagDateTimeOriginal:
				out.dateTimeOriginal = t.ascii(typ, value)
			case tagOffsetTimeOriginal:
				out.offsetTimeOriginal = t.ascii(typ, value)
			case tagFocalLength:
				out.focalLength = t.rational(typ, value)
			case tagLensModel:
				out.lens = t.ascii(typ, value)
			}
		}
		if seen == exifAllBits {
			return
		}
	}
}

func (t tiffReader) ascii(typ uint16, value []byte) string {
	if typ != 2 && typ != 7 {
		return ""
	}
	return decodeText(value)
}

func (t tiffReader) uint(typ uint16, value []byte) (uint64, bool) {
	switch {
	case typ == 3 && len(value) >= 2:
		return uint64(t.u16(value)), true
	case typ == 4 && len(value) >= 4:
		return uint64(t.u32(value)), true
	}
	return 0, false
}

func (t tiffReader) rational(typ uint16, value []byte) rational {
	if typ != 5 || len(value) < 8 {
		return rational{}
	}
	return rational{num: t.u32(value), den: t.u32(value[4:])}
}

// positive returns v when it is a finite value in (0, 100000), the range of
// any plausible aperture, exposure time or focal length.
func positive(v float64, ok bool) (float64, bool) {
	if !ok || math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 || v >= 100_000 {
		return 0, false
	}
	return v, true
}
