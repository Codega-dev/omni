package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"example.com/omni-plugin-git/gitrepo"
)

// An operator sees where a repository stands, and gets it to follow origin: at once,
// and after its history was rewritten there.
func TestStatusAndPull(t *testing.T) {
	origin := filepath.Join(t.TempDir(), "origin")
	seedGit(t, "", "init", "-q", "-b", "main", origin)
	commit := func(message string, more ...string) {
		t.Helper()
		seedGit(t, origin, append([]string{"commit", "-q", "--allow-empty", "-m", message}, more...)...)
	}
	commit("one")
	repo, err := gitrepo.Open(gitrepo.Config{URL: origin, Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	told := 0
	mayInvoke := func(_ context.Context, handler, group string) (bool, error) {
		return handler == "git.status" && group == "mine", nil
	}
	rs := newRepositories(Config{RepoURL: "https://robot:hunter2@git.example/a.git", GroupID: "mine",
		Repositories: []Repository{{Name: "b", URL: "u", GroupID: "mine"}, {Name: "c", URL: "u", GroupID: "theirs"}}}, mayInvoke)
	s := &server{repo: repo, changed: func(context.Context) { told++ }}
	rs.byName[""].srv = s

	type answer struct {
		Repositories []struct {
			Repo, URL, Subject, Author, Branch, Error string
			Ahead, Behind, Drafts                     int
			PulledAt                                  string `json:"pulled_at"`
		}
	}
	status := func() (a answer) {
		t.Helper()
		raw, err := rs.status(humanCtx("anywhere"), nil)
		if err != nil || json.Unmarshal(raw, &a) != nil || len(a.Repositories) != 2 {
			t.Fatalf("status = %s, %v", raw, err)
		}
		return a
	}
	a := status()
	if first := a.Repositories[0]; first.Subject != "one" || first.Author != "seed" || first.Branch != "main" || first.PulledAt != "" || first.Error != "" ||
		first.URL != gitrepo.RedactURL("https://robot:hunter2@git.example/a.git") {
		t.Errorf("the first = %+v", first)
	}
	if late := a.Repositories[1]; late.Repo != "b" || late.Error == "" {
		t.Errorf("one that is not open = %+v", late)
	}

	rows := func() (out struct {
		Listed bool
		Rows   []struct {
			Label, Detail string
			Record        map[string]any
		}
	}) {
		t.Helper()
		raw, err := rs.status(humanCtx("anywhere"), []byte(`{"rows":true,"zone":"Europe/Paris"}`))
		if err != nil || json.Unmarshal(raw, &out) != nil || !out.Listed || len(out.Rows) != 2 {
			t.Fatalf("rows = %s, %v", raw, err)
		}
		return out
	}
	shown := rows().Rows
	if r := shown[0]; r.Label != "a" || r.Record["state"] != "Up to date" || r.Record["resettable"] != false || r.Record["after"] != false ||
		!strings.Contains(r.Detail, "“one” by seed") || strings.Contains(r.Detail, "hunter2") {
		t.Errorf("the first row = %+v", r)
	}
	if r := shown[1]; r.Label != "b" || r.Record["state"] != "Failed" || r.Record["more"] == "" || r.Record["after"] != true {
		t.Errorf("the row of one that is not open = %+v", r)
	}

	commit("two")
	if _, err := repo.CreateWorktree("", "a-draft"); err != nil {
		t.Fatal(err)
	}
	pull := func(body string) error {
		_, err := s.pull(context.Background(), []byte(body))
		return err
	}
	if err := pull(`{}`); err != nil || told != 1 {
		t.Fatalf("pull: %v, told %d", err, told)
	}
	if first := status().Repositories[0]; first.Subject != "two" || first.Drafts != 1 || first.PulledAt == "" || first.Behind != 0 {
		t.Errorf("after the pull = %+v", first)
	}

	commit("two, again", "--amend")
	if err := pull(`{}`); err == nil {
		t.Fatal("a pull follows a history that was rewritten")
	}
	if first := status().Repositories[0]; first.Error == "" || first.Subject != "two" || first.Ahead != 1 || first.Behind != 1 {
		t.Errorf("after the pull that failed = %+v", first)
	}
	if r := rows().Rows[0]; r.Record["state"] != "Failed" || r.Record["resettable"] != true || !strings.Contains(r.Record["ask"].(string), "there are 1 of them") {
		t.Errorf("its row = %+v", r)
	}
	if err := pull(`{"reset":true}`); err != nil || told != 2 {
		t.Fatalf("reset: %v, told %d", err, told)
	}
	if first := status().Repositories[0]; first.Error != "" || first.Subject != "two, again" || first.Ahead != 0 || first.Drafts != 1 {
		t.Errorf("after the reset = %+v", first)
	}
}
