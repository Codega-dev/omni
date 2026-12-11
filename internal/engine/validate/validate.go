package validate

import (
	"fmt"
	"net/mail"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Error is the typed result of a failed rule. The engine collects
// these per-field and returns them through the GraphQL layer as a
// structured error. Field is the DSL column name; Rule is the rule
// kind from the IR (e.g., "min"); Message is a human-readable
// explanation suitable for surfacing to a UI.
type Error struct {
	Field   string `json:"field"`
	Rule    string `json:"rule"`
	Message string `json:"message"`
}

func (e Error) Error() string {
	return fmt.Sprintf("validate: %s failed %s: %s", e.Field, e.Rule, e.Message)
}

// Rule is the signature every validator implements.
//
//   - value is the raw value of the field being validated (interface{}
//     so the function can inspect concrete types).
//   - args is the rule's argument list as parsed from the DSL.
//   - input is the entire inbound payload; cross-field rules like
//     required_with and eqfield read sibling values from it.
//     Single-field rules ignore input.
type Rule func(value any, args []string, input map[string]any) error

// Rules is the registry — kind → Rule function. The map is filled by
// init() in this file; consumers look up by kind. Unknown kinds are
// rejected at parse time by the IR-validation pass, so a missing
// entry here is a coding error, not a runtime input error.
var Rules = map[string]Rule{}

func register(kind string, fn Rule) {
	if _, dup := Rules[kind]; dup {
		panic("validate: duplicate rule " + kind)
	}
	Rules[kind] = fn
}

// ApplyRule looks up kind and runs it. Returns an *Error on rule
// failure, or a non-Error on a registry miss (a coding bug, not a
// data bug — the caller will surface this as a 5xx-style internal
// error rather than a field-level validation error).
func ApplyRule(field, kind string, args []string, input map[string]any) error {
	fn, ok := Rules[kind]
	if !ok {
		return fmt.Errorf("validate: unknown rule %q (field %q) — parser should have rejected this", kind, field)
	}
	if err := fn(input[field], args, input); err != nil {
		if e, ok := err.(*Error); ok {
			e.Field = field
			e.Rule = kind
			return e
		}
		return &Error{Field: field, Rule: kind, Message: err.Error()}
	}
	return nil
}

// --- rule helpers ----------------------------------------------------

// nilOrEmpty reports whether v should be considered absent. Maps,
// slices, strings, and untyped nils all collapse to "absent" so a
// missing optional field doesn't trigger format rules.
func nilOrEmpty(v any) bool {
	if v == nil {
		return true
	}
	switch x := v.(type) {
	case string:
		return x == ""
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	}
	return false
}

// asString coerces v to a string for rules that operate on text. A
// non-string value returns false in the ok bool; the caller turns
// that into a typed validation error.
func asString(v any) (string, bool) {
	if v == nil {
		return "", false
	}
	if s, ok := v.(string); ok {
		return s, true
	}
	return "", false
}

// asFloat coerces v to a float64 for numeric comparisons.
func asFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case int:
		return float64(x), true
	case int32:
		return float64(x), true
	case int64:
		return float64(x), true
	case float32:
		return float64(x), true
	case float64:
		return x, true
	case string:
		f, err := strconv.ParseFloat(x, 64)
		if err != nil {
			return 0, false
		}
		return f, true
	}
	return 0, false
}

// temporalKind classifies what asTemporal parsed. The kind drives
// precision when computing "now" for disablepast / disablefuture: a
// date column compares dates, a time column compares wall-clock H/M/S,
// a timestamp column compares full instants.
type temporalKind int

const (
	temporalNone temporalKind = iota
	temporalDate
	temporalTime
	temporalTimestamp
)

