package plugin

import (
	"bytes"
	"encoding/xml"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"
)

var xmpPropertiesReference = map[xml.Name]bool{
	{Space: nsDC, Local: "title"}:              true,
	{Space: nsDC, Local: "description"}:        true,
	{Space: nsDC, Local: "subject"}:            true,
	{Space: nsDC, Local: "creator"}:            true,
	{Space: nsDC, Local: "rights"}:             true,
	{Space: nsPhotoshop, Local: "Headline"}:    true,
	{Space: nsPhotoshop, Local: "Credit"}:      true,
	{Space: nsPhotoshop, Local: "Source"}:      true,
	{Space: nsPhotoshop, Local: "DateCreated"}: true,
	{Space: nsPhotoshop, Local: "City"}:        true,
	{Space: nsPhotoshop, Local: "State"}:       true,
	{Space: nsPhotoshop, Local: "Country"}:     true,
	{Space: nsXMP, Local: "CreateDate"}:        true,
	{Space: nsIPTCCore, Local: "Location"}:     true,
	{Space: nsIPTCExt, Local: "PersonInImage"}: true,
}

type propertyReference struct {
	name      xml.Name
	depth     int
	container string
	direct    strings.Builder
	items     []xmpItem
	inItem    bool
	itemDepth int
	itemLang  string
	itemText  strings.Builder
}

// parseXMPReference is the previous d.Token()-based implementation of parseXMP,
// kept as a parity oracle and benchmark baseline.
func parseXMPReference(packet []byte) xmpData {
	out := xmpData{}
	d := xml.NewDecoder(bytes.NewReader(packet))
	d.Strict = false
	depth := 0
	var cur *propertyReference
	add := func(name xml.Name, values []string) {
		if _, seen := out[name]; seen {
			return
		}
		kept := make([]string, 0, len(values))
		for _, v := range values {
			if strings.TrimSpace(v) != "" {
				kept = append(kept, v)
			}
		}
		if len(kept) > 0 {
			out[name] = kept
		}
	}
	appendRef := func(b *strings.Builder, data []byte) {
		if room := maxXMPValueBytes - b.Len(); room > 0 {
			b.Write(data[:min(len(data), room)])
		}
	}
	for n := 0; n < maxXMPTokens; n++ {
		tok, err := d.Token()
		if err != nil {
			return out
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			if depth > maxXMPDepth {
				return out
			}
			switch {
			case cur == nil && t.Name == xml.Name{Space: nsRDF, Local: "Description"}:
				for _, a := range t.Attr {
					if xmpPropertiesReference[a.Name] {
						add(a.Name, []string{a.Value})
					}
				}
			case cur == nil && xmpPropertiesReference[t.Name]:
				cur = &propertyReference{name: t.Name, depth: depth}
			case cur != nil && depth == cur.depth+1 && t.Name.Space == nsRDF:
				cur.container = t.Name.Local
			case cur != nil && !cur.inItem && depth == cur.depth+2 && t.Name == xml.Name{Space: nsRDF, Local: "li"}:
				cur.inItem, cur.itemDepth, cur.itemLang = true, depth, ""
				cur.itemText.Reset()
				for _, a := range t.Attr {
					if a.Name == (xml.Name{Space: nsXML, Local: "lang"}) {
						cur.itemLang = a.Value
					}
				}
			}
		case xml.CharData:
			switch {
			case cur == nil:
			case cur.inItem && depth == cur.itemDepth:
				appendRef(&cur.itemText, t)
			case depth == cur.depth:
				appendRef(&cur.direct, t)
			}
		case xml.EndElement:
			if cur != nil && cur.inItem && depth == cur.itemDepth {
				if len(cur.items) < maxListValues {
					cur.items = append(cur.items, xmpItem{lang: cur.itemLang, text: cur.itemText.String()})
				}
				cur.inItem = false
			}
			if cur != nil && depth == cur.depth {
				add(cur.name, cur.values())
				cur = nil
			}
			depth--
		}
	}
	return out
}

func (p *propertyReference) values() []string {
	if len(p.items) == 0 {
		if v := strings.TrimSpace(p.direct.String()); v != "" {
			return []string{v}
		}
		return nil
	}
	if p.container == "Alt" {
		lead := 0
		for n, it := range p.items {
			if strings.EqualFold(it.lang, "x-default") {
				lead = n
				break
			}
		}
		out := []string{p.items[lead].text}
		seen := map[string]bool{altKeyReference(p.items[lead].text): true}
		for n, it := range p.items {
			if key := altKeyReference(it.text); n != lead && key != "" && !seen[key] {
				seen[key] = true
				out = append(out, it.text)
			}
		}
		return out
	}
	out := make([]string, 0, len(p.items))
	for _, it := range p.items {
		out = append(out, it.text)
	}
	return out
}

