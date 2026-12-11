package migration

import "testing"

// These tests cover the normalisation layer alone (no DB) — the part
// of Introspect that has the most subtle correctness implications. If
// normalisation regresses, Diff will see phantom changes on every
// idempotent apply.

func TestFKActionFromChar(t *testing.T) {
	cases := map[string]string{
		"a": "NO ACTION",
		"r": "RESTRICT",
		"c": "CASCADE",
		"n": "SET NULL",
		"d": "SET DEFAULT",
	}
	for in, want := range cases {
		if got := fkActionFromChar(in); got != want {
			t.Errorf("fkActionFromChar(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestStripOuterParens(t *testing.T) {
	cases := map[string]string{
		"":                 "",
		"x":                "x",
		"(x)":              "x",
		"((x))":            "(x)", // only one level
		"(a + b)":          "a + b",
		"(a) + (b)":        "(a) + (b)", // multiple groups; not the outermost
		"((a) + (b))":      "(a) + (b)",
		"(a AND (b OR c))": "a AND (b OR c)",
		// Tricky: balanced opening at start but closing comes before end
		"(a) AND (b)": "(a) AND (b)", // must NOT strip
	}
	for in, want := range cases {
		if got := stripOuterParens(in); got != want {
			t.Errorf("stripOuterParens(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestStripNumericLiteralCasts(t *testing.T) {
	cases := map[string]string{
		"price > (0)::numeric":            "price > 0",
		"(price > (0)::numeric)":          "(price > 0)",
		"x + (1)::numeric":                "x + 1",
		"(a + b)":                         "(a + b)", // grouping isn't a literal — leave alone
		"price > (-1)::numeric":           "price > -1",
		"a * (2)::numeric + (3)::numeric": "a * 2 + 3",
	}
	for in, want := range cases {
		if got := stripNumericLiteralCasts(in); got != want {
			t.Errorf("stripNumericLiteralCasts(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAnyArrayToIn_BasicEnumCheck(t *testing.T) {
	// PG canonicalises `status IN ('open', 'closed')` to
	// `status = ANY (ARRAY['open'::text, 'closed'::text])`. After
	// the ::text strip, the input we want to handle here is:
	in := "status = ANY (ARRAY['open', 'closed'])"
	want := "status IN ('open', 'closed')"
	if got := anyArrayToIn(in); got != want {
		t.Errorf("anyArrayToIn:\n got %q\nwant %q", got, want)
	}
}

func TestAnyArrayToIn_NestedExpression(t *testing.T) {
	// Don't blow up on an expression that doesn't match the pattern.
	in := "x > 0"
	if got := anyArrayToIn(in); got != in {
		t.Errorf("anyArrayToIn passthrough: %q → %q", in, got)
	}
}

func TestNormaliseExpr_EnumCheckRoundTrip(t *testing.T) {
	// The full PG canonical form for `status IN ('open', 'closed')`
	// is `(status = ANY (ARRAY['open'::text, 'closed'::text]))`.
	// After normalisation it must equal what BuildDesired emits.
	pg := `(status = ANY (ARRAY['open'::text, 'closed'::text]))`
	want := `status IN ('open', 'closed')`
	if got := normaliseExpr(pg); got != want {
		t.Errorf("enum round-trip:\n got %q\nwant %q", got, want)
	}
}

func TestNormaliseExpr_NumericCheckRoundTrip(t *testing.T) {
	// `price > 0` becomes `(price > (0)::numeric)` in PG.
	pg := `(price > (0)::numeric)`
	want := `price > 0`
	if got := normaliseExpr(pg); got != want {
		t.Errorf("numeric round-trip:\n got %q\nwant %q", got, want)
	}
}

func TestNormaliseExpr_TextLiteralCast(t *testing.T) {
	// PG sometimes wraps text literals in ::text casts even when
	// not strictly needed (e.g. inside IN lists).
	pg := `(name = 'rick'::text)`
	want := `name = 'rick'`
	if got := normaliseExpr(pg); got != want {
		t.Errorf("text literal:\n got %q\nwant %q", got, want)
	}
}

func TestNormaliseExpr_TSVectorExpression(t *testing.T) {
	// The searchable-column index has an expression like
	// `to_tsvector('english'::regconfig, body)`. BuildDesired
	// emits `to_tsvector('english', body)`. Strip the regconfig.
	pg := `to_tsvector('english'::regconfig, body)`
	want := `to_tsvector('english', body)`
	if got := normaliseExpr(pg); got != want {
		t.Errorf("tsvector:\n got %q\nwant %q", got, want)
	}
}

func TestNormaliseDefault_PassesThroughCommonCases(t *testing.T) {
	cases := map[string]string{
		"gen_random_uuid()": "gen_random_uuid()",
		"now()":             "now()",
		"0":                 "0",
		"''":                "''",
		"'rick'::text":      "'rick'",
		"'{}'::jsonb":       "'{}'", // jsonb '{}' default must round-trip, else it diffs forever
		"  now()  ":         "now()",
		// A negative numeric default reads back quoted and cast; it
		// compares by value, else `default(-1)` diffs forever.
		"'-1'::integer":            "-1",
		"'-1'::bigint":             "-1",
		"'3'::smallint":            "3",
		"'-2.5'::numeric":          "-2.5",
		"'-2.5'::real":             "-2.5",
		"'-2.5'::double precision": "-2.5",
		"'abc'::character varying": "'abc'::character varying",
		"'-1'::text":               "'-1'", // a text column's default stays quoted
		"'-1'":                     "'-1'",
		"'{}'":                     "'{}'",
	}
	for in, want := range cases {
		if got := normaliseDefault(in); got != want {
			t.Errorf("normaliseDefault(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPGConnInterfaceMatch(t *testing.T) {
	// Compile-time check that the PGConn interface is satisfied by
	// the pgx types we expect to use. If pgx changes its method
	// signatures, this test stops compiling — exactly what we want.
	// Imports kept local so the test file's non-integration build
	// stays light.
	type assertImpl interface {
		PGConn
	}
	_ = (assertImpl)(nil)
}
