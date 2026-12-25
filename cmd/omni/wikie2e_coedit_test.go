//go:build e2e

package main

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Co-editing: garnish's editors publish what people type on doc.wiki.<draft>
// <page>, and on doc.<document> outside the wiki. Whoever may listen reads it, and
// whoever may publish types along.

func hearing(names ...string) string {
	var quoted []string
	for _, n := range names {
		quoted = append(quoted, strconv.Quote(n))
	}
	return `subscription { events(types: [` + strings.Join(quoted, ", ") + `]) { eventType payload actorUserID } }`
}

func (p *person) types(name, text string) error {
	return p.query(`mutation($t: String!, $p: JSON) { publish(type: $t, payload: $p) }`, obj{"t": name, "p": obj{"draft": text}}, nil)
}

func (w *world) testCoEditing(t *testing.T) {
	const (
		page     = "doc.wiki.new%20season/guides/setup.md" // as garnish names it
		document = "doc.notes/crew.md"
	)
	// Every way of naming the wiki's family, and names that only look like it.
	inFamily := []string{page, "doc.wiki.x", "DOC.WIKI.new%20season/guides/setup.md", "Doc.Wiki.x", "doc.wi\u212ai.x", "doc.wiki.*", "doc.wiki.a," + document}
	outside := []string{document, "doc.x", "doc.*", "doc.wiki", "doc.wiki.", "doc.wikix.a", "doc..wiki.a", "doc.wiki%2ea", "doc.%77iki.a", "doc.%2Fwiki.a",
		"doc. wiki.a", "doc.\uff57iki.a", "doc.", "doc", " doc.wiki.a", "wiki.a", "*"}
	mayNot := func(p *person, names ...string) {
		t.Helper()
		for _, name := range names {
			if l, err := p.subscribeTo(hearing(name), nil); err == nil {
				l.conn.Close()
				t.Errorf("%s may listen on %q", p.email, name)
			}
			if err := p.types(name, "x"); err == nil {
				t.Errorf("%s may publish on %q", p.email, name)
			}
		}
	}
	for _, p := range []*person{w.nobody, w.olga, w.rita} {
		mayNot(p, inFamily...)
		mayNot(p, outside...)
	}
	for _, p := range []*person{w.eli, w.emma, w.pat} {
		mayNot(p, outside...)
	}

	open := func(p *person, names ...string) *listener {
		t.Helper()
		l, err := p.subscribeTo(hearing(names...), nil)
		if err != nil {
			t.Fatalf("%s listens on %q: %v", p.email, names, err)
		}
		t.Cleanup(func() { l.conn.Close() })
		return l
	}
	hears := func(l *listener, name, text string, from *person) {
		t.Helper()
		c := l.next(t, text)
		var f struct {
			Payload struct {
				Data struct {
					Events struct{ EventType, ActorUserID string }
				}
			}
		}
		if err := json.Unmarshal([]byte(c.Raw), &f); err != nil || f.Payload.Data.Events.EventType != name || f.Payload.Data.Events.ActorUserID != from.id {
			t.Errorf("heard %s, want %q from %s", c.Raw, name, from.email)
		}
	}

	// Two editors on one page, each seeing what the other types and from whom.
	eli, emma, pattern := open(w.eli, page), open(w.emma, page), open(w.pat, "doc.wiki.*")
	for i, p := range []*person{w.eli, w.emma, w.pat} {
		text := fmt.Sprintf("keystroke %d", i)
		if err := p.types(page, text); err != nil {
			t.Fatalf("%s types: %v", p.email, err)
		}
		hears(eli, page, text, p)
		hears(emma, page, text, p)
	}
	// Naming the pattern listens to a channel spelled that way, not to the family;
	// another page's editors are not heard either.
	if err := w.eli.types("doc.wiki.other/guides/setup.md", "elsewhere"); err != nil {
		t.Fatal(err)
	}
	if got := append(pattern.quiet(), emma.quiet()...); len(got) != 0 {
		t.Errorf("heard what was said on other names: %v", got)
	}
	// One name that is refused refuses the subscription, the others with it.
	if _, err := w.eli.subscribeTo(hearing(page, document), nil); err == nil {
		t.Error("a refused name was let in beside a granted one")
	}

	// Outside the wiki nobody co-edits until an operator grants doc.*, and that
	// grant does not reach the wiki.
	w.omni("signup-rule", "add", "--email", "finn@example.test", "--effect", "allow")
	finn := w.newPerson("finn@example.test")
	if err := finn.signIn("apikey"); err != nil {
		t.Fatal(err)
	}
	mayNot(finn, document, page)
	comma := open(w.eli, "doc.wiki.a,"+document) // one name, not two
	w.groupRole("co_editors", finn, "subscribe channel:doc.*", "write channel:doc.*")
	l := open(finn, document)
	if err := finn.types(document, "granted"); err != nil {
		t.Errorf("publish with a grant on doc.*: %v", err)
	}
	hears(l, document, "granted", finn)
	if got := comma.quiet(); len(got) != 0 {
		t.Errorf("a comma in a name let in another channel: %v", got)
	}
	mayNot(finn, inFamily...)
	mayNot(w.eli, document)

	w.testRefusedSubscribe(t, page)
}

// testRefusedSubscribe: a client that is refused is told so at once, under its
// subscription's id and with the grant that is missing, and its socket stays open.
func (w *world) testRefusedSubscribe(t *testing.T, name string) {
	conn, err := w.rita.socket()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	asked := time.Now()
	if err := conn.WriteJSON(subscribeFrame("page", hearing(name))); err != nil {
		t.Fatal(err)
	}
	var f socketFrame
	if err := conn.ReadJSON(&f); err != nil || f.Type != "error" || f.ID != "page" || !strings.Contains(string(f.Payload), "not authorized to subscribe channel:doc.wiki.*") {
		t.Fatalf("refused with %+v %s, %v", f, f.Payload, err)
	}
	if took := time.Since(asked); took > 2*time.Second {
		t.Errorf("the refusal took %v", took)
	}
	if err := conn.WriteJSON(socketFrame{Type: "ping"}); err != nil {
		t.Fatal(err)
	}
	if err := conn.ReadJSON(&f); err != nil || f.Type != "pong" {
		t.Errorf("after the refusal the socket answers %+v, %v", f, err)
	}
	if err := w.rita.types(name, "x"); err == nil || !strings.Contains(err.Error(), "not authorized to write channel:doc.wiki.*") {
		t.Errorf("a refused publish says %v", err)
	}
}