func altKeyReference(text string) string {
	return strings.ToLower(strings.Join(strings.Fields(text), " "))
}

func assertXMPEqual(t *testing.T, got, want xmpData) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("len(xmpData) = %d, want %d\n got: %#v\nwant: %#v", len(got), len(want), got, want)
	}
	for k, wv := range want {
		gv, ok := got[k]
		if !ok || !slices.Equal(gv, wv) {
			t.Fatalf("key %v:\n got: %#v\nwant: %#v", k, gv, wv)
		}
	}
}

func TestIsXMPPropertyMatchesReference(t *testing.T) {
	for name := range xmpPropertiesReference {
		if !isXMPProperty(name) {
			t.Fatalf("isXMPProperty(%v) = false, want true", name)
		}
	}
	negatives := []xml.Name{
		{Space: "", Local: "title"},
		{Space: nsRDF, Local: "Description"},
		{Space: nsDC, Local: "unknown"},
		{Space: nsPhotoshop, Local: "title"},
		{Space: nsXMP, Local: "CreatorTool"},
		{Space: nsIPTCCore, Local: "Country"},
		{Space: nsIPTCExt, Local: "Location"},
		{Space: "xmlns", Local: "dc"},
	}
	for _, name := range negatives {
		if isXMPProperty(name) {
			t.Fatalf("isXMPProperty(%v) = true, want false", name)
		}
	}
}

