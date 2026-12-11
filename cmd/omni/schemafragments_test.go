package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"example.com/omni/gen/parser"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/schemaops"
)

func writeFile(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func frags(pairs ...string) []schemaops.Fragment {
	out := make([]schemaops.Fragment, 0, len(pairs)/2)
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, schemaops.Fragment{Name: pairs[i], DSL: pairs[i+1]})
	}
	return out
}

const coreDSL = "table Tickets {\n  id uuid pk\n}\n"
const mciDSL = "ticket Bugs {\n  severity text\n}\n"

// TestMergeSchemaFragments_MatchesMergeDir is the property that lets the
// database take over from the directory without the schema changing: seeding
// from disk and merging from fragments must produce the same text, or the
// first boot after the switch would record a different schema than the one
// already applied.
func TestMergeSchemaFragments_MatchesMergeDir(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "core.dsl", coreDSL)
	writeFile(t, dir, "mci.dsl", mciDSL)

	fromDir, err := parser.MergeDir(dir)
	if err != nil {
		t.Fatalf("MergeDir: %v", err)
	}
	fromFragments := schemaops.MergeSchemaFragments(frags("core", coreDSL, "mci", mciDSL))
	if string(fromDir) != string(fromFragments) {
		t.Errorf("directory and fragment merges differ:\n--- dir ---\n%s\n--- fragments ---\n%s",
			fromDir, fromFragments)
	}
}

// TestMergedTextCarriesFragmentMarkers pins the contract fragment-aware
// clients parse: every fragment opens with `# --- <name>.dsl ---`, in merge
// order. Garnish's UML grouping attributes blocks to fragments by scanning
// these markers in the served text; a merge that dropped them would silently
// ungroup every diagram with no error anywhere.
func TestMergedTextCarriesFragmentMarkers(t *testing.T) {
	merged := string(schemaops.MergeSchemaFragments(frags("core", coreDSL, "mci", mciDSL)))
	for _, want := range []string{"# --- core.dsl ---", "# --- mci.dsl ---"} {
		if !strings.Contains(merged, want) {
			t.Errorf("merged text is missing %q:\n%s", want, merged)
		}
	}
	if strings.Index(merged, "# --- core.dsl ---") > strings.Index(merged, "# --- mci.dsl ---") {
		t.Error("fragment markers out of merge order")
	}
	if strings.Index(merged, "table Tickets") < strings.Index(merged, "# --- core.dsl ---") {
		t.Error("a block precedes its fragment marker and would attribute to the wrong owner")
	}
}

// TestRouteWholeSchema_PreservesOwnership is what keeps a fragment-unaware
// client working. Garnish's UML page reads the merged schema and posts it
// back; without routing, every plugin-owned table would land in core and the
// next merge would declare it twice.
func TestRouteWholeSchema_PreservesOwnership(t *testing.T) {
	existing := frags("core", coreDSL, "mci", mciDSL)
	whole := string(schemaops.MergeSchemaFragments(existing)) // exactly what GET /schema/dsl returns

	next := routeWholeSchema(existing, whole)

	if got := names(next); len(got) != 2 || got[0] != "core" || got[1] != "mci" {
		t.Fatalf("round-trip produced fragments %v, want [core mci]", got)
	}
	if !strings.Contains(next[1].DSL, "ticket Bugs") {
		t.Errorf("Bugs did not stay with mci: %q", next[1].DSL)
	}
	if strings.Contains(next[0].DSL, "ticket Bugs") {
		t.Error("Bugs leaked into core — the merge would then declare it twice")
	}
	// And the merge of the routed set is still the same schema.
	if _, err := parser.Parse("merged", schemaops.MergeSchemaFragments(next)); err != nil {
		t.Errorf("routed fragments do not parse as one schema: %v", err)
	}
}

// TestRouteWholeSchema_NewTableGoesToCore: a table nobody owns is omni's.
func TestRouteWholeSchema_NewTableGoesToCore(t *testing.T) {
	existing := frags("core", coreDSL, "mci", mciDSL)
	whole := string(schemaops.MergeSchemaFragments(existing)) + "\ntable Widgets {\n  id uuid pk\n}\n"

	next := routeWholeSchema(existing, whole)
	byName := map[string]string{}
	for _, f := range next {
		byName[f.Name] = f.DSL
	}
	if !strings.Contains(byName["core"], "table Widgets") {
		t.Errorf("a new table did not land in core: %q", byName["core"])
	}
}

