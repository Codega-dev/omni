package main

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"example.com/omni/internal/iniconfig"
	"example.com/omni/internal/serverini"
	"example.com/omni/platform"
)

// runDev is `omni dev`: bring the stack up locally with one Ctrl-C that
// stops everything. The server supervises its own plugins in-process (see
// pluginsupervisor.go — --dev-supervise), so this command is now a
// launcher, not a process manager:
//
//	go run ./cmd/omni dev [plugin...]         # one server; every checked-out plugin starts, names start extras whose directory is elsewhere
//	go run ./cmd/omni dev --all [dir...]      # one supervised server per project dir (default: the registry)
//	go run ./cmd/omni dev --all --tmux        # same, one tmux window per project instead of one log stream
//
// Every plugins/<name>/ directory holding a go.mod or a plugin.json
// starts automatically — no roster row and no name needed — and editing
// its sources rebuilds and restarts it by itself, no page action and no
// `go run`. A positional name remains for a plugin whose directory is
// elsewhere: it starts that name even with no roster row yet.
//
// --allow-destructive is accepted in both forms and forwarded to each
// server child (it is the server's self-migrate flag, not a plugin or
// directory name). Any other --flag is rejected instead of being
// mistaken for a plugin or directory.
//
// Each --all entry is a project directory; its server runs there and
// reads the project's configs/omni.local.ini (PORT, DATABASE_URL, written
// by `omni project-server init`) over this checkout's ini layers. A PORT
// pinned there is honoured, otherwise ports assign 8080, 8081, ... in
// order. Everything the launcher decides per child rides the child's
// command line as --dev-* flags (devlaunch.go), never its environment;
// --dev-repo-dir points every server back at this checkout so plugin
// sources build from one place.
func runDev(args []string) {
	if len(args) > 0 && args[0] == "--all" {
		runDevAll(args[1:])
		return
	}
	flags, plugins, err := splitDevArgs(args)
	if err != nil {
		log.Fatalf("dev: %v", err)
	}
	if flags.tmux {
		log.Fatalf("dev: --tmux needs --all (one window per project)")
	}
	// Cancelled on the first Ctrl-C; exec.CommandContext then kills the child.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Server: re-exec this binary with server flags. Under `go run` os.Args[0]
	// is the already-compiled temp binary, so the server is not compiled twice,
	// and it is a real binary (not `go run`) so Ctrl-C kills it cleanly.
	// Supervision rides along as --dev-* flags; explicit names are passed
	// through as --dev-plugins so the supervisor also starts names whose
	// directory is elsewhere (the roster checkbox drives everything else).
	// The orphan pipe (see devwatch.go) keeps a killed launcher from
	// stranding the server holding its port.
	watchR, watchW, err := os.Pipe()
	if err != nil {
		log.Fatalf("dev: orphan pipe: %v", err)
	}
	defer watchW.Close()
	log.Print("dev: starting server (supervising plugins)")
	child := devLaunch{Supervise: true, Plugins: plugins}
	cmd := exec.CommandContext(ctx, os.Args[0], append(append(flags.serverArgs, child.args()...), devWatchArgs()...)...)
	cmd.ExtraFiles = []*os.File{watchR}
	cmd.Stdout = &prefixWriter{prefix: "[server] ", out: os.Stdout, atBOL: true}
	cmd.Stderr = &prefixWriter{prefix: "[server] ", out: os.Stderr, atBOL: true}
	if err := cmd.Start(); err != nil {
		log.Fatalf("dev: start server: %v", err)
	}
	<-ctx.Done()
	log.Print("dev: Ctrl-C — stopping server and plugins…")
	_ = cmd.Wait()
}

// devFlags carries the launcher's own switches after splitDevArgs:
// serverArgs forward to each server child, tmux selects tabbed mode.
type devFlags struct {
	serverArgs []string
	tmux       bool
	tmuxSess   string
}

// splitDevArgs separates launcher and server flags from positional
// arguments (plugin names, or project directories after --all).
// --allow-destructive passes through to each server child; --tmux
// (with optional --tmux-session) selects tabbed mode (see runDevAllTmux).
// Any other --flag is a usage error, so a typo can never silently
// become a plugin name or a chdir target.
func splitDevArgs(args []string) (flags devFlags, rest []string, err error) {
	flags.tmuxSess = defaultTmuxSession
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--allow-destructive":
			flags.serverArgs = append(flags.serverArgs, a)
		case a == "--tmux":
			flags.tmux = true
		case a == "--tmux-session" && i+1 < len(args):
			i++
			flags.tmux = true
			flags.tmuxSess = args[i]
		case strings.HasPrefix(a, "--tmux-session="):
			flags.tmux = true
			flags.tmuxSess = strings.TrimPrefix(a, "--tmux-session=")
		case strings.HasPrefix(a, "--"):
			return flags, nil, fmt.Errorf("unknown flag %q (want --allow-destructive, --tmux, --tmux-session)", a)
		default:
			rest = append(rest, a)
		}
	}
	if flags.tmux && !validTmuxSession(flags.tmuxSess) {
		return flags, nil, fmt.Errorf("bad --tmux-session %q (letters, digits, _ and - only)", flags.tmuxSess)
	}
	return flags, rest, nil
}

