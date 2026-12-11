package migration

import (
	"reflect"
	"testing"

	"example.com/omni/gen/parser"
)

func parseDesired(t *testing.T, dsl string) Schema {
	t.Helper()
	s, err := parser.Parse("t.dsl", []byte(dsl))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return BuildDesired(s)
}

func TestBuildDesired_SingleTableBasic(t *testing.T) {
	got := parseDesired(t, `
table Users {
  id    uuid pk default(gen_random_uuid())
  email text   unique
}
`)
	if len(got.Tables) != 1 {
		t.Fatalf("want 1 table, got %d", len(got.Tables))
	}
	tbl := got.Tables[0]
	if tbl.Name != "users" {
		t.Errorf("name = %q want %q", tbl.Name, "users")
	}

	// Columns: id and email. (sortSchema sorts by name → email, id)
	wantCols := []Column{
		{Name: "email", Type: "text", Nullable: false},
		{Name: "id", Type: "uuid", Nullable: false, Default: "gen_random_uuid()"},
	}
	if !reflect.DeepEqual(tbl.Columns, wantCols) {
		t.Errorf("Columns:\n got %+v\nwant %+v", tbl.Columns, wantCols)
	}

	if tbl.PrimaryKey == nil || tbl.PrimaryKey.Name != "users_pkey" {
		t.Errorf("PrimaryKey = %+v want users_pkey", tbl.PrimaryKey)
	}
	if !reflect.DeepEqual(tbl.PrimaryKey.Columns, []string{"id"}) {
		t.Errorf("PK columns = %v want [id]", tbl.PrimaryKey.Columns)
	}

	// One unique index on email; no other indexes (email isn't a FK
	// and has no filter/sort modifier).
	if len(tbl.Indexes) != 1 {
		t.Errorf("Indexes len = %d want 1; got %+v", len(tbl.Indexes), tbl.Indexes)
	}
	idx := tbl.Indexes[0]
	if idx.Name != "users_email_key" || !idx.Unique || idx.Method != "btree" {
		t.Errorf("email unique index wrong: %+v", idx)
	}
}

func TestBuildDesired_PrimitiveTypesMapToFormatTypeOutput(t *testing.T) {
	// The introspector reads `format_type(atttypid, atttypmod)` from
	// pg_attribute. BuildDesired's columnType must produce the exact
	// strings format_type returns, byte-for-byte — otherwise Diff
	// will see phantom type changes on every apply.
	got := parseDesired(t, `
table T {
  id  uuid pk
  a   text
  b   int
  c   decimal
  d   bool
  e   date
  f   time
  g   timestamptz
  h   jsonb
  p   ltree
}
`)
	cols := got.Tables[0].Columns
	wantByName := map[string]string{
		"id": "uuid",
		"a":  "text",
		"b":  "bigint",
		"c":  "numeric",
		"d":  "boolean",
		"e":  "date",
		"f":  "time without time zone",
		"g":  "timestamp with time zone",
		"h":  "jsonb",
		"p":  "ltree",
	}
	for _, c := range cols {
		if want := wantByName[c.Name]; c.Type != want {
			t.Errorf("column %s type = %q want %q (format_type's canonical form)",
				c.Name, c.Type, want)
		}
	}
}

func TestBuildDesired_VectorTypeIncludesDimension(t *testing.T) {
	got := parseDesired(t, `
table Chunks {
  id        uuid pk
  embedding vector(384)
}
`)
	col := got.Tables[0].FindColumn("embedding")
	if col == nil {
		t.Fatal("embedding column missing")
	}
	if col.Type != "vector(384)" {
		t.Errorf("vector type = %q want vector(384)", col.Type)
	}
	// HNSW index with cosine opclass.
	idx := got.Tables[0].FindIndex("chunks_embedding_hnsw")
	if idx == nil {
		t.Fatal("hnsw index missing")
	}
	if idx.Method != "hnsw" {
		t.Errorf("method = %q want hnsw", idx.Method)
	}
	if len(idx.Opclasses) != 1 || idx.Opclasses[0] != "vector_cosine_ops" {
		t.Errorf("opclasses = %v want [vector_cosine_ops]", idx.Opclasses)
	}
}

