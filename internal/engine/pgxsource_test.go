package engine

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

func TestParseDetailColumns(t *testing.T) {
	cases := []struct {
		detail string
		want   []string
	}{
		{`Key (template_id, field_name)=(abc, name)=Already exists.`, []string{"template_id", "field_name"}},
		{`Key (email)=(a@b)= already exists.`, []string{"email"}},
		{`Some other Postgres detail without the Key prefix.`, nil},
		{``, nil},
	}
	for _, c := range cases {
		got := parseDetailColumns(c.detail)
		if len(got) != len(c.want) {
			t.Errorf("parseDetailColumns(%q) = %v, want %v", c.detail, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("parseDetailColumns(%q)[%d] = %q, want %q", c.detail, i, got[i], c.want[i])
			}
		}
	}
}

func TestClassifyPgError_UniqueViolation(t *testing.T) {
	pg := &pgconn.PgError{
		Code:           "23505",
		Detail:         "Key (template_id, field_name)=(t1, status) already exists.",
		ConstraintName: "templatefields_template_id_field_name_key",
	}
	err := classifyPgError("TemplateFields", pg)
	var uv *UniqueViolation
	if !errors.As(err, &uv) {
		t.Fatalf("err = %v, want *UniqueViolation", err)
	}
	if uv.Table != "TemplateFields" {
		t.Errorf("Table = %q", uv.Table)
	}
	if len(uv.Columns) != 2 || uv.Columns[0] != "template_id" || uv.Columns[1] != "field_name" {
		t.Errorf("Columns = %v", uv.Columns)
	}
	if uv.Constraint != "templatefields_template_id_field_name_key" {
		t.Errorf("Constraint = %q", uv.Constraint)
	}
}

func TestClassifyPgError_NonUniqueErrorPasses(t *testing.T) {
	pg := &pgconn.PgError{Code: "42P01", Message: "relation does not exist"}
	got := classifyPgError("T", pg)
	if got != pg {
		t.Errorf("non-unique pg error should pass through, got %v", got)
	}
	nonPg := errors.New("some other error")
	if got := classifyPgError("T", nonPg); got != nonPg {
		t.Errorf("non-pg error should pass through, got %v", got)
	}
}

// A Postgres numeric (DSL decimal) must reach row maps as float64. pgx
// returns pgtype.Numeric, which the GraphQL Float serializer silently
// resolves to null — every decimal column read null on the wire.
func TestNormalizeValue_NumericToFloat(t *testing.T) {
	numeric := func(s string) pgtype.Numeric {
		var n pgtype.Numeric
		if err := n.Scan(s); err != nil {
			t.Fatalf("scan %q: %v", s, err)
		}
		return n
	}
	for _, tc := range []struct {
		name string
		in   any
		want any
	}{
		{"int", 5, 5},
		{"float", 2.5, 2.5},
		{"string", "x", "x"},
		{"nil", nil, nil},
		{"numeric", numeric("182"), 182.0},
		{"numeric fraction", numeric("0.5"), 0.5},
		{"numeric zero", numeric("0"), 0.0},
		{"numeric invalid", pgtype.Numeric{}, nil},
		{"numeric pointer", &[]pgtype.Numeric{numeric("3")}[0], 3.0},
		{"nil pointer", (*pgtype.Numeric)(nil), nil},
	} {
		if got := normalizeValue(tc.in); got != tc.want {
			t.Errorf("%s: normalizeValue = %#v, want %#v", tc.name, got, tc.want)
		}
	}
}

// TestNormalizeValue_UUIDAndPassthrough pins the Plan 370 contract: uuid
// columns come back from PgxSource as lower-case canonical text, never
// [16]byte. [16]byte (pgx's uuid wire form) and uuid.UUID both become
// the canonical string; every other scalar passes through unchanged.
func TestNormalizeValue_UUIDAndPassthrough(t *testing.T) {
	id := uuid.MustParse("11111111-2222-3333-4444-555555555555")
	var arr [16]byte = id
	ts := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	rawBytes := []byte{0x01, 0x02, 0x03}
	for _, tc := range []struct {
		name string
		in   any
		want any
	}{
		{"[16]byte becomes canonical string", arr, id.String()},
		{"uuid.UUID becomes canonical string", id, id.String()},
		{"string passes through", "hello", "hello"},
		{"bytes pass through", rawBytes, rawBytes},
		{"nil passes through", nil, nil},
		{"int64 passes through", int64(42), int64(42)},
		{"time passes through", ts, ts},
		{"int passes through", 7, 7},
	} {
		got := normalizeValue(tc.in)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: normalizeValue = %#v, want %#v", tc.name, got, tc.want)
		}
	}
	// Lower-case canonical form: an upper-case UUID still normalizes down.
	upper := uuid.MustParse("AAAAAAAA-BBBB-CCCC-DDDD-EEEEEEEEEEEE")
	var upperArr [16]byte = upper
	if got := normalizeValue(upperArr); got != "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee" {
		t.Errorf("[16]byte upper: normalizeValue = %#v, want lower-case canonical", got)
	}
	// Numeric behavior still holds alongside the uuid cases.
	var n pgtype.Numeric
	if err := n.Scan("182"); err != nil {
		t.Fatalf("scan numeric: %v", err)
	}
	if got := normalizeValue(n); got != 182.0 {
		t.Errorf("numeric: normalizeValue = %#v, want 182.0", got)
	}
}
