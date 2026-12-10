package plugin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html"
	"math/big"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// Sidecar pairing (Plugin API 0.26.0, companion attachments): a metadata
// document that names a media file of the same bucket becomes one item with
// the document as its source attachment and the media file as a companion.
const (
	// companionKey is the Part key the media file is published under.
	companionKey = "media"
	// maxReferences bounds the references read from one document.
	maxReferences = 64
	// maxPending bounds the documents waiting for their media file, and
	// maxPendingBytes their serialized size in the checkpoint.
	maxPending      = 64
	maxPendingBytes = 32 << 10
	maxWaitSeconds  = 7 * 24 * 3600
	// maxPendingMedia bounds the media keys a waiting document keeps.
	maxPendingMedia = 4
	// maxAttached bounds the attached media keys remembered so that their
	// own later listing is not ingested alone (oldest first out).
	maxAttached = 64
	// maxLonePositionDigits bounds the positions of objects with sidecars:
	// the paired band starts above all of them and stays within the
	// protocol's 256 characters.
	maxLonePositionDigits = 255
	// maxPendingConcurrency caps worker pool size for pending sidecar reads,
	// matching the configured concurrency limit and idle connection pool.
	maxPendingConcurrency = 32
)

// pairBand lifts the Source Position of an item carrying a metadata document
// above any position a lone media file of the same Record gets (at most
// maxLonePositionDigits digits), so the paired Version stays current
// whatever order the two objects are read in.
var pairBand = new(big.Int).Exp(big.NewInt(10), big.NewInt(maxLonePositionDigits), nil)

type sidecarConfig struct {
	Patterns         []string `json:"patterns"`
	ReferencePattern string   `json:"reference_pattern"`
	MediaPatterns    []string `json:"media_patterns"`
	ReferenceHosts   []string `json:"reference_hosts"`
	WaitSeconds      int      `json:"wait_seconds"`
	// IngestLoneMedia false ingests media files only through a document.
	IngestLoneMedia *bool `json:"ingest_lone_media"`

	documents []*regexp.Regexp
	media     []*regexp.Regexp
	reference *regexp.Regexp
	hosts     map[string]bool
}

func (s *sidecarConfig) compile() error {
	invalid := quivrplugin.SourceError("invalid_config", "sidecars needs patterns, media_patterns and a reference_pattern with exactly one capture group")
	if len(s.Patterns) == 0 || len(s.MediaPatterns) == 0 || s.ReferencePattern == "" || s.WaitSeconds < 0 || s.WaitSeconds > maxWaitSeconds {
		return invalid
	}
	for _, row := range []struct {
		globs []string
		out   *[]*regexp.Regexp
	}{{s.Patterns, &s.documents}, {s.MediaPatterns, &s.media}} {
		for _, p := range row.globs {
			re, err := glob(p)
			if err != nil {
				return invalid
			}
			*row.out = append(*row.out, re)
		}
	}
	re, err := regexp.Compile(s.ReferencePattern)
	if err != nil || re.NumSubexp() != 1 {
		return invalid
	}
	s.reference = re
	s.hosts = map[string]bool{}
	for _, h := range s.ReferenceHosts {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" || strings.ContainsAny(h, "/@?#") {
			return quivrplugin.SourceError("invalid_config", "reference_hosts are host names, optionally with a port")
		}
		s.hosts[h] = true
	}
	return nil
}

func matchesAny(res []*regexp.Regexp, key string) bool {
	for _, re := range res {
		if re.MatchString(key) {
			return true
		}
	}
	return false
}

// isDocument reports whether key is a metadata document to pair.
func (c prefixConfig) isDocument(key string) bool {
	return c.Sidecars != nil && matchesAny(c.Sidecars.documents, key)
}

// attachedPair is a recently paired media file, with the document it was
// paired with, kept so that its own later listing is not ingested alone.
type attachedPair struct {
	Media        string `json:"media"`
	ETag         string `json:"etag"`
	Document     string `json:"document"`
	DocumentETag string `json:"document_etag"`
}

