package content

import (
	"bytes"
	"encoding/json"
	"math"
	"testing"
)

func FuzzEmbeddingManifestLegacyJSON(f *testing.F) {
	f.Add("plain text", int64(314), int64(27))
	f.Add("\x00\x1b\t\r\n\"\\<>&\u2028\u2029𝄞😀漢é", int64(1<<53+1), int64(-1<<53-1))
	f.Add("\xff\xfe\xed\xa0\x80\xed\xbf\xbf\uFFFD", int64(math.MinInt64), int64(math.MaxInt64))
	f.Add("", int64(0), int64(0))
	f.Fuzz(func(t *testing.T, value string, n, size int64) {
		e := Embedding{
			CorpusID: "corpus" + value, DerivationID: "derivation" + value, ID: "artifact" + value,
			InputBytes: int(n), InputSHA: "input" + value, SourceSHA: "source" + value,
			Organization: "org" + value, PartKey: "part" + value, Producer: "producer" + value,
			SegmentID: "segment" + value, SegmentationID: "segmentation" + value, Recipe: "recipe" + value,
			SliceSHA: "slice" + value, SpaceID: "space" + value, VersionID: "version" + value,
			Manifest: Blob{Key: "manifest" + value, SHA256: "manifest hash" + value, Size: n},
			Payload:  Blob{Key: "payload" + value, SHA256: "payload hash" + value, Size: size},
			File:     &EmbeddingFile{ID: 42}, Ordinal: 5,
		}
		got := embeddingManifest(e)
		e.File, e.Ordinal = nil, 0
		raw, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]any
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		want, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("manifest changed:\n got %s\nwant %s", got, want)
		}
	})
}
