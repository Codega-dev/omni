// Package engine — dwell.go wires generic time-in-value reporting.
//
// Dwell answers "how long did rows rest in each value of this column"
// for ANY table + ANY discrete column, replayed from the audit trail
// (auditevents.before/after snapshots). It is the same LEAD/LAG period
// reconstruction every funnel needs, factored once: the column travels
// as an argument validated against the IR, never as hand SQL per use
// case. No DSL marker is required and none exists — the history the
// trail already holds is the whole input, so dwell over a column works
// retroactively the moment it is queried.
//
// Two generated fields per table (see schemaDwellFields, wired in
// queryFields alongside Aggregate/GroupedBy/Series):
//
//	<t>Dwell(column:, range:, filter:, values:) — per-value stock:
//	  live count plus dwell over the window (avg/p50/p90, current age).
//	<t>Flows(column:, range:, filter:, values:) — per-edge flow:
//	  every in-window from→to move plus the mean stay before it.
//
// Both take the table's own <T>Filter, so a dwell over a filtered
// population matches the list showing that population. The trail half
// of the scan compiles only the equality prefilters (top-level ANDed
// _eq/_in on scalar columns) into snapshot predicates — a row's event
// is kept when either snapshot side matches, the same involvement
// semantic the old ticket funnel used for kind. Richer predicates
// (ranges, LIKE, _or/_not) shape the live counts only; the query
// documents this rather than pretending otherwise.
//
// Tenant isolation rides the standard hooks: resolvers run
// BeforeList (permission authorize + @scoped GroupScope injection)
// exactly like Aggregate/GroupedBy, and the SQL builders take
// GroupScope as data — there is no hand-spelled scope predicate to
// drop. Cost is gated per query, not per schema: the range is required
// and capped at dwellMaxWindow, and the resolver bounds the statement
// with dwellQueryTimeout. The trail scan reads full history below the
// window end (pre-window entries pair the stays), so wide tables over
// wide windows are the expensive case; the cap and timeout are the
// guardrails.
package engine

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/graphql-go/graphql"

	"example.com/omni/gen/ir"
)

const (
	// dwellMaxWindow caps the [start, end) range of any dwell query.
	// Callers page wider questions. Mirrors the funnel precedent.
	dwellMaxWindow = 400 * 24 * time.Hour
	// dwellQueryTimeout bounds one dwell statement so a reporting
	// query cannot hold a connection. Mirrors the funnel precedent.
	dwellQueryTimeout = 15 * time.Second
)

// DwellQueryOpt is the resolver-built description of one dwell query:
// the window, the population (predicate + tenant scope), and the
// value selection. GroupScope nil means the table is unscoped (no
// tenant predicate anywhere); non-nil — even empty, which matches
// nothing — means scoped (default-deny flows from the hooks, not
// from this struct).
type DwellQueryOpt struct {
	Start, End time.Time
	// Predicate narrows the live population (counts, current age).
	// Its equality leaves additionally prefilter the trail scan
	// (see snapshotPrefilter); other leaves shape live rows only.
	Predicate *Predicate
	// PathFilters travel with Predicate for the live scans. The
	// trail scan ignores them (documented, not silent: only _eq/_in
	// on scalar columns compile to snapshot predicates).
	PathFilters []PathFilter
	// Values whitelists canonical value texts. Empty means every
	// value. NULL is not selectable and is always included when
	// live rows hold it.
	Values []string
	// GroupScope restricts both the live and the trail scans to
	// these group ids. Nil = unscoped table. Group-less trail rows
	// are never admitted: tickets are group-scoped.
	GroupScope []string
}

// DwellGroup is one value's stock: the live count plus what the trail
// says about rests in it. Value nil marks the NULL group (rows holding
// no value): it carries a live count but never dwell — nothing was
// entered, so there is nothing to average.
type DwellGroup struct {
	Value          *string
	Touched        int
	CountNow       int
	AvgSecs        *float64
	P50Secs        *float64
	P90Secs        *float64
	CurrentAvgSecs *float64
}