// TestRouteWholeSchema_DroppedBlockLeavesItsFragment: a whole-schema apply can
// still remove a table, including one a plugin owns — otherwise the only way
// to drop a plugin table would be to know about fragments.
func TestRouteWholeSchema_DroppedBlockLeavesItsFragment(t *testing.T) {
	existing := frags("core", coreDSL, "mci", mciDSL)

	next := routeWholeSchema(existing, coreDSL) // Bugs omitted
	if got := names(next); len(got) != 1 || got[0] != "core" {
		t.Fatalf("dropping the only mci block gave %v, want just core", got)
	}
}

// TestRouteWholeSchema_RenameKeepsItsFragment: a rename block routes
// with the fragment that owns it, and — the case the kind-qualified
// ownership key exists for — it must not drag the same-named table
// along with it.
func TestRouteWholeSchema_RenameKeepsItsFragment(t *testing.T) {
	const coreTables = "table WorkflowStates {\n  id uuid pk\n  name text\n}\n"
	const mciRename = "rename WorkflowStates {\n  match name a\n  set   name b\n}\n"
	existing := frags("core", coreTables, "mci", mciRename)
	whole := string(schemaops.MergeSchemaFragments(existing)) // exactly what GET /schema/dsl returns

	next := routeWholeSchema(existing, whole)

	byName := map[string]string{}
	for _, f := range next {
		byName[f.Name] = f.DSL
	}
	if !strings.Contains(byName["core"], "table WorkflowStates") {
		t.Errorf("table left core: %q", byName["core"])
	}
	if strings.Contains(byName["core"], "rename WorkflowStates") {
		t.Error("rename leaked into core — ownership would flap every round-trip")
	}
	if !strings.Contains(byName["mci"], "rename WorkflowStates") {
		t.Errorf("rename left mci: %q", byName["mci"])
	}
	if strings.Contains(byName["mci"], "table WorkflowStates") {
		t.Error("table leaked into mci — the merge would then declare it twice")
	}
	// And the routed set still parses as one schema.
	if _, err := parser.Parse("merged", schemaops.MergeSchemaFragments(next)); err != nil {
		t.Errorf("routed fragments do not parse as one schema: %v", err)
	}
}

// TestRouteWholeSchema_NewRenameGoesToCore: a rename block nobody owns
// follows the same rule as a new table — it is omni's until claimed.
func TestRouteWholeSchema_NewRenameGoesToCore(t *testing.T) {
	existing := frags("core", coreDSL, "mci", mciDSL)
	whole := string(schemaops.MergeSchemaFragments(existing)) +
		"\nrename Tickets {\n  match title a\n  set   title b\n}\n"

	next := routeWholeSchema(existing, whole)
	byName := map[string]string{}
	for _, f := range next {
		byName[f.Name] = f.DSL
	}
	if !strings.Contains(byName["core"], "rename Tickets") {
		t.Errorf("a new rename did not land in core: %q", byName["core"])
	}
}

func names(fs []schemaops.Fragment) []string {
	out := make([]string, len(fs))
	for i, f := range fs {
		out[i] = f.Name
	}
	return out
}

// TestRouteWholeSchema_RoundTripMovesNothing pins the existing behaviour
// the single-owner rule depends on: posting the whole merged schema back
// moves no block between fragments. Ownership is by kind+name, so every
// routed block stays with the fragment that already owns it.
func TestRouteWholeSchema_RoundTripMovesNothing(t *testing.T) {
	existing := frags("core", coreDSL, "mci", mciDSL)
	whole := string(schemaops.MergeSchemaFragments(existing)) // exactly what GET /schema/dsl returns

	next := routeWholeSchema(existing, whole)

	byName := map[string]string{}
	for _, f := range next {
		byName[f.Name] = f.DSL
	}
	was := map[string]string{}
	for _, f := range existing {
		was[f.Name] = f.DSL
	}
	if len(next) != len(existing) {
		t.Fatalf("round-trip moved blocks between fragments: %v -> %v", names(existing), names(next))
	}
	for name, dsl := range was {
		got, ok := byName[name]
		if !ok {
			t.Fatalf("fragment %q vanished on round-trip", name)
		}
		wantBlocks := parser.SplitBlocks([]byte(dsl))
		gotBlocks := parser.SplitBlocks([]byte(got))
		if len(wantBlocks) != len(gotBlocks) {
			t.Fatalf("fragment %q block count changed on round-trip: %d -> %d", name, len(wantBlocks), len(gotBlocks))
		}
		for i := range wantBlocks {
			if wantBlocks[i].Kind != gotBlocks[i].Kind || wantBlocks[i].Name != gotBlocks[i].Name {
				t.Fatalf("fragment %q block %d moved: %s %s -> %s %s",
					name, i, wantBlocks[i].Kind, wantBlocks[i].Name, gotBlocks[i].Kind, gotBlocks[i].Name)
			}
		}
	}
}

