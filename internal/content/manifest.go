package content

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
)

// ManifestFor returns the canonical Manifest an accepted Command publishes. An
// inline text or Blob leaf normalizes to the single body Part contract. A
// routed Blob, still a verified reference after acceptance, is described by
// its single source Blob Part: that is the Version identity digest input,
// while publication uses the durable normalizer output instead.
func ManifestFor(c Command) Manifest {
	if c.Content.Kind == "blob" {
		// Companions are submitted input too: they belong to the identity.
		return Manifest{Kind: "manifest", Parts: append([]Part{{Key: "source", Role: "source", Content: c.Content}}, c.Companions...)}
	}
	if c.Manifest != nil {
		m := *c.Manifest
		if m.Kind == "" {
			m.Kind = "manifest"
		}
		return m
	}
	return Manifest{Kind: "manifest", Parts: []Part{{Key: "body", Role: "body", Content: Text{Kind: "text", Text: c.Content.Text}}}}
}

// NormalizedText is the source-faithful concatenation of text Parts used as the
// canonical Version text pointer. It does not replace per-Part coordinates.
func NormalizedText(m Manifest) string {
	return normalizedText(m, nil)
}

func normalizedText(m Manifest, addPart func(Part, int64, int64)) string {
	var b strings.Builder
	b.Grow(normalizedLen(m))
	writeNormalized(&b, m, addPart)
	return b.String()
}

// normalizedBytes is []byte(normalizedText(m, addPart)) built in a single
// exactly sized buffer.
func normalizedBytes(m Manifest, addPart func(Part, int64, int64)) []byte {
	b := bytes.NewBuffer(make([]byte, 0, normalizedLen(m)))
	writeNormalized(b, m, addPart)
	return b.Bytes()
}

// normalizedLen is the byte length of the normalized text of m.
func normalizedLen(m Manifest) int {
	n, written := 0, false
	for _, p := range m.Parts {
		if p.Content.Kind != "text" {
			continue
		}
		if written {
			n++
		}
		n += len(p.Content.Text)
		written = true
	}
	return n
}

func writeNormalized(b interface {
	io.ByteWriter
	io.StringWriter
	Len() int
}, m Manifest, addPart func(Part, int64, int64)) {
	written := false
	for _, p := range m.Parts {
		if p.Content.Kind != "text" {
			continue
		}
		if written {
			_ = b.WriteByte('\n')
		}
		if addPart != nil {
			addPart(p, int64(b.Len()), int64(len(p.Content.Text)))
		}
		_, _ = b.WriteString(p.Content.Text)
		written = true
	}
}

// resolveBlob verifies and reads a same-Organization text Blob's immutable bytes.
func (s Service) resolveBlob(ctx context.Context, org string, ref Text) ([]byte, error) {
	if s.BlobSource == nil || s.Blobs == nil || ref.BlobID == "" || ref.MediaType == "" {
		return nil, ErrUnverifiedBlob
	}
	if !strings.HasPrefix(strings.ToLower(ref.MediaType), "text/") {
		return nil, ErrUnverifiedBlob
	}
	verified, err := s.BlobSource.VerifiedBlob(ctx, org, ref.BlobID)
	if err != nil && !errors.Is(err, ErrUnverifiedBlob) {
		return nil, err
	}
	if err != nil || verified.MediaType != ref.MediaType {
		return nil, ErrUnverifiedBlob
	}
	if verified.Blob.Size < 1 || verified.Blob.Size > maxCanonicalBlobBytes {
		return nil, ErrUnsupported
	}
	data, err := s.Blobs.Read(ctx, verified.Blob)
	if err != nil {
		return nil, err
	}
	// The referenced object must still be the verified bytes; possession of a
	// Blob ID never authorizes altered content.
	if int64(len(data)) != verified.Blob.Size || Hash(data) != verified.Blob.SHA256 {
		return nil, ErrUnverifiedBlob
	}
	if !ValidText(string(data)) {
		return nil, ErrInvalid
	}
	return data, nil
}
