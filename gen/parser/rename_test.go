package parser

import (
	"strings"
	"testing"

	"example.com/omni/gen/ir"
)

const renameFixtureTable = `
table WorkflowStates {
  id          uuid pk default(gen_random_uuid())
  ticket_kind text ?  filter
  name        text    filter
  category    text    filter
  state_type  text ?  filter
}
`

func mustParseRename(t *testing.T, body string) ir.Schema {
	t.Helper()
	s, err := Parse("t.dsl", []byte(renameFixtureTable+body))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return s
}

func TestRename_ValidBlock(t *testing.T) {
	s := mustParseRename(t, `
rename WorkflowStates {
  match ticket_kind labels name changes_requested
  set   name malformed category dropped state_type dropped
  since "1.1"
}
`)
	if len(s.Renames) != 1 {
		t.Fatalf("renames = %d, want 1", len(s.Renames))
	}
	r := s.Renames[0]
	if r.Table != "WorkflowStates" {
		t.Errorf("table = %q, want WorkflowStates", r.Table)
	}
	wantMatch := []ir.RenameAssign{
		{Column: "ticket_kind", Value: "labels"},
		{Column: "name", Value: "changes_requested"},
	}
	if len(r.Match) != len(wantMatch) {
		t.Fatalf("match = %+v, want %+v", r.Match, wantMatch)
	}
	for i, want := range wantMatch {
		if r.Match[i] != want {
			t.Errorf("match[%d] = %+v, want %+v", i, r.Match[i], want)
		}
	}
	wantSet := []ir.RenameAssign{
		{Column: "name", Value: "malformed"},
		{Column: "category", Value: "dropped"},
		{Column: "state_type", Value: "dropped"},
	}
	if len(r.Set) != len(wantSet) {
		t.Fatalf("set = %+v, want %+v", r.Set, wantSet)
	}
	for i, want := range wantSet {
		if r.Set[i] != want {
			t.Errorf("set[%d] = %+v, want %+v", i, r.Set[i], want)
		}
	}
	if r.Since != "1.1" {
		t.Errorf("since = %q, want 1.1", r.Since)
	}
	if r.Line <= 0 {
		t.Errorf("line = %d, want the header's 1-based line", r.Line)
	}
}

func TestRename_SinceOptionalAndAccumulates(t *testing.T) {
	s := mustParseRename(t, `
rename WorkflowStates {
  match ticket_kind labels
  match name changes_requested
  set   name malformed
  set   category dropped
}
`)
	if len(s.Renames) != 1 {
		t.Fatalf("renames = %d, want 1", len(s.Renames))
	}
	r := s.Renames[0]
	if r.Since != "" {
		t.Errorf("since = %q, want empty when omitted", r.Since)
	}
	if len(r.Match) != 2 || r.Match[0].Column != "ticket_kind" || r.Match[1].Column != "name" {
		t.Errorf("repeated match lines must accumulate in order, got %+v", r.Match)
	}
	if len(r.Set) != 2 || r.Set[0].Column != "name" || r.Set[1].Column != "category" {
		t.Errorf("repeated set lines must accumulate in order, got %+v", r.Set)
	}
}

func TestRename_QuotedValues(t *testing.T) {
	s := mustParseRename(t, `
rename WorkflowStates {
  match name "In Review"
  set   name "In Review 2" category done
}
`)
	r := s.Renames[0]
	if len(r.Match) != 1 || r.Match[0].Value != "In Review" {
		t.Errorf("quoted match value not unquoted, got %+v", r.Match)
	}
	if len(r.Set) != 2 || r.Set[0].Value != "In Review 2" {
		t.Errorf("quoted set value not unquoted, got %+v", r.Set)
	}
}

func TestRename_MultipleBlocksKeepOrder(t *testing.T) {
	s := mustParseRename(t, `
rename WorkflowStates {
  match name a
  set   name b
}
rename WorkflowStates {
  match name c
  set   name d
  since "2.0"
}
`)
	if len(s.Renames) != 2 {
		t.Fatalf("renames = %d, want 2", len(s.Renames))
	}
	if s.Renames[0].Match[0].Value != "a" || s.Renames[1].Match[0].Value != "c" {
		t.Errorf("blocks out of order: %+v", s.Renames)
	}
	if s.Renames[1].Since != "2.0" {
		t.Errorf("second since = %q, want 2.0", s.Renames[1].Since)
	}
}

