package plugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

type checkpoint struct {
	Archive            string `json:"archive"`
	ETag               string `json:"etag"`
	ObjectSize         int64  `json:"object_size"`
	MemberOffset       int64  `json:"member_offset"`
	MembersDone        int64  `json:"members_done"`
	ArchiveMembersDone int64  `json:"archive_members_done"`
	Complete           bool   `json:"complete"`
}
type memberRef struct {
	Archive    string `json:"archive"`
	ETag       string `json:"etag"`
	Offset     int64  `json:"offset"`
	BatchStart int64  `json:"batch_start,omitempty"`
	BatchEnd   *int64 `json:"batch_end,omitempty"`
}
type bufferedMember struct {
	member
	offset int64
	data   []byte
}
type archivePage struct {
	*quivrplugin.Page
	end   checkpoint
	bytes int64
}

const streamIdleTTL = 15 * time.Minute

type archiveSession struct {
	mu      sync.Mutex
	reader  *archiveReader
	prepare *archivePreparation
	cursor  checkpoint
	pending *bufferedMember
	cache   map[string][]byte
	input   string
	page    *archivePage
	expires time.Time
	timer   *time.Timer
}
type ArchiveConnector struct {
	mu       sync.Mutex
	sessions map[string]*archiveSession
	clients  *clientPool
}

func NewArchiveConnector() *ArchiveConnector {
	return &ArchiveConnector{sessions: map[string]*archiveSession{}, clients: newClientPool(maxPooledClients)}
}
func sessionKey(org, id string, raw json.RawMessage, credential quivrplugin.Credential) string {
	var secret any
	_ = credential.Decode(&secret)
	b, _ := json.Marshal([]any{org, id, json.RawMessage(raw), secret})
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
func (a *ArchiveConnector) session(key string) (*archiveSession, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if s := a.sessions[key]; s != nil {
		s.mu.Lock()
		return s, nil
	}
	for k, s := range a.sessions {
		if s.mu.TryLock() {
			if !s.expires.After(time.Now()) || len(a.sessions) >= maxStreams && !s.preparing() {
				s.reset()
				delete(a.sessions, k)
			}
			s.mu.Unlock()
		}
	}
	if len(a.sessions) >= maxStreams {
		return nil, quivrplugin.TransientError("archive_capacity", "all archive stream slots are in use")
	}
	s := &archiveSession{}
	a.sessions[key] = s
	s.mu.Lock()
	return s, nil
}
func (s *archiveSession) reset() {
	if s.prepare != nil {
		s.prepare.cancel()
		s.prepare = nil
	}
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	if s.reader != nil {
		_ = s.reader.close()
		s.reader = nil
	}
	s.pending = nil
	s.page = nil
	s.cache = nil
	s.input = ""
}
func (s *archiveSession) retain() {
	s.expires = time.Now().Add(streamIdleTTL)
	if s.timer != nil {
		s.timer.Stop()
	}
	s.timer = time.AfterFunc(streamIdleTTL, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.expires.After(time.Now()) {
			s.reset()
		}
	})
}
func (a *ArchiveConnector) Close() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for key, s := range a.sessions {
		s.mu.Lock()
		s.reset()
		s.mu.Unlock()
		delete(a.sessions, key)
	}
	a.clients.close()
}
func cpJSON(cp checkpoint) string { b, _ := json.Marshal(cp); return string(b) }
func decodeCheckpoint(req *quivrplugin.FetchRequest, c archiveConfig) (checkpoint, error) {
	var serial struct {
		checkpoint
		ParallelVersion json.RawMessage `json:"parallel_version"`
		After           json.RawMessage `json:"after"`
		Archives        json.RawMessage `json:"archives"`
	}
	// Parallel fields require a recognized version. Treating one as a serial
	// cursor would lose the completed prefix and all active offsets.
	if req.DecodeCheckpoint(&serial) != nil || serial.ParallelVersion != nil ||
		serial.After != nil || serial.Archives != nil || !validCheckpoint(serial.checkpoint, c) {
		return checkpoint{}, quivrplugin.SourceError("invalid_checkpoint", "archive checkpoint is invalid")
	}
	return serial.checkpoint, nil
}
func validCheckpoint(cp checkpoint, c archiveConfig) bool {
	return cp.MemberOffset >= 0 && cp.MembersDone >= 0 && cp.ArchiveMembersDone >= 0 && cp.ObjectSize >= 0 &&
		(cp.Archive == "" || validArchiveKey(cp.Archive, c) && cp.ETag != "")
}

func validArchiveKey(key string, c archiveConfig) bool {
	return strings.HasPrefix(key, c.Prefix) && c.acceptsArchive(key)
}

