package plugin

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"encoding/xml"
	"image/color"
	"math"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

var (
	le = binary.LittleEndian
	be = binary.BigEndian
)

var gray = solid(color.NRGBA{R: 90, G: 110, B: 130, A: 255})

func sampleEXIF(o byteOrder, orientation uint16) []byte {
	return buildTIFF(o, []tiffEntry{
		asciiTag(tagImageDescription, "EXIF description"),
		asciiTag(tagMake, "ExampleCam"),
		asciiTag(tagModel, "ExampleCam Model 7"),
		shortTag(o, tagOrientation, orientation),
		asciiTag(tagDateTime, "2024:05:02 09:00:00"),
		asciiTag(tagArtist, "EXIF Artist"),
		asciiTag(tagCopyright, "EXIF Copyright"),
	}, []tiffEntry{
		rationalTag(o, tagExposureTime, 1, 250),
		rationalTag(o, tagFNumber, 28, 10),
		shortTag(o, tagISO, 200),
		asciiTag(tagDateTimeOriginal, "2024:05:01 18:30:00"),
		asciiTag(tagOffsetTimeOriginal, "+02:00"),
		rationalTag(o, tagFocalLength, 35, 1),
		asciiTag(tagLensModel, "Example 35mm f/1.4"),
	})
}

func sampleIPTC() []byte {
	return photoshopIRB(
		iimDataset{1, 90, "\x1b%G"},
		iimDataset{2, 5, "IPTC object name"},
		iimDataset{2, 25, "harbour"},
		iimDataset{2, 25, "Boats"},
		iimDataset{2, 25, "HARBOUR"},
		iimDataset{2, 55, "20240501"},
		iimDataset{2, 60, "183000+0200"},
		iimDataset{2, 80, "IPTC Photographer"},
		iimDataset{2, 80, "Second Photographer"},
		iimDataset{2, 90, "IPTC City"},
		iimDataset{2, 101, "IPTC Country"},
		iimDataset{2, 105, "IPTC headline"},
		iimDataset{2, 110, "IPTC Credit"},
		iimDataset{2, 115, "IPTC Source"},
		iimDataset{2, 116, "IPTC Copyright"},
		iimDataset{2, 120, "IPTC caption"},
	)
}

const sampleXMPElements = `<rdf:Description rdf:about=""
 xmlns:dc="http://purl.org/dc/elements/1.1/"
 xmlns:photoshop="http://ns.adobe.com/photoshop/1.0/"
 xmlns:xmp="http://ns.adobe.com/xap/1.0/"
 xmlns:Iptc4xmpCore="http://iptc.org/std/Iptc4xmpCore/1.0/xmlns/"
 xmlns:Iptc4xmpExt="http://iptc.org/std/Iptc4xmpExt/2008-02-29/">
 <dc:title><rdf:Alt><rdf:li xml:lang="fr">Port au crepuscule</rdf:li><rdf:li xml:lang="x-default">Harbour at dusk</rdf:li></rdf:Alt></dc:title>
 <dc:description><rdf:Alt><rdf:li xml:lang="x-default">Fishing boats moored along the old harbour wall.</rdf:li></rdf:Alt></dc:description>
 <dc:subject><rdf:Bag><rdf:li>Harbour</rdf:li><rdf:li>dusk</rdf:li></rdf:Bag></dc:subject>
 <dc:creator><rdf:Seq><rdf:li>Example Photographer</rdf:li></rdf:Seq></dc:creator>
 <dc:rights><rdf:Alt><rdf:li xml:lang="x-default">(c) 2024 Example Photographer</rdf:li></rdf:Alt></dc:rights>
 <photoshop:Headline>Harbour at dusk</photoshop:Headline>
 <photoshop:Credit>Example Studio</photoshop:Credit>
 <photoshop:Source>Example Archive</photoshop:Source>
 <photoshop:DateCreated>2024-05-01T18:30:00+02:00</photoshop:DateCreated>
 <photoshop:City>Example City</photoshop:City>
 <photoshop:State>Example Region</photoshop:State>
 <photoshop:Country>Example Country</photoshop:Country>
 <Iptc4xmpCore:Location>Old Town</Iptc4xmpCore:Location>
 <Iptc4xmpExt:PersonInImage><rdf:Bag><rdf:li>Jane Example</rdf:li><rdf:li> </rdf:li><rdf:li>jane example</rdf:li><rdf:li>John Sample</rdf:li></rdf:Bag></Iptc4xmpExt:PersonInImage>
</rdf:Description>`

const sampleXMPAttributes = `<rdf:Description rdf:about=""
 xmlns:photoshop="http://ns.adobe.com/photoshop/1.0/"
 xmlns:xmp="http://ns.adobe.com/xap/1.0/"
 photoshop:Headline="Attribute headline" photoshop:City="Attribute City"
 xmp:CreateDate="2023-11-04T07:15"/>`

