package migration

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"example.com/omni/gen/parser"
)

// ---------- helpers ----------

// opKinds extracts the concrete Op type names in emission order, so a
// test can assert "we got these op kinds in this order" without
// pinning every field.
func opKinds(ops []Op) []string {
	out := make([]string, len(ops))
	for i, op := range ops {
		out[i] = opKind(op)
	}
	return out
}

func opKind(op Op) string {
	switch op.(type) {
	case CreateTable:
		return "CreateTable"
	case DropTable:
		return "DropTable"
	case AddColumn:
		return "AddColumn"
	case DropColumn:
		return "DropColumn"
	case AlterColumnType:
		return "AlterColumnType"
	case AlterColumnNullable:
		return "AlterColumnNullable"
	case AlterColumnDefault:
		return "AlterColumnDefault"
	case AddPrimaryKey:
		return "AddPrimaryKey"
	case DropPrimaryKey:
		return "DropPrimaryKey"
	case CreateIndex:
		return "CreateIndex"
	case DropIndex:
		return "DropIndex"
	case AddForeignKey:
		return "AddForeignKey"
	case DropForeignKey:
		return "DropForeignKey"
	case AddCheck:
		return "AddCheck"
	case DropCheck:
		return "DropCheck"
	}
	return "Unknown"
}

func mustParse(t *testing.T, dsl string) Schema {
	t.Helper()
	s, err := parser.Parse("t.dsl", []byte(dsl))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return BuildDesired(s)
}

// ---------- no-op / idempotency ----------

func TestDiff_EmptyToEmpty(t *testing.T) {
	if ops := Diff(Schema{}, Schema{}); len(ops) != 0 {
		t.Errorf("empty→empty should yield no ops, got %d: %+v", len(ops), ops)
	}
}

func TestDiff_IdempotentForSimpleSchema(t *testing.T) {
	s := mustParse(t, `
table Users {
  id    uuid pk default(gen_random_uuid())
  email text   unique
}
`)
	if ops := Diff(s, s); len(ops) != 0 {
		t.Errorf("Diff(s, s) must be empty, got %d ops:\n%s", len(ops), opSummary(ops))
	}
}

// The full property test — exercises every DSL feature.
func TestDiff_IdempotentForCorpus(t *testing.T) {
	cases := map[string]string{
		"simple": `
table T {
  id uuid pk
}
`,
		"all-types": `
table T {
  id    uuid pk default(gen_random_uuid())
  a     text
  b     int
  c     decimal
  d     bool
  e     date
  f     time
  g     timestamptz
  h     jsonb
  p     ltree
}
`,
		"fk-and-checks": `
table Orgs {
  id uuid pk default(gen_random_uuid())
}
table Items {
  id     uuid    pk
  org_id uuid    ->Orgs.id
  price  decimal check(price > 0)
  status enum(open, closed)
}
`,
		"audit-enabled": `
table Things {
  id   uuid pk default(gen_random_uuid())
  name text
  @audit
}
`,
		"vector-and-search": `
table Docs {
  id        uuid pk
  body      text searchable
  embedding vector(384)
}
`,
		"composite-unique": `
table Memberships {
  id          uuid pk
  user_id     uuid
  org_id      uuid
  @unique(user_id, org_id)
}
`,
		"filter-and-sort": `
table Things {
  id   uuid pk
  kind text filter
  pos  int  sort
}
`,
	}
	for name, dsl := range cases {
		t.Run(name, func(t *testing.T) {
			s := mustParse(t, dsl)
			ops := Diff(s, s)
			if len(ops) != 0 {
				t.Errorf("%s: Diff(s, s) not empty (%d ops); idempotency broken\n%s",
					name, len(ops), opSummary(ops))
			}
		})
	}
}

// ---------- adds from empty ----------

