package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Schedule origins, stolen verbatim from search's source model. The
// distinction is what lets a file declaration be authoritative without
// discarding schedules somebody created at runtime.
const (
	// OriginConfig — file-declared (RELAY_SCHEDULES). Converge owns these:
	// it creates/updates them at startup and deletes the ones whose entry
	// disappeared.
	OriginConfig = "config"
	// OriginAPI — created through relay.schedules.create. Converge never
	// touches these, so a restart does not silently drop them.
	OriginAPI = "api"
)

// Schedule is one cron timer.
type Schedule struct {
	Name      string
	Handler   string
	Body      json.RawMessage
	Cron      string
	Origin    string
	Enabled   bool
	LastFired *time.Time
	NextFire  *time.Time
	CreatedAt time.Time
	UpdatedAt time.Time
}

// ScheduleDecl is one file-declared schedule (RELAY_SCHEDULES entry).
type ScheduleDecl struct {
	Name    string          `json:"name"`
	Handler string          `json:"handler"`
	Body    json.RawMessage `json:"body"`
	Cron    string          `json:"cron"`
	Enabled *bool           `json:"enabled"`
}

// cronField is one parsed cron field: the set of values that match.
type cronField struct {
	values map[int]bool
	star   bool // the field was a bare "*" (matters for dom/dow OR logic)
}

// cronSpec is a validated five-field schedule.
type cronSpec struct {
	min, hour, dom, month, dow cronField
}

var monthNames = map[string]int{
	"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6,
	"jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12,
}

var dowNames = map[string]int{
	"mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6, "sun": 0,
}

// parseCronField parses one field against [lo, hi]. Names maps
// case-insensitive names to values (nil when the field takes numbers
// only). A bad expression fails here — at write time — and never festers
// in the table.
func parseCronField(raw string, lo, hi int, names map[string]int) (cronField, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return cronField{}, fmt.Errorf("empty cron field")
	}
	lower := strings.ToLower(raw)
	if val, ok := names[lower]; ok && names != nil {
		return cronField{values: map[int]bool{val: true}}, nil
	}
	f := cronField{values: map[int]bool{}}
	if raw == "*" {
		f.star = true
		for i := lo; i <= hi; i++ {
			f.values[i] = true
		}
		return f, nil
	}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		step := 1
		base := part
		if idx := strings.Index(part, "/"); idx >= 0 {
			base = part[:idx]
			s, err := strconv.Atoi(part[idx+1:])
			if err != nil || s < 1 {
				return cronField{}, fmt.Errorf("bad step in %q", part)
			}
			step = s
		}
		var from, to int
		switch {
		case base == "" || base == "*":
			from, to = lo, hi
		default:
			if idx := strings.Index(base, "-"); idx >= 0 {
				a, err1 := fieldValue(base[:idx], names)
				b, err2 := fieldValue(base[idx+1:], names)
				if err1 != nil || err2 != nil {
					return cronField{}, fmt.Errorf("bad range %q", part)
				}
				from, to = a, b
			} else {
				v, err := fieldValue(base, names)
				if err != nil {
					return cronField{}, fmt.Errorf("bad value %q", part)
				}
				from, to = v, v
			}
		}
		if from < lo || to > hi || from > to {
			return cronField{}, fmt.Errorf("value out of range in %q (want %d-%d)", part, lo, hi)
		}
		for v := from; v <= to; v += step {
			f.values[v] = true
		}
	}
	if len(f.values) == 0 {
		return cronField{}, fmt.Errorf("field %q matches nothing", raw)
	}
	return f, nil
}

func fieldValue(raw string, names map[string]int) (int, error) {
	raw = strings.TrimSpace(raw)
	if names != nil {
		if v, ok := names[strings.ToLower(raw)]; ok {
			return v, nil
		}
	}
	return strconv.Atoi(raw)
}

// ParseCron validates a five-field cron expression. Bad expressions fail
// the call — they never reach the table.
func ParseCron(expr string) (cronSpec, error) {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return cronSpec{}, fmt.Errorf("bad cron %q: want 5 fields (min hour dom month dow), got %d", expr, len(fields))
	}
	var spec cronSpec
	var err error
	if spec.min, err = parseCronField(fields[0], 0, 59, nil); err != nil {
		return cronSpec{}, fmt.Errorf("bad cron %q: minute: %v", expr, err)
	}
	if spec.hour, err = parseCronField(fields[1], 0, 23, nil); err != nil {
		return cronSpec{}, fmt.Errorf("bad cron %q: hour: %v", expr, err)
	}
	if spec.dom, err = parseCronField(fields[2], 1, 31, nil); err != nil {
		return cronSpec{}, fmt.Errorf("bad cron %q: day-of-month: %v", expr, err)
	}
	if spec.month, err = parseCronField(fields[3], 1, 12, monthNames); err != nil {
		return cronSpec{}, fmt.Errorf("bad cron %q: month: %v", expr, err)
	}
	// Sunday is both 0 and 7 in cron; normalize 7 → 0.
	dow := fields[4]
	if dow == "7" {
		dow = "0"
	}
	if spec.dow, err = parseCronField(dow, 0, 6, dowNames); err != nil {
		return cronSpec{}, fmt.Errorf("bad cron %q: day-of-week: %v", expr, err)
	}
	if spec.dow.values[7] {
		delete(spec.dow.values, 7)
		spec.dow.values[0] = true
	}
	return spec, nil
}

