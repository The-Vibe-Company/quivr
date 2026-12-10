package plugin

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"image/color"
	"io"
	"math/rand/v2"
	"reflect"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

var (
	metadataParsePerfRawSink  rawMetadata
	metadataParsePerfEXIFSink exifData
	metadataParsePerfIPTCSink iptcData
)

// --- Reference oracles (pre-optimization implementations) ---

func metadataParsePerfEXIFReference(b []byte) exifData {
	var out exifData
	if len(b) < 8 {
		return out
	}
	var order binary.ByteOrder
	switch string(b[0:4]) {
	case "II*\x00":
		order = binary.LittleEndian
	case "MM\x00*":
		order = binary.BigEndian
	default:
		return out
	}
	walk := func(offset uint32, visit func(tag, typ uint16, value []byte)) {
		size := uint64(len(b))
		if offset < 8 || uint64(offset)+2 > size {
			return
		}
		count := min(int(order.Uint16(b[offset:])), maxIFDEntries)
		seen := make(map[uint16]bool, count)
		for i := 0; i < count; i++ {
			entry := uint64(offset) + 2 + uint64(i)*12
			if entry+12 > size {
				return
			}
			e := b[entry : entry+12]
			tag, typ := order.Uint16(e[0:]), order.Uint16(e[2:])
			if seen[tag] {
				continue
			}
			seen[tag] = true
			var n uint64
			switch typ {
			case 1, 2, 6, 7:
				n = 1
			case 3, 8:
				n = 2
			case 4, 9, 11:
				n = 4
			case 5, 10, 12:
				n = 8
			}
			total := n * uint64(order.Uint32(e[4:]))
			if n == 0 || total == 0 || total > maxEXIFValueBytes {
				continue
			}
			var value []byte
			if total <= 4 {
				value = e[8 : 8+total]
			} else {
				at := uint64(order.Uint32(e[8:]))
				if at+total > size {
					continue
				}
				value = b[at : at+total]
			}
			visit(tag, typ, value)
		}
	}
	readASCII := func(typ uint16, value []byte) string {
		if typ != 2 && typ != 7 {
			return ""
		}
		return decodeText(value)
	}
	readUint := func(typ uint16, value []byte) (uint64, bool) {
		switch {
		case typ == 3 && len(value) >= 2:
			return uint64(order.Uint16(value)), true
		case typ == 4 && len(value) >= 4:
			return uint64(order.Uint32(value)), true
		}
		return 0, false
	}
	readRational := func(typ uint16, value []byte) rational {
		if typ != 5 || len(value) < 8 {
			return rational{}
		}
		return rational{num: order.Uint32(value), den: order.Uint32(value[4:])}
	}

	ifd0 := order.Uint32(b[4:])
	var exifIFD uint32
	walk(ifd0, func(tag, typ uint16, value []byte) {
		switch tag {
		case tagImageDescription:
			out.description = readASCII(typ, value)
		case tagMake:
			out.make = readASCII(typ, value)
		case tagModel:
			out.model = readASCII(typ, value)
		case tagOrientation:
			if v, ok := readUint(typ, value); ok && v >= 1 && v <= 8 {
				out.orientation = int(v)
			}
		case tagDateTime:
			out.dateTime = readASCII(typ, value)
		case tagArtist:
			out.artist = readASCII(typ, value)
		case tagCopyright:
			out.copyright = readASCII(typ, value)
		case tagExifIFD:
			if v, ok := readUint(typ, value); ok {
				exifIFD = uint32(v)
			}
		}
	})
	if exifIFD == 0 || exifIFD == ifd0 {
		return out
	}
	walk(exifIFD, func(tag, typ uint16, value []byte) {
		switch tag {
		case tagExposureTime:
			out.exposureTime = readRational(typ, value)
		case tagFNumber:
			out.fNumber = readRational(typ, value)
		case tagISO:
			if v, ok := readUint(typ, value); ok && v > 0 && v <= 1_000_000 {
				out.iso = int(v)
			}
		case tagDateTimeOriginal:
			out.dateTimeOriginal = readASCII(typ, value)
		case tagOffsetTimeOriginal:
			out.offsetTimeOriginal = readASCII(typ, value)
		case tagFocalLength:
			out.focalLength = readRational(typ, value)
		case tagLensModel:
			out.lens = readASCII(typ, value)
		}
	})
	return out
}

func metadataParsePerfIPTCReference(b []byte) iptcData {
	var out iptcData
	utf8Declared := false
	setOnceRef := func(field *string, value string) {
		if value = strings.TrimSpace(strings.Trim(value, "\x00")); *field == "" && value != "" {
			*field = value
		}
	}
	pos := 0
	for n := 0; n < maxIPTCDatasets && pos+5 <= len(b); n++ {
		if b[pos] != 0x1c {
			return out
		}
		record, dataset := b[pos+1], b[pos+2]
		size := int(binary.BigEndian.Uint16(b[pos+3:]))
		if size&0x8000 != 0 || pos+5+size > len(b) {
			return out
		}
		raw := b[pos+5 : pos+5+size]
		pos += 5 + size
		if record == 1 && dataset == 90 {
			utf8Declared = string(raw) == "\x1b%G"
			continue
		}
		if record != 2 {
			continue
		}
		var value string
		if utf8Declared && utf8.Valid(raw) {
			value = string(raw)
		} else {
			value = decodeText(raw)
		}
		switch dataset {
		case 5:
			setOnceRef(&out.objectName, value)
		case 25:
			if len(out.keywords) < maxListValues {
				out.keywords = append(out.keywords, value)
			}
		case 55:
			setOnceRef(&out.dateCreated, value)
		case 60:
			setOnceRef(&out.timeCreated, value)
		case 80:
			if len(out.byline) < maxListValues {
				out.byline = append(out.byline, value)
			}
		case 90:
			setOnceRef(&out.city, value)
		case 92:
			setOnceRef(&out.sublocation, value)
		case 95:
			setOnceRef(&out.state, value)
		case 101:
			setOnceRef(&out.country, value)
		case 105:
			setOnceRef(&out.headline, value)
		case 110:
			setOnceRef(&out.credit, value)
		case 115:
			setOnceRef(&out.source, value)
		case 116:
			setOnceRef(&out.copyright, value)
		case 120:
			setOnceRef(&out.caption, value)
		}
	}
	return out
}

func metadataParsePerfInflateReference(b []byte, limit int64) ([]byte, bool) {
	r, err := zlib.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, false
	}
	defer r.Close()
	out, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil || int64(len(out)) > limit {
		return nil, false
	}
	return out, true
}

