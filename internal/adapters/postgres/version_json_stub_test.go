package postgres

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

// The stub is the only part of an offloaded extensions object that stays
// inline. It must carry the common metadata verbatim, and must never exist
// beside a transcript, which hydration reads from the object.
func TestVersionMetadataStub(t *testing.T) {
	t.Parallel()
	metadata := `"quivr.metadata":{"schema_version":"1","data":{"language":"en"}}`
	note := func(n int) string { return `{"quivr.metadata":{"data":{"note":"` + strings.Repeat("a", n) + `"}}}` }
	for _, tc := range []struct {
		name, extensions, want string
	}{
		{"common metadata alone", `{` + metadata + `}`, `{` + metadata + `}`},
		{"other extensions stay out", `{` + metadata + `,"example.editorial":{"data":{"headline":"Harbor"}}}`, `{` + metadata + `}`},
		{"transcript keeps the object authoritative", `{` + metadata + `,"audio-transcribe.transcript":{"data":{}}}`, ""},
		{"no common metadata gets the absence marker", `{"example.editorial":{"data":{"headline":"Harbor"}}}`, `{"quivr.metadata":null}`},
		{"stub at the bound", note(versionMetadataStubBytes - len(note(0))), note(versionMetadataStubBytes - len(note(0)))},
		{"stub over the bound", note(versionMetadataStubBytes - len(note(0)) + 1), ""},
		{"not an object", `[1]`, ""},
	} {
		if got := string(versionMetadataStub([]byte(tc.extensions))); got != tc.want {
			t.Fatalf("%s: stub = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// observedMetadataReads records which objects a compaction reads and lets a
// test change a Version while the object is being read.
type observedMetadataReads struct {
	content.Blobs
	mu     sync.Mutex
	reads  map[string]int
	onRead func(content.Blob)
	fail   map[string]error
}

func (o *observedMetadataReads) Read(ctx context.Context, blob content.Blob) ([]byte, error) {
	o.mu.Lock()
	o.reads[blob.Key]++
	hook := o.onRead
	err := o.fail[blob.Key]
	o.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if hook != nil {
		hook(blob)
	}
	return o.Blobs.Read(ctx, blob)
}

func (o *observedMetadataReads) count(key string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.reads[key]
}

// Compaction keeps the stub on new offloads, repairs Versions compacted before
// stubs existed from the object they reference, and never reselects a Version
// that already has one.
func TestVersionMetadataCompactionKeepsAndRepairsStubs(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	pool := MigratedAdapterPool(t, ctx)
	const org = "metadata-stubs"
	seedQueueCorpus(t, ctx, pool, org)
	store, objects := newVersionObjectStore(t)
	blobs := &observedMetadataReads{Blobs: store, reads: map[string]int{}}
	compactor := VersionMetadataCompactor{Pool: pool, Blobs: blobs}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	compact := func() {
		t.Helper()
		for {
			n, err := compactor.CompactBatch(ctx, 8)
			if err != nil {
				t.Fatal(err)
			}
			if n == 0 {
				return
			}
		}
	}
	filler := `"example.editorial":{"data":{"extra":"` + strings.Repeat("ferry arrival ", 40) + `"}}`
	metadata := func(language string) string {
		return `"quivr.metadata":{"schema_version":"1","data":{"language":"` + language + `"}}`
	}
	order := int64(0)
	seed := func(id, extensions string) {
		t.Helper()
		order++
		seedQueueRecord(t, ctx, pool, org, "record-"+id, id, "slot-"+id, "idle", order, true)
		exec(`UPDATE record_versions SET extensions=$3::jsonb WHERE organization=$1 AND id=$2`, org, id, extensions)
	}
	seed("offloaded", `{`+metadata("en")+`,`+filler+`}`)
	seed("transcript", `{`+metadata("en")+`,"audio-transcribe.transcript":{"data":{}},`+filler+`}`)
	seed("no-metadata", `{`+filler+`}`)
	exec(`INSERT INTO version_metadata_compaction(enabled) VALUES(true)`)
	compact()

	// legacy stores the object as an earlier compaction did, leaving '{}'.
	legacy := func(id, raw string) string {
		t.Helper()
		seed(id, "{}")
		blob, err := store.Put(ctx, org, []byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		exec(`INSERT INTO content_blobs(organization,blob_id,object_key,sha256,byte_length) VALUES($1,$2,$3,$4,$5)`,
			org, "object-"+id, blob.Key, blob.SHA256, blob.Size)
		exec(`UPDATE record_versions SET extensions_blob_id=$3 WHERE organization=$1 AND id=$2`, org, id, "object-"+id)
		return blob.Key
	}
	legacy("legacy", `{`+metadata("fr")+`,`+filler+`}`)
	legacy("legacy-plugin", `{"example.other":{"data":{"extra":"`+strings.Repeat("harbor ", 40)+`"}}}`)
	transcript := legacy("legacy-transcript", `{`+metadata("fr")+`,"audio-transcribe.transcript":{"data":{}}}`)
	malformed := legacy("legacy-malformed", `{"quivr.metadata":`)
	oversized := legacy("legacy-oversized", `{"quivr.metadata":{"data":{"note":"`+strings.Repeat("a", 1024)+`"}}}`)
	missing := legacy("legacy-missing", `{`+metadata("es")+`}`)
	unavailable := legacy("legacy-unavailable", `{`+metadata("de")+`}`)
	blobs.fail = map[string]error{
		missing:     content.ErrArtifactMissing,
		unavailable: errors.New("object store unavailable"),
	}
	// A Version republished while its object is read keeps what the republish wrote.
	legacy("legacy-republished", `{`+metadata("it")+`}`)
	const republished = `{"example.editorial": {}}`
	blobs.onRead = func(blob content.Blob) {
		var id string
		if pool.QueryRow(ctx, `SELECT id FROM record_versions WHERE organization=$1 AND id='legacy-republished'
 AND extensions_blob_id IN (SELECT blob_id FROM content_blobs WHERE organization=$1 AND object_key=$2)`, org, blob.Key).Scan(&id) == nil {
			exec(`UPDATE record_versions SET extensions=$2::jsonb,extensions_blob_id=NULL WHERE organization=$1 AND id='legacy-republished'`, org, republished)
		}
	}
	compact()
	delete(blobs.fail, unavailable)

	inline := func(id string) (extensions string, offloaded bool) {
		t.Helper()
		err := pool.QueryRow(ctx, `SELECT extensions::text,extensions_blob_id IS NOT NULL FROM record_versions
 WHERE organization=$1 AND id=$2`, org, id).Scan(&extensions, &offloaded)
		if err != nil {
			t.Fatal(err)
		}
		return extensions, offloaded
	}
	stub := func(language string) string {
		return `{"quivr.metadata": {"data": {"language": "` + language + `"}, "schema_version": "1"}}`
	}
	const marker = `{"quivr.metadata": null}`
	for _, tc := range []struct {
		id, extensions string
		offloaded      bool
	}{
		{"offloaded", stub("en"), true},
		{"no-metadata", marker, true},
		{"legacy", stub("fr"), true},
		{"legacy-plugin", marker, true},
		{"legacy-unavailable", "{}", true},
		{"legacy-republished", republished, false},
	} {
		if got, offloaded := inline(tc.id); got != tc.extensions || offloaded != tc.offloaded {
			t.Fatalf("%s: inline extensions %s, offloaded=%t; want %s, offloaded=%t", tc.id, got, offloaded, tc.extensions, tc.offloaded)
		}
	}

	// The object, not the stub, is what a full Version read returns.
	objectKey := func(id string) (key string) {
		t.Helper()
		err := pool.QueryRow(ctx, `SELECT b.object_key FROM record_versions v JOIN content_blobs b
 ON (b.organization,b.blob_id)=(v.organization,v.extensions_blob_id) WHERE v.organization=$1 AND v.id=$2`, org, id).Scan(&key)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	key, other := objectKey("offloaded"), objectKey("legacy")
	marked, markedLegacy := objectKey("no-metadata"), objectKey("legacy-plugin")
	objects.mu.Lock()
	full := strings.Contains(string(objects.data["/versions/"+key]), "ferry arrival") && strings.Contains(string(objects.data["/versions/"+other]), "ferry arrival")
	objects.mu.Unlock()
	if !full {
		t.Fatal("an offloaded object lost the extensions that the stub leaves out")
	}

	// Another pass leaves stubbed Versions alone: it neither reads their
	// objects nor rewrites their tuples.
	tuples := func() (versions string) {
		t.Helper()
		err := pool.QueryRow(ctx, `SELECT string_agg(id||':'||xmin::text,',' ORDER BY id) FROM record_versions
 WHERE organization=$1 AND id IN ('offloaded','legacy','no-metadata','legacy-plugin')`, org).Scan(&versions)
		if err != nil {
			t.Fatal(err)
		}
		return versions
	}
	before := tuples()
	for _, key := range []string{transcript, malformed, oversized, missing, unavailable} {
		if got := blobs.count(key); got != 1 {
			t.Fatalf("repair pass read %s %d times, want 1", key, got)
		}
	}
	compact()
	for _, key := range []string{transcript, malformed, oversized, missing} {
		if got := blobs.count(key) - 1; got != 0 {
			t.Errorf("after cursor wrap, compaction read unstubbable object %s %d extra times, want 0", key, got)
		}
	}
	if got := blobs.count(objectKey("transcript")); got != 0 {
		t.Errorf("compaction reread a newly offloaded transcript %d times, want 0", got)
	}
	if got, offloaded := inline("legacy-unavailable"); got != stub("de") || !offloaded || blobs.count(unavailable) != 2 {
		t.Errorf("transient read did not recover on the next pass: inline %s, offloaded=%t, reads=%d",
			got, offloaded, blobs.count(unavailable))
	}
	// Only the repair pass read an earlier object, and only once. The absence
	// marker settles a Version without common metadata as a stub does.
	reads := [4]int{blobs.count(key), blobs.count(other), blobs.count(marked), blobs.count(markedLegacy)}
	if reads != [4]int{0, 1, 0, 1} || before != tuples() {
		t.Fatalf("a stubbed Version was reselected: reads %v, tuples %s -> %s", reads, before, tuples())
	}
}
