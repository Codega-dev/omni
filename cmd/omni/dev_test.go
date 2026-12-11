package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestSplitDevArgs: server flags separate from positionals, and an
// unknown --flag is an error — never silently a plugin name or,
// worse, a project directory to chdir into.
func TestSplitDevArgs(t *testing.T) {
	flags, rest, err := splitDevArgs([]string{"git", "--allow-destructive", "../codega"})
	if err != nil {
		t.Fatalf("split: %v", err)
	}
	if !reflect.DeepEqual(flags.serverArgs, []string{"--allow-destructive"}) {
		t.Errorf("serverArgs = %v", flags.serverArgs)
	}
	if flags.tmux {
		t.Errorf("tmux unexpectedly selected: %+v", flags)
	}
	if !reflect.DeepEqual(rest, []string{"git", "../codega"}) {
		t.Errorf("rest = %v", rest)
	}

	flags, rest, err = splitDevArgs(nil)
	if err != nil || len(flags.serverArgs) != 0 || len(rest) != 0 || flags.tmux {
		t.Errorf("empty = (%v, %v, %v), want all empty", flags, rest, err)
	}

	if _, _, err := splitDevArgs([]string{"--all", "--frobnicate"}); err == nil {
		t.Error("unknown flag should fail instead of becoming a directory")
	}
}

// TestProjectEntry_AliasWinsOverBasename: `name | dir` labels the
// stack for the logs; bare entries keep the directory basename.
func TestProjectEntry_AliasWinsOverBasename(t *testing.T) {
	e := projectEntryFrom(`garnish | C:\Users\ricoc\Documents\src\omni`)
	if e.name != "garnish" {
		t.Errorf("entry name = %q, want garnish", e.name)
	}
	if e.name == "" || e.dir == "" {
		t.Errorf("entry = %+v, want name and dir", e)
	}
	bare := projectEntryFrom(`C:\Users\ricoc\Documents\src\codega`)
	wantBare := `C:\Users\ricoc\Documents\src\codega`
	if isWSL() {
		wantBare = "/mnt/c/Users/ricoc/Documents/src/codega"
	}
	if bare.name != "codega" || bare.dir != wantBare {
		t.Errorf("bare entry = %+v, want name codega dir %q", bare, wantBare)
	}
	for _, raw := range []string{"garnish |", "| C:\\x", "  "} {
		name, dir := parseProjectEntry(raw)
		if name != "" {
			t.Errorf("parseProjectEntry(%q) = (%q, %q), want no alias", raw, name, dir)
		}
	}
}

// TestSupervisedPrefix: bare plugin name alone, project-qualified under
// `dev --all` where names repeat across servers.
func TestSupervisedPrefix(t *testing.T) {
	if got := supervisedPrefix("", "wiki"); got != "[wiki] " {
		t.Errorf("prefix = %q", got)
	}
	if got := supervisedPrefix("codega", "wiki"); got != "[codega/wiki] " {
		t.Errorf("prefix = %q", got)
	}
}

