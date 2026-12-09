package plugin

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// surrogateOpts selects the opt-in text surrogate refinements of the deep
// reranker documents. With both off, rerankDoc is exactly buildRerankDoc.
type surrogateOpts struct {
	// aspects are the query's folded, stemmed content tokens.
	aspects []string
	// snippets keeps the lead plus the window of highest query density when a
	// zone overflows its budget, instead of cutting the zone's tail.
	snippets bool
	// metaHeader adds a compact [DATE] / [LOCATION] / [TOPICS] line from
	// CommonMetadata after the title of text Records.
	metaHeader bool
}

func newSurrogateOpts(cfg configuration, query string) surrogateOpts {
	o := surrogateOpts{snippets: cfg.RerankQuerySnippets, metaHeader: cfg.RerankMetadataHeader}
	if o.snippets {
		o.aspects = queryAspects(query)
	}
	return o
}

func (o surrogateOpts) enabled() bool { return o.snippets || o.metaHeader }

// rerankDoc builds the reranker document of b like buildRerankDoc, applying
// the enabled text refinements.
func (o surrogateOpts) rerankDoc(b *recordBundle, maxChars int, lead bool) string {
	if !o.enabled() {
		return buildRerankDoc(b, maxChars, lead)
	}
	if !b.HasBestSeg || maxChars <= 0 {
		return ""
	}
	if !o.snippets {
		return withMetadataHeader(b, maxChars, lead)
	}
	title, titleCap, zones := textSurrogateZones(b, maxChars, lead)
	return o.assemble(b, maxChars, title, titleCap, zones)
}

// withMetadataHeader is the header-only document: the unchanged legacy text
// surrogate built on the budget the header leaves, with the header line
// inserted after its [TITLE] line (or first when it has none).
func withMetadataHeader(b *recordBundle, maxChars int, lead bool) string {
	const sep = "\n\n"
	h := metadataHeader(b, max(48, maxChars/5))
	budget := maxChars - utf8.RuneCountInString(h) - utf8.RuneCountInString(sep)
	if h == "" || budget <= 0 {
		return buildRerankDoc(b, maxChars, lead)
	}
	doc := buildRerankDoc(b, budget, lead)
	if doc == "" {
		return h
	}
	if strings.HasPrefix(doc, "[TITLE]: ") {
		if i := strings.Index(doc, sep); i >= 0 {
			return doc[:i] + sep + h + doc[i:]
		}
		return doc + sep + h
	}
	return h + sep + doc
}

// surrogateZone is one labelled body zone of a text surrogate. capRunes 0
// marks the primary zone, which absorbs the budget the others leave.
type surrogateZone struct {
	label    string
	text     string
	capRunes int
}

// textSurrogateZones selects the title and body zones of a text Record with
// the same inverted-pyramid layout as buildSurrogate (or buildLeadView when
// lead is set): [TITLE], [LEAD], then [SUPPORTING PASSAGE] when the best
// segment is the lead, or [MATCHED DEEP PASSAGE] for a deep hit, or a
// [DEEP BODY EXCERPT] when no lead is known.
func textSurrogateZones(b *recordBundle, maxChars int, lead bool) (title string, titleCap int, zones []surrogateZone) {
	explicitTitle := strings.TrimSpace(b.Title)
	if explicitTitle == "" {
		explicitTitle = strings.TrimSpace(b.BestSeg.Title)
	}
	bestText := strings.TrimSpace(candidateBodyText(b.BestSeg))
	bestIsLead := isLeadSegment(b.BestSeg)
	if lead {
		var body string
		switch {
		case b.LeadSeg != nil:
			title, body = extractOpeningParts(*b.LeadSeg, explicitTitle)
		case bestIsLead:
			title, body = extractOpeningParts(b.BestSeg, explicitTitle)
		case strings.TrimSpace(b.LeadPassage) != "":
			title = explicitTitle
			body = stripLeadingTitle(title, strings.TrimSpace(b.LeadPassage))
		default:
			return textSurrogateZones(b, maxChars, false)
		}
		return title, min(300, maxChars), []surrogateZone{{label: "[LEAD]: ", text: body}}
	}
	switch {
	case bestIsLead:
		var body string
		title, body = extractOpeningParts(b.BestSeg, explicitTitle)
		zones = append(zones, surrogateZone{label: "[LEAD]: ", text: body})
		if b.SecondSeg != nil && b.SecondSeg.SegmentID != b.BestSeg.SegmentID {
			zones = append(zones, surrogateZone{label: "[SUPPORTING PASSAGE]: ", text: strings.TrimSpace(candidateBodyText(*b.SecondSeg)), capRunes: max(400, maxChars/3)})
		}
		return title, min(300, maxChars), zones
	case b.LeadSeg != nil || strings.TrimSpace(b.LeadPassage) != "":
		var leadBody string
		if b.LeadSeg != nil {
			title, leadBody = extractOpeningParts(*b.LeadSeg, explicitTitle)
		} else {
			title = explicitTitle
			leadBody = stripLeadingTitle(title, strings.TrimSpace(b.LeadPassage))
		}
		zones = append(zones,
			surrogateZone{label: "[LEAD]: ", text: leadBody, capRunes: min(600, maxChars/2)},
			surrogateZone{label: "[MATCHED DEEP PASSAGE]: ", text: bestText})
		return title, min(300, maxChars/4), zones
	default:
		return explicitTitle, min(300, maxChars/4), []surrogateZone{{label: "[DEEP BODY EXCERPT — NOT IN ARTICLE LEAD]: ", text: bestText}}
	}
}

