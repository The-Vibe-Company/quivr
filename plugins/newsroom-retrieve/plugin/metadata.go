package plugin

import (
	"math"
	"strings"
	"time"
	"unicode"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

const (
	minMentionYear = 1900
	maxMentionYear = 2100

	// Quarter-hour fixed-offset zone cache covering the full RFC3339 range
	// [-23:45, +23:45] so numeric timezone offsets parse with zero allocations.
	minCachedZoneQuarter = -23*4 - 3
	maxCachedZoneQuarter = 23*4 + 3
)

var cachedFixedZones = func() [maxCachedZoneQuarter - minCachedZoneQuarter + 1]*time.Location {
	var z [maxCachedZoneQuarter - minCachedZoneQuarter + 1]*time.Location
	for q := minCachedZoneQuarter; q <= maxCachedZoneQuarter; q++ {
		if q == 0 {
			z[q-minCachedZoneQuarter] = time.UTC
		} else {
			z[q-minCachedZoneQuarter] = time.FixedZone("", q*15*60)
		}
	}
	return z
}()

func fixedZoneForOffset(offsetSec int) *time.Location {
	if offsetSec == 0 {
		return time.UTC
	}
	if offsetSec%900 == 0 {
		if q := offsetSec / 900; q >= minCachedZoneQuarter && q <= maxCachedZoneQuarter {
			return cachedFixedZones[q-minCachedZoneQuarter]
		}
	}
	return time.FixedZone("", offsetSec)
}

// monthNames maps folded English and French month names (and common
// abbreviations) to calendar month numbers 1..12.
var monthNames = map[string]int{
	"january": 1, "jan": 1, "janvier": 1, "janv": 1,
	"february": 2, "feb": 2, "fevrier": 2, "fevr": 2,
	"march": 3, "mar": 3, "mars": 3,
	"april": 4, "apr": 4, "avril": 4, "avr": 4,
	"may": 5, "mai": 5,
	"june": 6, "jun": 6, "juin": 6,
	"july": 7, "jul": 7, "juillet": 7, "juil": 7,
	"august": 8, "aug": 8, "aout": 8,
	"september": 9, "sep": 9, "sept": 9, "septembre": 9,
	"october": 10, "oct": 10, "octobre": 10,
	"november": 11, "nov": 11, "novembre": 11,
	"december": 12, "dec": 12, "decembre": 12,
}

type queryDate struct {
	Year  int
	Month int // 0 when year-only, 1..12 when month is specified
}

func appendEvidenceMetadata(parts []string, m *quivrplugin.CommonMetadata) []string {
	if m == nil {
		return parts
	}
	parts = append(parts, m.Source)
	for _, values := range [][]string{m.Author, m.Subjects, m.Tags, m.Country, m.Place, m.Persons} {
		parts = append(parts, values...)
	}
	return parts
}

// metadataTokenSet builds a folded, lightly-stemmed token set from semantic
// CommonMetadata fields (subjects, tags, place, country, author, source, and
// the depicted persons of Plugin API 0.25, counted exactly like subjects).
// Words are streamed directly into a pre-sized map without intermediate slices.
func metadataTokenSet(m *quivrplugin.CommonMetadata) map[string]bool {
	if m == nil {
		return nil
	}
	totalBytes := len(m.Source)
	for _, v := range m.Subjects {
		totalBytes += len(v)
	}
	for _, v := range m.Persons {
		totalBytes += len(v)
	}
	for _, v := range m.Tags {
		totalBytes += len(v)
	}
	for _, v := range m.Place {
		totalBytes += len(v)
	}
	for _, v := range m.Country {
		totalBytes += len(v)
	}
	for _, v := range m.Author {
		totalBytes += len(v)
	}
	if totalBytes == 0 {
		return nil
	}
	totalItems := len(m.Subjects) + len(m.Persons) + len(m.Tags) + len(m.Place) + len(m.Country) + len(m.Author)
	if m.Source != "" {
		totalItems++
	}
	hint := min(max(totalItems, totalBytes/7+1), 256)

	var set map[string]bool
	for _, v := range m.Subjects {
		set = addMetadataTokens(set, hint, v)
	}
	for _, v := range m.Persons {
		set = addMetadataTokens(set, hint, v)
	}
	for _, v := range m.Tags {
		set = addMetadataTokens(set, hint, v)
	}
	for _, v := range m.Place {
		set = addMetadataTokens(set, hint, v)
	}
	for _, v := range m.Country {
		set = addMetadataTokens(set, hint, v)
	}
	for _, v := range m.Author {
		set = addMetadataTokens(set, hint, v)
	}
	set = addMetadataTokens(set, hint, m.Source)
	return set
}

// addMetadataTokens streams content tokens from s directly into set, allocating
// set lazily with capacity hint on the first emitted token so blank/stopword
// metadata keeps returning nil.
func addMetadataTokens(set map[string]bool, hint int, s string) map[string]bool {
	if s == "" {
		return set
	}
	start := -1
	for i, r := range s {
		if contentSeparator(r) {
			if start >= 0 {
				if tok := contentToken(s[start:i]); tok != "" {
					if set == nil {
						set = make(map[string]bool, hint)
					}
					set[tok] = true
				}
				start = -1
			}
		} else if start < 0 {
			start = i
		}
	}
	if start >= 0 {
		if tok := contentToken(s[start:]); tok != "" {
			if set == nil {
				set = make(map[string]bool, hint)
			}
			set[tok] = true
		}
	}
	return set
}

// parsePublishedAt parses CommonMetadata.PublishedAt (RFC3339 / RFC3339Nano),
// normalizing lowercase 't'/'z' separators permitted by common-metadata.schema.json.
func parsePublishedAt(m *quivrplugin.CommonMetadata) (time.Time, bool) {
	if m == nil {
		return time.Time{}, false
	}
	raw := strings.TrimSpace(m.PublishedAt)
	// Even with Go's permissive single-digit hour fallback, RFC3339Nano needs
	// at least 19 bytes ("2006-01-02T5:04:05Z").
	if len(raw) < 19 {
		return time.Time{}, false
	}
	if t, ok := parseRFC3339ASCII(raw); ok {
		return t, true
	}
	t, err := time.Parse(time.RFC3339Nano, strings.ToUpper(raw))
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

func parseFourDigits(s string) (int, bool) {
	if len(s) != 4 {
		return 0, false
	}
	d0, d1, d2, d3 := s[0]-'0', s[1]-'0', s[2]-'0', s[3]-'0'
	if d0 > 9 || d1 > 9 || d2 > 9 || d3 > 9 {
		return 0, false
	}
	return int(d0)*1000 + int(d1)*100 + int(d2)*10 + int(d3), true
}

func parseTwoDigitRange(s string, minVal, maxVal int) (int, bool) {
	if len(s) != 2 {
		return 0, false
	}
	d0, d1 := s[0]-'0', s[1]-'0'
	if d0 > 9 || d1 > 9 {
		return 0, false
	}
	v := int(d0)*10 + int(d1)
	if v < minVal || v > maxVal {
		return 0, false
	}
	return v, true
}

func daysInMonth(year, month int) int {
	switch month {
	case 2:
		if year%4 == 0 && (year%100 != 0 || year%400 == 0) {
			return 29
		}
		return 28
	case 4, 6, 9, 11:
		return 30
	default:
		return 31
	}
}

// parseRFC3339ASCII parses strict ASCII RFC3339 / RFC3339Nano timestamps with
// zero heap allocations, accepting both 'T'/'t' and 'Z'/'z', fractional
// seconds (truncated to nanoseconds, matching time.Parse), and ±HH:MM offsets.
func parseRFC3339ASCII(s string) (time.Time, bool) {
	if len(s) < 20 {
		return time.Time{}, false
	}
	if s[4] != '-' || s[7] != '-' || (s[10] != 'T' && s[10] != 't') || s[13] != ':' || s[16] != ':' {
		return time.Time{}, false
	}
	year, ok := parseFourDigits(s[0:4])
	if !ok {
		return time.Time{}, false
	}
	month, ok := parseTwoDigitRange(s[5:7], 1, 12)
	if !ok {
		return time.Time{}, false
	}
	day, ok := parseTwoDigitRange(s[8:10], 1, daysInMonth(year, month))
	if !ok {
		return time.Time{}, false
	}
	hour, ok := parseTwoDigitRange(s[11:13], 0, 23)
	if !ok {
		return time.Time{}, false
	}
	min, ok := parseTwoDigitRange(s[14:16], 0, 59)
	if !ok {
		return time.Time{}, false
	}
	sec, ok := parseTwoDigitRange(s[17:19], 0, 59)
	if !ok {
		return time.Time{}, false
	}

	i := 19
	nsec := 0
	if s[i] == '.' {
		i++
		if i >= len(s) || s[i] < '0' || s[i] > '9' {
			return time.Time{}, false
		}
		scale := 100_000_000
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			if scale > 0 {
				nsec += int(s[i]-'0') * scale
				scale /= 10
			}
			i++
		}
	}

	rem := s[i:]
	if len(rem) == 1 && (rem[0] == 'Z' || rem[0] == 'z') {
		return time.Date(year, time.Month(month), day, hour, min, sec, nsec, time.UTC), true
	}
	if len(rem) == 6 && (rem[0] == '+' || rem[0] == '-') && rem[3] == ':' {
		tzHour, ok := parseTwoDigitRange(rem[1:3], 0, 23)
		if !ok {
			return time.Time{}, false
		}
		tzMin, ok := parseTwoDigitRange(rem[4:6], 0, 59)
		if !ok {
			return time.Time{}, false
		}
		offset := (tzHour*60 + tzMin) * 60
		if rem[0] == '-' {
			offset = -offset
		}
		return time.Date(year, time.Month(month), day, hour, min, sec, nsec, fixedZoneForOffset(offset)), true
	}
	return time.Time{}, false
}

func parseDayOfMonth(tok string) bool {
	if len(tok) == 1 {
		return tok[0] >= '1' && tok[0] <= '9'
	}
	_, ok := parseTwoDigitRange(tok, 1, 31)
	return ok
}

func parseMentionYear(tok string) (int, bool) {
	y, ok := parseFourDigits(tok)
	if !ok || y < minMentionYear || y > maxMentionYear {
		return 0, false
	}
	return y, true
}

// hasFourDigitRun reports whether s contains at least 4 consecutive ASCII
// digits. Every date form extracted by extractQueryDates requires a 4-digit
// ASCII year in [1900, 2100], and foldWord never drops a letter/digit or maps
// a non-ASCII rune to an ASCII digit, so queries without a 4-digit run cannot
// yield any queryDate.
func hasFourDigitRun(s string) bool {
	run := 0
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			run++
			if run == 4 {
				return true
			}
		} else {
			run = 0
		}
	}
	return false
}

