package httpapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/publicerr"
	transport "github.com/The-Vibe-Company/quivr/internal/transport/generated"
)

func (a *API) GetVersionPartContent(ctx context.Context, in transport.GetVersionPartContentRequestObject) (transport.GetVersionPartContentResponseObject, error) {
	return transport.GetVersionPartContentResponseFunc(func(w http.ResponseWriter) {
		a.handlePartContent(w, in.HTTPRequest, requestScope(ctx), in.RecordId, in.VersionId, in.PartKey)
	}), nil
}

// inlineMediaTypes identifies passive media that browsers may render in place.
var inlineMediaTypes = map[string]bool{
	"image/jpeg": true, "image/png": true, "image/webp": true, "image/gif": true,
	"audio/mpeg": true, "audio/wav": true, "audio/x-wav": true, "audio/mp4": true,
	"audio/ogg": true, "audio/flac": true, "audio/webm": true,
}

// Keep the last bytes of a range until the whole Blob passes verification.
const partRangeTailBytes = 64 << 10

var partContentBuffers = sync.Pool{New: func() any { return new([partRangeTailBytes]byte) }}

// handlePartContent serves the verified bytes of a Blob Part or derivative.
// Authorization and every content fence run before storage is read; the
// bytes are ACL-protected, so no shared cache may keep them.
func (a *API) handlePartContent(w http.ResponseWriter, r *http.Request, scope corpus.Scope, recordID, versionID, partKey string) {
	variant := r.URL.Query().Get("variant")
	object, err := a.Content.PartContent(r.Context(), scope, recordID, versionID, partKey, variant)
	if err != nil {
		writeError(w, err, publicerr.ContentUnavailable)
		return
	}
	etag := `"` + object.Blob.SHA256 + `"`
	if etagMatches(r.Header.Values("If-None-Match"), etag) {
		protectContent(w.Header(), etag)
		w.Header().Set("Accept-Ranges", "bytes")
		w.WriteHeader(http.StatusNotModified)
		return
	}
	size := object.Blob.Size
	start, length, partial, valid := partByteRange(r, etag, size)
	if !valid {
		protectContent(w.Header(), etag)
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	var body io.ReadCloser
	var bounded bool
	if partial {
		body, bounded, err = a.Content.OpenPartContentRange(r.Context(), object, start, length)
	} else {
		body, err = a.Content.OpenPartContent(r.Context(), object)
	}
	if err != nil {
		writeError(w, err, publicerr.ContentUnavailable)
		return
	}
	defer body.Close()
	buffer := partContentBuffers.Get().(*[partRangeTailBytes]byte)
	defer func() {
		clear(buffer[:])
		partContentBuffers.Put(buffer)
	}()
	var buffered []byte
	if partial && !bounded {
		if _, err = io.CopyN(io.Discard, body, start); err == nil && length <= partRangeTailBytes {
			// Small ranges can be verified before writing any response bytes.
			buffered = buffer[:length]
			err = verifyRangeTail(body, buffered)
		}
		if err != nil {
			slog.WarnContext(r.Context(), "part content range unavailable", "record_id", recordID, "version_id", versionID, "error", err)
			writeError(w, err, publicerr.ContentUnavailable)
			return
		}
	}
	h := w.Header()
	protectContent(h, etag)
	disposition := "attachment"
	if inlineMediaTypes[strings.ToLower(object.MediaType)] {
		disposition = "inline"
	}
	h.Set("Content-Disposition", disposition)
	h.Set("Content-Type", object.MediaType)
	h.Set("Accept-Ranges", "bytes")
	h.Set("Content-Length", strconv.FormatInt(length, 10))
	status := http.StatusOK
	if partial {
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, start+length-1, size))
		status = http.StatusPartialContent
	}
	w.WriteHeader(status)
	switch {
	case !partial:
		_, err = io.CopyBuffer(w, body, buffer[:])
	case bounded:
		err = copyPartContentN(w, body, length, buffer[:])
	case buffered != nil:
		_, err = w.Write(buffered)
	default:
		// As for a full response, an unverified stream ends before its
		// declared length. Buffer only the tail, including when seeking
		// to the start of a large object.
		if err = copyPartContentN(w, body, length-partRangeTailBytes, buffer[:]); err == nil {
			if err = verifyRangeTail(body, buffer[:]); err == nil {
				_, err = w.Write(buffer[:])
			}
		}
	}
	if err != nil {
		slog.WarnContext(r.Context(), "part content stream ended early", "record_id", recordID, "version_id", versionID, "variant", variant, "error", err)
	}
}

// partByteRange accepts one closed, open-ended or suffix byte range. Unknown
// units and multiple ranges are ignored. If-Range only accepts this strong ETag.
func partByteRange(r *http.Request, etag string, size int64) (start, length int64, partial, valid bool) {
	ifRange := r.Header.Values("If-Range")
	field := strings.TrimSpace(strings.Join(r.Header.Values("Range"), ","))
	if field == "" || r.Method != http.MethodGet || len(ifRange) > 0 &&
		(len(ifRange) != 1 || strings.TrimSpace(ifRange[0]) != etag) {
		return 0, size, false, true
	}
	unit, value, found := strings.Cut(field, "=")
	if !found || !strings.EqualFold(unit, "bytes") || strings.Contains(value, ",") {
		return 0, size, false, true
	}
	first, last, found := strings.Cut(value, "-")
	if !found || size <= 0 {
		return 0, 0, false, false
	}
	if first == "" {
		n, ok := byteRangeNumber(last)
		if !ok || n == 0 {
			return 0, 0, false, false
		}
		length := int64(min(n, uint64(size)))
		return size - length, length, true, true
	}
	low, ok := byteRangeNumber(first)
	if !ok || low >= uint64(size) {
		return 0, 0, false, false
	}
	high := uint64(size - 1)
	if last != "" {
		n, ok := byteRangeNumber(last)
		if !ok || n < low {
			return 0, 0, false, false
		}
		high = min(n, high)
	}
	return int64(low), int64(high - low + 1), true, true
}

func byteRangeNumber(s string) (uint64, bool) {
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseUint(s, 10, 64)
	// ParseUint saturates on overflow, which is above any stored byte size.
	return n, err == nil || errors.Is(err, strconv.ErrRange)
}

func copyPartContentN(w io.Writer, body io.Reader, length int64, buffer []byte) error {
	n, err := io.CopyBuffer(w, io.LimitReader(body, length), buffer)
	if n == length {
		return nil
	}
	if err == nil {
		return io.EOF
	}
	return err
}

func verifyRangeTail(body io.Reader, tail []byte) error {
	if _, err := io.ReadFull(body, tail); err != nil {
		return err
	}
	// A partial range can end before the verified reader checks the digest.
	_, err := io.Copy(io.Discard, body)
	return err
}

// protectContent sets the headers of every content answer: the strong ETag,
// and no shared caching, sniffing or active content for ACL-protected bytes.
func protectContent(h http.Header, etag string) {
	h.Set("ETag", etag)
	h.Set("Cache-Control", "private, no-store")
	h.Set("Vary", "Authorization")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
}

// etagMatches reports whether any If-None-Match field line, each a
// comma-separated list, names etag (or *). Weak comparison applies, as for GET.
func etagMatches(lines []string, etag string) bool {
	for _, line := range lines {
		for _, candidate := range strings.Split(line, ",") {
			candidate = strings.TrimPrefix(strings.TrimSpace(candidate), "W/")
			if candidate == "*" || candidate == etag {
				return true
			}
		}
	}
	return false
}
