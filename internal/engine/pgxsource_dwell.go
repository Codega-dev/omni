package engine

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"example.com/omni/gen/ir"
)

// pgxsource_dwell.go implements DwellQuerier on PgxSource: the audit
// replay behind every <t>Dwell / <t>Flows field. The SQL shape
// generalises the retired ticket-funnel statements to any table +
// discrete column:
//
//	stages: changes → LEAD pairing → window clip → agg, plus a
//	current-age lateral over the live table; FULL OUTER JOIN so
//	deleted rows (dwell, no age) and pre-window holders (age only
//	when the entry predates the trail… in practice both) survive.
//	flows: changes → LAG stay pairing → in-window moves, values
//	filtered after pairing so boundary moves keep exact endpoints.
//
// All names interpolated into the statement come from the IR via
// ResolveDwellColumn (table, column, pk) or dwellResourceType —
// never from user strings — exactly the closed allow-list rule
// buildSeriesSQL documents. Every user value (window bounds, scope,
// prefilters, value whitelist) flows through $N placeholders.
func (s *PgxSource) DwellGroups(ctx context.Context, t ir.TableDef, column string, opt DwellQueryOpt) ([]DwellGroup, error) {
	query, args, err := buildDwellStagesSQL(t, column, opt)
	if err != nil {
		return nil, err
	}
	rows, err := s.q.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("engine.PgxSource.DwellGroups %s.%s: %w", t.Name, column, err)
	}
	defer rows.Close()
	var out []DwellGroup
	for rows.Next() {
		var g DwellGroup
		var value string
		var touched int
		var avg, p50, p90, age sql.NullFloat64
		if err := rows.Scan(&value, &touched, &avg, &p50, &p90, &age); err != nil {
			return nil, fmt.Errorf("scan dwell group: %w", err)
		}
		v := value
		g.Value = &v
		g.Touched = touched
		g.AvgSecs = nullFloat64(avg)
		g.P50Secs = nullFloat64(p50)
		g.P90Secs = nullFloat64(p90)
		g.CurrentAvgSecs = nullFloat64(age)
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *PgxSource) DwellFlows(ctx context.Context, t ir.TableDef, column string, opt DwellQueryOpt) ([]DwellFlow, error) {
	query, args, err := buildDwellFlowsSQL(t, column, opt)
	if err != nil {
		return nil, err
	}
	rows, err := s.q.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("engine.PgxSource.DwellFlows %s.%s: %w", t.Name, column, err)
	}
	defer rows.Close()
	var out []DwellFlow
	for rows.Next() {
		var f DwellFlow
		var avg sql.NullFloat64
		if err := rows.Scan(&f.From, &f.To, &f.Count, &avg); err != nil {
			return nil, fmt.Errorf("scan dwell flow: %w", err)
		}
		f.AvgSecs = nullFloat64(avg)
		out = append(out, f)
	}
	return out, rows.Err()
}

func nullFloat64(f sql.NullFloat64) *float64 {
	if !f.Valid {
		return nil
	}
	v := f.Float64
	return &v
}

// dwellResourceType is the auditevents.resource_type for t's rows:
// the lowercased table name, the same value RegisterAuditHooks
// writes. Expanded ticket kinds read their own stream ('bugs',
// 'requirements', …); the Tickets anchor reads 'tickets'.
func dwellResourceType(t ir.TableDef) string { return strings.ToLower(t.Name) }

// dwellJSON extracts the canonical value text of column c from a
// snapshot side, mapping missing/empty to NULL so absent and empty
// compare equal on both sides of a change test.
func dwellJSON(side, c string) string {
	return fmt.Sprintf("NULLIF(%s->>'%s','')", side, c)
}

// appendTrailScope writes the tenant predicate for an auditevents
// scan. Nil scope (unscoped table) writes nothing. Non-nil writes a
// group match — an empty scope matches nothing, which is default-deny
// without a special case. Group-less trail rows are never admitted:
// tickets are group-scoped.
func appendTrailScope(b *strings.Builder, args *[]any, opt DwellQueryOpt) {
	if opt.GroupScope == nil {
		return
	}
	*args = append(*args, opt.GroupScope)
	ph := fmt.Sprintf("$%d", len(*args))
	b.WriteString(" AND (group_id::text = ANY(" + ph + ")")
	b.WriteString(")")
}

// appendTrailValues pins the changes CTE to the whitelisted values on
// either image side, so boundary periods keep exact endpoints. One
// placeholder serves both sides.
func appendTrailValues(b *strings.Builder, args *[]any, column string, values []string) {
	if len(values) == 0 {
		return
	}
	*args = append(*args, values)
	ph := fmt.Sprintf("$%d", len(*args))
	fmt.Fprintf(b, " AND (%s = ANY(%s) OR %s = ANY(%s))",
		dwellJSON("before", column), ph, dwellJSON("after", column), ph)
}