// asTemporal interprets v as a date, time, or timestamp. The wire
// shapes the GraphQL layer produces are: a string for `date` (YYYY-MM-DD)
// and `time` (HH:MM:SS / HH:MM), and a time.Time for `timestamptz`
// (graphql.DateTime parses RFC3339 into time.Time). Strings are also
// accepted in the RFC3339 form for callers that bypass the scalar.
func asTemporal(v any) (time.Time, temporalKind, bool) {
	switch x := v.(type) {
	case time.Time:
		return x, temporalTimestamp, true
	case string:
		if t, err := time.Parse("2006-01-02", x); err == nil {
			return t, temporalDate, true
		}
		if t, err := time.Parse(time.RFC3339, x); err == nil {
			return t, temporalTimestamp, true
		}
		if t, err := time.Parse("15:04:05", x); err == nil {
			return t, temporalTime, true
		}
		if t, err := time.Parse("15:04", x); err == nil {
			return t, temporalTime, true
		}
	}
	return time.Time{}, temporalNone, false
}

// secondsOfDay returns the seconds since midnight for the H/M/S portion
// of t. Used by the time-precision branch of disablepast / disablefuture
// so a "9am" value compares correctly against a "14:30 now" without
// dragging the year-0 sentinel into the comparison.
func secondsOfDay(t time.Time) int {
	return t.Hour()*3600 + t.Minute()*60 + t.Second()
}