// runDevAll starts one supervised server per project directory, with
// prefixed logs and one Ctrl-C for the whole workspace — the multi-project
// counterpart to the single-server run above.
func runDevAll(args []string) {
	flags, dirs, err := splitDevArgs(args)
	if err != nil {
		log.Fatalf("dev --all: %v", err)
	}
	// The workspace registry `omni project-server init` maintains is the
	// zero-flag path: created projects show up here with no extra step.
	// Reads merge every candidate file (Windows and WSL homes included),
	// so the registering shell does not have to match this one.
	if len(dirs) == 0 {
		dirs = registryProjectsAll()
	}
	if len(dirs) == 0 {
		log.Fatal("dev --all: pass project directories, or run `omni project-server init <dir>` once per project")
	}
	repoDir, err := os.Getwd()
	if err != nil {
		log.Fatalf("dev --all: working directory: %v", err)
	}

	// Cancelled on the first Ctrl-C; exec.CommandContext then kills every child.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Entries resolve to a display name plus a platform-native
	// directory: aliases (`garnish | C:\dir`) name the stack for the
	// logs, and paths translate across the Windows/WSL boundary, so a
	// dir registered from either shell works for `dev` running in the
	// other. Bare entries keep the directory basename as the name.
	entries := make([]projectEntry, 0, len(dirs))
	for _, raw := range dirs {
		entries = append(entries, projectEntryFrom(raw))
	}

	// Every project server serves the same omni schema, but each runs
	// with a different working directory — so a relative OMNI_SCHEMA_DIR
	// (the dev default) resolves for the checkout and breaks everywhere
	// else. Pin it absolute for all children unless the ini already does.
	schemaDir := checkoutConfig(repoDir).SchemaDir
	if !filepath.IsAbs(schemaDir) {
		schemaDir = filepath.Join(repoDir, schemaDir)
	}
	if flags.tmux {
		runDevAllTmux(entries, flags, repoDir, schemaDir)
		return
	}

	// Orphan pipe: every server child inherits the read end and exits
	// when it closes, so killing this launcher (or its shell) can never
	// strand servers holding ports. One pipe serves all children — EOF
	// fires only when the launcher's write end closes. See devwatch.go.
	watchR, watchW, err := os.Pipe()
	if err != nil {
		log.Fatalf("dev --all: orphan pipe: %v", err)
	}
	defer watchW.Close()

	var wg sync.WaitGroup
	for i, e := range entries {
		port := devProjectPort(e.dir, 8080+i)
		dbSource := projectDatabaseSource(e.dir, repoDir)
		cmd := exec.CommandContext(ctx, os.Args[0], append(devServerArgs(flags, e, port, schemaDir, repoDir), devWatchArgs()...)...)
		cmd.Dir = e.dir
		cmd.ExtraFiles = []*os.File{watchR}
		cmd.Stdout = &prefixWriter{prefix: "[" + e.name + "/server] ", out: os.Stdout, atBOL: true}
		cmd.Stderr = &prefixWriter{prefix: "[" + e.name + "/server] ", out: os.Stderr, atBOL: true}
		if err := cmd.Start(); err != nil {
			log.Printf("dev --all: start %s: %v (skipping)", e.dir, err)
			continue
		}
		log.Printf("dev --all: started %s (%s) on port %s db %s", e.name, e.dir, port, dbSource)
		wg.Add(1)
		go func() { defer wg.Done(); _ = cmd.Wait() }()
	}

	<-ctx.Done()
	log.Print("dev --all: Ctrl-C — stopping all servers and plugins…")
	wg.Wait()
}

// projectEntry is one supervised stack: the display name for logs (and
// OMNI_PROJECT_NAME downstream) plus the platform-native directory.
type projectEntry struct {
	name string
	dir  string
}

// parseProjectEntry splits an optional display alias — `garnish |
// C:\dir` — from its directory. The pipe is illegal in Windows
// filenames, so it never collides with a real path; either side blank
// reads as a bare directory.
func parseProjectEntry(raw string) (name, dir string) {
	if head, tail, ok := strings.Cut(raw, "|"); ok {
		if n, d := strings.TrimSpace(head), strings.TrimSpace(tail); n != "" && d != "" {
			return n, d
		}
	}
	return "", strings.TrimSpace(raw)
}

// projectEntryFrom resolves a raw entry (registry line, OMNI_PROJECTS
// item, or CLI arg) into its display form: alias when given, otherwise
// the directory basename, with the path translated for this platform.
// The path translates FIRST: on Linux the backslashes of a Windows
// path are ordinary characters, so basenaming the raw form would keep
// the whole path as the "name".
func projectEntryFrom(raw string) projectEntry {
	name, dir := parseProjectEntry(raw)
	dir = normalizeProjectDir(dir)
	if name == "" {
		name = filepath.Base(filepath.Clean(dir))
	}
	return projectEntry{name: name, dir: dir}
}

// isWSL reports whether this process runs inside WSL. It is a variable so
// tests can point it at a fake proc root (platform.IsWSLAt).
var isWSL = platform.IsWSL