// DwellFlow is one in-window from→to edge: how many moves and the mean
// whole stay in the source before them. Endpoints are never NULL
// (entry/exit are inventory facts the counts carry, not flows).
type DwellFlow struct {
	From, To string
	Count    int
	AvgSecs  *float64
}

// DwellQuerier is the optional DataSource extension backing dwell.
// PgxSource implements it; test stubs that embed *stubSource add
// their own replay. Resolvers type-assert like SeriesQuerier and
// surface a clear "not supported" error otherwise.
type DwellQuerier interface {
	DwellGroups(ctx context.Context, t ir.TableDef, column string, opt DwellQueryOpt) ([]DwellGroup, error)
	DwellFlows(ctx context.Context, t ir.TableDef, column string, opt DwellQueryOpt) ([]DwellFlow, error)
}

// dwellableBases are the column types dwell accepts: discrete values
// with a small domain. Continuous, structural, and unindexable types
// (decimal, timestamptz, jsonb, ltree, vector, date, time) are
// rejected — averaging rests over a timestamp is nonsense, and the
// trail scan over them would be pure cost.
func dwellableBase(base string) bool {
	switch base {
	case "uuid", "enum", "text", "int", "bool":
		return true
	}
	return false
}

// DwellableColumns lists t's dwellable columns in DSL declaration
// order: non-hidden, non-PK scalars of discrete type. A primary key
// is excluded by construction — one group per row is not dwell, and
// its cardinality would punish the trail scan.
func DwellableColumns(t ir.TableDef) []string {
	var out []string
	for i := range t.Fields {
		f := &t.Fields[i]
		if f.Hidden || f.PrimaryKey {
			continue
		}
		if dwellableBase(f.Type.Base) {
			out = append(out, f.Name)
		}
	}
	return out
}

// ResolveDwellColumn validates a dwell column argument against the IR.
// The returned def authorises every later interpolation of the column
// name into SQL: builders must resolve first and interpolate only
// what resolved, so user strings never reach the statement.
func ResolveDwellColumn(t ir.TableDef, column string) (ir.FieldDef, error) {
	f, ok := t.FieldsByName[column]
	if !ok {
		return ir.FieldDef{}, fmt.Errorf("dwell: table %q has no column %q", t.Name, column)
	}
	if f.Hidden || f.PrimaryKey || !dwellableBase(f.Type.Base) {
		return ir.FieldDef{}, fmt.Errorf("dwell: column %q on %q is not dwellable (want a non-hidden, non-PK uuid/enum/text/int/bool)", column, t.Name)
	}
	return *f, nil
}

// ParseDwellRange validates a dwell window: half-open [start, end),
// capped at dwellMaxWindow so callers page instead of scanning the
// trail without bound.
func ParseDwellRange(start, end time.Time) (time.Time, time.Time, error) {
	if !end.After(start) {
		return time.Time{}, time.Time{}, fmt.Errorf("dwell: range end must be after start")
	}
	if end.Sub(start) > dwellMaxWindow {
		return time.Time{}, time.Time{}, fmt.Errorf("dwell: range exceeds %v — page it", dwellMaxWindow)
	}
	return start, end, nil
}

// dwellKey normalises a live or snapshot value to the canonical text
// the two sides merge on. Snapshots store uuids canonically
// (marshalSnapshot) and everything else as JSON text; the live side
// arrives as canonical strings from PgxSource (older wire shapes are
// still accepted for values that bypassed scanRows). Both collapse
// here: nil and "" are the NULL group, uuid shapes lowercase, scalars
// Sprint. The bool return reports NULL.
// DwellKey normalises a live or snapshot value to the canonical text
// the two halves of a dwell query merge on. Snapshots store uuids
// canonically (marshalSnapshot) and everything else as JSON text; the
// live side arrives as canonical strings from PgxSource (older wire
// shapes are still accepted for values that bypassed scanRows). Both
// collapse here: nil and "" are the NULL group, uuid shapes lowercase,
// scalars Sprint. The bool return reports NULL. Exported for
// hand-written compat shims (the ticket funnel) that merge engine dwell
// output with dimension data.
func DwellKey(v any) (string, bool) {
	switch x := v.(type) {
	case nil:
		return "", true
	case string:
		if x == "" {
			return "", true
		}
		return x, false
	case [16]byte:
		return uuid.UUID(x).String(), false
	case uuid.UUID:
		return x.String(), false
	case []byte:
		if id, err := uuid.FromBytes(x); err == nil {
			return id.String(), false
		}
		if len(x) == 0 {
			return "", true
		}
		return string(x), false
	case bool:
		if x {
			return "true", false
		}
		return "false", false
	}
	s := fmt.Sprint(v)
	if s == "" || s == "<nil>" {
		return "", true
	}
	return s, false
}

