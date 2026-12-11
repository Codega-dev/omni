package parser

import (
	"fmt"
	"strings"

	"example.com/omni/gen/ir"
)

// parseInterval converts a DSL shorthand interval ("7d", "1h", "30s",
// "1mo", "5y", "forever") into an ir.Interval whose PostgresInterval
// field carries the canonical Postgres syntax. The shorthand sentinel
// "forever" parses successfully with PostgresInterval == "" — the
// migration emitter treats that as "no retention policy."
//
// Recognised suffixes:
//
//	s   seconds
//	m   minutes
//	h   hours
//	d   days
//	w   weeks
//	mo  months
//	y   years
//
// Suffix order is checked longest-first so `1mo` is months, not "1m" +
// trailing "o" garbage. Unit names are pluralised on emit so a value
// like "1d" round-trips as "1 day"; we do NOT singularise for n != 1
// (Postgres accepts "1 days" as well — the canonical form is cosmetic).
func parseInterval(shorthand string) (ir.Interval, error) {
	s := strings.TrimSpace(shorthand)
	if s == "" {
		return ir.Interval{}, fmt.Errorf("empty interval")
	}
	if s == "forever" {
		return ir.Interval{Shorthand: "forever"}, nil
	}

	// Suffix table, longest-first.
	suffixes := []struct {
		s    string
		unit string
	}{
		{"mo", "month"},
		{"s", "second"},
		{"m", "minute"},
		{"h", "hour"},
		{"d", "day"},
		{"w", "week"},
		{"y", "year"},
	}
	var matched string
	var unit string
	for _, suf := range suffixes {
		if strings.HasSuffix(s, suf.s) {
			matched = suf.s
			unit = suf.unit
			break
		}
	}
	if matched == "" {
		return ir.Interval{}, fmt.Errorf("interval %q has no recognised suffix (s/m/h/d/w/mo/y/forever)", shorthand)
	}

	numStr := s[:len(s)-len(matched)]
	if numStr == "" {
		return ir.Interval{}, fmt.Errorf("interval %q has no count before the suffix", shorthand)
	}
	// Accept only digits — no fractional intervals, no leading sign.
	for _, r := range numStr {
		if r < '0' || r > '9' {
			return ir.Interval{}, fmt.Errorf("interval %q: count must be digits", shorthand)
		}
	}
	if numStr == "0" {
		return ir.Interval{}, fmt.Errorf("interval %q: count must be positive", shorthand)
	}

	pluralUnit := unit
	if numStr != "1" {
		pluralUnit = unit + "s"
	}
	return ir.Interval{
		Shorthand:        s,
		PostgresInterval: numStr + " " + pluralUnit,
	}, nil
}
