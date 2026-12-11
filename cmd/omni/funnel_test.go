package main

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/permissions"
)

// funnelTicketsDef is the Tickets anchor shape the dwell engine
// validates against: the columns the funnel reads plus the kind
// discriminator the snapshot prefilter compiles.
func funnelTicketsDef() ir.TableDef {
	mk := func(name, base string, pk bool) ir.FieldDef {
		return ir.FieldDef{Name: name, Type: ir.FieldType{Base: base}, PrimaryKey: pk}
	}
	fields := []ir.FieldDef{
		mk("id", "uuid", true),
		mk("group_id", "uuid", false),
		mk("kind", "text", false),
		mk("state_id", "uuid", false),
	}
	byName := make(map[string]*ir.FieldDef, len(fields))
	for i := range fields {
		byName[fields[i].Name] = &fields[i]
	}
	return ir.TableDef{Name: "Tickets", Fields: fields, FieldsByName: byName}
}

// resolveFunnel invokes the ticketFunnel resolver without a database.
// Callers that expect denial pass nil src: auth/permission failures
// must precede any src use.
func resolveFunnel(t *testing.T, ctx context.Context, perm *permissions.Engine, args map[string]any) (any, error) {
	t.Helper()
	f := ticketFunnelQuery(nil, perm, func(context.Context) (engine.GroupSet, error) {
		return engine.GroupSet{Direct: []string{"g1"}, Visible: []string{"g1"}}, nil
	}, funnelTicketsDef())
	return f.Resolve(graphql.ResolveParams{Context: ctx, Args: args})
}

func allowAllEngine() *permissions.Engine {
	return permissions.New(func(context.Context, permissions.Query) ([]permissions.Rule, error) {
		return []permissions.Rule{{Effect: permissions.EffectAllow}}, nil
	})
}

func denyAllEngine() *permissions.Engine {
	return permissions.New(func(context.Context, permissions.Query) ([]permissions.Rule, error) {
		return nil, nil
	})
}

func TestParseFunnelWindow_Defaults(t *testing.T) {
	now := time.Date(2026, 9, 8, 12, 0, 0, 0, time.UTC)
	from, to, err := parseFunnelWindow("", "", now)
	if err != nil {
		t.Fatalf("defaults: %v", err)
	}
	if !to.Equal(now) {
		t.Errorf("to = %v, want %v", to, now)
	}
	if want := now.Add(-funnelDefaultWindow); !from.Equal(want) {
		t.Errorf("from = %v, want %v", from, want)
	}
}

func TestParseFunnelWindow_Explicit(t *testing.T) {
	from, to, err := parseFunnelWindow("2026-08-01T00:00:00Z", "2026-09-01T00:00:00Z", time.Now().UTC())
	if err != nil {
		t.Fatalf("explicit: %v", err)
	}
	if to.Sub(from) != 31*24*time.Hour {
		t.Errorf("window = %v, want 744h", to.Sub(from))
	}
}