// dateOnly truncates t to midnight UTC of its calendar date.
func dateOnly(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

func requireArgs(rule string, args []string, want int) error {
	if len(args) != want {
		return fmt.Errorf("rule %q requires exactly %d argument(s), got %d", rule, want, len(args))
	}
	return nil
}

func requireAtLeast(rule string, args []string, want int) error {
	if len(args) < want {
		return fmt.Errorf("rule %q requires at least %d argument(s), got %d", rule, want, len(args))
	}
	return nil
}

// --- rule implementations -------------------------------------------

func init() {
	// Presence -------------------------------------------------------

	register("required", func(v any, _ []string, _ map[string]any) error {
		if nilOrEmpty(v) {
			return &Error{Message: "is required"}
		}
		return nil
	})

	register("required_if", func(v any, args []string, input map[string]any) error {
		// required_if=other value: this field is required when other
		// equals value. Otherwise it's optional. args length must be 2.
		if err := requireArgs("required_if", args, 2); err != nil {
			return err
		}
		other := fmt.Sprint(input[args[0]])
		if other != args[1] {
			return nil
		}
		if nilOrEmpty(v) {
			return &Error{Message: fmt.Sprintf("is required when %s = %s", args[0], args[1])}
		}
		return nil
	})

	register("required_with", func(v any, args []string, input map[string]any) error {
		if err := requireAtLeast("required_with", args, 1); err != nil {
			return err
		}
		anyPresent := false
		for _, f := range args {
			if !nilOrEmpty(input[f]) {
				anyPresent = true
				break
			}
		}
		if !anyPresent {
			return nil
		}
		if nilOrEmpty(v) {
			return &Error{Message: fmt.Sprintf("is required when any of %s is set", strings.Join(args, ", "))}
		}
		return nil
	})

	// Format ---------------------------------------------------------

	register("email", func(v any, _ []string, _ map[string]any) error {
		if nilOrEmpty(v) {
			return nil
		}
		s, ok := asString(v)
		if !ok {
			return &Error{Message: "must be a string"}
		}
		if _, err := mail.ParseAddress(s); err != nil {
			return &Error{Message: "is not a valid email address"}
		}
		return nil
	})

	register("url", func(v any, _ []string, _ map[string]any) error {
		if nilOrEmpty(v) {
			return nil
		}
		s, ok := asString(v)
		if !ok {
			return &Error{Message: "must be a string"}
		}
		u, err := url.Parse(s)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return &Error{Message: "is not a valid URL"}
		}
		return nil
	})

	register("uuid", func(v any, _ []string, _ map[string]any) error {
		if nilOrEmpty(v) {
			return nil
		}
		s, ok := asString(v)
		if !ok {
			return &Error{Message: "must be a string"}
		}
		if _, err := uuid.Parse(s); err != nil {
			return &Error{Message: "is not a valid UUID"}
		}
		return nil
	})

	register("alpha", func(v any, _ []string, _ map[string]any) error {
		if nilOrEmpty(v) {
			return nil
		}
		s, ok := asString(v)
		if !ok {
			return &Error{Message: "must be a string"}
		}
		for _, r := range s {
			if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')) {
				return &Error{Message: "must contain only letters"}
			}
		}
		return nil
	})

	register("alphanum", func(v any, _ []string, _ map[string]any) error {
		if nilOrEmpty(v) {
			return nil
		}
		s, ok := asString(v)
		if !ok {
			return &Error{Message: "must be a string"}
		}
		for _, r := range s {
			if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')) {
				return &Error{Message: "must contain only letters and digits"}
			}
		}
		return nil
	})

	register("numeric", func(v any, _ []string, _ map[string]any) error {
		if nilOrEmpty(v) {
			return nil
		}
		if _, ok := asFloat(v); !ok {
			return &Error{Message: "must be numeric"}
		}
		return nil
	})

	// Numeric bounds -------------------------------------------------

	register("gt", numericBound("gt", func(a, b float64) bool { return a > b }, "must be greater than"))
	register("gte", numericBound("gte", func(a, b float64) bool { return a >= b }, "must be greater than or equal to"))
	register("lt", numericBound("lt", func(a, b float64) bool { return a < b }, "must be less than"))
	register("lte", numericBound("lte", func(a, b float64) bool { return a <= b }, "must be less than or equal to"))

	// Length / range bounds ------------------------------------------

	register("min", lengthOrValueRule("min", func(got, want float64) bool { return got >= want }, "must be at least"))
	register("max", lengthOrValueRule("max", func(got, want float64) bool { return got <= want }, "must be at most"))
	register("len", lengthOrValueRule("len", func(got, want float64) bool { return got == want }, "must have length"))

	// Set membership / substrings ------------------------------------

	register("oneof", func(v any, args []string, _ map[string]any) error {
		if nilOrEmpty(v) {
			return nil
		}
		if err := requireAtLeast("oneof", args, 1); err != nil {
			return err
		}
		s, ok := asString(v)
		if !ok {
			return &Error{Message: "must be a string"}
		}
		for _, a := range args {
			if s == a {
				return nil
			}
		}
		return &Error{Message: fmt.Sprintf("must be one of: %s", strings.Join(args, ", "))}
	})

	register("contains", substringRule("contains", strings.Contains, "must contain"))
	register("startswith", substringRule("startswith", strings.HasPrefix, "must start with"))
	register("endswith", substringRule("endswith", strings.HasSuffix, "must end with"))

	register("regexp", func(v any, args []string, _ map[string]any) error {
		if nilOrEmpty(v) {
			return nil
		}
		if err := requireArgs("regexp", args, 1); err != nil {
			return err
		}
		re, err := regexp.Compile(args[0])
		if err != nil {
			return fmt.Errorf("regexp: bad pattern %q: %w", args[0], err)
		}
		s, ok := asString(v)
		if !ok {
			return &Error{Message: "must be a string"}
		}
		if !re.MatchString(s) {
			return &Error{Message: fmt.Sprintf("must match pattern %q", args[0])}
		}
		return nil
	})

	// Cross-field comparisons ----------------------------------------

	register("eqfield", crossFieldRule("eqfield", func(a, b string) bool { return a == b }, "must equal"))
	register("nefield", crossFieldRule("nefield", func(a, b string) bool { return a != b }, "must not equal"))
	register("gtfield", crossFieldFloat("gtfield", func(a, b float64) bool { return a > b }, "must be greater than"))
	register("ltfield", crossFieldFloat("ltfield", func(a, b float64) bool { return a < b }, "must be less than"))

	// Date / time bounds ---------------------------------------------
	//
	// Apply to `date`, `time`, and `timestamptz` columns. The value is
	// auto-classified (date / time / timestamp) from its wire shape;
	// the argument is parsed with the same flexibility. Comparing
	// mixed precision (a date validator on a timestamp column or vice
	// versa) works on whatever common shape both sides parse as.

	register("before", temporalBound("before",
		func(a, b time.Time) bool { return a.Before(b) },
		"must be before"))
	register("after", temporalBound("after",
		func(a, b time.Time) bool { return a.After(b) },
		"must be after"))
	register("mindate", temporalBound("mindate",
		func(a, b time.Time) bool { return !a.Before(b) },
		"must be on or after"))
	register("maxdate", temporalBound("maxdate",
		func(a, b time.Time) bool { return !a.After(b) },
		"must be on or before"))

	register("disablepast", disablePastFuture("disablepast", true))
	register("disablefuture", disablePastFuture("disablefuture", false))

	register("beforefield", temporalCrossField("beforefield",
		func(a, b time.Time) bool { return a.Before(b) },
		"must be before"))
	register("afterfield", temporalCrossField("afterfield",
		func(a, b time.Time) bool { return a.After(b) },
		"must be after"))
}

