package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/permissions"
)

const dwellFixtureDSL = `
table Groups {
  id uuid pk
}

table Widgets {
  id          uuid  pk  default(gen_random_uuid())
  group_id    uuid      ->Groups.id  filter
  status      text      filter
  priority    enum(low,high)  filter
  assignee_id uuid  ?   filter
  amount      int   ?   filter
  secret      text  ?   hidden
  cost        decimal  ?
  observed_at timestamptz  ?  sort
  data        jsonb  ?

  @scoped
  @timestamps
}
`

func dwellFixtureTable(t *testing.T) ir.TableDef {
	t.Helper()
	s := parseSchema(t, dwellFixtureDSL)
	return s.Tables["Widgets"]
}

// dwellAuditEvent is one trail row for the stub replay: snapshots
// carry canonical value texts (uuids lowercase), exactly what
// marshalSnapshot persists.
type dwellAuditEvent struct {
	rid    string
	group  *string
	action string
	result string
	at     time.Time
	before map[string]string
	after  map[string]string
}

func dwellStr(s string) *string { return &s }

func dwellTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

// dwellStub embeds the shared stubSource (live rows, GroupBy counts)
// and replays an audit fixture in Go with the builders' semantics:
// ordered per-row changes, LEAD pairing, window clipping,
// percentile interpolation, LAG stays, tenant scope, and the
// equality prefilter. SQL truth stays with the live-DB tests; this
// double covers wiring, merging, scope, and auth without a database.
type dwellStub struct {
	*stubSource
	audit      []dwellAuditEvent
	now        time.Time
	dwellCalls int
	lastOpt    DwellQueryOpt
}

func (s *dwellStub) clock() time.Time {
	if s.now.IsZero() {
		return time.Now().UTC()
	}
	return s.now
}

// dwellTrail filters the fixture to the events one query sees:
// resource stream, ok creates/updates/deletes below the window end,
// tenant scope, and the equality prefilter.
func (s *dwellStub) dwellTrail(t ir.TableDef, column string, opt DwellQueryOpt) []dwellAuditEvent {
	var out []dwellAuditEvent
	for _, e := range s.audit {
		if e.action != "create" && e.action != "update" && e.action != "delete" {
			continue
		}
		if e.result != "ok" {
			continue
		}
		if !e.at.Before(opt.End) {
			continue
		}
		if opt.GroupScope != nil {
			inScope := false
			for _, g := range opt.GroupScope {
				if e.group != nil && *e.group == g {
					inScope = true
					break
				}
			}
			if !inScope {
				continue
			}
		}
		if !evalDwellPrefilter(opt.Predicate, t, e.before, e.after) {
			continue
		}
		from, to := dwellSnapValue(e.before, column), dwellSnapValue(e.after, column)
		if from == to {
			continue
		}
		out = append(out, e)
	}
	return out
}

func dwellSnapValue(snap map[string]string, column string) string {
	if snap == nil {
		return ""
	}
	return snap[column] // missing or "" reads as NULL
}

func (s *dwellStub) DwellGroups(_ context.Context, t ir.TableDef, column string, opt DwellQueryOpt) ([]DwellGroup, error) {
	if _, err := ResolveDwellColumn(t, column); err != nil {
		return nil, err
	}
	if PrimaryKeyColumn(t) == "" {
		return nil, errNoPK(t)
	}
	s.dwellCalls++
	s.lastOpt = opt
	events := s.dwellTrail(t, column, opt)
	byRow := map[string][]dwellAuditEvent{}
	for _, e := range events {
		byRow[e.rid] = append(byRow[e.rid], e)
	}
	for rid := range byRow {
		evs := byRow[rid]
		sort.Slice(evs, func(i, j int) bool { return evs[i].at.Before(evs[j].at) })
		byRow[rid] = evs
	}
	type period struct {
		v   string
		rid string
		d   float64
	}
	var periods []period
	touched := map[string]map[string]bool{}
	for rid, evs := range byRow {
		for i, e := range evs {
			v := dwellSnapValue(e.after, column)
			if v == "" {
				continue // deletes close but never open a period
			}
			var exit time.Time
			hasExit := false
			if i+1 < len(evs) {
				exit, hasExit = evs[i+1].at, true
			}
			end := opt.End
			if hasExit && exit.Before(end) {
				end = exit
			}
			start := e.at
			if start.Before(opt.Start) {
				start = opt.Start
			}
			if !e.at.Before(opt.End) {
				continue
			}
			effExit := opt.End
			if hasExit {
				effExit = exit
			}
			if !effExit.After(opt.Start) {
				continue
			}
			d := end.Sub(start).Seconds()
			if d < 0 {
				continue
			}
			periods = append(periods, period{v: v, rid: rid, d: d})
			if touched[v] == nil {
				touched[v] = map[string]bool{}
			}
			touched[v][rid] = true
		}
	}
	byValue := map[string][]float64{}
	for _, p := range periods {
		byValue[p.v] = append(byValue[p.v], p.d)
	}
	// Current age: last entry per live holder, over live rows under
	// the caller's full predicate + scope.
	live := dwellStubLiveRows(s.rows[t.Name], t, opt)
	ages := map[string][]float64{}
	for _, row := range live {
		cur, isNull := DwellKey(row[column])
		if isNull {
			continue
		}
		var last *time.Time
		for _, e := range events {
			if e.rid != dwellRowID(row, t) {
				continue
			}
			if dwellSnapValue(e.after, column) != cur {
				continue
			}
			if dwellSnapValue(e.before, column) == cur {
				continue
			}
			at := e.at
			if last == nil || at.After(*last) {
				last = &at
			}
		}
		if last != nil {
			ages[cur] = append(ages[cur], s.clock().Sub(*last).Seconds())
		}
	}
	seen := map[string]bool{}
	var out []DwellGroup
	for v, ds := range byValue {
		seen[v] = true
		out = append(out, DwellGroup{
			Value: strptr(v), Touched: len(touched[v]),
			AvgSecs: fptr(avg(ds)), P50Secs: fptr(percentile(ds, 0.5)), P90Secs: fptr(percentile(ds, 0.9)),
			CurrentAvgSecs: fptrAvg(ages[v]),
		})
	}
	for v, as := range ages {
		if seen[v] {
			continue
		}
		for i := range out {
			if out[i].Value != nil && *out[i].Value == v {
				out[i].CurrentAvgSecs = fptrAvg(as)
			}
		}
	}
	return out, nil
}

