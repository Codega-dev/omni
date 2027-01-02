//go:build e2e

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestWikiE2ERepos is a wiki of two repositories whose groups have people of their
// own (WIKI_REPOSITORIES), on real processes as TestWikiE2E. It starts as a wiki of
// one, and what it has to show is that a role in one repository is nothing in the
// other: for every handler and tool, and for what is heard and typed.
func TestWikiE2ERepos(t *testing.T) {
	e := newE2EEnv(t)
	o := operate(t, e.newInstall(t, harbour()))
	o.newGroup("Harbour")
	o.enable()
	first := o.group
	rita, pat := o.invite("rita@example.test", "wiki_reader"), o.invite("pat@example.test", "wiki_publisher")
	o.newGroup("Port")
	o.enable()
	boss := o.invite("boss@example.test", "wiki_publisher")
	o.newGroup("Port.Yard")
	o.enable()
	yard := o.group
	yara := o.invite("yara@example.test", "wiki_editor")
	o.alsoIn("rita@example.test", "wiki_editor")

	yardOrigin := o.addOrigin("yard", map[string]string{
		"docs/_index.md":       mdPage("title: Yard", "Start here."),
		"docs/guides/setup.md": mdPage("title: Yard setup", "Chock the hull."),
		"docs/talks/tour.ss":   "---\ntitle: Yard tour\n---\n---\n# Welcome\n---\n## The slip\nChock the hull.\n",
		"secret.md":            mdPage("title: Not a page", ""),
	})
	o.step("GIT_REPOSITORIES, WIKI_GROUP_ID and WIKI_REPOSITORIES; start git and wiki again")
	o.configure("git", "GIT_REPOSITORIES = "+`[{"name":"yard","url":"`+yardOrigin+`"}]`)
	o.configure("wiki", "WIKI_TITLE = Harbour\nWIKI_GROUP_ID = "+first+"\nWIKI_REPOSITORIES = "+
		`[{"name":"yard","title":"The yard","group_id":"`+yard+`","content_dir":"docs"}]`)
	at := func(repo string, body obj) obj {
		out := obj{"repo": repo}
		for k, v := range body {
			out[k] = v
		}
		return out
	}
	o.eventually("both repositories load", 90*time.Second, func() error {
		return errors.Join(yara.call("wiki.tree", at("yard", nil), nil), pat.call("wiki.tree", nil, nil))
	})

	o.run(t, "list", func(t *testing.T) {
		const read, all = `{"read":true,"edit":false,"publish":false,"improve":false}`, `{"read":true,"edit":true,"publish":true,"improve":false}`
		harbour := func(access string) string {
			return `{"repo":"","title":"Harbour","group_id":"` + first + `","access":` + access + `}`
		}
		theYard := `{"repo":"yard","title":"The yard","group_id":"` + yard + `","access":` + all + `}`
		for p, want := range map[*person]string{rita: harbour(read) + "," + theYard, pat: harbour(all), yara: theYard, boss: theYard} {
			if got := jsonOf(t, p, "wiki.repos", nil); got != `{"repos":[`+want+`]}` {
				t.Errorf("%s: %s", p.email, got)
			}
		}
	})

	heads := func() string { return o.git(o.origin, "for-each-ref") + "\n" + o.git(yardOrigin, "for-each-ref") }
	o.run(t, "a role in one is nothing in the other", func(t *testing.T) {
		before := heads()
		handlers := o.plugin(o.op, "wiki").Handlers
		if len(handlers) < 40 || !slices.Contains(handlers, "wiki.get_page") {
			t.Fatalf("the plugin has the handlers %v", handlers)
		}
		for _, h := range handlers {
			if h == "wiki.views.describe" || h == "wiki.repos" {
				continue
			}
			for _, c := range []struct {
				p    *person
				repo string
			}{{pat, "yard"}, {pat, "nowhere"}, {yara, ""}, {boss, ""}} {
				if strings.HasPrefix(h, "wiki.config.") || h == "wiki.logs.read" {
					refused(t, c.p, h, obj{}, "403") // the plugin's, for all repositories
					continue
				}
				if (h == "wiki.reindex" || h == "wiki.search.reports") && c.p == yara {
					refused(t, c.p, h, at(c.repo, nil), "403") // a publisher's, and yara is none anywhere
					continue
				}
				body := at(c.repo, obj{"path": "guides/setup.md", "draft": "x", "name": "x", "query": "setup", "slug": "guides/setup"})
				if err := c.p.call(h, body, nil); codeOf(err) != "502 NOT_FOUND" || !strings.Contains(err.Error(), "there is no repository") {
					t.Errorf("%s as %s in %q: %v", h, c.p.email, c.repo, err)
				}
			}
		}
		for _, h := range []string{"git.read", "git.ls", "git.commit"} {
			refused(t, yara, h, at("yard", obj{"path": "secret.md"}), "403")
		}
		if after := heads(); after != before {
			t.Errorf("something was written:\n%s\n%s", before, after)
		}
	})

	o.run(t, "each has its own pages, drafts and roles", func(t *testing.T) {
		var page e2ePage
		for repo, title := range map[string]string{"": "Setup", "yard": "Yard setup"} {
			if rita.must(t, "wiki.page", at(repo, obj{"path": "guides/setup.md"}), &page); page.Title != title {
				t.Errorf("setup of %q is %q", repo, page.Title)
			}
		}
		file := []any{obj{"path": "new.md", "source": mdPage("title: New", "Text."), "base_version": ""}}
		// Rita edits in the yard and only reads in the harbour.
		before := o.git(o.origin, "for-each-ref")
		refused(t, rita, "wiki.save_many", obj{"message": "New", "files": file}, "502 NOT_FOUND")
		refused(t, rita, "wiki.draft.create", obj{"name": "Plan"}, "502 NOT_FOUND")
		var draft struct{ ID string }
		rita.must(t, "wiki.draft.create", at("yard", obj{"name": "Plan"}), &draft)
		var saved e2eSaved
		if rita.must(t, "wiki.save_many", at("yard", obj{"draft": draft.ID, "message": "New", "files": file}), &saved); saved.Status != "saved" {
			t.Fatalf("%+v", saved)
		}
		if got := o.git(yardOrigin, "show", "--format=%ae", "--name-only", saved.Commit); got != rita.email+"\n\ndocs/new.md" {
			t.Errorf("the yard's commit: %s", got)
		}
		if after := o.git(o.origin, "for-each-ref"); after != before {
			t.Errorf("the harbour's branches changed: %s", after)
		}
		for repo, want := range map[string]bool{"": false, "yard": true} {
			if got := strings.Contains(jsonOf(t, rita, "wiki.drafts.list", at(repo, nil)), `"`+draft.ID+`"`); got != want {
				t.Errorf("the draft is among the drafts of %q: %v", repo, got)
			}
		}
		// Nobody of one repository is told of the people of the other alone.
		for p, want := range map[*person][]string{pat: {pat.email, rita.email}, yara: {boss.email, rita.email, yara.email}} {
			repo := map[*person]string{yara: "yard"}[p]
			var found struct{ People []struct{ Email string } }
			p.must(t, "wiki.people", at(repo, obj{"query": "@example.test"}), &found)
			var got []string
			for _, f := range found.People {
				if f.Email != o.op.email {
					got = append(got, f.Email)
				}
			}
			if slices.Sort(got); !slices.Equal(got, want) {
				t.Errorf("%s is told of %v, want %v", p.email, got, want)
			}
		}
		var out e2ePublished
		if boss.must(t, "wiki.draft.publish", at("yard", obj{"draft": draft.ID, "statuses": true}), &out); out.Status != "published" {
			t.Fatalf("%+v", out)
		}
		if yara.must(t, "wiki.page", at("yard", obj{"path": "new.md"}), &page); page.Title != "New" {
			t.Errorf("published: %+v", page)
		}
		refused(t, rita, "wiki.page", obj{"path": "new.md"}, "502 NOT_FOUND")
	})

	o.run(t, "a deck of slides is a page and prints as slides", func(t *testing.T) {
		var page e2ePage
		if yara.must(t, "wiki.page", at("yard", obj{"slug": "talks/tour.ss"}), &page); page.Title != "Yard tour" {
			t.Errorf("the deck: %+v", page)
		}
		if tree := jsonOf(t, yara, "wiki.tree", at("yard", nil)); !strings.Contains(tree, `"slug":"talks/tour.ss"`) {
			t.Errorf("the menu has no deck: %s", tree)
		}
		var pdf struct {
			URL   string
			Pages int
		}
		yara.must(t, "wiki.pdf", at("yard", obj{"path": "talks/tour.ss"}), &pdf)
		if code, raw := fetchLink(t, pdf.URL); code != 200 || !strings.HasPrefix(string(raw), "%PDF-") || pdf.Pages != 2 {
			t.Errorf("the deck as PDF: %d, %d bytes, %d pages", code, len(raw), pdf.Pages)
		}
	})

	o.run(t, "events stay in the group", func(t *testing.T) {
		const doc = `subscription { events(types: ["wiki.repo.changed"]) { eventType payload } }`
		hear := func(p *person) *listener {
			t.Helper()
			l, err := p.subscribeTo(doc, nil)
			if err != nil {
				t.Fatalf("%s listens: %v", p.email, err)
			}
			t.Cleanup(func() { l.conn.Close() })
			return l
		}
		patHears, bossHears, ritaHears := hear(pat), hear(boss), hear(rita)
		var draft struct{ ID string }
		yara.must(t, "wiki.draft.create", at("yard", obj{"name": "Heard"}), &draft)
		for _, l := range []*listener{bossHears, ritaHears} {
			if c := l.next(t, draft.ID); !strings.Contains(c.Raw, `"repo":"yard"`) {
				t.Errorf("the event says %s", c.Raw)
			}
		}
		if got := patHears.quiet(); len(got) != 0 {
			t.Errorf("the harbour's publisher hears of the yard: %v", got)
		}
		var own struct{ ID string }
		pat.must(t, "wiki.draft.create", obj{"name": "Own"}, &own)
		patHears.next(t, own.ID)
		if got := bossHears.quiet(); slices.ContainsFunc(got, func(c change) bool { return c.Draft == own.ID }) {
			t.Errorf("the yard's publisher hears of the harbour: %v", got)
		}

		// People who type into one page together.
		page := "doc.wiki_repo." + yard + "/yard/" + draft.ID + "/guides/setup.md"
		types := func(p *person, group string) error {
			return p.query(`mutation($t: String!, $g: ID, $p: JSON) { publish(type: $t, groupID: $g, payload: $p) }`, obj{"t": page, "g": group, "p": obj{"draft": "typed"}}, nil)
		}
		typing := map[*person]*listener{}
		for _, p := range []*person{pat, yara, rita} {
			l, err := p.subscribeTo(hearing(page), nil)
			if err != nil {
				t.Fatalf("%s listens: %v", p.email, err)
			}
			t.Cleanup(func() { l.conn.Close() })
			typing[p] = l
		}
		if err := types(pat, yard); err == nil {
			t.Error("the harbour's publisher types into the yard's draft")
		}
		if err := types(rita, first); err == nil {
			t.Error("a reader of the harbour types there")
		}
		if err := types(yara, yard); err != nil {
			t.Errorf("the yard's editor types: %v", err)
		}
		typing[rita].next(t, "typed")
		if got := typing[pat].quiet(); len(got) != 0 {
			t.Errorf("the harbour's publisher reads what is typed in the yard: %v", got)
		}
	})
}

