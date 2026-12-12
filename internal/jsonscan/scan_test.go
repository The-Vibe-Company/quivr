package jsonscan

import (
	"bytes"
	"testing"
)

func TestPlainPrefix(t *testing.T) {
	// A full word, then a short tail. '#' and ']' can inherit a borrow
	// from a preceding quote or backslash when looking for zero bytes.
	b := []byte("#]é #]é #]é #]é #]é")
	if got := PlainPrefix(b); got != len(b) {
		t.Fatalf("plain text stopped at %d of %d", got, len(b))
	}
	stops := []byte{'"', '\\', 0x00, 0x10, 0x1f}
	for i := range b {
		for _, stop := range stops {
			in := bytes.Clone(b)
			in[i] = stop
			if got := PlainPrefix(in); got != i {
				t.Fatalf("first special byte in %q at %d, want %d", in, got, i)
			}
		}
	}
}

func TestValidNumber(t *testing.T) {
	for _, s := range []string{"0", "-0", "1.5", "1e9", "1E-9", "-12.5e+3"} {
		if !ValidNumber([]byte(s)) {
			t.Fatalf("%q should be a JSON number", s)
		}
	}
	for _, s := range []string{"", "-", "01", "1.", ".5", "1e", "1e+", "+1", "1 ", "NaN", "0x1"} {
		if ValidNumber([]byte(s)) {
			t.Fatalf("%q should not be a JSON number", s)
		}
	}
}