func TestBuildDesired_EnumProducesCheckConstraint(t *testing.T) {
	got := parseDesired(t, `
table Items {
  id     uuid pk
  status enum(open, closed, archived)
}
`)
	tbl := got.Tables[0]
	col := tbl.FindColumn("status")
	if col == nil || col.Type != "text" {
		t.Fatalf("enum column should be stored as text, got %+v", col)
	}
	ck := tbl.FindCheck("items_status_enum")
	if ck == nil {
		t.Fatal("enum check missing")
	}
	wantExpr := "status IN ('open', 'closed', 'archived')"
	if ck.Expr != wantExpr {
		t.Errorf("enum expr = %q want %q", ck.Expr, wantExpr)
	}
}

func TestBuildDesired_ExplicitCheckPreservesExpression(t *testing.T) {
	got := parseDesired(t, `
table Items {
  id    uuid pk
  price decimal check(price > 0)
}
`)
	ck := got.Tables[0].FindCheck("items_price_check")
	if ck == nil || ck.Expr != "price > 0" {
		t.Errorf("price check = %+v want expr 'price > 0'", ck)
	}
}

func TestBuildDesired_ForeignKey(t *testing.T) {
	got := parseDesired(t, `
table Orgs {
  id uuid pk default(gen_random_uuid())
}
table Items {
  id     uuid pk
  org_id uuid ->Orgs.id
}
`)
	items := got.FindTable("items")
	if items == nil {
		t.Fatal("items table missing")
	}
	fk := items.FindForeignKey("items_org_id_fkey")
	if fk == nil {
		t.Fatal("FK missing")
	}
	if !reflect.DeepEqual(fk.Columns, []string{"org_id"}) {
		t.Errorf("FK columns = %v want [org_id]", fk.Columns)
	}
	if fk.RefTable != "orgs" || !reflect.DeepEqual(fk.RefColumns, []string{"id"}) {
		t.Errorf("FK ref = %s.%v want orgs.[id]", fk.RefTable, fk.RefColumns)
	}
	if fk.OnDelete != "NO ACTION" || fk.OnUpdate != "NO ACTION" {
		t.Errorf("FK actions = %s/%s want NO ACTION/NO ACTION", fk.OnDelete, fk.OnUpdate)
	}
	// FK columns also get a btree index for join performance.
	if items.FindIndex("items_org_id_idx") == nil {
		t.Error("FK column missing btree index")
	}
}

func TestBuildDesired_FilterAndSortColumnsGetBtree(t *testing.T) {
	got := parseDesired(t, `
table Users {
  id    uuid pk
  email text   filter
  name  text   sort
}
`)
	tbl := got.Tables[0]
	if tbl.FindIndex("users_email_idx") == nil {
		t.Error("filter column missing btree index")
	}
	if tbl.FindIndex("users_name_idx") == nil {
		t.Error("sort column missing btree index")
	}
}

func TestBuildDesired_LtreeGetsGISTIndex(t *testing.T) {
	got := parseDesired(t, `
table Tree {
  id   uuid  pk
  path ltree
}
`)
	idx := got.Tables[0].FindIndex("tree_path_gist")
	if idx == nil || idx.Method != "gist" {
		t.Errorf("ltree GIST index wrong: %+v", idx)
	}
}

func TestBuildDesired_JSONBGetsGINIndex(t *testing.T) {
	got := parseDesired(t, `
table Items {
  id   uuid  pk
  meta jsonb
}
`)
	idx := got.Tables[0].FindIndex("items_meta_gin")
	if idx == nil || idx.Method != "gin" {
		t.Errorf("jsonb GIN index wrong: %+v", idx)
	}
}

func TestBuildDesired_SearchableProducesExpressionGIN(t *testing.T) {
	got := parseDesired(t, `
table Articles {
  id   uuid pk
  body text searchable
}
`)
	idx := got.Tables[0].FindIndex("articles_body_tsvector_gin")
	if idx == nil {
		t.Fatal("searchable expression index missing")
	}
	if idx.Method != "gin" {
		t.Errorf("method = %q want gin", idx.Method)
	}
	if len(idx.Columns) != 1 || idx.Columns[0].Expression != "to_tsvector('english', body)" {
		t.Errorf("columns = %+v want one expression to_tsvector('english', body)", idx.Columns)
	}
}

