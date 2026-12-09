package plugin

import (
	"context"
	"io"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

type preparedArchive struct {
	reader *archiveReader
	member *bufferedMember
	offset int64
	err    error
}

type archivePreparation struct {
	cancel context.CancelFunc
	ready  chan struct{}
	result chan preparedArchive
	cold   bool
}

func (s *archiveSession) preparing() bool {
	if s.prepare == nil {
		return false
	}
	select {
	case <-s.prepare.ready:
		return false
	default:
		return true
	}
}

func (s *archiveSession) preparePage(ctx context.Context, store *storage, obj object, cold bool) {
	owner, cancel := context.WithCancel(context.WithoutCancel(ctx))
	job := &archivePreparation{cancel: cancel, ready: make(chan struct{}), result: make(chan preparedArchive), cold: cold}
	s.prepare = job
	s.retain()
	reader, offset := s.reader, s.cursor.MemberOffset
	s.reader = nil
	go job.run(owner, store, obj, reader, offset)
}

func (job *archivePreparation) run(owner context.Context, store *storage, obj object, r *archiveReader, offset int64) {
	work, cancel := context.WithTimeout(owner, streamIdleTTL)
	result := preparedArchive{offset: offset}
	defer func() {
		cancel()
		// The job owns the decoder until the session receives it. Reset,
		// eviction and shutdown can cancel an unclaimed result.
		close(job.ready)
		select {
		case job.result <- result:
			if result.reader != nil {
				return
			}
		case <-owner.Done():
		}
		if r != nil {
			_ = r.close()
		}
	}()
	if job.cold {
		r, result.err = openArchive(work, store, obj)
		if result.err != nil {
			return
		}
	}
	stop := context.AfterFunc(work, r.cancel)
	if job.cold {
		result.err = seekArchive(work, r, offset)
		if result.err != nil {
			stop()
			result.err = archiveError(result.err)
			return
		}
	}
	result.member, result.offset, result.err = r.nextMatching(work, store.cfg, offset)
	if !stop() {
		result.err = work.Err()
	}
	if result.err == nil || result.err == io.EOF {
		result.reader = r
	}
}

func (job *archivePreparation) await(ctx context.Context) (preparedArchive, error) {
	// Give cheap preparations a chance to finish in this call. Reserve at
	// least half the remaining budget to return the typed warming response.
	wait := 100 * time.Millisecond
	if deadline, ok := ctx.Deadline(); ok {
		wait = min(wait, time.Until(deadline)/2)
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case result := <-job.result:
		return result, nil
	case <-ctx.Done():
		return preparedArchive{}, archiveError(ctx.Err())
	case <-timer.C:
		return preparedArchive{}, quivrplugin.TransientError("archive_warming", "the archive stream is preparing its next member").WithRetryAfter(time.Second)
	}
}

type cancellableArchiveRead struct {
	ctx context.Context
	r   io.Reader
}

func (r cancellableArchiveRead) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func seekArchive(ctx context.Context, r *archiveReader, offset int64) error {
	for i := int64(0); i < offset; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		m, err := r.next()
		if err != nil {
			return err
		}
		_, err = io.Copy(io.Discard, cancellableArchiveRead{ctx, m.body})
		_ = m.close()
		if err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (r *archiveReader) nextMatching(ctx context.Context, c archiveConfig, offset int64) (*bufferedMember, int64, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, offset, err
		}
		m, err := r.next()
		if err != nil {
			return nil, offset, err
		}
		if !m.regular || !c.members.MatchString(m.name) {
			_, err := io.Copy(io.Discard, cancellableArchiveRead{ctx, m.body})
			_ = m.close()
			if err != nil {
				return nil, offset, err
			}
			offset++
			continue
		}
		if m.size == 0 {
			_ = m.close()
			return nil, offset, quivrplugin.SourceError("empty_member", "matched member is empty; exclude it with member_pattern")
		}
		if m.size < 0 || m.size > maxMemberBytes {
			_ = m.close()
			return nil, offset, quivrplugin.SourceError("member_too_large", "matched members must contain 1 to 25 MiB")
		}
		data, err := readMember(m.body, m.size)
		_ = m.close()
		if err != nil {
			return nil, offset, err
		}
		return &bufferedMember{member: m, offset: offset, data: data}, offset, nil
	}
}

// eofReader records whether the member body itself ended, so a short member
// is classified as a size mismatch while decoder errors keep their meaning.
type eofReader struct {
	r   io.Reader
	eof bool
}

func (r *eofReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if err == io.EOF {
		r.eof = true
	}
	return n, err
}

// readMember allocates exactly the declared size once, instead of letting
// io.ReadAll grow and copy its buffer, then probes one byte past the end.
// The probe also drives archive/zip's CRC check, which runs only at EOF.
func readMember(body io.Reader, size int64) ([]byte, error) {
	if size < 0 || size > maxMemberBytes {
		return nil, quivrplugin.SourceError("member_too_large", "matched members must contain 1 to 25 MiB")
	}
	mismatch := quivrplugin.SourceError("member_size_mismatch", "member bytes do not match the archive header")
	r := &eofReader{r: body}
	data := make([]byte, size)
	if _, err := io.ReadFull(r, data); err != nil {
		if r.eof {
			return nil, mismatch
		}
		return nil, err
	}
	var probe [1]byte
	n, err := io.ReadFull(r, probe[:])
	if n > 0 {
		return nil, mismatch
	}
	if err != io.EOF {
		return nil, err
	}
	return data, nil
}
