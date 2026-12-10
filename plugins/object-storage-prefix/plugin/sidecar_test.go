package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// A document names its media file among other renditions; only the one in
// the configured bucket can be attached.
func sidecarDocument(refs ...string) []byte {
	var b strings.Builder
	b.WriteString(`<newsItem><contentMeta><description role="drol:caption">Boats at dawn</description></contentMeta><contentSet>`)
	for _, r := range refs {
		b.WriteString(`<remoteContent rendition="rnd:highRes" href="` + r + `"/>`)
	}
	b.WriteString(`</contentSet></newsItem>`)
	return []byte(b.String())
}

func sidecarConfigFor(endpoint string, extra map[string]any) map[string]any {
	sidecars := map[string]any{
		"patterns":          []string{"feed/20*/**/*.xml"},
		"reference_pattern": `<remoteContent[^>]*\shref="([^"]+)"`,
		"media_patterns":    []string{"feed/binary/**"},
	}
	for k, v := range extra {
		sidecars[k] = v
	}
	return map[string]any{
		"bucket": "photos", "prefix": "feed/", "region": "eu-west-3", "endpoint": endpoint,
		"checkpoint_mode":         "timestamp",
		"media_type_by_extension": map[string]string{".xml": "application/vnd.iptc.g2.newsitem+xml"},
		// One Record per photo: the media file's encoded id names it.
		"record_key_pattern": `/([^/]+?)(?:_[a-z]+\.jpg|-[0-9]+\.xml)$`,
		"sidecars":           sidecars,
	}
}

type sidecarRun struct {
	t    *testing.T
	conn *PrefixConnector
	req  *quivrplugin.FetchRequest
}

func newSidecarRun(t *testing.T, cfg map[string]any, now time.Time) *sidecarRun {
	t.Helper()
	conn := NewPrefixConnector()
	t.Cleanup(conn.Close)
	req := &quivrplugin.FetchRequest{OrganizationID: "org-1", Credential: makeCred(t), Checkpoint: json.RawMessage("null"), Now: now}
	req.Connector.ID, req.Connector.Kind, req.Connector.Config = "inst-1", Kind, makeConfig(t, cfg)
	return &sidecarRun{t: t, conn: conn, req: req}
}

// fetch runs one page and carries its checkpoint to the next.
func (r *sidecarRun) fetch(now time.Time) *quivrplugin.Page {
	r.t.Helper()
	r.req.Now = now
	page, err := r.conn.Fetch(context.Background(), r.req)
	if err != nil {
		r.t.Fatalf("fetch: %v", err)
	}
	r.req.Checkpoint, _ = json.Marshal(page.Checkpoint)
	return page
}

func (r *sidecarRun) open(at quivrplugin.Attachment) string {
	r.t.Helper()
	q := &quivrplugin.AttachmentRequest{OrganizationID: "org-1", Credential: r.req.Credential, Attachment: at}
	q.Connector.ID, q.Connector.Config = r.req.Connector.ID, r.req.Connector.Config
	rc, err := r.conn.OpenAttachment(context.Background(), q)
	if err != nil {
		r.t.Fatalf("open %s: %v", at.Ref, err)
	}
	defer rc.Close()
	b, _ := io.ReadAll(rc)
	return string(b)
}

func position(t *testing.T, item quivrplugin.Item) *big.Int {
	t.Helper()
	n, ok := new(big.Int).SetString(item.SourcePosition, 10)
	if !ok {
		t.Fatalf("item %s has no decimal position: %q", item.RecordKey, item.SourcePosition)
	}
	return n
}

// shape describes an item as record key and attachment roles and objects.
func shape(item quivrplugin.Item) string {
	parts := []string{item.RecordKey}
	for _, at := range item.Attachments {
		var ref objectRef
		_ = json.Unmarshal([]byte(at.Ref), &ref)
		parts = append(parts, at.Key+"/"+at.Role+"="+ref.Key)
	}
	return strings.Join(parts, " ")
}

func shapes(page *quivrplugin.Page) []string {
	out := []string{}
	for _, item := range page.Items {
		out = append(out, shape(item))
	}
	return out
}

// The media file key is percent-encoded once more in the document's URL.
const (
	mediaKey    = "feed/binary/abc%2Fdef_hr.jpg"
	documentKey = "feed/2026/01/02/03/abc%2Fdef-1.xml"
	pairShape   = "abc%2Fdef source/source=" + documentKey + " media/companion=" + mediaKey
	aloneShape  = "abc%2Fdef source/source=" + mediaKey
)

func mediaURL(endpoint string) string { return endpoint + "/photos/feed/binary/abc%252Fdef_hr.jpg" }