func TestDiff_NewTableEmitsCreateAddPKIndexFK(t *testing.T) {
	desired := mustParse(t, `
table Orgs {
  id uuid pk default(gen_random_uuid())
}
table Items {
  id     uuid pk
  org_id uuid ->Orgs.id
}
`)
	ops := Diff(desired, Schema{})

	// Expected ordering: tables first (alpha), then add-PKs, indexes, FKs.
	wantKinds := []string{
		"CreateTable",   // items
		"CreateTable",   // orgs
		"AddPrimaryKey", // items
		"AddPrimaryKey", // orgs
		"CreateIndex",   // items_org_id_idx (FK column gets btree)
		"AddForeignKey", // items_org_id_fkey
	}
	if got := opKinds(ops); !reflect.DeepEqual(got, wantKinds) {
		t.Errorf("op kinds:\n got %v\nwant %v\nfull:\n%s", got, wantKinds, opSummary(ops))
	}
}

func TestDiff_AddNewTableToExistingSchema(t *testing.T) {
	current := mustParse(t, `
table Orgs {
  id uuid pk default(gen_random_uuid())
}
`)
	desired := mustParse(t, `
table Orgs {
  id uuid pk default(gen_random_uuid())
}
table Items {
  id     uuid pk
  org_id uuid ->Orgs.id
}
`)
	ops := Diff(desired, current)
	// Only items should appear, plus its PK, FK index, and FK.
	want := []string{"CreateTable", "AddPrimaryKey", "CreateIndex", "AddForeignKey"}
	if got := opKinds(ops); !reflect.DeepEqual(got, want) {
		t.Errorf("op kinds:\n got %v\nwant %v\nfull:\n%s", got, want, opSummary(ops))
	}
	for _, op := range ops {
		if op.Destructive() {
			t.Errorf("add-only diff should have no destructive ops, got: %s", op.Description())
		}
	}
}

// ---------- single-column changes ----------

func TestDiff_AddColumn(t *testing.T) {
	current := mustParse(t, `
table Users {
  id uuid pk
}
`)
	// `email text` parses as NOT NULL in this DSL (PG-like default),
	// so the AddColumn is destructive on populated tables. Cover
	// both shapes — destructive (NOT NULL no default) and safe
	// (nullable, or NOT NULL with default).
	desired := mustParse(t, `
table Users {
  id    uuid pk
  email text
}
`)
	ops := Diff(desired, current)
	if len(ops) != 1 {
		t.Fatalf("want 1 op, got %d: %s", len(ops), opSummary(ops))
	}
	add, ok := ops[0].(AddColumn)
	if !ok {
		t.Fatalf("want AddColumn, got %T", ops[0])
	}
	if add.Table != "users" || add.Column.Name != "email" || add.Column.Type != "text" {
		t.Errorf("AddColumn wrong: %+v", add)
	}
	if !add.Destructive() {
		t.Error("NOT NULL add column without default must be destructive (would fail on populated table)")
	}

	// And now a safe add: NOT NULL with default.
	desired2 := mustParse(t, `
table Users {
  id         uuid pk
  created_at timestamptz default(now())
}
`)
	ops2 := Diff(desired2, current)
	if len(ops2) != 1 {
		t.Fatalf("safe add: want 1 op, got %d", len(ops2))
	}
	if ops2[0].Destructive() {
		t.Error("NOT NULL add with default should NOT be destructive (PG backfills)")
	}
}

func TestDiff_DropColumn(t *testing.T) {
	current := mustParse(t, `
table Users {
  id    uuid pk
  email text
}
`)
	desired := mustParse(t, `
table Users {
  id uuid pk
}
`)
	ops := Diff(desired, current)
	if len(ops) != 1 {
		t.Fatalf("want 1 op, got %d: %s", len(ops), opSummary(ops))
	}
	drop, ok := ops[0].(DropColumn)
	if !ok || !drop.Destructive() {
		t.Errorf("want destructive DropColumn, got %T destructive=%v", ops[0], ops[0].Destructive())
	}
}