func TestRename_ForwardReference(t *testing.T) {
	// Block order carries no meaning: a rename may precede its table.
	s, err := Parse("t.dsl", []byte(`
rename WorkflowStates {
  match name a
  set   name b
}
`+renameFixtureTable))
	if err != nil {
		t.Fatalf("forward-declared rename must parse: %v", err)
	}
	if len(s.Renames) != 1 {
		t.Errorf("renames = %d, want 1", len(s.Renames))
	}
}

func TestRename_Errors(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"unclosed", "\nrename WorkflowStates {\n  match name a\n  set name b\n", "never closed"},
		{"no match", "\nrename WorkflowStates {\n  set name b\n}\n", "no match"},
		{"no set", "\nrename WorkflowStates {\n  match name a\n}\n", "no set"},
		{"unknown table", "\nrename Nope {\n  match name a\n  set name b\n}\n", `unknown table "Nope"`},
		{"unknown match column", "\nrename WorkflowStates {\n  match nope a\n  set name b\n}\n", `matches unknown column "nope"`},
		{"unknown set column", "\nrename WorkflowStates {\n  match name a\n  set nope b\n}\n", `sets unknown column "nope"`},
		{"set pk", "\nrename WorkflowStates {\n  match name a\n  set id b\n}\n", `primary key column "id"`},
		{"odd match", "\nrename WorkflowStates {\n  match name\n  set name b\n}\n", "has no value"},
		{"odd set", "\nrename WorkflowStates {\n  match name a\n  set name\n}\n", "has no value"},
		{"empty match", "\nrename WorkflowStates {\n  match\n  set name b\n}\n", "at least one"},
		{"empty set", "\nrename WorkflowStates {\n  match name a\n  set\n}\n", "at least one"},
		{"bad column", "\nrename WorkflowStates {\n  match na-me a\n  set name b\n}\n", "invalid column name"},
		{"bad value", "\nrename WorkflowStates {\n  match name a!\n  set name b\n}\n", "invalid value"},
		{"unterminated quote", "\nrename WorkflowStates {\n  match name \"abc\n  set name b\n}\n", "unterminated"},
		{"dup since", "\nrename WorkflowStates {\n  match name a\n  set name b\n  since \"1.1\"\n  since \"1.2\"\n}\n", "more than one since"},
		{"since arity", "\nrename WorkflowStates {\n  match name a\n  set name b\n  since \"1.1\" extra\n}\n", "exactly one value"},
		{"empty since", "\nrename WorkflowStates {\n  match name a\n  set name b\n  since \"\"\n}\n", "must not be empty"},
		{"unknown line", "\nrename WorkflowStates {\n  match name a\n  set name b\n  where x y\n}\n", "unknown rename line"},
		{"directive", "\nrename WorkflowStates {\n  match name a\n  set name b\n  @audit\n}\n", "not valid inside a rename block"},
		{"header no brace", "\nrename WorkflowStates\n  match name a\n  set name b\n}\n", "must end with"},
		{"header no table", "\nrename {\n  match name a\n  set name b\n}\n", "missing a table name"},
		{"header description", "\nrename WorkflowStates \"history\" {\n  match name a\n  set name b\n}\n", "must be `rename Table {`"},
		{"nested rename", "\nrename WorkflowStates {\n  match name a\n  set name b\nrename WorkflowStates {\n  match name c\n  set name d\n}\n}\n", "before the rename on"},
		{"stray close", "\nrename WorkflowStates {\n  match name a\n  set name b\n}\n}\n", "without an open table"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse("t.dsl", []byte(renameFixtureTable+tc.body))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %q, want substring %q", err.Error(), tc.want)
			}
		})
	}
}

func TestRename_InsideTable(t *testing.T) {
	_, err := Parse("t.dsl", []byte(`
table WorkflowStates {
  id uuid pk
  rename WorkflowStates {
}
`))
	if err == nil {
		t.Fatal("rename block nested in a table must fail")
	}
}