func metadataParsePerfCollectRawReference(data []byte, format string) rawMetadata {
	switch format {
	case "jpeg":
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
			if marker == 0xff {
				pos++
				continue
			}
			if marker == 0xd9 || marker == 0xda {
				return raw
			}
			if marker == 0x01 || (marker >= 0xd0 && marker <= 0xd7) {
				pos += 2
				continue
			}
			length := int(binary.BigEndian.Uint16(data[pos+2:]))
			if length < 2 || pos+2+length > len(data) {
				return raw
			}
			payload := data[pos+4 : pos+2+length]
			pos += 2 + length
			switch {
			case marker == 0xe1 && raw.exif == nil && bytes.HasPrefix(payload, []byte(exifPrefix)):
				raw.exif = payload[len(exifPrefix):]
			case marker == 0xe1 && raw.xmp == nil && bytes.HasPrefix(payload, []byte(xmpPrefix)):
				raw.xmp = payload[len(xmpPrefix):]
			case marker == 0xed && raw.iptc == nil && bytes.HasPrefix(payload, []byte(photoshopPrefix)):
				b := payload[len(photoshopPrefix):]
				p := 0
				for k := 0; k < maxContainerSegments && p+7 <= len(b); k++ {
					if string(b[p:p+4]) != "8BIM" {
						break
					}
					id := binary.BigEndian.Uint16(b[p+4:])
					name := 1 + int(b[p+6])
					name += name % 2
					p += 6 + name
					if p+4 > len(b) {
						break
					}
					size := int64(binary.BigEndian.Uint32(b[p:]))
					p += 4
					if size > int64(len(b)-p) {
						break
					}
					if id == 0x0404 {
						raw.iptc = b[p : p+int(size)]
						break
					}
					p += int(size + size%2)
				}
			}
		}
		return raw
	case "png":
		keys := map[string]bool{"Title": true, "Description": true, "Author": true, "Copyright": true, "Creation Time": true}
		raw := rawMetadata{pngText: map[string]string{}}
		wants := func(k string) bool {
			_, seen := raw.pngText[k]
			return keys[k] && !seen
		}
		addText := func(k string, v []byte) {
			if _, seen := raw.pngText[k]; !seen && keys[k] && len(v) <= maxPNGTextBytes {
				raw.pngText[k] = decodeText(v)
			}
		}
		if !bytes.HasPrefix(data, []byte(pngSignature)) {
			return raw
		}
		pos := len(pngSignature)
		for n := 0; n < maxContainerSegments && pos+12 <= len(data); n++ {
			length := int64(binary.BigEndian.Uint32(data[pos:]))
			kind := string(data[pos+4 : pos+8])
			if length > int64(len(data)-pos-12) {
				return raw
			}
			payload := data[pos+8 : pos+8+int(length)]
			pos += 12 + int(length)
			switch kind {
			case "IEND":
				return raw
			case "eXIf":
				if raw.exif == nil {
					raw.exif = bytes.TrimPrefix(payload, []byte(exifPrefix))
				}
			case "tEXt":
				if key, value, ok := bytes.Cut(payload, []byte{0}); ok {
					addText(string(key), value)
				}
			case "zTXt":
				if key, rest, ok := bytes.Cut(payload, []byte{0}); ok && len(rest) > 0 && rest[0] == 0 && wants(string(key)) {
					if value, ok := metadataParsePerfInflateReference(rest[1:], maxPNGTextBytes); ok {
						addText(string(key), value)
					}
				}
			case "iTXt":
				key, rest, ok := bytes.Cut(payload, []byte{0})
				if !ok || len(rest) < 2 {
					continue
				}
				compressed, method := rest[0], rest[1]
				_, rest, ok = bytes.Cut(rest[2:], []byte{0})
				if !ok {
					continue
				}
				_, text, ok := bytes.Cut(rest, []byte{0})
				if !ok {
					continue
				}
				isXMP := string(key) == "XML:com.adobe.xmp"
				if isXMP && raw.xmp != nil || !isXMP && !wants(string(key)) {
					continue
				}
				limit := int64(maxPNGTextBytes)
				if isXMP {
					limit = maxXMPBytes
				}
				if compressed == 1 {
					if method != 0 {
						continue
					}
					if text, ok = metadataParsePerfInflateReference(text, limit); !ok {
						continue
					}
				}
				if isXMP {
					if raw.xmp == nil && int64(len(text)) <= limit {
						raw.xmp = text
					}
					continue
				}
				addText(string(key), text)
			}
		}
		return raw
	case "webp":
		var raw rawMetadata
		if len(data) < 12 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
			return raw
		}
		pos := 12
		for n := 0; n < maxContainerSegments && pos+8 <= len(data); n++ {
			kind := string(data[pos : pos+4])
			size := int64(binary.LittleEndian.Uint32(data[pos+4:]))
			if size > int64(len(data)-pos-8) {
				return raw
			}
			payload := data[pos+8 : pos+8+int(size)]
			pos += 8 + int(size+size%2)
			switch {
			case kind == "EXIF" && raw.exif == nil:
				raw.exif = bytes.TrimPrefix(payload, []byte(exifPrefix))
			case kind == "XMP " && raw.xmp == nil && size <= maxXMPBytes:
				raw.xmp = payload
			}
		}
		return raw
	}
	return rawMetadata{}
}

// --- Fixture builders (all prefixed metadataParsePerf*) ---

