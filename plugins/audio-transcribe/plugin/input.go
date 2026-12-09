package plugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

type audioFormat struct {
	mediaType string
	extension string
}

var spoolBuffers = sync.Pool{New: func() any { return new([32 << 10]byte) }}

func sniff(header []byte) audioFormat {
	switch {
	case len(header) >= 12 && string(header[:4]) == "RIFF" && string(header[8:12]) == "WAVE":
		return audioFormat{"audio/wav", ".wav"}
	case len(header) >= 16 && string(header[4:8]) == "ftyp" && binary.BigEndian.Uint32(header[:4]) >= 16:
		return audioFormat{"audio/mp4", ".m4a"}
	case len(header) >= 27 && string(header[:5]) == "OggS\x00":
		return audioFormat{"audio/ogg", ".ogg"}
	case len(header) >= 8 && string(header[:4]) == "fLaC":
		return audioFormat{"audio/flac", ".flac"}
	case bytes.HasPrefix(header, []byte("\x1a\x45\xdf\xa3")) && bytes.Contains(header, []byte("\x42\x82\x84webm")):
		return audioFormat{"audio/webm", ".webm"}
	case len(header) >= 10 && string(header[:3]) == "ID3" && header[3] >= 2 && header[3] <= 4 &&
		(header[6]|header[7]|header[8]|header[9])&0x80 == 0:
		return audioFormat{"audio/mpeg", ".mp3"}
	case len(header) >= 4 && header[0] == 0xff && header[1]&0xe0 == 0xe0 &&
		header[1]&0x18 != 0x08 && header[1]&0x06 == 0x02 && header[2]&0xf0 != 0xf0 && header[2]&0x0c != 0x0c:
		return audioFormat{"audio/mpeg", ".mp3"}
	default:
		return audioFormat{}
	}
}

func openInput(ctx context.Context, input quivrplugin.NormalizerInput) (io.ReadCloser, error) {
	switch input.Reference.Kind {
	case "file":
		u, err := url.Parse(input.Reference.URL)
		if err != nil || u.Scheme != "file" || (u.Host != "" && u.Host != "localhost") || !filepath.IsAbs(u.Path) {
			return nil, quivrplugin.TerminalError("invalid_input", "invalid file reference")
		}
		f, err := os.Open(filepath.FromSlash(u.Path))
		if err != nil {
			return nil, quivrplugin.RetryableError("input_unavailable", "cannot open audio input")
		}
		return f, nil
	case "signed_url":
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, input.Reference.URL, nil)
		if err != nil {
			return nil, quivrplugin.TerminalError("invalid_input", "invalid signed URL reference")
		}
		quivrplugin.InjectTrace(ctx, req.Header)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, quivrplugin.RetryableError("input_unavailable", "cannot fetch audio input")
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return resp.Body, nil
		}
		resp.Body.Close()
		if resp.StatusCode >= 500 || resp.StatusCode == 401 || resp.StatusCode == 403 ||
			resp.StatusCode == 408 || resp.StatusCode == 425 || resp.StatusCode == 429 {
			return nil, quivrplugin.RetryableError("input_unavailable", "input service unavailable")
		}
		return nil, quivrplugin.TerminalError("input_unavailable", "input service refused the read")
	default:
		return nil, quivrplugin.TerminalError("invalid_input", "unsupported input reference")
	}
}

// spoolInput verifies the complete source before sending any bytes to ASR.
// Keeping one private temporary file lets retries replay a bounded upload.
func spoolInput(ctx context.Context, f *os.File, input quivrplugin.NormalizerInput, maxBytes int64) (audioFormat, error) {
	if input.SizeBytes > maxBytes {
		return audioFormat{}, tooLarge()
	}
	if input.SizeBytes <= 0 {
		return audioFormat{}, quivrplugin.TerminalError("invalid_audio", "the audio input is empty")
	}
	reader, err := openInput(ctx, input)
	if err != nil {
		return audioFormat{}, err
	}
	defer reader.Close()
	digest := sha256.New()
	buf := spoolBuffers.Get().(*[32 << 10]byte)
	n, err := io.CopyBuffer(io.MultiWriter(f, digest), io.LimitReader(reader, maxBytes+1), buf[:])
	spoolBuffers.Put(buf)
	if err != nil {
		return audioFormat{}, quivrplugin.RetryableError("input_unavailable", "cannot spool audio input")
	}
	if n > maxBytes {
		return audioFormat{}, tooLarge()
	}
	if n != input.SizeBytes || hex.EncodeToString(digest.Sum(nil)) != input.SHA256 {
		return audioFormat{}, quivrplugin.TerminalError("input_integrity", "audio size or SHA-256 differs")
	}
	var header [512]byte
	read, err := f.ReadAt(header[:], 0)
	if err != nil && err != io.EOF {
		return audioFormat{}, quivrplugin.RetryableError("input_unavailable", "cannot read audio header")
	}
	format := sniff(header[:read])
	declared := input.MediaType
	if declared == "audio/x-wav" {
		declared = "audio/wav"
	}
	if format.mediaType == "" || format.mediaType != declared {
		return audioFormat{}, quivrplugin.TerminalError("invalid_audio", "audio signature does not match the declared media type")
	}
	return format, nil
}

func tooLarge() error {
	return quivrplugin.TerminalError("audio_too_large", "audio exceeds max_input_bytes")
}