func TestDiff_ChangeColumnType(t *testing.T) {
	current := mustParse(t, `
table Items {
  id    uuid pk
  price decimal
}
`)
	desired := mustParse(t, `
table Items {
  id    uuid pk
  price int
}
`)
	ops := Diff(desired, current)
	if len(ops) != 1 {
		t.Fatalf("want 1 op, got %d: %s", len(ops), opSummary(ops))
	}
	alter, ok := ops[0].(AlterColumnType)
	if !ok {
		t.Fatalf("want AlterColumnType, got %T", ops[0])
	}
	if alter.NewType != "bigint" {
		t.Errorf("NewType = %q want bigint", alter.NewType)
	}
	if !alter.Destructive() {
		t.Error("type change must be destructive")
	}
}

func TestDiff_NullabilityChange_BothDirections(t *testing.T) {
	// Tighten (nullable → NOT NULL): destructive
	current := mustParse(t, `
table T {
  id uuid pk
  x  text
}
`)
	current.Tables[0].FindColumn("x").Nullable = true // simulate prior drift to nullable

	desired := CopySchema(current)
	desired.Tables[0].FindColumn("x").Nullable = false // tighten

	ops := Diff(desired, current)
	if len(ops) != 1 {
		t.Fatalf("tighten: want 1 op, got %d:\n%s", len(ops), opSummary(ops))
	}
	alter, ok := ops[0].(AlterColumnNullable)
	if !ok || alter.Nullable {
		t.Fatalf("want AlterColumnNullable Nullable=false, got %T %+v", ops[0], ops[0])
	}
	if !alter.Destructive() {
		t.Error("add NOT NULL must be destructive")
	}

	// Loosen (NOT NULL → nullable): not destructive
	swap := Diff(current, desired)
	if len(swap) != 1 {
		t.Fatalf("loosen: want 1 op, got %d:\n%s", len(swap), opSummary(swap))
	}
	loose := swap[0].(AlterColumnNullable)
	if !loose.Nullable {
		t.Errorf("want Nullable=true")
	}
	if loose.Destructive() {
		t.Error("drop NOT NULL must NOT be destructive")
	}
}

func TestDiff_DefaultChange(t *testing.T) {
	current := mustParse(t, `
table T {
  id uuid pk default(gen_random_uuid())
}
`)
	desired := CopySchema(current)
	desired.Tables[0].FindColumn("id").Default = "uuid_nil()" // swap default

	ops := Diff(desired, current)
	if len(ops) != 1 {
		t.Fatalf("want 1 op, got %d:\n%s", len(ops), opSummary(ops))
	}
	alter, ok := ops[0].(AlterColumnDefault)
	if !ok || alter.Default != "uuid_nil()" {
		t.Fatalf("want AlterColumnDefault uuid_nil(), got %T %+v", ops[0], ops[0])
	}
	if alter.Destructive() {
		t.Error("default change must not be destructive")
	}
}

// ---------- destructive policy classification ----------

func TestDiff_DestructiveFlagsAcrossDropOps(t *testing.T) {
	current := mustParse(t, `
table Orgs {
  id uuid pk default(gen_random_uuid())
}
table Items {
  id     uuid pk
  org_id uuid ->Orgs.id
  price  decimal check(price > 0)
}
`)
	// Drop the items table entirely → drop FK, drop check, drop
	// indexes, drop table.
	desired := mustParse(t, `
table Orgs {
  id uuid pk default(gen_random_uuid())
}
`)
	ops := Diff(desired, current)

	gotDestructive := map[string]bool{}
	for _, op := range ops {
		gotDestructive[opKind(op)] = op.Destructive()
	}
	// DropPrimaryKey is NOT in this set: dropping the parent table
	// takes the PK with it. DropPrimaryKey is exercised by
	// TestDropPrimaryKey (ops level) and the introspector
	// integration tests (PK rename scenario).
	wantDestructive := map[string]bool{
		"DropForeignKey": true,
		"DropCheck":      true,
		"DropIndex":      true,
		"DropTable":      true,
	}
	for kind, want := range wantDestructive {
		if got, ok := gotDestructive[kind]; !ok {
			t.Errorf("missing %s op in:\n%s", kind, opSummary(ops))
		} else if got != want {
			t.Errorf("%s.Destructive() = %v, want %v", kind, got, want)
		}
	}
}