// dwellSnapshotText renders a predicate value the way the snapshot
// holds it: uuids canonically (snapshots lowercase them), everything
// else as text. Used for = ANY($N::text) comparisons against ->>
// extracts. col carries the column so text columns keep their case —
// only uuid values are normalised, never arbitrary strings.
func dwellSnapshotText(col ir.FieldDef, v any) string {
	s, _ := DwellKey(v)
	if col.Type.Base == "uuid" {
		if id, err := uuid.Parse(s); err == nil {
			return id.String()
		}
	}
	return s
}

// snapshotPrefilter compiles the trail-scopable slice of pred into
// snapshot predicates appended as args. Only top-level ANDed _eq/_in
// leaves on dwellable scalar columns translate: each becomes
// (before-side matches OR after-side matches), the involvement
// semantic — an update is kept when either image touches the
// population. Everything else (ranges, LIKE, _or/_not/_is_null,
// ltree/vector ops, unknown columns) is ignored for the trail and
// still shapes the live counts via the caller's full Predicate.
func snapshotPrefilter(args *[]any, pred *Predicate, t ir.TableDef) string {
	leaves := dwellPrefilterLeaves(pred)
	var frags []string
	for _, l := range leaves {
		col, ok := t.FieldsByName[l.Column]
		if !ok || col.Hidden || !dwellableBase(col.Type.Base) {
			continue
		}
		var vals []any
		switch l.Op {
		case OpEq:
			if l.Value == nil {
				continue
			}
			vals = []any{l.Value}
		case OpIn:
			raw, ok := l.Value.([]any)
			if !ok || len(raw) == 0 {
				continue
			}
			vals = raw
		default:
			continue
		}
		texts := make([]string, 0, len(vals))
		for _, v := range vals {
			if v == nil {
				continue
			}
			texts = append(texts, dwellSnapshotText(*col, v))
		}
		if len(texts) == 0 {
			continue
		}
		*args = append(*args, texts)
		ph := fmt.Sprintf("$%d", len(*args))
		acc := fmt.Sprintf("NULLIF(before->>'%s','')", col.Name)
		accTo := fmt.Sprintf("NULLIF(after->>'%s','')", col.Name)
		frags = append(frags, fmt.Sprintf("(%s = ANY(%s) OR %s = ANY(%s))", acc, ph, accTo, ph))
	}
	return strings.Join(frags, " AND ")
}

// dwellPrefilterLeaves flattens the top-level AND spine of pred into
// candidate leaves. Anything under _or/_not stays out — alternation
// and negation have no sound involvement reading over image pairs,
// so they shape live rows only.
func dwellPrefilterLeaves(pred *Predicate) []Predicate {
	if pred == nil {
		return nil
	}
	if pred.Op == OpAnd {
		var out []Predicate
		for i := range pred.Sub {
			out = append(out, dwellPrefilterLeaves(&pred.Sub[i])...)
		}
		return out
	}
	return []Predicate{*pred}
}

// ----- GraphQL surface -----