func parseISOQueryDate(field string) (int, int, bool) {
	if len(field) == 7 && field[4] == '-' {
		y, ok := parseMentionYear(field[:4])
		if !ok {
			return 0, 0, false
		}
		m, ok := parseTwoDigitRange(field[5:7], 1, 12)
		return y, m, ok
	}
	if len(field) == 10 && field[4] == '-' && field[7] == '-' {
		y, ok := parseMentionYear(field[:4])
		if !ok {
			return 0, 0, false
		}
		m, ok := parseTwoDigitRange(field[5:7], 1, 12)
		if !ok {
			return 0, 0, false
		}
		if _, ok := parseTwoDigitRange(field[8:10], 1, 31); !ok {
			return 0, 0, false
		}
		return y, m, true
	}
	return 0, 0, false
}

// extractQueryDates extracts explicit calendar year and month+year mentions
// from a query (ISO YYYY-MM / YYYY-MM-DD, EN/FR month+year, and standalone
// 4-digit years). Strictly deterministic.
func extractQueryDates(query string) []queryDate {
	if !hasFourDigitRun(query) {
		return nil
	}
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return nil
	}

	var seen map[queryDate]bool
	var out []queryDate
	add := func(qd queryDate) {
		if seen != nil {
			if seen[qd] {
				return
			}
			seen[qd] = true
			out = append(out, qd)
			return
		}
		for _, existing := range out {
			if existing == qd {
				return
			}
		}
		out = append(out, qd)
		if len(out) >= 8 {
			seen = make(map[queryDate]bool, len(out)*2)
			for _, existing := range out {
				seen[existing] = true
			}
		}
	}

	// First pass: detect ISO YYYY-MM or YYYY-MM-DD tokens before splitting on '-'.
	// Skip entirely when '-' is absent.
	var isoYearsBuf [4]int
	isoYears := isoYearsBuf[:0]
	if strings.IndexByte(trimmed, '-') >= 0 {
		start := -1
		for i, r := range trimmed {
			if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' {
				if start >= 0 {
					if y, m, ok := parseISOQueryDate(trimmed[start:i]); ok {
						add(queryDate{Year: y, Month: m})
						isoYears = append(isoYears, y)
					}
					start = -1
				}
			} else if start < 0 {
				start = i
			}
		}
		if start >= 0 {
			if y, m, ok := parseISOQueryDate(trimmed[start:]); ok {
				add(queryDate{Year: y, Month: m})
				isoYears = append(isoYears, y)
			}
		}
	}

	// Second pass: natural-language tokens (month + year, year + month, standalone year).
	var tokBuf [16]string
	tokens := tokBuf[:0]
	start := -1
	for i, r := range trimmed {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			if start >= 0 {
				if f := foldWord(trimmed[start:i]); f != "" {
					tokens = append(tokens, f)
				}
				start = -1
			}
		} else if start < 0 {
			start = i
		}
	}
	if start >= 0 {
		if f := foldWord(trimmed[start:]); f != "" {
			tokens = append(tokens, f)
		}
	}

	var pairedBuf [16]bool
	var pairedYearIdx []bool
	if len(tokens) <= len(pairedBuf) {
		pairedYearIdx = pairedBuf[:len(tokens)]
	} else {
		pairedYearIdx = make([]bool, len(tokens))
	}
	for i, tok := range tokens {
		month, isMonth := monthNames[tok]
		if !isMonth {
			continue
		}
		if i+1 < len(tokens) {
			if y, ok := parseMentionYear(tokens[i+1]); ok {
				add(queryDate{Year: y, Month: month})
				pairedYearIdx[i+1] = true
				continue
			}
		}
		if i+2 < len(tokens) && parseDayOfMonth(tokens[i+1]) {
			if y, ok := parseMentionYear(tokens[i+2]); ok {
				add(queryDate{Year: y, Month: month})
				pairedYearIdx[i+2] = true
				continue
			}
		}
		if i > 0 {
			if y, ok := parseMentionYear(tokens[i-1]); ok {
				add(queryDate{Year: y, Month: month})
				pairedYearIdx[i-1] = true
			}
		}
	}

	for i, tok := range tokens {
		if pairedYearIdx[i] {
			continue
		}
		y, ok := parseMentionYear(tok)
		if !ok {
			continue
		}
		matchedISO := false
		for k, iy := range isoYears {
			if iy == y {
				isoYears[k] = isoYears[len(isoYears)-1]
				isoYears = isoYears[:len(isoYears)-1]
				matchedISO = true
				break
			}
		}
		if matchedISO {
			continue
		}
		add(queryDate{Year: y})
	}
	return out
}