// Both arrival orders converge on one Record whose paired item outranks the
// lone media file, and a media file without a document ingests as before.
func TestSidecarPairsADocumentWithItsMediaInEitherArrivalOrder(t *testing.T) {
	t0 := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	pixels := []byte("\xff\xd8\xff jpeg pixels")
	media := fakeObj{Key: mediaKey, ETag: `"m1"`, ContentType: "image/jpeg", Body: pixels}
	lone := fakeObj{Key: "feed/binary/zzz_hr.jpg", ETag: `"z1"`, ContentType: "image/jpeg", Body: []byte("other pixels"), LastModified: t0}
	document := func(endpoint string, at time.Time) fakeObj {
		return fakeObj{Key: documentKey, ETag: `"d1"`, LastModified: at, ContentType: "application/xml",
			Body: sidecarDocument("https://cdn.example.org/abc_hr.jpg", mediaURL(endpoint))}
	}

	t.Run("media file first", func(t *testing.T) {
		s3 := newFakeS3()
		srv := httptest.NewServer(s3)
		defer srv.Close()
		media.LastModified = t0
		s3.objects[media.Key], s3.objects[lone.Key] = media, lone
		run := newSidecarRun(t, sidecarConfigFor(srv.URL, nil), t0)
		first := run.fetch(t0)
		if got := shapes(first); strings.Join(got, "|") != aloneShape+"|zzz source/source=feed/binary/zzz_hr.jpg" {
			t.Fatalf("before the document: %v", got)
		}
		s3.objects[documentKey] = document(srv.URL, t0.Add(time.Minute))
		second := run.fetch(t0.Add(time.Minute))
		if got := shapes(second); len(got) != 1 || got[0] != pairShape {
			t.Fatalf("after the document: %v, want %s", got, pairShape)
		}
		if position(t, second.Items[0]).Cmp(position(t, first.Items[0])) <= 0 {
			t.Fatalf("paired position %s does not outrank the lone media file's %s", second.Items[0].SourcePosition, first.Items[0].SourcePosition)
		}
		if got := run.open(second.Items[0].Attachments[1]); got != string(pixels) {
			t.Fatalf("companion bytes %q", got)
		}
		if at := second.Items[0].Attachments; at[0].MediaType != "application/vnd.iptc.g2.newsitem+xml" || at[1].MediaType != "image/jpeg" || at[1].SHA256 == "" || *at[1].SizeBytes != int64(len(pixels)) {
			t.Fatalf("attachments %+v", at)
		}
	})

	t.Run("document first", func(t *testing.T) {
		s3 := newFakeS3()
		srv := httptest.NewServer(s3)
		defer srv.Close()
		s3.objects[documentKey] = document(srv.URL, t0)
		run := newSidecarRun(t, sidecarConfigFor(srv.URL, map[string]any{"wait_seconds": 600}), t0)
		if waiting := run.fetch(t0); len(waiting.Items) != 0 || waiting.Diagnostics["documents_waiting"] != 1 {
			t.Fatalf("a document without its media file was not kept waiting: %v %v", shapes(waiting), waiting.Diagnostics)
		}
		media.LastModified = t0.Add(time.Minute)
		s3.objects[media.Key] = media
		paired := run.fetch(t0.Add(time.Minute))
		if got := shapes(paired); len(got) != 1 || got[0] != pairShape || paired.Diagnostics["documents_waiting"] != 0 {
			t.Fatalf("when the media file arrives: %v %v, want only %s", got, paired.Diagnostics, pairShape)
		}
	})

	t.Run("media file listed after its pair", func(t *testing.T) {
		s3 := newFakeS3()
		srv := httptest.NewServer(s3)
		defer srv.Close()
		media.LastModified = t0
		s3.objects[media.Key], s3.objects[documentKey] = media, document(srv.URL, t0)
		cfg := sidecarConfigFor(srv.URL, nil)
		cfg["checkpoint_mode"], cfg["batch_size"] = "key", 1
		run := newSidecarRun(t, cfg, t0)
		paired := run.fetch(t0)
		resume := run.req.Checkpoint
		// The checkpoint remembers the attached media file: it is not
		// ingested again on its own.
		if skipped := run.fetch(t0); shapes(paired)[0] != pairShape || len(skipped.Items) != 0 {
			t.Fatalf("pages %v then %v", shapes(paired), shapes(skipped))
		}
		// Once forgotten (at most 64 are kept), the lone item still ranks below.
		var cp map[string]any
		_ = json.Unmarshal(resume, &cp)
		delete(cp, "attached")
		run.req.Checkpoint, _ = json.Marshal(cp)
		later := run.fetch(t0)
		if len(later.Items) != 1 || shapes(later)[0] != aloneShape {
			t.Fatalf("after the pair: %v", shapes(later))
		}
		if position(t, later.Items[0]).Cmp(position(t, paired.Items[0])) >= 0 {
			t.Fatalf("the lone media file read after its pair (position %s) would replace it (position %s)", later.Items[0].SourcePosition, paired.Items[0].SourcePosition)
		}
	})

	t.Run("media file overwritten after its pair", func(t *testing.T) {
		s3 := newFakeS3()
		srv := httptest.NewServer(s3)
		defer srv.Close()
		media.LastModified = t0
		s3.objects[media.Key], s3.objects[documentKey] = media, document(srv.URL, t0)
		cfg := sidecarConfigFor(srv.URL, nil)
		cfg["checkpoint_mode"], cfg["batch_size"] = "key", 1
		run := newSidecarRun(t, cfg, t0)
		first := run.fetch(t0)
		s3.objects[media.Key] = fakeObj{Key: media.Key, ETag: `"m2"`, LastModified: t0, ContentType: "image/jpeg", Body: []byte("retouched pixels")}
		again := run.fetch(t0)
		if shapes(first)[0] != pairShape || len(again.Items) != 1 || shapes(again)[0] != pairShape || run.open(again.Items[0].Attachments[1]) != "retouched pixels" {
			t.Fatalf("an overwritten media file was not paired again: %v then %v", shapes(first), shapes(again))
		}
		if position(t, again.Items[0]).Cmp(position(t, first.Items[0])) <= 0 || again.Items[0].Revision == first.Items[0].Revision {
			t.Fatalf("the new pair does not replace the first: positions %s then %s", first.Items[0].SourcePosition, again.Items[0].SourcePosition)
		}
	})
}

