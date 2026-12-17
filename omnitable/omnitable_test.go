package omnitable

import (
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	b, err := Parse("query: table\ntable: foo\ncolumns: [a, b]")
	if err != nil || b.Query != "table" || len(b.Columns) != 2 {
		t.Fatalf("got %+v %v", b, err)
	}
}

func TestParseHierarchyParam(t *testing.T) {
	b, err := Parse("query: table\ntable: foo\nhierarchy: parentId")
	if err != nil || b.Params["hierarchy"] != "parentId" {
		t.Fatalf("got %+v %v", b, err)
	}
}

func TestParseErrors(t *testing.T) {
	if _, err := Parse(""); err == nil {
		t.Fatal("expected error")
	}
	if _, err := Parse("query: table\nancestors: maybe"); err == nil {
		t.Fatal("expected error")
	}
	if _, err := Parse("query: requirements"); err == nil {
		t.Fatal("expected error")
	}
	if _, err := Parse("query: requirements\ncomponent: glimmer/inputs/combobox"); err != nil {
		t.Fatalf("expected accept, got %v", err)
	}
}

func TestFind(t *testing.T) {
	doc := "x\n```omni-table\nquery: table\ntable: t\n```\ny"
	pl := Find(doc)
	if len(pl) != 1 || pl[0].Block.Query != "table" {
		t.Fatalf("got %+v", pl)
	}
}

func TestFindIgnoresOtherFences(t *testing.T) {
	doc := "```go\nfoo\n```\n```omni-table\nquery: table\n```"
	pl := Find(doc)
	if len(pl) != 1 {
		t.Fatalf("got %d", len(pl))
	}
}

func TestFindUnterminated(t *testing.T) {
	doc := "```omni-table\nquery: table\n"
	pl := Find(doc)
	if len(pl) != 1 || pl[0].Err == nil {
		t.Fatalf("got %+v", pl)
	}
}

func TestMaterialize(t *testing.T) {
	doc := "a\n```omni-table\nquery: table\ntable: t\n```\nb"
	out := Materialize(doc, func(b Block) (string, error) {
		return "RENDERED", nil
	})
	if !strings.Contains(out, "RENDERED") || !strings.Contains(out, "a") || !strings.Contains(out, "b") {
		t.Fatalf("got %q", out)
	}
	if strings.Contains(out, "omni-table") {
		t.Fatalf("block not replaced: %q", out)
	}
}

func TestMaterializeRenderError(t *testing.T) {
	doc := "a\n```omni-table\nquery: table\ntable: t\n```\nb"
	out := Materialize(doc, func(b Block) (string, error) {
		return "", &renderErr{"boom"}
	})
	if !strings.Contains(out, "failed to render") {
		t.Fatalf("got %q", out)
	}
}

type renderErr struct{ msg string }

func (e *renderErr) Error() string { return e.msg }