// TestSavedViews_ShippedTable: the shipped schema declares SavedViews with
// the columns, the group+name unique, and the directives the plan names, and
// the generated bootstrap lists it as a permission resource.
func TestSavedViews_ShippedTable(t *testing.T) {
	s, err := parser.ParseDir("../../schema")
	if err != nil {
		t.Fatalf("parse shipped schema: %v", err)
	}
	td, ok := s.Tables["SavedViews"]
	if !ok {
		t.Fatal("SavedViews missing from the shipped schema")
	}
	for _, col := range []string{"group_id", "owner_user_id", "name", "title", "source"} {
		if _, ok := td.FieldsByName[col]; !ok {
			t.Errorf("SavedViews has no %q column", col)
		}
	}
	if !td.Directives.Scoped {
		t.Error("SavedViews is not @scoped")
	}
	raw, err := os.ReadFile("../../schema/core-views.dsl")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"@unique(group_id, name)", "@audit", "@timestamps", "@scoped"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("core-views.dsl missing %s", want)
		}
	}
	boot, err := os.ReadFile("../../generated/bootstrap/bootstrap.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(boot), `"savedviews"`) {
		t.Error("generated bootstrap resources do not include savedviews")
	}
}

// TestSavedTreeFilters_ShippedTable: the shipped schema declares
// SavedTreeFilters private to its author or shared with a group — no
// group_id, no is_default, not @scoped, a nullable shared_group_id into
// Groups — and SavedTreeFilterDefaults, each person's @personal pointer
// whose filter_id has no foreign key. The generated bootstrap lists both
// as permission resources and seeds system_admin's write on the
// sharedfilters pseudo-resource.
func TestSavedTreeFilters_ShippedTable(t *testing.T) {
	s, err := parser.ParseDir("../../schema")
	if err != nil {
		t.Fatalf("parse shipped schema: %v", err)
	}
	td, ok := s.Tables["SavedTreeFilters"]
	if !ok {
		t.Fatal("SavedTreeFilters missing from the shipped schema")
	}
	for _, col := range []string{"owner_user_id", "shared_group_id", "scope_key", "name", "query"} {
		if _, ok := td.FieldsByName[col]; !ok {
			t.Errorf("SavedTreeFilters has no %q column", col)
		}
	}
	for _, gone := range []string{"group_id", "is_default"} {
		if _, ok := td.FieldsByName[gone]; ok {
			t.Errorf("SavedTreeFilters still has %q", gone)
		}
	}
	if td.Directives.Scoped {
		t.Error("SavedTreeFilters is still @scoped; the saved-filter hooks decide who sees a row")
	}
	shared := td.FieldsByName["shared_group_id"]
	if !shared.Nullable || !shared.Filterable || shared.References == nil ||
		shared.References.Table != "Groups" || shared.References.Field != "id" {
		t.Errorf("shared_group_id = %+v, want nullable, filter, ->Groups.id", shared)
	}

	dd, ok := s.Tables["SavedTreeFilterDefaults"]
	if !ok {
		t.Fatal("SavedTreeFilterDefaults missing from the shipped schema")
	}
	for _, col := range []string{"user_id", "scope_key", "filter_id"} {
		if _, ok := dd.FieldsByName[col]; !ok {
			t.Errorf("SavedTreeFilterDefaults has no %q column", col)
		}
	}
	if dd.Directives.Personal != "user_id" {
		t.Errorf("SavedTreeFilterDefaults is @personal(%q), want user_id", dd.Directives.Personal)
	}
	if dd.FieldsByName["filter_id"].References != nil {
		t.Error("filter_id has a foreign key; deleting or unsharing a filter must not depend on anyone's pointer")
	}

	raw, err := os.ReadFile("../../schema/core-views.dsl")
	if err != nil {
		t.Fatal(err)
	}
	block := func(name string) string {
		i := strings.Index(string(raw), "table "+name+" {")
		if i < 0 {
			t.Fatalf("core-views.dsl has no table %s", name)
		}
		rest := string(raw)[i:]
		return rest[:strings.Index(rest, "\n}")]
	}
	filters := block("SavedTreeFilters")
	for _, want := range []string{"@unique(owner_user_id, scope_key, name)", "@audit", "@timestamps", "check(length(query) <= 16384)"} {
		if !strings.Contains(filters, want) {
			t.Errorf("SavedTreeFilters missing %s", want)
		}
	}
	if strings.Contains(filters, "@scoped") {
		t.Error("SavedTreeFilters block still carries @scoped")
	}
	defaults := block("SavedTreeFilterDefaults")
	for _, want := range []string{"@unique(user_id, scope_key)", "@timestamps", "@personal(user_id)"} {
		if !strings.Contains(defaults, want) {
			t.Errorf("SavedTreeFilterDefaults missing %s", want)
		}
	}

	boot, err := os.ReadFile("../../generated/bootstrap/bootstrap.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"savedtreefilters"`, `"savedtreefilterdefaults"`, `{"sharedfilters", "write"}`} {
		if !strings.Contains(string(boot), want) {
			t.Errorf("generated bootstrap does not include %s", want)
		}
	}
}