func TestParseXMPParity(t *testing.T) {
	// Build a packet with >32 xmlns declarations in scope so nsBuf spills.
	var manyNS strings.Builder
	manyNS.WriteString(`<rdf:Description`)
	for i := range 40 {
		manyNS.WriteString(` xmlns:p` + strconv.Itoa(i) + `="http://example.com/ns/` + strconv.Itoa(i) + `"`)
	}
	manyNS.WriteString(` xmlns:dc="` + nsDC + `" xmlns:ps="` + nsPhotoshop + `" ps:City="Spilled City"><dc:title>Spilled Title</dc:title></rdf:Description>`)

	// Build an rdf:Alt with >8 languages to exercise both the stack and map dedup paths.
	var manyAlts strings.Builder
	manyAlts.WriteString(`<rdf:Description xmlns:dc="` + nsDC + `"><dc:description><rdf:Alt>`)
	langs := []string{"fr", "de", "es", "it", "pt", "nl", "sv", "no", "da", "fi", "x-default", "en"}
	for i, lang := range langs {
		text := "Caption " + lang + " #" + strconv.Itoa(i)
		if lang == "en" {
			text = "  caption   x-default  #10 " // duplicate of x-default with extra spaces and different case
		}
		manyAlts.WriteString(`<rdf:li xml:lang="` + lang + `">` + text + `</rdf:li>`)
	}
	manyAlts.WriteString(`</rdf:Alt></dc:description></rdf:Description>`)

	// Build a >256-item Bag to verify maxListValues cap.
	var hugeBag strings.Builder
	hugeBag.WriteString(`<rdf:Description xmlns:dc="` + nsDC + `"><dc:subject><rdf:Bag>`)
	for i := range maxListValues + 20 {
		hugeBag.WriteString(`<rdf:li>tag-` + strconv.Itoa(i) + `</rdf:li>`)
	}
	hugeBag.WriteString(`</rdf:Bag></dc:subject></rdf:Description>`)

	// Build values exceeding stack scratch (256 B) and maxXMPValueBytes (16 KiB).
	long300 := strings.Repeat("Harbour123", 30)
	overLimit := strings.Repeat("abcdefghij", (maxXMPValueBytes/10)+50)

	cases := []struct {
		name   string
		packet []byte
	}{
		{"nil", nil},
		{"empty", []byte{}},
		{"whitespace only", []byte("   \n\t  ")},
		{"sample elements", xmpPacket(sampleXMPElements)},
		{"sample attributes", xmpPacket(sampleXMPAttributes)},
		{"all 15 properties as attributes", xmpPacket(`<rdf:Description
			xmlns:dc="` + nsDC + `"
			xmlns:ps="` + nsPhotoshop + `"
			xmlns:xmp="` + nsXMP + `"
			xmlns:core="` + nsIPTCCore + `"
			xmlns:ext="` + nsIPTCExt + `"
			dc:title="T" dc:description="D" dc:subject="S" dc:creator="C" dc:rights="R"
			ps:Headline="H" ps:Credit="Cr" ps:Source="So" ps:DateCreated="2024-05-01"
			ps:City="Ci" ps:State="St" ps:Country="Co"
			xmp:CreateDate="2024-05-02" core:Location="Loc" ext:PersonInImage="Per"/>`)},
		{"nested xmlns prefix override and restore", []byte(`
			<x:xmpmeta xmlns:x="adobe:ns:meta/">
			<r:RDF xmlns:r="` + nsRDF + `" xmlns:p="` + nsDC + `">
				<r:Description>
					<p:title xmlns:p="` + nsPhotoshop + `">Wrong NS Title</p:title>
					<p:Headline xmlns:p="` + nsPhotoshop + `">Scoped Headline</p:Headline>
					<p:title>Restored DC Title</p:title>
				</r:Description>
			</r:RDF>
			</x:xmpmeta>`)},
		{"duplicate xmlns on same element last wins", xmpPacket(`
			<rdf:Description xmlns:p="` + nsPhotoshop + `" xmlns:p="` + nsDC + `">
				<p:title>Last Prefix Wins</p:title>
			</rdf:Description>`)},
		{"prefix unbound to empty URI then restored", xmpPacket(`
			<rdf:Description xmlns:dc="` + nsDC + `">
				<dc:title xmlns:dc="">Unbound Ignored</dc:title>
				<dc:title>Restored After Unbind</dc:title>
			</rdf:Description>`)},
		{"default xmlns on elements and nested override", []byte(`
			<RDF xmlns="` + nsRDF + `">
				<Description>
					<title xmlns="` + nsDC + `">
						<Alt xmlns="` + nsRDF + `">
							<li xml:lang="fr">Port</li>
							<li xml:lang="x-default">Harbour</li>
						</Alt>
					</title>
					<City xmlns="` + nsPhotoshop + `">Default NS City</City>
				</Description>
			</RDF>`)},
		{"default xmlns unbound with empty xmlns", []byte(`
			<RDF xmlns="` + nsRDF + `">
				<Description>
					<title xmlns="` + nsDC + `">
						<Alt xmlns=""><li>Should Be Ignored</li></Alt>
					</title>
					<City xmlns="` + nsPhotoshop + `">Kept City</City>
				</Description>
			</RDF>`)},
		{"default xmlns never applies to unprefixed attributes", []byte(`
			<RDF xmlns="` + nsRDF + `">
				<Description xmlns="` + nsPhotoshop + `" Headline="Unprefixed Ignored" City="Also Ignored"/>
			</RDF>`)},
		{"attribute before xmlns declaration on rdf:Description", []byte(`
			<rdf:Description ps:Headline="Attr Before NS" ps:City="Oslo"
				xmlns:ps="` + nsPhotoshop + `" xmlns:rdf="` + nsRDF + `"/>`)},
		{"xmlns:xml cannot override xml:lang and custom xml prefix works", xmpPacket(`
			<rdf:Description xmlns:dc="` + nsDC + `" xmlns:xml="http://example.com/fake" xmlns:xl="` + nsXML + `">
				<dc:title><rdf:Alt>
					<rdf:li xml:lang="fr">Premier</rdf:li>
					<rdf:li xml:lang="x-default">BuiltIn XML Wins</rdf:li>
				</rdf:Alt></dc:title>
				<dc:description><rdf:Alt>
					<rdf:li xl:lang="fr">Second</rdf:li>
					<rdf:li xl:lang="x-default">Custom XML Prefix</rdf:li>
				</rdf:Alt></dc:description>
			</rdf:Description>`)},
		{"xmlns:xmlns and unrecognized prefixes ignored", xmpPacket(`
			<rdf:Description xmlns:xmlns="` + nsDC + `" xmlns:dc="` + nsDC + `" unknown:Headline="Nope">
				<xmlns:title>Ignored</xmlns:title>
				<xmlns>Ignored</xmlns>
				<unknown:title>Ignored</unknown:title>
				<dc:title>Valid</dc:title>
			</rdf:Description>`)},
		{"more than 32 xmlns declarations in scope", xmpPacket(manyNS.String())},
		{"rdf:Alt single blank does not hide later element", xmpPacket(`
			<rdf:Description xmlns:dc="` + nsDC + `">
				<dc:title><rdf:Alt><rdf:li xml:lang="x-default">   </rdf:li></rdf:Alt></dc:title>
				<dc:title><rdf:Alt><rdf:li xml:lang="X-DEFAULT">Real Title</rdf:li></rdf:Alt></dc:title>
			</rdf:Description>`)},
		{"rdf:Alt blank x-default drops blank and keeps others", xmpPacket(`
			<rdf:Description xmlns:dc="` + nsDC + `">
				<dc:description><rdf:Alt>
					<rdf:li xml:lang="fr">Bateaux</rdf:li>
					<rdf:li xml:lang="x-default">   </rdf:li>
					<rdf:li xml:lang="en">Boats</rdf:li>
					<rdf:li xml:lang="en-GB">  boats  </rdf:li>
				</rdf:Alt></dc:description>
			</rdf:Description>`)},
		{"rdf:Alt multiple x-default and unicode case/space dedup", xmpPacket(`
			<rdf:Description xmlns:dc="` + nsDC + `">
				<dc:description><rdf:Alt>
					<rdf:li xml:lang="fr">Café` + "\u00a0" + `terrace</rdf:li>
					<rdf:li xml:lang="x-default">  CAFÉ   terrace  </rdf:li>
					<rdf:li xml:lang="X-DEFAULT">Second default</rdf:li>
					<rdf:li xml:lang="de">Hafen` + "\u3000" + `am Abend</rdf:li>
					<rdf:li xml:lang="de-AT">hafen am abend</rdf:li>
				</rdf:Alt></dc:description>
			</rdf:Description>`)},
		{"rdf:Alt >8 languages map fallback", xmpPacket(manyAlts.String())},
		{"rdf:Alt long values exceeding 256 byte stack buffer", xmpPacket(`
			<rdf:Description xmlns:dc="` + nsDC + `">
				<dc:description><rdf:Alt>
					<rdf:li xml:lang="x-default">` + long300 + `</rdf:li>
					<rdf:li xml:lang="en">` + strings.ToLower(long300) + `</rdf:li>
					<rdf:li xml:lang="fr">` + long300 + ` FR</rdf:li>
				</rdf:Alt></dc:description>
			</rdf:Description>`)},
		{"duplicate property skips nested XMP elements", xmpPacket(`
			<rdf:Description xmlns:dc="` + nsDC + `" xmlns:ps="` + nsPhotoshop + `">
				<dc:title>First Title</dc:title>
				<dc:title><ps:City>Nested Inside Duplicate Must Be Ignored</ps:City>Second Title</dc:title>
				<ps:Country>Kept Country</ps:Country>
			</rdf:Description>`)},
		{"pretty printed XMP with CDATA and comments splitting chardata", xmpPacket(`
			<rdf:Description xmlns:dc="` + nsDC + `" xmlns:ps="` + nsPhotoshop + `">
				<dc:title>
					<rdf:Alt>
						<rdf:li xml:lang="x-default">Part1<!-- comment --><![CDATA[ & Part2]]></rdf:li>
					</rdf:Alt>
				</dc:title>
				<ps:Headline>  Head<!-- split -->line <![CDATA[Text]]>  </ps:Headline>
				<dc:subject>
					<rdf:Bag>
						<rdf:li>Outer<nested>Ignored</nested>Tail</rdf:li>
					</rdf:Bag>
				</dc:subject>
			</rdf:Description>`)},
		{"bag capped at maxListValues", xmpPacket(hugeBag.String())},
		{"values capped at maxXMPValueBytes", xmpPacket(`
			<rdf:Description xmlns:dc="` + nsDC + `" xmlns:ps="` + nsPhotoshop + `">
				<ps:Headline>` + overLimit + `<!-- split -->` + overLimit + `</ps:Headline>
				<dc:description><rdf:Alt><rdf:li xml:lang="x-default">` + overLimit + `</rdf:li></rdf:Alt></dc:description>
			</rdf:Description>`)},
		{"malformed truncated after valid property", []byte(`
			<rdf:RDF xmlns:rdf="` + nsRDF + `">
			<rdf:Description xmlns:ps="` + nsPhotoshop + `">
				<ps:City>Paris</ps:City>
				<ps:Country>Fra`)},
		{"malformed unexpected closing tag at root", []byte(`</extra><rdf:Description xmlns:rdf="` + nsRDF + `" xmlns:ps="` + nsPhotoshop + `" ps:City="Never"/>`)},
		{"malformed unclosed inner tag auto-closed in non-strict mode", xmpPacket(`
			<rdf:Description xmlns:dc="` + nsDC + `" xmlns:ps="` + nsPhotoshop + `">
				<dc:title>Recovered Title<br></dc:title>
				<ps:City>After Recovery</ps:City>
			</rdf:Description>`)},
		{"malformed bogus end tag unwinds open elements", xmpPacket(`
			<rdf:Description xmlns:dc="` + nsDC + `" xmlns:ps="` + nsPhotoshop + `">
				<dc:title>Recovered Before Unwind</bogus>
				<ps:City>After Error</ps:City>
			</rdf:Description>`)},
		{"malformed mismatched prefix same local name stops", xmpPacket(`
			<rdf:Description xmlns:dc="` + nsDC + `" xmlns:ps="` + nsPhotoshop + `">
				<ps:City>Before Mismatch</ps:City>
				<dc:title>Aborted</other:title>
				<ps:Country>After Mismatch</ps:Country>
			</rdf:Description>`)},
		{"malformed bad comment after valid property", xmpPacket(`
			<rdf:Description xmlns:ps="` + nsPhotoshop + `">
				<ps:City>Before Bad Comment</ps:City>
				<!-- bad -- comment -->
				<ps:Country>After Bad Comment</ps:Country>
			</rdf:Description>`)},
		{"internal DOCTYPE entities not expanded", []byte(`<!DOCTYPE x [<!ENTITY a "expanded">]>` +
			string(xmpPacket(`<rdf:Description xmlns:dc="`+nsDC+`"><dc:rights>&a;</dc:rights></rdf:Description>`)))},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseXMP(tc.packet)
			want := parseXMPReference(tc.packet)
			assertXMPEqual(t, got, want)
		})
	}
}