// loneMedia decides a media file read on its own. It is skipped when it is
// the bytes a document attached recently, when a waiting document names it,
// or for every media file when ingest_lone_media is false: a lone item would
// only be an older Version of the pair. When a document attached other
// bytes under that key, repair is that pair, to pair the new bytes again;
// the caller forgets it once the listing is consumed.
func (p *pairing) loneMedia(key, etag string) (skip bool, repair *attachedPair) {
	if !p.c.isMedia(key) {
		return false, nil
	}
	for _, a := range p.cp.Attached {
		if a.Media == key {
			if a.ETag == etag {
				p.forget(key)
				return true, nil
			}
			return false, &a
		}
	}
	if p.skipsAllLoneMedia() {
		return true, nil
	}
	for _, w := range p.cp.Pending {
		if slices.Contains(w.Media, key) {
			return true, nil
		}
	}
	return false, nil
}

// forget drops the attached entry of a media file once its listing is
// consumed.
func (p *pairing) forget(key string) {
	p.cp.Attached = slices.DeleteFunc(p.cp.Attached, func(a attachedPair) bool { return a.Media == key })
}

func (p *pairing) skipsAllLoneMedia() bool {
	l := p.c.Sidecars.IngestLoneMedia
	return l != nil && !*l
}

// repair pairs the new bytes of a media file with the document it was
// paired with; false when that document changed or disappeared since.
func (p *pairing) repair(ctx context.Context, a attachedPair, media object) (bool, error) {
	data, contentType, err := p.store.get(ctx, a.Document, a.DocumentETag, p.c.MaxObjectBytes)
	if errors.Is(err, errObjectMissing) || errors.Is(err, errObjectChanged) || errors.Is(err, errObjectTooLarge) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	doc := object{key: a.Document, etag: a.DocumentETag, mediaType: p.c.resolveMediaType(a.Document, contentType), data: data}
	return true, p.emit(doc, media.key, &media)
}

// isMedia reports whether key is an object a document may attach: one the
// connector ingests itself, matched by media_patterns, and not a document.
func (c prefixConfig) isMedia(key string) bool {
	return c.Sidecars != nil && c.acceptsKey(key) && matchesAny(c.Sidecars.media, key) && !c.isDocument(key)
}

// mediaReferences lists, in document order and without repeats, the media
// keys of the configured bucket a document names. A reference to any other
// host or bucket is ignored: it is never fetched.
func (c prefixConfig) mediaReferences(documentKey string, document []byte) []string {
	var keys []string
	seen := map[string]bool{}
	for _, m := range c.Sidecars.reference.FindAllSubmatch(document, maxReferences) {
		key, ok := c.resolveReference(documentKey, string(m[1]))
		if ok && !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
	}
	return keys
}

// resolveReference maps one reference to an object key of the configured
// bucket: a relative path (from the document's folder), an s3://bucket/key
// URL, or an http(s) URL of the bucket on its endpoint or on Amazon S3 (path
// or virtual-hosted style), or on a configured reference host. The URL path
// is decoded once, as a client encodes a key into a URL.
func (c prefixConfig) resolveReference(documentKey, raw string) (string, bool) {
	raw = strings.TrimSpace(html.UnescapeString(raw))
	u, err := url.Parse(raw)
	if raw == "" || err != nil || u.User != nil || u.Opaque != "" {
		return "", false
	}
	var key string
	host := strings.ToLower(u.Host)
	bucket := strings.ToLower(c.Bucket)
	switch scheme := strings.ToLower(u.Scheme); {
	case scheme == "" && host == "":
		if strings.HasPrefix(u.Path, "/") {
			key = strings.TrimPrefix(u.Path, "/")
		} else {
			key = path.Join(path.Dir(documentKey), u.Path)
			if key == ".." || strings.HasPrefix(key, "../") {
				return "", false
			}
		}
	case scheme == "s3":
		if host != bucket {
			return "", false
		}
		key = strings.TrimPrefix(u.Path, "/")
	case scheme == "http" || scheme == "https":
		var ok bool
		if key, ok = c.bucketPath(host, u.Path); !ok {
			return "", false
		}
	default:
		return "", false
	}
	if key == "" || len(key) > 512 || !utf8.ValidString(key) || strings.ContainsRune(key, 0) || key == documentKey || !c.isMedia(key) {
		return "", false
	}
	return key, true
}

