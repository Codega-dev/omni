package migration

import (
	"strings"
	"testing"
)

// Every op-level test pins the exact SQL string. The migrator runs
// these statements verbatim against production Postgres, so character-
// for-character pinning is the right discipline: any drift here either
// breaks an integration test (the safety net) or, worse, silently
// changes what runs in prod.

func TestCreateTable_BasicColumns(t *testing.T) {
	op := CreateTable{Table: Table{
		Name: "users",
		Columns: []Column{
			{Name: "id", Type: "uuid", Nullable: false, Default: "gen_random_uuid()"},
			{Name: "email", Type: "text", Nullable: false},
			{Name: "bio", Type: "text", Nullable: true},
		},
	}}
	want := `CREATE TABLE "users" (
  "id" uuid NOT NULL DEFAULT gen_random_uuid(),
  "email" text NOT NULL,
  "bio" text
)`
	if got := op.SQL(); got != want {
		t.Errorf("SQL mismatch\nwant: %q\ngot:  %q", want, got)
	}
	if op.Destructive() {
		t.Error("CreateTable must not be destructive")
	}
	if op.Description() != "create table users" {
		t.Errorf("Description: %q", op.Description())
	}
}

func TestCreateTable_VectorAndLtreeAndJSONB(t *testing.T) {
	op := CreateTable{Table: Table{
		Name: "chunks",
		Columns: []Column{
			{Name: "id", Type: "uuid", Default: "gen_random_uuid()"},
			{Name: "path", Type: "ltree", Nullable: true},
			{Name: "embedding", Type: "vector(384)", Nullable: true},
			{Name: "meta", Type: "jsonb", Nullable: true},
		},
	}}
	got := op.SQL()
	for _, want := range []string{
		`"path" ltree`,
		`"embedding" vector(384)`,
		`"meta" jsonb`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}

func TestDropTable(t *testing.T) {
	op := DropTable{Name: "users"}
	if got, want := op.SQL(), `DROP TABLE "users" CASCADE`; got != want {
		t.Errorf("SQL: %q want %q", got, want)
	}
	if !op.Destructive() {
		t.Error("DropTable must be destructive")
	}
}

func TestAddColumn_DestructiveClassification(t *testing.T) {
	cases := []struct {
		name        string
		col         Column
		wantSQL     string
		wantDestruct bool
	}{
		{
			name:    "nullable no default — safe",
			col:     Column{Name: "slug", Type: "text", Nullable: true},
			wantSQL: `ALTER TABLE "orgs" ADD COLUMN "slug" text`,
		},
		{
			name:         "not null no default — destructive (fails on populated table)",
			col:          Column{Name: "slug", Type: "text", Nullable: false},
			wantSQL:      `ALTER TABLE "orgs" ADD COLUMN "slug" text NOT NULL`,
			wantDestruct: true,
		},
		{
			name:    "not null with default — safe (PG backfills)",
			col:     Column{Name: "slug", Type: "text", Nullable: false, Default: "''"},
			wantSQL: `ALTER TABLE "orgs" ADD COLUMN "slug" text NOT NULL DEFAULT ''`,
		},
		{
			name:    "nullable with default — safe",
			col:     Column{Name: "created_at", Type: "timestamptz", Nullable: true, Default: "now()"},
			wantSQL: `ALTER TABLE "orgs" ADD COLUMN "created_at" timestamptz DEFAULT now()`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			op := AddColumn{Table: "orgs", Column: tc.col}
			if got := op.SQL(); got != tc.wantSQL {
				t.Errorf("SQL mismatch\nwant: %q\ngot:  %q", tc.wantSQL, got)
			}
			if op.Destructive() != tc.wantDestruct {
				t.Errorf("Destructive = %v, want %v", op.Destructive(), tc.wantDestruct)
			}
		})
	}
}

