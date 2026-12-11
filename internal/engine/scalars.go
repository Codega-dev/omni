package engine

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/graphql-go/graphql"
	"github.com/graphql-go/graphql/language/ast"
	"github.com/jackc/pgx/v5/pgtype"
)

// dateLayout and timeLayout are the ISO-8601 wire forms for the Date /
// Time GraphQL scalars. Time accepts both the seconds form (15:04:05)
// and the minutes form (15:04); it serialises in the seconds form.
const (
	dateLayout      = "2006-01-02"
	timeLayout      = "15:04:05"
	timeLayoutShort = "15:04"
)

// UUIDScalar wraps a stringly-typed UUID with input validation. Inputs
// that aren't a parseable UUID return nil so graphql-go reports a
// coercion error rather than silently passing garbage to Postgres.
var UUIDScalar = graphql.NewScalar(graphql.ScalarConfig{
	Name:        "UUID",
	Description: "RFC-4122 UUID, serialised as a canonical 36-char string.",
	Serialize: func(value any) any {
		switch v := value.(type) {
		case uuid.UUID:
			return v.String()
		case [16]byte:
			// PgxSource normalizes uuid columns already; this branch is
			// for values that did not come through PgxSource.
			return uuid.UUID(v).String()
		case string:
			return v
		case []byte:
			if id, err := uuid.FromBytes(v); err == nil {
				return id.String()
			}
		}
		return nil
	},
	ParseValue: func(value any) any {
		s, ok := value.(string)
		if !ok {
			return nil
		}
		if _, err := uuid.Parse(s); err != nil {
			return nil
		}
		return s
	},
	ParseLiteral: func(valueAST ast.Value) any {
		if v, ok := valueAST.(*ast.StringValue); ok {
			if _, err := uuid.Parse(v.Value); err == nil {
				return v.Value
			}
		}
		return nil
	},
})

// JSONScalar represents an arbitrary JSON value as a GraphQL scalar. It
// preserves shape — clients send {"foo": 1, "bar": [true]} verbatim and
// receive it back untouched. The engine stores the parsed any (map,
// slice, string, etc.) and lets pgx JSON-encode it for Postgres jsonb.
var JSONScalar = graphql.NewScalar(graphql.ScalarConfig{
	Name:        "JSON",
	Description: "Arbitrary JSON value (object, array, scalar).",
	Serialize: func(value any) any {
		switch v := value.(type) {
		case json.RawMessage:
			var out any
			if err := json.Unmarshal(v, &out); err == nil {
				return out
			}
			return string(v)
		case []byte:
			var out any
			if err := json.Unmarshal(v, &out); err == nil {
				return out
			}
			return string(v)
		}
		return value
	},
	ParseValue: func(value any) any { return value },
	ParseLiteral: func(valueAST ast.Value) any {
		return literalToValue(valueAST)
	},
})

// DateScalar carries a calendar date with no time-of-day and no zone.
// Wire format is ISO-8601 "YYYY-MM-DD". Maps to Postgres `date`. The
// scalar accepts a time.Time on the way out (pgx decodes Postgres
// `date` as time.Time at UTC midnight) and a string on the way in;
// pgx encodes the wire string straight into the `date` column.
var DateScalar = graphql.NewScalar(graphql.ScalarConfig{
	Name:        "Date",
	Description: "ISO-8601 calendar date with no time-of-day or timezone, e.g. \"2026-05-28\".",
	Serialize: func(value any) any {
		switch v := value.(type) {
		case time.Time:
			return v.Format(dateLayout)
		case pgtype.Date:
			if !v.Valid {
				return nil
			}
			return v.Time.Format(dateLayout)
		case string:
			if _, err := time.Parse(dateLayout, v); err == nil {
				return v
			}
		case []byte:
			s := string(v)
			if _, err := time.Parse(dateLayout, s); err == nil {
				return s
			}
		}
		return nil
	},
	ParseValue: func(value any) any {
		s, ok := value.(string)
		if !ok {
			return nil
		}
		if _, err := time.Parse(dateLayout, s); err != nil {
			return nil
		}
		return s
	},
	ParseLiteral: func(valueAST ast.Value) any {
		if v, ok := valueAST.(*ast.StringValue); ok {
			if _, err := time.Parse(dateLayout, v.Value); err == nil {
				return v.Value
			}
		}
		return nil
	},
})