// TestSavedTreeFilters_OwnerStampAndShareCheck: through the hooks the
// engine registers, a create stamps the caller as owner and needs no
// group (the row is private); a private row is read by its author alone;
// a share is refused outside the caller's groups. The visibility matrix,
// the curator and every write rule are covered by the engine's
// saved_filters_test.go.
func TestSavedTreeFilters_OwnerStampAndShareCheck(t *testing.T) {
	s, err := parser.ParseDir("../../schema")
	if err != nil {
		t.Fatalf("parse shipped schema: %v", err)
	}
	td := s.Tables["SavedTreeFilters"]
	hooks := engine.NewHooks()
	engine.RegisterBuiltinHooks(s, nil, hooks)
	groupOf := map[string]string{"alice": "g-a", "bob": "g-b"}
	engine.RegisterSavedFilterHooks(s, hooks, nil, func(ctx context.Context) (engine.GroupSet, error) {
		u, _ := auth.UserFromContext(ctx)
		g := groupOf[u.ID]
		return engine.GroupSet{Direct: []string{g}, Visible: []string{g}, Ancestors: []string{}}, nil
	}, nil)
	alice := auth.WithUser(context.Background(), auth.User{ID: "alice", Kind: "human"})
	bob := auth.WithUser(context.Background(), auth.User{ID: "bob", Kind: "human"})

	in := map[string]any{"scope_key": "pages.Tickets/Tree1", "name": "open", "query": "eJz…"}
	if err := hooks.RunBeforeCreate(alice, td, in); err != nil {
		t.Fatalf("create: %v", err)
	}
	if in["owner_user_id"] != "alice" {
		t.Errorf("owner_user_id = %v, want alice", in["owner_user_id"])
	}
	if _, has := in["group_id"]; has {
		t.Errorf("a group was filled in: %v", in["group_id"])
	}
	if err := hooks.RunAfterRead(bob, td, in); err == nil {
		t.Error("bob read alice's private filter")
	}
	if err := hooks.RunAfterRead(alice, td, in); err != nil {
		t.Errorf("alice cannot read her own filter: %v", err)
	}
	if err := hooks.RunBeforeCreate(bob, td, map[string]any{"shared_group_id": "g-a", "scope_key": "s", "name": "x", "query": "q"}); err == nil {
		t.Error("bob shared a filter into alice's group")
	}
	if err := hooks.RunBeforeCreate(bob, td, map[string]any{"shared_group_id": "g-b", "scope_key": "s", "name": "x", "query": "q"}); err != nil {
		t.Errorf("bob cannot share into his own group: %v", err)
	}
}

