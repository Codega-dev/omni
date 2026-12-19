package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"example.com/omni-plugin-git/gitrepo"
)

// gitIn runs git in dir with a fixed identity, failing the test on error.
func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=seed", "GIT_AUTHOR_EMAIL=seed@x",
		"GIT_COMMITTER_NAME=seed", "GIT_COMMITTER_EMAIL=seed@x")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// eventFixture builds a bare origin with one commit on main, a repo cloned
// from it, and a server whose changed hook counts calls.
func eventFixture(t *testing.T) (origin string, srv *server, fired *atomic.Int32) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	root := t.TempDir()
	seed := filepath.Join(root, "seed")
	origin = filepath.Join(root, "origin.git")
	if out, err := exec.Command("git", "init", "-b", "main", seed).CombinedOutput(); err != nil {
		t.Skipf("git init unsupported: %v %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, seed, "add", "README.md")
	gitIn(t, seed, "commit", "-m", "init")
	if out, err := exec.Command("git", "init", "--bare", origin).CombinedOutput(); err != nil {
		t.Fatalf("init bare: %v %s", err, out)
	}
	gitIn(t, seed, "remote", "add", "origin", origin)
	gitIn(t, seed, "push", "origin", "main")
	gitIn(t, origin, "symbolic-ref", "HEAD", "refs/heads/main")
	repo, err := gitrepo.Open(gitrepo.Config{URL: "file://" + origin, Dir: filepath.Join(root, "clone")})
	if err != nil {
		t.Fatal(err)
	}
	fired = new(atomic.Int32)
	srv = &server{repo: repo, changed: func(context.Context) { fired.Add(1) }}
	return origin, srv, fired
}

func callMerge(srv *server, wt string) (map[string]any, error) {
	body, _ := json.Marshal(map[string]any{"worktree": wt, "delete_after": true})
	out, err := srv.merge(context.Background(), body)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	_ = json.Unmarshal(out, &m)
	return m, nil
}

// TestMerge_PublishesGitChangedOnlyWhenLanded proves a landed publish fires
// git.changed exactly once (the timed pull would never see it), while a
// conflict and a rejected push fire nothing.
func TestMerge_PublishesGitChangedOnlyWhenLanded(t *testing.T) {
	origin, srv, fired := eventFixture(t)

	// Clean publish: one event.
	w, err := srv.repo.Write("", "new.md", []byte("new\n"), "ann", "ann@x", "Add new")
	if err != nil {
		t.Fatal(err)
	}
	if res, err := callMerge(srv, w.Worktree); err != nil || res["merged"] != true {
		t.Fatalf("clean merge = %v err=%v", res, err)
	}
	if n := fired.Load(); n != 1 {
		t.Fatalf("events after clean publish = %d, want 1", n)
	}
	// The pull that follows sees nothing new: the case the event exists for.
	if changed, err := srv.repo.Pull(); err != nil || changed {
		t.Fatalf("Pull after publish = %v, %v; want no change", changed, err)
	}

	// Conflict: no event.
	a, _ := srv.repo.Write("", "README.md", []byte("A\n"), "ann", "ann@x", "Edit A")
	b, _ := srv.repo.Write("", "README.md", []byte("B\n"), "bob", "bob@x", "Edit B")
	if _, err := callMerge(srv, a.Worktree); err != nil {
		t.Fatal(err)
	}
	fired.Store(0)
	res, err := callMerge(srv, b.Worktree)
	if err != nil || res["conflict"] != true {
		t.Fatalf("conflict merge = %v err=%v", res, err)
	}
	if n := fired.Load(); n != 0 {
		t.Errorf("events after conflict = %d, want 0", n)
	}

	// Rejected push: error, no event.
	c, _ := srv.repo.Write("", "c.md", []byte("c\n"), "cy", "cy@x", "Add c")
	hook := "#!/bin/sh\nwhile read old new ref; do\n  if [ \"$ref\" = refs/heads/main ]; then exit 1; fi\ndone\n"
	if err := os.MkdirAll(filepath.Join(origin, "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(origin, "hooks", "pre-receive"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := callMerge(srv, c.Worktree); err == nil || !strings.Contains(err.Error(), "did not land") {
		t.Fatalf("rejected push err = %v, want did-not-land", err)
	}
	if n := fired.Load(); n != 0 {
		t.Errorf("events after rejected push = %d, want 0", n)
	}
}

func callPublish(srv *server, req map[string]any) (map[string]any, error) {
	body, _ := json.Marshal(req)
	out, err := srv.publish(context.Background(), body)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	_ = json.Unmarshal(out, &m)
	return m, nil
}

func headOf(t *testing.T, dir string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

// TestPublish_EventFiresOnlyWhenLanded proves git.publish fires git.changed
// once for a landed publish and never for moved, trunk_moved, conflict, a
// missing expect_head or a rejected push, and that the old merge handler
// still answers its original shape.
func TestPublish_EventFiresOnlyWhenLanded(t *testing.T) {
	origin, srv, fired := eventFixture(t)
	wtPath := func(wt string) string {
		ws, err := srv.repo.Worktrees()
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range ws {
			if w.ID == wt {
				return w.Path
			}
		}
		return ""
	}
	draftHead := func(wt string) string { return headOf(t, wtPath(wt)) }

	// Missing expect_head is an error and fires nothing.
	a, _ := srv.repo.Write("", "a.md", []byte("a\n"), "ann", "ann@x", "Add a")
	if _, err := callPublish(srv, map[string]any{"worktree": a.Worktree}); err == nil {
		t.Fatal("publish without expect_head succeeded")
	}
	// moved: no event.
	if res, err := callPublish(srv, map[string]any{"worktree": a.Worktree, "expect_head": "0000000000000000000000000000000000000000"}); err != nil || res["status"] != "moved" {
		t.Fatalf("moved = %v err=%v", res, err)
	}
	// trunk_moved: no event.
	if res, err := callPublish(srv, map[string]any{"worktree": a.Worktree, "expect_head": draftHead(a.Worktree), "expect_trunk": "0000000000000000000000000000000000000000"}); err != nil || res["status"] != "trunk_moved" {
		t.Fatalf("trunk_moved = %v err=%v", res, err)
	}
	if n := fired.Load(); n != 0 {
		t.Fatalf("events after refusals = %d, want 0", n)
	}
	// Landed: one event, draft deleted by default.
	res, err := callPublish(srv, map[string]any{"worktree": a.Worktree, "expect_head": draftHead(a.Worktree), "message": "Publish: Add a"})
	if err != nil || res["status"] != "published" {
		t.Fatalf("publish = %v err=%v", res, err)
	}
	if n := fired.Load(); n != 1 {
		t.Fatalf("events after publish = %d, want 1", n)
	}
	if wtPath(a.Worktree) != "" {
		t.Error("draft kept after publish")
	}

	// Conflict: no event.
	x, _ := srv.repo.Write("", "README.md", []byte("X\n"), "ann", "ann@x", "Edit X")
	y, _ := srv.repo.Write("", "README.md", []byte("Y\n"), "bob", "bob@x", "Edit Y")
	if _, err := callMerge(srv, x.Worktree); err != nil {
		t.Fatal(err)
	}
	fired.Store(0)
	res, err = callPublish(srv, map[string]any{"worktree": y.Worktree, "expect_head": draftHead(y.Worktree)})
	if err != nil || res["status"] != "conflict" {
		t.Fatalf("conflict = %v err=%v", res, err)
	}
	if n := fired.Load(); n != 0 {
		t.Errorf("events after conflict = %d, want 0", n)
	}

	// Rejected push: error, no event.
	c, _ := srv.repo.Write("", "c.md", []byte("c\n"), "cy", "cy@x", "Add c")
	hook := "#!/bin/sh\nwhile read old new ref; do\n  if [ \"$ref\" = refs/heads/main ]; then exit 1; fi\ndone\n"
	if err := os.MkdirAll(filepath.Join(origin, "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(origin, "hooks", "pre-receive"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := callPublish(srv, map[string]any{"worktree": c.Worktree, "expect_head": draftHead(c.Worktree)}); err == nil || !strings.Contains(err.Error(), "did not land") {
		t.Fatalf("rejected push err = %v", err)
	}
	if n := fired.Load(); n != 0 {
		t.Errorf("events after rejected push = %d, want 0", n)
	}
}
