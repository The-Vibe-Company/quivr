package plugin

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"sync"
	"time"
)

// serverSource is the pinned Hugging Face tokenizer helper: it checks the
// tokenizers version and the tokenizer.json digest, loads it once and answers
// one JSON request per line. Parity with the engine is held by parity_test.go.
//
//go:embed tokenizer.py
var serverSource string

var errUnavailable = errors.New("tokenizer unavailable")

const (
	defaultTimeout     = 10 * time.Second
	defaultMaxResponse = 16 << 20
	// stdoutBuffer holds a typical response whole, so it is decoded in place
	// from the reader's buffer without being copied first.
	stdoutBuffer = 1 << 20
)

// requestBuffers recycles the encoded request lines between calls.
var requestBuffers = sync.Pool{New: func() any { return new(bytes.Buffer) }}

// Server keeps one pinned tokenizer process alive and serializes requests to it
// (THE-675): loading the 17 MB tokenizer dominated every search when a process
// was started per call. A failed or timed-out process is replaced on the next call.
// Use a pointer; the zero value with a Config is ready to use.
type Server struct {
	Config TokenizerConfig

	// Overridable by tests.
	source      string
	timeout     time.Duration
	maxResponse int

	once   sync.Once
	slot   chan struct{} // holds the right to use proc
	proc   *serverProcess
	reader *bufio.Reader // reused by every process, under slot
	closed bool
	spawns int
}

type serverProcess struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
	line   []byte // reused for responses larger than the stdout buffer
}

type exchangeResult struct {
	encodings []Encoding
	err       error
}

func (s *Server) init() {
	s.once.Do(func() {
		s.slot = make(chan struct{}, 1)
		if s.source == "" {
			s.source = serverSource
		}
		if s.timeout == 0 {
			s.timeout = defaultTimeout
		}
		if s.maxResponse == 0 {
			s.maxResponse = defaultMaxResponse
		}
	})
}

func (s *Server) Encode(ctx context.Context, input []TokenInput) ([]Encoding, error) {
	b, err := request(input)
	if err != nil {
		return nil, err
	}
	s.init()
	select {
	case s.slot <- struct{}{}:
	case <-ctx.Done():
		releaseRequest(b)
		return nil, errUnavailable
	}
	done := make(chan exchangeResult, 1)
	go func() {
		defer func() { <-s.slot }()
		encodings, err := s.exchange(b.Bytes(), len(input))
		releaseRequest(b)
		done <- exchangeResult{encodings, err}
	}()
	// A cancelled caller returns at once; the exchange completes (or hits the hard
	// timeout) in the background so the warm process survives client disconnects.
	select {
	case r := <-done:
		return r.encodings, r.err
	case <-ctx.Done():
		return nil, errUnavailable
	}
}

// exchange runs while holding the slot; b is one request line, '\n' included.
func (s *Server) exchange(b []byte, items int) ([]Encoding, error) {
	if s.closed {
		return nil, errUnavailable
	}
	if s.proc == nil {
		p, err := s.start()
		if err != nil {
			return nil, errUnavailable
		}
		s.proc = p
	}
	p := s.proc
	line, err := s.roundTrip(p, b)
	// Never include subprocess output in errors: it may contain source content.
	if err != nil {
		s.stop()
		return nil, errUnavailable
	}
	if bytes.Equal(line, []byte("null")) {
		return nil, errUnavailable
	}
	encodings, err := decodeEncodings(line, items)
	if err != nil || len(encodings) != items {
		s.stop()
		return nil, errors.New("invalid tokenizer response")
	}
	return encodings, nil
}

func (s *Server) start() (*serverProcess, error) {
	s.spawns++
	cmd := exec.Command(s.Config.Python, "-c", s.source, s.Config.Model)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	if s.reader == nil {
		s.reader = bufio.NewReaderSize(stdout, stdoutBuffer)
	} else {
		s.reader.Reset(stdout)
	}
	p := &serverProcess{cmd: cmd, stdin: stdin, stdout: s.reader}
	line, err := s.roundTrip(p, nil)
	if err != nil || string(line) != "ready" {
		kill(p)
		return nil, errUnavailable
	}
	return p, nil
}

// roundTrip writes an optional request and reads one response line under the hard timeout.
func (s *Server) roundTrip(p *serverProcess, request []byte) ([]byte, error) {
	timer := time.AfterFunc(s.timeout, func() { _ = p.cmd.Process.Kill() })
	var line []byte
	var err error
	if request != nil {
		_, err = p.stdin.Write(request)
	}
	if err == nil {
		line, err = readLine(p.stdout, s.maxResponse, &p.line)
	}
	if !timer.Stop() {
		return nil, errUnavailable
	}
	return line, err
}

// readLine returns the next line without its '\n'. A line that fits r's buffer
// is returned in place; a longer one is assembled in *scratch, which is kept
// for the next call. Either way the result is only valid until the next read.
func readLine(r *bufio.Reader, limit int, scratch *[]byte) ([]byte, error) {
	chunk, err := r.ReadSlice('\n')
	if err == nil {
		if len(chunk) > limit+1 {
			return nil, errors.New("tokenizer response too large")
		}
		return chunk[:len(chunk)-1], nil
	}
	line := (*scratch)[:0]
	for {
		if len(line)+len(chunk) > limit+1 {
			return nil, errors.New("tokenizer response too large")
		}
		line = append(line, chunk...)
		*scratch = line
		if err == nil {
			return line[:len(line)-1], nil
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return nil, err
		}
		chunk, err = r.ReadSlice('\n')
	}
}