// scoreDateAlignment scores how closely a publication timestamp matches any
// explicit date mention in the query, returning a value in [0, 1].
func scoreDateAlignment(pub time.Time, dates []queryDate) float64 {
	best := 0.0
	pubYear := pub.Year()
	pubMonth := int(pub.Month())
	for _, qd := range dates {
		var s float64
		if qd.Month > 0 {
			monthDiff := (pubYear-qd.Year)*12 + (pubMonth - qd.Month)
			if monthDiff < 0 {
				monthDiff = -monthDiff
			}
			switch {
			case monthDiff == 0:
				s = 1.0
			case monthDiff == 1:
				s = 0.85
			case pubYear == qd.Year:
				s = 0.65
			case monthDiff <= 3:
				s = 0.40
			case pubYear-qd.Year == 1 || qd.Year-pubYear == 1:
				s = 0.20
			}
		} else {
			yearDiff := pubYear - qd.Year
			if yearDiff < 0 {
				yearDiff = -yearDiff
			}
			switch yearDiff {
			case 0:
				s = 1.0
			case 1:
				s = 0.25
			}
		}
		if s > best {
			best = s
		}
	}
	return best
}

// scorePoolRecency computes deterministic pool-relative exponential freshness
// decay against the newest published_at timestamp present in the pool.
// Returns all zeros when fewer than 2 distinct timestamps exist.
func scorePoolRecency(pubTimes []time.Time, hasPub []bool, halfLifeDays float64) []float64 {
	out := make([]float64, len(pubTimes))
	if halfLifeDays <= 0 {
		halfLifeDays = 30
	}
	var minPub, maxPub time.Time
	dated := 0
	for i, ok := range hasPub {
		if !ok {
			continue
		}
		t := pubTimes[i]
		if dated == 0 {
			minPub, maxPub = t, t
		} else {
			if t.Before(minPub) {
				minPub = t
			}
			if t.After(maxPub) {
				maxPub = t
			}
		}
		dated++
	}
	if dated < 2 || !maxPub.After(minPub) {
		return out
	}
	for i, ok := range hasPub {
		if !ok {
			continue
		}
		ageDays := max(0.0, maxPub.Sub(pubTimes[i]).Hours()/24.0)
		out[i] = math.Exp2(-ageDays / halfLifeDays)
	}
	return out
}
