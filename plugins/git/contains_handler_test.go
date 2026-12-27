package main

import (
	"context"
	"strings"
	"testing"

	"example.com/omni/plugin"
)

// raw invokes a handler with a literal body and returns the literal answer.
func raw(h func(context.Context, []byte) ([]byte, error), body string) (string, error) {
	out, err := h(context.Background(), []byte(body))
	return string(out), err
}

// newDraft starts a draft and returns its id and commit.
func newDraft(t *testing.T, srv *server, name string) (id, head string) {
	t.Helper()
	w, err := srv.repo.Write("", name+".md", []byte(name), "ana", "ana@example.com", name)
	if err != nil {
		t.Fatal(err)
	}
	return w.Worktree, w.Commit
}

// TestContainsHandler: the wire shape of git.contains.
func TestContainsHandler(t *testing.T) {
	origin, srv, fired := eventFixture(t)
	id, head := newDraft(t, srv, "one")
	trunk := srvTrunk(t, srv)
	none := strings.Repeat("0", 39) + "1"
	ask := func(commit, status, trunk string) {
		t.Helper()
		out, err := raw(srv.contains, `{"commit":"`+commit+`"}`)
		if want := `{"status":"` + status + `","trunk":"` + trunk + `"}`; err != nil || out != want {
			t.Errorf("contains %s = %s, %v; want %s", commit, out, err, want)
		}
	}
	ask(head, "not_contained", trunk)
	ask(none, "unknown", trunk)
	if res, err := callMerge(srv, id); err != nil || res["merged"] != true {
		t.Fatalf("merge = %v, %v", res, err)
	}
	ask(head, "contained", srvTrunk(t, srv))
	if fired.Load() != 1 {
		t.Errorf("git.changed fired %d times, want once, for the merge", fired.Load())
	}
	if originBranch(origin, id) != "" {
		t.Error("the merged draft is still on origin")
	}
	for _, body := range []string{`{}`, `{"commit":"main"}`, `[]`} {
		if out, err := raw(srv.contains, body); err == nil {
			t.Errorf("%s = %s, want an error", body, out)
		}
	}
}

// srvTrunk is the default branch's commit as git.ls reports it.
func srvTrunk(t *testing.T, srv *server) string {
	t.Helper()
	res, err := srv.repo.Ls("", "")
	if err != nil {
		t.Fatal(err)
	}
	return res.Head
}

// TestRolesContainsReadDeleteWrite proves whoever may list files may ask
// git.contains, and that deleting stays out of the reader's role.
func TestRolesContainsReadDeleteWrite(t *testing.T) {
	roles, err := plugin.LoadRoles("roles.txt")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range roles {
		may := map[string]bool{}
		for _, g := range r.Grants {
			may[g.Resource] = g.Action == "invoke"
		}
		all := may["handler:git.*"]
		if !all && may["handler:git.ls"] != may["handler:git.contains"] {
			t.Errorf("%s: git.ls %v, git.contains %v", r.Name, may["handler:git.ls"], may["handler:git.contains"])
		}
		if all == (r.Name == "git_reader") || may["handler:git.worktrees.delete"] {
			t.Errorf("%s = %+v", r.Name, r.Grants)
		}
	}
}
