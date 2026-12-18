package omnitable

import (
	"fmt"
	"strings"
	"testing"
)

const sampleDoc = "# Combobox\n" +
	"Intro prose.\n" +
	"\n" +
	"```omni-table\n" +
	"query: requirements\n" +
	"component: glimmer/inputs/combobox\n" +
	"columns: [summary, test_ref]\n" +
	"```\n" +
	"\n" +
	"Trailing prose.\n"

func TestParse(t *testing.T) {
	b, err := Parse("query: requirements\ncomponent: glimmer/inputs/combobox\ncolumns: [summary, test_ref]\nancestors: false\nfuture_key: x")
	if err != nil {
		t.Fatal(err)
	}
	if b.Query != "requirements" || b.Component != "glimmer/inputs/combobox" {
		t.Errorf("parsed %+v", b)
	}
	if len(b.Columns) != 2 || b.Columns[0] != "summary" || b.Columns[1] != "test_ref" {
		t.Errorf("columns %v", b.Columns)
	}
	if b.Ancestors {
		t.Error("ancestors: false not honoured")
	}
	if b.Params["future_key"] != "x" {
		t.Error("unknown key must be preserved in Params")
	}
}

// TestParseHierarchyParam confirms the optional self-referential-tree key
// flows through Params untouched (like table:/filter:), so a table block can
// opt into hierarchy mode without a new first-class Block field.
func TestParseHierarchyParam(t *testing.T) {
	b, err := Parse("query: table\ntable: requirements\ncolumns: [title]\nhierarchy: parentId")
	if err != nil {
		t.Fatal(err)
	}
	if b.Params["hierarchy"] != "parentId" {
		t.Errorf("hierarchy param = %q, want parentId (in Params)", b.Params["hierarchy"])
	}
}

func TestParseErrors(t *testing.T) {
	for _, body := range []string{
		"",                    // missing query
		"query: requirements", // requirements without component
		"query requirements",  // not key: value
		"query: requirements\ncomponent: c\nancestors: maybe", // bad bool
	} {
		if _, err := Parse(body); err == nil {
			t.Errorf("Parse(%q): expected error", body)
		}
	}
}

func TestFind(t *testing.T) {
	ps := Find(sampleDoc)
	if len(ps) != 1 {
		t.Fatalf("found %d placements, want 1", len(ps))
	}
	p := ps[0]
	if p.Err != nil {
		t.Fatal(p.Err)
	}
	if got := sampleDoc[p.Start:p.End]; !strings.HasPrefix(got, "```omni-table\n") || !strings.HasSuffix(got, "```\n") {
		t.Errorf("span does not cover the fenced block exactly: %q", got)
	}
	if p.Block.Component != "glimmer/inputs/combobox" {
		t.Errorf("block %+v", p.Block)
	}
}

func TestFindIgnoresOtherFences(t *testing.T) {
	doc := "```go\nfmt.Println(\"```omni-table is not real here\")\n```\n\n````md\n```omni-table\nquery: requirements\ncomponent: x\n```\n````\n"
	if ps := Find(doc); len(ps) != 0 {
		t.Errorf("found %d placements inside foreign fences, want 0", len(ps))
	}
}

func TestFindUnterminated(t *testing.T) {
	ps := Find("```omni-table\nquery: requirements\ncomponent: x\n")
	if len(ps) != 1 || ps[0].Err == nil {
		t.Fatalf("unterminated fence must surface as an errored placement, got %+v", ps)
	}
}

func TestMaterialize(t *testing.T) {
	out := Materialize(sampleDoc, func(b Block) (string, error) {
		return "| " + strings.Join(b.Columns, " | ") + " |\n| a | `b_test.go:TestB` |\n", nil
	})
	if strings.Contains(out, "```omni-table") {
		t.Error("fence must be replaced")
	}
	for _, want := range []string{"# Combobox", "Trailing prose.", "| summary | test_ref |", "`b_test.go:TestB`"} {
		if !strings.Contains(out, want) {
			t.Errorf("materialized output missing %q:\n%s", want, out)
		}
	}
}

func TestMaterializeRenderError(t *testing.T) {
	out := Materialize(sampleDoc, func(Block) (string, error) {
		return "", fmt.Errorf("server unreachable")
	})
	if !strings.Contains(out, "failed to render") || !strings.Contains(out, "server unreachable") {
		t.Errorf("render errors must stay visible:\n%s", out)
	}
}

// Materialize replaces the span of the block and nothing else.
func TestMaterializeKeepsEveryOtherByte(t *testing.T) {
	const block = "```omni-table\nquery: table\ntable: t\n```\n"
	const example = "````md\n" + block + "````\n"
	out := Materialize("a\n"+example+block+"b\n", func(Block) (string, error) { return "ROWS\n", nil })
	if want := "a\n" + example + "ROWS\nb\n"; out != want {
		t.Errorf("got %q, want %q", out, want)
	}
}

func TestParseRequirementsNeedsComponent(t *testing.T) {
	_, err := Parse("query: requirements")
	if err == nil || err.Error() != `omni-table: query "requirements" requires a component` {
		t.Errorf("without a component: err = %v", err)
	}
	if _, err := Parse("query: requirements\ncomponent: glimmer/inputs/combobox"); err != nil {
		t.Errorf("with a component: err = %v", err)
	}
}