// assemble lays out title, metadata header and zones within maxChars runes.
// Secondary zones get at most their cap and half the body budget; the primary
// zone gets the rest, and budget a zone does not need flows back to the
// others. A zone longer than its budget is reduced by focusSnippet (snippets
// on) or cut at its end (snippets off), so a long lead never pushes the
// matched passage out of the document.
func (o surrogateOpts) assemble(b *recordBundle, maxChars int, title string, titleCap int, zones []surrogateZone) string {
	const sep = "\n\n"
	var partStorage [12]string
	parts := partStorage[:0]
	if title != "" {
		parts = append(parts, "[TITLE]: ", truncateRunes(title, titleCap))
	}
	if o.metaHeader {
		if h := metadataHeader(b, max(48, maxChars/5)); h != "" {
			if len(parts) > 0 {
				parts = append(parts, sep)
			}
			parts = append(parts, h)
		}
	}
	used := 0
	for _, part := range parts {
		used += utf8.RuneCountInString(part)
	}

	type bodyZone struct {
		surrogateZone
		length, limit, alloc int
	}
	var zoneStorage [2]bodyZone
	live := zoneStorage[:0]
	for _, z := range zones {
		if strings.TrimSpace(z.text) == "" {
			continue
		}
		if used > 0 {
			used += len(sep)
		}
		used += utf8.RuneCountInString(z.label)
		live = append(live, bodyZone{surrogateZone: z})
	}
	avail := maxChars - used
	if avail <= 0 || len(live) == 0 {
		for _, z := range live {
			if len(parts) > 0 {
				parts = append(parts, sep)
			}
			parts = append(parts, z.label, z.text)
		}
		return truncateRunes(strings.Join(parts, ""), maxChars)
	}

	primary := -1
	spent := 0
	for i := range live {
		z := &live[i]
		z.length = utf8.RuneCountInString(z.text)
		z.limit = z.length
		if z.capRunes == 0 && primary < 0 {
			primary = i
			continue
		}
		if z.capRunes > 0 {
			z.limit = min(z.limit, z.capRunes)
		}
		z.alloc = min(z.limit, avail/2, avail-spent)
		spent += z.alloc
	}
	if primary >= 0 {
		z := &live[primary]
		z.alloc = min(z.length, avail-spent)
		spent += z.alloc
	}
	// Return unneeded budget to the secondary zones, up to their caps.
	for i := range live {
		if spent >= avail {
			break
		}
		if i == primary {
			continue
		}
		z := &live[i]
		grow := min(z.limit-z.alloc, avail-spent)
		z.alloc += grow
		spent += grow
	}

	for _, z := range live {
		if z.alloc <= 0 {
			continue
		}
		text := z.text
		if z.length > z.alloc {
			if o.snippets {
				text = focusSnippet(text, z.alloc, o.aspects)
			} else {
				text = truncateRunes(text, z.alloc)
			}
		}
		if len(parts) > 0 {
			parts = append(parts, sep)
		}
		parts = append(parts, z.label, text)
	}
	return truncateRunes(strings.Join(parts, ""), maxChars)
}

// metadataHeader formats the CommonMetadata of a text Record as one compact
// line, "[DATE] 2024-03-01 [LOCATION] Paris, France [TOPICS] economy", each
// field capped so the line stays within maxRunes. Empty without metadata.
func metadataHeader(b *recordBundle, maxRunes int) string {
	m := b.CommonMetadata
	if m == nil {
		return ""
	}
	var dateStr string
	if t, ok := parsePublishedAt(m); ok {
		dateStr = t.UTC().Format("2006-01-02")
	} else {
		dateStr = strings.TrimSpace(m.PublishedAt)
	}
	fields := [][2]string{
		{"[DATE] ", dateStr},
		{"[LOCATION] ", joinUniqueTrimmed(m.Place, m.Country)},
		{"[TOPICS] ", joinUniqueTrimmed(m.Subjects, m.Tags)},
	}
	lineCap := max(24, maxRunes/3)
	var parts []string
	for _, f := range fields {
		if f[1] != "" {
			parts = append(parts, truncateRunes(f[0]+f[1], lineCap))
		}
	}
	return truncateRunes(strings.Join(parts, " "), maxRunes)
}

