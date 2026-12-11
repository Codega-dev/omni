package engine

import (
	"context"
	"strings"
	"testing"

	"example.com/omni/gen/ir"
)

// parentSource is a DataSource whose GetByID records the requested
// columns and returns one fixed row; every other method is unused.
type parentSource struct {
	DataSource
	row  map[string]any
	cols []string
}

func (p *parentSource) GetByID(_ context.Context, _ ir.TableDef, cols []string, _ any) (map[string]any, error) {
	p.cols = cols
	return p.row, nil
}

func parentTable(withGroup bool) ir.TableDef {
	t := ir.TableDef{Name: "Nodes", FieldsByName: map[string]*ir.FieldDef{"path": {Name: "path"}}}
	if withGroup {
		t.FieldsByName["group_id"] = &ir.FieldDef{Name: "group_id"}
	}
	return t
}

func TestResolveParent_UnscopedNeverAsksForGroupID(t *testing.T) {
	ds := &parentSource{row: map[string]any{"path": "a.b"}}
	groups := func(context.Context) (GroupSet, error) { return GroupSet{}, nil }
	got, err := resolveParent(context.Background(), ds, parentTable(false), "b", groups)
	if err != nil || got != "a.b" {
		t.Fatalf("got %q, %v; want a.b, nil", got, err)
	}
	for _, c := range ds.cols {
		if c == "group_id" {
			t.Fatalf("requested group_id on a table without one: %v", ds.cols)
		}
	}
}

func TestResolveParent_ScopedRejectsInvisibleParent(t *testing.T) {
	ds := &parentSource{row: map[string]any{"path": "a.b", "group_id": "g2"}}
	groups := func(context.Context) (GroupSet, error) { return GroupSet{Visible: []string{"g1"}}, nil }
	_, err := resolveParent(context.Background(), ds, parentTable(true), "b", groups)
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("want not-found for invisible parent, got %v", err)
	}
	ds.row["group_id"] = "g1"
	if got, err := resolveParent(context.Background(), ds, parentTable(true), "b", groups); err != nil || got != "a.b" {
		t.Fatalf("visible parent: got %q, %v", got, err)
	}
}