// ---------- ordering invariants ----------

func TestDiff_OrderingDropsBeforeAddsAcrossPhases(t *testing.T) {
	// Renaming an index = drop-and-readd. The drop must come before
	// the readd in the op slice.
	current := mustParse(t, `
table T {
  id   uuid pk
  name text unique
}
`)
	desired := CopySchema(current)
	// Mutate the index name to force a drop+add cycle (simulating
	// drift where someone renamed the index).
	for i := range desired.Tables[0].Indexes {
		if desired.Tables[0].Indexes[i].Name == "t_name_key" {
			desired.Tables[0].Indexes[i].Name = "t_name_unique_v2"
		}
	}

	ops := Diff(desired, current)
	sawDrop, sawAdd := -1, -1
	for i, op := range ops {
		switch op.(type) {
		case DropIndex:
			sawDrop = i
		case CreateIndex:
			sawAdd = i
		}
	}
	if sawDrop < 0 || sawAdd < 0 {
		t.Fatalf("missing drop or add:\n%s", opSummary(ops))
	}
	if sawDrop > sawAdd {
		t.Errorf("DropIndex (%d) must precede CreateIndex (%d):\n%s", sawDrop, sawAdd, opSummary(ops))
	}
}

func TestDiff_FKDropBeforeColumnDrop(t *testing.T) {
	// Dropping the org_id column also requires dropping the FK that
	// references it. Order: FK drop, then column drop.
	current := mustParse(t, `
table Orgs {
  id uuid pk default(gen_random_uuid())
}
table Items {
  id     uuid pk
  org_id uuid ->Orgs.id
}
`)
	desired := mustParse(t, `
table Orgs {
  id uuid pk default(gen_random_uuid())
}
table Items {
  id uuid pk
}
`)
	ops := Diff(desired, current)
	fkDrop, colDrop := -1, -1
	for i, op := range ops {
		if _, ok := op.(DropForeignKey); ok && fkDrop < 0 {
			fkDrop = i
		}
		if dc, ok := op.(DropColumn); ok && dc.Column == "org_id" {
			colDrop = i
		}
	}
	if fkDrop < 0 || colDrop < 0 {
		t.Fatalf("missing ops; got:\n%s", opSummary(ops))
	}
	if fkDrop > colDrop {
		t.Errorf("DropForeignKey (%d) must precede DropColumn (%d):\n%s",
			fkDrop, colDrop, opSummary(ops))
	}
}

func TestDiff_FKAddAfterTableCreate(t *testing.T) {
	desired := mustParse(t, `
table Orgs {
  id uuid pk default(gen_random_uuid())
}
table Items {
  id     uuid pk
  org_id uuid ->Orgs.id
}
`)
	ops := Diff(desired, Schema{})
	createIdx, fkIdx := -1, -1
	for i, op := range ops {
		if ct, ok := op.(CreateTable); ok && ct.Table.Name == "orgs" {
			createIdx = i
		}
		if _, ok := op.(AddForeignKey); ok {
			fkIdx = i
		}
	}
	if createIdx < 0 || fkIdx < 0 {
		t.Fatalf("missing ops:\n%s", opSummary(ops))
	}
	if createIdx > fkIdx {
		t.Errorf("CreateTable(orgs) at %d must precede AddForeignKey at %d:\n%s",
			createIdx, fkIdx, opSummary(ops))
	}
}

// ---------- index shape changes ----------