func TestRename_SplitBlocks(t *testing.T) {
	src := renameFixtureTable + `
rename WorkflowStates {
  match ticket_kind labels name changes_requested
  set   name malformed
}
`
	blocks := SplitBlocks([]byte(src))
	if len(blocks) != 2 {
		t.Fatalf("blocks = %d, want table + rename", len(blocks))
	}
	if blocks[1].Kind != "rename" || blocks[1].Name != "WorkflowStates" {
		t.Errorf("block = %s %s, want rename WorkflowStates", blocks[1].Kind, blocks[1].Name)
	}
	if !strings.Contains(blocks[1].Text, "match ticket_kind") {
		t.Errorf("rename block text truncated: %q", blocks[1].Text)
	}
}

const renameColumnFixtureTable = `
table Tickets {
  id             uuid pk default(gen_random_uuid())
  owner_user_id  uuid ?
  title          text
}
`

func mustParseColumnRename(t *testing.T, body string) ir.Schema {
	t.Helper()
	s, err := Parse("t.dsl", []byte(renameColumnFixtureTable+body))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return s
}

func TestRename_ColumnOnlyParses(t *testing.T) {
	s := mustParseColumnRename(t, `
rename Tickets {
  column reporter_id owner_user_id
}
`)
	if len(s.Renames) != 1 {
		t.Fatalf("renames = %d, want 1", len(s.Renames))
	}
	r := s.Renames[0]
	if len(r.Columns) != 1 {
		t.Fatalf("columns = %+v, want 1", r.Columns)
	}
	if r.Columns[0].From != "reporter_id" || r.Columns[0].To != "owner_user_id" {
		t.Errorf("column = %+v, want reporter_id → owner_user_id", r.Columns[0])
	}
	if len(r.Match) != 0 || len(r.Set) != 0 {
		t.Errorf("column-only block must hold no match/set, got %+v / %+v", r.Match, r.Set)
	}
}

func TestRename_ColumnOldPresentRejected(t *testing.T) {
	// `old` still a field of the table: the table rename has not happened.
	_, err := Parse("t.dsl", []byte(`
table Tickets {
  id             uuid pk default(gen_random_uuid())
  reporter_id    uuid ?
  owner_user_id  uuid ?
  title          text
}

rename Tickets {
  column reporter_id owner_user_id
}
`))
	if err == nil {
		t.Fatal("expected error for column old still present, got nil")
	}
	if !strings.Contains(err.Error(), "reporter_id") {
		t.Errorf("error = %q, want it to name the column line (reporter_id)", err.Error())
	}
}

func TestRename_ColumnNewAbsentRejected(t *testing.T) {
	_, err := Parse("t.dsl", []byte(renameColumnFixtureTable+`
rename Tickets {
  column reporter_id missing_col
}
`))
	if err == nil {
		t.Fatal("expected error for column new absent, got nil")
	}
	if !strings.Contains(err.Error(), "missing_col") {
		t.Errorf("error = %q, want it to name the column line (missing_col)", err.Error())
	}
}

func TestRename_ColumnDuplicateOldRejected(t *testing.T) {
	_, err := Parse("t.dsl", []byte(`
table Tickets {
  id             uuid pk default(gen_random_uuid())
  owner_user_id  uuid ?
  other_id       uuid ?
  title          text
}

rename Tickets {
  column reporter_id owner_user_id
  column reporter_id other_id
}
`))
	if err == nil {
		t.Fatal("expected error for duplicate column old, got nil")
	}
	if !strings.Contains(err.Error(), "reporter_id") {
		t.Errorf("error = %q, want it to name the column line (reporter_id)", err.Error())
	}
}

func TestRename_ColumnDuplicateNewRejected(t *testing.T) {
	_, err := Parse("t.dsl", []byte(`
table Tickets {
  id             uuid pk default(gen_random_uuid())
  owner_user_id  uuid ?
  title          text
}

rename Tickets {
  column reporter_id owner_user_id
  column other_old owner_user_id
}
`))
	if err == nil {
		t.Fatal("expected error for duplicate column new, got nil")
	}
	if !strings.Contains(err.Error(), "owner_user_id") {
		t.Errorf("error = %q, want it to name the column line (owner_user_id)", err.Error())
	}
}

