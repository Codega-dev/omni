package ticketmigrate

import (
	"reflect"
	"testing"
	"time"
)

func TestPlanDuplicateRenames(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rows := []DupRow{
		{ID: "bbbbbbbb-0000", Table: "workflowstates", Scope: "kind:bugs", Name: "Open", CreatedAt: t0},
		{ID: "aaaaaaaa-1111", Table: "workflowstates", Scope: "kind:bugs", Name: "Open", CreatedAt: t0.Add(time.Hour)},
		{ID: "cccccccc-2222", Table: "workflowstates", Scope: "kind:bugs", Name: "Open", CreatedAt: t0.Add(2 * time.Hour)},
		// same name, different scope: not a duplicate
		{ID: "dddddddd-3333", Table: "workflowstates", Scope: "kind:feat", Name: "Open", CreatedAt: t0},
		// tie on created_at: lower id is kept
		{ID: "22222222-0", Table: "workflowtransitions", Scope: "a>b", Name: "Go", CreatedAt: t0},
		{ID: "11111111-0", Table: "workflowtransitions", Scope: "a>b", Name: "Go", CreatedAt: t0},
		// same name in states and transitions tables never collides
		{ID: "eeeeeeee-4444", Table: "workflowtransitions", Scope: "kind:bugs", Name: "Open", CreatedAt: t0},
	}
	got := planDuplicateRenames(rows)
	want := []DupRename{
		{ID: "aaaaaaaa-1111", Table: "workflowstates", OldName: "Open", NewName: "Open (duplicate aaaaaaaa)"},
		{ID: "cccccccc-2222", Table: "workflowstates", OldName: "Open", NewName: "Open (duplicate cccccccc)"},
		{ID: "22222222-0", Table: "workflowtransitions", OldName: "Go", NewName: "Go (duplicate 22222222)"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

func TestPlanDuplicateRenames_NoDuplicates(t *testing.T) {
	rows := []DupRow{
		{ID: "a", Table: "workflowstates", Scope: "kind:x", Name: "A"},
		{ID: "b", Table: "workflowstates", Scope: "kind:x", Name: "B"},
	}
	if got := planDuplicateRenames(rows); len(got) != 0 {
		t.Fatalf("got %+v, want none", got)
	}
}