func TestParseFunnelWindow_Errors(t *testing.T) {
	now := time.Now().UTC()
	for name, w := range map[string][2]string{
		"bad from":        {"not-a-time", ""},
		"bad to":          {"", "not-a-time"},
		"from after to":   {"2026-09-02T00:00:00Z", "2026-09-01T00:00:00Z"},
		"from equal to":   {"2026-09-01T00:00:00Z", "2026-09-01T00:00:00Z"},
		"window too wide": {"2020-01-01T00:00:00Z", "2026-09-01T00:00:00Z"},
	} {
		if _, _, err := parseFunnelWindow(w[0], w[1], now); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestTicketFunnel_Unauthenticated(t *testing.T) {
	if _, err := resolveFunnel(t, context.Background(), denyAllEngine(), map[string]any{}); err == nil ||
		!strings.Contains(err.Error(), "unauthenticated") {
		t.Errorf("expected unauthenticated error, got %v", err)
	}
}

func TestTicketFunnel_ForbiddenWithoutGrant(t *testing.T) {
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human"})
	if _, err := resolveFunnel(t, ctx, denyAllEngine(), map[string]any{}); err == nil ||
		!strings.Contains(err.Error(), "forbidden") {
		t.Errorf("expected forbidden error, got %v", err)
	}
}

func TestTicketFunnel_ForbiddenOutsideGroup(t *testing.T) {
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human"})
	args := map[string]any{"groupId": "g2"}
	if _, err := resolveFunnel(t, ctx, allowAllEngine(), args); err == nil ||
		!strings.Contains(err.Error(), "forbidden") {
		t.Errorf("expected forbidden error, got %v", err)
	}
}

func TestTicketFunnel_BadWindow(t *testing.T) {
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human"})
	args := map[string]any{"from": "2026-09-02T00:00:00Z", "to": "2026-09-01T00:00:00Z"}
	if _, err := resolveFunnel(t, ctx, allowAllEngine(), args); err == nil ||
		!strings.Contains(err.Error(), "from must be before to") {
		t.Errorf("expected window error, got %v", err)
	}
}

func TestParseFunnelStateIDs(t *testing.T) {
	if ids, err := parseFunnelStateIDs(nil); err != nil || ids != nil {
		t.Errorf("nil = %v, %v; want nil, nil", ids, err)
	}
	if ids, err := parseFunnelStateIDs([]any{}); err != nil || ids != nil {
		t.Errorf("empty = %v, %v; want nil, nil", ids, err)
	}
	ids, err := parseFunnelStateIDs([]any{"11111111-1111-1111-1111-111111111111", "AAAAAAAA-AAAA-AAAA-AAAA-AAAAAAAAAAAA"})
	if err != nil {
		t.Fatalf("valid: %v", err)
	}
	if len(ids) != 2 || ids[1] != "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa" {
		t.Errorf("ids = %v; want canonical lowercase UUIDs", ids)
	}
	for name, v := range map[string]any{
		"non-list":   "11111111-1111-1111-1111-111111111111",
		"non-string": []any{42},
		"bad uuid":   []any{"not-a-uuid"},
	} {
		if _, err := parseFunnelStateIDs(v); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestTicketFunnel_BadStateID(t *testing.T) {
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human"})
	args := map[string]any{"stateIds": []any{"nope"}}
	if _, err := resolveFunnel(t, ctx, allowAllEngine(), args); err == nil ||
		!strings.Contains(err.Error(), "state id") {
		t.Errorf("expected state id error, got %v", err)
	}
}

func TestTicketFunnel_Wiring(t *testing.T) {
	// The field only serves if main.go registers it in ExtraQueries,
	// backed by the dwell engine over the Tickets anchor.
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	for _, want := range []string{`"ticketFunnel":`, "ticketFunnelQuery(engine.NewPgxSource(pool)", `ir.Tables["Tickets"]`} {
		if !strings.Contains(string(src), want) {
			t.Errorf("main.go missing %s — ticketFunnel is unwired", want)
		}
	}
}

func TestTicketFunnel_FieldShape(t *testing.T) {
	f := ticketFunnelQuery(nil, denyAllEngine(), func(context.Context) (engine.GroupSet, error) {
		return engine.GroupSet{}, nil
	}, funnelTicketsDef())
	for _, arg := range []string{"ticketKind", "stateIds", "from", "to", "groupId"} {
		if _, ok := f.Args[arg]; !ok {
			t.Errorf("missing arg %q", arg)
		}
	}
	obj, ok := f.Type.(*graphql.NonNull)
	if !ok {
		t.Fatalf("outer type is %T, want NonNull", f.Type)
	}
	inner, ok := obj.OfType.(*graphql.Object)
	if !ok {
		t.Fatalf("inner type is %T, want Object", obj.OfType)
	}
	for _, field := range []string{"stages", "links", "unassignedCountNow", "from", "to"} {
		if _, ok := inner.Fields()[field]; !ok {
			t.Errorf("missing field %q", field)
		}
	}
	var _ engine.GroupResolver = func(context.Context) (engine.GroupSet, error) { return engine.GroupSet{}, nil }
}

// funnelFakeSource is a DataSource+DwellQuerier double for the scope
// delegation tests: canned dimension/counts/dwell rows, with the dwell
// options captured so the tests assert scope flows as data instead of
// counting scope predicates in SQL text.
type funnelFakeSource struct {
	states      []map[string]any
	transitions []map[string]any
	templates   []map[string]any
	groups      []engine.DwellGroup
	flows       []engine.DwellFlow
	counts      []map[string]any
	unassigned  int

	gotStateCols []string
	gotDwell     engine.DwellQueryOpt
	gotGroup   engine.ListOptions
	dwellCalls int
}

func (f *funnelFakeSource) List(_ context.Context, t ir.TableDef, cols []string, _ engine.ListOptions) ([]map[string]any, error) {
	switch t.Name {
	case "WorkflowStates":
		f.gotStateCols = cols
		return f.states, nil
	case "WorkflowTransitions":
		return f.transitions, nil
	case "TicketTemplates":
		return f.templates, nil
	}
	return nil, nil
}

func (f *funnelFakeSource) GroupBy(_ context.Context, _ ir.TableDef, _, _, _ []string, opt engine.ListOptions) ([]map[string]any, error) {
	f.gotGroup = opt
	return f.counts, nil
}

func (f *funnelFakeSource) Aggregate(_ context.Context, _ ir.TableDef, _, _ []string, _ engine.ListOptions) (map[string]any, error) {
	return map[string]any{"count": f.unassigned}, nil
}

func (f *funnelFakeSource) DwellGroups(_ context.Context, _ ir.TableDef, _ string, opt engine.DwellQueryOpt) ([]engine.DwellGroup, error) {
	f.gotDwell = opt
	f.dwellCalls++
	return f.groups, nil
}

func (f *funnelFakeSource) DwellFlows(_ context.Context, _ ir.TableDef, _ string, opt engine.DwellQueryOpt) ([]engine.DwellFlow, error) {
	f.gotDwell = opt
	return f.flows, nil
}

func (f *funnelFakeSource) GetByID(context.Context, ir.TableDef, []string, any) (map[string]any, error) {
	return nil, nil
}

func (f *funnelFakeSource) ListByForeignKey(context.Context, ir.TableDef, []string, string, any) ([]map[string]any, error) {
	return nil, nil
}

func (f *funnelFakeSource) LookupByIDs(context.Context, ir.TableDef, []string, []any) ([]map[string]any, error) {
	return nil, nil
}

func (f *funnelFakeSource) Insert(context.Context, ir.TableDef, map[string]any, []string) (map[string]any, error) {
	return nil, nil
}

func (f *funnelFakeSource) Update(context.Context, ir.TableDef, any, map[string]any, []string) (map[string]any, error) {
	return nil, nil
}

func (f *funnelFakeSource) Delete(context.Context, ir.TableDef, any) error { return nil }

func funnelFloatPtr(v float64) *float64 { return &v }

// TestTicketFunnel_DelegatesScope pins the structural guarantee that
// replaced the retired SQLScopePins string counts: the caller's group
// memberships reach the dwell engine as GroupScope data on every
// dwell call, group-less trail rows are excluded for every caller, and
// the merged wire shape carries counts for states the trail never saw.
func TestTicketFunnel_DelegatesScope(t *testing.T) {
	const s1 = "11111111-1111-1111-1111-111111111111"
	const s2 = "22222222-2222-2222-2222-222222222222"
	fake := &funnelFakeSource{
		states: []map[string]any{
			{"id": s1, "name": "Backlog", "category": "open", "state_type": "todo", "turn": "human", "ticket_kind": "bugs"},
			{"id": s2, "name": "Doing", "category": "in_progress", "state_type": "in_progress", "turn": "human", "ticket_kind": "bugs"},
		},
		transitions: []map[string]any{{"from_state_id": s1, "to_state_id": s2}},
		groups:      []engine.DwellGroup{{Value: &[]string{s1}[0], Touched: 2, AvgSecs: funnelFloatPtr(100)}},
		counts: []map[string]any{
			{"state_id": s1, "count": 1},
			{"state_id": nil, "count": 1},
		},
		unassigned: 1,
		flows:      []engine.DwellFlow{{From: s1, To: s2, Count: 1, AvgSecs: funnelFloatPtr(50)}},
	}
	field := ticketFunnelQuery(fake, allowAllEngine(), func(context.Context) (engine.GroupSet, error) {
		return engine.GroupSet{Direct: []string{"g1"}, Visible: []string{"g1"}}, nil
	}, funnelTicketsDef())
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human"})
	got, err := field.Resolve(graphql.ResolveParams{Context: ctx, Args: map[string]any{
		"from": "2026-08-01T00:00:00Z", "to": "2026-09-01T00:00:00Z",
	}})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	// Scope reached the engine as data, on the dwell call itself.
	if len(fake.gotDwell.GroupScope) != 1 || fake.gotDwell.GroupScope[0] != "g1" {
		t.Errorf("dwell GroupScope = %v, want [g1]", fake.gotDwell.GroupScope)
	}
	if len(fake.gotGroup.GroupScope) != 1 || fake.gotGroup.GroupScope[0] != "g1" {
		t.Errorf("counts GroupScope = %v, want [g1]", fake.gotGroup.GroupScope)
	}
	if fake.dwellCalls != 1 {
		t.Errorf("dwell calls = %d, want 1 (groups; flows reuse the capture)", fake.dwellCalls)
	}
	m, _ := got.(map[string]any)
	stages, _ := m["stages"].([]any)
	if len(stages) != 2 {
		t.Fatalf("stages = %d, want 2 (dimension-driven; the NULL count is not a stage)", len(stages))
	}
	first, _ := stages[0].(map[string]any)
	if first["stateId"] != s1 || first["countNow"] != 1 || first["touchedInPeriod"] != 2 || first["rank"] != 0 {
		t.Errorf("first stage = %v; want Backlog count 1 touched 2 rank 0", first)
	}
	// Post-kind stage shape: state_type/turn carried through, entry
	// derived structurally (Backlog: nothing leads into it), no kind.
	if first["stateType"] != "todo" || first["turn"] != "human" || first["initial"] != true {
		t.Errorf("first stage vocabulary = %v; want stateType todo turn human initial true", first)
	}
	if _, hasKind := first["kind"]; hasKind {
		t.Errorf("first stage carries retired kind = %v", first["kind"])
	}
	if first["avgSecs"] != 100.0 {
		t.Errorf("first stage avgSecs = %v, want 100", first["avgSecs"])
	}
	second, _ := stages[1].(map[string]any)
	if second["stateId"] != s2 || second["countNow"] != 0 || second["touchedInPeriod"] != 0 || second["rank"] != 1 {
		t.Errorf("second stage = %v; want Doing zeros rank 1", second)
	}
	if second["stateType"] != "in_progress" || second["turn"] != "human" || second["initial"] != false {
		t.Errorf("second stage vocabulary = %v; want stateType in_progress turn human initial false", second)
	}
	if second["avgSecs"] != nil {
		t.Errorf("second stage avgSecs = %v, want null (untouched)", second["avgSecs"])
	}
	if m["unassignedCountNow"] != 1 {
		t.Errorf("unassigned = %v, want 1", m["unassignedCountNow"])
	}
	links, _ := m["links"].([]any)
	if len(links) != 1 {
		t.Fatalf("links = %d, want 1", len(links))
	}
	lm, _ := links[0].(map[string]any)
	if lm["fromStateId"] != s1 || lm["toStateId"] != s2 || lm["count"] != 1 || lm["avgSecs"] != 50.0 {
		t.Errorf("link = %v; want s1→s2 count 1 avg 50", lm)
	}
}

// TestTicketFunnel_KindScopesBothHalves pins the population filter
// travelling to the dwell engine as a predicate (the trail compiles
// its equality leaves; the live counts use it whole).
func TestTicketFunnel_KindScopesBothHalves(t *testing.T) {
	fake := &funnelFakeSource{}
	field := ticketFunnelQuery(fake, allowAllEngine(), func(context.Context) (engine.GroupSet, error) {
		return engine.GroupSet{Direct: []string{"g1"}, Visible: []string{"g1"}}, nil
	}, funnelTicketsDef())
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human"})
	if _, err := field.Resolve(graphql.ResolveParams{Context: ctx, Args: map[string]any{"ticketKind": "bugs"}}); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	pred := fake.gotDwell.Predicate
	if pred == nil || pred.Op != engine.OpEq || pred.Column != "kind" || pred.Value != "bugs" {
		t.Errorf("dwell predicate = %+v, want kind=bugs equality", pred)
	}
}

// TestTicketFunnel_WorkflowStatesSelectionHasNoKind is the guard for
// the WorkflowStates.kind retirement: it fails if the funnel's state
// listing ever names the kind column again (the live server answers
// `column "kind" does not exist`), and pins the replacement shape —
// state_type/turn selected, stateType/turn/initial on the stage,
// no kind field for clients to query.
func TestTicketFunnel_WorkflowStatesSelectionHasNoKind(t *testing.T) {
	const s1 = "11111111-1111-1111-1111-111111111111"
	const s2 = "22222222-2222-2222-2222-222222222222"
	fake := &funnelFakeSource{
		states: []map[string]any{
			{"id": s1, "name": "Backlog", "category": "open", "state_type": "todo", "turn": "human", "ticket_kind": "bugs"},
			{"id": s2, "name": "Doing", "category": "in_progress", "state_type": "in_progress", "turn": "human", "ticket_kind": "bugs"},
		},
		transitions: []map[string]any{{"from_state_id": s1, "to_state_id": s2}},
	}
	groups := func(context.Context) (engine.GroupSet, error) { return engine.GroupSet{Direct: []string{"g1"}, Visible: []string{"g1"}}, nil }
	field := ticketFunnelQuery(fake, allowAllEngine(), groups, funnelTicketsDef())
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human"})
	got, err := field.Resolve(graphql.ResolveParams{Context: ctx, Args: map[string]any{"ticketKind": "bugs"}})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	cols := map[string]bool{}
	for _, c := range fake.gotStateCols {
		cols[c] = true
	}
	if cols["kind"] {
		t.Errorf("WorkflowStates selection names kind %v — the column is retired", fake.gotStateCols)
	}
	for _, want := range []string{"id", "name", "category", "state_type", "turn"} {
		if !cols[want] {
			t.Errorf("WorkflowStates selection %v missing %q", fake.gotStateCols, want)
		}
	}
	// The declared stage shape carries the replacement, not kind.
	stageObj := funnelStageObject(t, field)
	for _, want := range []string{"stateType", "turn", "initial"} {
		if _, ok := stageObj.Fields()[want]; !ok {
			t.Errorf("TicketFunnelStage missing %q", want)
		}
	}
	if _, ok := stageObj.Fields()["kind"]; ok {
		t.Error("TicketFunnelStage still exposes kind — the column is retired")
	}
	// And no resolved stage smuggles it back on the wire.
	m, _ := got.(map[string]any)
	for _, s := range m["stages"].([]any) {
		if _, ok := s.(map[string]any)["kind"]; ok {
			t.Errorf("stage %v carries kind on the wire", s)
		}
	}
}

// funnelStageObject unwraps ticketFunnelQuery's stages list to the
// TicketFunnelStage object for shape assertions.
func funnelStageObject(t *testing.T, f *graphql.Field) *graphql.Object {
	t.Helper()
	outer, ok := f.Type.(*graphql.NonNull)
	if !ok {
		t.Fatalf("outer type is %T, want NonNull", f.Type)
	}
	funnelObj, ok := outer.OfType.(*graphql.Object)
	if !ok {
		t.Fatalf("inner type is %T, want Object", outer.OfType)
	}
	stagesField, ok := funnelObj.Fields()["stages"]
	if !ok {
		t.Fatal("TicketFunnel missing stages")
	}
	stagesNN, ok := stagesField.Type.(*graphql.NonNull)
	if !ok {
		t.Fatalf("stages type is %T, want NonNull", stagesField.Type)
	}
	list, ok := stagesNN.OfType.(*graphql.List)
	if !ok {
		t.Fatalf("stages inner type is %T, want List", stagesNN.OfType)
	}
	stageNN, ok := list.OfType.(*graphql.NonNull)
	if !ok {
		t.Fatalf("stages element type is %T, want NonNull", list.OfType)
	}
	stageObj, ok := stageNN.OfType.(*graphql.Object)
	if !ok {
		t.Fatalf("stage type is %T, want Object", stageNN.OfType)
	}
	return stageObj
}

// TestTicketFunnel_TemplatePointerEntry pins the entry rule's order:
// a template's declared initial_state_id wins over the structural
// rule, even for a re-entrant workflow where every state has an
// incoming transition (structural yields no entry — the case the
// creation stamp refuses to guess at, where the pointer is the only
// answer).
func TestTicketFunnel_TemplatePointerEntry(t *testing.T) {
	const tmpl = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	const t1 = "11111111-1111-1111-1111-111111111111"
	const t2 = "22222222-2222-2222-2222-222222222222"
	fake := &funnelFakeSource{
		states: []map[string]any{
			{"id": t1, "name": "Idle", "category": "open", "state_type": "in_progress", "turn": "human", "template_id": tmpl},
			{"id": t2, "name": "Running", "category": "in_progress", "state_type": "in_progress", "turn": "computer", "template_id": tmpl},
		},
		transitions: []map[string]any{
			{"from_state_id": t1, "to_state_id": t2},
			{"from_state_id": t2, "to_state_id": t1},
		},
		templates: []map[string]any{
			{"id": tmpl, "initial_state_id": t2},
		},
	}
	field := ticketFunnelQuery(fake, allowAllEngine(), func(context.Context) (engine.GroupSet, error) {
		return engine.GroupSet{Direct: []string{"g1"}, Visible: []string{"g1"}}, nil
	}, funnelTicketsDef())
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human"})
	got, err := field.Resolve(graphql.ResolveParams{Context: ctx, Args: map[string]any{}})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	m, _ := got.(map[string]any)
	stages, _ := m["stages"].([]any)
	if len(stages) != 2 {
		t.Fatalf("stages = %d, want 2", len(stages))
	}
	byID := map[string]map[string]any{}
	for _, s := range stages {
		sm, _ := s.(map[string]any)
		byID[sm["stateId"].(string)] = sm
	}
	if byID[t2]["initial"] != true {
		t.Errorf("declared entry Running initial = %v, want true", byID[t2]["initial"])
	}
	if byID[t1]["initial"] != false {
		t.Errorf("Idle initial = %v, want false (pointer wins exclusively)", byID[t1]["initial"])
	}
	if byID[t2]["rank"] != 0 || byID[t1]["rank"] != 1 {
		t.Errorf("ranks = Running %v Idle %v; want 0 and 1 (entry roots the axis)", byID[t2]["rank"], byID[t1]["rank"])
	}
	if byID[t2]["turn"] != "computer" || byID[t1]["stateType"] != "in_progress" {
		t.Errorf("vocabulary = %v / %v; want turn computer / stateType in_progress", byID[t2], byID[t1])
	}
}

// TestTicketFunnel_TypedKindMarkedEntry pins the typed-kind half of the
// entry rule's order: a kind's marked is_initial wins over the
// structural rule, even for a re-entrant workflow where every state has
// an incoming transition (structural yields no entry — the case the
// creation stamp refuses to guess at, where the mark is the only
// answer).
func TestTicketFunnel_TypedKindMarkedEntry(t *testing.T) {
	const b1 = "11111111-1111-1111-1111-111111111111"
	const b2 = "22222222-2222-2222-2222-222222222222"
	fake := &funnelFakeSource{
		states: []map[string]any{
			{"id": b1, "name": "Detected", "category": "open", "state_type": "todo", "turn": "human", "ticket_kind": "bugs", "is_initial": true},
			{"id": b2, "name": "Confirmed", "category": "in_progress", "state_type": "in_progress", "turn": "computer", "ticket_kind": "bugs"},
		},
		transitions: []map[string]any{
			{"from_state_id": b1, "to_state_id": b2},
			{"from_state_id": b2, "to_state_id": b1},
		},
	}
	field := ticketFunnelQuery(fake, allowAllEngine(), func(context.Context) (engine.GroupSet, error) {
		return engine.GroupSet{Direct: []string{"g1"}, Visible: []string{"g1"}}, nil
	}, funnelTicketsDef())
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human"})
	got, err := field.Resolve(graphql.ResolveParams{Context: ctx, Args: map[string]any{}})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	m, _ := got.(map[string]any)
	stages, _ := m["stages"].([]any)
	if len(stages) != 2 {
		t.Fatalf("stages = %d, want 2", len(stages))
	}
	byID := map[string]map[string]any{}
	for _, s := range stages {
		sm, _ := s.(map[string]any)
		byID[sm["stateId"].(string)] = sm
	}
	if byID[b1]["initial"] != true {
		t.Errorf("marked entry Detected initial = %v, want true", byID[b1]["initial"])
	}
	if byID[b2]["initial"] != false {
		t.Errorf("Confirmed initial = %v, want false (mark wins exclusively)", byID[b2]["initial"])
	}
	if byID[b1]["rank"] != 0 || byID[b2]["rank"] != 1 {
		t.Errorf("ranks = Detected %v Confirmed %v; want 0 and 1 (mark roots the axis)", byID[b1]["rank"], byID[b2]["rank"])
	}
}