// snippetGap separates the kept lead from the focused window.
const snippetGap = " … "

// focusSnippet reduces text to at most budget runes, keeping its opening
// (about two fifths of the budget) plus the window of the remaining budget
// with the most distinct query aspects (then the most aspect occurrences, then
// the earliest). It cuts the text's end like truncateRunes when no window
// after the opening holds a query aspect, or the budget is too small to split.
func focusSnippet(text string, budget int, aspects []string) string {
	prefix := truncateRunes(text, budget)
	if len(prefix) == len(text) {
		return text
	}
	gap := utf8.RuneCountInString(snippetGap)
	leadLen := budget * 2 / 5
	window := budget - leadLen - gap
	if len(aspects) == 0 || leadLen < 40 || window < 80 {
		return validSnippetText(prefix)
	}
	aspectIdx := make(map[string]int, len(aspects))
	for i, a := range aspects {
		aspectIdx[a] = i
	}
	type hit struct{ start, end, aspect int }
	var hits []hit
	// Folding and stemming dominate the cost; news text repeats its words, so
	// each distinct word is resolved once (-1: not a query aspect).
	resolved := map[string]int{}
	isWordRune := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	wordStart, wordByte := -1, 0 // rune index and byte offset of the open word
	runeIdx := 0
	flush := func(endRune, endByte int) {
		word := text[wordByte:endByte] // a substring: no copy
		a, seen := resolved[word]
		if !seen {
			a = -1
			if folded := foldWord(word); folded != "" && !stopwords[folded] {
				if i, ok := aspectIdx[frenchLightStem(folded)]; ok {
					a = i
				}
			}
			resolved[word] = a
		}
		if a >= 0 {
			hits = append(hits, hit{start: wordStart, end: endRune, aspect: a})
		}
		wordStart = -1
	}
	for byteIdx, r := range text {
		switch {
		case isWordRune(r) && wordStart < 0:
			wordStart, wordByte = runeIdx, byteIdx
		case !isWordRune(r) && wordStart >= 0:
			flush(runeIdx, byteIdx)
		}
		runeIdx++
	}
	if wordStart >= 0 {
		flush(runeIdx, len(text))
	}
	// Slide over windows starting at an aspect hit after the opening; hits are
	// in text order, so the window holds hits[i:j).
	counts := make([]int, len(aspects))
	bestStart, bestEnd, bestDistinct, bestTotal := -1, 0, 0, 0
	j, distinct, total := 0, 0, 0
	for i, h := range hits {
		if h.start < leadLen {
			continue
		}
		if j < i {
			j = i
			clear(counts)
			distinct, total = 0, 0
		}
		for j < len(hits) && hits[j].end <= h.start+window {
			if counts[hits[j].aspect] == 0 {
				distinct++
			}
			counts[hits[j].aspect]++
			total++
			j++
		}
		if distinct > bestDistinct || (distinct > 0 && distinct == bestDistinct && total > bestTotal) {
			bestStart, bestEnd, bestDistinct, bestTotal = h.start, hits[j-1].end, distinct, total
		}
		if j > i { // hit i is in the window: drop it before the next start
			counts[h.aspect]--
			if counts[h.aspect] == 0 {
				distinct--
			}
			total--
		}
	}
	if bestStart < 0 {
		return validSnippetText(prefix)
	}
	// Keep up to window/8 runes of left context, from the slack after the
	// window's last hit, starting on a word.
	start := max(leadLen, bestStart-min(window/8, bestStart+window-bestEnd))
	before := truncateRunes(text, start)
	tail := text[len(before):]
	previous, _ := utf8.DecodeLastRuneInString(before)
	for start < bestStart && !unicode.IsSpace(previous) {
		var width int
		previous, width = utf8.DecodeRuneInString(tail)
		tail = tail[width:]
		start++
	}
	if start <= leadLen {
		return validSnippetText(prefix)
	}
	lead := strings.TrimRightFunc(validSnippetText(truncateRunes(text, leadLen)), unicode.IsSpace)
	return lead + snippetGap + validSnippetText(truncateRunes(tail, window))
}

// Preserve the replacement of each invalid byte that a []rune round trip
// performed on clipped snippets, while slicing well-formed text in place.
func validSnippetText(text string) string {
	if utf8.ValidString(text) {
		return text
	}
	return string([]rune(text))
}