// bucketPath returns the key an http(s) URL host and decoded path address in
// the configured bucket.
func (c prefixConfig) bucketPath(host, p string) (string, bool) {
	bucket := strings.ToLower(c.Bucket)
	trimmed := strings.TrimPrefix(p, "/")
	pathStyle := func() (string, bool) {
		b, key, ok := strings.Cut(trimmed, "/")
		return key, ok && strings.EqualFold(b, c.Bucket)
	}
	if c.Sidecars.hosts[host] {
		return trimmed, true
	}
	if c.Endpoint != "" {
		endpoint, err := url.Parse(c.Endpoint)
		if err != nil {
			return "", false
		}
		origin := strings.ToLower(endpoint.Host)
		switch host {
		case origin:
			return pathStyle()
		case bucket + "." + origin:
			return trimmed, true
		}
		return "", false
	}
	name, port := host, ""
	if i := strings.LastIndexByte(host, ':'); i >= 0 {
		name, port = host[:i], host[i+1:]
	}
	if port != "" && port != "443" && port != "80" {
		return "", false
	}
	region := strings.ToLower(c.Region)
	for _, service := range []string{"s3.amazonaws.com", "s3." + region + ".amazonaws.com", "s3-" + region + ".amazonaws.com"} {
		switch name {
		case service:
			return pathStyle()
		case bucket + "." + service:
			return trimmed, true
		}
	}
	return "", false
}

// recordKey is the Record Key record_key_pattern gives an object key; the
// position pattern, written for documents, does not apply to media files.
func (c prefixConfig) recordKey(key string) (string, error) {
	recordKey, _, err := c.identityWith(key, 1, nil)
	return recordKey, err
}

// pairedPosition is the Source Position of an item that carries a metadata
// document: its own position, lifted into the paired band.
func pairedPosition(pos string) string {
	n, _ := new(big.Int).SetString(pos, 10)
	return new(big.Int).Add(n, pairBand).String()
}

// pendingPair is a metadata document whose media file was not readable yet,
// kept in the checkpoint until it is, or until wait_seconds pass.
type pendingPair struct {
	Document string `json:"document"`
	ETag     string `json:"etag"`
	// Media are the media keys the document names, in document order.
	Media []string `json:"media"`
	Since string   `json:"since"`
}

// pairing emits the items of one page that carry a metadata document.
type pairing struct {
	c      prefixConfig
	store  *storage
	cp     *checkpoint
	now    time.Time
	page   *quivrplugin.Page
	cache  map[string][]byte
	cached *int64
	// paired are the media files attached on this page: a lone item for
	// them would only be an older Version.
	paired map[string]bool
	// deferred is set when waiting documents were left for the next page.
	deferred bool
}

// object is one read object an item attaches.
type object struct {
	key, etag, mediaType string
	data                 []byte
}

// attachment caches o's bytes for OpenAttachment and describes them.
func (p *pairing) attachment(o object, key, role string) (quivrplugin.Attachment, string, error) {
	refBytes, _ := json.Marshal(objectRef{Key: o.key, ETag: o.etag})
	ref := string(refBytes)
	if len(ref) > 1024 {
		return quivrplugin.Attachment{}, "", quivrplugin.SourceError("unsupported_object_identity", "object reference exceeds the protocol bound")
	}
	h := sha256.Sum256(o.data)
	digest := hex.EncodeToString(h[:])
	size := int64(len(o.data))
	p.cache[ref] = o.data
	*p.cached += size
	return quivrplugin.Attachment{Key: key, Role: role, MediaType: o.mediaType, SizeBytes: &size, SHA256: digest, Ref: ref}, digest, nil
}