// buildDwellObjects creates the shared DwellGroup / DwellFlow output
// types. Built once per schema build and reused across every table's
// fields — rebuilding per table registers duplicate type names and
// the schema build fails (same rule as SeriesResult).
func (b *schemaBuilder) buildDwellObjects() (group, flow *graphql.Object) {
	group = graphql.NewObject(graphql.ObjectConfig{
		Name: "DwellGroup",
		Fields: graphql.Fields{
			"value":           &graphql.Field{Type: graphql.String, Description: "Canonical value text; null for the NULL group (rows holding no value)."},
			"countNow":        &graphql.Field{Type: graphql.NewNonNull(graphql.Int), Description: "Live rows holding this value now, under the same filter and scope."},
			"touchedInPeriod": &graphql.Field{Type: graphql.NewNonNull(graphql.Int), Description: "Distinct rows that rested in this value in-window."},
			"avgSecs":         &graphql.Field{Type: graphql.Float, Description: "Mean window-clipped rest in seconds; null when untouched."},
			"p50Secs":         &graphql.Field{Type: graphql.Float},
			"p90Secs":         &graphql.Field{Type: graphql.Float},
			"currentAvgSecs":  &graphql.Field{Type: graphql.Float, Description: "Mean seconds the current holders have rested here (since each one's last entry); null when unknown. Not windowed."},
		},
	})
	flow = graphql.NewObject(graphql.ObjectConfig{
		Name: "DwellFlow",
		Fields: graphql.Fields{
			"from":    &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
			"to":      &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
			"count":   &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
			"avgSecs": &graphql.Field{Type: graphql.Float, Description: "Mean whole stay in the source before the move (not clipped to the window); null when no stay is known."},
		},
	})
	return group, flow
}

// dwellColumnEnum returns the per-table column selector, cached per
// builder like the order enums. Values reuse UPPER(snake) naming so
// resolvers pass them straight to ResolveDwellColumn.
func (b *schemaBuilder) dwellColumnEnum(t ir.TableDef) *graphql.Enum {
	if existing, ok := b.dwellColumnEnums[t.Name]; ok {
		return existing
	}
	values := graphql.EnumValueConfigMap{}
	for _, c := range DwellableColumns(t) {
		values[stringUpper(c)] = &graphql.EnumValueConfig{Value: c}
	}
	en := graphql.NewEnum(graphql.EnumConfig{Name: t.Name + "DwellColumn", Values: values})
	b.dwellColumnEnums[t.Name] = en
	return en
}

// dwellValuesArg parses the optional values whitelist: canonical
// value texts selecting the domain. NULL is not selectable and is
// always included when live rows hold it.
func dwellValuesArg(v any) ([]string, error) {
	raw, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("dwell: values must be a list of strings")
	}
	var out []string
	for _, item := range raw {
		s, ok := item.(string)
		if !ok {
			return nil, fmt.Errorf("dwell: values must be a list of strings")
		}
		out = append(out, s)
	}
	return out, nil
}

// dwellRangeArg parses the required range argument (the shared
// SeriesRangeInput): half-open [start, end), capped.
func dwellRangeArg(v any) (time.Time, time.Time, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return time.Time{}, time.Time{}, fmt.Errorf("dwell: range is required")
	}
	start, ok := m["start"].(time.Time)
	if !ok {
		return time.Time{}, time.Time{}, fmt.Errorf("dwell: range.start is required")
	}
	end, ok := m["end"].(time.Time)
	if !ok {
		return time.Time{}, time.Time{}, fmt.Errorf("dwell: range.end is required")
	}
	return ParseDwellRange(start, end)
}

// dwellListOptions builds the live-scan options from the filter arg
// and runs the hook chain: permission authorize plus @scoped
// GroupScope injection. The same opt feeds GroupBy (counts) and the
// trail builder (scope + equality prefilter), so one filter shapes
// both halves and scope cannot be forgotten by a caller.
func (b *schemaBuilder) dwellListOptions(ctx context.Context, t ir.TableDef, args map[string]any) (ListOptions, error) {
	opt := listOptionsFromArgs(t, args)
	if err := b.hooks.RunBeforeList(ctx, t, &opt); err != nil {
		return opt, err
	}
	return opt, nil
}