func metadataParsePerfZlibCompress(t testing.TB, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zlib.NewWriter(&buf)
	if _, err := w.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func metadataParsePerfZTXt(t testing.TB, key string, value []byte) []byte {
	t.Helper()
	var payload []byte
	payload = append(payload, key...)
	payload = append(payload, 0, 0) // NUL separator + deflate compression method 0
	payload = append(payload, metadataParsePerfZlibCompress(t, value)...)
	return pngChunk("zTXt", payload)
}

func metadataParsePerfCompressedITXt(t testing.TB, key string, value []byte) []byte {
	t.Helper()
	var payload []byte
	payload = append(payload, key...)
	payload = append(payload, 0, 1, 0, 0, 0) // NUL, compressed=1, method=0, empty lang NUL, empty trans NUL
	payload = append(payload, metadataParsePerfZlibCompress(t, value)...)
	return pngChunk("iTXt", payload)
}

func metadataParsePerfBuildIIM(datasets ...iimDataset) []byte {
	var iim []byte
	for _, d := range datasets {
		iim = append(iim, 0x1c, d.record, d.dataset)
		iim = binary.BigEndian.AppendUint16(iim, uint16(len(d.value)))
		iim = append(iim, d.value...)
	}
	return iim
}

func metadataParsePerfRealisticEXIF(o byteOrder) []byte {
	ifd0 := []tiffEntry{
		shortTag(o, 0x0100, 4000), // ImageWidth (unknown)
		shortTag(o, 0x0101, 3000), // ImageLength (unknown)
		asciiTag(tagImageDescription, "Harbour at dusk"),
		asciiTag(tagMake, "ExampleCam"),
		asciiTag(tagModel, "ExampleCam Model 7"),
		shortTag(o, tagOrientation, 6),
		rationalTag(o, 0x011a, 300, 1),   // XResolution (unknown)
		rationalTag(o, 0x011b, 300, 1),   // YResolution (unknown)
		shortTag(o, 0x0128, 2),           // ResolutionUnit (unknown)
		asciiTag(0x0131, "PhotoLab 4.2"), // Software (unknown)
		asciiTag(tagDateTime, "2024:05:02 09:00:00"),
		asciiTag(tagArtist, "EXIF Artist"),
		shortTag(o, 0x0213, 1), // YCbCrPositioning (unknown)
		asciiTag(tagCopyright, "EXIF Copyright 2024"),
		shortTag(o, 0x8825, 0), // GPSInfo dummy (unknown)
	}
	exif := []tiffEntry{
		rationalTag(o, tagExposureTime, 1, 250),
		rationalTag(o, tagFNumber, 28, 10),
		shortTag(o, 0x8822, 3), // ExposureProgram (unknown)
		shortTag(o, tagISO, 200),
		asciiTag(0x9000, "0232"), // ExifVersion (unknown)
		asciiTag(tagDateTimeOriginal, "2024:05:01 18:30:00"),
		asciiTag(0x9004, "2024:05:01 18:30:00"), // DateTimeDigitized (unknown)
		asciiTag(0x9010, "+02:00"),              // OffsetTime (unknown)
		asciiTag(tagOffsetTimeOriginal, "+02:00"),
		asciiTag(0x9012, "+02:00"),       // OffsetTimeDigitized (unknown)
		rationalTag(o, 0x9201, 800, 100), // ShutterSpeedValue (unknown)
		rationalTag(o, 0x9202, 297, 100), // ApertureValue (unknown)
		rationalTag(o, 0x9204, 0, 100),   // ExposureBiasValue (unknown)
		rationalTag(o, 0x9205, 140, 100), // MaxApertureValue (unknown)
		shortTag(o, 0x9207, 5),           // MeteringMode (unknown)
		shortTag(o, 0x9208, 0),           // LightSource (unknown)
		shortTag(o, 0x9209, 16),          // Flash (unknown)
		rationalTag(o, tagFocalLength, 35, 1),
		asciiTag(0x927c, strings.Repeat("M", 64)), // MakerNote (unknown)
		asciiTag(0x9286, "User comment text"),     // UserComment (unknown)
		asciiTag(0x9290, "123"),                   // SubSecTime (unknown)
		asciiTag(0x9291, "123"),                   // SubSecTimeOriginal (unknown)
		shortTag(o, 0xa001, 1),                    // ColorSpace (unknown)
		shortTag(o, 0xa002, 4000),                 // PixelXDimension (unknown)
		shortTag(o, 0xa003, 3000),                 // PixelYDimension (unknown)
		shortTag(o, 0xa217, 2),                    // SensingMethod (unknown)
		shortTag(o, 0xa401, 0),                    // CustomRendered (unknown)
		shortTag(o, 0xa402, 0),                    // ExposureMode (unknown)
		shortTag(o, 0xa403, 0),                    // WhiteBalance (unknown)
		shortTag(o, 0xa405, 35),                   // FocalLengthIn35mmFilm (unknown)
		shortTag(o, 0xa406, 0),                    // SceneCaptureType (unknown)
		asciiTag(0xa433, "Example Optics"),        // LensMake (unknown)
		asciiTag(tagLensModel, "Example 35mm f/1.4"),
		asciiTag(0xa435, "SN-00112233"), // LensSerialNumber (unknown)
	}
	return buildTIFF(o, ifd0, exif)
}

func metadataParsePerfRealisticIPTC(utf8Mode bool) []byte {
	var ds []iimDataset
	ds = append(ds, iimDataset{1, 0, "\x00\x04"})
	if utf8Mode {
		ds = append(ds, iimDataset{1, 90, "\x1b%G"})
	}
	// Realistic mix of unread press-agency datasets and read datasets.
	ds = append(ds,
		iimDataset{2, 0, "\x00\x04"},
		iimDataset{2, 3, "REF-2024-001"},
		iimDataset{2, 4, "001:News"},
		iimDataset{2, 5, "Harbour at dusk"},
		iimDataset{2, 7, "FINAL"},
		iimDataset{2, 10, "3"},
		iimDataset{2, 12, "IPTC:04000000:economy"},
		iimDataset{2, 15, "ENV"},
		iimDataset{2, 20, "MAR"},
		iimDataset{2, 20, "TRV"},
		iimDataset{2, 22, "EVENING"},
		iimDataset{2, 25, "harbour"},
		iimDataset{2, 25, "boats"},
		iimDataset{2, 25, "dusk"},
		iimDataset{2, 25, "coast"},
		iimDataset{2, 40, "No special restrictions for editorial publication."},
		iimDataset{2, 55, "20240501"},
		iimDataset{2, 60, "183000+0200"},
		iimDataset{2, 62, "20240501"},
		iimDataset{2, 63, "183000+0200"},
		iimDataset{2, 65, "PhotoDesk"},
		iimDataset{2, 70, "5.1"},
		iimDataset{2, 80, "Jane Example"},
		iimDataset{2, 85, "Staff Photographer"},
		iimDataset{2, 90, "Example City"},
		iimDataset{2, 92, "Old Harbour"},
		iimDataset{2, 95, "Example Region"},
		iimDataset{2, 100, "FRA"},
		iimDataset{2, 101, "Example Country"},
		iimDataset{2, 103, "TR-88412"},
		iimDataset{2, 105, "Fishing boats moored along the harbour wall"},
		iimDataset{2, 110, "Example Agency"},
		iimDataset{2, 115, "Example Archive"},
		iimDataset{2, 116, "(c) 2024 Example Agency"},
		iimDataset{2, 120, "Fishing boats moored along the old harbour wall at dusk."},
		iimDataset{2, 122, "Desk Editor"},
	)
	if !utf8Mode {
		// Include ISO 8859-1 bytes in both read and unread datasets.
		ds = append(ds,
			iimDataset{2, 40, "Caf\xe9 editorial note"},
			iimDataset{2, 25, "Caf\xe9"},
			iimDataset{2, 25, "Quai \xe0 l'aube"},
		)
	}
	return metadataParsePerfBuildIIM(ds...)
}

func metadataParsePerfPhotoshopIRBMulti(iim []byte) []byte {
	out := []byte(photoshopPrefix)
	addBlock := func(id uint16, name string, data []byte) {
		out = append(out, "8BIM"...)
		out = binary.BigEndian.AppendUint16(out, id)
		out = append(out, byte(len(name)))
		out = append(out, name...)
		if (1+len(name))%2 == 1 {
			out = append(out, 0)
		}
		out = binary.BigEndian.AppendUint32(out, uint32(len(data)))
		out = append(out, data...)
		if len(data)%2 == 1 {
			out = append(out, 0)
		}
	}
	addBlock(0x03ed, "", make([]byte, 16))       // ResolutionInfo
	addBlock(0x040c, "Thumb", make([]byte, 128)) // Thumbnail
	addBlock(0x0425, "Digest", make([]byte, 16)) // IPTC digest
	addBlock(0x0404, "", iim)                    // IPTC-NAA record
	addBlock(0x040a, "Copy", []byte{1})          // Copyright flag
	return out
}

func metadataParsePerfRawEqual(a, b rawMetadata) bool {
	if !bytes.Equal(a.exif, b.exif) || (a.exif == nil) != (b.exif == nil) {
		return false
	}
	if !bytes.Equal(a.iptc, b.iptc) || (a.iptc == nil) != (b.iptc == nil) {
		return false
	}
	if !bytes.Equal(a.xmp, b.xmp) || (a.xmp == nil) != (b.xmp == nil) {
		return false
	}
	if len(a.pngText) != len(b.pngText) {
		return false
	}
	for k, va := range a.pngText {
		vb, ok := b.pngText[k]
		if !ok || va != vb {
			return false
		}
	}
	return true
}

// --- Parity & Edge-Case Tests ---

func TestMetadataParsePerfEXIFParity(t *testing.T) {
	tiffHeaderLE := []byte("II*\x00\x08\x00\x00\x00")
	rawEntry := func(o byteOrder, tag, typ uint16, count, value uint32) []byte {
		b := o.AppendUint16(nil, tag)
		b = o.AppendUint16(b, typ)
		b = o.AppendUint32(b, count)
		return o.AppendUint32(b, value)
	}
	rawIFD := func(o byteOrder, entries ...[]byte) []byte {
		var hdr []byte
		if o == binary.BigEndian {
			hdr = []byte("MM\x00*\x00\x00\x00\x08")
		} else {
			hdr = append([]byte{}, tiffHeaderLE...)
		}
		hdr = o.AppendUint16(hdr, uint16(len(entries)))
		for _, e := range entries {
			hdr = append(hdr, e...)
		}
		return o.AppendUint32(hdr, 0)
	}

	// Build an IFD with > maxIFDEntries unknown tags followed by a known tag at index maxIFDEntries.
	manyEntries := make([]tiffEntry, 0, maxIFDEntries+2)
	for i := 0; i < maxIFDEntries; i++ {
		manyEntries = append(manyEntries, shortTag(le, uint16(0x2000+i), uint16(i)))
	}
	manyEntries = append(manyEntries, asciiTag(tagMake, "BeyondLimit"))

	cases := []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"short", []byte("II*\x00")},
		{"bad_magic", []byte("XX*\x00\x08\x00\x00\x00")},
		{"realistic_le", metadataParsePerfRealisticEXIF(le)},
		{"realistic_be", metadataParsePerfRealisticEXIF(be)},
		{"dup_valid_first_wins", buildTIFF(le, []tiffEntry{
			asciiTag(tagMake, "FirstMake"),
			asciiTag(tagMake, "SecondMake"),
			shortTag(le, tagOrientation, 3),
			shortTag(le, tagOrientation, 6),
		}, []tiffEntry{
			rationalTag(le, tagFNumber, 28, 10),
			rationalTag(le, tagFNumber, 14, 10),
			shortTag(le, tagISO, 100),
			shortTag(le, tagISO, 800),
		})},
		{"dup_invalid_type_first_blocks_second", buildTIFF(le, []tiffEntry{
			shortTag(le, tagMake, 42),
			asciiTag(tagMake, "SecondMake"),
			shortTag(le, tagOrientation, 9), // out of range
			shortTag(le, tagOrientation, 6),
		}, []tiffEntry{
			shortTag(le, tagISO, 0), // out of range
			shortTag(le, tagISO, 400),
			asciiTag(tagFNumber, "not-rational"),
			rationalTag(le, tagFNumber, 20, 10),
		})},
		{"dup_bad_offset_first_blocks_second", rawIFD(le,
			rawEntry(le, tagMake, 2, 64, 0xfffffff0),
			rawEntry(le, tagMake, 2, 4, 0x00414243), // inline "CBA\x00"
		)},
		{"dup_zero_count_first_blocks_second", rawIFD(le,
			rawEntry(le, tagModel, 2, 0, 0),
			rawEntry(le, tagModel, 2, 4, 0x00374d58),
		)},
		{"dup_oversized_first_blocks_second", rawIFD(le,
			rawEntry(le, tagArtist, 2, maxEXIFValueBytes+1, 8),
			rawEntry(le, tagArtist, 2, 4, 0x00414243),
		)},
		{"dup_exif_ifd_invalid_first_blocks_second", buildTIFF(le, []tiffEntry{
			asciiTag(tagExifIFD, "bad"),
		}, []tiffEntry{
			shortTag(le, tagISO, 320),
		})},
		{"exif_ifd_self_loop", rawIFD(le, rawEntry(le, tagExifIFD, 4, 1, 8))},
		{"beyond_max_ifd_entries", buildTIFF(le, manyEntries, nil)},
		{"be_dup_invalid_blocks_second", rawIFD(be,
			rawEntry(be, tagMake, 99, 1, 0),
			rawEntry(be, tagMake, 2, 4, 0x41424300),
		)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseEXIF(tc.data)
			want := metadataParsePerfEXIFReference(tc.data)
			if got != want {
				t.Fatalf("parseEXIF mismatch:\n got %+v\nwant %+v", got, want)
			}
		})
	}

	// Hostile corpus parity.
	for name, raw := range hostileInputs(t) {
		got := parseEXIF(raw)
		want := metadataParsePerfEXIFReference(raw)
		if got != want {
			t.Fatalf("hostile %q: got %+v, want %+v", name, got, want)
		}
		if ex := collectRaw(raw, "jpeg").exif; ex != nil {
			if g, w := parseEXIF(ex), metadataParsePerfEXIFReference(ex); g != w {
				t.Fatalf("hostile jpeg exif %q: got %+v, want %+v", name, g, w)
			}
		}
	}

	// Randomized IFD parity across LE and BE with known, unknown, duplicate, and malformed tags.
	rng := rand.New(rand.NewPCG(101, 202))
	tagPool := []uint16{
		tagImageDescription, tagMake, tagModel, tagOrientation, tagDateTime,
		tagArtist, tagCopyright, tagExifIFD, tagExposureTime, tagFNumber,
		tagISO, tagDateTimeOriginal, tagOffsetTimeOriginal, tagFocalLength, tagLensModel,
		0x0100, 0x0101, 0x927c, 0xa001, 0xffff,
	}
	for iter := 0; iter < 150; iter++ {
		var o byteOrder = le
		if iter%2 == 1 {
			o = be
		}
		makeEntries := func() []tiffEntry {
			n := rng.IntN(20)
			out := make([]tiffEntry, 0, n)
			for i := 0; i < n; i++ {
				tag := tagPool[rng.IntN(len(tagPool))]
				switch rng.IntN(5) {
				case 0:
					out = append(out, asciiTag(tag, "val-"+string(rune('a'+rng.IntN(26)))))
				case 1:
					out = append(out, shortTag(o, tag, uint16(rng.IntN(12))))
				case 2:
					out = append(out, rationalTag(o, tag, uint32(rng.IntN(50)), uint32(rng.IntN(10))))
				case 3:
					out = append(out, tiffEntry{tag: tag, typ: 7, count: 4, value: []byte("raw!")})
				case 4:
					out = append(out, tiffEntry{tag: tag, typ: 99, count: 1, value: []byte{1, 2, 3, 4}})
				}
			}
			return out
		}
		tiff := buildTIFF(o, makeEntries(), makeEntries())
		if got, want := parseEXIF(tiff), metadataParsePerfEXIFReference(tiff); got != want {
			t.Fatalf("rand iter %d: got %+v, want %+v", iter, got, want)
		}
	}
}

