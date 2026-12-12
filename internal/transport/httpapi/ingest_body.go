package httpapi

import (
	"errors"
	"io"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/internal/publicerr"
)

const (
	ingestChunkReadSize = 32 << 10
	ingestBlockSize     = 128 << 10
)

// acquireIngestPayload validates Content-Type, enforces Content-Length bounds,
// acquires generic ingest admission BEFORE reading the body, and reads one
// bounded UTF-8 payload. On success the caller MUST defer lease.Release().
func (a *API) acquireIngestPayload(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, *IngestLease, bool) {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		writeError(w, publicerr.UnsupportedMediaType, nil)
		return nil, nil, false
	}
	if r.ContentLength > limit {
		writeError(w, publicerr.RequestTooLarge, nil)
		return nil, nil, false
	}
	var estimated int64
	if r.ContentLength > 0 {
		estimated = r.ContentLength
	}
	var lease *IngestLease
	if a.ingestAdmission != nil {
		var retryAfter int
		var admitted bool
		lease, retryAfter, admitted = a.ingestAdmission.Acquire(r.Context(), estimated)
		if !admitted {
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			writeError(w, publicerr.RateLimited, nil)
			return nil, nil, false
		}
	}
	transferred := false
	defer func() {
		if !transferred {
			lease.Release()
		}
	}()
	payload, ok := readBoundedIngestBody(w, r, limit, estimated, lease)
	if !ok {
		return nil, nil, false
	}
	transferred = true
	return payload, lease, true
}

// bodyBuffer is used only while reading the request, before the lease is
// handed to the handler. Keep an exact read bound even when reusing a larger
// allocation. Small inputs and multi-megabyte batches bypass the cache.
func (lease *IngestLease) bodyBuffer(size int) []byte {
	if lease == nil {
		return make([]byte, 0, size)
	}
	l := lease.limiter
	// Together the idle buffers retain at most 1/8 of the byte budget.
	if size < ingestChunkReadSize || size > maxRequestBytes+1 || int64(size) > l.maxBytes/(8*idleBodySlots) {
		lease.body = nil
		return make([]byte, 0, size)
	}
	l.mu.Lock()
	for i, buf := range l.idleBodies {
		// The lease accounts for the payload, not the underlying array.
		// Keep excess capacity under 1/16 even across many active leases.
		if cap(buf) >= size && cap(buf)-size <= size/16 {
			lease.body = buf
			l.idleBodies = slices.Delete(l.idleBodies, i, i+1)
			l.mu.Unlock()
			return buf[:0:size]
		}
	}
	l.mu.Unlock()
	lease.body = make([]byte, 0, size)
	return lease.body
}

// ingestBody owns the request until admission finishes. A known length
// needs just one allocation. A stream reuses its first full 32 KiB buffer
// as a private probe so waiting for another read doesn't double the body.
type ingestBody struct {
	data     []byte   // Current write buffer.
	blocks   [][]byte // Full buffers preceding data for large streams.
	size     int      // Bytes read across all buffers.
	probe    []byte
	lease    *IngestLease
	limit    int
	readEnd  int // Next boundary for reading, independent of the storage blocks.
	reserved int64
}

// grow doubles small buffers. Beyond the cache limit, keep the prefix
// and join fixed-size blocks once at EOF. A slow sender then holds at
// most one partially filled block regardless of the total batch size.
func (b *ingestBody) grow() {
	if b.probe != nil && b.size >= maxRequestBytes {
		b.blocks = append(b.blocks, b.data)
		b.data = make([]byte, 0, min(ingestBlockSize, b.limit+1-b.size))
		return
	}
	lease := b.lease
	buf := b.data
	var old []byte
	if lease != nil {
		old = lease.body
	}
	b.data = lease.bodyBuffer(b.readEnd)[:len(buf)]
	copy(b.data, buf)
	// A buffer used for future reads must stay out of the idle cache.
	if lease != nil && len(buf) == ingestChunkReadSize {
		b.probe = buf
		return
	}

	lease.retireGrowthBuffer(old)
}