func TestRename_ColumnSameOldNewRejected(t *testing.T) {
	_, err := Parse("t.dsl", []byte(renameColumnFixtureTable+`
rename Tickets {
  column owner_user_id owner_user_id
}
`))
	if err == nil {
		t.Fatal("expected error for column old == new, got nil")
	}
	if !strings.Contains(err.Error(), "owner_user_id") {
		t.Errorf("error = %q, want it to name the column line (owner_user_id)", err.Error())
	}
}

func TestRename_ColumnPkRejected(t *testing.T) {
	// Renaming the primary key is delete+insert, not a rename.
	_, err := Parse("t.dsl", []byte(`
table Tickets {
  id             uuid pk default(gen_random_uuid())
  owner_user_id  uuid ?
  title          text
}

rename Tickets {
  column old_id id
}
`))
	if err == nil {
		t.Fatal("expected error for pk column rename, got nil")
	}
	if !strings.Contains(err.Error(), "id") {
		t.Errorf("error = %q, want it to name the column line (id)", err.Error())
	}
}

func TestRename_ColumnMixedBlockParses(t *testing.T) {
	s, err := Parse("t.dsl", []byte(`
table Tickets {
  id             uuid pk default(gen_random_uuid())
  owner_user_id  uuid ?
  title          text
  state          text
}

rename Tickets {
  column reporter_id owner_user_id
  match state open
  set   state closed
  since "2.0"
}
`))
	if err != nil {
		t.Fatalf("mixed block must parse: %v", err)
	}
	if len(s.Renames) != 1 {
		t.Fatalf("renames = %d, want 1", len(s.Renames))
	}
	r := s.Renames[0]
	if len(r.Columns) != 1 || r.Columns[0].From != "reporter_id" || r.Columns[0].To != "owner_user_id" {
		t.Errorf("columns = %+v, want [reporter_id → owner_user_id]", r.Columns)
	}
	if len(r.Match) != 1 || len(r.Set) != 1 {
		t.Errorf("match/set halves must both be populated, got %+v / %+v", r.Match, r.Set)
	}
	if r.Since != "2.0" {
		t.Errorf("since = %q, want 2.0", r.Since)
	}
}

func TestRename_ColumnSinceCarried(t *testing.T) {
	s := mustParseColumnRename(t, `
rename Tickets {
  column reporter_id owner_user_id
  since "1.1"
}
`)
	if s.Renames[0].Since != "1.1" {
		t.Errorf("since = %q, want 1.1", s.Renames[0].Since)
	}
}

func TestRename_ColumnMatchWithoutSetStillErrors(t *testing.T) {
	_, err := Parse("t.dsl", []byte(renameColumnFixtureTable+`
rename Tickets {
  column reporter_id owner_user_id
  match title old
}
`))
	if err == nil {
		t.Fatal("match without set must still error when columns are present, got nil")
	}
	if !strings.Contains(err.Error(), "no set") {
		t.Errorf("error = %q, want substring %q", err.Error(), "no set")
	}
}

func TestRename_ColumnArityAndIdentErrors(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"arity missing new", "\nrename Tickets {\n  column reporter_id\n}\n", "exactly two identifiers"},
		{"arity extra", "\nrename Tickets {\n  column a b c\n}\n", "exactly two identifiers"},
		{"bad old ident", "\nrename Tickets {\n  column bad-name owner_user_id\n}\n", "invalid column name"},
		{"bad new ident", "\nrename Tickets {\n  column reporter_id bad-name!\n}\n", "invalid column name"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse("t.dsl", []byte(renameColumnFixtureTable+tc.body))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %q, want substring %q", err.Error(), tc.want)
			}
		})
	}
}

func mustParseTableRename(t *testing.T, dsl string) ir.Schema {
	t.Helper()
	s, err := Parse("t.dsl", []byte(dsl))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return s
}

