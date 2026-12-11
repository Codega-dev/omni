package engine

import (
	"reflect"
	"strings"
	"testing"
)

func TestProjection_InverseRead(t *testing.T) {
	t.Run("narrow", func(t *testing.T) {
		schema, src, _ := newProjectionSchema(t)
		plain := newPlainProjectionSchema(t)
		query := `{ owners { id items { id qty } } }`
		got := runProjectionQuery(t, schema, query)
		want := runProjectionQuery(t, plain, query)
		if got != want {
			t.Fatalf("json mismatch:\n got %s\nwant %s", got, want)
		}
		reads := src.readsOf("list", "Items")
		if len(reads) != 1 {
			t.Fatalf("list Items reads = %d, want 1", len(reads))
		}
		wantCols := []string{"id", "owner_id", "editor_id", "qty"}
		if !reflect.DeepEqual(reads[0].cols, wantCols) {
			t.Errorf("cols = %v, want %v", reads[0].cols, wantCols)
		}
		if !strings.Contains(got, `"qty":3`) || !strings.Contains(got, `"qty":7`) {
			t.Errorf("missing qty in %s", got)
		}
	})

	t.Run("wide", func(t *testing.T) {
		schema, src, _ := newProjectionSchema(t)
		plain := newPlainProjectionSchema(t)
		query := `{ owners { id items { id note } } }`
		got := runProjectionQuery(t, schema, query)
		want := runProjectionQuery(t, plain, query)
		if got != want {
			t.Fatalf("json mismatch:\n got %s\nwant %s", got, want)
		}
		reads := src.readsOf("list", "Items")
		if len(reads) == 0 {
			t.Fatal("no list Items reads")
		}
		for _, r := range reads {
			if !containsStr(r.cols, "note") {
				t.Errorf("cols %v missing note", r.cols)
			}
			if containsStr(r.cols, "meta") {
				t.Errorf("cols %v unexpectedly contains meta", r.cols)
			}
		}
	})

	t.Run("aliases", func(t *testing.T) {
		schema, src, _ := newProjectionSchema(t)
		plain := newPlainProjectionSchema(t)
		query := `{ owners { id a: items { qty } b: items { meta } } }`
		got := runProjectionQuery(t, schema, query)
		want := runProjectionQuery(t, plain, query)
		if got != want {
			t.Fatalf("json mismatch:\n got %s\nwant %s", got, want)
		}
		reads := src.readsOf("list", "Items")
		if len(reads) == 0 {
			t.Fatal("no list Items reads")
		}
		for _, r := range reads {
			if !containsStr(r.cols, "meta") {
				t.Errorf("cols %v missing meta", r.cols)
			}
			if containsStr(r.cols, "note") {
				t.Errorf("cols %v unexpectedly contains note", r.cols)
			}
		}
	})

	t.Run("childRelation", func(t *testing.T) {
		schema, src, _ := newProjectionSchema(t)
		plain := newPlainProjectionSchema(t)
		query := `{ owners { id items { id editor { id } } } }`
		got := runProjectionQuery(t, schema, query)
		want := runProjectionQuery(t, plain, query)
		if got != want {
			t.Fatalf("json mismatch:\n got %s\nwant %s", got, want)
		}
		reads := src.readsOf("lookupByIDs", "Editors")
		if len(reads) != 1 {
			t.Fatalf("lookupByIDs Editors reads = %d, want 1", len(reads))
		}
		wantCols := []string{"id"}
		if !reflect.DeepEqual(reads[0].cols, wantCols) {
			t.Errorf("cols = %v, want %v", reads[0].cols, wantCols)
		}
	})

	t.Run("merged", func(t *testing.T) {
		schema, src, _ := newProjectionSchema(t)
		plain := newPlainProjectionSchema(t)
		query := `{ owners { items { editor { name } } items { editor { id } } } }`
		got := runProjectionQuery(t, schema, query)
		want := runProjectionQuery(t, plain, query)
		if got != want {
			t.Fatalf("json mismatch:\n got %s\nwant %s", got, want)
		}
		reads := src.readsOf("lookupByIDs", "Editors")
		if len(reads) == 0 {
			t.Fatal("no lookupByIDs Editors reads")
		}
		for _, r := range reads {
			if !containsStr(r.cols, "name") {
				t.Errorf("cols %v missing name", r.cols)
			}
		}
		if !strings.Contains(got, `"name":"Edna"`) {
			t.Errorf("missing Edna in %s", got)
		}
	})

	t.Run("byID", func(t *testing.T) {
		schema, src, _ := newProjectionSchema(t)
		plain := newPlainProjectionSchema(t)
		query := `{ ownersByID(id: "o1") { id items { qty } } }`
		got := runProjectionQuery(t, schema, query)
		want := runProjectionQuery(t, plain, query)
		if got != want {
			t.Fatalf("json mismatch:\n got %s\nwant %s", got, want)
		}
		reads := src.readsOf("list", "Items")
		if len(reads) == 0 {
			t.Fatal("no list Items reads")
		}
		found := false
		for _, r := range reads {
			if reflect.DeepEqual(r.cols, []string{"id", "owner_id", "editor_id", "qty"}) {
				found = true
			}
		}
		if !found {
			t.Errorf("no read with expected cols; reads=%v", reads)
		}
	})
}

func containsStr(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