func TestParseXMPBounds(t *testing.T) {
	t.Run("exact maxXMPDepth allowed and maxXMPDepth+1 stops", func(t *testing.T) {
		// Depth 1: rdf:RDF, Depth 2..63: <a> wrappers (62), Depth 64: ps:City -> allowed!
		const wrappers = maxXMPDepth - 2
		atLimit := `<rdf:RDF xmlns:rdf="` + nsRDF + `" xmlns:ps="` + nsPhotoshop + `">` +
			strings.Repeat("<a>", wrappers) +
			`<ps:City>AtDepth64</ps:City>` +
			strings.Repeat("</a>", wrappers) +
			`</rdf:RDF>`
		gotAt := parseXMP([]byte(atLimit))
		wantAt := parseXMPReference([]byte(atLimit))
		assertXMPEqual(t, gotAt, wantAt)
		if gotAt.first(nsPhotoshop, "City") != "AtDepth64" {
			t.Fatalf("depth %d property lost: %#v", maxXMPDepth, gotAt)
		}

		// Depth 65: 1 extra wrapper -> aborts, keeping earlier property at shallow depth.
		overLimit := `<rdf:RDF xmlns:rdf="` + nsRDF + `" xmlns:ps="` + nsPhotoshop + `">` +
			`<ps:Country>BeforeDeep</ps:Country>` +
			strings.Repeat("<a>", wrappers+1) +
			`<ps:City>AtDepth65</ps:City>` +
			strings.Repeat("</a>", wrappers+1) +
			`<ps:State>AfterDeep</ps:State>` +
			`</rdf:RDF>`
		gotOver := parseXMP([]byte(overLimit))
		wantOver := parseXMPReference([]byte(overLimit))
		assertXMPEqual(t, gotOver, wantOver)
		if gotOver.first(nsPhotoshop, "Country") != "BeforeDeep" || gotOver.first(nsPhotoshop, "City") != "" || gotOver.first(nsPhotoshop, "State") != "" {
			t.Fatalf("unexpected depth-exceeded result: %#v", gotOver)
		}
	})

	t.Run("maxXMPTokens cap", func(t *testing.T) {
		// Each <a/> yields 2 tokens (StartElement + EndElement).
		var b strings.Builder
		b.WriteString(`<rdf:RDF xmlns:rdf="` + nsRDF + `" xmlns:ps="` + nsPhotoshop + `">`)
		b.WriteString(`<ps:City>BeforeTokenLimit</ps:City>`)
		for range maxXMPTokens/2 + 50 {
			b.WriteString(`<a/>`)
		}
		b.WriteString(`<ps:Country>AfterTokenLimit</ps:Country></rdf:RDF>`)
		packet := []byte(b.String())
		got := parseXMP(packet)
		want := parseXMPReference(packet)
		assertXMPEqual(t, got, want)
		if got.first(nsPhotoshop, "City") != "BeforeTokenLimit" || got.first(nsPhotoshop, "Country") != "" {
			t.Fatalf("unexpected token-limit result: %#v", got)
		}
	})

	t.Run("maxXMPValueBytes cap", func(t *testing.T) {
		big := strings.Repeat("X", maxXMPValueBytes+500)
		packet := xmpPacket(`<rdf:Description xmlns:ps="` + nsPhotoshop + `"><ps:Headline>` + big + `</ps:Headline></rdf:Description>`)
		got := parseXMP(packet)
		want := parseXMPReference(packet)
		assertXMPEqual(t, got, want)
		if n := len(got.first(nsPhotoshop, "Headline")); n != maxXMPValueBytes {
			t.Fatalf("headline len = %d, want %d", n, maxXMPValueBytes)
		}
	})
}