// emit appends the item of a document, with its media file when found,
// under the media file's Record Key and in the paired position band.
func (p *pairing) emit(doc object, mediaKey string, media *object) error {
	recordKey, err := p.c.recordKey(mediaKey)
	if err != nil {
		return err
	}
	_, pos, err := p.c.identity(doc.key, p.cp.ObjectsDone+1)
	if err != nil {
		return err
	}
	source, digest, err := p.attachment(doc, "source", "source")
	if err != nil {
		return err
	}
	attachments := []quivrplugin.Attachment{source}
	identity := pos + ":" + doc.etag + ":" + digest + ":" + mediaKey
	if media != nil {
		companion, mediaDigest, err := p.attachment(*media, companionKey, quivrplugin.CompanionRole)
		if err != nil {
			return err
		}
		attachments = append(attachments, companion)
		identity += ":" + media.etag + ":" + mediaDigest
		p.paired[mediaKey] = true
		p.cp.PairsDone++
		p.cp.Attached = append(p.cp.Attached, attachedPair{Media: mediaKey, ETag: media.etag, Document: doc.key, DocumentETag: doc.etag})
		if len(p.cp.Attached) > maxAttached {
			p.cp.Attached = p.cp.Attached[len(p.cp.Attached)-maxAttached:]
		}
	} else {
		p.cp.DocumentsAlone++
	}
	rev := sha256.Sum256([]byte(identity))
	p.page.Items = append(p.page.Items, quivrplugin.Item{
		RecordKey:      recordKey,
		SourcePosition: pairedPosition(pos),
		Revision:       hex.EncodeToString(rev[:]),
		Content:        quivrplugin.NewManifest(),
		Attachments:    attachments,
	})
	p.cp.ObjectsDone++
	return nil
}

// readMedia reads the first media file of keys the connector may attach
// now; nil when none is readable yet.
func (p *pairing) readMedia(ctx context.Context, keys []string) (string, *object, error) {
	for _, key := range keys {
		data, contentType, etag, err := p.store.read(ctx, key, "", p.c.MaxObjectBytes)
		if errors.Is(err, errObjectMissing) || errors.Is(err, errObjectTooLarge) || err == nil && len(data) == 0 {
			continue
		}
		if err != nil {
			return "", nil, err
		}
		mt := p.c.resolveMediaType(key, contentType)
		if !p.c.allowsMediaType(mt) {
			continue
		}
		return key, &object{key: key, etag: etag, mediaType: mt, data: data}, nil
	}
	return "", nil, nil
}

// document handles a listed metadata document. It returns false when the
// document names no media file of the bucket: it is then ingested alone,
// as any object. Otherwise the document is paired, emitted alone under its
// media file's Record, or kept waiting in the checkpoint.
func (p *pairing) document(ctx context.Context, doc object) (bool, error) {
	refs := p.c.mediaReferences(doc.key, doc.data)
	if len(refs) == 0 {
		return false, nil
	}
	key, media, err := p.readMedia(ctx, refs)
	if err != nil {
		return true, err
	}
	if media != nil {
		return true, p.emit(doc, key, media)
	}
	if p.c.Sidecars.WaitSeconds > 0 {
		waiting := append(p.cp.Pending, pendingPair{Document: doc.key, ETag: doc.etag, Media: refs[:min(len(refs), maxPendingMedia)], Since: p.now.UTC().Format(time.RFC3339Nano)})
		if b, _ := json.Marshal(waiting); len(waiting) <= maxPending && len(b) <= maxPendingBytes {
			p.cp.Pending = waiting
			return true, nil
		}
	}
	return true, p.emit(doc, refs[0], nil)
}

type pendingResult struct {
	doc      object
	mediaKey string
	media    *object
	waiting  bool
	skipped  bool
	err      error
}

func (r *pendingResult) bytes() int64 {
	n := int64(len(r.doc.data))
	if r.media != nil {
		n += int64(len(r.media.data))
	}
	return n
}

type pendingSlot struct {
	res   pendingResult
	size  int64
	ready chan struct{}
}

// pendingPrefetcher resolves pending sidecar media and document reads with
// bounded concurrency and a bounded lookahead window while the caller consumes
// results strictly in pending checkpoint order.
type pendingPrefetcher struct {
	ctx       context.Context
	cancel    context.CancelFunc
	p         *pairing
	pending   []pendingPair
	lookahead int
	spare     chan struct{}
	results   []pendingSlot

	mu       sync.Mutex
	next     int
	cursor   int
	buffered int64
	wake     chan struct{}

	wg       sync.WaitGroup
	stopOnce sync.Once
}