// Keep the largest doubling steps (128 KiB to 1 MiB) when a slot is
// free. Evict them first to preserve buffers for known lengths.
func (lease *IngestLease) retireGrowthBuffer(buf []byte) {
	const minGrowthBuffer = maxRequestBytes >> (idleBodySlots - 1)
	if cap(buf) < minGrowthBuffer {
		return
	}
	clear(buf[:cap(buf)])
	l := lease.limiter
	l.mu.Lock()
	if len(l.idleBodies) < idleBodySlots {
		l.idleBodies = slices.Insert(l.idleBodies, 0, buf)
	}
	l.mu.Unlock()
}

// window preserves the read boundaries of a contiguous doubling buffer.
// A read that crosses both the HTTP limit and the admission budget must
// still see MaxBytesError (413) before Reserve can refuse it (429).
func (b *ingestBody) window() []byte {
	if b.size == b.readEnd {
		b.readEnd = min(2*b.readEnd, b.limit+1)
	}
	n := b.readEnd - b.size
	if b.lease != nil && int64(b.size) >= b.reserved {
		n = min(n, ingestChunkReadSize)
	}
	if n > cap(b.data)-len(b.data) {
		if b.probe != nil {
			return b.probe[:n]
		}
		b.grow()
	}
	return b.data[len(b.data) : len(b.data)+n]
}

// advance admits a single read before splitting it across storage blocks.
// Most reads already occupy the destination and need no copy.
func (b *ingestBody) advance(chunk []byte) (int, bool) {
	size := b.size + len(chunk)
	if b.lease != nil && int64(size) > b.reserved {
		if retry, ok := b.lease.Reserve(int64(size) - b.reserved); !ok {
			return retry, false
		}
		b.reserved = int64(size)
	}
	if room := cap(b.data) - len(b.data); len(chunk) > room {
		b.data = append(b.data, chunk[:room]...)
		b.size += room
		chunk = chunk[room:]
		b.grow()
	}
	b.data = append(b.data, chunk...)
	b.size = size
	return 0, true
}

func (b *ingestBody) finish() []byte {
	if len(b.blocks) == 0 {
		return b.data
	}
	all := make([]byte, 0, b.size)
	for _, block := range b.blocks {
		all = append(all, block...)
	}
	all = append(all, b.data...)
	// The first block belongs to the lease. Once copied, release it
	// without waiting for the handler to process the entire batch.
	b.lease.retireGrowthBuffer(b.lease.body)
	b.lease.body = nil
	return all
}

func readBoundedIngestBody(w http.ResponseWriter, r *http.Request, limit, reserved int64, lease *IngestLease) ([]byte, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	body := ingestBody{limit: int(limit), reserved: reserved, lease: lease}
	if r.ContentLength > 0 && r.ContentLength <= limit {
		// Leave one byte to observe EOF or the MaxBytesReader error.
		body.data = lease.bodyBuffer(int(r.ContentLength) + 1)
	} else {
		body.data = make([]byte, 0, max(512, min(limit, 4096)))
	}
	body.readEnd = cap(body.data)
	for {
		window := body.window()
		n, err := r.Body.Read(window)
		if err != nil {
			var large *http.MaxBytesError
			if errors.As(err, &large) {
				writeError(w, publicerr.RequestTooLarge, nil)
				return nil, false
			}
		}
		if n > 0 {
			if retry, ok := body.advance(window[:n]); !ok {
				w.Header().Set("Retry-After", strconv.Itoa(retry))
				writeError(w, publicerr.RateLimited, nil)
				return nil, false
			}
		}

		if err == nil {
			continue
		}
		if errors.Is(err, io.EOF) {
			break
		}
		deadline, hasDeadline := r.Context().Deadline()
		if r.Method == "POST" && r.URL.Path == "/v0/records/batch" &&
			(r.Context().Err() != nil || hasDeadline && !time.Now().Before(deadline)) {
			// The connection's read deadline may fire before the context timer.
			writeError(w, publicerr.ContentUnavailable, nil)
		} else {
			writeDecodeError(w, r, publicerr.MalformedJson)
		}
		return nil, false
	}
	if lease != nil && int64(body.size) < body.reserved {
		lease.ReleaseBytes(body.reserved - int64(body.size))
	}
	data := body.finish()
	if !utf8.Valid(data) {
		writeDecodeError(w, r, publicerr.MalformedJson)
		return nil, false
	}
	return data, true
}
