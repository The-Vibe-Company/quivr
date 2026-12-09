package postgres

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

type normalizationRows struct {
	pgx.Rows
	fields []pgconn.FieldDescription
	values [][][]byte
}

func (r *normalizationRows) Next() bool {
	r.values = r.values[1:]
	return len(r.values) != 0
}
func (r *normalizationRows) FieldDescriptions() []pgconn.FieldDescription { return r.fields }
func (r *normalizationRows) RawValues() [][]byte                          { return r.values[0] }
func (r *normalizationRows) Err() error                                   { return nil }

func TestVersionNormalizationDecodeErrorsStayWithTheirVersion(t *testing.T) {
	t.Parallel()
	fields := make([]pgconn.FieldDescription, 11)
	for i := range fields {
		fields[i].DataTypeOID = pgtype.TextOID
	}
	fields[8].DataTypeOID = pgtype.BoolOID
	row := func(id, retryable string) [][]byte {
		return [][]byte{[]byte(id), []byte("fallback"), []byte("test.normalizer"), []byte("1"), []byte("normalize"),
			[]byte("invocation"), []byte("fallback"), []byte("fallback diagnostic"), []byte(retryable), []byte(""), []byte("")}
	}
	canonicalErr := errors.New("invalid canonical metadata")
	versions := map[string]*batchedVersion{"canonical": {err: canonicalErr}, "normalization": {}, "valid": {}}
	rows := &normalizationRows{fields: fields, values: [][][]byte{nil, row("canonical", "bad"), row("normalization", "bad"), row("valid", "true")}}
	if err := scanVersionNormalizations(rows, pgtype.NewMap(), versions); err != nil {
		t.Fatal(err)
	}
	if versions["canonical"].err != canonicalErr {
		t.Fatalf("canonical error was replaced: %v", versions["canonical"].err)
	}
	if versions["normalization"].err == nil {
		t.Fatal("malformed normalization had no per-Version error")
	}
	valid := versions["valid"]
	if valid.err != nil || valid.sources.normalization == nil || valid.sources.normalization.Failure == nil || !valid.sources.normalization.Failure.Retryable {
		t.Fatalf("valid neighbor lost its normalization diagnostic: %+v", valid)
	}
}
