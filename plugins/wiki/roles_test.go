package main

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"example.com/omni/plugin"
)

// grantedHandlers expands a role template the way the server instantiates
// it for a group (cmd/omni expandTemplateGrants): a literal `invoke
// handler:<name>` grants that handler, and `invoke handler:<prefix>.*` every
// announced handler under the prefix.
func grantedHandlers(t *testing.T, tmpl plugin.RoleTemplate, announced []string) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	for _, g := range tmpl.Grants {
		if strings.HasPrefix(g.Resource, "channel:") {
			continue // TestRoles_Channels checks them
		}
		if g.Action != "invoke" || !strings.HasPrefix(g.Resource, "handler:") {
			t.Fatalf("%s: unexpected grant %+v", tmpl.Name, g)
		}
		name := strings.TrimPrefix(g.Resource, "handler:")
		if prefix, ok := strings.CutSuffix(name, "*"); ok {
			for _, h := range announced {
				if strings.HasPrefix(h, prefix) {
					out[h] = true
				}
			}
			continue
		}
		if !slices.Contains(announced, name) {
			t.Errorf("%s grants %s, which the plugin does not register", tmpl.Name, name)
		}
		out[name] = true
	}
	return out
}

// wikiRoles loads roles.txt and expands each role against the registered
// handlers.
func wikiRoles(t *testing.T) (map[string]map[string]bool, []string) {
	t.Helper()
	announced := []string{"wiki.repos"} // of the plugin, not of one repository
	for _, h := range (&server{}).handlers() {
		announced = append(announced, h.name)
	}
	for _, sp := range wikiToolSpecs() {
		announced = append(announced, sp.Name)
	}
	tmpls, err := plugin.LoadRoles("roles.txt")
	if err != nil {
		t.Fatal(err)
	}
	roles := map[string]map[string]bool{}
	for _, tm := range tmpls {
		roles[tm.Name] = grantedHandlers(t, tm, announced)
	}
	return roles, announced
}

// TestRoles_Templates proves the role boundary roles.txt draws: every handler
// is reachable, publishers hold the publisher handlers, readers do not, and
// the editor's own list (outside the marked day-one block) holds none of
// them.
func TestRoles_Templates(t *testing.T) {
	roles, announced := wikiRoles(t)
	for _, name := range []string{"wiki_reader", "wiki_editor", "wiki_publisher"} {
		if roles[name] == nil {
			t.Fatalf("roles.txt has no [%s]", name)
		}
	}
	for _, h := range announced {
		if !strings.HasPrefix(h, "wiki.") {
			t.Errorf("handler %s lacks the wiki. prefix, so role wildcards miss it", h)
		}
		if !roles["wiki_publisher"][h] {
			t.Errorf("wiki_publisher lacks %s", h)
		}
	}
	for _, h := range append(slices.Clone(publisherHandlers), "wiki.save", "wiki.save_many", "wiki.review.write", "wiki.draft.discard", "wiki.draft.assign", "wiki.draft.rename", "wiki.people", "wiki.draft.create") {
		if roles["wiki_reader"][h] {
			t.Errorf("wiki_reader holds %s", h)
		}
	}
	// Readers see drafts, their details and their comments; editors also
	// assign them.
	for _, h := range []string{"wiki.drafts.list", "wiki.draft.details", "wiki.draft.comments", "wiki.draft.comment", "wiki.review.read", "wiki.review.comment"} {
		if !roles["wiki_reader"][h] || !roles["wiki_editor"][h] {
			t.Errorf("%s is missing from wiki_reader or wiki_editor", h)
		}
	}
	if !roles["wiki_editor"]["wiki.draft.assign"] {
		t.Error("wiki_editor cannot assign a draft")
	}

	// The editor's grants outside the day-one block are its narrowed role.
	raw, err := os.ReadFile("roles.txt")
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	begin := strings.Index(text, "# BEGIN editors-also-publish")
	end := strings.Index(text, "# END editors-also-publish")
	if begin < 0 || end < begin {
		t.Fatal("roles.txt lost the marked editors-also-publish block")
	}
	block := text[begin:end]
	narrowed, err := plugin.ParseRoles([]byte(text[:begin] + text[end:]))
	if err != nil {
		t.Fatal(err)
	}
	var blockHandlers []string
	for _, line := range strings.Split(block, "\n") {
		if h, ok := strings.CutPrefix(strings.TrimSpace(line), "invoke "); ok {
			blockHandlers = append(blockHandlers, h)
		}
	}
	slices.Sort(blockHandlers)
	want := slices.Sorted(slices.Values(publisherHandlers))
	if !slices.Equal(blockHandlers, want) {
		t.Errorf("the day-one block grants %v, want exactly the publisher handlers %v", blockHandlers, want)
	}
	for _, tm := range narrowed {
		if tm.Name != "wiki_editor" {
			continue
		}
		got := grantedHandlers(t, tm, announced)
		for _, h := range publisherHandlers {
			if got[h] {
				t.Errorf("narrowed wiki_editor still holds %s", h)
			}
		}
		for _, h := range announced {
			if !got[h] && !slices.Contains(publisherHandlers, h) && !slices.Contains(upkeepHandlers, h) {
				t.Errorf("narrowed wiki_editor lacks %s", h)
			}
		}
	}
}

