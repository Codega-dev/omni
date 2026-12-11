package parser

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeDSL writes name → contents under dir, creating dir if needed.
func writeDSL(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
}

// TestParseDir_MultiFile: a foreign key in one file resolves against a
// table declared in another. Splitting the schema across files must mean
// exactly what one file would mean.
func TestParseDir_MultiFile(t *testing.T) {
	dir := t.TempDir()
	writeDSL(t, dir, map[string]string{
		"roles.dsl": `
table Roles {
  id    uuid pk
  label text
}
`,
		"persons.dsl": `
table Persons {
  id      uuid pk
  name    text
  role_id uuid ->Roles.id
}
`,
	})
	s, err := ParseDir(dir)
	if err != nil {
		t.Fatalf("ParseDir: %v", err)
	}
	if _, ok := s.Tables["Persons"]; !ok {
		t.Error("missing Persons in loaded IR")
	}
	if _, ok := s.Tables["Roles"]; !ok {
		t.Error("missing Roles in loaded IR")
	}
	roleID := s.Tables["Persons"].FieldsByName["role_id"]
	if roleID == nil || roleID.References == nil {
		t.Fatal("expected role_id to carry a FK reference")
	}
	if roleID.References.Table != "Roles" || roleID.References.Field != "id" {
		t.Errorf("role_id FK = %+v, want Roles.id", roleID.References)
	}
}

// TestParseDir_ForwardReferencesAcrossFiles is what lets file names stay
// meaningless: a ticket kind and a foreign key may both appear in a file
// that sorts BEFORE the file declaring what they point at. Without this,
// naming a plugin's fragment would silently constrain load order.
func TestParseDir_ForwardReferencesAcrossFiles(t *testing.T) {
	dir := t.TempDir()
	writeDSL(t, dir, map[string]string{
		// "a-kinds" sorts before "b-core", so the kind and the FK are both
		// parsed before their targets exist.
		"a-kinds.dsl": `
ticket Bugs {
  severity text
  owner_id uuid ->Users.id
}
`,
		"b-core.dsl": `
table Tickets {
  id uuid pk
}

table Users {
  id uuid pk
}
`,
	})
	s, err := ParseDir(dir)
	if err != nil {
		t.Fatalf("ParseDir with forward references across files: %v", err)
	}
	bugs, ok := s.Tables["Bugs"]
	if !ok {
		t.Fatal("Bugs missing")
	}
	if bugs.Ticket == nil {
		t.Error("Bugs lost its ticket-kind marker")
	}
	if ref := bugs.FieldsByName["owner_id"].References; ref == nil || ref.Table != "Users" {
		t.Errorf("cross-file forward FK = %+v, want Users.id", ref)
	}
}

// TestParseDir_DuplicateTableIsAnError is the guard that makes one merged
// directory safe. The schema dir once held a stale per-table copy of half
// the schema alongside the real one; the two were read by different
// loaders and had drifted for years without anything failing. Merging
// everything means a leftover shadow file collides loudly instead.
func TestParseDir_DuplicateTableIsAnError(t *testing.T) {
	dir := t.TempDir()
	writeDSL(t, dir, map[string]string{
		"core.dsl": `
table Persons {
  id uuid pk
}
`,
		"stale-copy.dsl": `
table Persons {
  id uuid pk
}
`,
	})
	_, err := ParseDir(dir)
	if err == nil {
		t.Fatal("a table declared in two files must be an error, got nil")
	}
	if !strings.Contains(err.Error(), "duplicate table") {
		t.Errorf("error = %v, want it to name the duplicate", err)
	}
}

// TestParseDir_IgnoresNonDSL: stray .md, .sql, or generator droppings in
// the schema directory must not poison the parse.
func TestParseDir_IgnoresNonDSL(t *testing.T) {
	dir := t.TempDir()
	writeDSL(t, dir, map[string]string{
		"persons.dsl": `
table Persons {
  id uuid pk
}
`,
		"README.md":  "# notes",
		"junk.sql":   "DROP DATABASE production;",
		"backup.bak": "garbage",
	})
	if _, err := ParseDir(dir); err != nil {
		t.Fatalf("ParseDir: %v", err)
	}
}