// A document whose media file never arrives is ingested alone, under the
// media file's Record, once its wait is over.
func TestSidecarWaitEndsWithTheDocumentAlone(t *testing.T) {
	t0 := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	s3 := newFakeS3()
	srv := httptest.NewServer(s3)
	defer srv.Close()
	s3.objects[documentKey] = fakeObj{Key: documentKey, ETag: `"d1"`, LastModified: t0, Body: sidecarDocument(mediaURL(srv.URL))}
	run := newSidecarRun(t, sidecarConfigFor(srv.URL, map[string]any{"wait_seconds": 600}), t0)
	for _, at := range []time.Time{t0, t0.Add(599 * time.Second)} {
		if page := run.fetch(at); len(page.Items) != 0 {
			t.Fatalf("emitted before the wait is over: %v", shapes(page))
		}
	}
	page := run.fetch(t0.Add(600 * time.Second))
	want := "abc%2Fdef source/source=" + documentKey
	if got := shapes(page); len(got) != 1 || got[0] != want || position(t, page.Items[0]).Cmp(pairBand) <= 0 || page.Diagnostics["documents_alone"] != int64(1) {
		t.Fatalf("after the wait: %v %v, want %s in the paired band", got, page.Diagnostics, want)
	}
}

// Without a reference to its own bucket, a document is an ordinary object,
// and re-reading the same objects gives the same revisions.
func TestSidecarWithoutABucketReferenceAndRedelivery(t *testing.T) {
	t0 := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	s3 := newFakeS3(
		fakeObj{Key: "feed/2026/01/02/03/ext-1.xml", ETag: `"e1"`, LastModified: t0, Body: sidecarDocument("https://cdn.example.org/ext_hr.jpg", "s3://other-bucket/feed/binary/ext_hr.jpg")},
		fakeObj{Key: "feed/binary/ext_hr.jpg", ETag: `"e2"`, LastModified: t0, Body: []byte("pixels")},
		fakeObj{Key: documentKey, ETag: `"d1"`, LastModified: t0, Body: sidecarDocument("../../../../binary/abc%252Fdef_hr.jpg")},
		fakeObj{Key: mediaKey, ETag: `"m1"`, LastModified: t0, Body: []byte("pixels")},
	)
	srv := httptest.NewServer(s3)
	defer srv.Close()
	cfg := sidecarConfigFor(srv.URL, nil)
	cfg["checkpoint_mode"] = "key"
	var revisions []string
	for range 2 {
		run := newSidecarRun(t, cfg, t0)
		page := run.fetch(t0)
		want := []string{pairShape, "ext source/source=feed/2026/01/02/03/ext-1.xml", "ext source/source=feed/binary/ext_hr.jpg"}
		if got := shapes(page); strings.Join(got, "|") != strings.Join(want, "|") {
			t.Fatalf("items %v, want %v", got, want)
		}
		if page.Items[1].SourcePosition != "2" {
			t.Fatalf("an unpaired document left the ordinary positions: %q", page.Items[1].SourcePosition)
		}
		var run1 []string
		for _, item := range page.Items {
			run1 = append(run1, item.Revision)
		}
		if revisions != nil && strings.Join(run1, ",") != strings.Join(revisions, ",") {
			t.Fatalf("re-delivery changed revisions: %v then %v", revisions, run1)
		}
		revisions = run1
	}
	// Media files ingested only through a document leave the lone one out.
	cfg["sidecars"].(map[string]any)["ingest_lone_media"] = false
	page := newSidecarRun(t, cfg, t0).fetch(t0)
	if got := shapes(page); strings.Join(got, "|") != pairShape+"|ext source/source=feed/2026/01/02/03/ext-1.xml" {
		t.Fatalf("without lone media files: %v", got)
	}
}