// decodeEncodings decodes a response of items encodings. The helper's compact
// output is parsed in one pass; anything else (spacing, other key order,
// floats, large numbers, malformed JSON) is left to encoding/json, so what is
// accepted and what it decodes to are exactly json.Unmarshal's. The result
// never aliases line.
func decodeEncodings(line []byte, items int) ([]Encoding, error) {
	if encodings, ok := parseCompactEncodings(line, items); ok {
		return encodings, nil
	}
	var encodings []Encoding
	err := json.Unmarshal(line, &encodings)
	return encodings, err
}

// parseCompactEncodings accepts exactly
//
//	[{"tokens":N,"offsets":[[N,N],...]},...]
//
// with N a JSON integer of at most 9 digits (so it fits any int).
func parseCompactEncodings(b []byte, items int) ([]Encoding, bool) {
	p := compactParser{b: b}
	if !p.next('[') {
		return nil, false
	}
	encodings := make([]Encoding, 0, items)
	if p.next(']') {
		return encodings, p.i == len(b)
	}
	for {
		if !p.literal(`{"tokens":`) {
			return nil, false
		}
		tokens, ok := p.integer()
		if !ok || !p.literal(`,"offsets":[`) {
			return nil, false
		}
		// Every pair takes at least 6 bytes ("[0,0],"), which bounds the hint.
		offsets := make([][2]int, 0, min(tokens, (len(b)-p.i)/6))
		if !p.next(']') {
			for {
				if !p.next('[') {
					return nil, false
				}
				start, ok := p.integer()
				if !ok || !p.next(',') {
					return nil, false
				}
				end, ok := p.integer()
				if !ok || !p.next(']') {
					return nil, false
				}
				offsets = append(offsets, [2]int{start, end})
				if p.next(']') {
					break
				}
				if !p.next(',') {
					return nil, false
				}
			}
		}
		if !p.next('}') {
			return nil, false
		}
		encodings = append(encodings, Encoding{Tokens: tokens, Offsets: offsets})
		if p.next(']') {
			return encodings, p.i == len(b)
		}
		if !p.next(',') {
			return nil, false
		}
	}
}

type compactParser struct {
	b []byte
	i int
}

func (p *compactParser) next(c byte) bool {
	if p.i < len(p.b) && p.b[p.i] == c {
		p.i++
		return true
	}
	return false
}

func (p *compactParser) literal(s string) bool {
	if len(p.b)-p.i < len(s) || string(p.b[p.i:p.i+len(s)]) != s {
		return false
	}
	p.i += len(s)
	return true
}

// integer reads a non-negative JSON integer of at most 9 digits.
func (p *compactParser) integer() (int, bool) {
	start, n := p.i, 0
	for p.i < len(p.b) && p.i-start <= 9 && '0' <= p.b[p.i] && p.b[p.i] <= '9' {
		n = n*10 + int(p.b[p.i]-'0')
		p.i++
	}
	digits := p.i - start
	if digits == 0 || digits > 9 || (digits > 1 && p.b[start] == '0') {
		return 0, false
	}
	return n, true
}

func (s *Server) stop() {
	if s.proc != nil {
		kill(s.proc)
		s.proc = nil
	}
}

func kill(p *serverProcess) {
	_ = p.stdin.Close()
	_ = p.cmd.Process.Kill()
	_ = p.cmd.Wait()
}

// Close stops the tokenizer process after any in-flight request; later calls fail.
func (s *Server) Close() {
	s.init()
	s.slot <- struct{}{}
	defer func() { <-s.slot }()
	s.closed = true
	s.stop()
}

// TokenizerConfig names the Python interpreter that has the pinned tokenizers
// package and the pinned tokenizer.json (scripts/prepare_tokenizer.py).
type TokenizerConfig struct {
	Python string `json:"python"`
	Model  string `json:"model"`
}

// request applies the batch limits of the recipe and encodes input as one
// request line (json.Marshal's bytes and '\n') in a pooled buffer; the caller
// hands it back with releaseRequest.
func request(input []TokenInput) (*bytes.Buffer, error) {
	if len(input) > 512 {
		return nil, limit("the Version makes %d tokenizer inputs; the recipe takes at most 512", len(input))
	}
	b := requestBuffers.Get().(*bytes.Buffer)
	b.Reset()
	if err := json.NewEncoder(b).Encode(input); err != nil {
		releaseRequest(b)
		return nil, err
	}
	if n := b.Len() - 1; n > Parameters.MaxSerializedBatchBytes {
		releaseRequest(b)
		return nil, limit("the text sent to the tokenizer is %d bytes; the recipe takes at most %d", n, Parameters.MaxSerializedBatchBytes)
	}
	rawBytes := 0
	for _, item := range input {
		rawBytes += len(item.Text)
	}
	if rawBytes > Parameters.MaxModelBatchBytes {
		releaseRequest(b)
		return nil, limit("the text sent to the tokenizer is %d bytes; the recipe takes at most %d", rawBytes, Parameters.MaxModelBatchBytes)
	}
	return b, nil
}

// releaseRequest recycles a request buffer unless an oversized batch grew it
// past twice the largest request the recipe sends.
func releaseRequest(b *bytes.Buffer) {
	if b.Cap() <= 2*(Parameters.MaxSerializedBatchBytes+1) {
		requestBuffers.Put(b)
	}
}