// addOrigin makes another content repository for the install.
func (in *install) addOrigin(name string, pages map[string]string) string {
	in.t.Helper()
	origin, work := filepath.Join(in.dir, name+".git"), filepath.Join(in.dir, "seed-"+name)
	writeFiles(in.t, work, pages)
	in.git(in.dir, "init", "-q", "--bare", "-b", "main", origin)
	in.git(work, "init", "-q", "-b", "main")
	in.git(work, "add", "-A")
	in.git(work, "-c", "user.name=Seed", "-c", "user.email=seed@example.test", "commit", "-q", "-m", "Seed")
	in.git(work, "push", "-q", origin, "main")
	return origin
}

// configure adds lines to a plugin's configuration and starts it again.
func (in *install) configure(plugin, lines string) {
	in.t.Helper()
	conf := filepath.Join(in.dir, "configs", plugin+"-plugin.local.ini")
	raw, err := os.ReadFile(conf)
	if err == nil {
		err = os.WriteFile(conf, append(raw, lines+"\n"...), 0o600)
	}
	if err != nil {
		in.t.Fatal(err)
	}
	in.stop(plugin, syscall.SIGTERM)
	if _, err := in.launch(plugin); err != nil {
		in.t.Fatal(err)
	}
}

// alsoIn gives somebody who has an account a role in o.group too.
func (o *operated) alsoIn(email, role string) {
	o.t.Helper()
	o.step(`POST /access/add-people {"group_id": <the group>, "role_id": <%s>, "entries": ["%s"]}`, role, email)
	if err := o.op.post("/access/add-people", map[string]any{"group_id": o.group, "role_id": o.roles[role], "entries": []string{email}}, nil, nil); err != nil {
		o.t.Fatal(fmt.Errorf("%s in another group: %w", email, err))
	}
}