// normalizeProjectDir translates a registry path into this platform's
// form. WSL mounts Windows drives under /mnt/<letter>, so a dir
// registered from PowerShell (C:\…) is rewritten for `dev` running
// here; on Windows a /mnt/<letter>/… entry converts back. Native paths
// pass through untouched.
func normalizeProjectDir(dir string) string {
	if isWSL() {
		if drive, rest, ok := splitWindowsPath(dir); ok {
			return "/mnt/" + strings.ToLower(drive) + "/" +
				strings.ReplaceAll(rest, "\\", "/")
		}
		return dir
	}
	if runtime.GOOS == "windows" {
		if win, ok := splitMntPath(dir); ok {
			return win
		}
	}
	return dir
}

// splitWindowsPath splits `C:\a\b` or `C:/a/b` into its drive and rest.
func splitWindowsPath(dir string) (string, string, bool) {
	if len(dir) < 3 || dir[1] != ':' {
		return "", "", false
	}
	c := dir[0]
	if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z') {
		return "", "", false
	}
	if dir[2] != '\\' && dir[2] != '/' {
		return "", "", false
	}
	return string(dir[0]), dir[3:], true
}

// splitMntPath converts `/mnt/c/a/b` to `C:\a\b`.
func splitMntPath(dir string) (string, bool) {
	rest := strings.TrimPrefix(dir, "/mnt/")
	if rest == dir || len(rest) < 2 || rest[1] != '/' {
		return "", false
	}
	c := rest[0]
	if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
		return "", false
	}
	return strings.ToUpper(string(c)) + ":\\" + filepath.FromSlash(rest[2:]), true
}

// devServerArgs is one `dev --all` child's argv after the binary: the
// forwarded server flags plus the launcher's per-project decisions.
func devServerArgs(flags devFlags, e projectEntry, port, schemaDir, repoDir string) []string {
	child := devLaunch{
		Supervise: true,
		Port:      port,
		SchemaDir: schemaDir,
		RepoDir:   repoDir,
		Project:   e.name,
	}
	return append(append([]string{}, flags.serverArgs...), child.args()...)
}

// checkoutConfig is the checkout's own config (its ini layers, no project
// overlay), as the launcher sees it.
func checkoutConfig(repoDir string) serverConfig {
	return serverConfigFrom(serverini.Values(repoDir))
}

// projectIniPath is the per-project overlay a `dev --all` server reads
// first (see serverini.Files): gitignored, machine-specific, written by
// `omni project-server init`.
func projectIniPath(dir string) string {
	return filepath.Join(dir, "configs", "omni.local.ini")
}

// projectIniValue reads one key from a project's ini overlay.
func projectIniValue(dir, key string) string {
	pairs, _ := iniconfig.Pairs(projectIniPath(dir))
	return strings.TrimSpace(pairs[key])
}

// projectDatabaseSource names, for the startup log, the database one
// supervised server will use: the project's own DATABASE_URL when its
// overlay sets one, otherwise the checkout's — warned, since under --all
// that means unrelated projects share one database. A DATABASE_URL still
// sitting in the project's .env is called out: it no longer does anything,
// and `omni project-server init` moves it. Only the db name reaches the
// log (dbNameFromURL), never a password.
func projectDatabaseSource(dir, repoDir string) string {
	if v := projectIniValue(dir, "DATABASE_URL"); v != "" {
		return projectIniPath(dir) + " (db " + dbNameFromURL(v) + ")"
	}
	src := "checkout default (db " + dbNameFromURL(checkoutConfig(repoDir).DatabaseURL) +
		") — no DATABASE_URL in " + projectIniPath(dir) + ", projects share one DB!"
	if projectEnvValue(dir, "DATABASE_URL") != "" {
		src += " Its .env still names one, which is ignored: run `omni project-server init " + dir + "` to move it."
	}
	return src
}

// projectEnvValue reads one key from a project's .env without loading it.
// Only legacy detection uses it: configuration is never taken from .env.
func projectEnvValue(dir, key string) string {
	raw, err := os.ReadFile(filepath.Join(dir, ".env"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(parseEnv(string(raw))[key])
}

// dbNameFromURL renders host/dbname for logs; never the full URL (it
// carries the password). Unparseable input reads as unknown, not an
// error.
func dbNameFromURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "unknown"
	}
	db := strings.TrimPrefix(u.Path, "/")
	if i := strings.Index(db, "/"); i >= 0 {
		db = db[:i]
	}
	if db == "" {
		return "unknown"
	}
	// Socket URLs (postgres:///omni?host=…) carry no host — the db
	// name alone still identifies the target.
	if u.Host == "" {
		return db
	}
	return u.Host + "/" + db
}

// devProjectPort resolves a project's server port: the PORT in its ini
// overlay wins (pinned deliberately, by hand or by project-server init),
// otherwise the launcher assigns fallback in order.
func devProjectPort(dir string, fallback int) string {
	if p := projectIniValue(dir, "PORT"); p != "" {
		return p
	}
	return strconv.Itoa(fallback)
}