// dwellField registers `<t>Dwell(column:, range:, filter:, values:)`.
// The resolver merges two halves: audit stats from DwellQuerier and
// live counts from the generated GroupBy, keyed by dwellKey. Either
// half may hold values the other lacks (pre-audit rows have counts
// but no dwell; deleted rows have dwell but no counts); the union is
// the answer, NULL group included, ordered NULL-last then by value
// for determinism.
func (b *schemaBuilder) dwellField(t ir.TableDef, groupObj *graphql.Object, rangeIn *graphql.InputObject) *graphql.Field {
	return &graphql.Field{
		Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(groupObj))),
		Args: graphql.FieldConfigArgument{
			"column": &graphql.ArgumentConfig{Type: graphql.NewNonNull(b.dwellColumnEnum(t))},
			"range":  &graphql.ArgumentConfig{Type: graphql.NewNonNull(rangeIn)},
			"filter": &graphql.ArgumentConfig{Type: b.filterInputs[t.Name]},
			"values": &graphql.ArgumentConfig{Type: graphql.NewList(graphql.NewNonNull(graphql.String))},
		},
		Resolve: func(p graphql.ResolveParams) (any, error) {
			column, _ := p.Args["column"].(string)
			if _, err := ResolveDwellColumn(t, column); err != nil {
				return nil, err
			}
			start, end, err := dwellRangeArg(p.Args["range"])
			if err != nil {
				return nil, err
			}
			var values []string
			if raw, ok := p.Args["values"]; ok && raw != nil {
				if values, err = dwellValuesArg(raw); err != nil {
					return nil, err
				}
			}
			lopt, err := b.dwellListOptions(p.Context, t, p.Args)
			if err != nil {
				return nil, err
			}
			if lopt.GroupScope != nil && len(lopt.GroupScope) == 0 {
				return []any{}, nil // scoped table, no membership: default-deny without touching the pool
			}
			dq, ok := b.ds.(DwellQuerier)
			if !ok {
				return nil, fmt.Errorf("data source does not support dwell queries (%s)", t.Name)
			}
			ctx, cancel := context.WithTimeout(p.Context, dwellQueryTimeout)
			defer cancel()
			dopt := DwellQueryOpt{
				Start: start, End: end,
				Predicate: lopt.Predicate, PathFilters: lopt.PathFilters,
				Values: values, GroupScope: lopt.GroupScope,
			}
			stats, err := dq.DwellGroups(ctx, t, column, dopt)
			if err != nil {
				return nil, err
			}
			counts, err := b.ds.GroupBy(ctx, t, []string{column}, nil, nil, lopt)
			if err != nil {
				return nil, err
			}
			return mergeDwellGroups(stats, counts, column, values), nil
		},
	}
}

// flowsField registers `<t>Flows(...)`: the audit-only edge half.
// No live merge — flows are trail facts.
func (b *schemaBuilder) flowsField(t ir.TableDef, flowObj *graphql.Object, rangeIn *graphql.InputObject) *graphql.Field {
	return &graphql.Field{
		Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(flowObj))),
		Args: graphql.FieldConfigArgument{
			"column": &graphql.ArgumentConfig{Type: graphql.NewNonNull(b.dwellColumnEnum(t))},
			"range":  &graphql.ArgumentConfig{Type: graphql.NewNonNull(rangeIn)},
			"filter": &graphql.ArgumentConfig{Type: b.filterInputs[t.Name]},
			"values": &graphql.ArgumentConfig{Type: graphql.NewList(graphql.NewNonNull(graphql.String))},
		},
		Resolve: func(p graphql.ResolveParams) (any, error) {
			column, _ := p.Args["column"].(string)
			if _, err := ResolveDwellColumn(t, column); err != nil {
				return nil, err
			}
			start, end, err := dwellRangeArg(p.Args["range"])
			if err != nil {
				return nil, err
			}
			var values []string
			if raw, ok := p.Args["values"]; ok && raw != nil {
				if values, err = dwellValuesArg(raw); err != nil {
					return nil, err
				}
			}
			lopt, err := b.dwellListOptions(p.Context, t, p.Args)
			if err != nil {
				return nil, err
			}
			if lopt.GroupScope != nil && len(lopt.GroupScope) == 0 {
				return []any{}, nil
			}
			dq, ok := b.ds.(DwellQuerier)
			if !ok {
				return nil, fmt.Errorf("data source does not support dwell queries (%s)", t.Name)
			}
			ctx, cancel := context.WithTimeout(p.Context, dwellQueryTimeout)
			defer cancel()
			flows, err := dq.DwellFlows(ctx, t, column, DwellQueryOpt{
				Start: start, End: end,
				Predicate: lopt.Predicate, PathFilters: lopt.PathFilters,
				Values: values, GroupScope: lopt.GroupScope,
			})
			if err != nil {
				return nil, err
			}
			out := make([]any, 0, len(flows))
			for _, f := range flows {
				out = append(out, map[string]any{
					"from": f.From, "to": f.To, "count": f.Count,
					"avgSecs": floatPtr(f.AvgSecs),
				})
			}
			return out, nil
		},
	}
}