func (s *dwellStub) DwellFlows(_ context.Context, t ir.TableDef, column string, opt DwellQueryOpt) ([]DwellFlow, error) {
	if _, err := ResolveDwellColumn(t, column); err != nil {
		return nil, err
	}
	s.dwellCalls++
	s.lastOpt = opt
	events := s.dwellTrail(t, column, opt)
	byRow := map[string][]dwellAuditEvent{}
	for _, e := range events {
		byRow[e.rid] = append(byRow[e.rid], e)
	}
	for rid := range byRow {
		evs := byRow[rid]
		sort.Slice(evs, func(i, j int) bool { return evs[i].at.Before(evs[j].at) })
		byRow[rid] = evs
	}
	type key struct{ from, to string }
	counts := map[key]int{}
	stayKey := map[key][]float64{}
	for _, evs := range byRow {
		for i, e := range evs {
			if e.at.Before(opt.Start) {
				continue
			}
			from, to := dwellSnapValue(e.before, column), dwellSnapValue(e.after, column)
			if from == "" || to == "" {
				continue
			}
			k := key{from, to}
			counts[k]++
			if i > 0 && dwellSnapValue(evs[i-1].after, column) == from {
				stayKey[k] = append(stayKey[k], e.at.Sub(evs[i-1].at).Seconds())
			}
		}
	}
	inValues := func(v string) bool {
		if len(opt.Values) == 0 {
			return true
		}
		for _, w := range opt.Values {
			if w == v {
				return true
			}
		}
		return false
	}
	var out []DwellFlow
	for k, n := range counts {
		if !inValues(k.from) && !inValues(k.to) {
			continue
		}
		out = append(out, DwellFlow{From: k.from, To: k.to, Count: n, AvgSecs: fptrAvg(stayKey[k])})
	}
	return out, nil
}

// dwellStubLiveRows applies the live half of a dwell opt to stub
// rows: full predicate, tenant scope, non-empty-membership short
// circuit left to the resolver (mirroring production, which never
// calls the source scoped-empty).
func dwellStubLiveRows(rows []map[string]any, t ir.TableDef, opt DwellQueryOpt) []map[string]any {
	var out []map[string]any
	for _, r := range rows {
		if opt.Predicate != nil && !stubEvalPredicate(opt.Predicate, r) {
			continue
		}
		if opt.GroupScope != nil {
			gid, _ := r["group_id"].(string)
			keep := false
			for _, g := range opt.GroupScope {
				if gid == g {
					keep = true
					break
				}
			}
			if !keep {
				continue
			}
		}
		out = append(out, r)
	}
	return out
}

func dwellRowID(row map[string]any, t ir.TableDef) string {
	pk := PrimaryKeyColumn(t)
	if s, ok := row[pk].(string); ok {
		return s
	}
	return ""
}

func errNoPK(t ir.TableDef) error {
	return fmt.Errorf("dwell: table %q has no primary key", t.Name)
}

func strptr(s string) *string { return &s }
func fptr(v float64) *float64 { return &v }
func fptrAvg(v []float64) *float64 {
	if len(v) == 0 {
		return nil
	}
	return fptr(avg(v))
}

func avg(v []float64) float64 {
	sum := 0.0
	for _, x := range v {
		sum += x
	}
	return sum / float64(len(v))
}

// percentile interpolates like percentile_cont: linear between
// closest ranks.
func percentile(sorted []float64, frac float64) float64 {
	cp := append([]float64(nil), sorted...)
	for i := range cp {
		for j := i + 1; j < len(cp); j++ {
			if cp[j] < cp[i] {
				cp[i], cp[j] = cp[j], cp[i]
			}
		}
	}
	if len(cp) == 1 {
		return cp[0]
	}
	rank := frac * float64(len(cp)-1)
	lo := int(math.Floor(rank))
	hi := int(math.Ceil(rank))
	if lo == hi {
		return cp[lo]
	}
	return cp[lo] + (cp[hi]-cp[lo])*(rank-float64(lo))
}

