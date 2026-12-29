package gitrepo

import (
	"path/filepath"
	"strings"
	"testing"
)

// Two repositories in one process keep their own ssh commands, and one that is
// opened again takes the command configured now.
func TestSSHCommandBelongsToItsClone(t *testing.T) {
	origin := setupOrigin(t)
	open := func(dir, command string) *Repo {
		t.Helper()
		r, err := Open(Config{URL: origin, Dir: dir, SSHCommand: command})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	command := func(r *Repo, dir string) string {
		out, _ := run(dir, "config", "--get", "core.sshCommand")
		return strings.TrimSpace(out)
	}
	base := t.TempDir()
	one, two := open(filepath.Join(base, "one"), "ssh -i one"), open(filepath.Join(base, "two"), "ssh -i two")
	wt, err := one.CreateWorktree("", "a-draft")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		r         *Repo
		dir, want string
	}{{one, one.mainDir, "ssh -i one"}, {two, two.mainDir, "ssh -i two"}, {one, one.dirFor(wt.ID), "ssh -i one"}} {
		if got := command(c.r, c.dir); got != c.want {
			t.Errorf("%s has %q, want %q", c.dir, got, c.want)
		}
	}
	for _, want := range []string{"ssh -i three", ""} {
		if got := command(open(filepath.Join(base, "one"), want), one.mainDir); got != want {
			t.Errorf("opened again with %q it has %q", want, got)
		}
	}
}