func archiveSessionKey(base, archive string, c archiveConfig) string {
	if c.ArchiveConcurrency > 1 {
		return base + archive
	}
	return base
}

func (a *ArchiveConnector) Fetch(ctx context.Context, req *quivrplugin.FetchRequest) (*quivrplugin.Page, error) {
	c, err := decodeConfig(req.Connector.Config)
	if err != nil {
		return nil, err
	}
	store, err := newStorage(a.clients, c, req.Credential)
	if err != nil {
		return nil, err
	}
	defer store.close()
	key := sessionKey(req.OrganizationID, req.Connector.ID, req.Connector.Config, req.Credential)
	if c.ArchiveConcurrency > 1 {
		return a.fetchParallel(ctx, req, store, key)
	}
	cp, err := decodeCheckpoint(req, c)
	if err != nil {
		return nil, err
	}
	result, err := a.fetchPage(ctx, store, key, cp, true)
	if err != nil {
		return nil, err
	}
	return result.Page, nil
}

func (a *ArchiveConnector) fetchPage(ctx context.Context, store *storage, key string, cp checkpoint, follow bool) (*archivePage, error) {
	c := store.cfg
	s, err := a.session(archiveSessionKey(key, cp.Archive, c))
	if err != nil {
		return nil, err
	}
	defer s.mu.Unlock()
	input := cpJSON(cp)
	if s.page != nil && s.input == input {
		if _, err := store.head(ctx, s.cursor.Archive, s.cursor.ETag); err != nil {
			return nil, err
		}
		s.retain()
		return s.page, nil
	}
	if follow && (cp.Archive == "" || cp.Complete) {
		archives, err := store.archivesAfter(ctx, cp.Archive, 1)
		if err != nil {
			return nil, err
		}
		if len(archives) == 0 {
			page := &quivrplugin.Page{Checkpoint: cp, Diagnostics: diagnostics(cp, nil, c), SubmissionConcurrency: c.Concurrency}
			return &archivePage{Page: page, end: cp}, nil
		}
		obj := archives[0]
		cp = checkpoint{Archive: obj.Key, ETag: obj.ETag, ObjectSize: obj.Size, MembersDone: cp.MembersDone}
	}
	if err := ctx.Err(); err != nil {
		return nil, archiveError(err)
	}
	cold := (s.reader == nil && s.prepare == nil) || s.cursor != cp
	obj, err := store.head(ctx, cp.Archive, cp.ETag)
	if err != nil {
		return nil, err
	}
	if obj.Size != cp.ObjectSize {
		return nil, quivrplugin.SourceError("archive_changed", "archive size changed")
	}
	if cold {
		s.reset()
		s.cursor = cp
		if cp.MemberOffset > 0 && strings.HasSuffix(obj.Key, ".tar.gz") {
			s.preparePage(ctx, store, obj, true)
		} else {
			r, err := openArchive(ctx, store, obj)
			if err != nil {
				return nil, err
			}
			s.reader = r
			stop := context.AfterFunc(ctx, r.cancel)
			err = seekArchive(ctx, r, cp.MemberOffset)
			if !stop() {
				err = ctx.Err()
			}
			if err != nil {
				s.reset()
				return nil, archiveError(err)
			}
		}
	}
	// A TAR decoder cannot safely resume after a read was interrupted. Give
	// the first matching member to the session until it reaches a boundary.
	if s.reader != nil && s.reader.tar != nil && s.pending == nil {
		s.preparePage(ctx, store, obj, false)
	}
	offset := cp.MemberOffset
	var firstErr error
	if s.prepare != nil {
		result, err := s.prepare.await(ctx)
		if err != nil {
			return nil, err
		}
		s.prepare.cancel()
		s.prepare = nil
		s.reader, s.pending, offset, firstErr = result.reader, result.member, result.offset, result.err
		if firstErr != nil && firstErr != io.EOF {
			s.reset()
			return nil, archiveError(firstErr)
		}
	}
	r := s.reader
	batchStart := cp.MemberOffset
	page := &quivrplugin.Page{SubmissionConcurrency: c.Concurrency, AllowRepeatedRecordKeys: true}
	cut := "batch_size"
	var cached int64
	fail := func(err error) (*archivePage, error) { s.reset(); return nil, archiveError(err) }
	cp.MemberOffset = offset
	// Only a read after the first item needs to interrupt the stream on
	// cancellation. Before that, preparation can be consumed by a retry.
	var stop func() bool
	defer func() {
		if stop != nil && !stop() && s.reader == r {
			_ = r.close()
			s.reader = nil
		}
	}()
	for len(page.Items) < c.BatchSize {
		if err := ctx.Err(); err != nil && firstErr != io.EOF {
			if len(page.Items) == 0 {
				s.retain()
				return nil, archiveError(err)
			}
			return fail(err)
		}
		if len(page.Items) == 0 {
			s.cache = map[string][]byte{}
			s.page = nil
		}
		pending := s.pending
		s.pending = nil
		if pending == nil {
			err := firstErr
			if err == nil {
				if stop == nil {
					stop = context.AfterFunc(ctx, r.cancel)
				}
				pending, cp.MemberOffset, err = r.nextMatching(ctx, c, cp.MemberOffset)
			}
			if err == io.EOF {
				cp.Complete = true
				cut = "archive_end"
				_ = r.close()
				s.reader = nil
				break
			}
			if err != nil {
				return fail(err)
			}
		}
		cp.MemberOffset = pending.offset
		key, pos, err := c.identity(pending.name, cp.MembersDone+1)
		if err != nil {
			return fail(err)
		}
		// API 0.19 preserves each record's source order inside the page.
		if cached+int64(len(pending.data)) > c.pageBytes() {
			cut = "page_bytes"
			s.pending = pending
			break
		}
		refBytes, _ := json.Marshal(memberRef{Archive: cp.Archive, ETag: cp.ETag, Offset: pending.offset})
		ref := string(refBytes)
		if len(ref) > 1024 {
			return fail(quivrplugin.SourceError("unsupported_archive_identity", "archive reference exceeds the protocol bound"))
		}
		h := sha256.Sum256(pending.data)
		digest := hex.EncodeToString(h[:])
		size := int64(len(pending.data))
		s.cache[ref] = pending.data
		cached += size
		// Revision binds the numeric source position and bytes, so a correction
		// back to earlier bytes still creates a new version while replay converges.
		rev := sha256.Sum256([]byte(pos + ":" + digest))
		page.Items = append(page.Items, quivrplugin.Item{RecordKey: key, SourcePosition: pos, Revision: hex.EncodeToString(rev[:]), Content: quivrplugin.NewManifest(), Attachments: []quivrplugin.Attachment{{Key: "source", Role: "source", MediaType: c.MediaType, SizeBytes: &size, SHA256: digest, Ref: ref}}})
		cp.MemberOffset++
		cp.MembersDone++
		cp.ArchiveMembersDone++
	}
	// Every member carries the same page bounds. A cold attachment request for
	// the last member must rebuild the entire page, not start a later cache batch.
	for i := range page.Items {
		at := &page.Items[i].Attachments[0]
		var ref memberRef
		_ = json.Unmarshal([]byte(at.Ref), &ref)
		data := s.cache[at.Ref]
		delete(s.cache, at.Ref)
		ref.BatchStart = batchStart
		batchEnd := cp.MemberOffset
		ref.BatchEnd = &batchEnd
		raw, _ := json.Marshal(ref)
		if len(raw) > 1024 {
			// Preserve the already-admitted compact ref for escape-heavy object
			// keys. Legacy bounded recovery remains available after cache loss.
			ref.BatchStart, ref.BatchEnd = 0, nil
			raw, _ = json.Marshal(ref)
		}
		at.Ref = string(raw)
		s.cache[at.Ref] = data
	}
	page.Checkpoint = cp
	page.More = true
	page.Reads = int64(len(page.Items))
	detail := diagnostics(cp, r, c)
	detail["page_cut"], detail["page_bytes"], detail["page_items"] = cut, cached, len(page.Items)
	page.Diagnostics = detail
	s.cursor = cp
	s.input = input
	s.page = &archivePage{Page: page, end: cp, bytes: cached}
	s.retain()
	return s.page, nil
}
func diagnostics(cp checkpoint, r *archiveReader, c archiveConfig) map[string]any {
	read := int64(0)
	var left any
	if r != nil {
		read = r.bytes.Load()
		if r.total != nil {
			left = max(int64(0), *r.total-cp.ArchiveMembersDone)
		}
	}
	if cp.Complete {
		read = cp.ObjectSize
		left = int64(0)
	}
	if c.MembersTotal != nil {
		left = max(int64(0), *c.MembersTotal-cp.MembersDone)
	}
	read = min(read, cp.ObjectSize)
	percent := float64(0)
	if cp.ObjectSize > 0 {
		percent = 100 * float64(read) / float64(cp.ObjectSize)
	}
	return map[string]any{"archive": cp.Archive, "member_offset": cp.MemberOffset, "members_done": cp.MembersDone, "archive_members_done": cp.ArchiveMembersDone, "members_left": left, "compressed_bytes_read": read, "object_size_bytes": cp.ObjectSize, "progress_percent": percent, "archive_complete": cp.Complete}
}
func (a *ArchiveConnector) CheckCredential(ctx context.Context, req *quivrplugin.CredentialRequest) (*quivrplugin.CredentialStatus, error) {
	c, err := decodeConfig(req.Connector.Config)
	if err != nil {
		return nil, err
	}
	s, err := newStorage(a.clients, c, req.Credential)
	if err != nil {
		return nil, err
	}
	defer s.close()
	_, err = s.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(c.Bucket), Prefix: aws.String(c.Prefix), MaxKeys: aws.Int32(1)})
	if err != nil {
		return nil, storageError(err)
	}
	return &quivrplugin.CredentialStatus{}, nil
}