// Only references that address the configured bucket, inside the prefix and
// the media patterns, resolve; nothing else is ever read.
func TestSidecarReferencesResolveOnlyToTheConfiguredBucket(t *testing.T) {
	base := func(endpoint string, hosts ...string) prefixConfig {
		cfg := sidecarConfigFor(endpoint, map[string]any{"reference_hosts": hosts})
		if endpoint == "" {
			delete(cfg, "endpoint")
		}
		c, err := decodeConfig(makeConfig(t, cfg))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	aws := base("", "media.example.org")
	minio := base("http://127.0.0.1:9000")
	for _, tc := range []struct {
		name string
		c    prefixConfig
		ref  string
		want string
	}{
		{"virtual-hosted regional", aws, "https://photos.s3.eu-west-3.amazonaws.com/feed/binary/a_hr.jpg", "feed/binary/a_hr.jpg"},
		{"virtual-hosted global", aws, "https://photos.s3.amazonaws.com/feed/binary/a_hr.jpg?versionId=1", "feed/binary/a_hr.jpg"},
		{"path style", aws, "https://s3.eu-west-3.amazonaws.com/photos/feed/binary/a_hr.jpg", "feed/binary/a_hr.jpg"},
		{"key encoded twice", aws, "https://photos.s3.amazonaws.com/feed/binary/a%252Fb_hr.jpg", "feed/binary/a%2Fb_hr.jpg"},
		{"XML entity", aws, "https://photos.s3.amazonaws.com/feed/binary/a_hr.jpg?x=1&amp;y=2", "feed/binary/a_hr.jpg"},
		{"reference host", aws, "https://media.example.org/feed/binary/a_hr.jpg", "feed/binary/a_hr.jpg"},
		{"s3 URL", aws, "s3://photos/feed/binary/a_hr.jpg", "feed/binary/a_hr.jpg"},
		{"relative", aws, "../../../../binary/a_hr.jpg", "feed/binary/a_hr.jpg"},
		{"endpoint path style", minio, "http://127.0.0.1:9000/photos/feed/binary/a_hr.jpg", "feed/binary/a_hr.jpg"},
		{"endpoint virtual-hosted", minio, "http://photos.127.0.0.1:9000/feed/binary/a_hr.jpg", "feed/binary/a_hr.jpg"},
		{"another bucket", aws, "https://other.s3.amazonaws.com/feed/binary/a_hr.jpg", ""},
		{"another bucket by path", aws, "https://s3.amazonaws.com/other/feed/binary/a_hr.jpg", ""},
		{"another s3 bucket", aws, "s3://other/feed/binary/a_hr.jpg", ""},
		{"another region", aws, "https://photos.s3.us-east-1.amazonaws.com/feed/binary/a_hr.jpg", ""},
		{"external host", aws, "https://cdn.example.org/feed/binary/a_hr.jpg", ""},
		{"lookalike host", aws, "https://photos.s3.amazonaws.com.example.org/feed/binary/a_hr.jpg", ""},
		{"credentials in the URL", aws, "https://user:pass@photos.s3.amazonaws.com/feed/binary/a_hr.jpg", ""},
		{"other port", aws, "https://photos.s3.amazonaws.com:8443/feed/binary/a_hr.jpg", ""},
		{"other scheme", aws, "file:///feed/binary/a_hr.jpg", ""},
		{"escapes the bucket", aws, "../../../../../../etc/passwd", ""},
		{"outside the media patterns", aws, "s3://photos/feed/other/a_hr.jpg", ""},
		{"outside the prefix", aws, "s3://photos/elsewhere/binary/a_hr.jpg", ""},
		{"a document", aws, "s3://photos/feed/2026/01/02/03/b-1.xml", ""},
		{"endpoint ignores Amazon hosts", minio, "https://photos.s3.amazonaws.com/feed/binary/a_hr.jpg", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := tc.c.resolveReference(documentKey, tc.ref)
			if got != tc.want || ok != (tc.want != "") {
				t.Fatalf("%s resolved to %q %v, want %q", tc.ref, got, ok, tc.want)
			}
		})
	}
	if refs := aws.mediaReferences(documentKey, sidecarDocument("https://cdn.example.org/x.jpg", "s3://photos/feed/binary/a_hr.jpg", "s3://photos/feed/binary/a_hr.jpg")); len(refs) != 1 || refs[0] != "feed/binary/a_hr.jpg" {
		t.Fatalf("references %v", refs)
	}
	for _, sidecars := range []map[string]any{
		{"patterns": []string{"**/*.xml"}, "media_patterns": []string{"**"}, "reference_pattern": "href"},
		{"patterns": []string{"**/*.xml"}, "reference_pattern": `href="([^"]+)"`},
		{"patterns": []string{"**/*.xml"}, "media_patterns": []string{"**"}, "reference_pattern": `href="([^"]+)"`, "reference_hosts": []string{"https://x"}},
	} {
		if _, err := decodeConfig(makeConfig(t, map[string]any{"bucket": "b", "prefix": "", "region": "r", "sidecars": sidecars})); err == nil {
			t.Fatalf("invalid sidecars %v were accepted", sidecars)
		}
	}
}

// Waiting documents become ready together: the page keeps its item and byte
// bounds and asks for the next page instead of a later poll, a media file a
// waiting document names is left for it, and a document pairs with any
// media file it names, not only the first.
func TestSidecarPendingDocumentsRespectPageBounds(t *testing.T) {
	t0 := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	big := strings.Repeat("x", 21<<20)
	for _, tc := range []struct {
		name  string
		extra map[string]any
		body  string
		want  []int
	}{
		{"batch size", map[string]any{"batch_size": 2}, "pixels", []int{2, 1}},
		{"page bytes", map[string]any{"max_object_bytes": 22 << 20}, big, []int{1, 1, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s3 := newFakeS3()
			srv := httptest.NewServer(s3)
			defer srv.Close()
			cfg := sidecarConfigFor(srv.URL, map[string]any{"wait_seconds": 600})
			for k, v := range tc.extra {
				cfg[k] = v
			}
			for _, id := range []string{"a", "b", "c"} {
				key := "feed/2026/01/02/03/" + id + "-1.xml"
				// The second reference is the one that arrives.
				s3.objects[key] = fakeObj{Key: key, ETag: `"d-` + id + `"`, LastModified: t0, Body: sidecarDocument(srv.URL+"/photos/feed/binary/"+id+"_lr.jpg", srv.URL+"/photos/feed/binary/"+id+"_hr.jpg")}
			}
			run := newSidecarRun(t, cfg, t0)
			if page := run.fetch(t0); len(page.Items) != 0 || page.Diagnostics["documents_waiting"] != 3 {
				t.Fatalf("waiting: %v %v", shapes(page), page.Diagnostics)
			}
			for _, id := range []string{"a", "b", "c"} {
				key := "feed/binary/" + id + "_hr.jpg"
				s3.objects[key] = fakeObj{Key: key, ETag: `"m-` + id + `"`, LastModified: t0.Add(time.Minute), Body: []byte(tc.body)}
			}
			var got []int
			paired := 0
			for page := run.fetch(t0.Add(time.Minute)); ; page = run.fetch(t0.Add(time.Minute)) {
				got = append(got, len(page.Items))
				for _, item := range page.Items {
					if len(item.Attachments) == 2 && strings.HasSuffix(shape(item), "_hr.jpg") {
						paired++
					}
				}
				if !page.More || len(got) > 5 {
					break
				}
			}
			if strings.Trim(strings.Join(strings.Fields(fmt.Sprint(got)), ","), "[]") != strings.Trim(strings.Join(strings.Fields(fmt.Sprint(tc.want)), ","), "[]") || paired != 3 {
				t.Fatalf("pages of %v items with %d pairs, want %v and 3", got, paired, tc.want)
			}
		})
	}
}