func TestDropColumn(t *testing.T) {
	op := DropColumn{Table: "orgs", Column: "slug"}
	if got, want := op.SQL(), `ALTER TABLE "orgs" DROP COLUMN "slug"`; got != want {
		t.Errorf("SQL: %q want %q", got, want)
	}
	if !op.Destructive() {
		t.Error("DropColumn must be destructive")
	}
}

func TestRenameColumn(t *testing.T) {
	op := RenameColumn{Table: "tickets", From: "reporter_id", To: "owner_user_id"}
	want := `ALTER TABLE "tickets" RENAME COLUMN "reporter_id" TO "owner_user_id"`
	if got := op.SQL(); got != want {
		t.Errorf("SQL: %q want %q", got, want)
	}
	if got, want := op.Description(), "rename column tickets.reporter_id → owner_user_id"; got != want {
		t.Errorf("Description: %q want %q", got, want)
	}
	if op.Destructive() {
		t.Error("RenameColumn must not be destructive (Postgres carries constraints and indexes along)")
	}
	if strings.Contains(op.SQL(), ";") {
		t.Error("SQL must not contain a semicolon (the caller frames statements)")
	}
}

func TestAlterColumnType(t *testing.T) {
	op := AlterColumnType{Table: "items", Column: "price", NewType: "numeric"}
	want := `ALTER TABLE "items" ALTER COLUMN "price" TYPE numeric`
	if got := op.SQL(); got != want {
		t.Errorf("SQL: %q want %q", got, want)
	}
	if !op.Destructive() {
		t.Error("AlterColumnType must be destructive (cast may fail at runtime)")
	}
}

func TestAlterColumnNullable_BothDirections(t *testing.T) {
	set := AlterColumnNullable{Table: "users", Column: "email", Nullable: false}
	if got, want := set.SQL(), `ALTER TABLE "users" ALTER COLUMN "email" SET NOT NULL`; got != want {
		t.Errorf("SET NOT NULL SQL: %q want %q", got, want)
	}
	if !set.Destructive() {
		t.Error("SET NOT NULL must be destructive (existing nulls would fail)")
	}

	drop := AlterColumnNullable{Table: "users", Column: "bio", Nullable: true}
	if got, want := drop.SQL(), `ALTER TABLE "users" ALTER COLUMN "bio" DROP NOT NULL`; got != want {
		t.Errorf("DROP NOT NULL SQL: %q want %q", got, want)
	}
	if drop.Destructive() {
		t.Error("DROP NOT NULL must NOT be destructive")
	}
}

func TestAlterColumnDefault_SetAndDrop(t *testing.T) {
	set := AlterColumnDefault{Table: "users", Column: "created_at", Default: "now()"}
	if got, want := set.SQL(), `ALTER TABLE "users" ALTER COLUMN "created_at" SET DEFAULT now()`; got != want {
		t.Errorf("SET DEFAULT SQL: %q want %q", got, want)
	}
	if set.Destructive() {
		t.Error("SET DEFAULT must not be destructive")
	}

	drop := AlterColumnDefault{Table: "users", Column: "created_at", Default: ""}
	if got, want := drop.SQL(), `ALTER TABLE "users" ALTER COLUMN "created_at" DROP DEFAULT`; got != want {
		t.Errorf("DROP DEFAULT SQL: %q want %q", got, want)
	}
	if drop.Destructive() {
		t.Error("DROP DEFAULT must not be destructive")
	}
}

func TestAddPrimaryKey_NamedAndSynthesised(t *testing.T) {
	named := AddPrimaryKey{Table: "users", Name: "users_pkey", Columns: []string{"id"}}
	want := `ALTER TABLE "users" ADD CONSTRAINT "users_pkey" PRIMARY KEY ("id")`
	if got := named.SQL(); got != want {
		t.Errorf("SQL: %q want %q", got, want)
	}

	syn := AddPrimaryKey{Table: "users", Columns: []string{"id"}}
	want = `ALTER TABLE "users" ADD PRIMARY KEY ("id")`
	if got := syn.SQL(); got != want {
		t.Errorf("SQL: %q want %q", got, want)
	}

	composite := AddPrimaryKey{Table: "membership", Columns: []string{"user_id", "org_id"}}
	want = `ALTER TABLE "membership" ADD PRIMARY KEY ("user_id", "org_id")`
	if got := composite.SQL(); got != want {
		t.Errorf("SQL: %q want %q", got, want)
	}
}

