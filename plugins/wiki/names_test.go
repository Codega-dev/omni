package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"example.com/omni/plugin"
)

// countingPeople is the Users table with the lookups it was asked for.
type countingPeople struct {
	fakePeople
	asked [][]string
	err   error
}

func (c *countingPeople) People(ctx context.Context, ids, emails []string) ([]account, error) {
	c.asked = append(c.asked, append(slices.Clone(ids), emails...))
	if c.err != nil {
		return nil, c.err
	}
	return c.fakePeople.People(ctx, ids, emails)
}

const goneID = "00000000-0000-4000-8000-00000000dead"

// TestReview_People: every answer with a review names the people in it, those and
// no others, by one lookup, and never by their email address.
func TestReview_People(t *testing.T) {
	g := newRevRig(t)
	people := &countingPeople{fakePeople: testPeople()}
	people.fakePeople[benID] = account{ID: benID, Email: "ben@example.com"}
	g.s.signs.people = people
	named := func(what string, got map[string]string, want map[string]string) {
		t.Helper()
		if !maps.Equal(got, want) {
			t.Errorf("%s: %v, want %v", what, got, want)
		}
		if len(people.asked) != 1 {
			t.Errorf("%s: %d lookups: %v", what, len(people.asked), people.asked)
		}
		people.asked = nil
	}

	raw := callHandler(t, g.s.reviewRead, map[string]any{"draft": "d", "path": "a.md"})
	if strings.Contains(string(raw), "people") || len(people.asked) != 0 {
		t.Errorf("nobody to name: %s, %v", raw, people.asked)
	}
	// Each step is a person's own words, so nobody has to be validated first.
	out, err := g.write(ana, g.s.reviewComment, "a.md", comments(jComment("c1", "Hm")), nil)
	if err != nil {
		t.Fatal(err)
	}
	named("comment", out.People, map[string]string{anaID: "Ana Example"})
	reply := strings.Replace(jComment("c1", "Hm"), `"replies":[]`, `"replies":[{"id":"r1","author":"x","at":1,"text":"Yes"}]`, 1)
	if out, err = g.write(ben, g.s.reviewComment, "a.md", comments(reply), nil); err != nil {
		t.Fatal(err)
	}
	named("a reply by somebody without a name", out.People, map[string]string{anaID: "Ana Example", benID: ""})
	out = g.mustWrite(t, cam, "a.md", suggests(jInsert("s1", "two", camID)))
	everyone := map[string]string{anaID: "Ana Example", benID: "", camID: "Cam Example"}
	named("write", out.People, everyone)
	named("read", g.read(t, "a.md").People, everyone)

	saved := g.save(t, cam, map[string]any{"files": []any{
		file("a.md", page("A", "one"), map[string]any{"review": comments(jComment("c1", "Hm"))}),
		file("b.md", page("B", "bee"), map[string]any{"review": comments(jComment("c2", "Oh"))})}})
	named("save", saved.Reviews["a.md"].People, everyone)
	if got := saved.Reviews["b.md"].People; !maps.Equal(got, map[string]string{camID: "Cam Example"}) {
		t.Errorf("the other page names %v", got)
	}

	if raw := string(callHandler(t, g.s.reviewRead, map[string]any{"draft": "d", "path": "a.md"})); strings.Contains(raw, "example.com") {
		t.Errorf("an address was told: %s", raw)
	}
	// Somebody whose account is gone is not in the answer; one whose name is their
	// address has none.
	delete(people.fakePeople, anaID)
	people.fakePeople[camID] = account{ID: camID, Email: "cam@example.com", Name: "cam@example.com"}
	people.asked = nil
	named("later", g.read(t, "a.md").People, map[string]string{benID: "", camID: ""})

	people.err = errors.New("server 500")
	if got := g.read(t, "a.md"); got.People != nil || got.ids() != "c1 r1 s1" {
		t.Errorf("names cannot be read: %+v", got)
	}
	g.s.signs.people = nil
	if got := g.read(t, "a.md"); got.People != nil || got.ids() != "c1 r1 s1" {
		t.Errorf("no accounts at all: %+v", got)
	}
}