func TestBuildDesired_CompositeUnique(t *testing.T) {
	got := parseDesired(t, `
table TemplateFields {
  id          uuid pk
  template_id uuid
  field_name  text
  @unique(template_id, field_name)
}
`)
	idx := got.Tables[0].FindIndex("templatefields_template_id_field_name_key")
	if idx == nil {
		t.Fatal("composite unique missing")
	}
	if !idx.Unique || len(idx.Columns) != 2 ||
		idx.Columns[0].Name != "template_id" || idx.Columns[1].Name != "field_name" {
		t.Errorf("composite unique wrong: %+v", idx)
	}
}

func TestBuildDesired_AuditDirectiveEmitsAuditLogTable(t *testing.T) {
	got := parseDesired(t, `
table Items {
  id   uuid pk default(gen_random_uuid())
  name text
  @audit
}
`)
	audit := got.FindTable("audit_log")
	if audit == nil {
		t.Fatal("audit_log table missing")
	}
	// Spot-check the columns.
	for _, name := range []string{"id", "user_id", "action", "resource_type", "before_state", "ip_address", "occurred_at"} {
		if audit.FindColumn(name) == nil {
			t.Errorf("audit_log missing column %q", name)
		}
	}
	if audit.FindIndex("audit_log_occurred_at_idx") == nil {
		t.Error("audit_log missing occurred_at index")
	}
	if audit.FindIndex("audit_log_resource_idx") == nil {
		t.Error("audit_log missing resource index")
	}
	// inet type matters for ip_address.
	ip := audit.FindColumn("ip_address")
	if ip == nil || ip.Type != "inet" {
		t.Errorf("ip_address type = %+v want inet", ip)
	}
}

func TestBuildDesired_NoAuditDirectiveNoAuditLog(t *testing.T) {
	got := parseDesired(t, `
table Items {
  id uuid pk
}
`)
	if got.FindTable("audit_log") != nil {
		t.Error("audit_log emitted without any @audit directive")
	}
}

func TestBuildDesired_SortInvariant(t *testing.T) {
	// Tables must be sorted by name; every list inside a table must
	// be sorted by name. This is what makes Diff deterministic.
	got := parseDesired(t, `
table Zebras {
  id uuid pk
}
table Apples {
  id   uuid pk
  meta jsonb
}
table Mango {
  id   uuid pk
  path ltree
}
`)
	for i := 1; i < len(got.Tables); i++ {
		if got.Tables[i-1].Name >= got.Tables[i].Name {
			t.Errorf("tables not sorted: %s before %s", got.Tables[i-1].Name, got.Tables[i].Name)
		}
	}
	for _, tbl := range got.Tables {
		for i := 1; i < len(tbl.Columns); i++ {
			if tbl.Columns[i-1].Name >= tbl.Columns[i].Name {
				t.Errorf("%s columns not sorted: %s before %s",
					tbl.Name, tbl.Columns[i-1].Name, tbl.Columns[i].Name)
			}
		}
		for i := 1; i < len(tbl.Indexes); i++ {
			if tbl.Indexes[i-1].Name >= tbl.Indexes[i].Name {
				t.Errorf("%s indexes not sorted: %s before %s",
					tbl.Name, tbl.Indexes[i-1].Name, tbl.Indexes[i].Name)
			}
		}
	}
}

func TestBuildDesired_DeterministicAcrossRuns(t *testing.T) {
	// Same input → byte-equal output. The big property test relies
	// on this for round-trip idempotency.
	const dsl = `table Orgs {
  id   uuid  pk default(gen_random_uuid())
  name text  unique filter
  path ltree
}
table Items {
  id     uuid    pk default(gen_random_uuid())
  org_id uuid    ->Orgs.id
  price  decimal check(price > 0)
  status enum(open, closed)
  meta   jsonb
  @audit
}
`
	s1 := parseDesired(t, dsl)
	s2 := parseDesired(t, dsl)
	if !reflect.DeepEqual(s1, s2) {
		t.Errorf("BuildDesired not deterministic:\n%+v\nvs\n%+v", s1, s2)
	}
}

func TestBuildDesired_PrimaryKeyMatchesPGNamingConvention(t *testing.T) {
	// PG names auto-generated PKs as `<table>_pkey`. BuildDesired
	// must emit the same name so the introspected current state and
	// the desired state match by name.
	got := parseDesired(t, `
table Users {
  id uuid pk
}
`)
	if got.Tables[0].PrimaryKey == nil {
		t.Fatal("PK missing")
	}
	if got.Tables[0].PrimaryKey.Name != "users_pkey" {
		t.Errorf("PK name = %q want users_pkey", got.Tables[0].PrimaryKey.Name)
	}
}