// evalDwellPrefilter mirrors snapshotPrefilter in Go for the stub:
// AND-spine _eq/_in leaves on eligible columns match when either
// image side holds the value; NULL never equals.
func evalDwellPrefilter(pred *Predicate, t ir.TableDef, before, after map[string]string) bool {
	for _, l := range dwellPrefilterLeaves(pred) {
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
		match := false
		for _, v := range vals {
			if v == nil {
				continue
			}
			w := dwellSnapshotText(*col, v)
			if dwellSnapNonNull(before, l.Column) == w || dwellSnapNonNull(after, l.Column) == w {
				match = true
				break
			}
		}
		if !match {
			return false
		}
	}
	return true
}

func dwellSnapNonNull(snap map[string]string, column string) string {
	if snap == nil {
		return "\x00"
	}
	v, ok := snap[column]
	if !ok || v == "" {
		return "\x00"
	}
	return v
}

// ----- validation -----

func TestDwellableColumns(t *testing.T) {
	d := dwellFixtureTable(t)
	got := DwellableColumns(d)
	want := []string{"group_id", "status", "priority", "assignee_id", "amount"}
	if len(got) != len(want) {
		t.Fatalf("DwellableColumns = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("DwellableColumns = %v, want %v", got, want)
		}
	}
}

func TestResolveDwellColumn(t *testing.T) {
	d := dwellFixtureTable(t)
	for _, col := range []string{"group_id", "status", "priority", "assignee_id", "amount"} {
		if _, err := ResolveDwellColumn(d, col); err != nil {
			t.Errorf("ResolveDwellColumn(%q): %v", col, err)
		}
	}
	for name, col := range map[string]string{
		"primary key":  "id",
		"decimal":      "cost",
		"timestamptz":  "observed_at",
		"jsonb":        "data",
		"hidden":       "secret",
		"missing":      "nope",
		"auto stamp":   "created_at",
		"auto stamp 2": "updated_at",
	} {
		if _, err := ResolveDwellColumn(d, col); err == nil {
			t.Errorf("ResolveDwellColumn(%q) = nil, want error (%s)", col, name)
		}
	}
}

func TestParseDwellRange(t *testing.T) {
	start := dwellTime("2026-08-01T00:00:00Z")
	end := dwellTime("2026-09-01T00:00:00Z")
	if _, _, err := ParseDwellRange(start, end); err != nil {
		t.Errorf("valid range: %v", err)
	}
	if _, _, err := ParseDwellRange(end, start); err == nil {
		t.Error("reversed range = nil, want error")
	}
	if _, _, err := ParseDwellRange(start, start); err == nil {
		t.Error("empty range = nil, want error")
	}
	if _, _, err := ParseDwellRange(start, start.Add(dwellMaxWindow+time.Hour)); err == nil {
		t.Error("over-cap range = nil, want error")
	}
	if _, _, err := ParseDwellRange(start, start.Add(dwellMaxWindow)); err != nil {
		t.Errorf("at-cap range: %v", err)
	}
}

func TestDwellKey(t *testing.T) {
	cases := []struct {
		in     any
		want   string
		isNull bool
	}{
		{nil, "", true},
		{"", "", true},
		{"open", "open", false},
		{[16]byte{0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x11}, "11111111-1111-1111-1111-111111111111", false},
		{3, "3", false},
		{int64(7), "7", false},
		{2.5, "2.5", false},
		{true, "true", false},
		{false, "false", false},
	}
	for _, c := range cases {
		got, isNull := DwellKey(c.in)
		if got != c.want || isNull != c.isNull {
			t.Errorf("DwellKey(%v) = (%q, %v), want (%q, %v)", c.in, got, isNull, c.want, c.isNull)
		}
	}
}

// ----- snapshot prefilter -----

func TestSnapshotPrefilter(t *testing.T) {
	d := dwellFixtureTable(t)
	eq := func(col string, v any) Predicate { return Predicate{Op: OpEq, Column: col, Value: v} }
	pred := &Predicate{Op: OpAnd, Sub: []Predicate{
		eq("priority", "high"),
		{Op: OpIn, Column: "status", Value: []any{"open", "doing"}},
		{Op: OpGt, Column: "amount", Value: 3},             // not compilable: shapes live rows only
		{Op: OpEq, Column: "cost", Value: 1.5},             // decimal: not dwellable, skipped
		{Op: OpEq, Column: "nope", Value: "x"},             // unknown column, skipped
		{Op: OpOr, Sub: []Predicate{eq("status", "open")}}, // alternation: live rows only
		{Op: OpIsNull, Column: "status", Value: true},      // null test: live rows only
	}}
	var args []any
	frag := snapshotPrefilter(&args, pred, d)
	if !strings.Contains(frag, "before->>'priority'") || !strings.Contains(frag, "after->>'priority'") {
		t.Errorf("missing priority sides in %q", frag)
	}
	if !strings.Contains(frag, "before->>'status'") || !strings.Contains(frag, "after->>'status'") {
		t.Errorf("missing status sides in %q", frag)
	}
	if strings.Contains(frag, "amount") || strings.Contains(frag, "cost") || strings.Contains(frag, "nope") {
		t.Errorf("uncompilable leaf leaked into %q", frag)
	}
	if strings.Count(frag, " AND ") != 1 {
		t.Errorf("want exactly 2 fragments joined once, got %q", frag)
	}
	if len(args) != 2 {
		t.Fatalf("args = %v, want [high] and [open doing]", args)
	}
	// Every placeholder in the fragment resolves to a supplied arg.
	for i := 1; i <= len(args); i++ {
		if !strings.Contains(frag, placeholder(i)) {
			t.Errorf("fragment %q never references $%d", frag, i)
		}
	}
	if snapshotPrefilter(&[]any{}, nil, d) != "" {
		t.Error("nil predicate must compile to empty")
	}
	// NULL values never match on the trail.
	if !evalDwellPrefilter(&Predicate{Op: OpEq, Column: "status", Value: nil}, d, map[string]string{"status": "open"}, nil) {
		t.Error("nil _eq must be skipped (matches everything by absence)")
	}
}