// matches reports whether t fires under the spec. Minute, hour, and
// month must match; day-of-month and day-of-week follow standard cron
// OR semantics: when both are restricted, either matching fires; when
// one is "*", the other decides.
func (s cronSpec) matches(t time.Time) bool {
	if !s.min.values[t.Minute()] || !s.hour.values[t.Hour()] || !s.month.values[int(t.Month())] {
		return false
	}
	domMatch := s.dom.values[t.Day()]
	dowMatch := s.dow.values[int(t.Weekday())]
	switch {
	case s.dom.star && s.dow.star:
		return true
	case s.dom.star:
		return dowMatch
	case s.dow.star:
		return domMatch
	default:
		return domMatch || dowMatch
	}
}

// NextFire returns the first fire strictly after from. It scans forward
// minute by minute up to a year out — cron's domain is small and the
// sweep calls this once per schedule per fire, not per poll.
func (s cronSpec) NextFire(from time.Time) (time.Time, error) {
	t := from.Truncate(time.Minute).Add(time.Minute)
	limit := from.AddDate(1, 0, 0)
	for !t.After(limit) {
		if s.matches(t) {
			return t, nil
		}
		t = t.Add(time.Minute)
	}
	return time.Time{}, fmt.Errorf("no fire within a year of %s", from.Format(time.RFC3339))
}

// NextFireAfter validates expr and returns the next fire after from.
// Convenience for write paths that must reject bad exprs at write time.
func NextFireAfter(expr string, from time.Time) (time.Time, error) {
	spec, err := ParseCron(expr)
	if err != nil {
		return time.Time{}, err
	}
	return spec.NextFire(from)
}

// validateSchedule rejects what must never fester: empty names/handlers
// and bad cron expressions. Called on create AND update — an update that
// introduces a bad expression fails the call, it doesn't park a timer
// that will never fire.
func validateSchedule(name, handler, cron string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("relay.schedules: name is required")
	}
	if strings.TrimSpace(handler) == "" {
		return fmt.Errorf("relay.schedules: handler is required")
	}
	if _, err := ParseCron(cron); err != nil {
		return err
	}
	return nil
}

// parseFileSchedules parses RELAY_SCHEDULES: a JSON array of ScheduleDecl.
// Empty input means "no file-declared schedules" — converge then only
// prunes orphaned config rows and never touches api rows.
func parseFileSchedules(raw string) ([]ScheduleDecl, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var decls []ScheduleDecl
	if err := json.Unmarshal([]byte(raw), &decls); err != nil {
		return nil, fmt.Errorf("RELAY_SCHEDULES: malformed JSON: %w", err)
	}
	seen := map[string]bool{}
	for i, d := range decls {
		if strings.TrimSpace(d.Name) == "" {
			return nil, fmt.Errorf("RELAY_SCHEDULES[%d]: name is required", i)
		}
		if seen[d.Name] {
			return nil, fmt.Errorf("RELAY_SCHEDULES[%d]: duplicate name %q", i, d.Name)
		}
		seen[d.Name] = true
		if err := validateSchedule(d.Name, d.Handler, d.Cron); err != nil {
			return nil, fmt.Errorf("RELAY_SCHEDULES[%d] (%s): %v", i, d.Name, err)
		}
	}
	return decls, nil
}

// convergeFileSchedules reconciles file-declared schedules at startup.
// Declared names are upserted as origin=config (with next_fire computed
// from now); config-origin rows whose name disappeared are dropped;
// api-origin rows are never touched — API-created schedules survive
// restarts. Safe to re-run: matched by natural key (name).
func convergeFileSchedules(ctx context.Context, store Store, raw string) error {
	decls, err := parseFileSchedules(raw)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	want := map[string]bool{}
	for _, d := range decls {
		enabled := true
		if d.Enabled != nil {
			enabled = *d.Enabled
		}
		next, err := NextFireAfter(d.Cron, now)
		if err != nil {
			return fmt.Errorf("schedule %q: %v", d.Name, err)
		}
		body := d.Body
		if len(body) == 0 {
			body = json.RawMessage("{}")
		}
		if _, err := store.UpsertSchedule(ctx, Schedule{
			Name: d.Name, Handler: d.Handler, Body: body,
			Cron: d.Cron, Origin: OriginConfig, Enabled: enabled,
			NextFire: &next,
		}, now); err != nil {
			return fmt.Errorf("schedule %q: %v", d.Name, err)
		}
		want[d.Name] = true
	}
	existing, err := store.ListSchedules(ctx)
	if err != nil {
		return fmt.Errorf("converge: list: %v", err)
	}
	for _, s := range existing {
		if s.Origin == OriginConfig && !want[s.Name] {
			if _, err := store.DeleteSchedule(ctx, s.Name); err != nil {
				return fmt.Errorf("converge: delete %q: %v", s.Name, err)
			}
		}
	}
	return nil
}