// TestRoles_EditorsAlsoPublish proves the owner's day-one decision is in
// effect: wiki_editor holds every handler wiki_publisher holds, so every
// current editor keeps publishing when the module is re-synced.
func TestRoles_EditorsAlsoPublish(t *testing.T) {
	roles, _ := wikiRoles(t)
	for h := range roles["wiki_publisher"] {
		if !roles["wiki_editor"][h] && !slices.Contains(upkeepHandlers, h) {
			t.Errorf("wiki_editor lacks %s, which wiki_publisher holds", h)
		}
	}
}

// TestRoles_ForKeys proves what a person can count on when they hand out a key: with
// wiki_viewer it changes nothing, with wiki_drafter it never publishes, and neither
// signs in their name. Otherwise they are the reader's and the editor's roles.
func TestRoles_ForKeys(t *testing.T) {
	roles, _ := wikiRoles(t)
	signs := []string{"wiki.sign", "wiki.sign.withdraw"}
	without := append([]string{"wiki.draft.comment", "wiki.review.comment", "wiki.search.feedback"}, signs...)
	for _, h := range (&server{}).sheetHandlers() {
		without = append(without, h.name) // it could clear the list of the key's owner
	}
	for _, c := range []struct {
		role, of string
		without  []string
	}{
		{"wiki_viewer", "wiki_reader", without},
		{"wiki_drafter", "wiki_editor", append(slices.Clone(publisherHandlers), signs...)},
	} {
		for h := range roles[c.of] {
			if want := !slices.Contains(c.without, h); roles[c.role][h] != want {
				t.Errorf("%s holds %s: %v. If it only reads, or only changes a draft, add \"invoke %s\" to it in roles.txt; if not, name it here", c.role, h, !want, h)
			}
		}
		for h := range roles[c.role] {
			if !roles[c.of][h] {
				t.Errorf("%s holds %s, which %s does not", c.role, h, c.of)
			}
		}
	}
}

// invokeAs mimics the server's per-handler gate: a caller whose role lacks
// the handler's invoke grant is refused before the plugin runs.
func invokeAs(ctx context.Context, role map[string]bool, s *server, handler string, body string) ([]byte, error) {
	if !role[handler] {
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "not allowed: invoke handler:%s", handler)
	}
	for _, h := range s.handlers() {
		if h.name == handler {
			return h.fn(ctx, []byte(body))
		}
	}
	return nil, errors.New("no handler " + handler)
}

