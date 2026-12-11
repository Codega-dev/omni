package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// mkPluginDir builds one fake checkout plugin directory under
// repo/plugins/name: a go.mod and/or a plugin.json marker.
func mkPluginDir(t *testing.T, repo, name string, goMod, manifest bool) {
	t.Helper()
	dir := filepath.Join(repo, "plugins", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if goMod {
		if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if manifest {
		if err := os.WriteFile(filepath.Join(dir, "plugin.json"), []byte(`{"name": "`+name+`"}`), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestDesiredChildren pins the supervisor's desired set: pending+enabled
// is wanted (started, registers dark), disabled is not, rejected is not
// even when explicit, and an explicit name with no row is wanted. A
// discovered checkout row is wanted when its directory is buildable;
// an install-facts row whose directory is absent is a standing
// manual-start, never a build failure.
func TestDesiredChildren(t *testing.T) {
	t.Parallel()
	rows := []pluginRow{
		{Name: "approved", Enabled: true, Approved: "approved"},
		{Name: "pending", Enabled: true, Approved: "pending"},
		{Name: "disabled", Enabled: false, Approved: "approved"},
		{Name: "rejected", Enabled: true, Approved: "rejected"},
		// A discovered checkout row: no install facts, but buildable.
		{Name: "discovered", Enabled: true, Approved: "approved"},
		// An install-facts row whose directory is absent from the checkout.
		{Name: "absent", Package: "omni-absent-plugin", Unit: "omni-absent-plugin.service", Enabled: true, Approved: "approved"},
	}
	explicit := map[string]bool{"rejected": true, "brandnew": true}
	verdicts := map[string]string{}
	for _, r := range rows {
		verdicts[r.Name] = r.Approved
	}
	runnable := func(name string) bool { return name != "absent" }

	want, states := desiredChildren(rows, explicit, verdicts, runnable)

	for _, name := range []string{"approved", "pending", "brandnew", "discovered"} {
		if !want[name] {
			t.Errorf("want[%q] = false, want true", name)
		}
	}
	for _, name := range []string{"disabled", "rejected", "absent"} {
		if want[name] {
			t.Errorf("want[%q] = true, want false", name)
		}
	}
	if states["pending"] != "supervised (awaiting approval)" {
		t.Errorf(`states["pending"] = %q, want "supervised (awaiting approval)"`, states["pending"])
	}
	if states["disabled"] != "off" {
		t.Errorf(`states["disabled"] = %q, want "off"`, states["disabled"])
	}
	if states["rejected"] != "rejected — not started" {
		t.Errorf(`states["rejected"] = %q, want "rejected — not started"`, states["rejected"])
	}
	if states["discovered"] != "supervised" {
		t.Errorf(`states["discovered"] = %q, want "supervised"`, states["discovered"])
	}
	if got := states["absent"]; !strings.Contains(got, "manual: no dev command") {
		t.Errorf(`states["absent"] = %q, want the standing manual-start`, got)
	}
	if _, ok := states["brandnew"]; ok {
		t.Errorf(`states["brandnew"] = %q, want no static state (start labels it)`, states["brandnew"])
	}
}

// TestDiscoverCheckoutPlugins_UpsertsBuildableDirs: the dev drop-in
// creates one row per checkout directory holding a go.mod or a
// plugin.json, and no row for anything else.
func TestDiscoverCheckoutPlugins_UpsertsBuildableDirs(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	mkPluginDir(t, repo, "goonly", true, false)
	mkPluginDir(t, repo, "cargoish", false, true)
	mkPluginDir(t, repo, "empty", false, false)

	db := &execRecorder{}
	if err := discoverCheckoutPlugins(context.Background(), db, repo, "packaged", quietLogger()); err != nil {
		t.Fatalf("discoverCheckoutPlugins: %v", err)
	}
	// Two upserts plus one trust promotion each (packaged approves).
	if len(db.stmts) != 4 {
		t.Fatalf("wrote %d statements, want 4 (upsert + trust per discovered plugin)", len(db.stmts))
	}
	var names []string
	for i := 0; i < len(db.stmts); i += 2 {
		upsert, trust := db.stmts[i], db.stmts[i+1]
		if !strings.Contains(upsert, "INSERT INTO plugins") {
			t.Errorf("statement %d is not a merged-row upsert: %s", i, upsert)
		}
		// Enabled and approved are the operator's (beyond install-time
		// trust): discovery must never overwrite them, and the upsert
		// must not touch desired_version either.
		if strings.Contains(upsert, "enabled") || strings.Contains(upsert, "approved") ||
			strings.Contains(upsert, "desired_version") || strings.Contains(upsert, "UPDATE") {
			t.Errorf("statement %d overwrites an operator field: %s", i, upsert)
		}
		if trust != trustPromoteStmt {
			t.Errorf("trust statement = %q, want %q", trust, trustPromoteStmt)
		}
		names = append(names, db.args[i][0].(string))
		if args := db.args[i+1]; len(args) != 1 || args[0] != db.args[i][0] {
			t.Errorf("trust args = %v, want [%s]", args, db.args[i][0])
		}
	}
	if len(names) != 2 || names[0] != "cargoish" || names[1] != "goonly" {
		t.Errorf("discovered %v, want [cargoish goonly] in directory order (empty gets no row)", names)
	}
}

// TestDiscoverCheckoutPlugins_ManualApprovesNothing: under the manual
// policy the rows land pending — the upserts with no trust statement.
func TestDiscoverCheckoutPlugins_ManualApprovesNothing(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	mkPluginDir(t, repo, "goonly", true, false)

	db := &execRecorder{}
	if err := discoverCheckoutPlugins(context.Background(), db, repo, "manual", quietLogger()); err != nil {
		t.Fatalf("discoverCheckoutPlugins: %v", err)
	}
	if len(db.stmts) != 1 {
		t.Fatalf("wrote %d statements, want 1 (no trust promotion under manual)", len(db.stmts))
	}
	if !strings.Contains(db.stmts[0], "ON CONFLICT (name) DO NOTHING") {
		t.Errorf("upsert = %q, want DO NOTHING (existing rows keep every operator field)", db.stmts[0])
	}
}

// TestDiscoverCheckoutPlugins_MissingDir: a repo without a plugins
// directory discovers nothing and errors nothing.
func TestDiscoverCheckoutPlugins_MissingDir(t *testing.T) {
	t.Parallel()
	db := &execRecorder{}
	if err := discoverCheckoutPlugins(context.Background(), db, t.TempDir(), "packaged", quietLogger()); err != nil {
		t.Fatalf("missing plugins dir returned %v, want nil", err)
	}
	if len(db.stmts) != 0 {
		t.Errorf("wrote %d statements for a missing dir, want 0", len(db.stmts))
	}
}

// TestNewestMTime: a touched watched file advances the stamp; a file
// under a skipped directory does not — unless the watch set names it
// explicitly.
func TestNewestMTime(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	vendored := filepath.Join(dir, "vendor", "v.go")
	if err := os.MkdirAll(filepath.Dir(vendored), 0o755); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	for _, f := range []string{src, vendored} {
		if err := os.WriteFile(f, []byte("package main\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(f, old, old); err != nil {
			t.Fatal(err)
		}
	}
	watch := []string{"**/*.go"}
	if got := newestMTime(dir, watch); !got.Equal(old) {
		t.Fatalf("newestMTime = %v, want %v", got, old)
	}
	// A touched watched file advances the stamp.
	touched := old.Add(time.Hour)
	if err := os.Chtimes(src, touched, touched); err != nil {
		t.Fatal(err)
	}
	if got := newestMTime(dir, watch); !got.Equal(touched) {
		t.Fatalf("newestMTime after touch = %v, want %v", got, touched)
	}
	// A newer file under vendor/ does not — the whole point of the
	// skip list is that vendored edits never rebuild.
	later := touched.Add(time.Hour)
	if err := os.Chtimes(vendored, later, later); err != nil {
		t.Fatal(err)
	}
	if got := newestMTime(dir, watch); !got.Equal(touched) {
		t.Fatalf("newestMTime with newer vendor file = %v, want %v (vendor skipped)", got, touched)
	}
	// Unless the watch set names vendor explicitly.
	if got := newestMTime(dir, []string{"vendor"}); !got.Equal(later) {
		t.Fatalf("newestMTime explicit vendor = %v, want %v", got, later)
	}
}

// TestWatchChild_CancelsOnEdit: touching a watched file cancels the
// running child, which is what rebuilds and restarts it on the next
// pass. The test uses the production entry point with a millisecond
// cadence; its 1s deadlines are below the production 2s poll plus 500 ms
// debounce, so falling back to the constants fails it.
// Sequential: has 1s timing deadlines and a background watchChild goroutine.
func TestWatchChild_CancelsOnEdit(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "main.go")
	if err := os.WriteFile(f, []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(f, old, old); err != nil {
		t.Fatal(err)
	}
	baseline := newestMTime(dir, nil)

	s := &pluginSupervisor{
		log:       quietLogger(),
		children:  map[string]*supervisedChild{},
		states:    map[string]string{},
		nextBuild: map[string]time.Time{},

		watchPoll:   10 * time.Millisecond,
		watchSettle: 10 * time.Millisecond,
	}
	cctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.children["demo"] = &supervisedChild{cancel: cancel, ctx: cctx}
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		s.watchChild(cctx, "demo", dir, nil, baseline)
	}()

	touched := time.Now()
	if err := os.Chtimes(f, touched, touched); err != nil {
		t.Fatal(err)
	}
	select {
	case <-cctx.Done():
	case <-time.After(time.Second):
		t.Fatal("watcher did not cancel the child within 1s of a watched file changing")
	}
	select {
	case <-exited:
	case <-time.After(time.Second):
		t.Fatal("watcher did not exit after cancelling the child")
	}
}

// TestWatchCadence_DefaultsToProduction: a supervisor with no cadence
// set watches at the production 2s / 500 ms; set fields win.
func TestWatchCadence_DefaultsToProduction(t *testing.T) {
	t.Parallel()
	var zero pluginSupervisor
	if got := zero.pollEvery(); got != 2*time.Second {
		t.Errorf("zero pollEvery() = %v, want 2s", got)
	}
	if got := zero.settleFor(); got != 500*time.Millisecond {
		t.Errorf("zero settleFor() = %v, want 500ms", got)
	}
	set := &pluginSupervisor{watchPoll: 3 * time.Millisecond, watchSettle: 4 * time.Millisecond}
	if got := set.pollEvery(); got != 3*time.Millisecond {
		t.Errorf("set pollEvery() = %v, want 3ms", got)
	}
	if got := set.settleFor(); got != 4*time.Millisecond {
		t.Errorf("set settleFor() = %v, want 4ms", got)
	}
}

// TestPluginCommand_ReceivesRepoDirFlag: the supervisor hands a plugin
// child its checkout as --repo-dir on the command line; a real child
// sees it as its first argument.
// Sequential: mutates package-global launch.
func TestPluginCommand_ReceivesRepoDirFlag(t *testing.T) {
	old := launch
	t.Cleanup(func() { launch = old })
	launch = devLaunch{RepoDir: "/tmp/the repo"}

	cmd := pluginCommand(context.Background(), "plugin-bin", "http://x/query")
	if got, want := cmd.Args[1:], []string{"--repo-dir=/tmp/the repo", "--endpoint=http://x/query"}; strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("plugin args = %v, want %v", got, want)
	}

	launch = devLaunch{}
	if got := pluginCommand(context.Background(), "plugin-bin", "http://x/query").Args[1:]; len(got) != 1 || got[0] != "--endpoint=http://x/query" {
		t.Errorf("args without a repo dir = %v, want only the endpoint", got)
	}
	// A project (dev --all) rides argv too, between the repo dir and the
	// endpoint; absent project means no flag at all.
	launch = devLaunch{RepoDir: "/tmp/the repo", Project: "codega"}
	if got, want := pluginCommand(context.Background(), "plugin-bin", "http://x/query").Args[1:], []string{"--repo-dir=/tmp/the repo", "--project=codega", "--endpoint=http://x/query"}; strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("plugin args with a project = %v, want %v", got, want)
	}
	launch = devLaunch{}
	// The endpoint rides argv, not the environment: under dev --all each
	// project's plugins must reach that project's server.
	for _, kv := range cmd.Env {
		if strings.HasPrefix(kv, "OMNI_ENDPOINT=") || strings.HasPrefix(kv, "OMNI_API_KEY=") {
			t.Errorf("child environment carries %q; plugins read no environment", kv)
		}
	}

	if runtime.GOOS == "windows" {
		t.Skip("child-exec half needs a POSIX shell")
	}
	launch = devLaunch{RepoDir: "/tmp/the repo"}
	dir := t.TempDir()
	out := filepath.Join(dir, "argv")
	script := filepath.Join(dir, "plugin.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf '%s' \"$1\" > \"$OUT\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	child := pluginCommand(context.Background(), script, "http://x/query")
	child.Env = append(child.Env, "OUT="+out)
	if err := child.Run(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "--repo-dir=/tmp/the repo" {
		t.Errorf("child saw %q, want the --repo-dir flag", raw)
	}
}

// TestDiscoverSiblingPlugins: an official plugin's own checkout beside
// omni's (mci in ../mci) is discovered like a plugins/ directory — the
// same registration-shaped upsert and the same trust statement, which
// approves and marks it packaged under the packaged policy. A missing
// checkout or one with no go.mod/plugin.json gets no row; manual stays
// manual (no trust statement).
func TestDiscoverSiblingPlugins(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	repo := filepath.Join(root, "omni")
	mci := filepath.Join(root, "mci")
	notPlugin := filepath.Join(root, "notes")
	for _, d := range []string{repo, mci, notPlugin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(mci, "go.mod"), []byte("module example.com/mci\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	siblings := []string{"../mci", "../absent", "../notes", " "}

	db := &execRecorder{}
	discoverSiblingPlugins(context.Background(), db, repo, siblings, "packaged", quietLogger())
	if len(db.stmts) != 2 {
		t.Fatalf("wrote %d statements, want 2 (upsert + trust for mci only): %q", len(db.stmts), db.stmts)
	}
	if !strings.Contains(db.stmts[0], "INSERT INTO plugins (name, connected)") || !strings.Contains(db.stmts[0], "ON CONFLICT (name) DO NOTHING") {
		t.Errorf("upsert = %q, want the checkout discovery upsert", db.stmts[0])
	}
	if db.stmts[1] != trustPromoteStmt {
		t.Errorf("trust statement = %q, want %q", db.stmts[1], trustPromoteStmt)
	}
	for i, args := range db.args {
		if len(args) != 1 || args[0] != "mci" {
			t.Errorf("statement %d args = %v, want [mci]", i, args)
		}
	}

	manual := &execRecorder{}
	discoverSiblingPlugins(context.Background(), manual, repo, siblings, "manual", quietLogger())
	if len(manual.stmts) != 1 {
		t.Errorf("manual wrote %d statements, want 1 (upsert, no trust)", len(manual.stmts))
	}

	abs := &execRecorder{}
	discoverSiblingPlugins(context.Background(), abs, repo, []string{mci}, "packaged", quietLogger())
	if len(abs.stmts) != 2 || abs.args[0][0] != "mci" {
		t.Errorf("absolute sibling path: statements %q args %v, want mci discovered", abs.stmts, abs.args)
	}
}
