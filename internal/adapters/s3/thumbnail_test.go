package s3

import (
	"errors"
	"io"
	"math"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
)

// HTTP framing can hide bytes beyond Content-Length. Exercise the body
// boundary directly so a reader that ignores its declared length is covered.
func TestReadThumbnailBodyChecksLength(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		size *int64
		max  int64
		err  error
	}{
		{name: "exact at limit", body: "abc", size: aws.Int64(3), max: 3},
		{name: "empty", size: aws.Int64(0), max: 3},
		{name: "declared oversize", body: "abc", size: aws.Int64(3), max: 2, err: errOversized},
		{name: "extra byte below limit", body: "abc", size: aws.Int64(2), max: 3, err: errOversized},
		{name: "short body", body: "abc", size: aws.Int64(4), max: 4, err: io.ErrUnexpectedEOF},
		{name: "unknown at limit", body: "abc", max: 3},
		{name: "unknown oversize", body: "abc", size: aws.Int64(-1), max: 2, err: errOversized},
		{name: "largest limit", body: "abc", max: math.MaxInt64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := readThumbnailBody(strings.NewReader(tc.body), tc.size, tc.max)
			if !errors.Is(err, tc.err) {
				t.Fatalf("read error = %v, want %v", err, tc.err)
			}
			if tc.err != nil {
				if got != nil {
					t.Fatalf("failed read returned %q", got)
				}
			} else if string(got) != tc.body {
				t.Fatalf("read returned %q, want %q", got, tc.body)
			}
		})
	}
}