// metadataJSON renders the published image extension, the public shape of
// the merged metadata.
func metadataJSON(t *testing.T, data []byte, format string) string {
	t.Helper()
	h, err := inspectImage(data, "image/"+format, defaultMaxPixels)
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	b, err := json.Marshal(imageExtension(extractMetadata(data, h)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func canonicalJSON(t *testing.T, s string) string {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("bad expectation %s: %v", s, err)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// Each metadata source, and their precedence, owned at the published
// extension: XMP > IPTC > PNG text > EXIF, keywords unioned without
// case-insensitive duplicates.
func TestMetadataSourcesAndPrecedence(t *testing.T) {
	img := fillImage(8, 6, gray)
	latin1 := "Caf\xe9 terrace" // ISO 8859-1, not UTF-8
	long := strings.Repeat("a", maxCaptionRunes+50)
	for _, tc := range []struct {
		name, format string
		data         []byte
		want         string
	}{
		{"EXIF little-endian in JPEG", "jpeg", makeJPEG(t, img, exifSegment(sampleEXIF(le, 6))), `{
			"width":8,"height":6,"format":"jpeg","exif_orientation":6,
			"camera":{"make":"ExampleCam","model":"ExampleCam Model 7","lens":"Example 35mm f/1.4"},
			"exposure":{"f_number":2.8,"exposure_time_s":0.004,"iso":200,"focal_length_mm":35},
			"captured_at":"2024-05-01T18:30:00+02:00","caption":"EXIF description",
			"creator":["EXIF Artist"],"copyright":"EXIF Copyright"}`},
		{"EXIF big-endian in PNG eXIf", "png", makePNG(t, img, pngChunk("eXIf", sampleEXIF(be, 3))), `{
			"width":8,"height":6,"format":"png","exif_orientation":3,
			"camera":{"make":"ExampleCam","model":"ExampleCam Model 7","lens":"Example 35mm f/1.4"},
			"exposure":{"f_number":2.8,"exposure_time_s":0.004,"iso":200,"focal_length_mm":35},
			"captured_at":"2024-05-01T18:30:00+02:00","caption":"EXIF description",
			"creator":["EXIF Artist"],"copyright":"EXIF Copyright"}`},
		{"IPTC IIM in JPEG", "jpeg", makeJPEG(t, img, iptcSegment(sampleIPTC())), `{
			"width":8,"height":6,"format":"jpeg","exif_orientation":1,
			"title":"IPTC object name","headline":"IPTC headline","caption":"IPTC caption",
			"keywords":["harbour","Boats"],"creator":["IPTC Photographer","Second Photographer"],
			"credit":"IPTC Credit","source":"IPTC Source","copyright":"IPTC Copyright",
			"location":{"city":"IPTC City","country":"IPTC Country"},
			"captured_at":"2024-05-01T18:30:00+02:00"}`},
		{"XMP elements with rdf:Alt, Bag and Seq", "jpeg", makeJPEG(t, img, xmpSegment(xmpPacket(sampleXMPElements))), `{
			"width":8,"height":6,"format":"jpeg","exif_orientation":1,
			"title":"Harbour at dusk","headline":"Harbour at dusk",
			"caption":"Fishing boats moored along the old harbour wall.","persons_shown":["Jane Example","John Sample"],
			"keywords":["Harbour","dusk"],"creator":["Example Photographer"],
			"credit":"Example Studio","source":"Example Archive","copyright":"(c) 2024 Example Photographer",
			"location":{"sublocation":"Old Town","city":"Example City","state":"Example Region","country":"Example Country"},
			"captured_at":"2024-05-01T18:30:00+02:00"}`},
		{"XMP attributes", "jpeg", makeJPEG(t, img, xmpSegment(xmpPacket(sampleXMPAttributes))), `{
			"width":8,"height":6,"format":"jpeg","exif_orientation":1,
			"headline":"Attribute headline","location":{"city":"Attribute City"},
			"captured_at":"2023-11-04T07:15:00"}`},
		{"XMP over IPTC over EXIF", "jpeg", makeJPEG(t, img,
			exifSegment(sampleEXIF(le, 8)), iptcSegment(sampleIPTC()), xmpSegment(xmpPacket(sampleXMPElements))), `{
			"width":8,"height":6,"format":"jpeg","exif_orientation":8,
			"camera":{"make":"ExampleCam","model":"ExampleCam Model 7","lens":"Example 35mm f/1.4"},
			"exposure":{"f_number":2.8,"exposure_time_s":0.004,"iso":200,"focal_length_mm":35},
			"title":"Harbour at dusk","headline":"Harbour at dusk",
			"caption":"Fishing boats moored along the old harbour wall.","persons_shown":["Jane Example","John Sample"],
			"keywords":["Harbour","dusk","Boats"],"creator":["Example Photographer"],
			"credit":"Example Studio","source":"Example Archive","copyright":"(c) 2024 Example Photographer",
			"location":{"sublocation":"Old Town","city":"Example City","state":"Example Region","country":"Example Country"},
			"captured_at":"2024-05-01T18:30:00+02:00"}`},
		{"IPTC over EXIF", "jpeg", makeJPEG(t, img, exifSegment(sampleEXIF(le, 1)), iptcSegment(sampleIPTC())), `{
			"width":8,"height":6,"format":"jpeg","exif_orientation":1,
			"camera":{"make":"ExampleCam","model":"ExampleCam Model 7","lens":"Example 35mm f/1.4"},
			"exposure":{"f_number":2.8,"exposure_time_s":0.004,"iso":200,"focal_length_mm":35},
			"title":"IPTC object name","headline":"IPTC headline","caption":"IPTC caption",
			"keywords":["harbour","Boats"],"creator":["IPTC Photographer","Second Photographer"],
			"credit":"IPTC Credit","source":"IPTC Source","copyright":"IPTC Copyright",
			"location":{"city":"IPTC City","country":"IPTC Country"},
			"captured_at":"2024-05-01T18:30:00+02:00"}`},
		{"PNG text over EXIF, Latin-1 tEXt, XMP iTXt", "png", makePNG(t, img,
			pngChunk("eXIf", sampleEXIF(le, 1)),
			tEXt("Title", "PNG title"),
			tEXt("Description", latin1),
			tEXt("Author", "PNG Author"),
			tEXt("Copyright", "PNG Copyright"),
			tEXt("Creation Time", "Wed, 01 May 2024 16:30:00 +0000"),
			tEXt("Comment", "not read"),
			iTXt("XML:com.adobe.xmp", string(xmpPacket(sampleXMPAttributes)))), `{
			"width":8,"height":6,"format":"png","exif_orientation":1,
			"camera":{"make":"ExampleCam","model":"ExampleCam Model 7","lens":"Example 35mm f/1.4"},
			"exposure":{"f_number":2.8,"exposure_time_s":0.004,"iso":200,"focal_length_mm":35},
			"title":"PNG title","headline":"Attribute headline","caption":"Café terrace",
			"creator":["PNG Author"],"copyright":"PNG Copyright","location":{"city":"Attribute City"},
			"captured_at":"2023-11-04T07:15:00"}`},
		{"PNG UTF-8 iTXt and RFC 1123 creation time", "png", makePNG(t, img,
			iTXt("Description", "Quai à l'aube"),
			tEXt("Creation Time", "Wed, 01 May 2024 16:30:00 +0000")), `{
			"width":8,"height":6,"format":"png","exif_orientation":1,
			"caption":"Quai à l'aube","captured_at":"2024-05-01T16:30:00Z"}`},
		{"WebP EXIF and XMP chunks", "webp", makeWebP(8, 6, color.NRGBA{R: 1, G: 2, B: 3, A: 255},
			append([]byte(exifPrefix), sampleEXIF(le, 5)...), xmpPacket(sampleXMPAttributes)), `{
			"width":8,"height":6,"format":"webp","exif_orientation":5,
			"camera":{"make":"ExampleCam","model":"ExampleCam Model 7","lens":"Example 35mm f/1.4"},
			"exposure":{"f_number":2.8,"exposure_time_s":0.004,"iso":200,"focal_length_mm":35},
			"headline":"Attribute headline","caption":"EXIF description","creator":["EXIF Artist"],
			"copyright":"EXIF Copyright","location":{"city":"Attribute City"},
			"captured_at":"2023-11-04T07:15:00"}`},
		{"sanitized and bounded values", "jpeg", makeJPEG(t, img, iptcSegment(photoshopIRB(
			iimDataset{2, 105, "  Line\x01one\r\n\tline   two \x7f"},
			iimDataset{2, 120, long},
			iimDataset{2, 25, "\xff\xfe"},
			iimDataset{2, 25, "   "},
		))), `{
			"width":8,"height":6,"format":"jpeg","exif_orientation":1,
			"headline":"Line one line two","caption":"` + long[:maxCaptionRunes] + `",
			"keywords":["ÿþ"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, want := metadataJSON(t, tc.data, tc.format), canonicalJSON(t, tc.want); got != want {
				t.Fatalf("extension\n got %s\nwant %s", got, want)
			}
		})
	}
}

// Capture dates are normalized to the ISO 8601 subset the extension declares;
// impossible dates are dropped rather than guessed.
func TestDateNormalization(t *testing.T) {
	for _, tc := range []struct{ got, want string }{
		{normalizeDate("2024-05-01T18:30:00+02:00"), "2024-05-01T18:30:00+02:00"},
		{normalizeDate("2024:05:01 18:30:00"), "2024-05-01T18:30:00"},
		{normalizeDate("2024-05-01T18:30:00.25Z"), "2024-05-01T18:30:00.25Z"},
		{normalizeDate("2024-05-01T18:30+0130"), "2024-05-01T18:30:00+01:30"},
		{normalizeDate("2024-05"), "2024-05"},
		{normalizeDate("2024-05-01+02:00"), "2024-05-01"},
		{normalizeDate("0000:00:00 00:00:00"), ""},
		{normalizeDate("2023-02-29"), ""},
		{normalizeDate("2024-05-01T24:00:00"), ""},
		{normalizeDate("2024-05-01T18:30:00+25:00"), ""},
		{normalizeDate("yesterday"), ""},
		{iptcDate("20240501", "183000+0200"), "2024-05-01T18:30:00+02:00"},
		{iptcDate("20240501", "garbage"), "2024-05-01"},
		{iptcDate("20240501", "993000"), "2024-05-01"},
		{pngDate("Wed, 01 May 2024 16:30:00 GMT"), "2024-05-01T16:30:00Z"},
		{pngDate("Wed, 01 May 2024 16:30:00 +0200"), "2024-05-01T16:30:00+02:00"},
		{pngDate("2024-05-01"), "2024-05-01"},
	} {
		if tc.got != tc.want {
			t.Errorf("got %q, want %q", tc.got, tc.want)
		}
	}
}

// hostileInputs are malformed metadata structures inside otherwise readable
// images, plus raw garbage for the parsers themselves.
func hostileInputs(t testing.TB) map[string][]byte {
	img := fillImage(8, 6, gray)
	tiffHeader := []byte("II*\x00\x08\x00\x00\x00")
	entry := func(tag, typ uint16, count, value uint32) []byte {
		b := le.AppendUint16(nil, tag)
		b = le.AppendUint16(b, typ)
		b = le.AppendUint32(b, count)
		return le.AppendUint32(b, value)
	}
	ifd := func(entries ...[]byte) []byte {
		b := append([]byte{}, tiffHeader...)
		b = le.AppendUint16(b, uint16(len(entries)))
		for _, e := range entries {
			b = append(b, e...)
		}
		return le.AppendUint32(b, 0)
	}
	full := makeJPEG(t, img, exifSegment(sampleEXIF(le, 6)), iptcSegment(sampleIPTC()), xmpSegment(xmpPacket(sampleXMPElements)))
	// Past the depth guard, yet small enough for one JPEG segment.
	deep := strings.Repeat("<a>", maxXMPDepth+36) + strings.Repeat("</a>", maxXMPDepth+36)
	entities := `<!DOCTYPE x [<!ENTITY a "aaaaaaaaaa"><!ENTITY b "&a;&a;&a;&a;&a;&a;&a;&a;&a;&a;">]>` +
		string(xmpPacket(`<rdf:Description xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:rights>&b;&b;&b;</dc:rights></rdf:Description>`))
	inputs := map[string][]byte{
		"IFD entry count beyond data":   makeJPEG(t, img, exifSegment(append(append([]byte{}, tiffHeader...), 0xff, 0xff))),
		"value offset beyond data":      makeJPEG(t, img, exifSegment(ifd(entry(tagMake, 2, 64, 0xfffffff0)))),
		"value count overflows":         makeJPEG(t, img, exifSegment(ifd(entry(tagMake, 5, 0xffffffff, 8)))),
		"EXIF IFD points at IFD0":       makeJPEG(t, img, exifSegment(ifd(entry(tagExifIFD, 4, 1, 8)))),
		"EXIF IFD offset beyond data":   makeJPEG(t, img, exifSegment(ifd(entry(tagExifIFD, 4, 1, 0xffffffff)))),
		"orientation out of range":      makeJPEG(t, img, exifSegment(ifd(entry(tagOrientation, 3, 1, 9)))),
		"rational with zero":            makeJPEG(t, img, exifSegment(buildTIFF(le, nil, []tiffEntry{rationalTag(le, tagFNumber, 1, 0), rationalTag(le, tagExposureTime, 0, 1)}))),
		"unknown TIFF byte order":       makeJPEG(t, img, exifSegment([]byte("XX*\x00\x08\x00\x00\x00"))),
		"IIM length beyond data":        makeJPEG(t, img, iptcSegment(append(photoshopIRB(), 0x1c, 2, 105, 0x7f, 0xff))),
		"IIM extended length":           makeJPEG(t, img, iptcSegment(append([]byte(photoshopPrefix+"8BIM\x04\x04\x00\x00\x00\x00\x00\x05"), 0x1c, 2, 120, 0x80, 0x04))),
		"8BIM size beyond data":         makeJPEG(t, img, iptcSegment([]byte(photoshopPrefix+"8BIM\x04\x04\x00\x00\xff\xff\xff\xff"))),
		"8BIM name beyond data":         makeJPEG(t, img, iptcSegment([]byte(photoshopPrefix+"8BIM\x04\x04\xff"))),
		"XMP nested beyond depth":       makeJPEG(t, img, xmpSegment(xmpPacket(deep))),
		"XMP internal entities":         makeJPEG(t, img, xmpSegment([]byte(entities))),
		"XMP unterminated":              makeJPEG(t, img, xmpSegment([]byte(`<rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#"><rdf:Description xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title><rdf:Alt><rdf:li>`))),
		"PNG chunk length beyond data":  append([]byte(pngSignature), 0x7f, 0xff, 0xff, 0xff, 't', 'E', 'X', 't'),
		"PNG zTXt not zlib":             makePNG(t, img, pngChunk("zTXt", []byte("Title\x00\x00not zlib"))),
		"PNG iTXt truncated":            makePNG(t, img, pngChunk("iTXt", []byte("Title\x00\x01"))),
		"PNG iTXt unknown compression":  makePNG(t, img, pngChunk("iTXt", []byte("Title\x00\x01\x07\x00\x00x"))),
		"WebP chunk size beyond data":   append([]byte("RIFF\x00\x00\x00\x00WEBPEXIF"), 0xff, 0xff, 0xff, 0x7f),
		"JPEG segment length too short": {0xff, 0xd8, 0xff, 0xe1, 0x00, 0x01, 0xff, 0xd9},
		"garbage":                       []byte("\x00\x01\x02 not an image at all \xff\xd8\xff"),
		"full photo":                    full,
	}
	// Every truncation of the metadata segments of a fully annotated photo.
	for n := 0; n < len(full) && n < 4096; n += 7 {
		inputs["full photo truncated at "+strconv.Itoa(n)] = full[:n]
	}
	return inputs
}

// checkMetadata asserts the invariants of any merged metadata: published
// values are valid text within their bounds.
func checkMetadata(t testing.TB, m imageMeta) {
	strs := []string{m.title, m.headline, m.credit, m.source, m.copyright, m.sublocation, m.city, m.state, m.country, m.cameraMake, m.cameraModel, m.lens}
	for _, s := range strs {
		if !utf8.ValidString(s) || strings.ContainsRune(s, 0) || utf8.RuneCountInString(s) > maxFieldRunes {
			t.Fatalf("unsafe field %q", s)
		}
	}
	if utf8.RuneCountInString(m.caption) > maxCaptionRunes || !utf8.ValidString(m.caption) || len(m.keywords) > maxKeywords || len(m.creators) > maxCreators {
		t.Fatalf("unbounded metadata %+v", m)
	}
	for list, limit := range map[*[]string]int{&m.keywords: maxKeywordRunes, &m.creators: maxFieldRunes} {
		for _, v := range *list {
			if v == "" || v != clean(v, limit) || strings.ContainsRune(v, 0) {
				t.Fatalf("unsafe list value %q", v)
			}
		}
	}
	if m.orientation < 1 || m.orientation > 8 {
		t.Fatalf("orientation %d", m.orientation)
	}
	if m.capturedAt != "" && normalizeDate(m.capturedAt) != m.capturedAt {
		t.Fatalf("captured_at %q is not normalized", m.capturedAt)
	}
}

// Malformed metadata never panics, and what survives is still bounded text.
// go test runs the seed corpus; go test -fuzz=FuzzMetadata explores further.
func FuzzMetadata(f *testing.F) {
	for _, data := range hostileInputs(f) {
		f.Add(data)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		for _, format := range []string{"jpeg", "png", "webp"} {
			checkMetadata(t, extractMetadata(data, imageHeader{format: format, width: 1, height: 1}))
		}
		_ = parseEXIF(data)
		_ = parseIPTC(data)
		_ = parseXMP(data)
	})
}

// TestFirstRealValueWins owns the rules that keep one damaged or repeated
// metadata entry from hiding or replacing a real one, and how odd values read.
func TestFirstRealValueWins(t *testing.T) {
	// A blank XMP attribute does not hide the element form of the property.
	x := parseXMP(xmpPacket(`<rdf:Description xmlns:photoshop="` + nsPhotoshop + `" photoshop:Headline=" "><photoshop:Headline>Harbour at dusk</photoshop:Headline></rdf:Description>`))
	if got := x[xml.Name{Space: nsPhotoshop, Local: "Headline"}]; len(got) != 1 || got[0] != "Harbour at dusk" {
		t.Fatalf("XMP headline %q", got)
	}
	// A blank IIM dataset (NULs and spaces) does not block a later one.
	photo := makeJPEG(t, fillImage(4, 4, gray), iptcSegment(photoshopIRB(iimDataset{2, 105, " \x00 "}, iimDataset{2, 105, "Harbour at dusk"})))
	if m := extractMetadata(photo, imageHeader{format: "jpeg", width: 4, height: 4}); m.headline != "Harbour at dusk" {
		t.Fatalf("IPTC headline %q", m.headline)
	}
	// A repeated EXIF tag is skipped: the first entry is the value.
	if ex := parseEXIF(buildTIFF(binary.LittleEndian, []tiffEntry{asciiTag(tagMake, "Example Optics"), asciiTag(tagMake, "Other")}, nil)); ex.make != "Example Optics" {
		t.Fatalf("EXIF make %q", ex.make)
	}
	// A malformed offset keeps the bare EXIF date instead of dropping it.
	if got := normalizeDate(exifDate("2026:05:04 18:30:00", "+25:99")); got != "2026-05-04T18:30:00" {
		t.Fatalf("date with malformed offset %q", got)
	}
	if got := normalizeDate(exifDate("2026:05:04 18:30:00", "+02:00")); got != "2026-05-04T18:30:00+02:00" {
		t.Fatalf("date with offset %q", got)
	}
	// Format characters such as a bidi override never reach published text.
	if got := clean("Harbour\u202eat\u200b dusk\ufeff", maxFieldRunes); got != "Harbour at dusk" {
		t.Fatalf("cleaned %q", got)
	}
}

// cleanReference is the previous multi-pass clean implementation, kept as a
// parity oracle and benchmark baseline.
func cleanReference(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	s = strings.ToValidUTF8(s, "")
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) > limit {
		s = strings.TrimSpace(string([]rune(s)[:limit]))
	}
	return s
}

// decodeTextScalar is the previous decodeText implementation using a scalar
// byte loop, kept as a parity oracle and benchmark baseline.
func decodeTextScalar(b []byte) string {
	if i := indexByteScalar(b, 0); i >= 0 {
		b = b[:i]
	}
	if utf8.Valid(b) {
		return string(b)
	}
	runes := make([]rune, len(b))
	for i, c := range b {
		runes[i] = rune(c)
	}
	return string(runes)
}

func indexByteScalar(b []byte, c byte) int {
	for i, v := range b {
		if v == c {
			return i
		}
	}
	return -1
}

func TestCleanParity(t *testing.T) {
	// Explicit expectations for tricky cases so regressions cannot be masked by
	// a shared mistake in the reference oracle.
	explicit := []struct {
		name  string
		in    string
		limit int
		want  string
	}{
		{"empty", "", 10, ""},
		{"zero limit", "hello", 0, ""},
		{"negative limit", "hello", -1, ""},
		{"clean ascii exact limit", "hello", 5, "hello"},
		{"clean ascii with single space", "hello world", 11, "hello world"},
		{"leading and trailing space", "  hello world  ", 20, "hello world"},
		{"repeated spaces", "hello   world", 20, "hello world"},
		{"all spaces", "   \t\r\n  ", 20, ""},
		{"invalid utf8 dropped without space", "a\xffb", 10, "ab"},
		{"invalid utf8 run dropped", "a\xff\xfe\x80b", 10, "ab"},
		{"invalid utf8 inside spaces", "a \xff b", 10, "a b"},
		{"invalid utf8 truncated multibyte", "a\xe2\x80b\xf0\x9f\x98c", 10, "abc"},
		{"invalid utf8 overlong and surrogate", "a\xc0\xafb\xed\xa0\x80c", 10, "abc"},
		{"invalid utf8 only", "\xff\xfe\x80", 10, ""},
		{"valid U+FFFD kept while invalid dropped", "a\xef\xbf\xbd\xffb", 10, "a\ufffdb"},
		{"ascii control chars", "\x00a\x01b\x1fc\x7fd", 20, "a b c d"},
		{"c1 control chars", "a\u0080b\u0085c\u009fd", 20, "a b c d"},
		{"bidi overrides and isolates (Cf)", "a\u202eb\u202ac\u202cd\u2066e\u2069f", 20, "a b c d e f"},
		{"zero-width BOM soft-hyphen (Cf)", "\ufeffa\u200bb\u200cc\u200dd\u00ade\u200ef\u200fg", 20, "a b c d e f g"},
		{"line and paragraph separators", "a\u2028b\u2029c\u2028\u2029d", 20, "a b c d"},
		{"unicode spaces", "a\u00a0b\u2000c\u202fd\u3000e", 20, "a b c d e"},
		{"limit cuts at word end", "abc def", 3, "abc"},
		{"limit cuts on space trims trailing", "abc def", 4, "abc"},
		{"limit includes next word char", "abc def", 5, "abc d"},
		{"limit 1 with spaces", "  a b  ", 1, "a"},
		{"limit cuts multibyte on space", "éé éé", 3, "éé"},
		{"limit includes multibyte after space", "éé éé", 4, "éé é"},
		{"limit with cf separator at boundary", "ab\u202ecd", 3, "ab"},
		{"limit with U+2028 at boundary", "ab\u2028cd", 3, "ab"},
		{"limit with invalid utf8 before boundary", "ab\xffcd", 3, "abc"},
		{"limit with invalid utf8 inside boundary space", "ab \xff cd", 3, "ab"},
		{"4-byte emoji rune counting", "🌅🌄 🌊🏄", 3, "🌅🌄"},
		{"4-byte emoji past space", "🌅🌄 🌊🏄", 4, "🌅🌄 🌊"},
		{"max int limit clean", "Harbour at dusk", math.MaxInt, "Harbour at dusk"},
		{"max int limit dirty", "  Café\u202eterrace  ", math.MaxInt, "Café terrace"},
	}
	for _, tc := range explicit {
		t.Run(tc.name, func(t *testing.T) {
			got := clean(tc.in, tc.limit)
			if got != tc.want {
				t.Fatalf("clean(%q, %d) = %q, want %q", tc.in, tc.limit, got, tc.want)
			}
			if tc.limit >= 0 {
				if ref := cleanReference(tc.in, tc.limit); got != ref {
					t.Fatalf("clean(%q, %d) = %q, reference = %q", tc.in, tc.limit, got, ref)
				}
			}
		})
	}

	// Exhaustive limit sweep over a wide variety of inputs.
	inputs := []string{
		"",
		" ",
		"a",
		"ab",
		"a b",
		"  a  b  c  ",
		"Harbour at dusk",
		"Harbour  at dusk",
		"Harbour at dusk ",
		" Harbour at dusk",
		"Line\x01one\r\n\tline   two \x7f",
		"\ufeff\u202eHarbour\u200b\u2028at\u2029dusk\u00a0\u3000!",
		"Café\xff terrace\xfe\x80 \xef\xbf\xbd 夕暮れ 🌅🌄",
		"\xff\xfe\xc0\xaf\xed\xa0\x80",
		"a\xffb\xfec\xe2\x80d",
		"a \xff b \xe2\x80 c \xef\xbf\xbd d",
		"éé\u200bçç\u2028üü\u2029öö",
		strings.Repeat("a ", 20),
		strings.Repeat("é ", 20),
	}
	limits := []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 15, 16, 20, 32, 64, 200}
	for _, in := range inputs {
		for _, limit := range limits {
			got := clean(in, limit)
			want := cleanReference(in, limit)
			if got != want {
				t.Fatalf("clean(%q, %d) = %q, want %q", in, limit, got, want)
			}
		}
	}

	// Randomized mixed corpus covering arbitrary combinations of ASCII,
	// controls, Cf, Unicode spaces, multibyte runes, and invalid UTF-8 bytes.
	alphabet := []string{
		"a", "Z", "0", " ", "  ", "\t", "\n", "\r", "\x00", "\x01", "\x7f",
		"\u0085", "\u00a0", "\u00ad", "\u200b", "\u200d", "\u2028", "\u2029",
		"\u202e", "\u2066", "\u3000", "\ufeff", "\ufffd",
		"é", "ü", "日", "🌅",
		"\xff", "\xfe", "\x80", "\xc0\xaf", "\xe2\x80", "\xed\xa0\x80",
	}
	rng := rand.New(rand.NewPCG(42, 99))
	var sb strings.Builder
	for range 500 {
		sb.Reset()
		n := rng.IntN(24)
		for range n {
			sb.WriteString(alphabet[rng.IntN(len(alphabet))])
		}
		in := sb.String()
		for _, limit := range []int{0, 1, 2, 3, 5, 8, 13, 32} {
			got := clean(in, limit)
			want := cleanReference(in, limit)
			if got != want {
				t.Fatalf("random clean(%q, %d) = %q, want %q", in, limit, got, want)
			}
		}
	}
}

func TestCleanAllUnicodeCodePoints(t *testing.T) {
	// Verify every valid Unicode scalar value matches the exact separator
	// classification of the reference pipeline.
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if r >= 0xD800 && r <= 0xDFFF {
			continue
		}
		var buf [utf8.UTFMax + 2]byte
		buf[0] = 'a'
		n := utf8.EncodeRune(buf[1:], r)
		buf[1+n] = 'b'
		in := string(buf[:2+n])
		wantSep := unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' || unicode.IsSpace(r)
		want := in
		if wantSep {
			want = "a b"
		}
		if got := clean(in, 10); got != want {
			t.Fatalf("U+%04X: clean(%q, 10) = %q, want %q", r, in, got, want)
		}
	}
}

func TestCleanAllocations(t *testing.T) {
	zeroAllocCases := []struct {
		name  string
		in    string
		limit int
	}{
		{"empty", "", maxFieldRunes},
		{"clean ascii short", "Harbour at dusk", maxFieldRunes},
		{"clean ascii exact limit", "Harbour at dusk", len("Harbour at dusk")},
		{"clean ascii caption", strings.Repeat("Harbour at dusk. ", 20)[:339], maxCaptionRunes},
		{"all blank", "   \t\r\n\x00\u202e\ufeff   ", maxFieldRunes},
		{"all invalid utf8", "\xff\xfe\x80\xc0", maxFieldRunes},
	}
	for _, tc := range zeroAllocCases {
		t.Run(tc.name, func(t *testing.T) {
			allocs := testing.AllocsPerRun(100, func() {
				_ = clean(tc.in, tc.limit)
			})
			if allocs != 0 {
				t.Fatalf("clean(%q, %d): %.1f allocs/op, want 0", tc.in, tc.limit, allocs)
			}
		})
	}

	singleAllocCases := []struct {
		name  string
		in    string
		limit int
	}{
		{"dirty ascii", "  Line\x01one\r\n\tline   two \x7f", maxFieldRunes},
		{"utf8 within limit", "Quai à l'aube / Café terrace", maxFieldRunes},
		{"truncated ascii", strings.Repeat("a", maxCaptionRunes+200), maxCaptionRunes},
	}
	for _, tc := range singleAllocCases {
		t.Run(tc.name, func(t *testing.T) {
			allocs := testing.AllocsPerRun(100, func() {
				_ = clean(tc.in, tc.limit)
			})
			if allocs != 1 {
				t.Fatalf("clean(%q, %d): %.1f allocs/op, want 1", tc.in, tc.limit, allocs)
			}
		})
	}
}

func TestDecodeTextParity(t *testing.T) {
	longASCII := bytes.Repeat([]byte("Harbour at dusk. "), 128)
	longWithNUL := append(append([]byte{}, longASCII...), 0, 'x', 'y')
	cases := [][]byte{
		nil,
		{},
		{0},
		[]byte("Harbour at dusk"),
		[]byte("Harbour at dusk\x00trailing"),
		[]byte("Caf\xe9 terrace"),
		[]byte("Caf\xe9 terrace\x00ignored"),
		[]byte("Quai à l'aube\x00ignored"),
		longASCII,
		longWithNUL,
	}
	for i, b := range cases {
		if got, want := decodeText(b), decodeTextScalar(b); got != want {
			t.Fatalf("case %d: decodeText = %q, want %q", i, got, want)
		}
	}
}

var benchStringSink string

func BenchmarkClean(b *testing.B) {
	cases := []struct {
		name  string
		in    string
		limit int
	}{
		{"clean_ascii_short", "Harbour at dusk", maxFieldRunes},
		{"clean_ascii_caption", strings.Repeat("Fishing boats moored along the old harbour wall. ", 6)[:293], maxCaptionRunes},
		{"dirty_ws_ctrl_cf", "  Fishing\tboats\r\nmoored   along\x01the\u202eold\u200b harbour\u2028wall.\ufeff  ", maxCaptionRunes},
		{"utf8_multilingual", "Quai à l'aube / 夕暮れの港 / Café terrace", maxCaptionRunes},
		{"invalid_utf8", "Harbour\xff\xfe at\xe2\x80 dusk \xc0\xaf", maxFieldRunes},
		{"truncated_ascii", strings.Repeat("Harbour at dusk. ", 150), maxCaptionRunes},
		{"truncated_utf8", strings.Repeat("Quai à l'aube. ", 180), maxCaptionRunes},
		{"all_blank", "   \t\r\n\x00  ", maxFieldRunes},
	}
	for _, tc := range cases {
		b.Run(tc.name+"/old", func(b *testing.B) {
			b.ReportAllocs()
			var out string
			for b.Loop() {
				out = cleanReference(tc.in, tc.limit)
			}
			benchStringSink = out
		})
		b.Run(tc.name+"/new", func(b *testing.B) {
			b.ReportAllocs()
			var out string
			for b.Loop() {
				out = clean(tc.in, tc.limit)
			}
			benchStringSink = out
		})
	}
}

func BenchmarkDecodeText(b *testing.B) {
	makePayload := func(n int, nulAt int) []byte {
		p := bytes.Repeat([]byte("Harbour at dusk. "), (n/17)+1)[:n]
		if nulAt >= 0 && nulAt < n {
			p[nulAt] = 0
		}
		return p
	}
	cases := []struct {
		name string
		in   []byte
	}{
		{"short_24_nul", makePayload(24, 18)},
		{"caption_256_nul", makePayload(256, 240)},
		{"caption_2048_nul", makePayload(2048, 2000)},
		{"caption_2048_no_nul", makePayload(2048, -1)},
	}
	for _, tc := range cases {
		b.Run(tc.name+"/scalar", func(b *testing.B) {
			b.ReportAllocs()
			var out string
			for b.Loop() {
				out = decodeTextScalar(tc.in)
			}
			benchStringSink = out
		})
		b.Run(tc.name+"/simd", func(b *testing.B) {
			b.ReportAllocs()
			var out string
			for b.Loop() {
				out = decodeText(tc.in)
			}
			benchStringSink = out
		})
	}
}

var benchMetaSink imageMeta

func BenchmarkExtractMetadata(b *testing.B) {
	img := fillImage(8, 6, gray)
	photo := makeJPEG(b, img,
		exifSegment(sampleEXIF(le, 6)),
		iptcSegment(sampleIPTC()),
		xmpSegment(xmpPacket(sampleXMPElements)),
	)
	h := imageHeader{format: "jpeg", width: 8, height: 6}
	b.ReportAllocs()
	var m imageMeta
	for b.Loop() {
		m = extractMetadata(photo, h)
	}
	benchMetaSink = m
}
