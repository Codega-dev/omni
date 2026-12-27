package main

import "testing"

// TestDeleteHandler: the wire shape of git.worktrees.delete, with and without
// expect_head. A caller that does not send it sees what it always saw.
func TestDeleteHandler(t *testing.T) {
	origin, srv, _ := eventFixture(t)

	id, first := newDraft(t, srv, "one")
	w, err := srv.repo.Write(id, "one.md", []byte("more"), "ana", "ana@example.com", "More")
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{
		`{"worktree":"` + id + `","expect_head":""}`,
		`{"worktree":"nope","expect_head":"` + first + `"}`,
		`{"worktree":"nope"}`,
	} {
		if out, err := raw(srv.del, body); err == nil {
			t.Errorf("%s = %s, want an error", body, out)
		}
	}
	out, err := raw(srv.del, `{"worktree":"`+id+`","expect_head":"`+first+`"}`)
	if want := `{"status":"moved","head":"` + w.Commit + `"}`; err != nil || out != want {
		t.Errorf("stale head = %s, %v; want %s", out, err, want)
	}
	if originBranch(origin, id) != w.Commit {
		t.Fatal("a refused delete changed origin")
	}
	out, err = raw(srv.del, `{"worktree":"`+id+`","expect_head":"`+w.Commit+`"}`)
	if want := `{"ok":true,"status":"deleted"}`; err != nil || out != want {
		t.Errorf("current head = %s, %v; want %s", out, err, want)
	}

	for _, extra := range []string{``, `,"expect_head":null`} {
		id, _ := newDraft(t, srv, "two")
		out, err := raw(srv.del, `{"worktree":"`+id+`"`+extra+`}`)
		if err != nil || out != `{"ok":true}` || originBranch(origin, id) != "" {
			t.Errorf("no expect_head = %s, %v", out, err)
		}
	}
}