// TestDrafts_Names: rows, details and comments say what to call people, by one
// lookup however many drafts there are.
func TestDrafts_Names(t *testing.T) {
	s, r := twoDrafts(t)
	r.newDraft("cam-old", "CAM@example.com", map[string]*string{"cam.md": str(page("Cam", ""))})
	r.newDraft("robot", goneID, map[string]*string{"robot.md": str(page("Robot", ""))})
	people := &countingPeople{fakePeople: testPeople()}
	people.fakePeople[benID] = account{ID: benID, Email: "ben@example.com"}
	s.signs.people = people
	if err := call(as(cam), s.draftAssign, map[string]any{"draft": "ben-notes", "assignee": "Cam@example.com"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := call(as(cam), s.draftComment, map[string]any{"draft": "ben-notes", "comment": "Look"}, nil); err != nil {
		t.Fatal(err)
	}
	people.asked = nil

	rows := listDrafts(t, s, as(ana), nil)
	if len(people.asked) != 1 {
		t.Errorf("%d lookups: %v", len(people.asked), people.asked)
	}
	var got []string
	for _, r := range rows {
		got = append(got, fmt.Sprintf("%s: %s, %s", r.ID, r.CreatorName, r.AssigneeName))
	}
	// Ana's account spells her address with a capital, the draft without.
	want := "ana-intro: ana@example.com, |ben-notes: ben@example.com, Cam Example|cam-old: Cam Example, |robot: " + goneID + ", "
	if strings.Join(got, "|") != want {
		t.Errorf("rows\n%s, want\n%s", strings.Join(got, "|"), want)
	}
	if rows[1].Creator != "ben@example.com" || rows[1].Assignee != "Cam@example.com" {
		t.Errorf("the fields from before changed: %+v", rows[1])
	}

	people.asked = nil
	var d draftDetailsOut
	if err := call(as(ana), s.draftDetails, map[string]any{"draft": "ben-notes"}, &d); err != nil {
		t.Fatal(err)
	}
	if d.AssigneeName != "Cam Example" || d.Comments[0].AuthorName != "Cam Example" || d.Comments[0].Author != "cam@example.com" ||
		!strings.HasPrefix(d.CommentsText, "Cam Example (") || len(people.asked) != 1 {
		t.Errorf("details %+v, %d lookups", d, len(people.asked))
	}
	var c struct{ Comments []commentOut }
	if err := call(as(ana), s.draftComments, map[string]any{"draft": "ben-notes"}, &c); err != nil {
		t.Fatal(err)
	}
	if len(c.Comments) != 1 || c.Comments[0].AuthorName != "Cam Example" || c.Comments[0].Text != "Look" || c.Comments[0].Comment != "Look" {
		t.Errorf("comments %+v", c)
	}
	people.err = errors.New("server 500")
	if rows := listDrafts(t, s, as(ana), nil); rows[1].AssigneeName != "Cam@example.com" {
		t.Errorf("names cannot be read: %+v", rows[1])
	}
}

// TestNames_AddressesThatDifferInCase: two accounts whose addresses differ in case
// only are two people, and neither is called by the other's name.
func TestNames_AddressesThatDifferInCase(t *testing.T) {
	s := &server{}
	s.signs.people = fakePeople{anaID: {ID: anaID, Email: "Ana@example.com", Name: "Ana"}, benID: {ID: benID, Email: "ana@example.com", Name: "Other"}}
	names := s.peopleNamed(context.Background(), []string{"Ana@example.com", "ana@example.com"})
	if a, b := nameOr(names, "Ana@example.com"), nameOr(names, "ana@example.com"); a != "Ana" || b != "Other" {
		t.Errorf("%s and %s", a, b)
	}
}

// TestNames_NobodyIsNobody: an account without an address is not who a draft
// without an assignee belongs to, nor who wrote a comment without an author.
func TestNames_NobodyIsNobody(t *testing.T) {
	s := &server{}
	s.signs.people = fakePeople{anaID: {ID: anaID, Name: "Ana"}}
	names := s.peopleNamed(context.Background(), []string{anaID, ""})
	for _, who := range []string{"", " "} {
		if n := nameOr(names, who); n != who {
			t.Errorf("%q is called %q", who, n)
		}
		if n, ok := nameIn(names, who); ok {
			t.Errorf("%q has an account, named %q", who, n)
		}
	}
	if n := nameOr(names, anaID); n != "Ana" {
		t.Errorf("Ana is called %q", n)
	}
}

// TestGqlPeople proves the lookup sends lists, never null, and takes no more
// people than it asked about.
func TestGqlPeople(t *testing.T) {
	var vars map[string]any
	answer := `{"data":{"users":[{"id":"` + anaID + `","email":"ana@example.com","name":null}]}}`
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Variables map[string]any }
		_ = json.NewDecoder(r.Body).Decode(&req)
		vars = req.Variables
		_, _ = w.Write([]byte(answer))
	}))
	defer ts.Close()
	client, err := plugin.NewClient(plugin.Credentials{Endpoint: ts.URL + "/query", APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	g := gqlSigns{client}
	got, err := g.People(context.Background(), []string{anaID}, nil)
	if err != nil || len(got) != 1 || got[0] != (account{ID: anaID, Email: "ana@example.com"}) {
		t.Errorf("%+v, %v", got, err)
	}
	if e, ok := vars["emails"].([]any); !ok || len(e) != 0 {
		t.Errorf("sent %v", vars)
	}
	if _, err := g.People(context.Background(), nil, nil); err == nil {
		t.Error("took somebody nobody asked about")
	}
}
