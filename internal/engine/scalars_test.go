package engine

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/graphql-go/graphql/language/ast"
	"github.com/jackc/pgx/v5/pgtype"
)

// TestUUIDScalar_Serialize covers every shape pgx and resolvers can
// hand the engine: the typed uuid.UUID, the raw [16]byte pgx returns
// for uuid columns from rows.Values(), a string, and a []byte from
// older drivers.
func TestUUIDScalar_Serialize(t *testing.T) {
	id := uuid.New()
	cases := []struct {
		name string
		in   any
		want string
	}{
		{"uuid.UUID", id, id.String()},
		{"[16]byte (pgx)", [16]byte(id), id.String()},
		{"string", id.String(), id.String()},
		{"[]byte from FromBytes", id[:], id.String()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := UUIDScalar.Serialize(tc.in)
			if got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// TestUUIDScalar_SerializeNilOnGarbage confirms the scalar refuses
// to silently coerce unrelated values — a nil here surfaces as a
// "Cannot return null" GraphQL error to the client, which is what
// we want.
func TestUUIDScalar_SerializeNilOnGarbage(t *testing.T) {
	if got := UUIDScalar.Serialize(42); got != nil {
		t.Errorf("Serialize(42) = %v, want nil", got)
	}
	if got := UUIDScalar.Serialize(struct{}{}); got != nil {
		t.Errorf("Serialize(struct{}) = %v, want nil", got)
	}
}

// TestUUIDScalar_ParseValueValidatesInput rejects non-string and
// invalid-UUID inputs so a mutation never lets a bad UUID reach
// Postgres.
func TestUUIDScalar_ParseValueValidatesInput(t *testing.T) {
	if v := UUIDScalar.ParseValue("not-a-uuid"); v != nil {
		t.Errorf("ParseValue(bad string) = %v, want nil", v)
	}
	if v := UUIDScalar.ParseValue(123); v != nil {
		t.Errorf("ParseValue(int) = %v, want nil", v)
	}
	good := uuid.New().String()
	if v := UUIDScalar.ParseValue(good); v != good {
		t.Errorf("ParseValue(good) = %v, want %v", v, good)
	}
}

// TestUUIDScalar_ParseLiteral handles inline GraphQL string values.
func TestUUIDScalar_ParseLiteral(t *testing.T) {
	good := uuid.New().String()
	if v := UUIDScalar.ParseLiteral(&ast.StringValue{Value: good}); v != good {
		t.Errorf("ParseLiteral(good) = %v", v)
	}
	if v := UUIDScalar.ParseLiteral(&ast.StringValue{Value: "x"}); v != nil {
		t.Errorf("ParseLiteral(bad) = %v, want nil", v)
	}
	if v := UUIDScalar.ParseLiteral(&ast.IntValue{Value: "42"}); v != nil {
		t.Errorf("ParseLiteral(int literal) = %v, want nil", v)
	}
}

// TestJSONScalar_Serialize decodes Postgres jsonb bytes into the
// native Go shape so the client sees objects/arrays/scalars, not
// strings of JSON.
func TestJSONScalar_Serialize(t *testing.T) {
	raw := json.RawMessage(`{"a": 1, "b": ["x", "y"]}`)
	got := JSONScalar.Serialize(raw)
	want := map[string]any{"a": float64(1), "b": []any{"x", "y"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Serialize(json.RawMessage) = %#v, want %#v", got, want)
	}

	// pgx may surface jsonb as a plain []byte.
	gotBytes := JSONScalar.Serialize([]byte(`[1, 2, 3]`))
	wantBytes := []any{float64(1), float64(2), float64(3)}
	if !reflect.DeepEqual(gotBytes, wantBytes) {
		t.Errorf("Serialize([]byte) = %#v, want %#v", gotBytes, wantBytes)
	}

	// Already-decoded values pass through.
	if got := JSONScalar.Serialize(map[string]any{"k": "v"}); !reflect.DeepEqual(got, map[string]any{"k": "v"}) {
		t.Errorf("Serialize(map) didn't round-trip: %#v", got)
	}
}

// TestJSONScalar_ParseLiteralObject builds an object literal as the
// GraphQL parser would and verifies the scalar reproduces a Go map.
// Without ParseLiteral wiring, `mutation { … data: { foo: 1 } … }`
// would not work for JSON columns.
func TestJSONScalar_ParseLiteralObject(t *testing.T) {
	objAST := &ast.ObjectValue{
		Fields: []*ast.ObjectField{
			{Name: &ast.Name{Value: "n"}, Value: &ast.IntValue{Value: "42"}},
			{Name: &ast.Name{Value: "tag"}, Value: &ast.StringValue{Value: "x"}},
			{Name: &ast.Name{Value: "on"}, Value: &ast.BooleanValue{Value: true}},
		},
	}
	got := JSONScalar.ParseLiteral(objAST)
	want := map[string]any{"n": 42, "tag": "x", "on": true}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ParseLiteral(object) = %#v, want %#v", got, want)
	}
}

// TestJSONScalar_ParseLiteralList confirms list literals round-trip
// to []any.
func TestJSONScalar_ParseLiteralList(t *testing.T) {
	listAST := &ast.ListValue{Values: []ast.Value{
		&ast.StringValue{Value: "a"},
		&ast.IntValue{Value: "1"},
		&ast.BooleanValue{Value: false},
	}}
	got := JSONScalar.ParseLiteral(listAST)
	want := []any{"a", 1, false}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ParseLiteral(list) = %#v, want %#v", got, want)
	}
}

// TestDateScalar_Serialize covers every shape pgx and resolvers can
// hand the engine for a Postgres `date` column: a typed time.Time, a
// pgtype.Date (used by pgx codecs in some paths), a wire-format
// string, and a []byte from older drivers.
func TestDateScalar_Serialize(t *testing.T) {
	d := time.Date(2026, 5, 28, 0, 0, 0, 0, time.UTC)
	const wire = "2026-05-28"
	cases := []struct {
		name string
		in   any
		want any
	}{
		{"time.Time", d, wire},
		{"pgtype.Date valid", pgtype.Date{Time: d, Valid: true}, wire},
		{"pgtype.Date invalid", pgtype.Date{Valid: false}, nil},
		{"string", wire, wire},
		{"[]byte", []byte(wire), wire},
		{"int (garbage)", 42, nil},
		{"bad string", "yesterday", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := DateScalar.Serialize(tc.in)
			if got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// TestDateScalar_ParseRoundTrip confirms ParseValue and ParseLiteral
// only accept well-formed ISO dates.
func TestDateScalar_ParseRoundTrip(t *testing.T) {
	const good = "2026-05-28"
	if v := DateScalar.ParseValue(good); v != good {
		t.Errorf("ParseValue(good) = %v, want %v", v, good)
	}
	if v := DateScalar.ParseValue("2026/05/28"); v != nil {
		t.Errorf("ParseValue(wrong format) = %v, want nil", v)
	}
	if v := DateScalar.ParseValue(20260528); v != nil {
		t.Errorf("ParseValue(int) = %v, want nil", v)
	}
	if v := DateScalar.ParseLiteral(&ast.StringValue{Value: good}); v != good {
		t.Errorf("ParseLiteral(good) = %v, want %v", v, good)
	}
	if v := DateScalar.ParseLiteral(&ast.IntValue{Value: "20260528"}); v != nil {
		t.Errorf("ParseLiteral(int) = %v, want nil", v)
	}
}

// TestTimeScalar_Serialize covers the same input shapes for Postgres
// `time without time zone`: a time.Time (carrier of H/M/S), a
// pgtype.Time (microseconds since midnight, pgx's native codec), the
// wire string in both HH:MM:SS and HH:MM forms, and garbage rejection.
func TestTimeScalar_Serialize(t *testing.T) {
	hhmmss := time.Date(1, 1, 1, 9, 30, 15, 0, time.UTC)
	const wireSec = "09:30:15"
	const wireShort = "09:30"
	const pgMicros = int64(9*3600+30*60+15) * int64(time.Second/time.Microsecond)
	cases := []struct {
		name string
		in   any
		want any
	}{
		{"time.Time", hhmmss, wireSec},
		{"pgtype.Time valid", pgtype.Time{Microseconds: pgMicros, Valid: true}, wireSec},
		{"pgtype.Time invalid", pgtype.Time{Valid: false}, nil},
		{"string HH:MM:SS", wireSec, wireSec},
		{"string HH:MM", wireShort, wireShort},
		{"[]byte HH:MM:SS", []byte(wireSec), wireSec},
		{"int (garbage)", 0, nil},
		{"bad string", "noon", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := TimeScalar.Serialize(tc.in)
			if got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// TestTimeScalar_ParseAcceptsShortForm confirms ParseValue and
// ParseLiteral both accept "HH:MM" as well as "HH:MM:SS".
func TestTimeScalar_ParseAcceptsShortForm(t *testing.T) {
	if v := TimeScalar.ParseValue("09:30:15"); v != "09:30:15" {
		t.Errorf("ParseValue(HH:MM:SS) = %v", v)
	}
	if v := TimeScalar.ParseValue("09:30"); v != "09:30" {
		t.Errorf("ParseValue(HH:MM) = %v", v)
	}
	// time.Parse accepts unpadded hours; we surface what it surfaces.
	// Serialize will canonicalise to "09:30" downstream.
	if v := TimeScalar.ParseValue("9:30"); v != "9:30" {
		t.Errorf("ParseValue(unpadded hour) = %v, want \"9:30\"", v)
	}
	if v := TimeScalar.ParseLiteral(&ast.StringValue{Value: "09:30"}); v != "09:30" {
		t.Errorf("ParseLiteral(HH:MM) = %v", v)
	}
}

// TestLtreeScalar_PassesThrough confirms the scalar doesn't mangle
// the path string — Postgres validates the format on its side, so
// the scalar's job is identity round-trip.
func TestLtreeScalar_PassesThrough(t *testing.T) {
	const path = "root.org1.team_a"
	if got := LtreeScalar.Serialize(path); got != path {
		t.Errorf("Serialize = %v", got)
	}
	if got := LtreeScalar.ParseValue(path); got != path {
		t.Errorf("ParseValue = %v", got)
	}
	if got := LtreeScalar.ParseLiteral(&ast.StringValue{Value: path}); got != path {
		t.Errorf("ParseLiteral = %v", got)
	}
	if got := LtreeScalar.ParseValue(123); got != nil {
		t.Errorf("ParseValue(int) = %v, want nil", got)
	}
}