// addRepository gives the wiki a second repository, with a group whose editors are the
// named of the wiki's people, and returns when both can be read.
func (w *world) addRepository(name, title string, pages map[string]string, editors []string) error {
	first, roles := w.group, w.roles
	defer func() { w.group, w.roles = first, roles }()
	w.newGroup(strings.ToUpper(name[:1]) + name[1:])
	w.enable()
	list, err := json.Marshal([]obj{{"name": name, "title": title, "group_id": w.group}})
	if err != nil {
		return err
	}
	var them []*person
	for _, p := range w.staff() {
		if slices.ContainsFunc(editors, func(who string) bool { return strings.HasPrefix(p.email, who+"@") }) {
			w.alsoIn(p.email, "wiki_editor")
			them = append(them, p)
		}
	}
	w.configure("git", `GIT_REPOSITORIES = [{"name":"`+name+`","url":"`+w.addOrigin(name, pages)+`"}]`)
	w.configure("wiki", "WIKI_GROUP_ID = "+first+"\nWIKI_REPOSITORIES = "+string(list))
	w.answers(w.t, w.rita)
	for end := time.Now().Add(90 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		errs := []error{w.rita.call("wiki.tree", nil, nil)} // the first loads again too
		for _, p := range them {
			errs = append(errs, p.call("wiki.tree", obj{"repo": name}, nil))
		}
		if err := errors.Join(errs...); err == nil || time.Now().After(end) {
			return err
		}
	}
}
