package parser

import (
	"strings"
	"testing"
)

func TestParse_Errors(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want string // substring the error must contain; "" means expect success
	}{
		{"valid minimal", "table Users {\n  id uuid pk\n}\n", ""},
		{"no pk", "table Users {\n  email text\n}\n", "exactly one pk"},
		{"two pks", "table Users {\n  id uuid pk\n  alt uuid pk\n}\n", "exactly one pk"},
		{"duplicate field", "table Users {\n  id uuid pk\n  id text\n}\n", "duplicate field"},
		{"duplicate enum value", "table Users {\n  id uuid pk\n  kind enum(a, b, a)\n}\n", "duplicate enum value"},
		{"dangling fk table", "table Users {\n  id uuid pk\n  gid uuid ->Groups.id\n}\n", "unknown table"},
		{"dangling fk field", "table Groups {\n  id uuid pk\n}\ntable Users {\n  id uuid pk\n  g uuid ->Groups.slug\n}\n", "unknown field"},
		{"fk type mismatch", "table Groups {\n  id uuid pk\n}\ntable Users {\n  id uuid pk\n  g text ->Groups.id\n}\n", "foreign key"},
		{"scoped without group_id", "table Invoices {\n  id uuid pk\n  @scoped\n}\n", "group_id"},
		{"reserved table name", "table Query {\n  id uuid pk\n}\n", "reserved"},
		{"unknown type", "table Users {\n  id uuid pk\n  x frobnicate\n}\n", "unknown type"},
		{"unknown token", "table Users {\n  id uuid pk wat\n}\n", "unknown token"},
		{"unknown directive", "table Users {\n  id uuid pk\n  @sparkle\n}\n", "unknown directive"},
		{"duplicate table", "table Users {\n  id uuid pk\n}\ntable Users {\n  id uuid pk\n}\n", "duplicate table"},
		{"unclosed table", "table Users {\n  id uuid pk\n", "never closed"},
		{"field outside table", "id uuid pk\n", "outside a table"},
		{"stray closing brace", "}\n", "without an open table"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse("test.dsl", []byte(tc.src))
			if tc.want == "" {
				if err != nil {
					t.Fatalf("Parse: unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("Parse: expected an error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Parse error = %q, want a substring %q", err.Error(), tc.want)
			}
		})
	}
}

func TestParse_ErrorLocation(t *testing.T) {
	_, err := Parse("schema.dsl", []byte("table Users {\n  id uuid pk\n  bad frobnicate\n}\n"))
	if err == nil {
		t.Fatal("Parse: expected an error")
	}
	if !strings.HasPrefix(err.Error(), "schema.dsl:3:") {
		t.Fatalf("Parse error = %q, want it to start with \"schema.dsl:3:\"", err.Error())
	}
}