func placeholder(i int) string { return "$" + itoa(i) }

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}

// ----- SQL pins -----

func dwellStagesOpt() DwellQueryOpt {
	return DwellQueryOpt{
		Start: dwellTime("2026-08-01T00:00:00Z"), End: dwellTime("2026-09-01T00:00:00Z"),
		GroupScope: []string{"g1"},
	}
}

func assertPlaceholders(t *testing.T, sql string, args []any) {
	t.Helper()
	for i := 1; i <= len(args); i++ {
		ph := placeholder(i)
		idx := strings.Index(sql, ph)
		if idx < 0 {
			t.Errorf("SQL never references $%d (have %d args):\n%s", i, len(args), sql)
			continue
		}
		// $1 must not match only as the prefix of $10.
		after := sql[idx+len(ph):]
		if after != "" && after[0] >= '0' && after[0] <= '9' {
			if !strings.Contains(sql[idx+1:], ph+" ") && !strings.Contains(sql[idx+1:], ph+")") &&
				!strings.Contains(sql[idx+1:], ph+",") && !strings.Contains(sql[idx+1:], ph+"\n") {
				t.Errorf("SQL references $%d only as a prefix:\n%s", i, sql)
			}
		}
	}
}

func TestBuildDwellStagesSQL_Pins(t *testing.T) {
	d := dwellFixtureTable(t)
	opt := dwellStagesOpt()
	opt.Predicate = &Predicate{Op: OpEq, Column: "priority", Value: "high"}
	opt.Values = []string{"open", "doing"}
	sql, args, err := buildDwellStagesSQL(d, "status", opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	for _, want := range []string{
		"resource_type = 'widgets'",
		"action IN ('create', 'update', 'delete')",
		"result = 'ok'",
		"LEAD(occurred_at) OVER (PARTITION BY rid ORDER BY occurred_at)",
		"percentile_cont(0.5)", "percentile_cont(0.9)",
		"COUNT(DISTINCT rid)::int AS touched",
		"group_id::text = ANY(",                     // trail tenant pin
		"group_id = ANY(",                           // live tenant pin
		"before->>'priority'", "after->>'priority'", // snapshot prefilter
		"before->>'status'", "after->>'status'", // values whitelist, both sides
		"IS DISTINCT FROM",         // change detection
		"resource_id = t.id::text", // lateral join on the PK
		"t.status IS NOT NULL",     // NULL holders synthesised by the caller
		"FULL OUTER JOIN",          // deleted rows keep dwell without age
		"FROM widgets t",           // live scan over the table
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("missing %q in:\n%s", want, sql)
		}
	}
	if strings.Contains(sql, "OR group_id IS NULL") {
		t.Error("non-admin build must not admit group-less trail rows")
	}
	if args[0] != opt.Start || args[1] != opt.End {
		t.Errorf("args[0:2] = %v, want the window bounds first", args[:2])
	}
	assertPlaceholders(t, sql, args)
}