func TestDiff_IndexOpclassChange_TriggersRecreate(t *testing.T) {
	// Same index name, different opclass = drop + add. Critical for
	// HNSW where vector_cosine_ops vs vector_l2_ops produce very
	// different behavior on the same column.
	current := mustParse(t, `
table T {
  id        uuid pk
  embedding vector(384)
}
`)
	desired := CopySchema(current)
	// Mutate the opclass to L2; this is the user changing distance
	// metric without renaming the index.
	for i := range desired.Tables[0].Indexes {
		if desired.Tables[0].Indexes[i].Name == "t_embedding_hnsw" {
			desired.Tables[0].Indexes[i].Opclasses = []string{"vector_l2_ops"}
		}
	}
	ops := Diff(desired, current)
	if len(ops) != 2 {
		t.Fatalf("want 2 ops (drop+create), got %d:\n%s", len(ops), opSummary(ops))
	}
	if _, ok := ops[0].(DropIndex); !ok {
		t.Errorf("first op should be DropIndex, got %T", ops[0])
	}
	if _, ok := ops[1].(CreateIndex); !ok {
		t.Errorf("second op should be CreateIndex, got %T", ops[1])
	}
}

func TestDiff_IndexUniqueChange_TriggersRecreate(t *testing.T) {
	current := mustParse(t, `
table T {
  id   uuid pk
  name text filter
}
`)
	desired := CopySchema(current)
	// Promote t_name_idx to unique without renaming.
	for i := range desired.Tables[0].Indexes {
		if desired.Tables[0].Indexes[i].Name == "t_name_idx" {
			desired.Tables[0].Indexes[i].Unique = true
		}
	}
	ops := Diff(desired, current)
	if len(ops) != 2 {
		t.Fatalf("want 2 ops, got %d:\n%s", len(ops), opSummary(ops))
	}
}

func TestDiff_IndexWhereClauseChange_TriggersRecreate(t *testing.T) {
	current := Schema{Tables: []Table{{
		Name:    "items",
		Columns: []Column{{Name: "id", Type: "uuid"}},
		Indexes: []Index{{
			Name:    "items_active_idx",
			Method:  "btree",
			Columns: []IndexColumn{{Name: "id"}},
			Where:   "deleted_at IS NULL",
		}},
	}}}
	desired := Schema{Tables: []Table{{
		Name:    "items",
		Columns: []Column{{Name: "id", Type: "uuid"}},
		Indexes: []Index{{
			Name:    "items_active_idx",
			Method:  "btree",
			Columns: []IndexColumn{{Name: "id"}},
			Where:   "deleted_at IS NOT NULL", // flipped
		}},
	}}}
	ops := Diff(desired, current)
	if len(ops) != 2 {
		t.Fatalf("want 2 ops, got %d:\n%s", len(ops), opSummary(ops))
	}
}

// ---------- FK shape changes ----------

func TestDiff_FKOnDeleteChange_TriggersRecreate(t *testing.T) {
	current := Schema{Tables: []Table{{
		Name: "items",
		ForeignKeys: []ForeignKey{{
			Name:       "items_org_id_fkey",
			Columns:    []string{"org_id"},
			RefTable:   "orgs",
			RefColumns: []string{"id"},
			OnDelete:   "NO ACTION",
			OnUpdate:   "NO ACTION",
		}},
	}}}
	desired := Schema{Tables: []Table{{
		Name: "items",
		ForeignKeys: []ForeignKey{{
			Name:       "items_org_id_fkey",
			Columns:    []string{"org_id"},
			RefTable:   "orgs",
			RefColumns: []string{"id"},
			OnDelete:   "CASCADE", // changed
			OnUpdate:   "NO ACTION",
		}},
	}}}
	ops := Diff(desired, current)
	if len(ops) != 2 {
		t.Fatalf("want 2 ops (drop+add), got %d:\n%s", len(ops), opSummary(ops))
	}
	if _, ok := ops[0].(DropForeignKey); !ok {
		t.Errorf("first op should be DropForeignKey, got %T", ops[0])
	}
	if _, ok := ops[1].(AddForeignKey); !ok {
		t.Errorf("second op should be AddForeignKey, got %T", ops[1])
	}
}