// The paired band starts above every position the connector gives a lone
// object once sidecars are configured, within the protocol's 256 characters.
func TestSidecarBandOutranksEveryLonePosition(t *testing.T) {
	cfg := sidecarConfigFor("", map[string]any{})
	delete(cfg, "endpoint")
	delete(cfg, "record_key_pattern")
	cfg["source_position_pattern"] = `-([0-9]+)\.`
	c, err := decodeConfig(makeConfig(t, cfg))
	if err != nil {
		t.Fatal(err)
	}
	highest := strings.Repeat("9", maxLonePositionDigits)
	if _, pos, err := c.identity("feed/binary/a-"+highest+".jpg", 1); err != nil || pos != highest {
		t.Fatalf("the highest lone position was refused: %q %v", pos, err)
	}
	if _, _, err := c.identity("feed/binary/a-1"+highest+".jpg", 1); err == nil {
		t.Fatal("a lone position above the band was accepted")
	}
	lowest, top := new(big.Int), new(big.Int)
	lowest.SetString(pairedPosition("0"), 10)
	top.SetString(highest, 10)
	if lowest.Cmp(top) <= 0 || len(pairedPosition(highest)) > 256 {
		t.Fatalf("band %s does not start above %d-digit lone positions within 256 characters", pairedPosition("0")[:8], maxLonePositionDigits)
	}
}

func pendingDocKey(i int) string   { return fmt.Sprintf("feed/2026/01/02/03/item%02d-1.xml", i) }
func pendingMediaKey(i int) string { return fmt.Sprintf("feed/binary/item%02d_hr.jpg", i) }

// seedPendingFixture populates n pending documents and their matching media in
// a simS3 bucket and returns a checkpoint with all n entries waiting.
func seedPendingFixture(t testing.TB, endpoint string, n int, t0 time.Time) (*simS3, checkpoint) {
	t.Helper()
	s3 := newSimS3()
	pending := make([]pendingPair, 0, n)
	for i := range n {
		docKey := pendingDocKey(i)
		mKey := pendingMediaKey(i)
		docETag := fmt.Sprintf(`"d-%02d"`, i)
		mURL := endpoint + "/photos/" + mKey
		s3.objects[docKey] = fakeObj{
			Key:          docKey,
			ETag:         docETag,
			LastModified: t0,
			ContentType:  "application/xml",
			Body:         sidecarDocument(mURL),
		}
		s3.objects[mKey] = fakeObj{
			Key:          mKey,
			ETag:         fmt.Sprintf(`"m-%02d"`, i),
			LastModified: t0,
			ContentType:  "image/jpeg",
			Body:         []byte(fmt.Sprintf("jpeg-pixels-%02d", i)),
		}
		pending = append(pending, pendingPair{
			Document: docKey,
			ETag:     docETag,
			Media:    []string{mKey},
			Since:    t0.UTC().Format(time.RFC3339Nano),
		})
	}
	cp := checkpoint{
		Mode:         checkpointTime,
		LastModified: t0.Add(time.Hour).UTC().Format(time.RFC3339Nano),
		Pending:      pending,
	}
	return s3, cp
}

func pendingFetchReq(t testing.TB, endpoint string, concurrency, batchSize int, cp checkpoint, now time.Time) *quivrplugin.FetchRequest {
	t.Helper()
	cfg := sidecarConfigFor(endpoint, map[string]any{"wait_seconds": 600})
	cfg["concurrency"] = concurrency
	if batchSize > 0 {
		cfg["batch_size"] = batchSize
	}
	cpRaw, err := json.Marshal(cp)
	if err != nil {
		t.Fatal(err)
	}
	req := &quivrplugin.FetchRequest{
		OrganizationID: "org-1",
		Credential:     makeCredForTB(t),
		Checkpoint:     cpRaw,
		Now:            now,
	}
	req.Connector.ID, req.Connector.Kind, req.Connector.Config = "inst-pending", Kind, makeConfigForTB(t, cfg)
	return req
}

func makeCredForTB(tb testing.TB) quivrplugin.Credential {
	tb.Helper()
	var c quivrplugin.Credential
	if err := json.Unmarshal([]byte(`{"access_key_id":"test-key","secret_access_key":"test-secret"}`), &c); err != nil {
		tb.Fatal(err)
	}
	return c
}

func makeConfigForTB(tb testing.TB, cfg map[string]any) json.RawMessage {
	tb.Helper()
	b, err := json.Marshal(cfg)
	if err != nil {
		tb.Fatal(err)
	}
	return b
}