func TestMetadataParsePerfIPTCParity(t *testing.T) {
	// Overflow repeatable list (> maxListValues).
	overflow := make([]iimDataset, 0, maxListValues+20)
	overflow = append(overflow, iimDataset{1, 90, "\x1b%G"})
	for i := 0; i < maxListValues+15; i++ {
		overflow = append(overflow, iimDataset{2, 25, "kw"})
		overflow = append(overflow, iimDataset{2, 80, "by"})
	}

	cases := []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"realistic_utf8", metadataParsePerfRealisticIPTC(true)},
		{"realistic_latin1", metadataParsePerfRealisticIPTC(false)},
		{"utf8_embedded_nul_and_spaces", metadataParsePerfBuildIIM(
			iimDataset{1, 90, "\x1b%G"},
			iimDataset{2, 5, " \x00 "},        // valid UTF-8: Trim("\x00") leaves " \x00 ", TrimSpace leaves "\x00"
			iimDataset{2, 5, "SecondObj"},     // blocked because first became "\x00"
			iimDataset{2, 90, "\x00 \t \x00"}, // Trim("\x00") -> " \t ", TrimSpace -> "" (blank)
			iimDataset{2, 90, "Real City"},
			iimDataset{2, 105, "a\x00b"},
			iimDataset{2, 120, "hello\x00\xff"}, // invalid UTF-8 after NUL -> falls back to decodeText -> "hello"
			iimDataset{2, 25, "k\x00w"},
			iimDataset{2, 25, ""},
			iimDataset{2, 80, " \x00 "},
		)},
		{"latin1_nul_and_spaces", metadataParsePerfBuildIIM(
			iimDataset{2, 5, " \x00 "},                  // decodeText truncates to " " -> trimmed to ""
			iimDataset{2, 5, "\x85\xa0Caf\xe9\xa0\x85"}, // Latin-1 NEL + NBSP trimmed
			iimDataset{2, 90, "\x85\xa0 \t\r\n"},        // all Latin-1 whitespace -> blank
			iimDataset{2, 90, "Gen\xe8ve"},
			iimDataset{2, 105, "a\x00b"},
			iimDataset{2, 120, "\x80\xff\xfe\x00ignored"},
			iimDataset{2, 25, "\xa0Caf\xe9\x00tail"},
			iimDataset{2, 80, "Ren\xe9"},
		)},
		{"toggle_charset_repeatedly", metadataParsePerfBuildIIM(
			iimDataset{1, 90, "\x1b%G"},
			iimDataset{2, 5, "UTF8\x00Keep"},
			iimDataset{1, 90, "ISO"},
			iimDataset{2, 90, "Latin\x00Drop"},
			iimDataset{1, 90, "\x1b%G"},
			iimDataset{2, 105, "Caf\xe9"}, // declared UTF-8 but invalid -> Latin-1 fallback
		)},
		{"duplicates_after_set", metadataParsePerfBuildIIM(
			iimDataset{1, 90, "\x1b%G"},
			iimDataset{2, 5, "Obj1"}, iimDataset{2, 5, "Obj2"},
			iimDataset{2, 55, "20240501"}, iimDataset{2, 55, "20250101"},
			iimDataset{2, 60, "120000+0000"}, iimDataset{2, 60, "130000+0000"},
			iimDataset{2, 90, "City1"}, iimDataset{2, 90, "City2"},
			iimDataset{2, 92, "Sub1"}, iimDataset{2, 92, "Sub2"},
			iimDataset{2, 95, "State1"}, iimDataset{2, 95, "State2"},
			iimDataset{2, 101, "Country1"}, iimDataset{2, 101, "Country2"},
			iimDataset{2, 105, "Head1"}, iimDataset{2, 105, "Head2"},
			iimDataset{2, 110, "Credit1"}, iimDataset{2, 110, "Credit2"},
			iimDataset{2, 115, "Source1"}, iimDataset{2, 115, "Source2"},
			iimDataset{2, 116, "Copy1"}, iimDataset{2, 116, "Copy2"},
			iimDataset{2, 120, "Cap1"}, iimDataset{2, 120, "Cap2"},
		)},
		{"overflow_lists", metadataParsePerfBuildIIM(overflow...)},
		{"truncated_and_extended", append(metadataParsePerfBuildIIM(iimDataset{2, 5, "Before"}), 0x1c, 2, 105, 0x80, 0x04)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseIPTC(tc.data)
			want := metadataParsePerfIPTCReference(tc.data)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("parseIPTC mismatch:\n got %+v\nwant %+v", got, want)
			}
		})
	}

	// Hostile corpus parity.
	for name, raw := range hostileInputs(t) {
		if got, want := parseIPTC(raw), metadataParsePerfIPTCReference(raw); !reflect.DeepEqual(got, want) {
			t.Fatalf("hostile %q: got %+v, want %+v", name, got, want)
		}
		if iptc := collectRaw(raw, "jpeg").iptc; iptc != nil {
			if got, want := parseIPTC(iptc), metadataParsePerfIPTCReference(iptc); !reflect.DeepEqual(got, want) {
				t.Fatalf("hostile jpeg iptc %q: got %+v, want %+v", name, got, want)
			}
		}
	}

	// Randomized dataset parity covering UTF-8, Latin-1, NULs, whitespace, and charset toggles.
	rng := rand.New(rand.NewPCG(303, 404))
	vals := []string{
		"", " ", "  \t\r\n ", "\x00", " \x00 ", "\x00 \x00", "\x85\xa0", "\xa0Caf\xe9\x85",
		"Harbour", "Quai à l'aube", "a\x00b", "ok\x00\xff", "\xff\xfe", "\u2000text\u3000",
	}
	dsIDs := []byte{0, 5, 10, 25, 40, 55, 60, 80, 90, 92, 95, 101, 105, 110, 115, 116, 120, 122}
	for iter := 0; iter < 150; iter++ {
		n := rng.IntN(30)
		ds := make([]iimDataset, 0, n)
		for i := 0; i < n; i++ {
			if rng.IntN(10) == 0 {
				v := "\x1b%G"
				if rng.IntN(2) == 0 {
					v = "other"
				}
				ds = append(ds, iimDataset{1, 90, v})
				continue
			}
			ds = append(ds, iimDataset{2, dsIDs[rng.IntN(len(dsIDs))], vals[rng.IntN(len(vals))]})
		}
		raw := metadataParsePerfBuildIIM(ds...)
		if got, want := parseIPTC(raw), metadataParsePerfIPTCReference(raw); !reflect.DeepEqual(got, want) {
			t.Fatalf("rand iter %d: got %+v, want %+v", iter, got, want)
		}
	}
}