// liveWhereFragment renders the live-table WHERE body for the
// current-age scan from the caller's full filter: predicate, ltree
// shortcuts, tenant scope. It appends user values to args (so
// placeholder numbering stays continuous with the trail half) and
// returns the fragment including the leading " WHERE ", or "" when
// the filter contributes nothing. The table is aliased t and the
// lateral exposes only entered_at, so bare column names resolve to t
// exactly as in the unaliased builders.
func liveWhereFragment(args *[]any, opt DwellQueryOpt) string {
	var b strings.Builder
	wroteWhere := false
	if opt.Predicate != nil {
		b.WriteString(" WHERE ")
		wroteWhere = true
		emitPredicate(&b, args, opt.Predicate)
	}
	for _, pf := range opt.PathFilters {
		if wroteWhere {
			b.WriteString(" AND ")
		} else {
			b.WriteString(" WHERE ")
			wroteWhere = true
		}
		op := "<@"
		if pf.Op == PathAncestorOf {
			op = "@>"
		}
		fmt.Fprintf(&b, "%s %s $%d::ltree", pf.Column, op, len(*args)+1)
		*args = append(*args, pf.Path)
	}
	if opt.GroupScope != nil {
		if wroteWhere {
			b.WriteString(" AND ")
		} else {
			b.WriteString(" WHERE ")
			wroteWhere = true
		}
		fmt.Fprintf(&b, "group_id = ANY($%d)", len(*args)+1)
		*args = append(*args, opt.GroupScope)
	}
	return b.String()
}

// buildDwellStagesSQL derives one row per non-NULL value: dwell over
// [start, end) reconstructed from the trail plus the current holders'
// age. Periods come from LEAD over each row's ordered changes (a
// create/update opens a period at its to-image, the next change or a
// delete closes it); each period is clipped to the window before
// averaging. Denied attempts never move a row and are excluded.
// Age is how long current holders have rested: now minus each one's
// last audited entry into its present value — pre-trail rows have no
// entry and contribute counts (via the caller's GroupBy merge, not
// here) but no age. Unlike dwell it is not windowed.
func buildDwellStagesSQL(t ir.TableDef, column string, opt DwellQueryOpt) (string, []any, error) {
	if _, err := ResolveDwellColumn(t, column); err != nil {
		return "", nil, err
	}
	pk := PrimaryKeyColumn(t)
	if pk == "" {
		return "", nil, fmt.Errorf("dwell: table %q has no primary key", t.Name)
	}
	args := []any{opt.Start, opt.End}
	var b strings.Builder
	fromV, toV := dwellJSON("before", column), dwellJSON("after", column)
	fmt.Fprintf(&b, `WITH changes AS (
  SELECT resource_id AS rid, %s AS from_v, %s AS to_v, occurred_at
  FROM auditevents
  WHERE resource_type = '%s'
    AND action IN ('create', 'update', 'delete')
    AND result = 'ok'
    AND occurred_at < $2`, fromV, toV, dwellResourceType(t))
	appendTrailScope(&b, &args, opt)
	if pre := snapshotPrefilter(&args, opt.Predicate, t); pre != "" {
		b.WriteString(" AND " + pre)
	}
	fmt.Fprintf(&b, `
    AND COALESCE(before->>'%s','') IS DISTINCT FROM COALESCE(after->>'%s','')`, column, column)
	appendTrailValues(&b, &args, column, opt.Values)
	fmt.Fprintf(&b, `
),
ordered AS (
  SELECT rid, to_v AS v, occurred_at AS entered_at,
         LEAD(occurred_at) OVER (PARTITION BY rid ORDER BY occurred_at) AS exited_at
  FROM changes
),
overlap AS (
  SELECT rid, v,
         EXTRACT(EPOCH FROM (LEAST(COALESCE(exited_at, $2), $2) - GREATEST(entered_at, $1))) AS d
  FROM ordered
  WHERE v IS NOT NULL
    AND entered_at < $2
    AND COALESCE(exited_at, $2) > $1
),
agg AS (
  SELECT v,
         COUNT(DISTINCT rid)::int AS touched,
         AVG(d)::float8 AS avg_secs,
         (percentile_cont(0.5) WITHIN GROUP (ORDER BY d))::float8 AS p50_secs,
         (percentile_cont(0.9) WITHIN GROUP (ORDER BY d))::float8 AS p90_secs
  FROM overlap
  GROUP BY v
),
current_age AS (
  SELECT t.%s::text AS v,
         AVG(EXTRACT(EPOCH FROM now() - e.entered_at))::float8 AS age_secs
  FROM %s t
  CROSS JOIN LATERAL (
    SELECT MAX(ae.occurred_at) AS entered_at
    FROM auditevents ae
    WHERE ae.resource_type = '%s'
      AND ae.resource_id = t.%s::text
      AND ae.action IN ('create', 'update')
      AND ae.result = 'ok'
      AND NULLIF(ae.after->>'%s','') = t.%s::text
      AND COALESCE(ae.before->>'%s','') IS DISTINCT FROM COALESCE(ae.after->>'%s','')
  ) e`, column, SQLTableName(t), dwellResourceType(t), pk, column, column, column, column)
	// The live scan always constrains to non-NULL holders: NULL rows
	// have no trail entry and are synthesised by the caller from
	// GroupBy counts, never from this scan.
	if frag := liveWhereFragment(&args, opt); frag == "" {
		fmt.Fprintf(&b, " WHERE t.%s IS NOT NULL", column)
	} else {
		b.WriteString(frag)
		fmt.Fprintf(&b, " AND t.%s IS NOT NULL", column)
	}
	if len(opt.Values) > 0 {
		fmt.Fprintf(&b, " AND t.%s::text = ANY($%d)", column, len(args)+1)
		args = append(args, opt.Values)
	}
	fmt.Fprintf(&b, `
  GROUP BY t.%s::text
)
SELECT COALESCE(a.v, g.v) AS value,
       COALESCE(a.touched, 0) AS touched,
       a.avg_secs, a.p50_secs, a.p90_secs,
       g.age_secs
FROM agg a FULL OUTER JOIN current_age g ON a.v = g.v`, column)
	return b.String(), args, nil
}

