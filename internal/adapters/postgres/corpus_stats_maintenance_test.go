package postgres

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"syscall"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// Bootstrap failures can contain driver connection details or server payloads.
// The error logged by maintenance keeps only diagnostics safe to share.
func TestCorpusStatsBootstrapErrorRedaction(t *testing.T) {
	t.Parallel()
	const privateDetail = "fixture-private-database-payload"
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"server", &pgconn.PgError{Code: "42501", Message: privateDetail, Detail: privateDetail}, "SQLSTATE 42501"},
		{"deadline", context.DeadlineExceeded, "deadline exceeded"},
		{"system", syscall.ECONNREFUSED, syscall.ECONNREFUSED.Error()},
		{"closed", io.ErrUnexpectedEOF, "connection closed"},
		{"other", errors.New(privateDetail), "bootstrap failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := safeBootstrapError(fmt.Errorf("%s: %w", privateDetail, tc.err)).Error()
			if strings.Contains(got, privateDetail) || !strings.Contains(got, tc.want) {
				t.Fatalf("bootstrap diagnostic should retain %q and omit driver details, got %q", tc.want, got)
			}
		})
	}
}