func TestSidecarPendingParallelConcurrencySpeedupAndBound(t *testing.T) {
	t0 := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)

	t.Run("parallel_barrier_and_bound", func(t *testing.T) {
		const (
			n           = 8
			concurrency = 4
		)
		var (
			s3       *simS3
			active   atomic.Int64
			peak     atomic.Int64
			arrived  atomic.Int64
			gateOnce sync.Once
			gate     = make(chan struct{})
		)
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("list-type") != "2" {
				cur := active.Add(1)
				for {
					prev := peak.Load()
					if cur <= prev || peak.CompareAndSwap(prev, cur) {
						break
					}
				}
				defer active.Add(-1)
			}
			s3.ServeHTTP(w, r)
		}))
		defer srv.Close()

		var cp checkpoint
		s3, cp = seedPendingFixture(t, srv.URL, n, t0)
		// Block initial media GETs until concurrency requests are simultaneously in
		// flight. A sequential implementation deadlocks until the safety timer.
		s3.block = func(key string) <-chan struct{} {
			if strings.HasPrefix(key, "feed/binary/") {
				if arrived.Add(1) >= concurrency {
					gateOnce.Do(func() { close(gate) })
				}
				return gate
			}
			closed := make(chan struct{})
			close(closed)
			return closed
		}
		s3.delay = func(string) time.Duration { return 2 * time.Millisecond }

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn := NewPrefixConnector()
		defer conn.Close()
		page, err := conn.Fetch(ctx, pendingFetchReq(t, srv.URL, concurrency, 100, cp, t0.Add(time.Minute)))
		if err != nil {
			t.Fatalf("Fetch: %v", err)
		}
		if len(page.Items) != n {
			t.Fatalf("items = %d, want %d", len(page.Items), n)
		}
		if got := peak.Load(); got < concurrency || got > concurrency {
			t.Fatalf("peak concurrent GETs = %d, want exactly %d", got, concurrency)
		}
	})

	t.Run("wall_time_speedup_vs_sequential", func(t *testing.T) {
		const n = 8
		var s3 *simS3
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s3.ServeHTTP(w, r)
		}))
		defer srv.Close()

		var cp checkpoint
		s3, cp = seedPendingFixture(t, srv.URL, n, t0)
		s3.delay = func(string) time.Duration { return 12 * time.Millisecond }

		runOnce := func(concurrency int) (*quivrplugin.Page, time.Duration) {
			conn := NewPrefixConnector()
			defer conn.Close()
			start := time.Now()
			page, err := conn.Fetch(context.Background(), pendingFetchReq(t, srv.URL, concurrency, 100, cp, t0.Add(time.Minute)))
			if err != nil {
				t.Fatalf("Fetch(concurrency=%d): %v", concurrency, err)
			}
			return page, time.Since(start)
		}

		seqPage, seqDur := runOnce(1)
		parPage, parDur := runOnce(8)
		if strings.Join(shapes(seqPage), "|") != strings.Join(shapes(parPage), "|") {
			t.Fatalf("parallel shapes differ from sequential:\nseq=%v\npar=%v", shapes(seqPage), shapes(parPage))
		}
		if parDur >= seqDur/2 {
			t.Fatalf("expected >=2x speedup for parallel pending resolution: seq=%v par=%v", seqDur, parDur)
		}
	})

	t.Run("expired_entry_overlaps_media_and_document", func(t *testing.T) {
		var (
			s3       *simS3
			arrived  atomic.Int64
			gateOnce sync.Once
			gate     = make(chan struct{})
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s3.ServeHTTP(w, r)
		}))
		defer srv.Close()

		var cp checkpoint
		s3, cp = seedPendingFixture(t, srv.URL, 1, t0)
		delete(s3.objects, pendingMediaKey(0))
		// Release only when both the media read and the document read are in flight together.
		s3.block = func(string) <-chan struct{} {
			if arrived.Add(1) >= 2 {
				gateOnce.Do(func() { close(gate) })
			}
			return gate
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn := NewPrefixConnector()
		defer conn.Close()
		page, err := conn.Fetch(ctx, pendingFetchReq(t, srv.URL, 2, 100, cp, t0.Add(600*time.Second)))
		if err != nil {
			t.Fatalf("Fetch: %v", err)
		}
		want := "item00 source/source=" + pendingDocKey(0)
		if got := shapes(page); len(got) != 1 || got[0] != want || page.Diagnostics["documents_alone"] != int64(1) {
			t.Fatalf("expired alone page = %v %v, want %s", got, page.Diagnostics, want)
		}
	})
}

