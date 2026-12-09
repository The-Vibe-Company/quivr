package plugin

import (
	"errors"
	"strings"
	"testing"
)

func TestReadBodyHonoursLengthHintAndLimit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		body    string
		max     int64
		length  int64
		want    string
		wantErr error
	}{
		{"exact hint", "hello", 10, 5, "hello", nil},
		{"short body", "hi", 10, 5, "hi", nil},
		{"hint smaller than body", "hello world", 20, 5, "hello world", nil},
		{"at limit with hint", "hello", 5, 5, "hello", nil},
		{"over limit with hint", "hello world", 5, 5, "", errObjectTooLarge},
		{"over limit without hint", "hello world", 5, 0, "", errObjectTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := readBody(strings.NewReader(tc.body), tc.max, tc.length)
			if !errors.Is(err, tc.wantErr) || string(data) != tc.want {
				t.Fatalf("readBody = %q, %v; want %q, %v", data, err, tc.want, tc.wantErr)
			}
		})
	}
}
