package engine

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/ir"
	"example.com/omni/gen/parser"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/eventbus"
)

// allScalarSelection returns the GraphQL name of every non-Hidden field
// of t in declaration order, joined by single spaces: the selection set
// that asks for every scalar column of the table.
func allScalarSelection(t ir.TableDef) string {
	names := make([]string, 0, len(t.Fields))
	for _, f := range t.Fields {
		if f.Hidden {
			continue
		}
		names = append(names, fieldGQLName(f.Name))
	}
	return strings.Join(names, " ")
}

// projectionIDs runs query as ctx against schema and returns the sorted
// fmt.Sprint of each listed element's "id". It fails the test on any
// GraphQL error or a malformed result.
func projectionIDs(t *testing.T, schema graphql.Schema, ctx context.Context, query, listKey string) []string {
	t.Helper()
	res := graphql.Do(graphql.Params{Schema: schema, RequestString: query, Context: ctx})
	if len(res.Errors) > 0 {
		t.Fatalf("graphql.Do %s: %v", query, res.Errors)
	}
	data, ok := res.Data.(map[string]any)
	if !ok {
		t.Fatalf("graphql.Do %s: data is %T", query, res.Data)
	}
	list, ok := data[listKey].([]any)
	if !ok {
		t.Fatalf("graphql.Do %s: field %q is %T", query, listKey, data[listKey])
	}
	ids := make([]string, 0, len(list))
	for _, el := range list {
		row, ok := el.(map[string]any)
		if !ok {
			t.Fatalf("graphql.Do %s: element is %T", query, el)
		}
		ids = append(ids, fmt.Sprint(row["id"]))
	}
	sort.Strings(ids)
	return ids
}

// projectionPublishingSource wraps a recording source with the same
// EventPublisher hook sfPublishingSource gives the saved-filter fixture:
// mutation events go to the real Hub. It wraps *recordingSource (not the
// bare stub) so the schema builder's reads stay recorded.
type projectionPublishingSource struct {
	*recordingSource
	hub *eventbus.Hub
}

func (s *projectionPublishingSource) Publish(ctx context.Context, e eventbus.Event) error {
	s.hub.Publish(e)
	return nil
}

