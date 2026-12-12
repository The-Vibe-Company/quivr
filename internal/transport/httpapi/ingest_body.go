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
	reserved int64
}

// grow doubles small buffers. Beyond the cache limit, keep the prefix
// and join fixed-size blocks once at EOF. A slow sender then holds at
// most one partially filled block regardless of the total batch size.
func (b *ingestBody) grow() {
	if b.probe != nil && (len(b.data) >= maxRequestBytes || len(b.blocks) > 0) {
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
	b.data = lease.bodyBuffer(min(2*cap(buf), b.limit+1))[:len(buf)]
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

// window returns the next read destination. Keep the same bounded read
// size for streamed bytes whether they go directly into data or the probe.
func (b *ingestBody) window() []byte {
	n := len(b.data)
	if n == cap(b.data) {
		if b.probe != nil {
			return b.probe[:min(len(b.probe), b.limit+1-b.size)]
		}
		b.grow()
	}
	space := b.data[n:cap(b.data)]
	if b.lease != nil && int64(b.size) >= b.reserved {
		space = space[:min(len(space), ingestChunkReadSize)]
	}
	return space
}

// advance accounts for bytes just read. A full buffer uses the probe,
// so grow only after admission succeeds and copy those bytes into place.
func (b *ingestBody) advance(n int) (int, bool) {
	size := b.size + n
	if b.lease != nil && int64(size) > b.reserved {
		if retry, ok := b.lease.Reserve(int64(size) - b.reserved); !ok {
			return retry, false
		}
		b.reserved = int64(size)
	}
	if len(b.data) == cap(b.data) {
		b.grow()
		b.data = append(b.data, b.probe[:n]...)
	} else {
		b.data = b.data[:len(b.data)+n]
	}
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
	for {
		n, err := r.Body.Read(body.window())
		if err != nil {
			var large *http.MaxBytesError
			if errors.As(err, &large) {
				writeError(w, publicerr.RequestTooLarge, nil)
				return nil, false
			}
		}
		if n > 0 {
			if retry, ok := body.advance(n); !ok {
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