func TestDropPrimaryKey(t *testing.T) {
	op := DropPrimaryKey{Table: "users", Name: "users_pkey"}
	want := `ALTER TABLE "users" DROP CONSTRAINT "users_pkey"`
	if got := op.SQL(); got != want {
		t.Errorf("SQL: %q want %q", got, want)
	}
	if !op.Destructive() {
		t.Error("DropPrimaryKey must be destructive")
	}
}

func TestCreateIndex_BtreeNoUsing(t *testing.T) {
	// btree is PG's default; the emitter must NOT emit USING btree
	// (matches pg_dump output, which also omits it).
	op := CreateIndex{
		Table: "orgs",
		Index: Index{
			Name:    "orgs_name_idx",
			Method:  "btree",
			Columns: []IndexColumn{{Name: "name"}},
		},
	}
	want := `CREATE INDEX "orgs_name_idx" ON "orgs" ("name")`
	if got := op.SQL(); got != want {
		t.Errorf("SQL: %q want %q", got, want)
	}
}

func TestCreateIndex_UniqueAndComposite(t *testing.T) {
	op := CreateIndex{
		Table: "membership",
		Index: Index{
			Name:    "membership_user_org_key",
			Unique:  true,
			Columns: []IndexColumn{{Name: "user_id"}, {Name: "org_id"}},
		},
	}
	want := `CREATE UNIQUE INDEX "membership_user_org_key" ON "membership" ("user_id", "org_id")`
	if got := op.SQL(); got != want {
		t.Errorf("SQL: %q want %q", got, want)
	}
}

func TestCreateIndex_GISTAndGIN(t *testing.T) {
	gist := CreateIndex{
		Table: "orgs",
		Index: Index{
			Name:    "orgs_path_gist",
			Method:  "gist",
			Columns: []IndexColumn{{Name: "path"}},
		},
	}
	want := `CREATE INDEX "orgs_path_gist" ON "orgs" USING gist ("path")`
	if got := gist.SQL(); got != want {
		t.Errorf("GIST SQL: %q want %q", got, want)
	}

	gin := CreateIndex{
		Table: "items",
		Index: Index{
			Name:    "items_meta_gin",
			Method:  "gin",
			Columns: []IndexColumn{{Name: "meta"}},
		},
	}
	want = `CREATE INDEX "items_meta_gin" ON "items" USING gin ("meta")`
	if got := gin.SQL(); got != want {
		t.Errorf("GIN SQL: %q want %q", got, want)
	}
}

func TestCreateIndex_HNSWWithVectorOpclass(t *testing.T) {
	// This is the pgvector-specific shape the existing atlas.go
	// emits. The opclass selects cosine distance (vs L2 or inner
	// product) and matches the `<=>` operator OpVectorNear uses.
	op := CreateIndex{
		Table: "chunks",
		Index: Index{
			Name:      "chunks_embedding_hnsw",
			Method:    "hnsw",
			Columns:   []IndexColumn{{Name: "embedding"}},
			Opclasses: []string{"vector_cosine_ops"},
		},
	}
	want := `CREATE INDEX "chunks_embedding_hnsw" ON "chunks" USING hnsw ("embedding" vector_cosine_ops)`
	if got := op.SQL(); got != want {
		t.Errorf("SQL: %q want %q", got, want)
	}
}

