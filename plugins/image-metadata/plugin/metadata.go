package plugin

import (
	"bytes"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Value bounds, in Unicode code points. They keep the published extensions
// well under the engine's 64 KiB extension budget even when every character
// needs a JSON escape.
const (
	maxListValues   = 256 // values kept per repeatable source field while parsing
	maxFieldRunes   = 200
	maxCaptionRunes = 2000
	maxKeywords     = 32
	maxKeywordRunes = 64
	maxCreators     = 10
	maxPersons      = 32
)

// imageMeta is the merged, sanitized view of one image.
type imageMeta struct {
	format          string
	width, height   int
	orientation     int
	title, headline string
	caption         string
	persons         []string // IPTC Extension PersonInImage
	keywords        []string
	creators        []string
	credit, source  string
	copyright       string
	sublocation     string
	city, state     string
	country         string
	capturedAt      string
	cameraMake      string
	cameraModel     string
	lens            string
	fNumber         float64
	exposureSeconds float64
	focalLength     float64
	iso             int
}

// extractMetadata merges the embedded metadata of an image. For a field
// present in several sources XMP wins over IPTC IIM, IPTC over PNG text, and
// PNG text over EXIF; keywords are the union of XMP and IPTC, deduplicated
// case-insensitively.
func extractMetadata(data []byte, h imageHeader) imageMeta {
	raw := collectRaw(data, h.format)
	ex := parseEXIF(raw.exif)
	ip := parseIPTC(raw.iptc)
	xm := parseXMP(raw.xmp)
	png := raw.pngText
	m := imageMeta{format: h.format, width: h.width, height: h.height, orientation: 1}
	if ex.orientation != 0 {
		m.orientation = ex.orientation
	}
	field := func(values ...string) string { return firstClean(maxFieldRunes, values...) }
	m.title = field(xm.first(nsDC, "title"), ip.objectName, png["Title"])
	m.headline = field(xm.first(nsPhotoshop, "Headline"), ip.headline)
	m.caption = firstClean(maxCaptionRunes, joinAlternatives(xm.all(nsDC, "description")), ip.caption, png["Description"], ex.description)
	m.persons = cleanList(maxPersons, maxFieldRunes, xm.all(nsIPTCExt, "PersonInImage"))
	m.keywords = cleanList(maxKeywords, maxKeywordRunes, xm.all(nsDC, "subject"), ip.keywords)
	m.creators = cleanList(maxCreators, maxFieldRunes, xm.all(nsDC, "creator"))
	if len(m.creators) == 0 {
		m.creators = cleanList(maxCreators, maxFieldRunes, ip.byline)
	}
	if len(m.creators) == 0 {
		if creator := field(png["Author"], ex.artist); creator != "" {
			m.creators = []string{creator}
		}
	}
	m.credit = field(xm.first(nsPhotoshop, "Credit"), ip.credit)
	m.source = field(xm.first(nsPhotoshop, "Source"), ip.source)
	m.copyright = field(xm.first(nsDC, "rights"), ip.copyright, png["Copyright"], ex.copyright)
	m.sublocation = field(xm.first(nsIPTCCore, "Location"), ip.sublocation)
	m.city = field(xm.first(nsPhotoshop, "City"), ip.city)
	m.state = field(xm.first(nsPhotoshop, "State"), ip.state)
	m.country = field(xm.first(nsPhotoshop, "Country"), ip.country)
	m.capturedAt = firstDate(
		normalizeDate(xm.first(nsPhotoshop, "DateCreated")),
		normalizeDate(xm.first(nsXMP, "CreateDate")),
		iptcDate(ip.dateCreated, ip.timeCreated),
		normalizeDate(exifDate(ex.dateTimeOriginal, ex.offsetTimeOriginal)),
		pngDate(png["Creation Time"]),
		normalizeDate(exifDate(ex.dateTime, "")),
	)
	m.cameraMake = field(ex.make)
	m.cameraModel = field(ex.model)
	m.lens = field(ex.lens)
	if v, ok := positive(ex.fNumber.value()); ok {
		m.fNumber = round(v, 2)
	}
	if v, ok := positive(ex.focalLength.value()); ok {
		m.focalLength = round(v, 2)
	}
	if v, ok := positive(ex.exposureTime.value()); ok {
		m.exposureSeconds = round(v, 6)
	}
	m.iso = ex.iso
	return m
}

// decodeText reads bytes up to the first NUL as UTF-8, or as ISO 8859-1
// when they are not valid UTF-8 (EXIF ASCII, PNG tEXt and IIM without a
// declared character set are commonly either).
func decodeText(b []byte) string {
	if i := bytes.IndexByte(b, 0); i >= 0 {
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

// isCleanSpace reports whether a non-ASCII rune acts as collapsible whitespace
// in clean: control characters, Unicode format characters (Cf covers bidi
// overrides like U+202E, zero-width and BOM characters), Unicode whitespace,
// and line/paragraph separators.
func isCleanSpace(r rune) bool {
	return unicode.IsControl(r) || unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029'
}

// clean returns s as valid UTF-8 on one line: control and format characters
// become spaces, runs of white space collapse, and the result keeps at most
// limit code points.
func clean(s string, limit int) string {
	if limit <= 0 || s == "" {
		return ""
	}
	// Zero-alloc fast path: already clean, space-collapsed printable ASCII
	// within the rune limit.
	if len(s) <= limit && s[0] != ' ' && s[len(s)-1] != ' ' {
		prevSpace := false
		cleanASCII := true
		for i := 0; i < len(s); i++ {
			c := s[i]
			if c > ' ' && c < 0x7f {
				prevSpace = false
				continue
			}
			if c == ' ' && !prevSpace {
				prevSpace = true
				continue
			}
			cleanASCII = false
			break
		}
		if cleanASCII {
			return s
		}
	}

	var b strings.Builder
	runes := 0
	needSpace := false

	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			if c > ' ' && c < 0x7f {
				if needSpace {
					if limit-runes < 2 {
						break
					}
					b.WriteByte(' ')
					runes++
					needSpace = false
				} else if runes == 0 {
					b.Grow(min(len(s)-i, limit))
				}
				start := i
				rem := limit - runes
				end := len(s)
				if rem < end-i {
					end = i + rem
				}
				for i++; i < end; i++ {
					if s[i] <= ' ' || s[i] >= 0x7f {
						break
					}
				}
				b.WriteString(s[start:i])
				runes += i - start
				if runes == limit {
					break
				}
				continue
			}
			if runes > 0 {
				needSpace = true
			}
			i++
			continue
		}

		start := i
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		if r == utf8.RuneError && size == 1 {
			continue
		}
		if isCleanSpace(r) {
			if runes > 0 {
				needSpace = true
			}
			continue
		}
		if needSpace {
			if limit-runes < 2 {
				break
			}
			b.WriteByte(' ')
			runes++
			needSpace = false
		} else if runes == 0 {
			remBytes := len(s) - start
			if limit <= remBytes/utf8.UTFMax {
				remBytes = limit * utf8.UTFMax
			}
			b.Grow(remBytes)
		}
		b.WriteString(s[start:i])
		runes++
		if runes == limit {
			break
		}
	}
	return b.String()
}

func firstClean(limit int, values ...string) string {
	for _, v := range values {
		if v = clean(v, limit); v != "" {
			return v
		}
	}
	return ""
}

// cleanList concatenates the lists, cleans each value and drops empty and
// case-insensitive duplicates, keeping at most limit values.
func cleanList(limit, runes int, lists ...[]string) []string {
	var out []string
	seen := map[string]bool{}
	for _, list := range lists {
		for _, v := range list {
			v = clean(v, runes)
			key := strings.ToLower(v)
			if v == "" || seen[key] {
				continue
			}
			if len(out) == limit {
				return out
			}
			seen[key] = true
			out = append(out, v)
		}
	}
	return out
}

// joinAlternatives joins the language alternatives of a multilingual XMP
// text (x-default first) so every language stays searchable.
func joinAlternatives(values []string) string {
	var kept []string
	for _, v := range values {
		if v = clean(v, maxCaptionRunes); v != "" {
			kept = append(kept, v)
		}
	}
	return strings.Join(kept, " / ")
}

func firstDate(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

var dateTimePattern = regexp.MustCompile(`^(\d{4})(?:[-:](\d{2})(?:[-:](\d{2})(?:[T ](\d{2}):(\d{2})(?::(\d{2})(\.\d{1,9})?)?)?)?)?\s*(Z|[+-]\d{2}:?\d{2})?$`)

// normalizeDate turns an ISO 8601 (XMP) or EXIF ("2006:01:02 15:04:05")
// date into YYYY[-MM[-DD[THH:MM:SS[.f][Z|±HH:MM]]]], or "" when it is not a
// real calendar date. A zone is kept only with a time of day.
func normalizeDate(s string) string {
	m := dateTimePattern.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return ""
	}
	atoi := func(v string) int { n, _ := strconv.Atoi(v); return n }
	year := atoi(m[1])
	if year < 1 {
		return ""
	}
	if m[2] == "" {
		return m[1]
	}
	month := atoi(m[2])
	if month < 1 || month > 12 {
		return ""
	}
	if m[3] == "" {
		return m[1] + "-" + m[2]
	}
	day := atoi(m[3])
	if day < 1 || time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC).Day() != day {
		return ""
	}
	out := m[1] + "-" + m[2] + "-" + m[3]
	if m[4] == "" {
		return out
	}
	sec := m[6]
	if sec == "" {
		sec = "00"
	}
	if atoi(m[4]) > 23 || atoi(m[5]) > 59 || atoi(sec) > 59 {
		return ""
	}
	out += "T" + m[4] + ":" + m[5] + ":" + sec + m[7]
	switch zone := strings.ReplaceAll(m[8], ":", ""); {
	case zone == "Z":
		out += "Z"
	case zone != "":
		if atoi(zone[1:3]) > 23 || atoi(zone[3:5]) > 59 {
			return ""
		}
		out += zone[:3] + ":" + zone[3:]
	}
	return out
}

