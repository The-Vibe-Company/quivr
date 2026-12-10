package plugin

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestEncodePayloadMatchesMarshal(t *testing.T) {
	texts := []string{
		"", "plain ascii", "quote \" and \\ backslash", "html <tag> & 'quoted'",
		"controls \b\f\n\r\t\x00\x01\x1f", "del \x7f", "naïve café 日本語 🙂",
		"line\u2028paragraph\u2029separator", "ab\xffcd\xfe", "\x80\x81 continuation",
		strings.Repeat("long body text ", 500),
	}
	docSets := [][]string{nil, {}, {texts[0]}, texts, {texts[2], texts[3], texts[6], texts[8]}}
	for _, docs := range docSets {
		for _, query := range []string{"", "search phrase", texts[2], texts[4], texts[7], texts[8]} {
			tei := struct {
				Query    string   `json:"query"`
				Texts    []string `json:"texts"`
				Truncate bool     `json:"truncate"`
			}{query, docs, true}
			want, err := json.Marshal(tei)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := encodePayload(tei, payloadCapacity("", query, docs)); err != nil || !bytes.Equal(got, want) {
				t.Fatalf("tei payload = %s, %v; want %s", got, err, want)
			}
			cohere := struct {
				Model     string   `json:"model"`
				Query     string   `json:"query"`
				Documents []string `json:"documents"`
				TopN      int      `json:"top_n"`
			}{query + " model", query, docs, len(docs)}
			want, err = json.Marshal(cohere)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := encodePayload(cohere, payloadCapacity(cohere.Model, query, docs)); err != nil || !bytes.Equal(got, want) {
				t.Fatalf("cohere payload = %s, %v; want %s", got, err, want)
			}
		}
	}
	if got, err := encodePayload(nil, 0); err != nil || string(got) != "null" {
		t.Fatalf("nil payload = %q, %v; want null", got, err)
	}
}