// buildDwellFlowsSQL aggregates the same scoped changes the stages
// query sees into from→to move counts over [start, end): the flow
// half of the stock half. Creates (NULL from) and deletes (NULL to)
// are excluded, as are denied attempts. avg_secs is the mean whole
// stay in the source before the move — each move paired with the same
// row's previous change via LAG, unclipped: a move inside the window
// after a long rest reports the rest. The trail is read up to end
// with no lower bound so the entering change is found; the values
// whitelist applies after pairing, since the entering change may not
// match it.
func buildDwellFlowsSQL(t ir.TableDef, column string, opt DwellQueryOpt) (string, []any, error) {
	if _, err := ResolveDwellColumn(t, column); err != nil {
		return "", nil, err
	}
	if PrimaryKeyColumn(t) == "" {
		return "", nil, fmt.Errorf("dwell: table %q has no primary key", t.Name)
	}
	args := []any{opt.Start, opt.End}
	var b strings.Builder
	fromV, toV := dwellJSON("before", column), dwellJSON("after", column)
	fmt.Fprintf(&b, `WITH changes AS (
  SELECT resource_id AS rid, %s AS from_v, %s AS to_v, occurred_at
  FROM auditevents
  WHERE resource_type = '%s'
    AND action IN ('create', 'update', 'delete')
    AND result = 'ok'
    AND occurred_at < $2`, fromV, toV, dwellResourceType(t))
	appendTrailScope(&b, &args, opt)
	if pre := snapshotPrefilter(&args, opt.Predicate, t); pre != "" {
		b.WriteString(" AND " + pre)
	}
	fmt.Fprintf(&b, `
    AND COALESCE(before->>'%s','') IS DISTINCT FROM COALESCE(after->>'%s','')`, column, column)
	b.WriteString(`
),
moves AS (
  SELECT from_v, to_v, occurred_at,
         CASE WHEN LAG(to_v) OVER w = from_v
              THEN EXTRACT(EPOCH FROM occurred_at - LAG(occurred_at) OVER w)
         END AS stay_secs
  FROM changes
  WINDOW w AS (PARTITION BY rid ORDER BY occurred_at)
)
SELECT from_v, to_v, COUNT(*)::int AS n, AVG(stay_secs)::float8 AS avg_secs
FROM moves
WHERE occurred_at >= $1
  AND from_v IS NOT NULL
  AND to_v IS NOT NULL`)
	if len(opt.Values) > 0 {
		args = append(args, opt.Values)
		ph := fmt.Sprintf("$%d", len(args))
		fmt.Fprintf(&b, " AND (from_v = ANY(%s) OR to_v = ANY(%s))", ph, ph)
	}
	b.WriteString("\nGROUP BY 1, 2")
	return b.String(), args, nil
}