// TestSavedBoardLayouts_ShippedTable: the shipped schema declares
// SavedBoardLayouts shaped like a private SavedTreeFilters row — an
// owner into Users, a scope and the layout text, no group column of any
// kind, not @scoped — one per owner and scope, audited and timestamped.
// The generated bootstrap lists it as a permission resource.
func TestSavedBoardLayouts_ShippedTable(t *testing.T) {
	s, err := parser.ParseDir("../../schema")
	if err != nil {
		t.Fatalf("parse shipped schema: %v", err)
	}
	td, ok := s.Tables["SavedBoardLayouts"]
	if !ok {
		t.Fatal("SavedBoardLayouts missing from the shipped schema")
	}
	for _, col := range []string{"id", "owner_user_id", "scope_key", "layout"} {
		if _, ok := td.FieldsByName[col]; !ok {
			t.Errorf("SavedBoardLayouts has no %q column", col)
		}
	}
	for _, gone := range []string{"group_id", "shared_group_id", "name", "is_default"} {
		if _, ok := td.FieldsByName[gone]; ok {
			t.Errorf("SavedBoardLayouts has %q; a layout is one private row per person and board", gone)
		}
	}
	if td.Directives.Scoped || td.Directives.Personal != "" {
		t.Error("SavedBoardLayouts is @scoped or @personal; the saved-filter hooks decide who sees a row")
	}
	owner := td.FieldsByName["owner_user_id"]
	if !owner.Filterable || owner.References == nil || owner.References.Table != "Users" || owner.References.Field != "id" {
		t.Errorf("owner_user_id = %+v, want filter, ->Users.id", owner)
	}
	if !td.FieldsByName["scope_key"].Filterable {
		t.Error("scope_key is not filterable")
	}

	raw, err := os.ReadFile("../../schema/core-views.dsl")
	if err != nil {
		t.Fatal(err)
	}
	i := strings.Index(string(raw), "table SavedBoardLayouts {")
	if i < 0 {
		t.Fatal("core-views.dsl has no table SavedBoardLayouts")
	}
	block := string(raw)[i:]
	block = block[:strings.Index(block, "\n}")]
	for _, want := range []string{"@unique(owner_user_id, scope_key)", "@audit", "@timestamps", "check(length(layout) <= 16384)"} {
		if !strings.Contains(block, want) {
			t.Errorf("SavedBoardLayouts missing %s", want)
		}
	}

	boot, err := os.ReadFile("../../generated/bootstrap/bootstrap.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(boot), `"savedboardlayouts"`) {
		t.Error("generated bootstrap resources do not include savedboardlayouts")
	}
}

// TestSavedBoardLayouts_OwnerStampAndPrivacy: through the hooks the
// engine registers, a create stamps the caller as owner and refuses
// another owner or no identity, and the row is read by its owner alone,
// a member of the same group included. Every read and write path is
// covered by the engine's saved_board_layouts_test.go.
func TestSavedBoardLayouts_OwnerStampAndPrivacy(t *testing.T) {
	s, err := parser.ParseDir("../../schema")
	if err != nil {
		t.Fatalf("parse shipped schema: %v", err)
	}
	td := s.Tables["SavedBoardLayouts"]
	hooks := engine.NewHooks()
	engine.RegisterBuiltinHooks(s, nil, hooks)
	engine.RegisterSavedFilterHooks(s, hooks, nil, func(ctx context.Context) (engine.GroupSet, error) {
		return engine.GroupSet{Direct: []string{"g-a"}, Visible: []string{"g-a"}, Ancestors: []string{}}, nil
	}, nil)
	alice := auth.WithUser(context.Background(), auth.User{ID: "alice", Kind: "human"})
	bob := auth.WithUser(context.Background(), auth.User{ID: "bob", Kind: "human"})

	in := map[string]any{"scope_key": "pages.Board/Board1", "layout": "lanes"}
	if err := hooks.RunBeforeCreate(alice, td, in); err != nil {
		t.Fatalf("create: %v", err)
	}
	if in["owner_user_id"] != "alice" {
		t.Errorf("owner_user_id = %v, want alice", in["owner_user_id"])
	}
	if err := hooks.RunAfterRead(bob, td, in); err == nil {
		t.Error("bob, in alice's group, read her layout")
	}
	if err := hooks.RunAfterRead(alice, td, in); err != nil {
		t.Errorf("alice cannot read her own layout: %v", err)
	}
	if err := hooks.RunBeforeCreate(bob, td, map[string]any{"owner_user_id": "alice", "scope_key": "s", "layout": "l"}); err == nil {
		t.Error("bob created a layout owned by alice")
	}
	if err := hooks.RunBeforeCreate(context.Background(), td, map[string]any{"scope_key": "s", "layout": "l"}); err == nil {
		t.Error("a caller with no identity created a layout")
	}
}