func TestSidecarPendingParallelPreservesDeterministicOrderUnderJitter(t *testing.T) {
	t0 := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	const n = 12

	var s3 *simS3
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s3.ServeHTTP(w, r)
	}))
	defer srv.Close()

	var cp checkpoint
	s3, cp = seedPendingFixture(t, srv.URL, n, t0)
	// Later entries finish faster than earlier entries to maximize out-of-order completion.
	s3.delay = func(key string) time.Duration {
		var i int
		if _, err := fmt.Sscanf(key, "feed/binary/item%02d_hr.jpg", &i); err != nil {
			_, _ = fmt.Sscanf(key, "feed/2026/01/02/03/item%02d-1.xml", &i)
		}
		return time.Duration(n-i) * 800 * time.Microsecond
	}

	connSeq := NewPrefixConnector()
	defer connSeq.Close()
	seqPage, err := connSeq.Fetch(context.Background(), pendingFetchReq(t, srv.URL, 1, 100, cp, t0.Add(time.Minute)))
	if err != nil {
		t.Fatalf("sequential Fetch: %v", err)
	}

	connPar := NewPrefixConnector()
	defer connPar.Close()
	parPage, err := connPar.Fetch(context.Background(), pendingFetchReq(t, srv.URL, 6, 100, cp, t0.Add(time.Minute)))
	if err != nil {
		t.Fatalf("parallel Fetch: %v", err)
	}

	if len(parPage.Items) != n || len(seqPage.Items) != n {
		t.Fatalf("items seq=%d par=%d, want %d", len(seqPage.Items), len(parPage.Items), n)
	}
	for i := range n {
		got, want := parPage.Items[i], seqPage.Items[i]
		if got.RecordKey != want.RecordKey || got.SourcePosition != want.SourcePosition || got.Revision != want.Revision || shape(got) != shape(want) {
			t.Fatalf("item %d mismatch:\ngot  %+v\nwant %+v", i, got, want)
		}
		if len(got.Attachments) != len(want.Attachments) {
			t.Fatalf("item %d attachment count = %d, want %d", i, len(got.Attachments), len(want.Attachments))
		}
		for j := range got.Attachments {
			if got.Attachments[j].SHA256 != want.Attachments[j].SHA256 || got.Attachments[j].Ref != want.Attachments[j].Ref {
				t.Fatalf("item %d attachment %d mismatch: got %+v want %+v", i, j, got.Attachments[j], want.Attachments[j])
			}
		}
	}
	seqCP, _ := json.Marshal(seqPage.Checkpoint)
	parCP, _ := json.Marshal(parPage.Checkpoint)
	if string(parCP) != string(seqCP) {
		t.Fatalf("checkpoint mismatch:\ngot  %s\nwant %s", parCP, seqCP)
	}

	t.Run("page_cut_defers_remaining_and_ignores_uncut_errors", func(t *testing.T) {
		s3.mu.Lock()
		s3.fail = map[string]int{pendingMediaKey(5): http.StatusInternalServerError}
		s3.mu.Unlock()
		defer func() {
			s3.mu.Lock()
			s3.fail = nil
			s3.mu.Unlock()
		}()

		conn := NewPrefixConnector()
		defer conn.Close()
		page, err := conn.Fetch(context.Background(), pendingFetchReq(t, srv.URL, 6, 3, cp, t0.Add(time.Minute)))
		if err != nil {
			t.Fatalf("cut page should not fail on deferred entry error: %v", err)
		}
		if len(page.Items) != 3 || !page.More || page.Diagnostics["documents_waiting"] != n-3 {
			t.Fatalf("cut page = %d items, more=%v, diag=%v", len(page.Items), page.More, page.Diagnostics)
		}
		for i := range 3 {
			wantKey := fmt.Sprintf("item%02d", i)
			if page.Items[i].RecordKey != wantKey {
				t.Fatalf("item %d key = %q, want %q", i, page.Items[i].RecordKey, wantKey)
			}
		}
	})
}

func TestSidecarPendingParallelHandlesPartialMissingChangedAndExpired(t *testing.T) {
	t0 := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	now := t0.Add(100 * time.Second)

	var s3 *simS3
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s3.ServeHTTP(w, r)
	}))
	defer srv.Close()

	var cp checkpoint
	s3, cp = seedPendingFixture(t, srv.URL, 6, t0)
	// Entry 0: first candidate media is missing, second candidate succeeds.
	cp.Pending[0].Media = []string{"feed/binary/item00_lr.jpg", pendingMediaKey(0)}
	// Entry 1: media still missing, wait not expired -> kept waiting without reading document.
	delete(s3.objects, pendingMediaKey(1))
	// Entry 2: media present, document disappeared -> skipped.
	delete(s3.objects, pendingDocKey(2))
	// Entry 3: media present, document ETag changed -> skipped.
	doc3 := s3.objects[pendingDocKey(3)]
	doc3.ETag = `"d-03-new"`
	s3.objects[pendingDocKey(3)] = doc3
	// Entry 4: media missing, wait expired -> emitted alone under Media[0]'s record key.
	delete(s3.objects, pendingMediaKey(4))
	cp.Pending[4].Since = now.Add(-600 * time.Second).UTC().Format(time.RFC3339Nano)
	// Entry 5: normal ready pair.

	s3.delay = func(key string) time.Duration {
		var i int
		if _, err := fmt.Sscanf(key, "feed/binary/item%02d", &i); err != nil {
			_, _ = fmt.Sscanf(key, "feed/2026/01/02/03/item%02d-1.xml", &i)
		}
		return time.Duration(6-i) * time.Millisecond
	}

	conn := NewPrefixConnector()
	defer conn.Close()
	page, err := conn.Fetch(context.Background(), pendingFetchReq(t, srv.URL, 4, 100, cp, now))
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}

	wantShapes := []string{
		"item00 source/source=" + pendingDocKey(0) + " media/companion=" + pendingMediaKey(0),
		"item04 source/source=" + pendingDocKey(4),
		"item05 source/source=" + pendingDocKey(5) + " media/companion=" + pendingMediaKey(5),
	}
	if got := shapes(page); strings.Join(got, "|") != strings.Join(wantShapes, "|") {
		t.Fatalf("shapes = %v, want %v", got, wantShapes)
	}
	if page.Diagnostics["pairs_done"] != int64(2) || page.Diagnostics["documents_alone"] != int64(1) || page.Diagnostics["objects_skipped"] != int64(2) || page.Diagnostics["documents_waiting"] != 1 {
		t.Fatalf("unexpected diagnostics: %+v", page.Diagnostics)
	}
	gotCP, ok := page.Checkpoint.(checkpoint)
	if !ok || len(gotCP.Pending) != 1 || gotCP.Pending[0].Document != pendingDocKey(1) {
		t.Fatalf("pending checkpoint = %+v, want only %s", page.Checkpoint, pendingDocKey(1))
	}
	s3.mu.Lock()
	doc1Hits := s3.getHits[pendingDocKey(1)]
	s3.mu.Unlock()
	if doc1Hits != 0 {
		t.Fatalf("waiting document %s was fetched %d times, want 0", pendingDocKey(1), doc1Hits)
	}

	t.Run("propagates_media_storage_error", func(t *testing.T) {
		s3.mu.Lock()
		s3.fail = map[string]int{pendingMediaKey(5): http.StatusInternalServerError}
		s3.mu.Unlock()
		defer func() {
			s3.mu.Lock()
			s3.fail = nil
			s3.mu.Unlock()
		}()
		c := NewPrefixConnector()
		defer c.Close()
		if _, err := c.Fetch(context.Background(), pendingFetchReq(t, srv.URL, 4, 100, cp, now)); err == nil || !strings.Contains(err.Error(), "storage_unavailable") {
			t.Fatalf("media error = %v, want storage_unavailable", err)
		}
	})

	t.Run("propagates_document_storage_error", func(t *testing.T) {
		s3.mu.Lock()
		s3.fail = map[string]int{pendingDocKey(5): http.StatusInternalServerError}
		s3.mu.Unlock()
		defer func() {
			s3.mu.Lock()
			s3.fail = nil
			s3.mu.Unlock()
		}()
		c := NewPrefixConnector()
		defer c.Close()
		if _, err := c.Fetch(context.Background(), pendingFetchReq(t, srv.URL, 4, 100, cp, now)); err == nil || !strings.Contains(err.Error(), "storage_unavailable") {
			t.Fatalf("document error = %v, want storage_unavailable", err)
		}
	})
}