// ---------- check shape changes ----------

func TestDiff_CheckExprChange_TriggersRecreate(t *testing.T) {
	current := Schema{Tables: []Table{{
		Name:   "items",
		Checks: []Check{{Name: "items_price_check", Expr: "price > 0"}},
	}}}
	desired := Schema{Tables: []Table{{
		Name:   "items",
		Checks: []Check{{Name: "items_price_check", Expr: "price >= 0"}}, // changed predicate
	}}}
	ops := Diff(desired, current)
	if len(ops) != 2 {
		t.Fatalf("want 2 ops, got %d:\n%s", len(ops), opSummary(ops))
	}
	if _, ok := ops[0].(DropCheck); !ok {
		t.Errorf("first op should be DropCheck, got %T", ops[0])
	}
	if _, ok := ops[1].(AddCheck); !ok {
		t.Errorf("second op should be AddCheck, got %T", ops[1])
	}
}

// TestDiff_ExplicitCheck_CosmeticFormIsNoOp guards the unattended-migrate
// path. The DSL writes `check(effect in ('allow','deny'))`; PG stores it
// as `effect = ANY (ARRAY['allow'::text, 'deny'::text])`, which
// introspect.go round-trips to `effect IN ('allow', 'deny')`. The two
// forms differ only in keyword case and list spacing, so Diff must treat
// them as equal — otherwise every `codegen-migrate apply` emits a
// destructive DropCheck and the strict policy refuses it, blocking the
// first-boot provisioning step.
func TestDiff_ExplicitCheck_CosmeticFormIsNoOp(t *testing.T) {
	desired := Schema{Tables: []Table{{
		Name:   "rolepermissions",
		Checks: []Check{{Name: "rolepermissions_effect_check", Expr: "effect in ('allow','deny')"}}, // raw DSL form
	}}}
	current := Schema{Tables: []Table{{
		Name:   "rolepermissions",
		Checks: []Check{{Name: "rolepermissions_effect_check", Expr: "effect IN ('allow', 'deny')"}}, // introspected/normalised form
	}}}
	if ops := Diff(desired, current); len(ops) != 0 {
		t.Fatalf("cosmetic check-expr difference must be a no-op, got %d ops:\n%s", len(ops), opSummary(ops))
	}
}

func TestDiff_UnchangedCheckIsNoOp(t *testing.T) {
	// Regression for bug 78ce5d43: an unchanged check read back from PG
	// must not plan a DropCheck plus AddCheck. Both sides are fed as
	// post-normaliseExpr IN text (anyArrayToIn has already run), so the
	// only differences left are cosmetic: keyword case, list spacing,
	// and the parentheses PG adds around AND/OR operands.
	pairs := []struct {
		name    string
		desired string
		current string
	}{
		{
			name:    "IN keyword case and list spacing",
			desired: "effect in ('allow','deny')",
			current: "effect IN ('allow', 'deny')",
		},
		{
			name:    "PG parenthesised OR operands",
			desired: "a is not null or b is not null",
			current: "(a IS NOT NULL) OR (b IS NOT NULL)",
		},
		{
			name:    "IN spacing variant",
			desired: "status in ('active','suspended')",
			current: "status IN ('active', 'suspended')",
		},
	}
	for _, p := range pairs {
		t.Run(p.name, func(t *testing.T) {
			desired := Schema{Tables: []Table{{
				Name:   "widgets",
				Checks: []Check{{Name: "widgets_status_check", Expr: p.desired}},
			}}}
			current := Schema{Tables: []Table{{
				Name:   "widgets",
				Checks: []Check{{Name: "widgets_status_check", Expr: p.current}},
			}}}
			if ops := Diff(desired, current); len(ops) != 0 {
				t.Fatalf("unchanged check %q vs %q must be a no-op, got %d ops:\n%s", p.desired, p.current, len(ops), opSummary(ops))
			}
		})
	}
}