// TimeScalar carries a wall-clock time-of-day with no date and no zone.
// Wire format is ISO-8601 "HH:MM:SS" (the shorter "HH:MM" is accepted
// on parse). Maps to Postgres `time without time zone`. pgx decodes
// `time` as pgtype.Time (microseconds since midnight); the scalar
// formats that back to a string on the way out.
var TimeScalar = graphql.NewScalar(graphql.ScalarConfig{
	Name:        "Time",
	Description: "ISO-8601 wall-clock time with no date or timezone, e.g. \"09:00:00\".",
	Serialize: func(value any) any {
		switch v := value.(type) {
		case time.Time:
			return v.Format(timeLayout)
		case pgtype.Time:
			if !v.Valid {
				return nil
			}
			return formatPgTime(v.Microseconds)
		case string:
			if _, ok := parseTimeFlexible(v); ok {
				return v
			}
		case []byte:
			s := string(v)
			if _, ok := parseTimeFlexible(s); ok {
				return s
			}
		}
		return nil
	},
	ParseValue: func(value any) any {
		s, ok := value.(string)
		if !ok {
			return nil
		}
		if _, ok := parseTimeFlexible(s); !ok {
			return nil
		}
		return s
	},
	ParseLiteral: func(valueAST ast.Value) any {
		if v, ok := valueAST.(*ast.StringValue); ok {
			if _, ok := parseTimeFlexible(v.Value); ok {
				return v.Value
			}
		}
		return nil
	},
})

// parseTimeFlexible accepts both "HH:MM:SS" and "HH:MM".
func parseTimeFlexible(s string) (time.Time, bool) {
	if t, err := time.Parse(timeLayout, s); err == nil {
		return t, true
	}
	if t, err := time.Parse(timeLayoutShort, s); err == nil {
		return t, true
	}
	return time.Time{}, false
}

// formatPgTime renders microseconds-since-midnight as "HH:MM:SS".
// Sub-second precision is intentionally dropped on the wire — wall-clock
// times in business contexts are seconds-or-coarser; consumers that need
// finer granularity should use timestamptz.
func formatPgTime(microseconds int64) string {
	const usPerSecond = int64(time.Second / time.Microsecond)
	totalSec := microseconds / usPerSecond
	h := totalSec / 3600
	m := (totalSec / 60) % 60
	s := totalSec % 60
	return fmt.Sprintf("%02d:%02d:%02d", h, m, s)
}

// LtreeScalar carries a Postgres ltree value as a string. Validation
// (dot-separated labels of [A-Za-z0-9_]) is performed by Postgres on
// INSERT/UPDATE; the engine doesn't re-check.
var LtreeScalar = graphql.NewScalar(graphql.ScalarConfig{
	Name:        "Ltree",
	Description: "Postgres ltree path, e.g. \"root.org1.team_a\".",
	Serialize: func(value any) any {
		if s, ok := value.(string); ok {
			return s
		}
		return fmt.Sprintf("%v", value)
	},
	ParseValue: func(value any) any {
		s, ok := value.(string)
		if !ok {
			return nil
		}
		return s
	},
	ParseLiteral: func(valueAST ast.Value) any {
		if v, ok := valueAST.(*ast.StringValue); ok {
			return v.Value
		}
		return nil
	},
})

// literalToValue converts an ast.Value (used in inline {a: 1} query
// arguments) into the same shape ParseValue receives for variables.
// graphql-go does not do this by default for nested objects; the JSON
// scalar needs it so `mutation { … data: {foo: 1} … }` works.
func literalToValue(v ast.Value) any {
	switch v := v.(type) {
	case *ast.StringValue:
		return v.Value
	case *ast.IntValue:
		var n int
		fmt.Sscanf(v.Value, "%d", &n)
		return n
	case *ast.FloatValue:
		var f float64
		fmt.Sscanf(v.Value, "%f", &f)
		return f
	case *ast.BooleanValue:
		return v.Value
	case *ast.EnumValue:
		return v.Value
	case *ast.ListValue:
		out := make([]any, 0, len(v.Values))
		for _, x := range v.Values {
			out = append(out, literalToValue(x))
		}
		return out
	case *ast.ObjectValue:
		out := map[string]any{}
		for _, f := range v.Fields {
			out[f.Name.Value] = literalToValue(f.Value)
		}
		return out
	}
	return nil
}