// TestMergeDir_DeterministicOrder: the merge sorts explicitly rather than
// trusting ReadDir, so the recorded seed text is byte-stable across hosts.
func TestMergeDir_DeterministicOrder(t *testing.T) {
	dir := t.TempDir()
	writeDSL(t, dir, map[string]string{
		"z-last.dsl":  "table Last {\n  id uuid pk\n}\n",
		"a-first.dsl": "table First {\n  id uuid pk\n}\n",
	})
	merged, err := MergeDir(dir)
	if err != nil {
		t.Fatalf("MergeDir: %v", err)
	}
	if i, j := strings.Index(string(merged), "table First"), strings.Index(string(merged), "table Last"); i > j {
		t.Errorf("merge order is not sorted: First at %d, Last at %d", i, j)
	}
	if !strings.Contains(string(merged), "# --- a-first.dsl ---") {
		t.Error("merge dropped the per-file banner that traces a parse error back to its file")
	}
}

// TestMergeDir_EmptyDir surfaces a clear error rather than an empty
// schema — the engine cannot serve nothing.
func TestMergeDir_EmptyDir(t *testing.T) {
	_, err := MergeDir(t.TempDir())
	if err == nil {
		t.Fatal("expected an error for an empty schema dir")
	}
	if !strings.Contains(err.Error(), "no *.dsl files") {
		t.Errorf("error should mention missing DSL files, got: %v", err)
	}
}

func TestMergeDir_MissingDir(t *testing.T) {
	if _, err := MergeDir("/nonexistent/path/that/should/not/exist"); err == nil {
		t.Fatal("expected an error for a missing directory")
	}
}

func TestParseDir_ParseError(t *testing.T) {
	dir := t.TempDir()
	writeDSL(t, dir, map[string]string{
		"bad.dsl": "table Bad {\n  this is not valid syntax\n}\n",
	})
	_, err := ParseDir(dir)
	if err == nil {
		t.Fatal("expected a parse error")
	}
	if !strings.Contains(err.Error(), "ParseDir") {
		t.Errorf("error should be wrapped with context, got: %v", err)
	}
}

// TestSplitBlocks keeps a block's source EXACT. Routing a block between
// fragments moves this text verbatim; re-emitting it from the IR instead
// would quietly drop anything the writer does not reproduce.
func TestSplitBlocks(t *testing.T) {
	src := `# a comment outside any block

table Tickets {
  id   uuid pk
  path ltree           "hierarchy position"
}

ticket Bugs {
  severity text
}

series PluginHealth {
  recorded_at timestamptz time pk
}
`
	blocks := SplitBlocks([]byte(src))
	if len(blocks) != 3 {
		t.Fatalf("got %d blocks, want 3: %+v", len(blocks), blocks)
	}
	if blocks[0].Name != "Tickets" || blocks[0].Kind != "table" {
		t.Errorf("block 0 = %+v", blocks[0])
	}
	if blocks[1].Kind != "ticket" || blocks[2].Kind != "series" {
		t.Errorf("kinds = %q %q", blocks[1].Kind, blocks[2].Kind)
	}
	if !strings.Contains(blocks[0].Text, `"hierarchy position"`) {
		t.Error("a column description was lost — block text must be verbatim source")
	}
	if !strings.HasPrefix(blocks[0].Text, "table Tickets {") || !strings.HasSuffix(blocks[0].Text, "}") {
		t.Errorf("block text is not header-through-brace: %q", blocks[0].Text)
	}
	// The comment outside every block belongs to no block.
	for _, b := range blocks {
		if strings.Contains(b.Text, "a comment outside") {
			t.Errorf("%s swallowed text outside its braces", b.Name)
		}
	}
}

// TestSplitBlocks_IgnoresNestedBraces: only a declaration at column 0 opens a
// block, so a check constraint containing a brace cannot end one early.
func TestSplitBlocks_IgnoresIndentedHeaders(t *testing.T) {
	src := "table A {\n  id uuid pk\n  note text \"table B { not a header }\"\n}\n"
	blocks := SplitBlocks([]byte(src))
	if len(blocks) != 1 || blocks[0].Name != "A" {
		t.Fatalf("got %+v, want one block A", blocks)
	}
}