// TestBuildDwellStagesSQL_UnscopedOmitsTenantPredicate: a scoped build
// never admits group-less trail rows (the toggle is gone; exclusion is
// unconditional), and an unscoped table mentions no group_id at all.
func TestBuildDwellStagesSQL_UnscopedOmitsTenantPredicate(t *testing.T) {
	d := dwellFixtureTable(t)
	opt := dwellStagesOpt()
	sql, args, err := buildDwellStagesSQL(d, "status", opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if strings.Contains(sql, "OR group_id IS NULL") {
		t.Errorf("scoped build must never admit group-less trail rows:\n%s", sql)
	}
	assertPlaceholders(t, sql, args)

	// Unscoped table, empty filter: no WHERE on either half except the
	// non-NULL holder guard.
	plain := ir.TableDef{Name: "Events", Fields: []ir.FieldDef{
		{Name: "id", Type: ir.FieldType{Base: "uuid"}, PrimaryKey: true},
		{Name: "status", Type: ir.FieldType{Base: "text"}},
	}}
	plain.FieldsByName = map[string]*ir.FieldDef{"id": &plain.Fields[0], "status": &plain.Fields[1]}
	sql2, args2, err := buildDwellStagesSQL(plain, "status", DwellQueryOpt{
		Start: dwellTime("2026-08-01T00:00:00Z"), End: dwellTime("2026-09-01T00:00:00Z"),
	})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if strings.Contains(sql2, "group_id") {
		t.Errorf("unscoped build must not mention group_id:\n%s", sql2)
	}
	if !strings.Contains(sql2, "WHERE t.status IS NOT NULL") {
		t.Errorf("holder guard must open the live WHERE:\n%s", sql2)
	}
	assertPlaceholders(t, sql2, args2)
}

func TestBuildDwellStagesSQL_Errors(t *testing.T) {
	d := dwellFixtureTable(t)
	if _, _, err := buildDwellStagesSQL(d, "cost", dwellStagesOpt()); err == nil {
		t.Error("decimal column = nil, want error")
	}
	if _, _, err := buildDwellStagesSQL(d, "nope", dwellStagesOpt()); err == nil {
		t.Error("unknown column = nil, want error")
	}
	noPK := ir.TableDef{Name: "NoPK", Fields: []ir.FieldDef{{Name: "status", Type: ir.FieldType{Base: "text"}}}}
	noPK.FieldsByName = map[string]*ir.FieldDef{"status": &noPK.Fields[0]}
	if _, _, err := buildDwellStagesSQL(noPK, "status", dwellStagesOpt()); err == nil {
		t.Error("PK-less table = nil, want error (resource join needs it)")
	}
}

func TestBuildDwellFlowsSQL_Pins(t *testing.T) {
	d := dwellFixtureTable(t)
	opt := dwellStagesOpt()
	opt.Values = []string{"open"}
	sql, args, err := buildDwellFlowsSQL(d, "status", opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	for _, want := range []string{
		"resource_type = 'widgets'",
		"LAG(to_v) OVER w = from_v",
		"WINDOW w AS (PARTITION BY rid ORDER BY occurred_at)",
		"WHERE occurred_at >= $1", // in-window moves only; history below stays readable for pairing
		"from_v IS NOT NULL",
		"to_v IS NOT NULL",
		"group_id::text = ANY(",
		"(from_v = ANY(", "OR to_v = ANY(", // whitelist after pairing: boundary moves keep endpoints
		"GROUP BY 1, 2",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("missing %q in:\n%s", want, sql)
		}
	}
	assertPlaceholders(t, sql, args)

	sql2, _, err := buildDwellFlowsSQL(d, "status", dwellStagesOpt())
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if strings.Contains(sql2, "from_v = ANY") || strings.Contains(sql2, "to_v = ANY") {
		t.Errorf("values-free build must carry no whitelist:\n%s", sql2)
	}
}

// ----- merge -----

func TestMergeDwellGroups(t *testing.T) {
	stats := []DwellGroup{
		{Value: strptr("doing"), Touched: 2, AvgSecs: fptr(10)},
		{Value: strptr("open"), Touched: 1, AvgSecs: fptr(20), CurrentAvgSecs: fptr(30)},
		{Value: strptr("gone"), Touched: 1}, // deleted rows: dwell, no live count
	}
	counts := []map[string]any{
		{"status": "doing", "count": 1},
		{"status": "open", "count": 0},
		{"status": "fresh", "count": 3}, // pre-trail rows: counts, no dwell
		{"status": nil, "count": 2},     // NULL group, synthesised last
	}
	out := mergeDwellGroups(stats, counts, "status", nil)
	if len(out) != 5 {
		t.Fatalf("merged = %d groups, want 5", len(out))
	}
	byVal := map[string]map[string]any{}
	var nullSeen bool
	for _, raw := range out {
		m, _ := raw.(map[string]any)
		if m["value"] == nil {
			nullSeen = true
			if m["countNow"] != 2 || m["touchedInPeriod"] != 0 {
				t.Errorf("null group = %v; want count 2 touched 0", m)
			}
			continue
		}
		byVal[*(m["value"].(*string))] = m
	}
	// Deterministic order: values ascending, NULL last.
	first, _ := out[0].(map[string]any)
	if *(first["value"].(*string)) != "doing" {
		t.Errorf("first group = %v, want doing (ascending)", first["value"])
	}
	if byVal["doing"]["countNow"] != 1 || byVal["doing"]["touchedInPeriod"] != 2 || byVal["doing"]["avgSecs"] != 10.0 {
		t.Errorf("doing = %v", byVal["doing"])
	}
	if byVal["gone"]["countNow"] != 0 {
		t.Errorf("gone countNow = %v, want 0", byVal["gone"]["countNow"])
	}
	if byVal["fresh"]["touchedInPeriod"] != 0 || byVal["fresh"]["avgSecs"] != nil {
		t.Errorf("fresh = %v; want touched 0, null dwell", byVal["fresh"])
	}
	if !nullSeen {
		t.Error("NULL group missing")
	}
	// Values whitelist selects the domain on both halves.
	out2 := mergeDwellGroups(stats, counts, "status", []string{"open"})
	if len(out2) != 1 {
		t.Fatalf("filtered = %d groups, want 1 (open; NULL never selected)", len(out2))
	}
}

// ----- GraphQL through the stub replay -----

const dwellWindowArgs = `range: {start: "2026-08-01T00:00:00Z", end: "2026-09-01T00:00:00Z"}`

// newDwellFixture seeds live rows plus a trail exercising every dwell
// edge: pre-window entry, re-entry is covered by w1's two moves,
// deletes (w5), denied attempts, cross-group rows, group-less rows,
// and a NULL-status live row with no history.
func newDwellFixture(t *testing.T) *dwellStub {
	t.Helper()
	g1, g2 := "g1", "g2"
	snap := func(status, priority string) map[string]string {
		return map[string]string{"status": status, "priority": priority}
	}
	stub := &dwellStub{
		stubSource: &stubSource{rows: map[string][]map[string]any{
			"Widgets": {
				{"id": "w1", "group_id": g1, "status": "done", "priority": "high", "assignee_id": "a1", "amount": 5},
				{"id": "w2", "group_id": g1, "status": "doing", "priority": "low", "assignee_id": "a2", "amount": 3},
				{"id": "w3", "group_id": g1, "status": nil, "priority": "high"},
				{"id": "w4", "group_id": g2, "status": "doing", "priority": "high"},
			},
		}},
		now: dwellTime("2026-09-01T00:00:00Z"),
		audit: []dwellAuditEvent{
			{rid: "w1", group: &g1, action: "create", result: "ok", at: dwellTime("2026-08-01T00:00:00Z"), after: snap("open", "high")},
			{rid: "w1", group: &g1, action: "update", result: "ok", at: dwellTime("2026-08-03T00:00:00Z"), before: snap("open", "high"), after: snap("doing", "high")},
			{rid: "w1", group: &g1, action: "update", result: "ok", at: dwellTime("2026-08-05T00:00:00Z"), before: snap("doing", "high"), after: snap("done", "high")},
			{rid: "w1", group: &g1, action: "update", result: "denied", at: dwellTime("2026-08-06T00:00:00Z"), before: snap("done", "high"), after: snap("open", "high")},
			{rid: "w2", group: &g1, action: "create", result: "ok", at: dwellTime("2026-07-20T00:00:00Z"), after: snap("open", "low")},
			{rid: "w2", group: &g1, action: "update", result: "ok", at: dwellTime("2026-08-10T00:00:00Z"), before: snap("open", "low"), after: snap("doing", "low")},
			{rid: "w4", group: &g2, action: "create", result: "ok", at: dwellTime("2026-08-02T00:00:00Z"), after: snap("open", "high")},
			{rid: "w4", group: &g2, action: "update", result: "ok", at: dwellTime("2026-08-04T00:00:00Z"), before: snap("open", "high"), after: snap("doing", "high")},
			{rid: "w5", group: &g1, action: "create", result: "ok", at: dwellTime("2026-08-03T00:00:00Z"), after: snap("open", "low")},
			{rid: "w5", group: &g1, action: "delete", result: "ok", at: dwellTime("2026-08-05T00:00:00Z"), before: snap("open", "low")},
			{rid: "wx", group: nil, action: "create", result: "ok", at: dwellTime("2026-08-03T00:00:00Z"), after: snap("open", "high")},
			{rid: "wx", group: nil, action: "update", result: "ok", at: dwellTime("2026-08-04T00:00:00Z"), before: snap("open", "high"), after: snap("doing", "high")},
		},
	}
	return stub
}

func newDwellSchema(t *testing.T, src *dwellStub, hooks *Hooks) graphql.Schema {
	t.Helper()
	s := parseSchema(t, dwellFixtureDSL)
	if hooks == nil {
		hooks = NewHooks()
	}
	RegisterBuiltinHooks(s, src, hooks)
	sch, err := BuildGraphQLSchema(s, src, nil, hooks)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	return sch
}

type dwellWireGroup struct {
	Value          *string  `json:"value"`
	CountNow       int      `json:"countNow"`
	Touched        int      `json:"touchedInPeriod"`
	AvgSecs        *float64 `json:"avgSecs"`
	P50Secs        *float64 `json:"p50Secs"`
	P90Secs        *float64 `json:"p90Secs"`
	CurrentAvgSecs *float64 `json:"currentAvgSecs"`
}

func queryDwellGroups(t *testing.T, sch graphql.Schema, ctx context.Context, args string) []dwellWireGroup {
	t.Helper()
	req := `{ widgetsDwell(column: STATUS, ` + args + `) { value countNow touchedInPeriod avgSecs p50Secs p90Secs currentAvgSecs } }`
	res := graphql.Do(graphql.Params{Schema: sch, RequestString: req, Context: ctx})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v\nrequest: %s", res.Errors, req)
	}
	data, _ := json.Marshal(res.Data)
	var out struct {
		WidgetsDwell []dwellWireGroup `json:"widgetsDwell"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("decode: %v\ndata: %s", err, data)
	}
	return out.WidgetsDwell
}

func dwellGroupByValue(t *testing.T, groups []dwellWireGroup, want *string) dwellWireGroup {
	t.Helper()
	for _, g := range groups {
		if (g.Value == nil && want == nil) || (g.Value != nil && want != nil && *g.Value == *want) {
			return g
		}
	}
	t.Fatalf("no group %v in %+v", strOrNull(want), groups)
	return dwellWireGroup{}
}

func strOrNull(s *string) string {
	if s == nil {
		return "<null>"
	}
	return *s
}

func mustApprox(t *testing.T, what string, got *float64, want float64) {
	t.Helper()
	if got == nil {
		t.Errorf("%s = null, want %v", what, want)
		return
	}
	if math.Abs(*got-want) > 0.5 {
		t.Errorf("%s = %v, want %v", what, *got, want)
	}
}

const daySecs = 86400.0

func TestDwellGraphQL_Groups(t *testing.T) {
	src := newDwellFixture(t)
	hooks := NewHooks()
	s := parseSchema(t, dwellFixtureDSL)
	RegisterBuiltinHooks(s, src, hooks)
	RegisterScopedHooks(s, hooks, func(context.Context) (GroupSet, error) { return GroupSet{Direct: []string{"g1"}, Visible: []string{"g1"}}, nil })
	sch, err := BuildGraphQLSchema(s, src, nil, hooks)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	groups := queryDwellGroups(t, sch, context.Background(), dwellWindowArgs)
	if len(groups) != 4 {
		t.Fatalf("groups = %+v, want 4 (doing, done, open + NULL)", groups)
	}
	open := dwellGroupByValue(t, groups, dwellStr("open"))
	if open.Touched != 3 || open.CountNow != 0 {
		t.Errorf("open = %+v; want touched 3 count 0 (w1, w2, w5; none live)", open)
	}
	// Periods: w1 2d, w2 9d clipped, w5 2d.
	mustApprox(t, "open avg", open.AvgSecs, 374400)
	mustApprox(t, "open p50", open.P50Secs, 172800)
	mustApprox(t, "open p90", open.P90Secs, 656640)
	if open.CurrentAvgSecs != nil {
		t.Errorf("open age = %v, want null (no live holders)", *open.CurrentAvgSecs)
	}
	doing := dwellGroupByValue(t, groups, dwellStr("doing"))
	if doing.Touched != 2 || doing.CountNow != 1 {
		t.Errorf("doing = %+v; want touched 2 count 1", doing)
	}
	mustApprox(t, "doing avg", doing.AvgSecs, 1036800)
	mustApprox(t, "doing age", doing.CurrentAvgSecs, 22*daySecs) // w2 in since 8-10
	done := dwellGroupByValue(t, groups, dwellStr("done"))
	if done.Touched != 1 || done.CountNow != 1 {
		t.Errorf("done = %+v; want touched 1 count 1", done)
	}
	mustApprox(t, "done avg", done.AvgSecs, 27*daySecs)
	mustApprox(t, "done age", done.CurrentAvgSecs, 27*daySecs) // w1 in since 8-05
	nullG := dwellGroupByValue(t, groups, nil)
	if nullG.CountNow != 1 || nullG.Touched != 0 || nullG.AvgSecs != nil {
		t.Errorf("null = %+v; want count 1, no dwell", nullG)
	}
	// NULL sorts last.
	if groups[len(groups)-1].Value != nil {
		t.Errorf("last group = %+v, want the NULL group", groups[len(groups)-1])
	}
	// The denied move changed nothing: no open period after 8-06, no
	// doing→open flow. (Flows asserted below.)
}

func TestDwellGraphQL_ValuesFilter(t *testing.T) {
	src := newDwellFixture(t)
	sch := newDwellSchema(t, src, nil)
	groups := queryDwellGroups(t, sch, context.Background(), dwellWindowArgs+` values: ["doing"]`)
	if len(groups) != 1 || groups[0].Value == nil || *groups[0].Value != "doing" {
		t.Fatalf("groups = %+v, want [doing] (NULL never selected)", groups)
	}
	if groups[0].Touched != 4 {
		// Unscoped build: w1, w2, w4 (other group), plus wx.
		t.Errorf("doing touched = %d, want 4", groups[0].Touched)
	}
}

func TestDwellGraphQL_FilterShapesBothHalves(t *testing.T) {
	src := newDwellFixture(t)
	sch := newDwellSchema(t, src, nil)
	// priority=high: the trail prefilter drops the low rows (w2, w5);
	// the live counts drop them too. Unscoped build, so the other
	// group's high row (w4) and the group-less wx stay visible on both
	// halves — the filter, not the scope, is what this test moves.
	groups := queryDwellGroups(t, sch, context.Background(),
		dwellWindowArgs+` filter: {priority: {_eq: high}}`)
	byVal := map[string]dwellWireGroup{}
	for _, g := range groups {
		if g.Value != nil {
			byVal[*g.Value] = g
		}
	}
	if byVal["open"].Touched != 3 {
		t.Errorf("open touched = %d, want 3 (w1, w4, wx)", byVal["open"].Touched)
	}
	if byVal["doing"].Touched != 3 || byVal["doing"].CountNow != 1 {
		t.Errorf("doing = %+v; want touched 3 (w1, w4, wx) count 1 (w4 live)", byVal["doing"])
	}
	if byVal["done"].Touched != 1 || byVal["done"].CountNow != 1 {
		t.Errorf("done = %+v; want touched 1 count 1", byVal["done"])
	}
	mustApprox(t, "done avg", byVal["done"].AvgSecs, 27*daySecs)
}

func TestDwellGraphQL_Flows(t *testing.T) {
	src := newDwellFixture(t)
	sch := newDwellSchema(t, src, nil)
	req := `{ widgetsFlows(column: STATUS, ` + dwellWindowArgs + `) { from to count avgSecs } }`
	res := graphql.Do(graphql.Params{Schema: sch, RequestString: req, Context: context.Background()})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	data, _ := json.Marshal(res.Data)
	var out struct {
		WidgetsFlows []struct {
			From    string   `json:"from"`
			To      string   `json:"to"`
			Count   int      `json:"count"`
			AvgSecs *float64 `json:"avgSecs"`
		} `json:"widgetsFlows"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	byEdge := map[[2]string]struct {
		n   int
		avg *float64
	}{}
	for _, f := range out.WidgetsFlows {
		byEdge[[2]string{f.From, f.To}] = struct {
			n   int
			avg *float64
		}{f.Count, f.AvgSecs}
	}
	// Unscoped: w1, w2, w4 (g2), wx open→doing; w1 doing→done.
	if byEdge[[2]string{"open", "doing"}].n != 4 {
		t.Errorf("open→doing = %+v, want count 4", byEdge[[2]string{"open", "doing"}])
	}
	// Whole stays: w1 2d, w2 21d (pre-window entry), w4 2d, wx 1d.
	mustApprox(t, "open→doing avg", byEdge[[2]string{"open", "doing"}].avg, 26*daySecs/4)
	if byEdge[[2]string{"doing", "done"}].n != 1 {
		t.Errorf("doing→done = %+v, want count 1", byEdge[[2]string{"doing", "done"}])
	}
	mustApprox(t, "doing→done avg", byEdge[[2]string{"doing", "done"}].avg, 2*daySecs)
	if len(byEdge) != 2 {
		t.Errorf("edges = %v, want exactly open→doing and doing→done (creates, deletes, denied excluded)", byEdge)
	}
}

func TestDwellGraphQL_ScopedEmptySeesNothing(t *testing.T) {
	src := newDwellFixture(t)
	hooks := NewHooks()
	s := parseSchema(t, dwellFixtureDSL)
	RegisterBuiltinHooks(s, src, hooks)
	// No membership: default-deny must short-circuit before the source.
	RegisterScopedHooks(s, hooks, func(context.Context) (GroupSet, error) { return GroupSet{Direct: []string{}, Visible: []string{}}, nil })
	sch, err := BuildGraphQLSchema(s, src, nil, hooks)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	groups := queryDwellGroups(t, sch, context.Background(), dwellWindowArgs)
	if len(groups) != 0 {
		t.Errorf("groups = %+v, want empty (no membership, no query)", groups)
	}
	if src.dwellCalls != 0 {
		t.Errorf("dwell calls = %d, want 0 (short-circuit before the source)", src.dwellCalls)
	}
}

func TestDwellGraphQL_GroupLessHistoryExcluded(t *testing.T) {
	src := newDwellFixture(t)
	hooks := NewHooks()
	s := parseSchema(t, dwellFixtureDSL)
	RegisterBuiltinHooks(s, src, hooks)
	RegisterScopedHooks(s, hooks, func(context.Context) (GroupSet, error) { return GroupSet{Direct: []string{"g1"}, Visible: []string{"g1"}}, nil })
	sch, err := BuildGraphQLSchema(s, src, nil, hooks)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	opCtx := operatorCtx()
	groups := queryDwellGroups(t, sch, opCtx, dwellWindowArgs)
	open := dwellGroupByValue(t, groups, dwellStr("open"))
	// g1's three only: the group-less wx (1d) is excluded for every caller.
	if open.Touched != 3 {
		t.Errorf("open touched = %d, want 3 (group-less history excluded)", open.Touched)
	}
	if len(src.lastOpt.GroupScope) != 1 || src.lastOpt.GroupScope[0] != "g1" {
		t.Errorf("dwell GroupScope = %v, want [g1] (hooks injected it)", src.lastOpt.GroupScope)
	}
}

func TestDwellGraphQL_PermissionDenied(t *testing.T) {
	src := newDwellFixture(t)
	hooks := NewHooks()
	s := parseSchema(t, dwellFixtureDSL)
	RegisterBuiltinHooks(s, src, hooks)
	deny := permissions.New(func(context.Context, permissions.Query) ([]permissions.Rule, error) {
		return nil, nil
	})
	RegisterPermissionHooks(hooks, deny, nil, nil, nil, ir.Schema{})
	sch, err := BuildGraphQLSchema(s, src, nil, hooks)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	res := graphql.Do(graphql.Params{
		Schema:        sch,
		RequestString: `{ widgetsDwell(column: STATUS, ` + dwellWindowArgs + `) { value } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) == 0 {
		t.Fatal("expected permission denial, got none")
	}
	if src.dwellCalls != 0 {
		t.Errorf("dwell calls = %d, want 0 (denial precedes the source)", src.dwellCalls)
	}
}

func TestDwellGraphQL_Errors(t *testing.T) {
	src := newDwellFixture(t)
	sch := newDwellSchema(t, src, nil)
	for name, req := range map[string]string{
		// An unknown column never reaches the resolver: the per-table
		// enum rejects it at parse time.
		"unknown column": `{ widgetsDwell(column: NOPE, ` + dwellWindowArgs + `) { value } }`,
		"reversed range": `{ widgetsDwell(column: STATUS, range: {start: "2026-09-01T00:00:00Z", end: "2026-08-01T00:00:00Z"}) { value } }`,
		"over-cap range": `{ widgetsDwell(column: STATUS, range: {start: "2020-01-01T00:00:00Z", end: "2026-09-01T00:00:00Z"}) { value } }`,
	} {
		res := graphql.Do(graphql.Params{Schema: sch, RequestString: req, Context: context.Background()})
		if len(res.Errors) == 0 {
			t.Errorf("%s: expected error, got none", name)
		}
	}
}

func TestDwellGraphQL_UnsupportedSource(t *testing.T) {
	s := parseSchema(t, dwellFixtureDSL)
	plain := &stubSource{rows: map[string][]map[string]any{}}
	sch, err := BuildGraphQLSchema(s, plain, nil, NewHooks())
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	res := graphql.Do(graphql.Params{
		Schema:        sch,
		RequestString: `{ widgetsDwell(column: STATUS, ` + dwellWindowArgs + `) { value } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) == 0 || !strings.Contains(res.Errors[0].Message, "does not support dwell") {
		t.Errorf("errors = %v, want the unsupported-source error", res.Errors)
	}
}