func TestSidecarPendingParallelCancellationStopsWorkers(t *testing.T) {
	t0 := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)

	t.Run("in_flight_cancellation", func(t *testing.T) {
		gate := make(chan struct{})
		started := make(chan string, 16)
		var s3 *simS3
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s3.ServeHTTP(w, r)
		}))
		defer srv.Close()

		var cp checkpoint
		s3, cp = seedPendingFixture(t, srv.URL, 8, t0)
		s3.block = func(key string) <-chan struct{} {
			started <- key
			return gate
		}

		conn := NewPrefixConnector()
		defer conn.Close()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := conn.Fetch(ctx, pendingFetchReq(t, srv.URL, 4, 100, cp, t0.Add(time.Minute)))
			done <- err
		}()
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("no pending sidecar GetObject started")
		}
		cancel()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "prefix_cancelled") {
				t.Fatalf("cancelled Fetch error = %v, want prefix_cancelled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Fetch did not return promptly after cancellation")
		}
		close(gate)
	})

	t.Run("pre_cancelled_context", func(t *testing.T) {
		var s3 *simS3
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s3.ServeHTTP(w, r)
		}))
		defer srv.Close()

		var cp checkpoint
		s3, cp = seedPendingFixture(t, srv.URL, 4, t0)

		conn := NewPrefixConnector()
		defer conn.Close()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		// Note: ListObjectsV2 runs before resolvePending; test resolvePending directly
		// on a pre-cancelled context to guarantee zero GETs.
		c, err := decodeConfig(pendingFetchReq(t, srv.URL, 4, 100, cp, t0.Add(time.Minute)).Connector.Config)
		if err != nil {
			t.Fatal(err)
		}
		store, err := conn.clients.storage(c, makeCredForTB(t))
		if err != nil {
			t.Fatal(err)
		}
		var cached int64
		p := &pairing{
			c:      c,
			store:  store,
			cp:     &cp,
			now:    t0.Add(time.Minute),
			page:   &quivrplugin.Page{},
			cache:  map[string][]byte{},
			cached: &cached,
			paired: map[string]bool{},
		}
		err = p.resolvePending(ctx)
		if err == nil || !strings.Contains(err.Error(), "prefix_cancelled") {
			t.Fatalf("pre-cancelled resolvePending error = %v, want prefix_cancelled", err)
		}
		s3.mu.Lock()
		hits := len(s3.getHits)
		s3.mu.Unlock()
		if hits != 0 {
			t.Fatalf("pre-cancelled resolvePending issued %d GETs, want 0", hits)
		}
	})
}

func benchmarkSidecarResolvePending(b *testing.B, concurrency int) {
	t0 := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	const n = 16
	var s3 *simS3
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s3.ServeHTTP(w, r)
	}))
	defer srv.Close()

	var cp checkpoint
	s3, cp = seedPendingFixture(b, srv.URL, n, t0)
	s3.delay = func(string) time.Duration { return 2 * time.Millisecond }

	conn := NewPrefixConnector()
	defer conn.Close()
	req := pendingFetchReq(b, srv.URL, concurrency, 100, cp, t0.Add(time.Minute))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		page, err := conn.Fetch(context.Background(), req)
		if err != nil {
			b.Fatalf("Fetch: %v", err)
		}
		if len(page.Items) != n {
			b.Fatalf("items = %d, want %d", len(page.Items), n)
		}
	}
}

func BenchmarkSidecarResolvePendingSequential(b *testing.B) {
	benchmarkSidecarResolvePending(b, 1)
}

func BenchmarkSidecarResolvePendingParallel(b *testing.B) {
	benchmarkSidecarResolvePending(b, 8)
}