func TestAltKeyParity(t *testing.T) {
	explicit := []string{
		"",
		" ",
		"   \t\r\n\v\f  ",
		"harbour at dusk",
		"Harbour at Dusk",
		"  Harbour   at\t\ndusk  ",
		"a",
		"A",
		"a  b",
		"a\tb",
		"a\x00b",
		"\x00A\x01B\x1f",
		"Café\u00a0Terrace\u3000À\u2000L'AUBE",
		"ΣΠΊΤΙ  ΚΑΙ  ΘΆΛΑΣΣΑ",
		"\u00a0\u2000\u3000",
		"Boats in the harbour.",
		"BOATS   IN   THE   HARBOUR.",
	}
	for _, in := range explicit {
		want := altKeyReference(in)
		if got := altKey(in); got != want {
			t.Fatalf("altKey(%q) = %q, want %q", in, got, want)
		}
		if got := string(appendAltKey(nil, in)); got != want {
			t.Fatalf("appendAltKey(%q) = %q, want %q", in, got, want)
		}
	}

	alphabet := []string{
		"a", "z", "A", "Z", "0", " ", "  ", "\t", "\n", "\r", "\v", "\f",
		"\u0085", "\u00a0", "\u2000", "\u2028", "\u2029", "\u3000",
		"é", "É", "ü", "Ü", "Σ", "σ", "日", "🌅",
	}
	rng := rand.New(rand.NewPCG(7, 13))
	var sb strings.Builder
	for range 500 {
		sb.Reset()
		n := rng.IntN(20)
		for range n {
			sb.WriteString(alphabet[rng.IntN(len(alphabet))])
		}
		in := sb.String()
		want := altKeyReference(in)
		if got := altKey(in); got != want {
			t.Fatalf("random altKey(%q) = %q, want %q", in, got, want)
		}
		if got := string(appendAltKey(nil, in)); got != want {
			t.Fatalf("random appendAltKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAltKeyAllocations(t *testing.T) {
	zeroCases := []string{
		"",
		"harbour at dusk",
		"fishing boats moored along the old harbour wall.",
		"   \t\r\n\u00a0\u3000  ",
	}
	for _, in := range zeroCases {
		allocs := testing.AllocsPerRun(100, func() {
			_ = altKey(in)
		})
		if allocs != 0 {
			t.Fatalf("altKey(%q): %.1f allocs/op, want 0", in, allocs)
		}
	}

	oneCases := []string{
		"Harbour at Dusk",
		"  Boats   in  the\tHarbour  ",
		"Café  TERRACE",
	}
	for _, in := range oneCases {
		allocs := testing.AllocsPerRun(100, func() {
			_ = altKey(in)
		})
		if allocs != 1 {
			t.Fatalf("altKey(%q): %.1f allocs/op, want 1", in, allocs)
		}
	}
}

func sampleLightroomXMP() []byte {
	var b strings.Builder
	b.WriteString(`<?xpacket begin="` + "\ufeff" + `" id="W5M0MpCehiHzreSzNTczkc9d"?>
<x:xmpmeta xmlns:x="adobe:ns:meta/" x:xmptk="Adobe XMP Core 9.1-c001">
 <rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#">
  <rdf:Description rdf:about=""
   xmlns:dc="http://purl.org/dc/elements/1.1/"
   xmlns:photoshop="http://ns.adobe.com/photoshop/1.0/"
   xmlns:xmp="http://ns.adobe.com/xap/1.0/"
   xmlns:xmpMM="http://ns.adobe.com/xap/1.0/mm/"
   xmlns:stEvt="http://ns.adobe.com/xap/1.0/sType/ResourceEvent#"
   xmlns:tiff="http://ns.adobe.com/tiff/1.0/"
   xmlns:exif="http://ns.adobe.com/exif/1.0/"
   xmlns:aux="http://ns.adobe.com/exif/1.0/aux/"
   xmlns:crs="http://ns.adobe.com/camera-raw-settings/1.0/"
   xmlns:Iptc4xmpCore="http://iptc.org/std/Iptc4xmpCore/1.0/xmlns/"
   xmlns:Iptc4xmpExt="http://iptc.org/std/Iptc4xmpExt/2008-02-29/"
   xmp:CreatorTool="Adobe Lightroom Classic 13.0"
   xmp:CreateDate="2024-05-01T18:30:00+02:00"
   xmp:ModifyDate="2024-05-02T09:12:00+02:00"
   xmp:MetadataDate="2024-05-02T09:12:00+02:00"
   tiff:Make="ExampleCam"
   tiff:Model="ExampleCam Model 7"
   exif:ExposureTime="1/250"
   exif:FNumber="28/10"
   exif:FocalLength="35/1"
   aux:Lens="Example 35mm f/1.4"
   crs:Version="16.0"
   crs:ProcessVersion="15.4"
   crs:WhiteBalance="As Shot"
   crs:Temperature="5400"
   crs:Tint="+6"
   crs:Exposure2012="+0.35"
   crs:Contrast2012="+12"
   crs:Highlights2012="-28"
   crs:Shadows2012="+34"
   crs:Whites2012="+8"
   crs:Blacks2012="-10"
   crs:Texture="+5"
   crs:Clarity2012="+7"
   crs:Dehaze="0"
   crs:Vibrance="+10"
   crs:Saturation="0"
   photoshop:Headline="Harbour at dusk"
   photoshop:Credit="Example Studio"
   photoshop:Source="Example Archive"
   photoshop:DateCreated="2024-05-01T18:30:00+02:00"
   photoshop:City="Example City"
   photoshop:State="Example Region"
   photoshop:Country="Example Country"
   Iptc4xmpCore:Location="Old Town">
   <dc:title>
    <rdf:Alt>
     <rdf:li xml:lang="fr">Port au crepuscule</rdf:li>
     <rdf:li xml:lang="x-default">Harbour at dusk</rdf:li>
     <rdf:li xml:lang="en">harbour at dusk</rdf:li>
    </rdf:Alt>
   </dc:title>
   <dc:description>
    <rdf:Alt>
     <rdf:li xml:lang="x-default">Fishing boats moored along the old harbour wall.</rdf:li>
     <rdf:li xml:lang="en">Fishing boats moored along the old harbour wall.</rdf:li>
     <rdf:li xml:lang="fr">Bateaux de peche amarres le long du vieux mur du port.</rdf:li>
    </rdf:Alt>
   </dc:description>
   <dc:subject>
    <rdf:Bag>
     <rdf:li>Harbour</rdf:li>
     <rdf:li>dusk</rdf:li>
     <rdf:li>boats</rdf:li>
     <rdf:li>maritime</rdf:li>
    </rdf:Bag>
   </dc:subject>
   <dc:creator>
    <rdf:Seq>
     <rdf:li>Example Photographer</rdf:li>
    </rdf:Seq>
   </dc:creator>
   <dc:rights>
    <rdf:Alt>
     <rdf:li xml:lang="x-default">(c) 2024 Example Photographer</rdf:li>
    </rdf:Alt>
   </dc:rights>
   <Iptc4xmpExt:PersonInImage>
    <rdf:Bag>
     <rdf:li>Jane Example</rdf:li>
     <rdf:li>John Sample</rdf:li>
    </rdf:Bag>
   </Iptc4xmpExt:PersonInImage>
   <xmpMM:History>
    <rdf:Seq>
     <rdf:li stEvt:action="created" stEvt:instanceID="xmp.iid:001" stEvt:when="2024-05-01T18:30:00+02:00" stEvt:softwareAgent="Camera"/>
     <rdf:li stEvt:action="saved" stEvt:instanceID="xmp.iid:002" stEvt:when="2024-05-02T09:12:00+02:00" stEvt:softwareAgent="Adobe Lightroom Classic 13.0"/>
     <rdf:li stEvt:action="derived" stEvt:parameters="converted from image/x-raw to image/jpeg"/>
    </rdf:Seq>
   </xmpMM:History>
   <crs:ToneCurvePV2012>
    <rdf:Seq>
     <rdf:li>0, 0</rdf:li>
     <rdf:li>64, 58</rdf:li>
     <rdf:li>128, 128</rdf:li>
     <rdf:li>192, 198</rdf:li>
     <rdf:li>255, 255</rdf:li>
    </rdf:Seq>
   </crs:ToneCurvePV2012>
  </rdf:Description>
 </rdf:RDF>
</x:xmpmeta>
`)
	// Standard XMP packets include ~2 KiB of whitespace padding for in-place edits.
	for range 20 {
		b.WriteString(strings.Repeat(" ", 100) + "\n")
	}
	b.WriteString(`<?xpacket end="w"?>`)
	return []byte(b.String())
}

var benchXMPSink xmpData

func BenchmarkParseXMP(b *testing.B) {
	multilingualAlt := xmpPacket(`<rdf:Description xmlns:dc="` + nsDC + `">
		<dc:title><rdf:Alt>
			<rdf:li xml:lang="fr">Port au crepuscule</rdf:li>
			<rdf:li xml:lang="de">Hafen in der Daemmerung</rdf:li>
			<rdf:li xml:lang="x-default">Harbour at dusk</rdf:li>
			<rdf:li xml:lang="en">Harbour  at  dusk</rdf:li>
		</rdf:Alt></dc:title>
		<dc:description><rdf:Alt>
			<rdf:li xml:lang="x-default">Fishing boats moored along the old harbour wall at sunset.</rdf:li>
			<rdf:li xml:lang="en">fishing boats moored along the old harbour wall at sunset.</rdf:li>
			<rdf:li xml:lang="fr">Bateaux de peche amarres le long du vieux mur du port au coucher du soleil.</rdf:li>
			<rdf:li xml:lang="de">Fischerboote entlang der alten Hafenmauer bei Sonnenuntergang.</rdf:li>
			<rdf:li xml:lang="es">Barcos de pesca amarrados junto al antiguo muro del puerto al atardecer.</rdf:li>
		</rdf:Alt></dc:description>
	</rdf:Description>`)

	cases := []struct {
		name   string
		packet []byte
	}{
		{"elements", xmpPacket(sampleXMPElements)},
		{"attributes", xmpPacket(sampleXMPAttributes)},
		{"lightroom_padded", sampleLightroomXMP()},
		{"multilingual_alt", multilingualAlt},
		{"empty", nil},
	}
	for _, tc := range cases {
		b.Run(tc.name+"/old", func(b *testing.B) {
			b.ReportAllocs()
			var out xmpData
			for b.Loop() {
				out = parseXMPReference(tc.packet)
			}
			benchXMPSink = out
		})
		b.Run(tc.name+"/new", func(b *testing.B) {
			b.ReportAllocs()
			var out xmpData
			for b.Loop() {
				out = parseXMP(tc.packet)
			}
			benchXMPSink = out
		})
	}
}

func BenchmarkAltKey(b *testing.B) {
	cases := []struct {
		name string
		in   string
	}{
		{"lower_ascii", "fishing boats moored along the old harbour wall."},
		{"mixed_case_spaces", "  Fishing   Boats\tmoored\nAlong  the Old Harbour Wall.  "},
		{"utf8_multilingual", "Café\u00a0Terrace / Bateaux au Port / 夕暮れの港"},
		{"all_blank", "   \t\r\n\u00a0  "},
	}
	for _, tc := range cases {
		b.Run(tc.name+"/old", func(b *testing.B) {
			b.ReportAllocs()
			var out string
			for b.Loop() {
				out = altKeyReference(tc.in)
			}
			benchStringSink = out
		})
		b.Run(tc.name+"/new", func(b *testing.B) {
			b.ReportAllocs()
			var out string
			for b.Loop() {
				out = altKey(tc.in)
			}
			benchStringSink = out
		})
	}
}