// TestSavedViews_GroupScopeAndOwnerStamp: a member creates a row with the
// group filled in and the owner stamped; a member of another group can
// neither list nor read it, nor create into the first group.
func TestSavedViews_GroupScopeAndOwnerStamp(t *testing.T) {
	s, err := parser.ParseDir("../../schema")
	if err != nil {
		t.Fatalf("parse shipped schema: %v", err)
	}
	td := s.Tables["SavedViews"]
	hooks := engine.NewHooks()
	engine.RegisterBuiltinHooks(s, nil, hooks)
	groupOf := map[string]string{"alice": "g-a", "bob": "g-b"}
	engine.RegisterScopedHooks(s, hooks, func(ctx context.Context) (engine.GroupSet, error) {
		u, _ := auth.UserFromContext(ctx)
		g := groupOf[u.ID]
		return engine.GroupSet{Direct: []string{g}, Visible: []string{g}}, nil
	})
	alice := auth.WithUser(context.Background(), auth.User{ID: "alice", Kind: "human"})
	bob := auth.WithUser(context.Background(), auth.User{ID: "bob", Kind: "human"})

	in := map[string]any{"name": "home", "title": "Home", "source": "package x"}
	if err := hooks.RunBeforeCreate(alice, td, in); err != nil {
		t.Fatalf("create: %v", err)
	}
	if in["group_id"] != "g-a" {
		t.Errorf("group_id = %v, want g-a (auto-filled)", in["group_id"])
	}
	if in["owner_user_id"] != "alice" {
		t.Errorf("owner_user_id = %v, want alice", in["owner_user_id"])
	}

	var opt engine.ListOptions
	if err := hooks.RunBeforeList(bob, td, &opt); err != nil {
		t.Fatal(err)
	}
	if len(opt.GroupScope) != 1 || opt.GroupScope[0] != "g-b" {
		t.Errorf("bob's list scope = %v, want [g-b]", opt.GroupScope)
	}
	if err := hooks.RunAfterRead(bob, td, in); err == nil {
		t.Error("bob read alice's group's view")
	}
	if err := hooks.RunAfterRead(alice, td, in); err != nil {
		t.Errorf("alice cannot read her own group's view: %v", err)
	}
	if err := hooks.RunBeforeCreate(bob, td, map[string]any{"group_id": "g-a", "name": "x"}); err == nil {
		t.Error("bob created a view in alice's group")
	}
}

// TestGrantGroupFragmentTables_SavedViews: an apply grants the role the four
// actions on savedviews exactly once each; a later apply that drops a declared
// table neither revokes them nor grants them a second time.
func TestGrantGroupFragmentTables_SavedViews(t *testing.T) {
	ctx := context.Background()
	first := &recordingDB{}
	grantGroupFragmentTables(ctx, first, nil, "role-acme", "", "table Orders {\n  id uuid pk\n}\n")
	count := map[string]int{}
	for i, st := range first.stmts {
		if strings.Contains(st, "INSERT INTO rolepermissions") && first.args[i][1] == "savedviews" {
			count[first.args[i][2].(string)]++
		}
	}
	for _, a := range []string{"read", "write", "delete", "subscribe"} {
		if count[a] != 1 {
			t.Errorf("savedviews/%s granted %d times, want 1", a, count[a])
		}
	}

	second := &recordingDB{}
	grantGroupFragmentTables(ctx, second, nil, "role-acme",
		"table Orders {\n  id uuid pk\n}\n", "table Lines {\n  id uuid pk\n}\n")
	for i, st := range second.stmts {
		if strings.Contains(st, "DELETE FROM rolepermissions") {
			for _, r := range second.args[i][1].([]string) {
				if r == "savedviews" {
					t.Errorf("revoke list %v removes savedviews", second.args[i][1])
				}
			}
		}
	}
	// The grant statement is insert-if-absent, so re-issuing it cannot duplicate.
	for i, st := range second.stmts {
		if strings.Contains(st, "INSERT INTO rolepermissions") && second.args[i][1] == "savedviews" &&
			!strings.Contains(st, "WHERE NOT EXISTS") {
			t.Error("savedviews grant is not idempotent")
		}
	}
}