// ---------- PK auto-index protection ----------

func TestDiff_PKDropDoesNotDoubleDropAutoIndex(t *testing.T) {
	// PG creates an implicit index for every PK with the same name
	// as the constraint. The introspector reports this index, but if
	// we drop the PK we must NOT also emit DropIndex with the same
	// name — that's a double-drop and the apply would fail.
	current := Schema{Tables: []Table{{
		Name:       "users",
		PrimaryKey: &PrimaryKey{Name: "users_pkey", Columns: []string{"id"}},
		Indexes: []Index{
			{Name: "users_pkey", Method: "btree", Unique: true, Columns: []IndexColumn{{Name: "id"}}},
			{Name: "users_email_idx", Method: "btree", Columns: []IndexColumn{{Name: "email"}}},
		},
	}}}
	desired := Schema{}

	ops := Diff(desired, current)
	for _, op := range ops {
		if drop, ok := op.(DropIndex); ok && drop.Name == "users_pkey" {
			t.Errorf("PK auto-index should not be dropped separately; ops:\n%s",
				opSummary(ops))
		}
	}
}

// ---------- equality helper edge cases ----------

func TestPKEqual_DifferentLength(t *testing.T) {
	if pkEqual(PrimaryKey{Columns: []string{"a"}}, PrimaryKey{Columns: []string{"a", "b"}}) {
		t.Error("PKs of different length must not be equal")
	}
}

func TestPKEqual_DifferentOrder(t *testing.T) {
	if pkEqual(PrimaryKey{Columns: []string{"a", "b"}}, PrimaryKey{Columns: []string{"b", "a"}}) {
		t.Error("PKs with different column order must not be equal (composite PK semantics matter)")
	}
}

func TestIndexEqual_OpclassDefaultsTreatedEqual(t *testing.T) {
	a := Index{Columns: []IndexColumn{{Name: "x"}}}
	b := Index{Columns: []IndexColumn{{Name: "x"}}, Opclasses: []string{""}}
	if !indexEqual(a, b) {
		t.Error(`empty opclasses ≡ explicit ""`)
	}
}

func TestFKEqual_DefaultActionNormalised(t *testing.T) {
	a := ForeignKey{Columns: []string{"x"}, RefTable: "t", RefColumns: []string{"id"}}
	b := ForeignKey{Columns: []string{"x"}, RefTable: "t", RefColumns: []string{"id"}, OnDelete: "NO ACTION", OnUpdate: "NO ACTION"}
	if !fkEqual(a, b) {
		t.Error(`empty action ≡ "NO ACTION"`)
	}
}

// ---------- output helpers ----------

func opSummary(ops []Op) string {
	var b strings.Builder
	for i, op := range ops {
		fmt.Fprintf(&b, "  %2d: %s", i, op.Description())
		if op.Destructive() {
			b.WriteString("  [DESTRUCTIVE]")
		}
		b.WriteString("\n")
	}
	return b.String()
}

// TestCheckEqual_BooleanOperandParens pins the comparison of a check
// with what PG stores: the parentheses PG adds around the operands of
// AND, OR and NOT are ignored, precedence is honoured (AND binds
// tighter than OR, so `a or (b and c)` reads back for `a or b and c`
// while `(a or b) and c` does not), grouping the author needs is not,
// and a quoted literal is text.
func TestCheckEqual_BooleanOperandParens(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"(author_id IS NOT NULL) OR (author_address IS NOT NULL)", "author_id is not null or author_address is not null", true},
		{"(a > 0) AND (b < 5)", "a > 0 and b < 5", true},
		{"NOT (a = b)", "not a = b", true},
		{"((a IS NULL) OR (b IS NULL)) AND (c > 0)", "(a is null or b is null) and c > 0", true},
		{"(template_id IS NULL) <> (ticket_kind IS NULL)", "(template_id is null) <> (ticket_kind is null)", true},
		{"effect IN ('allow', 'deny')", "effect in ('allow','deny')", true},

		// Redundant AND-inside-OR: OR is the loosest boolean operator, so
		// the parens around `b and c` cannot change the parse and go.
		{"a or (b and c)", "a or b and c", true},
		// OR-inside-AND: AND binds tighter than OR, so stripping would
		// change the parse — the parens stay and the forms differ.
		{"(a or b) and c", "a or b and c", false},
		{"(a + b) * c", "a + (b * c)", false},
		{"price > 0", "price >= 0", false},
		{"a is not null or b is not null", "a is not null and b is not null", false},
		{"note = '(x) or (y)'", "note = 'x or y'", false},
	}
	for _, c := range cases {
		got := checkEqual(Check{Expr: c.a}, Check{Expr: c.b})
		if got != c.want {
			t.Errorf("checkEqual(%q, %q) = %v, want %v (canon %q vs %q)",
				c.a, c.b, got, c.want, canonCheck(c.a), canonCheck(c.b))
		}
	}
}