func TestMetadataParsePerfContainerParity(t *testing.T) {
	img := fillImage(8, 6, gray)
	xmp := xmpPacket(sampleXMPElements)
	exifLE := sampleEXIF(le, 6)
	iim := metadataParsePerfRealisticIPTC(true)

	// Exact-limit and over-limit PNG text payloads.
	exactText := bytes.Repeat([]byte("a"), maxPNGTextBytes)
	overText := bytes.Repeat([]byte("b"), maxPNGTextBytes+1)

	cases := []struct {
		name   string
		format string
		data   []byte
	}{
		{"jpeg_full_multi_irb", "jpeg", makeJPEG(t, img,
			segment{0xe0, []byte("JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00")},
			segment{0xe2, bytes.Repeat([]byte("ICC"), 64)},
			exifSegment(exifLE),
			xmpSegment(xmp),
			iptcSegment(metadataParsePerfPhotoshopIRBMulti(iim)),
			exifSegment(sampleEXIF(be, 3)), // duplicate EXIF ignored
		)},
		{"jpeg_fill_and_standalone_markers", "jpeg", func() []byte {
			var b []byte
			b = append(b, 0xff, 0xd8)             // SOI
			b = append(b, 0xff, 0xff, 0xff, 0x01) // fill bytes + TEM
			b = append(b, 0xff, 0xd0)             // RST0
			ex := append([]byte(exifPrefix), exifLE...)
			b = append(b, 0xff, 0xe1)
			b = binary.BigEndian.AppendUint16(b, uint16(len(ex)+2))
			b = append(b, ex...)
			b = append(b, 0xff, 0xda, 0x00, 0x02) // SOS
			return b
		}()},
		{"png_no_text", "png", makePNG(t, img, pngChunk("eXIf", exifLE))},
		{"png_all_text_types", "png", makePNG(t, img,
			pngChunk("eXIf", append([]byte(exifPrefix), exifLE...)),
			tEXt("Comment", "unknown"),
			tEXt("Title", "PNG Title"),
			tEXt("Title", "Second Title Ignored"),
			metadataParsePerfZTXt(t, "Description", []byte("Compressed Caf\xe9 description")),
			metadataParsePerfZTXt(t, "Description", []byte("Duplicate ignored")),
			metadataParsePerfZTXt(t, "UnknownCompressed", []byte("should not even inflate")),
			metadataParsePerfCompressedITXt(t, "Author", []byte("Compressed Author")),
			iTXt("Copyright", "(c) 2024"),
			tEXt("Creation Time", "Wed, 01 May 2024 16:30:00 +0000"),
			metadataParsePerfCompressedITXt(t, "XML:com.adobe.xmp", xmp),
			metadataParsePerfCompressedITXt(t, "XML:com.adobe.xmp", []byte("<ignored/>")),
		)},
		{"png_oversized_first_then_valid", "png", makePNG(t, img,
			tEXt("Title", string(overText)),
			tEXt("Title", "Valid Second Title"),
			metadataParsePerfZTXt(t, "Description", overText),
			metadataParsePerfZTXt(t, "Description", exactText),
		)},
		{"png_empty_first_blocks_second", "png", makePNG(t, img,
			pngChunk("eXIf", []byte(exifPrefix)), // trims to empty non-nil slice
			pngChunk("eXIf", exifLE),             // must NOT overwrite
			tEXt("Title", ""),
			tEXt("Title", "Blocked"),
			metadataParsePerfCompressedITXt(t, "XML:com.adobe.xmp", nil),
			iTXt("XML:com.adobe.xmp", string(xmp)),
		)},
		{"png_bad_zlib_and_itxt_flags", "png", makePNG(t, img,
			pngChunk("zTXt", []byte("Title\x00\x00not-valid-zlib")),
			pngChunk("zTXt", []byte("Title\x00\x01bad-method")),
			pngChunk("iTXt", []byte("Author\x00\x01\x01\x00\x00bad-method")),
			pngChunk("iTXt", []byte("Author\x00\x02\x00\x00\x00uncompressed-flag-2")),
			metadataParsePerfZTXt(t, "Title", []byte("Recovered After Bad Zlib")),
		)},
		{"webp_full", "webp", makeWebP(8, 6, color.NRGBA{R: 1, G: 2, B: 3, A: 255},
			append([]byte(exifPrefix), exifLE...), xmp)},
		{"webp_no_prefix_and_odd_sizes", "webp", makeWebP(8, 6, color.NRGBA{R: 1, G: 2, B: 3, A: 255},
			[]byte("odd"), []byte("xmp"))},
		{"webp_no_meta", "webp", makeWebP(8, 6, color.NRGBA{R: 1, G: 2, B: 3, A: 255}, nil, nil)},
		{"unknown_format", "gif", []byte("GIF89a")},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := collectRaw(tc.data, tc.format)
			want := metadataParsePerfCollectRawReference(tc.data, tc.format)
			if !metadataParsePerfRawEqual(got, want) {
				t.Fatalf("collectRaw(%s) mismatch:\n got %+v\nwant %+v", tc.format, got, want)
			}
		})
	}

	// Hostile corpus parity across all formats.
	for name, raw := range hostileInputs(t) {
		for _, format := range []string{"jpeg", "png", "webp"} {
			got := collectRaw(raw, format)
			want := metadataParsePerfCollectRawReference(raw, format)
			if !metadataParsePerfRawEqual(got, want) {
				t.Fatalf("hostile %q (%s): mismatch", name, format)
			}
		}
	}
}