// TestProjection_HooksSameRows pins that the AfterRead hooks for comment
// visibility, personal tables and saved filters hide and show exactly the
// rows a full-selection query shows when the list read is narrowed to a
// few columns: the hook columns are narrow, so a `{ table { id } }` query
// must return the same ids as a query selecting every scalar field.
func TestProjection_HooksSameRows(t *testing.T) {
	ts := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)

	t.Run("comments", func(t *testing.T) {
		s, err := parser.ParseDir("../../schema")
		if err != nil {
			t.Fatalf("ParseDir: %v", err)
		}
		tbl := s.Tables["TicketComments"]
		rec := newRecordingSource(map[string][]map[string]any{
			"TicketComments": {
				{"id": "c-g", "ticket_id": "t-1", "group_id": "g-shared", "audience": "group", "audience_group_id": "g-a", "author_id": "u-author", "body": "staff only", "created_at": ts, "updated_at": ts},
				{"id": "c-e", "ticket_id": "t-1", "group_id": "g-shared", "audience": "external", "author_id": "u-author", "body": "to customer", "created_at": ts, "updated_at": ts},
			},
			"TicketAttachments": {
				{"id": "a-1", "ticket_id": "t-1", "group_id": "g-shared", "comment_id": "c-g", "kind": "other"},
			},
		})
		resolver := func(ctx context.Context) (GroupSet, error) {
			u, _ := auth.UserFromContext(ctx)
			v := visUsers[u.ID]
			return GroupSet{Direct: v, Visible: v}, nil
		}
		hooks := NewHooks()
		RegisterCommentVisibility(s, hooks, resolver)
		hub := eventbus.NewHub()
		gs, err := BuildGraphQLSchemaWithGroups(s, rec, hubAdapter{hub: hub}, hooks, resolver, nil, nil)
		if err != nil {
			t.Fatalf("build schema: %v", err)
		}
		users := []string{"u-aud", "u-anc", "u-sib", "u-author"}
		narrow := make(map[string][]string, len(users))
		for _, user := range users {
			narrow[user] = projectionIDs(t, gs, visCtx(user), `{ ticketComments { id } }`, "ticketComments")
		}
		reads := rec.readsOf("list", "TicketComments")
		if len(reads) == 0 {
			t.Fatal("no TicketComments list read recorded")
		}
		lastCols := reads[len(reads)-1].cols
		for _, c := range lastCols {
			if c == "body" {
				t.Errorf("narrow TicketComments read fetched body: %v", lastCols)
			}
		}
		full := `{ ticketComments { ` + allScalarSelection(tbl) + ` } }`
		for _, user := range users {
			want := projectionIDs(t, gs, visCtx(user), full, "ticketComments")
			if !reflect.DeepEqual(narrow[user], want) {
				t.Errorf("%s: narrow ids %v, full ids %v", user, narrow[user], want)
			}
		}
		if want := []string{"c-e"}; !reflect.DeepEqual(narrow["u-sib"], want) {
			t.Errorf("u-sib sees %v, want %v", narrow["u-sib"], want)
		}
		if want := []string{"c-e", "c-g"}; !reflect.DeepEqual(narrow["u-aud"], want) {
			t.Errorf("u-aud sees %v, want %v", narrow["u-aud"], want)
		}
	})

	t.Run("personal", func(t *testing.T) {
		s, err := parser.Parse("t.dsl", []byte(personalDSL))
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		tbl := s.Tables["Notes"]
		rec := newRecordingSource(map[string][]map[string]any{
			"Notes": {
				{"id": "n1", "recipient_id": "u1", "scope": "user"},
				{"id": "n2", "recipient_id": "u2", "scope": "user"},
				{"id": "n3", "recipient_id": "u1", "scope": "user"},
			},
		})
		hooks := NewHooks()
		RegisterBuiltinHooks(s, rec, hooks)
		RegisterPersonalHooks(s, hooks, rec)
		gs, err := BuildGraphQLSchema(s, rec, nil, hooks)
		if err != nil {
			t.Fatalf("build schema: %v", err)
		}
		full := `{ notes { ` + allScalarSelection(tbl) + ` } }`
		for _, u := range []struct {
			id   string
			want []string
		}{
			{"u1", []string{"n1", "n3"}},
			{"u2", []string{"n2"}},
		} {
			ctx := personalCtx(u.id, "human")
			got := projectionIDs(t, gs, ctx, `{ notes { id } }`, "notes")
			if !reflect.DeepEqual(got, u.want) {
				t.Errorf("%s sees %v, want only own rows %v", u.id, got, u.want)
			}
			all := projectionIDs(t, gs, ctx, full, "notes")
			if !reflect.DeepEqual(got, all) {
				t.Errorf("%s: narrow ids %v, full ids %v", u.id, got, all)
			}
		}
	})

	t.Run("savedFilters", func(t *testing.T) {
		s := sfSchema(t)
		filter := func(id, owner string, shared any, scope, name string) map[string]any {
			return map[string]any{"id": id, "owner_user_id": owner, "shared_group_id": shared, "scope_key": scope, "name": name, "query": "q-" + name, "created_at": ts, "updated_at": ts}
		}
		rec := newRecordingSource(map[string][]map[string]any{
			"Groups": {
				{"id": sfRoot, "name": "root", "path": "root"},
				{"id": sfAcme, "name": "acme", "path": "root.acme"},
				{"id": sfSales, "name": "sales", "path": "root.acme.sales"},
				{"id": sfSupport, "name": "support", "path": "root.acme.support"},
				{"id": sfGlobex, "name": "globex", "path": "root.globex"},
			},
			"Users": {
				{"id": sfUAuthor, "name": "Ada Author", "kind": "human"},
				{"id": sfUNone, "kind": "human"},
			},
			"SavedTreeFilters": {
				filter(sfPrivate, sfUAuthor, nil, sfScope, "mine"),
				filter(sfAtAcme, sfUAcme, sfAcme, sfScope, "acme open"),
				filter(sfAtSales, sfUAuthor, sfSales, sfScope, "sales open"),
				filter(sfOtherScope, sfUAcme, sfAcme, "pages.Other/Tree1", "elsewhere"),
				filter(sfCurPrivate, sfUCurator, nil, sfScope, "curator's own"),
			},
			"SavedTreeFilterDefaults": {
				{"id": sfDefAuthor, "user_id": sfUAuthor, "scope_key": sfScope, "filter_id": sfAtSales},
				{"id": sfDefAcme, "user_id": sfUAcme, "scope_key": sfScope, "filter_id": sfAtAcme},
			},
		})
		resolver := func(ctx context.Context) (GroupSet, error) {
			u, _ := auth.UserFromContext(ctx)
			return sfSets[u.ID], nil
		}
		perms := sfPerms()
		hooks := NewHooks()
		RegisterBuiltinHooks(s, rec, hooks)
		RegisterSavedFilterHooks(s, hooks, rec, resolver, perms)
		RegisterPersonalHooks(s, hooks, rec)
		hub := eventbus.NewHub()
		extra := graphql.Fields{
			"viewer":                ViewerField(rec, s.Tables["Users"]),
			"savedTreeFilterAccess": SavedTreeFilterAccessField(rec, s.Tables["Groups"], resolver, perms),
		}
		psrc := &projectionPublishingSource{recordingSource: rec, hub: hub}
		gs, err := BuildGraphQLSchemaWithGroups(s, psrc, hubAdapter{hub: hub}, hooks, resolver, nil, extra)
		if err != nil {
			t.Fatalf("build schema: %v", err)
		}
		tbl := s.Tables["SavedTreeFilters"]
		users := []string{sfUAuthor, sfUSales}
		narrow := make(map[string][]string, len(users))
		for _, user := range users {
			narrow[user] = projectionIDs(t, gs, sfCtx(user), `{ savedTreeFilters { id } }`, "savedTreeFilters")
		}
		reads := rec.readsOf("list", "SavedTreeFilters")
		if len(reads) == 0 {
			t.Fatal("no SavedTreeFilters list read recorded")
		}
		lastCols := reads[len(reads)-1].cols
		for _, wide := range []string{"query", "name", "scope_key"} {
			for _, c := range lastCols {
				if c == wide {
					t.Errorf("narrow SavedTreeFilters read fetched %s: %v", wide, lastCols)
				}
			}
		}
		full := `{ savedTreeFilters { ` + allScalarSelection(tbl) + ` } }`
		for _, user := range users {
			all := projectionIDs(t, gs, sfCtx(user), full, "savedTreeFilters")
			if !reflect.DeepEqual(narrow[user], all) {
				t.Errorf("%s: narrow ids %v, full ids %v", user, narrow[user], all)
			}
		}
		if reflect.DeepEqual(narrow[sfUAuthor], narrow[sfUSales]) {
			t.Errorf("%s and %s have the same visible set %v; the subtest needs differing sets", sfUAuthor, sfUSales, narrow[sfUAuthor])
		}
	})
}