// exifDate joins an EXIF date and its OffsetTime* companion; a malformed
// offset leaves the bare date rather than losing it.
func exifDate(dateTime, offset string) string {
	dateTime = strings.TrimSpace(dateTime)
	if offset = strings.TrimSpace(offset); dateTime != "" && len(offset) == 6 && normalizeDate(dateTime+offset) != "" {
		return dateTime + offset
	}
	return dateTime
}

var iptcDatePattern = regexp.MustCompile(`^(\d{4})(\d{2})(\d{2})$`)
var iptcTimePattern = regexp.MustCompile(`^(\d{2})(\d{2})(\d{2})([+-]\d{4})?$`)

// iptcDate joins IIM DateCreated (CCYYMMDD) and TimeCreated (HHMMSS±HHMM).
func iptcDate(date, clock string) string {
	d := iptcDatePattern.FindStringSubmatch(strings.TrimSpace(date))
	if d == nil {
		return ""
	}
	s := d[1] + "-" + d[2] + "-" + d[3]
	if t := iptcTimePattern.FindStringSubmatch(strings.TrimSpace(clock)); t != nil {
		s += "T" + t[1] + ":" + t[2] + ":" + t[3] + t[4]
	}
	if v := normalizeDate(s); v != "" {
		return v
	}
	return normalizeDate(s[:10])
}