func newPendingPrefetcher(ctx context.Context, p *pairing, pending []pendingPair) *pendingPrefetcher {
	concurrency := min(max(p.c.Concurrency, 1), maxPendingConcurrency)
	workers := min(concurrency, len(pending))
	lookahead := min(concurrency*prefetchLookaheadFactor, len(pending))
	pctx, cancel := context.WithCancel(ctx)
	pf := &pendingPrefetcher{
		ctx:       pctx,
		cancel:    cancel,
		p:         p,
		pending:   pending,
		lookahead: lookahead,
		results:   make([]pendingSlot, len(pending)),
		wake:      make(chan struct{}),
	}
	if concurrency > workers {
		pf.spare = make(chan struct{}, concurrency-workers)
	}
	for i := range pf.results {
		pf.results[i].ready = make(chan struct{})
	}
	pf.wg.Add(workers)
	for range workers {
		go pf.worker()
	}
	return pf
}

func (pf *pendingPrefetcher) claim() (int, bool) {
	for {
		pf.mu.Lock()
		if pf.ctx.Err() != nil || pf.next >= len(pf.pending) {
			pf.mu.Unlock()
			return 0, false
		}
		if pf.next < pf.cursor+pf.lookahead &&
			(pf.next == pf.cursor || pf.buffered < prefetchLookaheadBytes) {
			idx := pf.next
			pf.next++
			pf.mu.Unlock()
			return idx, true
		}
		wake := pf.wake
		pf.mu.Unlock()
		select {
		case <-wake:
		case <-pf.ctx.Done():
			return 0, false
		}
	}
}

func (pf *pendingPrefetcher) worker() {
	defer pf.wg.Done()
	for {
		idx, ok := pf.claim()
		if !ok {
			return
		}
		res := pf.p.resolvePendingEntry(pf.ctx, pf.pending[idx], pf.spare)
		size := res.bytes()
		pf.mu.Lock()
		pf.buffered += size
		pf.mu.Unlock()
		pf.results[idx].res = res
		pf.results[idx].size = size
		close(pf.results[idx].ready)
	}
}

func (pf *pendingPrefetcher) result(i int) (pendingResult, int64, error) {
	slot := &pf.results[i]
	select {
	case <-slot.ready:
		return pf.finish(slot)
	default:
	}
	select {
	case <-slot.ready:
		return pf.finish(slot)
	case <-pf.ctx.Done():
		return pendingResult{}, 0, prefixCancelled()
	}
}

func (pf *pendingPrefetcher) finish(slot *pendingSlot) (pendingResult, int64, error) {
	res := slot.res
	size := slot.size
	slot.res = pendingResult{}
	if res.err != nil && pf.ctx.Err() != nil {
		return pendingResult{}, size, prefixCancelled()
	}
	return res, size, res.err
}

func (pf *pendingPrefetcher) advance(freed int64) {
	pf.mu.Lock()
	pf.cursor++
	pf.buffered -= freed
	close(pf.wake)
	pf.wake = make(chan struct{})
	pf.mu.Unlock()
}

func (pf *pendingPrefetcher) stop() {
	pf.stopOnce.Do(pf.cancel)
	pf.wg.Wait()
}