func TestMetadataParsePerfConcurrentPNGInflate(t *testing.T) {
	img := fillImage(4, 4, gray)
	xmp := xmpPacket(sampleXMPElements)
	validPNG := makePNG(t, img,
		metadataParsePerfZTXt(t, "Title", []byte("Concurrent Title")),
		metadataParsePerfZTXt(t, "Description", []byte("Concurrent Caf\xe9 Description")),
		metadataParsePerfCompressedITXt(t, "Author", []byte("Concurrent Author")),
		metadataParsePerfCompressedITXt(t, "XML:com.adobe.xmp", xmp),
	)
	badPNG := makePNG(t, img,
		pngChunk("zTXt", []byte("Title\x00\x00corrupt-zlib-stream")),
		metadataParsePerfZTXt(t, "Description", bytes.Repeat([]byte("z"), maxPNGTextBytes+10)),
	)

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 32; i++ {
				if (id+i)%3 == 0 {
					raw := collectRaw(badPNG, "png")
					if len(raw.pngText) != 0 {
						t.Errorf("bad PNG unexpectedly yielded text: %+v", raw.pngText)
						return
					}
					continue
				}
				raw := collectRaw(validPNG, "png")
				if raw.pngText["Title"] != "Concurrent Title" ||
					raw.pngText["Description"] != "Concurrent Café Description" ||
					raw.pngText["Author"] != "Concurrent Author" ||
					!bytes.Equal(raw.xmp, xmp) {
					t.Errorf("concurrent inflate mismatch: %+v", raw.pngText)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestMetadataParsePerfAllocations(t *testing.T) {
	// EXIF: numeric-only + 64 unknown tags -> zero heap allocations (no seen map).
	numericIFD0 := make([]tiffEntry, 0, 66)
	for i := 0; i < 64; i++ {
		numericIFD0 = append(numericIFD0, shortTag(le, uint16(0x3000+i), uint16(i)))
	}
	numericIFD0 = append(numericIFD0, shortTag(le, tagOrientation, 6), shortTag(le, tagOrientation, 3))
	numericExif := []tiffEntry{
		rationalTag(le, tagExposureTime, 1, 250),
		rationalTag(le, tagFNumber, 28, 10),
		rationalTag(le, tagFocalLength, 35, 1),
		shortTag(le, tagISO, 200),
		shortTag(le, tagISO, 400),
	}
	exifNumeric := buildTIFF(le, numericIFD0, numericExif)
	if allocs := testing.AllocsPerRun(100, func() {
		metadataParsePerfEXIFSink = parseEXIF(exifNumeric)
	}); allocs != 0 {
		t.Fatalf("parseEXIF(numeric+unknowns): %.1f allocs/op, want 0", allocs)
	}

	exifRealistic := metadataParsePerfRealisticEXIF(le)
	if allocs := testing.AllocsPerRun(100, func() {
		metadataParsePerfEXIFSink = parseEXIF(exifRealistic)
	}); allocs != 9 {
		t.Fatalf("parseEXIF(realistic): %.1f allocs/op, want 9 (one per ASCII tag, zero map allocs)", allocs)
	}

	// IPTC: unknown and blank datasets allocate nothing; duplicates of populated fields allocate nothing.
	iptcUnknownAndBlank := metadataParsePerfBuildIIM(
		iimDataset{1, 90, "\x1b%G"},
		iimDataset{2, 40, "Special instructions unread"},
		iimDataset{2, 122, "Desk editor unread"},
		iimDataset{2, 5, "   \t\r\n  "},
		iimDataset{2, 105, "\x00  \x00"},
	)
	if allocs := testing.AllocsPerRun(100, func() {
		metadataParsePerfIPTCSink = parseIPTC(iptcUnknownAndBlank)
	}); allocs != 0 {
		t.Fatalf("parseIPTC(unknown+blank): %.1f allocs/op, want 0", allocs)
	}

	iptcOnePlusDups := metadataParsePerfBuildIIM(
		iimDataset{1, 90, "\x1b%G"},
		iimDataset{2, 105, "Kept Headline"},
		iimDataset{2, 105, "Duplicate 1"},
		iimDataset{2, 105, "Duplicate 2"},
		iimDataset{2, 40, "Unread dataset"},
	)
	if allocs := testing.AllocsPerRun(100, func() {
		metadataParsePerfIPTCSink = parseIPTC(iptcOnePlusDups)
	}); allocs != 1 {
		t.Fatalf("parseIPTC(one+dups): %.1f allocs/op, want 1", allocs)
	}

	// Container: JPEG, WebP, PNG without retained text, and PNG with unknown text chunks allocate nothing.
	img := fillImage(8, 6, gray)
	xmp := xmpPacket(sampleXMPElements)
	iim := metadataParsePerfRealisticIPTC(true)
	containerZeroCases := []struct {
		name   string
		format string
		data   []byte
	}{
		{"jpeg_full", "jpeg", makeJPEG(t, img,
			exifSegment(exifRealistic),
			xmpSegment(xmp),
			iptcSegment(metadataParsePerfPhotoshopIRBMulti(iim)),
		)},
		{"png_no_text", "png", makePNG(t, img, pngChunk("eXIf", exifRealistic))},
		{"png_unknown_text_and_xmp", "png", makePNG(t, img,
			pngChunk("eXIf", exifRealistic),
			tEXt("Software", "ExampleTool"),
			tEXt("Comment", "Ignored comment"),
			iTXt("XML:com.adobe.xmp", string(xmp)),
			iTXt("Comment", "Ignored iTXt"),
		)},
		{"webp_full", "webp", makeWebP(8, 6, color.NRGBA{R: 1, G: 2, B: 3, A: 255},
			append([]byte(exifPrefix), exifRealistic...), xmp)},
	}
	for _, tc := range containerZeroCases {
		t.Run("container/"+tc.name, func(t *testing.T) {
			allocs := testing.AllocsPerRun(100, func() {
				metadataParsePerfRawSink = collectRaw(tc.data, tc.format)
			})
			if allocs != 0 {
				t.Fatalf("collectRaw(%s): %.1f allocs/op, want 0", tc.name, allocs)
			}
		})
	}
}

// --- Benchmarks ---

func BenchmarkMetadataParsePerfEXIF(b *testing.B) {
	realisticLE := metadataParsePerfRealisticEXIF(le)
	realisticBE := metadataParsePerfRealisticEXIF(be)

	// Many unknowns + duplicate known tags.
	var dupIFD0 []tiffEntry
	for i := 0; i < 64; i++ {
		dupIFD0 = append(dupIFD0, shortTag(le, uint16(0x3000+i), uint16(i)))
	}
	dupIFD0 = append(dupIFD0,
		asciiTag(tagMake, "ExampleCam"),
		asciiTag(tagMake, "DuplicateMake"),
		asciiTag(tagModel, "Model 7"),
		asciiTag(tagModel, "DuplicateModel"),
		shortTag(le, tagOrientation, 6),
		shortTag(le, tagOrientation, 1),
	)
	var dupExif []tiffEntry
	for i := 0; i < 64; i++ {
		dupExif = append(dupExif, shortTag(le, uint16(0xb000+i), uint16(i)))
	}
	dupExif = append(dupExif,
		rationalTag(le, tagFNumber, 28, 10),
		rationalTag(le, tagFNumber, 14, 10),
		shortTag(le, tagISO, 200),
		shortTag(le, tagISO, 400),
	)
	dupAndUnknown := buildTIFF(le, dupIFD0, dupExif)

	maxEntries := make([]tiffEntry, 0, maxIFDEntries)
	for i := 0; i < maxIFDEntries; i++ {
		maxEntries = append(maxEntries, shortTag(le, uint16(0x2000+i), uint16(i)))
	}
	hostileMax := buildTIFF(le, maxEntries, nil)

	cases := []struct {
		name string
		data []byte
	}{
		{"realistic_le", realisticLE},
		{"realistic_be", realisticBE},
		{"duplicates_and_unknowns", dupAndUnknown},
		{"hostile_512_unknown", hostileMax},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			var out exifData
			for b.Loop() {
				out = parseEXIF(tc.data)
			}
			metadataParsePerfEXIFSink = out
		})
	}
}

func BenchmarkMetadataParsePerfIPTC(b *testing.B) {
	realisticUTF8 := metadataParsePerfRealisticIPTC(true)
	realisticLatin1 := metadataParsePerfRealisticIPTC(false)

	var dupDS []iimDataset
	dupDS = append(dupDS, iimDataset{1, 90, "\x1b%G"})
	dupDS = append(dupDS,
		iimDataset{2, 5, "Title"},
		iimDataset{2, 105, "Headline"},
		iimDataset{2, 120, "Caption text that stays unchanged"},
	)
	for i := 0; i < 30; i++ {
		dupDS = append(dupDS,
			iimDataset{2, 5, "Duplicate title ignored"},
			iimDataset{2, 105, "Duplicate headline ignored"},
			iimDataset{2, 120, "Duplicate long caption text that should not be decoded"},
			iimDataset{2, 40, "Special instructions unread dataset"},
		)
	}
	dupHeavy := metadataParsePerfBuildIIM(dupDS...)

	var unknownDS []iimDataset
	unknownDS = append(unknownDS, iimDataset{1, 90, "\x1b%G"})
	for i := 0; i < 80; i++ {
		unknownDS = append(unknownDS, iimDataset{2, 40, "Unread editorial instructions payload text"})
	}
	unknownDS = append(unknownDS, iimDataset{2, 105, "Kept Headline"})
	unknownHeavy := metadataParsePerfBuildIIM(unknownDS...)

	cases := []struct {
		name string
		data []byte
	}{
		{"realistic_utf8", realisticUTF8},
		{"realistic_latin1", realisticLatin1},
		{"duplicates_heavy", dupHeavy},
		{"unknown_heavy", unknownHeavy},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			var out iptcData
			for b.Loop() {
				out = parseIPTC(tc.data)
			}
			metadataParsePerfIPTCSink = out
		})
	}
}