// TestProjectDatabaseSource: the project's ini overlay names its
// database; a leftover .env DATABASE_URL is called out as ignored, and
// no password ever reaches the log line.
func TestProjectDatabaseSource(t *testing.T) {
	dir := t.TempDir()
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "configs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env"),
		[]byte("DATABASE_URL=postgres://u:pw@dbhost:5432/omni_stale?sslmode=disable\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	src := projectDatabaseSource(dir, repo)
	if !strings.Contains(src, "projects share one DB") || !strings.Contains(src, "ignored") {
		t.Errorf("no overlay: source = %q, want the shared-DB warning and the ignored .env", src)
	}
	if err := os.WriteFile(projectIniPath(dir),
		[]byte("DATABASE_URL = postgres://u:pw@dbhost:5432/omni_codega?sslmode=disable\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	src = projectDatabaseSource(dir, repo)
	if !strings.Contains(src, "omni_codega") || strings.Contains(src, "omni_stale") {
		t.Errorf("overlay: source = %q, want the overlay's db", src)
	}
	if strings.Contains(src, "pw@") {
		t.Errorf("secret leaked into source line: %q", src)
	}
}

// TestDevServerArgs_FlagsRoundTrip: what the launcher decides per child
// rides the command line and parses back whole — the child's config never
// depends on its environment.
func TestDevServerArgs_FlagsRoundTrip(t *testing.T) {
	flags := devFlags{serverArgs: []string{"--allow-destructive"}}
	args := devServerArgs(flags, projectEntry{name: "my proj", dir: "/tmp/p"}, "8081", "/tmp/repo/schema", "/tmp/repo")
	if args[0] != "--allow-destructive" {
		t.Errorf("args = %v, want server flags first", args)
	}
	got := parseDevLaunch(args)
	want := devLaunch{Port: "8081", SchemaDir: "/tmp/repo/schema", RepoDir: "/tmp/repo", Project: "my proj", Supervise: true}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("parsed = %+v\nwant %+v", got, want)
	}
	if l := parseDevLaunch([]string{"--allow-destructive"}); !reflect.DeepEqual(l, devLaunch{}) {
		t.Errorf("production args parsed to %+v, want the zero devLaunch", l)
	}
	plugins := parseDevLaunch(devLaunch{Supervise: true, Plugins: []string{"git", "wiki"}}.args())
	if !reflect.DeepEqual(plugins.Plugins, []string{"git", "wiki"}) {
		t.Errorf("plugins = %v", plugins.Plugins)
	}
}

func TestDbNameFromURL(t *testing.T) {
	if got := dbNameFromURL("postgres://u:pw@dbhost:5432/omni_codega?sslmode=disable"); got != "dbhost:5432/omni_codega" {
		t.Errorf("db = %q", got)
	}
	if got := dbNameFromURL("postgres:///omni?host=/var/run/postgresql"); got == "unknown" {
		t.Errorf("socket URL should still name the db, got %q", got)
	}
	for _, bad := range []string{"", "://missing", "not a url %%"} {
		if got := dbNameFromURL(bad); got != "unknown" {
			t.Errorf("dbNameFromURL(%q) = %q, want unknown", bad, got)
		}
	}
}

// TestWatchFD_EOFEndsWatch: closing the write end ends the watch — the
// launcher-death signal the watchdog acts on.
func TestWatchFD_EOFEndsWatch(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	done := make(chan error, 1)
	go func() { done <- watchFD(r) }()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil {
		t.Error("watchFD returned nil on closed pipe, want EOF")
	}
}

// TestSplitDevArgs_Tmux: --tmux selects tabbed mode with a default
// session; --tmux-session names it; junk sessions are refused.
func TestSplitDevArgs_Tmux(t *testing.T) {
	// Note: --all itself never reaches the splitter (runDev consumes
	// it first); dirs arrive here as positionals.
	flags, rest, err := splitDevArgs([]string{"--tmux", "../codega"})
	if err != nil {
		t.Fatalf("split: %v", err)
	}
	if !flags.tmux || flags.tmuxSess != defaultTmuxSession {
		t.Errorf("flags = %+v", flags)
	}
	if !reflect.DeepEqual(rest, []string{"../codega"}) {
		t.Errorf("rest = %v", rest)
	}
	flags, _, err = splitDevArgs([]string{"--tmux-session=work"})
	if err != nil || !flags.tmux || flags.tmuxSess != "work" {
		t.Errorf("session form = (%+v, %v)", flags, err)
	}
	if _, _, err := splitDevArgs([]string{"--tmux-session", "a.b"}); err == nil {
		t.Error("dotted session name should fail (tmux addresses windows with periods)")
	}
}

// TestTmuxServerCmd_ArgvShape: the binary, then its flags — separate
// elements, no shell and no env assignments, names with spaces intact.
func TestTmuxServerCmd_ArgvShape(t *testing.T) {
	got := tmuxServerCmd("/tmp/omni", []string{"--allow-destructive", "--dev-project=my proj"})
	want := []string{"/tmp/omni", "--allow-destructive", "--dev-project=my proj"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("argv = %v\nwant %v", got, want)
	}
}

// TestNormalizeProjectDir: native paths pass through; foreign forms
// translate. The WSL direction is covered through the pure splitters
// (isWSL is false on the test host); the Windows direction runs live.
func TestNormalizeProjectDir(t *testing.T) {
	if got := normalizeProjectDir("/home/rick/src/omni"); got != "/home/rick/src/omni" {
		t.Errorf("native passthrough = %q", got)
	}
	wantWin := `C:\Users\ricoc\Documents\src\codega`
	if isWSL() {
		wantWin = "/mnt/c/Users/ricoc/Documents/src/codega"
	}
	if got := normalizeProjectDir(`C:\Users\ricoc\Documents\src\codega`); got != wantWin {
		t.Errorf("windows path = %q, want %q", got, wantWin)
	}
	wantMnt := "C:\\" + filepath.FromSlash("Users/ricoc/Documents/src/codega")
	if win, ok := splitMntPath("/mnt/c/Users/ricoc/Documents/src/codega"); !ok || win != wantMnt {
		t.Errorf("mnt split = (%q, %v)", win, ok)
	}
	if drive, rest, ok := splitWindowsPath(`C:\Users\ricoc\Documents\src\codega`); !ok ||
		drive != "C" || rest != `Users\ricoc\Documents\src\codega` {
		t.Errorf("windows split = (%q, %q, %v)", drive, rest, ok)
	}
	for _, bad := range []string{"", "C:", "C:x", "relative/dir", "/mnt/c", "/mnt/1/x"} {
		if _, _, ok := splitWindowsPath(bad); ok {
			t.Errorf("splitWindowsPath(%q) unexpectedly matched", bad)
		}
		if _, ok := splitMntPath(bad); ok {
			t.Errorf("splitMntPath(%q) unexpectedly matched", bad)
		}
	}
}

// TestDevWatchFD_RidesTheCommandLine: the launcher names the inherited
// pipe fd with a flag, and the server reads it back from argv — never
// from the environment.
func TestDevWatchFD_RidesTheCommandLine(t *testing.T) {
	t.Setenv("OMNI_DEV_WATCHFD", "9")
	if got := devWatchFDFrom(append([]string{"--allow-destructive"}, devWatchArgs()...)); got != "3" {
		t.Errorf("fd = %q, want 3", got)
	}
	if got := devWatchFDFrom([]string{"--allow-destructive"}); got != "" {
		t.Errorf("fd without the flag = %q, want empty (a hand-run server has no watchdog)", got)
	}
}