// TestProjection_AfterReadColumnsNarrow pins the finding behind the
// projection: every column an AfterRead hook reads from a listed row is
// narrow, so projectedColumns always fetches it and no AfterReadNeeds
// mechanism is needed. See the comment on projectedColumns in sql.go.
func TestProjection_AfterReadColumnsNarrow(t *testing.T) {
	s, err := parser.ParseDir("../../schema")
	if err != nil {
		t.Fatalf("ParseDir: %v", err)
	}
	notWide := func(table, col string) {
		t.Helper()
		tbl, ok := s.Tables[table]
		if !ok {
			t.Fatalf("table %s not in schema", table)
		}
		f, ok := tbl.FieldsByName[col]
		if !ok {
			t.Fatalf("table %s has no column %s", table, col)
		}
		if isWideBase(f.Type.Base) {
			t.Errorf("%s.%s is wide (%s); an AfterRead hook reads it from listed rows", table, col, f.Type.Base)
		}
	}
	// comment_visibility.go commentRowVisible.
	notWide("TicketComments", "audience")
	notWide("TicketComments", "author_id")
	notWide("TicketComments", "audience_group_id")
	// saved_filters.go savedFilterRowVisible.
	notWide("SavedTreeFilters", "owner_user_id")
	notWide("SavedTreeFilters", "shared_group_id")

	names := make([]string, 0, len(s.Tables))
	for name := range s.Tables {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		tbl := s.Tables[name]
		// personal_hooks.go reads the @personal column.
		if col := tbl.Directives.Personal; col != "" {
			notWide(name, col)
		}
		// scoped_hooks.go reads group_id.
		if tbl.Directives.Scoped {
			notWide(name, "group_id")
		}
		// audit.go auditIDs reads id and group_id on @audited tables.
		if tbl.Directives.Audited {
			notWide(name, "id")
			if _, ok := tbl.FieldsByName["group_id"]; ok {
				notWide(name, "group_id")
			}
		}
	}
}