// TestRoles_PublisherOnlyPath proves the publish path end to end through the
// roles: a narrowed editor's can_publish probe and publish are refused, a
// publisher's succeed.
func TestRoles_PublisherOnlyPath(t *testing.T) {
	roles, announced := wikiRoles(t)
	editor := map[string]bool{}
	for _, h := range announced {
		if roles["wiki_editor"][h] && !slices.Contains(publisherHandlers, h) {
			editor[h] = true
		}
	}
	s, r := wtServer(t, map[string]string{"home.md": page("Home", "")})
	r.newDraft("ana-intro", "ana@example.com", map[string]*string{"intro.md": str(page("Intro", ""))})
	ctx := asAna()

	for _, h := range []string{"wiki.can_publish", "wiki.draft.publish"} {
		_, err := invokeAs(ctx, editor, s, h, `{"draft":"ana-intro"}`)
		var ce *plugin.CodedError
		if !errors.As(err, &ce) || ce.Code != plugin.CodeNotAllowed {
			t.Errorf("narrowed editor %s: err = %v", h, err)
		}
	}
	out, err := invokeAs(ctx, roles["wiki_publisher"], s, "wiki.can_publish", `{}`)
	if err != nil || string(out) != `{"publisher":true}` {
		t.Fatalf("publisher can_publish = %s, %v", out, err)
	}
	if _, err := invokeAs(ctx, roles["wiki_publisher"], s, "wiki.draft.publish", `{"draft":"ana-intro"}`); err != nil {
		t.Fatal(err)
	}
	if len(r.published) != 1 {
		t.Error("the publisher's publish did not land")
	}
}

// TestDiscard_OwnVersusOthers proves decision 3: an editor discards a draft
// they created, is refused (NOT_ALLOWED) on another person's, and a
// publisher's discard_any removes anyone's. A draft with no recorded creator
// needs a publisher.
func TestDiscard_OwnVersusOthers(t *testing.T) {
	s, r := wtServer(t, map[string]string{"home.md": page("Home", "")})
	ctx := asAna()

	// Ana's draft is made by a save, as the editor makes it.
	raw := `{"message":"Intro","files":[{"path":"intro.md","source":"---\ntitle: Intro\n---\n","base_version":""}]}`
	if _, err := s.saveMany(ctx, []byte(raw)); err != nil {
		t.Fatal(err)
	}
	var mine string
	for id := range r.drafts {
		mine = id
	}
	if r.creators[mine] != "ana@example.com" {
		t.Fatalf("creator = %q", r.creators[mine])
	}
	r.newDraft("ben-notes", "ben@example.com", map[string]*string{"notes.md": str(page("Notes", ""))})
	r.newDraft("legacy", "", map[string]*string{"old.md": str(page("Old", ""))})

	for _, id := range []string{"ben-notes", "legacy"} {
		_, err := s.draftDiscard(ctx, []byte(`{"draft":"`+id+`"}`))
		var ce *plugin.CodedError
		if !errors.As(err, &ce) || ce.Code != plugin.CodeNotAllowed {
			t.Errorf("discard %s: err = %v, want NOT_ALLOWED", id, err)
		}
		if r.drafts[id] == nil {
			t.Errorf("a refused discard removed %s", id)
		}
	}
	// The creator matches case-insensitively.
	upper := plugin.WithIdentity(context.Background(), plugin.Identity{Email: "Ana@Example.com"})
	if _, err := s.draftDiscard(upper, []byte(`{"draft":"`+mine+`"}`)); err != nil {
		t.Fatalf("own discard: %v", err)
	}
	if r.drafts[mine] != nil {
		t.Error("own discard did not remove the draft")
	}
	for _, id := range []string{"ben-notes", "legacy"} {
		if _, err := s.draftDiscardAny(ctx, []byte(`{"draft":"`+id+`"}`)); err != nil || r.drafts[id] != nil {
			t.Errorf("discard_any %s: %v", id, err)
		}
	}
	// No identity is never the creator.
	r.newDraft("ana-2", "ana@example.com", nil)
	if _, err := s.draftDiscard(context.Background(), []byte(`{"draft":"ana-2"}`)); err == nil {
		t.Error("an anonymous discard succeeded")
	}
}

// TestCanPublish proves the probe's answer.
func TestCanPublish(t *testing.T) {
	out := callHandler(t, (&server{}).canPublish, map[string]any{})
	if string(out) != `{"publisher":true}` {
		t.Fatalf("out = %s", out)
	}
}