// resolvePendingEntry reads the media and, when ready or expired, the
// metadata document for one waiting pair. When spare is non-nil and the wait
// has expired, it overlaps the document read with the media read using a
// spare concurrency slot while preserving media-first error precedence.
func (p *pairing) resolvePendingEntry(ctx context.Context, w pendingPair, spare chan struct{}) pendingResult {
	since, _ := time.Parse(time.RFC3339Nano, w.Since)
	expired := !p.now.Before(since.Add(time.Duration(p.c.Sidecars.WaitSeconds) * time.Second))

	var (
		mediaKey string
		media    *object
		mediaErr error
		docData  []byte
		docCT    string
		docErr   error
		docRead  bool
	)

	if expired && spare != nil {
		select {
		case spare <- struct{}{}:
			docRead = true
			entryCtx, entryCancel := context.WithCancel(ctx)
			docDone := make(chan struct{})
			go func() {
				defer func() {
					<-spare
					close(docDone)
				}()
				docData, docCT, docErr = p.store.get(entryCtx, w.Document, w.ETag, p.c.MaxObjectBytes)
			}()
			mediaKey, media, mediaErr = p.readMedia(entryCtx, w.Media)
			if mediaErr != nil {
				entryCancel()
			}
			<-docDone
			entryCancel()
		default:
		}
	}

	if !docRead {
		mediaKey, media, mediaErr = p.readMedia(ctx, w.Media)
	}
	if mediaErr != nil {
		return pendingResult{err: mediaErr}
	}
	if media == nil && !expired {
		return pendingResult{waiting: true}
	}
	if !docRead {
		docData, docCT, docErr = p.store.get(ctx, w.Document, w.ETag, p.c.MaxObjectBytes)
	}
	if errors.Is(docErr, errObjectMissing) || errors.Is(docErr, errObjectChanged) || errors.Is(docErr, errObjectTooLarge) {
		return pendingResult{skipped: true}
	}
	if docErr != nil {
		return pendingResult{err: docErr}
	}
	doc := object{key: w.Document, etag: w.ETag, mediaType: p.c.resolveMediaType(w.Document, docCT), data: docData}
	if media == nil {
		mediaKey = w.Media[0]
	}
	return pendingResult{doc: doc, mediaKey: mediaKey, media: media}
}

// resolvePending emits the waiting documents whose media file is now
// readable, or whose wait is over, within the page's batch size and byte
// bound, and keeps the others waiting. A document that changed or
// disappeared since is dropped: a changed one is listed again in timestamp
// mode.
func (p *pairing) resolvePending(ctx context.Context) error {
	if len(p.cp.Pending) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return prefixCancelled()
	}
	if p.c.Concurrency <= 1 {
		return p.resolvePendingSequential(ctx)
	}
	return p.resolvePendingParallel(ctx)
}

func (p *pairing) resolvePendingSequential(ctx context.Context) error {
	var keep []pendingPair
	for i, w := range p.cp.Pending {
		if err := ctx.Err(); err != nil {
			return prefixCancelled()
		}
		// A pair may cache two objects of up to max_object_bytes each.
		if len(p.page.Items) >= p.c.BatchSize || len(p.page.Items) > 0 && *p.cached+2*p.c.MaxObjectBytes > maxPageBytes {
			keep = append(keep, p.cp.Pending[i:]...)
			p.deferred = true
			break
		}
		res := p.resolvePendingEntry(ctx, w, nil)
		if res.err != nil {
			if ctx.Err() != nil {
				return prefixCancelled()
			}
			return res.err
		}
		if res.waiting {
			keep = append(keep, w)
			continue
		}
		if res.skipped {
			p.cp.ObjectsSkipped++
			continue
		}
		if err := p.emit(res.doc, res.mediaKey, res.media); err != nil {
			return err
		}
	}
	p.cp.Pending = keep
	return nil
}

func (p *pairing) resolvePendingParallel(ctx context.Context) error {
	if len(p.page.Items) >= p.c.BatchSize || len(p.page.Items) > 0 && *p.cached+2*p.c.MaxObjectBytes > maxPageBytes {
		p.deferred = true
		return nil
	}
	pending := p.cp.Pending
	pf := newPendingPrefetcher(ctx, p, pending)
	defer pf.stop()

	var keep []pendingPair
	for i, w := range pending {
		if err := ctx.Err(); err != nil {
			return prefixCancelled()
		}
		// A pair may cache two objects of up to max_object_bytes each.
		if len(p.page.Items) >= p.c.BatchSize || len(p.page.Items) > 0 && *p.cached+2*p.c.MaxObjectBytes > maxPageBytes {
			keep = append(keep, pending[i:]...)
			p.deferred = true
			break
		}
		res, size, err := pf.result(i)
		if err != nil {
			return err
		}
		pf.advance(size)
		if res.waiting {
			keep = append(keep, w)
			continue
		}
		if res.skipped {
			p.cp.ObjectsSkipped++
			continue
		}
		if err := p.emit(res.doc, res.mediaKey, res.media); err != nil {
			return err
		}
	}
	pf.stop()
	p.cp.Pending = keep
	return nil
}