func TestRename_TableLineParses(t *testing.T) {
	s := mustParseTableRename(t, renameFixtureTable+`
rename WorkflowStates {
  table OldWorkflowStates
}
`)
	if len(s.Renames) != 1 {
		t.Fatalf("renames = %d, want 1", len(s.Renames))
	}
	r := s.Renames[0]
	if r.Table != "WorkflowStates" {
		t.Errorf("table = %q, want WorkflowStates", r.Table)
	}
	if r.OldTable != "OldWorkflowStates" {
		t.Errorf("old table = %q, want OldWorkflowStates", r.OldTable)
	}
	if len(r.Match) != 0 || len(r.Set) != 0 || len(r.Columns) != 0 {
		t.Errorf("a table-only block must carry no match/set/column lines, got %+v", r)
	}
}

func TestRename_TableLineWithoutSinceStillParses(t *testing.T) {
	s := mustParseTableRename(t, renameFixtureTable+`
rename WorkflowStates {
  table OldStates
  since "2.0"
}
`)
	if s.Renames[0].OldTable != "OldStates" {
		t.Errorf("old table = %q, want OldStates", s.Renames[0].OldTable)
	}
	if s.Renames[0].Since != "2.0" {
		t.Errorf("since = %q, want 2.0", s.Renames[0].Since)
	}
}

func TestRename_TableLineWithColumnLine(t *testing.T) {
	s := mustParseTableRename(t, `
table Epics {
  id    uuid pk
  title text filter
}
rename Epics {
  table DevPlans
  column headline title
}
`)
	r := s.Renames[0]
	if r.OldTable != "DevPlans" || r.Table != "Epics" {
		t.Errorf("rename = %q -> %q, want DevPlans -> Epics", r.OldTable, r.Table)
	}
	if len(r.Columns) != 1 || r.Columns[0] != (ir.ColumnRename{From: "headline", To: "title"}) {
		t.Errorf("columns = %+v, want one headline->title rename", r.Columns)
	}
}

func TestRename_TableLineWithMatchSet(t *testing.T) {
	s := mustParseTableRename(t, renameFixtureTable+`
rename WorkflowStates {
  table OldStates
  match name a
  set name b
}
`)
	r := s.Renames[0]
	if r.OldTable != "OldStates" {
		t.Errorf("old table = %q, want OldStates", r.OldTable)
	}
	if len(r.Match) != 1 || len(r.Set) != 1 {
		t.Errorf("match/set = %+v/%+v, want one pair each", r.Match, r.Set)
	}
}

func TestRename_TableErrors(t *testing.T) {
	cases := []struct {
		name string
		dsl  string
		want string
	}{
		{"two table lines", renameFixtureTable + "\nrename WorkflowStates {\n  table One\n  table Two\n}\n", "more than one table line"},
		{"table arity none", renameFixtureTable + "\nrename WorkflowStates {\n  table\n}\n", "exactly one identifier"},
		{"table arity extra", renameFixtureTable + "\nrename WorkflowStates {\n  table One Two\n}\n", "exactly one identifier"},
		{"bad ident", renameFixtureTable + "\nrename WorkflowStates {\n  table bad-name\n}\n", "invalid table name"},
		{"self rename", renameFixtureTable + "\nrename WorkflowStates {\n  table WorkflowStates\n}\n", "to itself"},
		{"old still declared", `
table Alpha {
  id uuid pk
}
table Beta {
  id uuid pk
}
rename Alpha {
  table Beta
}
`, "still declares"},
		{"unknown new", renameFixtureTable + "\nrename Nope {\n  table DevPlans\n}\n", `unknown table "Nope"`},
		{"shared old", `
table Alpha {
  id uuid pk
}
table Beta {
  id uuid pk
}
rename Alpha {
  table Gamma
}
rename Beta {
  table Gamma
}
`, "one table rename per old name"},
		{"same new target", `
table Alpha {
  id uuid pk
}
rename Alpha {
  table Gamma
}
rename Alpha {
  table Delta
}
`, "one table rename per target"},
		{"unclosed", renameFixtureTable + "\nrename WorkflowStates {\n  table DevPlans\n", "never closed"},
		{"match without set", renameFixtureTable + "\nrename WorkflowStates {\n  table DevPlans\n  match name a\n}\n", "no set"},
		{"set without match", renameFixtureTable + "\nrename WorkflowStates {\n  table DevPlans\n  set name b\n}\n", "no match"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse("t.dsl", []byte(tc.dsl))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %q, want substring %q", err.Error(), tc.want)
			}
		})
	}
}
