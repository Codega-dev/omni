package main

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"
)

func TestDraftRename(t *testing.T) {
	s, _ := twoDrafts(t)
	ana := asUser("ana@example.com")
	callHandler(t, s.draftAssign, map[string]any{"draft": "ana-intro", "assignee": "ben@example.com"})
	callHandler(t, s.draftRename, map[string]any{"draft": "ana-intro", "name": "  Spring: tide tables "})
	row := listDrafts(t, s, ana, nil)[0]
	if row.ID != "ana-intro" || row.Name != "Spring: tide tables" || row.Assignee != "ben@example.com" || row.Creator != "ana@example.com" {
		t.Errorf("the renamed draft is %+v", row)
	}
	// Its own name is no clash, in any case.
	callHandler(t, s.draftRename, map[string]any{"draft": "ana-intro", "name": "spring: TIDE tables"})
	for name, want := range map[string]string{
		"": "a letter", " -- ": "a letter", "a\nb": "one line", strings.Repeat("é", 101): "100 characters", "BEN-notes": `called "ben-notes"`,
	} {
		if err := callHandlerErr(t, s.draftRename, map[string]any{"draft": "ana-intro", "name": name}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("name %q: %v, want %q", name, err, want)
		}
	}
	for _, req := range []map[string]any{{"name": "x"}, {"draft": "gone", "name": "x"}} {
		if err := callHandlerErr(t, s.draftRename, req); err == nil {
			t.Errorf("%v was accepted", req)
		}
	}
	if got := listDrafts(t, s, ana, nil)[0].Name; got != "spring: TIDE tables" {
		t.Errorf("after the refusals it is called %q", got)
	}
}

func TestPeople(t *testing.T) {
	s, _ := twoDrafts(t)
	if err := callHandlerErr(t, s.people, map[string]any{}); err == nil {
		t.Error("a server without accounts listed people")
	}
	people := testPeople()
	people["bot"] = account{ID: "bot", Email: "ana-bot@example.com", Kind: "service"}
	people["dan"] = account{ID: "dan", Email: "dan@example.com", Kind: "human"}
	s.signs.people, s.graph = people, &fakeGrants{}
	for query, want := range map[string]string{"": "dan@example.com Ana Example Ben Example Cam Example", " ANA": "Ana Example", "dan@": "dan@example.com", "nobody": ""} {
		var out struct{ People []personOut }
		if err := call(as(cam), s.people, map[string]any{"query": query}, &out); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, p := range out.People {
			if p.ID == "" || p.Email == "" {
				t.Errorf("%+v has no id or address", p)
			}
			got = append(got, p.Name)
		}
		if strings.Join(got, " ") != want {
			t.Errorf("%q finds %q, want %q", query, got, want)
		}
	}
}

var whoMayField = regexp.MustCompile(`(p\d+): canPerform\(resource: "handler:([\w.]+)", action: "invoke", user: "([^"]*)"(?:, groupId: "([^"]*)")?\)`)

// answerWhoMay answers whoMayUse's question as may does, by user, handler and group.
func answerWhoMay(query string, may func(user, handler, group string) bool) (json.RawMessage, error) {
	out := map[string]bool{}
	for _, m := range whoMayField.FindAllStringSubmatch(query, -1) {
		out[m[1]] = may(m[3], m[2], m[4])
	}
	return json.Marshal(out)
}

// grantsIn is omni with roles held in groups: who may read the pages of which.
type grantsIn map[string]string

func (g grantsIn) Execute(_ context.Context, query string, _ map[string]any) (json.RawMessage, error) {
	return answerWhoMay(query, func(user, handler, group string) bool {
		in, ok := g[user]
		return ok && handler == "wiki.page" && (group == "" || group == in)
	})
}

// TestPeople_OnlyTheRepositorys covers the invariant of people.go: a repository's
// editor is told of the people of its group, and a wiki's of those who may use it.
func TestPeople_OnlyTheRepositorys(t *testing.T) {
	s, _ := twoDrafts(t)
	s.signs.people = testPeople()
	s.graph = grantsIn{anaID: "docs", benID: "lab"} // Cam has no part in either
	for group, want := range map[string]string{"docs": "Ana Example", "lab": "Ben Example", "yard": "", "": "Ana Example Ben Example"} {
		s.group = group
		for _, query := range []string{"", "example.com"} {
			if got := peopleFound(t, s, query); got != want {
				t.Errorf("group %q, %q: %q, want %q", group, query, got, want)
			}
		}
	}
	s.graph = &fakeGrants{down: true}
	if err := call(as(cam), s.people, map[string]any{}, nil); err == nil {
		t.Error("people were listed though omni did not say who may use the wiki")
	}
}

// TestPeople_PagesPastTheOthers: people of other groups that sort first do not
// crowd out the wiki's own.
func TestPeople_PagesPastTheOthers(t *testing.T) {
	s, _ := twoDrafts(t)
	people, may := fakePeople{}, grantsIn{}
	for i := range 3*peopleBatch + maxPeople {
		id := fmt.Sprintf("u%04d", i)
		people[id] = account{ID: id, Name: id, Email: id + "@example.com", Kind: "human"}
		if i >= 2*peopleBatch+10 {
			may[id] = "docs"
		}
	}
	s.signs.people, s.graph, s.group = people, may, "docs"
	got := strings.Fields(peopleFound(t, s, ""))
	if len(got) != maxPeople || got[0] != "u0210" || got[maxPeople-1] != "u0259" {
		t.Errorf("%d people: %v", len(got), got)
	}
}

func peopleFound(t *testing.T, s *server, query string) string {
	t.Helper()
	var out struct{ People []personOut }
	if err := call(as(cam), s.people, map[string]any{"query": query}, &out); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range out.People {
		names = append(names, p.Name)
	}
	return strings.Join(names, " ")
}