// TestParse_DateAndTimeBaseTypes confirms the DSL accepts `date` and
// `time` as field types and the IR records the right Base string. These
// distinguish calendar dates and wall-clock times from the existing
// `timestamptz` (full instant + zone) so date / time pickers downstream
// can bind to native types.
func TestParse_DateAndTimeBaseTypes(t *testing.T) {
	src := `table Hours {
  id        uuid pk
  effective date
  open      time
  close     time
}
`
	s, err := Parse("t.dsl", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	tbl := s.Tables["Hours"]
	if got := tbl.FieldsByName["effective"].Type.Base; got != "date" {
		t.Errorf("effective.Base = %q, want \"date\"", got)
	}
	if got := tbl.FieldsByName["open"].Type.Base; got != "time" {
		t.Errorf("open.Base = %q, want \"time\"", got)
	}
}

func TestParse_FieldTokens(t *testing.T) {
	src := `table Invoices {
  id      uuid     pk default(gen_random_uuid())
  amount  decimal  check(amount > 0) filter sort abac
  status  enum(draft, submitted, approved)  filter
  ref     uuid     ?  ->Invoices.id
  secret  text     hidden unique  "do not expose"
}
`
	s, err := Parse("test.dsl", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	tbl, ok := s.Tables["Invoices"]
	if !ok {
		t.Fatal("table Invoices is missing")
	}
	if len(tbl.Fields) != 5 {
		t.Fatalf("got %d fields, want 5", len(tbl.Fields))
	}

	id := tbl.FieldsByName["id"]
	if !id.PrimaryKey || id.Type.Base != "uuid" || id.Default != "gen_random_uuid()" {
		t.Fatalf("id parsed wrong: %+v", *id)
	}
	amount := tbl.FieldsByName["amount"]
	if amount.Check != "amount > 0" || !amount.Filterable || !amount.Sortable || !amount.ABACTarget {
		t.Fatalf("amount parsed wrong: %+v", *amount)
	}
	status := tbl.FieldsByName["status"]
	if status.Type.Base != "enum" || len(status.Type.EnumValues) != 3 ||
		status.Type.EnumValues[0] != "draft" || status.Type.EnumValues[2] != "approved" {
		t.Fatalf("status enum parsed wrong: %+v", status.Type)
	}
	ref := tbl.FieldsByName["ref"]
	if !ref.Nullable || ref.References == nil ||
		ref.References.Table != "Invoices" || ref.References.Field != "id" {
		t.Fatalf("ref parsed wrong: %+v", *ref)
	}
	secret := tbl.FieldsByName["secret"]
	if !secret.Hidden || !secret.Unique || secret.Description != "do not expose" {
		t.Fatalf("secret parsed wrong: %+v", *secret)
	}
}

func TestParse_Directives(t *testing.T) {
	src := `table Invoices {
  id        uuid  pk
  group_id  uuid  ->Invoices.id
  @timestamps
  @scoped
  @audit
  @permissions(read: member, write: admin)
}
`
	s, err := Parse("test.dsl", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	d := s.Tables["Invoices"].Directives
	if !d.Timestamps || !d.Scoped || !d.Audit {
		t.Fatalf("directives not all set: %+v", d)
	}
	if d.Permissions == nil || d.Permissions.Read != "member" || d.Permissions.Write != "admin" {
		t.Fatalf("@permissions parsed wrong: %+v", d.Permissions)
	}
}

func TestParse_ValidateModifier(t *testing.T) {
	src := `table Persons {
  id    uuid pk
  name  text validate(required, min=3)
  email text validate(email)
  age   int  validate(gte=0, lte=130)
}
`
	s, err := Parse("t.dsl", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	tbl := s.Tables["Persons"]
	name := tbl.FieldsByName["name"]
	if len(name.Validators) != 2 ||
		name.Validators[0].Kind != "required" ||
		name.Validators[1].Kind != "min" ||
		len(name.Validators[1].Args) != 1 || name.Validators[1].Args[0] != "3" {
		t.Errorf("name Validators = %+v", name.Validators)
	}
	age := tbl.FieldsByName["age"]
	if len(age.Validators) != 2 ||
		age.Validators[0].Kind != "gte" || age.Validators[0].Args[0] != "0" ||
		age.Validators[1].Kind != "lte" || age.Validators[1].Args[0] != "130" {
		t.Errorf("age Validators = %+v", age.Validators)
	}
}

func TestParse_ValidateUnknownRule(t *testing.T) {
	src := `table T {
  id uuid pk
  x  text validate(frobnicate)
}
`
	_, err := Parse("t.dsl", []byte(src))
	if err == nil || !strings.Contains(err.Error(), "unknown validate rule") {
		t.Fatalf("err = %v, want 'unknown validate rule'", err)
	}
}

func TestParse_CompositeUnique(t *testing.T) {
	src := `table TemplateFields {
  id           uuid pk
  template_id  uuid
  field_name   text
  @unique(template_id, field_name)
}
`
	s, err := Parse("test.dsl", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	got := s.Tables["TemplateFields"].Directives.CompositeUniques
	if len(got) != 1 || strings.Join(got[0], ",") != "template_id,field_name" {
		t.Fatalf("CompositeUniques = %v, want [[template_id field_name]]", got)
	}
}

func TestParse_CompositeUniqueErrors(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want string
	}{
		{
			"unknown column",
			"table T {\n  id uuid pk\n  a text\n  @unique(a, missing)\n}\n",
			"unknown column",
		},
		{
			"single column",
			"table T {\n  id uuid pk\n  a text\n  @unique(a)\n}\n",
			"requires at least two columns",
		},
		{
			"repeated column",
			"table T {\n  id uuid pk\n  a text\n  b text\n  @unique(a, a)\n}\n",
			"is repeated",
		},
		{
			"empty column",
			"table T {\n  id uuid pk\n  a text\n  @unique(a, )\n}\n",
			"empty column",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse("t.dsl", []byte(tc.src))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestParse_FieldsByNameInvariant(t *testing.T) {
	s, err := Parse("test.dsl", []byte("table T {\n  id uuid pk\n  a text\n  b int\n}\n"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	tbl := s.Tables["T"]
	if len(tbl.FieldsByName) != len(tbl.Fields) {
		t.Fatalf("FieldsByName has %d entries, Fields has %d", len(tbl.FieldsByName), len(tbl.Fields))
	}
	for i := range tbl.Fields {
		if got := tbl.FieldsByName[tbl.Fields[i].Name]; got != &tbl.Fields[i] {
			t.Fatalf("FieldsByName[%q] does not point at Fields[%d]", tbl.Fields[i].Name, i)
		}
	}
}

func TestTableNames_Sorted(t *testing.T) {
	src := "table Zebra {\n  id uuid pk\n}\ntable Apple {\n  id uuid pk\n}\ntable Mango {\n  id uuid pk\n}\n"
	s, err := Parse("test.dsl", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got := strings.Join(s.TableNames(), ","); got != "Apple,Mango,Zebra" {
		t.Fatalf("TableNames = %q, want \"Apple,Mango,Zebra\"", got)
	}
}

func TestParse_CanonicalSchema(t *testing.T) {
	s, err := Parse("schema.dsl", []byte(canonicalSchema))
	if err != nil {
		t.Fatalf("Parse canonical schema: %v", err)
	}
	if got := strings.Join(s.TableNames(), ","); got != "ApiKeys,GroupRoles,Groups,Invoices,Memberships,RolePermissions,Users" {
		t.Fatalf("TableNames = %q", got)
	}
	inv := s.Tables["Invoices"]
	if !inv.Directives.Scoped || !inv.Directives.Audit || !inv.Directives.Timestamps {
		t.Fatalf("Invoices directives wrong: %+v", inv.Directives)
	}
	if inv.Directives.Permissions == nil || inv.Directives.Permissions.Read != "member" {
		t.Fatalf("Invoices @permissions wrong: %+v", inv.Directives.Permissions)
	}
	if !s.Tables["Users"].FieldsByName["password"].Hidden {
		t.Fatal("Users.password should be hidden")
	}
	if s.Tables["Invoices"].FieldsByName["status"].Type.Base != "enum" {
		t.Fatal("Invoices.status should be an enum")
	}
}

func TestParse_TimestampsExpansion(t *testing.T) {
	s, err := Parse("t.dsl", []byte("table Posts {\n  id uuid pk\n  @timestamps\n}\n"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	posts := s.Tables["Posts"]
	if len(posts.Fields) != 3 {
		t.Fatalf("Posts has %d fields, want 3 (id + created_at + updated_at)", len(posts.Fields))
	}
	for _, col := range []string{"created_at", "updated_at"} {
		f, ok := posts.FieldsByName[col]
		if !ok {
			t.Fatalf("@timestamps did not add %q", col)
		}
		if f.Type.Base != "timestamptz" {
			t.Errorf("%s: type = %q, want timestamptz", col, f.Type.Base)
		}
	}
}

const canonicalSchema = `table Users {
  id          uuid     pk  default(gen_random_uuid())
  email       text         unique filter                "Login email"
  password    text         hidden                       "Bcrypt hash, never in GraphQL output"
  kind        text         default('human')             "human | plugin"
  created_at  timestamptz  default(now()) sort
}

table Groups {
  id          uuid     pk  default(gen_random_uuid())
  name        text         filter
  kind        text         filter                       "company | department | team | class"
  path        ltree        unique                       "Auto-managed, do not set manually"

  @timestamps
}

table GroupRoles {
  id          uuid     pk  default(gen_random_uuid())
  group_id    uuid         ->Groups.id
  name        text         filter

  @timestamps
}

table RolePermissions {
  id             uuid  pk  default(gen_random_uuid())
  group_role_id  uuid      ->GroupRoles.id
  resource       text      filter
  action         text      filter
  effect         text      check(effect in ('allow','deny'))
  conditions     jsonb  ?
}

table Memberships {
  id             uuid  pk  default(gen_random_uuid())
  user_id        uuid      ->Users.id
  group_id       uuid      ->Groups.id
  group_role_id  uuid      ->GroupRoles.id

  @timestamps
}

table ApiKeys {
  id          uuid        pk  default(gen_random_uuid())
  user_id     uuid            ->Users.id
  key_hash    text            unique
  name        text                                      "Human-readable identifier"
  last_used   timestamptz  ?
  expires_at  timestamptz  ?
  created_at  timestamptz     default(now())
}

table Invoices {
  id         uuid     pk   default(gen_random_uuid())
  amount     decimal       check(amount > 0)  filter sort abac
  status     enum(draft, submitted, approved, rejected)  filter
  owner_id   uuid          ->Users.id  abac
  group_id   uuid          ->Groups.id

  @timestamps
  @scoped
  @permissions(read: member, write: admin)
  @audit
}
`

func TestParse_PersonalDirective(t *testing.T) {
	src := `table Users {
  id uuid pk
}
table Notes {
  id           uuid pk
  recipient_id uuid ->Users.id
  @personal(recipient_id)
}
`
	s, err := Parse("test.dsl", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got := s.Tables["Notes"].Directives.Personal; got != "recipient_id" {
		t.Fatalf("Personal = %q, want recipient_id", got)
	}
}

func TestParse_PersonalErrors(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want string
	}{
		{
			"missing column",
			"table Users {\n  id uuid pk\n}\ntable Notes {\n  id uuid pk\n  @personal(recipient_id)\n}\n",
			`table "Notes" @personal references missing column`,
		},
		{
			"wrong type",
			"table Users {\n  id uuid pk\n}\ntable Notes {\n  id uuid pk\n  recipient_id text ->Users.id\n  @personal(recipient_id)\n}\n",
			`table "Notes" @personal column "recipient_id" must be uuid`,
		},
		{
			"not a foreign key",
			"table Users {\n  id uuid pk\n}\ntable Notes {\n  id uuid pk\n  recipient_id uuid\n  @personal(recipient_id)\n}\n",
			`table "Notes" @personal column "recipient_id" must reference Users.id`,
		},
		{
			"foreign key to another table",
			"table Users {\n  id uuid pk\n}\ntable Groups {\n  id uuid pk\n}\ntable Notes {\n  id uuid pk\n  recipient_id uuid ->Groups.id\n  @personal(recipient_id)\n}\n",
			`table "Notes" @personal column "recipient_id" must reference Users.id`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse("t.dsl", []byte(tc.src))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want substring %q", err, tc.want)
			}
		})
	}
}