func TestCreateIndex_ExpressionIndex(t *testing.T) {
	// The full-text search index from the existing atlas.go path.
	op := CreateIndex{
		Table: "articles",
		Index: Index{
			Name:   "articles_body_tsvector_gin",
			Method: "gin",
			Columns: []IndexColumn{
				{Expression: "to_tsvector('english', body)"},
			},
		},
	}
	want := `CREATE INDEX "articles_body_tsvector_gin" ON "articles" USING gin ((to_tsvector('english', body)))`
	if got := op.SQL(); got != want {
		t.Errorf("SQL: %q want %q", got, want)
	}
}

func TestCreateIndex_PartialWhere(t *testing.T) {
	// Not driven by the current DSL but the introspector will see
	// these on drift; round-trip support keeps idempotency intact.
	op := CreateIndex{
		Table: "items",
		Index: Index{
			Name:    "items_active_idx",
			Columns: []IndexColumn{{Name: "id"}},
			Where:   "deleted_at IS NULL",
		},
	}
	want := `CREATE INDEX "items_active_idx" ON "items" ("id") WHERE deleted_at IS NULL`
	if got := op.SQL(); got != want {
		t.Errorf("SQL: %q want %q", got, want)
	}
}

func TestDropIndex(t *testing.T) {
	op := DropIndex{Name: "orgs_name_idx"}
	if got, want := op.SQL(), `DROP INDEX "orgs_name_idx"`; got != want {
		t.Errorf("SQL: %q want %q", got, want)
	}
	if !op.Destructive() {
		t.Error("DropIndex must be destructive (loses an index — performance regression at minimum)")
	}
}

func TestAddForeignKey_DefaultActions(t *testing.T) {
	op := AddForeignKey{
		Table: "items",
		FK: ForeignKey{
			Name:       "items_org_id_fkey",
			Columns:    []string{"org_id"},
			RefTable:   "orgs",
			RefColumns: []string{"id"},
		},
	}
	want := `ALTER TABLE "items" ADD CONSTRAINT "items_org_id_fkey" FOREIGN KEY ("org_id") REFERENCES "orgs" ("id") ON UPDATE NO ACTION ON DELETE NO ACTION`
	if got := op.SQL(); got != want {
		t.Errorf("SQL: %q want %q", got, want)
	}
	if op.Destructive() {
		t.Error("AddForeignKey must not be destructive")
	}
}

func TestAddForeignKey_ExplicitActions(t *testing.T) {
	op := AddForeignKey{
		Table: "items",
		FK: ForeignKey{
			Name:       "items_org_id_fkey",
			Columns:    []string{"org_id"},
			RefTable:   "orgs",
			RefColumns: []string{"id"},
			OnDelete:   "CASCADE",
			OnUpdate:   "RESTRICT",
		},
	}
	want := `ALTER TABLE "items" ADD CONSTRAINT "items_org_id_fkey" FOREIGN KEY ("org_id") REFERENCES "orgs" ("id") ON UPDATE RESTRICT ON DELETE CASCADE`
	if got := op.SQL(); got != want {
		t.Errorf("SQL: %q want %q", got, want)
	}
}

func TestAddForeignKey_CompositeColumns(t *testing.T) {
	op := AddForeignKey{
		Table: "child",
		FK: ForeignKey{
			Name:       "child_parent_fkey",
			Columns:    []string{"parent_a", "parent_b"},
			RefTable:   "parent",
			RefColumns: []string{"a", "b"},
		},
	}
	want := `ALTER TABLE "child" ADD CONSTRAINT "child_parent_fkey" FOREIGN KEY ("parent_a", "parent_b") REFERENCES "parent" ("a", "b") ON UPDATE NO ACTION ON DELETE NO ACTION`
	if got := op.SQL(); got != want {
		t.Errorf("SQL: %q want %q", got, want)
	}
}