// temporalBound is the shared body for before / after / mindate /
// maxdate. Reads the argument as a date / time / timestamp literal and
// applies cmp to (value, threshold).
func temporalBound(rule string, cmp func(a, b time.Time) bool, prose string) Rule {
	return func(v any, args []string, _ map[string]any) error {
		if nilOrEmpty(v) {
			return nil
		}
		if err := requireArgs(rule, args, 1); err != nil {
			return err
		}
		got, _, ok := asTemporal(v)
		if !ok {
			return &Error{Message: "must be a date, time, or timestamp"}
		}
		threshold, _, ok := asTemporal(args[0])
		if !ok {
			return fmt.Errorf("%s: bad argument %q (expected ISO date, time, or RFC3339 timestamp)", rule, args[0])
		}
		if !cmp(got, threshold) {
			return &Error{Message: fmt.Sprintf("%s %s", prose, args[0])}
		}
		return nil
	}
}

// disablePastFuture covers both disablepast (past = true) and
// disablefuture (past = false). "now" is computed per-precision so the
// comparison matches the column kind without dragging zone subtleties
// into the date or time-of-day branches.
func disablePastFuture(rule string, past bool) Rule {
	return func(v any, _ []string, _ map[string]any) error {
		if nilOrEmpty(v) {
			return nil
		}
		got, kind, ok := asTemporal(v)
		if !ok {
			return &Error{Message: "must be a date, time, or timestamp"}
		}
		now := time.Now().UTC()
		var bad bool
		switch kind {
		case temporalDate:
			today := dateOnly(now)
			if past {
				bad = got.Before(today)
			} else {
				bad = got.After(today)
			}
		case temporalTime:
			gotSec := secondsOfDay(got)
			nowSec := secondsOfDay(now)
			if past {
				bad = gotSec < nowSec
			} else {
				bad = gotSec > nowSec
			}
		case temporalTimestamp:
			if past {
				bad = got.Before(now)
			} else {
				bad = got.After(now)
			}
		}
		if bad {
			if past {
				return &Error{Message: "must not be in the past"}
			}
			return &Error{Message: "must not be in the future"}
		}
		return nil
	}
}

// temporalCrossField compares one field's value against another field's
// value. The two sides go through asTemporal independently so a date
// column can be compared against another date column, a time against a
// time, etc.
func temporalCrossField(rule string, cmp func(a, b time.Time) bool, prose string) Rule {
	return func(v any, args []string, input map[string]any) error {
		if err := requireArgs(rule, args, 1); err != nil {
			return err
		}
		if nilOrEmpty(v) || nilOrEmpty(input[args[0]]) {
			return nil
		}
		a, _, aok := asTemporal(v)
		b, _, bok := asTemporal(input[args[0]])
		if !aok || !bok {
			return &Error{Message: fmt.Sprintf("requires date, time, or timestamp values on both sides (this field and %s)", args[0])}
		}
		if !cmp(a, b) {
			return &Error{Message: fmt.Sprintf("%s field %s", prose, args[0])}
		}
		return nil
	}
}

