package gitrepo

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// gitAt runs git in dir with a clean environment and a clock that stands at at.
func gitAt(t *testing.T, dir string, at time.Time, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "maintenance.auto=false", "-c", "user.name=seed", "-c", "user.email=seed@example.com"}, args...)...)
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "GIT_") {
			cmd.Env = append(cmd.Env, e)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_COMMITTER_DATE="+at.Format(time.RFC3339))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// commitAt commits content as path in dir at a time.
func commitAt(t *testing.T, dir, path, content string, at time.Time) {
	t.Helper()
	full := filepath.Join(dir, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	gitAt(t, dir, at, "add", "-A")
	gitAt(t, dir, at, "commit", "-q", "-m", "Change "+path)
}

// seedClone is a checkout of a new origin, to commit in and push from.
func seedClone(t *testing.T) (origin, dir string) {
	t.Helper()
	origin, dir = setupOrigin(t), filepath.Join(t.TempDir(), "work")
	gitOut(t, filepath.Dir(dir), "clone", "-q", origin, dir)
	return origin, dir
}

func TestTimes(t *testing.T) {
	origin, work := seedClone(t)
	day := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	commitAt(t, work, "en/tides.md", "one\n", day)
	commitAt(t, work, "de/gezeiten über.md", "eins\n", day.Add(time.Hour))
	commitAt(t, work, "en/tides.md", "two\n", day.Add(2*time.Hour))
	// A side branch, merged later than anything on main.
	gitOut(t, work, "checkout", "-q", "-b", "side", "HEAD~1")
	commitAt(t, work, "fr/marees.md", "un\n", day.Add(3*time.Hour))
	gitOut(t, work, "checkout", "-q", "main")
	gitAt(t, work, day.Add(9*time.Hour), "merge", "-q", "--no-ff", "-m", "Merge", "side")
	gitOut(t, work, "push", "-q", "origin", "main")

	r, err := Open(Config{URL: origin, Dir: filepath.Join(t.TempDir(), "clone")})
	if err != nil {
		t.Fatal(err)
	}
	res, err := r.Times("")
	if err != nil {
		t.Fatal(err)
	}
	if head := gitOut(t, work, "rev-parse", "main"); res.Head != head {
		t.Errorf("head %q, want %q", res.Head, head)
	}
	for path, want := range map[string]time.Duration{"en/tides.md": 2 * time.Hour, "de/gezeiten über.md": time.Hour, "fr/marees.md": 3 * time.Hour} {
		at, err := time.Parse(time.RFC3339, res.Files[path])
		if err != nil || !at.Equal(day.Add(want)) {
			t.Errorf("%s changed at %q, want %v", path, res.Files[path], day.Add(want))
		}
		// The same answer as for one file.
		log, err := r.Log("", path, 1)
		if err != nil || len(log) != 1 || log[0].Date != res.Files[path] {
			t.Errorf("%s: Log says %+v, %v, Times %q", path, log, err, res.Files[path])
		}
	}
	if _, err := r.Times("no-such-draft"); err == nil {
		t.Error("an unknown worktree was answered")
	}
}

func TestLog_NamesTheVersionOfEachCommit(t *testing.T) {
	origin, work := seedClone(t)
	day := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	commitAt(t, work, "en/tides.md", "one\n", day)
	first := gitOut(t, work, "rev-parse", "HEAD:en/tides.md")
	commitAt(t, work, "en/tides.md", "two\n", day)
	second := gitOut(t, work, "rev-parse", "HEAD:en/tides.md")
	gitOut(t, work, "rm", "-q", "en/tides.md")
	gitAt(t, work, day, "commit", "-q", "-m", "Remove it")
	gitOut(t, work, "push", "-q", "origin", "main")
	r, err := Open(Config{URL: origin, Dir: filepath.Join(t.TempDir(), "clone")})
	if err != nil {
		t.Fatal(err)
	}
	log, err := r.Log("", "en/tides.md", 0)
	if err != nil || len(log) != 3 {
		t.Fatalf("%+v, %v", log, err)
	}
	if log[0].Version != "" || log[1].Version != second || log[2].Version != first {
		t.Errorf("versions %q %q %q, want none, %s, %s", log[0].Version, log[1].Version, log[2].Version, second, first)
	}
	if got, err := r.ReadMany([]string{log[2].Version}); err != nil || string(got.Files[first]) != "one\n" {
		t.Errorf("the first version reads %+v, %v", got, err)
	}
}

// A merge that settles a conflict is in the file's log, and its version is the one it
// settled on.
func TestLog_VersionOfAMerge(t *testing.T) {
	origin, work := seedClone(t)
	day := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	commitAt(t, work, "en/tides.md", "one\n", day)
	gitOut(t, work, "checkout", "-q", "-b", "side")
	commitAt(t, work, "en/tides.md", "side\n", day)
	gitOut(t, work, "checkout", "-q", "main")
	commitAt(t, work, "en/tides.md", "main\n", day)
	gitAt(t, work, day, "merge", "-q", "--no-commit", "-s", "ours", "side")
	commitAt(t, work, "en/tides.md", "both\n", day)
	gitOut(t, work, "push", "-q", "origin", "main")
	r, err := Open(Config{URL: origin, Dir: filepath.Join(t.TempDir(), "clone")})
	if err != nil {
		t.Fatal(err)
	}
	log, err := r.Log("", "en/tides.md", 1)
	if want := gitOut(t, work, "rev-parse", "HEAD:en/tides.md"); err != nil || len(log) != 1 || log[0].Version != want {
		t.Errorf("%+v, %v, want version %s", log, err, want)
	}
}