func TestDropForeignKey(t *testing.T) {
	op := DropForeignKey{Table: "items", Name: "items_org_id_fkey"}
	want := `ALTER TABLE "items" DROP CONSTRAINT "items_org_id_fkey"`
	if got := op.SQL(); got != want {
		t.Errorf("SQL: %q want %q", got, want)
	}
	if !op.Destructive() {
		t.Error("DropForeignKey must be destructive (relaxes referential integrity)")
	}
}

func TestAddCheck(t *testing.T) {
	op := AddCheck{
		Table: "items",
		Check: Check{Name: "items_price_check", Expr: "price > 0"},
	}
	want := `ALTER TABLE "items" ADD CONSTRAINT "items_price_check" CHECK (price > 0)`
	if got := op.SQL(); got != want {
		t.Errorf("SQL: %q want %q", got, want)
	}
	if op.Destructive() {
		t.Error("AddCheck must not be destructive (the structural change isn't; failure to apply is a separate matter)")
	}
}

func TestAddCheck_EnumExpression(t *testing.T) {
	// The shape the existing atlas.go emits for `enum(open, closed)`.
	op := AddCheck{
		Table: "items",
		Check: Check{Name: "items_status_enum", Expr: "status IN ('open', 'closed')"},
	}
	want := `ALTER TABLE "items" ADD CONSTRAINT "items_status_enum" CHECK (status IN ('open', 'closed'))`
	if got := op.SQL(); got != want {
		t.Errorf("SQL: %q want %q", got, want)
	}
}

func TestDropCheck(t *testing.T) {
	op := DropCheck{Table: "items", Name: "items_price_check"}
	want := `ALTER TABLE "items" DROP CONSTRAINT "items_price_check"`
	if got := op.SQL(); got != want {
		t.Errorf("SQL: %q want %q", got, want)
	}
	if !op.Destructive() {
		t.Error("DropCheck must be destructive")
	}
}

func TestQuoteIdent_EscapesEmbeddedQuote(t *testing.T) {
	// Defensive: the parser disallows quotes in identifiers, but the
	// introspector could in principle return one. Make sure the
	// emitter doesn't produce broken SQL if it ever happens.
	if got, want := quoteIdent(`weird"name`), `"weird""name"`; got != want {
		t.Errorf("quoteIdent: %q want %q", got, want)
	}
}

func TestQuoteIdents_ManyColumns(t *testing.T) {
	if got, want := quoteIdents([]string{"a", "b", "c"}), `"a", "b", "c"`; got != want {
		t.Errorf("quoteIdents: %q want %q", got, want)
	}
	if got, want := quoteIdents(nil), ``; got != want {
		t.Errorf("quoteIdents(nil): %q want %q", got, want)
	}
}

// TestColumnSpec_NullableNoDefault exercises the bare-minimum column.
func TestColumnSpec_NullableNoDefault(t *testing.T) {
	got := columnSpec(Column{Name: "x", Type: "text", Nullable: true})
	want := `"x" text`
	if got != want {
		t.Errorf("columnSpec: %q want %q", got, want)
	}
}

// TestOpInterfaceSatisfied confirms every concrete type implements Op.
// A compile-time check; if any signature drifts this test fails to
// build, which is the goal.
func TestOpInterfaceSatisfied(t *testing.T) {
	var ops = []Op{
		CreateTable{},
		DropTable{},
		AddColumn{},
		DropColumn{},
		RenameColumn{},
		AlterColumnType{},
		AlterColumnNullable{},
		AlterColumnDefault{},
		AddPrimaryKey{},
		DropPrimaryKey{},
		CreateIndex{},
		DropIndex{},
		AddForeignKey{},
		DropForeignKey{},
		AddCheck{},
		DropCheck{},
	}
	if len(ops) != 16 {
		t.Fatalf("expected 16 op types, found %d", len(ops))
	}
	// Touch each so the compiler doesn't complain about unused values
	// in the (empty) zero-value SQL outputs.
	for _, op := range ops {
		_ = op.Description()
		_ = op.Destructive()
	}
}