func numericBound(rule string, cmp func(got, threshold float64) bool, prose string) Rule {
	return func(v any, args []string, _ map[string]any) error {
		if nilOrEmpty(v) {
			return nil
		}
		if err := requireArgs(rule, args, 1); err != nil {
			return err
		}
		threshold, err := strconv.ParseFloat(args[0], 64)
		if err != nil {
			return fmt.Errorf("%s: bad argument %q", rule, args[0])
		}
		got, ok := asFloat(v)
		if !ok {
			return &Error{Message: "must be numeric"}
		}
		if !cmp(got, threshold) {
			return &Error{Message: fmt.Sprintf("%s %s", prose, args[0])}
		}
		return nil
	}
}

// lengthOrValueRule mirrors go-playground/validator's min/max/len: for
// strings it counts runes; for slices/maps it uses len(); for numbers
// it compares the value itself.
func lengthOrValueRule(rule string, ok func(got, want float64) bool, prose string) Rule {
	return func(v any, args []string, _ map[string]any) error {
		if nilOrEmpty(v) {
			return nil
		}
		if err := requireArgs(rule, args, 1); err != nil {
			return err
		}
		n, err := strconv.ParseFloat(args[0], 64)
		if err != nil {
			return fmt.Errorf("%s: bad argument %q", rule, args[0])
		}
		switch x := v.(type) {
		case string:
			got := float64(len([]rune(x)))
			if !ok(got, n) {
				return &Error{Message: fmt.Sprintf("%s %v characters", prose, n)}
			}
		case []any:
			got := float64(len(x))
			if !ok(got, n) {
				return &Error{Message: fmt.Sprintf("%s %v items", prose, n)}
			}
		case map[string]any:
			got := float64(len(x))
			if !ok(got, n) {
				return &Error{Message: fmt.Sprintf("%s %v entries", prose, n)}
			}
		default:
			f, fok := asFloat(v)
			if !fok {
				return &Error{Message: "must be a string, list, map, or number"}
			}
			if !ok(f, n) {
				return &Error{Message: fmt.Sprintf("%s %v", prose, n)}
			}
		}
		return nil
	}
}

func substringRule(rule string, cmp func(s, sub string) bool, prose string) Rule {
	return func(v any, args []string, _ map[string]any) error {
		if nilOrEmpty(v) {
			return nil
		}
		if err := requireArgs(rule, args, 1); err != nil {
			return err
		}
		s, ok := asString(v)
		if !ok {
			return &Error{Message: "must be a string"}
		}
		if !cmp(s, args[0]) {
			return &Error{Message: fmt.Sprintf("%s %q", prose, args[0])}
		}
		return nil
	}
}

func crossFieldRule(rule string, cmp func(a, b string) bool, prose string) Rule {
	return func(v any, args []string, input map[string]any) error {
		if err := requireArgs(rule, args, 1); err != nil {
			return err
		}
		a := fmt.Sprint(v)
		b := fmt.Sprint(input[args[0]])
		if !cmp(a, b) {
			return &Error{Message: fmt.Sprintf("%s field %s", prose, args[0])}
		}
		return nil
	}
}

func crossFieldFloat(rule string, cmp func(a, b float64) bool, prose string) Rule {
	return func(v any, args []string, input map[string]any) error {
		if err := requireArgs(rule, args, 1); err != nil {
			return err
		}
		a, aok := asFloat(v)
		b, bok := asFloat(input[args[0]])
		if !aok || !bok {
			return &Error{Message: fmt.Sprintf("requires numeric values on both sides (this field and %s)", args[0])}
		}
		if !cmp(a, b) {
			return &Error{Message: fmt.Sprintf("%s field %s", prose, args[0])}
		}
		return nil
	}
}