// OpenSmallAttachment lets the engine read the same member it would upload.
func (a *ArchiveConnector) OpenSmallAttachment(ctx context.Context, req *quivrplugin.AttachmentRequest) (io.ReadCloser, error) {
	return a.OpenAttachment(ctx, req)
}

func (a *ArchiveConnector) OpenAttachment(ctx context.Context, req *quivrplugin.AttachmentRequest) (io.ReadCloser, error) {
	c, err := decodeConfig(req.Connector.Config)
	if err != nil {
		return nil, err
	}
	var ref memberRef
	if json.Unmarshal([]byte(req.Attachment.Ref), &ref) != nil || ref.Offset < 0 || ref.BatchStart < 0 || ref.BatchStart > ref.Offset || (ref.BatchEnd != nil && *ref.BatchEnd <= ref.Offset) || (ref.BatchEnd == nil && ref.BatchStart != 0) || ref.ETag == "" || !strings.HasPrefix(ref.Archive, c.Prefix) || !c.acceptsArchive(ref.Archive) {
		return nil, quivrplugin.SourceError("invalid_attachment_ref", "archive member reference is invalid")
	}
	key := sessionKey(req.OrganizationID, req.Connector.ID, req.Connector.Config, req.Credential)
	session, err := a.session(archiveSessionKey(key, ref.Archive, c))
	if err != nil {
		return nil, err
	}
	defer session.mu.Unlock()
	if data, ok := session.cache[req.Attachment.Ref]; ok {
		return io.NopCloser(bytes.NewReader(data)), nil
	}
	store, err := newStorage(a.clients, c, req.Credential)
	if err != nil {
		return nil, err
	}
	defer store.close()
	obj, err := store.head(ctx, ref.Archive, ref.ETag)
	if err != nil {
		return nil, err
	}
	r, err := openArchive(ctx, store, obj)
	if err != nil {
		return nil, err
	}
	defer r.close()
	stop := context.AfterFunc(ctx, r.cancel)
	defer stop()
	// Losing the cache between fetch and upload rebuilds a bounded member
	// batch once, so concurrent grants do not each rescan the whole gzip stream.
	session.cache = map[string][]byte{}
	var cached int64
	// Older opaque refs have only archive/etag/offset. Retain their original
	// bounded-batch recovery, while new refs recover exact whole-page bounds.
	batchStart, batchEnd := ref.Offset, int64(1<<63-1)
	if ref.BatchEnd != nil {
		batchStart, batchEnd = ref.BatchStart, *ref.BatchEnd
	}
	for i := int64(0); i < batchEnd && len(session.cache) < c.BatchSize; i++ {
		m, err := r.next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, archiveError(err)
		}
		if i < batchStart || !m.regular || !c.members.MatchString(m.name) {
			_, err = io.Copy(io.Discard, m.body)
			m.close()
			if err != nil {
				return nil, archiveError(err)
			}
			continue
		}
		if m.size < 1 || m.size > maxMemberBytes {
			m.close()
			return nil, quivrplugin.SourceError("invalid_attachment_ref", "referenced member cannot be uploaded")
		}
		if cached+m.size > c.pageBytes() {
			m.close()
			break
		}
		data, err := readMember(m.body, m.size)
		m.close()
		if err != nil {
			return nil, archiveError(err)
		}
		raw, _ := json.Marshal(memberRef{Archive: ref.Archive, ETag: ref.ETag, Offset: i, BatchStart: ref.BatchStart, BatchEnd: ref.BatchEnd})
		session.cache[string(raw)] = data
		cached += m.size
	}
	data, ok := session.cache[req.Attachment.Ref]
	if !ok {
		return nil, quivrplugin.SourceError("invalid_attachment_ref", "member not found")
	}
	session.retain()
	return io.NopCloser(bytes.NewReader(data)), nil
}