// pngDate reads the PNG "Creation Time" keyword, which the PNG specification
// recommends to write in RFC 1123 form.
func pngDate(s string) string {
	s = strings.TrimSpace(s)
	for _, layout := range []string{time.RFC1123Z, time.RFC1123} {
		t, err := time.Parse(layout, s)
		if err != nil {
			continue
		}
		// An abbreviated zone other than UTC/GMT has no reliable offset.
		if name, _ := t.Zone(); layout == time.RFC1123 && name != "UTC" && name != "GMT" {
			return t.Format("2006-01-02T15:04:05")
		}
		if layout == time.RFC1123 {
			t = t.UTC()
		}
		return t.Format(time.RFC3339)
	}
	return normalizeDate(s)
}

// hasZone reports whether a normalized date is an instant (time and zone).
func hasZone(date string) bool {
	return len(date) > 19 && (strings.HasSuffix(date, "Z") || strings.ContainsAny(date[19:], "+-"))
}

// publishedAt turns a normalized capture date into an RFC 3339 instant. EXIF
// and IPTC often record a local time with no zone ("2013-11-18T05:39"); it
// is read as UTC rather than dropped, and a calendar day as its midnight UTC.
// A year or a month alone is too coarse to be an instant.
func publishedAt(date string) string {
	switch {
	case hasZone(date):
		return date
	case len(date) >= 19:
		return date + "Z"
	case len(date) == 10:
		return date + "T00:00:00Z"
	}
	return ""
}

func round(v float64, places int) float64 {
	p := math.Pow(10, float64(places))
	return math.Round(v*p) / p
}