// TestCanonCheck_KeepsNeededParens checks that a pair whose removal
// could change the parse survives canonicalisation (spaces beside
// parentheses are stripped by the existing punctuation pass).
func TestCanonCheck_KeepsNeededParens(t *testing.T) {
	cases := map[string]string{
		"(template_id IS NULL) <> (ticket_kind IS NULL)": "(template_id is null)<>(ticket_kind is null)",
		"lower(name) = 'x' or (a)":                       "lower(name)= 'x' or a",
		"note = 'it''s (x) or (y)' and (a)":              "note = 'it''s(x)or(y)' and a",
		"brand(x) or y":                                  "brand(x)or y",
	}
	for in, want := range cases {
		if got := canonCheck(in); got != want {
			t.Errorf("canonCheck(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestCheckEqual_TicketCommentsLiveRoundTrip is bug 78ce5d43 end to
// end: the stored form exactly as the live database returns it —
// `CHECK (((author_id IS NOT NULL) OR (author_address IS NOT NULL)))` —
// goes through the introspection path (strip CHECK, normaliseExpr) and
// must compare equal to the flat DSL form, or every plan carries a
// phantom DropCheck plus AddCheck for the ticketcomments constraint.
func TestCheckEqual_TicketCommentsLiveRoundTrip(t *testing.T) {
	stored := "CHECK (((author_id IS NOT NULL) OR (author_address IS NOT NULL)))"
	live := normaliseExpr(strings.TrimPrefix(stored, "CHECK"))
	if !checkEqual(Check{Expr: live}, Check{Expr: "author_id is not null or author_address is not null"}) {
		t.Errorf("live form %q must compare equal to the DSL form (canon %q)",
			live, canonCheck(live))
	}
}

// TestDiff_CheckPrecedenceIsNotNoOp pins that canonCheck honours
// precedence instead of stripping every boolean pair: the
// OR-inside-AND shape differs from its flattened form (a real change:
// DropCheck plus AddCheck), while the redundant AND-inside-OR shape
// compares equal (no ops).
func TestDiff_CheckPrecedenceIsNotNoOp(t *testing.T) {
	checkTable := func(expr string) Schema {
		return Schema{Tables: []Table{{
			Name:   "t",
			Checks: []Check{{Name: "t_expr_check", Expr: expr}},
		}}}
	}
	ops := Diff(checkTable("((a or b) and c)"), checkTable("(a or b and c)"))
	if kinds := opKinds(ops); len(ops) != 2 || kinds[0] != "DropCheck" || kinds[1] != "AddCheck" {
		t.Fatalf("(a or b) and c vs a or b and c must be a check swap, got %d ops:\n%s",
			len(ops), opSummary(ops))
	}
	if ops := Diff(checkTable("a or (b and c)"), checkTable("a or b and c")); len(ops) != 0 {
		t.Fatalf("a or (b and c) vs a or b and c must be a no-op, got %d ops:\n%s",
			len(ops), opSummary(ops))
	}
}
