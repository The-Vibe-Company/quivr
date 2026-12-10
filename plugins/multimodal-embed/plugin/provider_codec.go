package plugin

import (
	"encoding/base64"
	"io"
)

const (
	maxResponseBodyBytes   = 16 << 20
	maxPooledResponseBytes = 2 << 20
	initialResponseBufCap  = 32 << 10
)

// acquireResponseBuf checks out a reusable http.Response.Body read buffer from
// pool (if provided) or allocates one sized to contentLength / hint.
// Buffers are decoded synchronously and returned before send exits; they are
// NEVER handed to http.Request.Body or retained in decoded vectors.
func acquireResponseBuf(pool chan *[]byte, contentLength int64, hint int) *[]byte {
	var bp *[]byte
	if pool != nil {
		select {
		case bp = <-pool:
		default:
		}
	}
	want := hint
	if contentLength > 0 && contentLength <= maxResponseBodyBytes {
		want = int(contentLength) + 1
	}
	if want < initialResponseBufCap {
		want = initialResponseBufCap
	}
	if want > maxResponseBodyBytes+1 {
		want = maxResponseBodyBytes + 1
	}
	if bp == nil {
		b := make([]byte, 0, want)
		return &b
	}
	b := (*bp)[:0]
	if contentLength > 0 && contentLength <= maxResponseBodyBytes && cap(b) < want {
		b = make([]byte, 0, want)
	}
	*bp = b
	return bp
}

func releaseResponseBuf(pool chan *[]byte, bp *[]byte) {
	if pool == nil || bp == nil || cap(*bp) > maxPooledResponseBytes {
		return
	}
	*bp = (*bp)[:0]
	select {
	case pool <- bp:
	default:
	}
}

func expectedResponseBytes(c configuration, count int) int {
	if count <= 0 || c.Dimensions <= 0 {
		return initialResponseBufCap
	}
	perVec := c.Dimensions*13 + 48
	if c.EncodingFormat == "base64" {
		perVec = base64.StdEncoding.EncodedLen(4*c.Dimensions) + 48
	}
	return min(max(count*perVec+256, initialResponseBufCap), maxPooledResponseBytes)
}

// readResponseBody reads up to limit bytes from r into *bp, matching
// io.ReadAll(io.LimitReader(r, int64(limit))) semantics without repeated fresh
// buffer allocations.
func readResponseBody(r io.Reader, bp *[]byte, limit int) ([]byte, error) {
	b := (*bp)[:0]
	if cap(b) == 0 {
		b = make([]byte, 0, min(initialResponseBufCap, limit))
	}
	for len(b) < limit {
		if len(b) == cap(b) {
			nextCap := cap(b) * 2
			if nextCap < initialResponseBufCap {
				nextCap = initialResponseBufCap
			}
			if nextCap > limit {
				nextCap = limit
			}
			grown := make([]byte, len(b), nextCap)
			copy(grown, b)
			b = grown
		}
		end := min(cap(b), limit)
		n, err := r.Read(b[len(b):end])
		b = b[:len(b)+n]
		if err != nil {
			*bp = b
			if err == io.EOF {
				return b, nil
			}
			return b, err
		}
	}
	*bp = b
	return b, nil
}