func BenchmarkMetadataParsePerfContainer(b *testing.B) {
	img := fillImage(32, 24, noise)
	exifLE := metadataParsePerfRealisticEXIF(le)
	xmp := xmpPacket(sampleXMPElements)
	iim := metadataParsePerfRealisticIPTC(true)

	jpegFull := makeJPEG(b, img,
		segment{0xe0, []byte("JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00")},
		segment{0xe2, bytes.Repeat([]byte("ICC_PROFILE"), 32)},
		exifSegment(exifLE),
		xmpSegment(xmp),
		iptcSegment(metadataParsePerfPhotoshopIRBMulti(iim)),
	)
	jpegNoMeta := makeJPEG(b, img)

	pngNoText := makePNG(b, img, pngChunk("eXIf", exifLE))

	unknownTextChunks := make([][]byte, 0, 24)
	unknownTextChunks = append(unknownTextChunks, pngChunk("eXIf", exifLE))
	for i := 0; i < 16; i++ {
		unknownTextChunks = append(unknownTextChunks, tEXt("Software", "ExampleTool 1.0"))
	}
	unknownTextChunks = append(unknownTextChunks,
		tEXt("Title", "Harbour at dusk"),
		tEXt("Description", "Fishing boats moored along the old harbour wall."),
		tEXt("Author", "Example Photographer"),
		tEXt("Copyright", "(c) 2024 Example Photographer"),
		tEXt("Creation Time", "Wed, 01 May 2024 16:30:00 +0000"),
		iTXt("XML:com.adobe.xmp", string(xmp)),
	)
	pngTextHeavy := makePNG(b, img, unknownTextChunks...)

	pngZTXt := makePNG(b, img,
		metadataParsePerfZTXt(b, "Title", []byte("Harbour at dusk")),
		metadataParsePerfZTXt(b, "Description", bytes.Repeat([]byte("Fishing boats moored along the old harbour wall. "), 8)),
		metadataParsePerfZTXt(b, "Author", []byte("Example Photographer")),
		metadataParsePerfZTXt(b, "Copyright", []byte("(c) 2024 Example Photographer")),
		metadataParsePerfCompressedITXt(b, "XML:com.adobe.xmp", xmp),
	)

	webpFull := makeWebP(32, 24, color.NRGBA{R: 1, G: 2, B: 3, A: 255},
		append([]byte(exifPrefix), exifLE...), xmp)
	webpNoMeta := makeWebP(32, 24, color.NRGBA{R: 1, G: 2, B: 3, A: 255}, nil, nil)

	cases := []struct {
		name   string
		format string
		data   []byte
	}{
		{"jpeg_full", "jpeg", jpegFull},
		{"jpeg_no_meta", "jpeg", jpegNoMeta},
		{"png_no_text", "png", pngNoText},
		{"png_text_unknown_heavy", "png", pngTextHeavy},
		{"png_ztxt_compressed", "png", pngZTXt},
		{"webp_full", "webp", webpFull},
		{"webp_no_meta", "webp", webpNoMeta},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			var out rawMetadata
			for b.Loop() {
				out = collectRaw(tc.data, tc.format)
			}
			metadataParsePerfRawSink = out
		})
	}
}
