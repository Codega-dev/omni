package engine

import (
	"reflect"
	"strings"
	"testing"

	"github.com/graphql-go/graphql"
)

func assertCols(t *testing.T, got []string, want []string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("cols = %v, want %v", got, want)
	}
}

func assertPlainJSONEqual(t *testing.T, plain graphql.Schema, query, got string) {
	t.Helper()
	if want := runProjectionQuery(t, plain, query); got != want {
		t.Errorf("JSON = %s, plain schema reply = %s", got, want)
	}
}

func TestProjection_ListNarrowSelection(t *testing.T) {
	plain := newPlainProjectionSchema(t)

	gqlSchema, src, _ := newProjectionSchema(t)
	query := `{ items { id qty } }`
	got := runProjectionQuery(t, gqlSchema, query)
	reads := src.readsOf("list", "Items")
	if len(reads) != 1 {
		t.Fatalf("list Items reads = %d, want 1", len(reads))
	}
	assertCols(t, reads[0].cols, []string{"id", "owner_id", "editor_id", "qty"})
	for _, want := range []string{`"qty":3`, `"qty":5`, `"qty":7`} {
		if !strings.Contains(got, want) {
			t.Errorf("JSON %s missing %s", got, want)
		}
	}
	if strings.Contains(got, "note") {
		t.Errorf("JSON %s contains note", got)
	}
	assertPlainJSONEqual(t, plain, query, got)

	gqlSchema, src, _ = newProjectionSchema(t)
	query = `{ items { __typename id qty } }`
	got = runProjectionQuery(t, gqlSchema, query)
	reads = src.readsOf("list", "Items")
	if len(reads) != 1 {
		t.Fatalf("list Items reads = %d, want 1", len(reads))
	}
	assertCols(t, reads[0].cols, []string{"id", "owner_id", "editor_id", "qty"})
	assertPlainJSONEqual(t, plain, query, got)
}

func TestProjection_ListWideSelectedWays(t *testing.T) {
	cases := []struct {
		name  string
		query string
	}{
		{"direct", `{ items { id note } }`},
		{"alias", `{ items { id n: note } }`},
		{"inline", `{ items { id ... on Items { note } } }`},
		{"named", `query { items { id ...F } } fragment F on Items { note }`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gqlSchema, src, _ := newProjectionSchema(t)
			plain := newPlainProjectionSchema(t)
			got := runProjectionQuery(t, gqlSchema, tc.query)
			reads := src.readsOf("list", "Items")
			if len(reads) != 1 {
				t.Fatalf("list Items reads = %d, want 1", len(reads))
			}
			hasNote, hasMeta := false, false
			for _, c := range reads[0].cols {
				switch c {
				case "note":
					hasNote = true
				case "meta":
					hasMeta = true
				}
			}
			if !hasNote {
				t.Errorf("cols %v missing note", reads[0].cols)
			}
			if hasMeta {
				t.Errorf("cols %v contains meta", reads[0].cols)
			}
			for _, want := range []string{"first note", "second note", "third note"} {
				if !strings.Contains(got, want) {
					t.Errorf("JSON %s missing %s", got, want)
				}
			}
			assertPlainJSONEqual(t, plain, tc.query, got)
		})
	}
}

func TestProjection_RelationPrefetch(t *testing.T) {
	plain := newPlainProjectionSchema(t)

	gqlSchema, src, _ := newProjectionSchema(t)
	query := `{ items { id owner { name } } }`
	got := runProjectionQuery(t, gqlSchema, query)
	reads := src.readsOf("lookupByIDs", "Owners")
	if len(reads) != 1 {
		t.Fatalf("lookupByIDs Owners reads = %d, want 1", len(reads))
	}
	assertCols(t, reads[0].cols, []string{"id", "name"})
	for _, want := range []string{`"owner":{"name":"Olga"}`, `"owner":{"name":"Oscar"}`} {
		if !strings.Contains(got, want) {
			t.Errorf("JSON %s missing %s", got, want)
		}
	}
	assertPlainJSONEqual(t, plain, query, got)

	gqlSchema, src, _ = newProjectionSchema(t)
	query = `{ items { id owner { id } } }`
	got = runProjectionQuery(t, gqlSchema, query)
	reads = src.readsOf("lookupByIDs", "Owners")
	if len(reads) != 1 {
		t.Fatalf("lookupByIDs Owners reads = %d, want 1", len(reads))
	}
	assertCols(t, reads[0].cols, []string{"id"})
	assertPlainJSONEqual(t, plain, query, got)

	gqlSchema, src, _ = newProjectionSchema(t)
	query = `{ items { id a: owner { name } b: owner { bio } } }`
	got = runProjectionQuery(t, gqlSchema, query)
	reads = src.readsOf("lookupByIDs", "Owners")
	if len(reads) != 1 {
		t.Fatalf("lookupByIDs Owners reads = %d, want 1", len(reads))
	}
	assertCols(t, reads[0].cols, []string{"id", "name", "bio"})
	for _, want := range []string{"bio one", "Olga"} {
		if !strings.Contains(got, want) {
			t.Errorf("JSON %s missing %s", got, want)
		}
	}
	assertPlainJSONEqual(t, plain, query, got)
}

func TestProjection_ByIDReadsAllColumns(t *testing.T) {
	gqlSchema, src, s := newProjectionSchema(t)
	plain := newPlainProjectionSchema(t)
	query := `{ itemsByID(id: "i1") { id qty } }`
	got := runProjectionQuery(t, gqlSchema, query)
	reads := src.readsOf("getByID", "Items")
	if len(reads) == 0 {
		t.Fatalf("no getByID Items reads recorded")
	}
	last := reads[len(reads)-1]
	assertCols(t, last.cols, AllColumns(s.Tables["Items"]))
	assertPlainJSONEqual(t, plain, query, got)
}