// mergeDwellGroups unions audit stats with live GroupBy counts on the
// canonical value key. values, when non-empty, selects the domain —
// applied here so the live half matches the trail half's whitelist.
// The NULL group is synthesised whenever either half holds it. Order
// is NULL-last, then value ascending: deterministic for widgets.
func mergeDwellGroups(stats []DwellGroup, counts []map[string]any, column string, values []string) []any {
	type acc struct {
		value         *string
		touched       int
		hasStats      bool
		countNow      int
		avg, p50, p90 *float64
		age           *float64
	}
	byKey := map[string]*acc{}
	order := func(key string, isNull bool, val *string) *acc {
		a, ok := byKey[key]
		if !ok {
			var v *string
			if !isNull {
				c := key
				v = &c
			}
			_ = val
			a = &acc{value: v}
			byKey[key] = a
		}
		return a
	}
	for _, s := range stats {
		var key string
		if s.Value != nil {
			key = *s.Value
		}
		a := order(key, s.Value == nil, s.Value)
		a.touched = s.Touched
		a.hasStats = true
		a.avg, a.p50, a.p90, a.age = s.AvgSecs, s.P50Secs, s.P90Secs, s.CurrentAvgSecs
	}
	for _, row := range counts {
		key, isNull := DwellKey(row[column])
		a := order(key, isNull, nil)
		a.countNow = toInt(row["count"])
	}
	selected := func(key string, isNull bool) bool {
		if len(values) == 0 {
			return true
		}
		if isNull {
			// NULL is not a selectable value: a whitelisted domain
			// never carries the NULL group (the funnel's
			// unassignedCountNow is 0 under stateIds for the same
			// reason).
			return false
		}
		for _, v := range values {
			if v == key {
				return true
			}
		}
		return false
	}
	keys := make([]string, 0, len(byKey))
	hasNull := false
	for k := range byKey {
		a := byKey[k]
		isNull := a.value == nil
		if !selected(k, isNull) {
			continue
		}
		if isNull {
			hasNull = true
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]any, 0, len(keys)+1)
	for _, k := range keys {
		a := byKey[k]
		out = append(out, map[string]any{
			"value": a.value, "countNow": a.countNow, "touchedInPeriod": a.touched,
			"avgSecs": floatPtr(a.avg), "p50Secs": floatPtr(a.p50),
			"p90Secs": floatPtr(a.p90), "currentAvgSecs": floatPtr(a.age),
		})
	}
	if hasNull {
		a := byKey[""]
		out = append(out, map[string]any{
			"value": nil, "countNow": a.countNow, "touchedInPeriod": a.touched,
			"avgSecs": floatPtr(a.avg), "p50Secs": floatPtr(a.p50),
			"p90Secs": floatPtr(a.p90), "currentAvgSecs": floatPtr(a.age),
		})
	}
	return out
}

// floatPtr normalises an optional duration to GraphQL Float (nil =
// null). Accepts either *float64 form so both merge paths share it.
func floatPtr(f *float64) any {
	if f == nil {
		return nil
	}
	return *f
}
