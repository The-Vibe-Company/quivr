package plugin

import (
	"bytes"
	"encoding/xml"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Bounds of the XMP walk.
const (
	maxXMPTokens     = 100_000
	maxXMPDepth      = 64
	maxXMPValueBytes = 16 << 10
)

const (
	nsRDF       = "http://www.w3.org/1999/02/22-rdf-syntax-ns#"
	nsXML       = "http://www.w3.org/XML/1998/namespace"
	nsDC        = "http://purl.org/dc/elements/1.1/"
	nsPhotoshop = "http://ns.adobe.com/photoshop/1.0/"
	nsXMP       = "http://ns.adobe.com/xap/1.0/"
	nsIPTCCore  = "http://iptc.org/std/Iptc4xmpCore/1.0/xmlns/"
	nsIPTCExt   = "http://iptc.org/std/Iptc4xmpExt/2008-02-29/"
)

// isXMPProperty reports whether name is one of the XMP properties this plugin
// reads, by expanded name.
func isXMPProperty(name xml.Name) bool {
	switch name.Space {
	case nsDC:
		switch name.Local {
		case "title", "description", "subject", "creator", "rights":
			return true
		}
	case nsPhotoshop:
		switch name.Local {
		case "Headline", "Credit", "Source", "DateCreated", "City", "State", "Country":
			return true
		}
	case nsXMP:
		return name.Local == "CreateDate"
	case nsIPTCCore:
		return name.Local == "Location"
	case nsIPTCExt:
		return name.Local == "PersonInImage"
	}
	return false
}

// xmpData maps each property read to its values: every item of an rdf:Bag
// or rdf:Seq, every language alternative of an rdf:Alt (x-default, else the
// first, leading; repeated texts kept once), or the simple value of an
// element or of an rdf:Description attribute.
type xmpData map[xml.Name][]string

func (x xmpData) first(space, local string) string {
	if v := x[xml.Name{Space: space, Local: local}]; len(v) > 0 {
		return v[0]
	}
	return ""
}

func (x xmpData) all(space, local string) []string {
	return x[xml.Name{Space: space, Local: local}]
}

type xmpItem struct{ lang, text string }

type xmpNS struct {
	prefix string
	uri    string
}

type xmpFrame struct {
	name      xml.Name // raw element name for matching end tags
	nsMark    int      // namespace stack length before this element's bindings
	defaultNS string   // active default namespace URI in this element's scope
}

// property is the XMP property element being read, reused on the stack across
// properties.
type property struct {
	name      xml.Name
	depth     int
	container string // Alt, Bag or Seq
	inItem    bool
	itemDepth int
	itemLang  string
	skip      bool
}

// resolvePrefix resolves a non-empty XML namespace prefix against the stack,
// searching innermost scopes first. Unrecognized prefixes return themselves,
// matching encoding/xml.Decoder.Token.
func resolvePrefix(ns []xmpNS, prefix string) string {
	for i := len(ns) - 1; i >= 0; i-- {
		if ns[i].prefix == prefix {
			return ns[i].uri
		}
	}
	return prefix
}

// parseXMP reads an XMP packet with encoding/xml.Decoder.RawToken, which never
// resolves external entities and avoids per-token stack/map allocations.
// Malformed XML yields the properties read before it.
func parseXMP(packet []byte) xmpData {
	if len(packet) == 0 {
		return nil
	}
	var out xmpData
	d := xml.NewDecoder(bytes.NewReader(packet))
	d.Strict = false

	var (
		frames        [maxXMPDepth]xmpFrame
		nsBuf         [32]xmpNS
		itemsBuf      [8]xmpItem
		directBuf     [256]byte
		itemTextBuf   [256]byte
		cur           property
		inProp        bool
		hasPendingEnd bool
		pendingEnd    xml.Name
	)
	ns := nsBuf[:1]
	ns[0] = xmpNS{prefix: "xml", uri: nsXML}
	items := itemsBuf[:0]
	direct := directBuf[:0]
	itemText := itemTextBuf[:0]

	depth := 0
	for n := 0; n < maxXMPTokens; n++ {
		var (
			tok xml.Token
			err error
		)
		if hasPendingEnd {
			hasPendingEnd = false
			tok = xml.EndElement{Name: pendingEnd}
		} else {
			tok, err = d.RawToken()
			if err != nil {
				return out
			}
		}
		switch t := tok.(type) {
		case xml.CharData:
			if !inProp || cur.skip {
				continue
			}
			if cur.inItem && depth == cur.itemDepth {
				itemText = appendBounded(itemText, t)
			} else if depth == cur.depth {
				direct = appendBounded(direct, t)
			}
		case xml.StartElement:
			if depth >= maxXMPDepth {
				return out
			}
			defaultNS := ""
			if depth > 0 {
				defaultNS = frames[depth-1].defaultNS
			}
			nsMark := len(ns)
			for _, a := range t.Attr {
				if a.Name.Space == "xmlns" {
					if a.Name.Local != "xml" && a.Name.Local != "xmlns" {
						ns = append(ns, xmpNS{prefix: a.Name.Local, uri: a.Value})
					}
				} else if a.Name.Space == "" && a.Name.Local == "xmlns" {
					defaultNS = a.Value
				}
			}
			frames[depth] = xmpFrame{
				name:      t.Name,
				nsMark:    nsMark,
				defaultNS: defaultNS,
			}
			depth++

			elemName := t.Name
			switch elemName.Space {
			case "":
				if elemName.Local != "xmlns" {
					elemName.Space = defaultNS
				}
			case "xmlns":
			default:
				elemName.Space = resolvePrefix(ns, elemName.Space)
			}

			switch {
			case !inProp && elemName.Local == "Description" && elemName.Space == nsRDF:
				for _, a := range t.Attr {
					if a.Name.Space == "" || a.Name.Space == "xmlns" {
						continue
					}
					attrName := xml.Name{Space: resolvePrefix(ns, a.Name.Space), Local: a.Name.Local}
					if isXMPProperty(attrName) {
						addSingle(&out, attrName, a.Value)
					}
				}
			case !inProp && isXMPProperty(elemName):
				_, seen := out[elemName]
				cur = property{
					name:  elemName,
					depth: depth,
					skip:  seen,
				}
				direct = direct[:0]
				items = items[:0]
				itemText = itemText[:0]
				inProp = true
			case inProp && !cur.skip && depth == cur.depth+1 && elemName.Space == nsRDF:
				cur.container = elemName.Local
			case inProp && !cur.skip && !cur.inItem && depth == cur.depth+2 && elemName.Local == "li" && elemName.Space == nsRDF:
				cur.inItem = true
				cur.itemDepth = depth
				cur.itemLang = ""
				itemText = itemText[:0]
				for _, a := range t.Attr {
					if a.Name.Local == "lang" && a.Name.Space != "" && a.Name.Space != "xmlns" && resolvePrefix(ns, a.Name.Space) == nsXML {
						cur.itemLang = a.Value
					}
				}
			}
		case xml.EndElement:
			if depth == 0 {
				return out
			}
			top := frames[depth-1]
			if top.name.Local != t.Name.Local {
				// Non-strict auto-close: close the top open element and retry
				// this end tag on the next iteration, matching Decoder.Token
				// with Strict=false.
				hasPendingEnd = true
				pendingEnd = t.Name
			} else if top.name.Space != t.Name.Space {
				return out
			}
			if inProp && cur.inItem && depth == cur.itemDepth {
				if len(items) < maxListValues {
					var text string
					if len(bytes.TrimSpace(itemText)) > 0 {
						text = string(itemText)
					}
					items = append(items, xmpItem{lang: cur.itemLang, text: text})
				}
				cur.inItem = false
			}
			if inProp && depth == cur.depth {
				if !cur.skip {
					if vals := propertyValues(cur.container, direct, items); len(vals) > 0 {
						if out == nil {
							out = make(xmpData, 8)
						}
						out[cur.name] = vals
					}
				}
				inProp = false
			}
			ns = ns[:top.nsMark]
			depth--
		}
	}
	return out
}

// addSingle records the first non-blank single value of a property without
// overwriting an existing real value.
func addSingle(out *xmpData, name xml.Name, value string) {
	if *out != nil {
		if _, seen := (*out)[name]; seen {
			return
		}
	}
	if strings.TrimSpace(value) == "" {
		return
	}
	if *out == nil {
		*out = make(xmpData, 8)
	}
	(*out)[name] = []string{value}
}

func propertyValues(container string, direct []byte, items []xmpItem) []string {
	if len(items) == 0 {
		trimmed := bytes.TrimSpace(direct)
		if len(trimmed) == 0 {
			return nil
		}
		return []string{string(trimmed)}
	}
	if container == "Alt" {
		if len(items) == 1 {
			if strings.TrimSpace(items[0].text) == "" {
				return nil
			}
			return []string{items[0].text}
		}
		lead := 0
		for n, it := range items {
			if strings.EqualFold(it.lang, "x-default") {
				lead = n
				break
			}
		}
		// x-default usually repeats one of the languages: keep each text once.
		var out []string
		leadText := items[lead].text
		if strings.TrimSpace(leadText) != "" {
			out = make([]string, 1, len(items))
			out[0] = leadText
		}
		if len(items) <= 8 {
			var keyBuf [256]byte
			var spans [8][2]int
			nKeys := 0
			keys := keyBuf[:0]
			keys = appendAltKey(keys, leadText)
			if len(keys) > 0 {
				spans[0] = [2]int{0, len(keys)}
				nKeys = 1
			}
			for n, it := range items {
				if n == lead {
					continue
				}
				kStart := len(keys)
				keys = appendAltKey(keys, it.text)
				key := keys[kStart:]
				if len(key) == 0 {
					continue
				}
				dup := false
				for j := 0; j < nKeys; j++ {
					if bytes.Equal(keys[spans[j][0]:spans[j][1]], key) {
						dup = true
						break
					}
				}
				if dup {
					keys = keys[:kStart]
					continue
				}
				spans[nKeys] = [2]int{kStart, len(keys)}
				nKeys++
				if out == nil {
					out = make([]string, 0, len(items))
				}
				out = append(out, it.text)
			}
			return out
		}
		seen := make(map[string]bool, len(items))
		if leadKey := altKey(leadText); leadKey != "" {
			seen[leadKey] = true
		}
		for n, it := range items {
			if n == lead {
				continue
			}
			if key := altKey(it.text); key != "" && !seen[key] {
				seen[key] = true
				if out == nil {
					out = make([]string, 0, len(items))
				}
				out = append(out, it.text)
			}
		}
		return out
	}
	var out []string
	for _, it := range items {
		if strings.TrimSpace(it.text) != "" {
			if out == nil {
				out = make([]string, 0, len(items))
			}
			out = append(out, it.text)
		}
	}
	return out
}

func isASCIISpace(c byte) bool {
	return c == ' ' || (c >= '\t' && c <= '\r')
}

func altKey(text string) string {
	if text == "" {
		return ""
	}
	// Zero-alloc fast path: already lowercase ASCII with single spaces and no
	// leading or trailing whitespace.
	if !isASCIISpace(text[0]) && text[0] < utf8.RuneSelf && !isASCIISpace(text[len(text)-1]) && text[len(text)-1] < utf8.RuneSelf {
		prevSpace := false
		ok := true
		for i := 0; i < len(text); i++ {
			c := text[i]
			if c >= utf8.RuneSelf || ('A' <= c && c <= 'Z') {
				ok = false
				break
			}
			if c == ' ' {
				if prevSpace {
					ok = false
					break
				}
				prevSpace = true
			} else if c >= '\t' && c <= '\r' {
				ok = false
				break
			} else {
				prevSpace = false
			}
		}
		if ok {
			return text
		}
	}

	var b strings.Builder
	needSpace := false
	for i := 0; i < len(text); {
		c := text[i]
		if c < utf8.RuneSelf {
			if isASCIISpace(c) {
				if b.Len() > 0 {
					needSpace = true
				}
				i++
				continue
			}
			if needSpace {
				b.WriteByte(' ')
				needSpace = false
			} else if b.Len() == 0 {
				b.Grow(len(text) - i)
			}
			if 'A' <= c && c <= 'Z' {
				b.WriteByte(c + ('a' - 'A'))
				i++
				continue
			}
			start := i
			for i++; i < len(text); i++ {
				ch := text[i]
				if ch >= utf8.RuneSelf || isASCIISpace(ch) || ('A' <= ch && ch <= 'Z') {
					break
				}
			}
			b.WriteString(text[start:i])
			continue
		}
		r, size := utf8.DecodeRuneInString(text[i:])
		i += size
		if unicode.IsSpace(r) {
			if b.Len() > 0 {
				needSpace = true
			}
			continue
		}
		if needSpace {
			b.WriteByte(' ')
			needSpace = false
		} else if b.Len() == 0 {
			b.Grow(len(text) - (i - size))
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

func appendAltKey(dst []byte, text string) []byte {
	startLen := len(dst)
	needSpace := false
	for i := 0; i < len(text); {
		c := text[i]
		if c < utf8.RuneSelf {
			if isASCIISpace(c) {
				if len(dst) > startLen {
					needSpace = true
				}
				i++
				continue
			}
			if needSpace {
				dst = append(dst, ' ')
				needSpace = false
			}
			if 'A' <= c && c <= 'Z' {
				dst = append(dst, c+('a'-'A'))
				i++
				continue
			}
			start := i
			for i++; i < len(text); i++ {
				ch := text[i]
				if ch >= utf8.RuneSelf || isASCIISpace(ch) || ('A' <= ch && ch <= 'Z') {
					break
				}
			}
			dst = append(dst, text[start:i]...)
			continue
		}
		r, size := utf8.DecodeRuneInString(text[i:])
		i += size
		if unicode.IsSpace(r) {
			if len(dst) > startLen {
				needSpace = true
			}
			continue
		}
		if needSpace {
			dst = append(dst, ' ')
			needSpace = false
		}
		dst = utf8.AppendRune(dst, unicode.ToLower(r))
	}
	return dst
}

func appendBounded(dst, data []byte) []byte {
	if room := maxXMPValueBytes - len(dst); room > 0 {
		dst = append(dst, data[:min(len(data), room)]...)
	}
	return dst
}
