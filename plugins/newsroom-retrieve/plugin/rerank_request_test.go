package plugin

import (
	"bytes"
	"encoding/json"
	"testing"
)

func FuzzRerankRequestWireBytes(f *testing.F) {
	f.Add(false, "", "", "", uint8(0))
	f.Add(false, "", "query", "", uint8(1))
	f.Add(false, "be precise", "été\n\"où\"?", "l'été — \\ 🧪\t", uint8(2))
	f.Add(true, "model<&>", "a\u2028b\u2029c", "\x00\b\v\f\r\t\x1f\x7f\xff\xfe", uint8(2))
	f.Add(true, "", "", "", uint8(1))
	f.Fuzz(func(t *testing.T, cohere bool, option, query, doc string, shape uint8) {
		var docs []string
		switch shape % 3 {
		case 1:
			docs = []string{}
		case 2:
			docs = []string{doc, "", query}
		}
		var cfg configuration
		var legacy any
		if cohere {
			cfg.RerankProtocol = "cohere"
			cfg.RerankModel = option
			legacy = struct {
				Model     string   `json:"model"`
				Query     string   `json:"query"`
				Documents []string `json:"documents"`
				TopN      int      `json:"top_n"`
			}{option, query, docs, len(docs)}
		} else {
			cfg.RerankProtocol = "tei"
			cfg.RerankInstruction = option
			legacy = struct {
				Query       string   `json:"query"`
				Texts       []string `json:"texts"`
				Truncate    bool     `json:"truncate"`
				Instruction string   `json:"instruction,omitempty"`
			}{query, docs, true, option}
		}
		want, err := json.Marshal(legacy)
		if err != nil {
			t.Fatal(err)
		}
		if got := marshalRerankRequest(cfg, query, docs); !bytes.Equal(got, want) {
			t.Fatalf("%s request bytes:\n got %q\nwant %q", cfg.RerankProtocol, got, want)
		}
	})
}
