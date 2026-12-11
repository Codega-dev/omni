package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/internal/iniconfig"
	"example.com/omni/internal/serverini"
)

// The dev supervisor starts the roster's enabled plugins as child
// processes of the server itself, so `omni dev` is one process tree with
// one Ctrl-C instead of a shell script in Go. It is the dev counterpart
// to systemd in prod: same desired state (the plugins roster's enabled
// switch, toggled from the plugins page), different executor.
//
// Active only with --dev-supervise (set by `omni dev`); the
// production server never supervises — omni-app is unprivileged and
// systemd owns the processes there. Reconcile is level-triggered on a
// ticker plus a nudge channel (enable/disable/restart), so a
// crashed-while-enabled plugin comes back without any new failure
// detector: the next pass sees enabled-but-absent and starts it.

// superviseEnabled reports whether this server process owns its plugins.
// Opt-in by command-line flag so the production unit (no flags) can never
// accidentally start building plugin sources.
func superviseEnabled() bool {
	return launch.Supervise
}

// explicitDevPlugins is the extra set: `omni dev <name> ...` starts those
// plugins even when they have no roster row yet (a brand-new plugin before
// its first registration), passed down as --dev-plugins. Roster-enabled
// plugins need no naming — the page checkbox drives them.
func explicitDevPlugins() map[string]bool {
	out := map[string]bool{}
	for _, name := range launch.Plugins {
		out[name] = true
	}
	return out
}

// pluginRepoDirFlag hands a supervised plugin the omni checkout it was built
// from. The plugin runs in this server's working directory — a project dir
// under `dev --all` — so it needs the checkout to find its shipped ini.
const pluginRepoDirFlag = "--repo-dir="

// pluginProjectFlag hands a supervised plugin the project its server
// belongs to (`omni dev --all` runs one server per project). A plugin that
// owns a database derives its default database name from it, so two
// projects' copies of the same plugin never share tables. Passed only when
// the server has a project (see inischema.ProjectDatabaseURL).
const pluginProjectFlag = "--project="

// pluginArgs is the command line every supervised plugin child gets:
// parent-to-child plumbing rides argv, not the environment.
func pluginArgs() []string {
	var args []string
	if launch.RepoDir != "" {
		args = append(args, pluginRepoDirFlag+launch.RepoDir)
	}
	if project := strings.TrimSpace(launch.Project); project != "" {
		args = append(args, pluginProjectFlag+project)
	}
	return args
}

// pluginEndpointFlag hands a supervised plugin the server it belongs to.
// Under `dev --all` each project's server has its own port, and a plugin
// reads no environment, so without the flag every plugin would bootstrap
// against the default endpoint (port 8080) whichever project started it.
const pluginEndpointFlag = "--endpoint="

// pluginCommand builds one supervised plugin's process: its argv carries the
// repo dir and the server endpoint; the plugin bootstraps its own identity
// over loopback (plugin.Connect), so no key is handed down.
func pluginCommand(ctx context.Context, runPath, endpoint string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, runPath, append(pluginArgs(), pluginEndpointFlag+endpoint)...)
	cmd.Env = os.Environ()
	return cmd
}

// supervisorRepoDir is where plugin sources build from: the omni checkout
// the launcher ran in (--dev-repo-dir), defaulting to the server's working
// directory for the single-project `omni dev` case.
func supervisorRepoDir() string {
	if launch.RepoDir != "" {
		return launch.RepoDir
	}
	return "."
}

type supervisedChild struct {
	cmd    *exec.Cmd
	cancel context.CancelFunc
	// ctx is the child's own context: the watcher cancels exactly the
	// generation it was started for, so a replaced child is never
	// killed by its predecessor's watcher.
	ctx context.Context
}

type pluginSupervisor struct {
	pool     *pgxpool.Pool
	base     string
	log      *slog.Logger
	explicit map[string]bool
	// project names the supervised stack in logs (`omni dev --all` sets
	// --dev-project per server, so two servers' wiki plugins read
	// [codega/wiki] vs [garnish/wiki]). Empty in single-server mode,
	// where the bare plugin name is unambiguous.
	project string
	nudgeCh chan struct{}
	// trust is the server's install trust policy (see PLUGIN_TRUST):
	// a checkout is an install, so discovery approves through it.
	trust string
	// siblings are the official plugins' own checkouts beside omni's
	// (OMNI_DEV_SIBLING_PLUGINS), discovered like <repo>/plugins.
	siblings []string
	// lastDiscover is when the checkout scan last ran; the first
	// reconcile scans, then every discoverCheckoutInterval after.
	lastDiscover time.Time
	// watchPoll overrides how often watchChild walks its watch set.
	// **invariant:** zero means the production constant watchPollInterval;
	// only tests set it.
	watchPoll time.Duration
	// watchSettle overrides watchChild's debounce before it cancels a
	// child. **invariant:** zero means the production constant
	// watchDebounce; only tests set it.
	watchSettle time.Duration

	mu       sync.Mutex
	children map[string]*supervisedChild
	states   map[string]string
	// nextBuild gates rebuilds per plugin while a build/start keeps
	// failing (see supervisorBuildRetryAfter).
	nextBuild map[string]time.Time
}

func newPluginSupervisor(pool *pgxpool.Pool, base string, log *slog.Logger) *pluginSupervisor {
	project := strings.TrimSpace(launch.Project)
	if project != "" {
		// One attribute covers every log below: two supervisors share
		// one terminal under `dev --all`, and plugin names repeat.
		log = log.With("project", project)
	}
	return &pluginSupervisor{
		pool:      pool,
		base:      base,
		log:       log,
		explicit:  explicitDevPlugins(),
		project:   project,
		trust:     supervisorTrustPolicy(),
		siblings:  supervisorSiblingPlugins(),
		nudgeCh:   make(chan struct{}, 1),
		children:  map[string]*supervisedChild{},
		states:    map[string]string{},
		nextBuild: map[string]time.Time{},
	}
}

// supervisorTrustPolicy reads the server's install trust policy from
// the checkout's ini layers (see PLUGIN_TRUST): discovery is an
// install, so a checked-out plugin is trusted exactly like a dropped-in
// package. Defaults to packaged with the server config.
func supervisorTrustPolicy() string {
	cfg := serverConfigFrom(serverini.Values(supervisorRepoDir()))
	if cfg.PluginTrust == "" {
		return "packaged"
	}
	return cfg.PluginTrust
}

// supervisorSiblingPlugins reads OMNI_DEV_SIBLING_PLUGINS from the
// checkout's ini layers, like supervisorTrustPolicy.
func supervisorSiblingPlugins() []string {
	return serverConfigFrom(serverini.Values(supervisorRepoDir())).DevSiblingPlugins
}

// discoverCheckoutInterval is how often the supervisor rescans the
// checkout for new plugin directories between reconciles.
const discoverCheckoutInterval = 30 * time.Second

// discoverCheckoutPlugins is the dev drop-in: it scans <repo>/plugins
// for directories holding a go.mod or a plugin.json and upserts one
// registration-shaped row per directory name (no package, no unit —
// the checkout is not an RPM). The insert sets nothing operator-owned:
// enabled and approved ride their column defaults and an existing row
// keeps every operator field via ON CONFLICT DO NOTHING; trust arrives
// only through trustOnInstall under the server's policy, exactly like a
// roster drop-in. A directory with neither file gets no row. Discovery
// logs a row only when it creates one.
func discoverCheckoutPlugins(ctx context.Context, pool rosterExecer, repoDir, policy string, log *slog.Logger) error {
	entries, err := os.ReadDir(filepath.Join(repoDir, "plugins"))
	if err != nil {
		return nil // no checkout plugins dir — nothing to discover, not an error
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if !checkoutPluginBuildable(filepath.Join(repoDir, "plugins", name)) {
			continue
		}
		discoverCheckoutPlugin(ctx, pool, name, policy, log)
	}
	return nil
}

// discoverSiblingPlugins is the dev drop-in for official plugins that live
// in their own checkout beside omni's rather than under <repo>/plugins
// (mci: large and optional, so a separate repo). Each entry of siblings
// (OMNI_DEV_SIBLING_PLUGINS) is a checkout directory, relative to repoDir
// unless absolute, whose base name is the plugin's name. A checkout that
// exists and holds a go.mod or a plugin.json is discovered exactly like a
// <repo>/plugins directory — the same row and the same trustOnInstall
// under the server's policy; a missing one is skipped silently (a dev box
// without that checkout).
func discoverSiblingPlugins(ctx context.Context, pool rosterExecer, repoDir string, siblings []string, policy string, log *slog.Logger) {
	for _, dir := range siblings {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(repoDir, dir)
		}
		name := filepath.Base(filepath.Clean(dir))
		if name == "." || name == string(filepath.Separator) || !checkoutPluginBuildable(dir) {
			continue
		}
		discoverCheckoutPlugin(ctx, pool, name, policy, log)
	}
}

// discoverCheckoutPlugin upserts the registration-shaped row for one
// discovered checkout plugin and applies install-time trust to it.
func discoverCheckoutPlugin(ctx context.Context, pool rosterExecer, name, policy string, log *slog.Logger) {
	tag, err := pool.Exec(ctx,
		`INSERT INTO plugins (name, connected) VALUES ($1, false)
			 ON CONFLICT (name) DO NOTHING`,
		name)
	if err != nil {
		log.Warn("dev supervisor: discover upsert", "plugin", name, "err", err)
		return
	}
	if tag.RowsAffected() > 0 {
		log.Info("dev supervisor: discovered checkout plugin", "plugin", name)
	}
	if err := trustOnInstall(ctx, pool, name, policy); err != nil {
		log.Warn("dev supervisor: discover trust", "plugin", name, "err", err)
	}
}

// supervisedPrefix renders a child's log prefix: [wiki] alone, or
// [codega/wiki] when the launcher named the stack.
func supervisedPrefix(project, plugin string) string {
	if project != "" {
		return "[" + project + "/" + plugin + "] "
	}
	return "[" + plugin + "] "
}

// supervisorBuildRetryAfter bounds rebuild attempts after a build or
// start failure: without it a persistently broken plugin rebuilds
// (and re-logs) on every 5s pass. A crash of a RUNNING child is not a
// build failure — the exit watcher below clears the backoff, so
// edit-kill-restart during development still rebuilds promptly. A
// toggle nudge clears every backoff: explicit operator intent retries
// now.
const supervisorBuildRetryAfter = 60 * time.Second

// Nudge triggers an out-of-cycle reconcile (page toggle, restart). The
// buffered size-1 channel coalesces bursts; the ticker covers a missed
// nudge within seconds either way.
func (s *pluginSupervisor) Nudge() {
	s.mu.Lock()
	s.nextBuild = map[string]time.Time{}
	s.mu.Unlock()
	select {
	case s.nudgeCh <- struct{}{}:
	default:
	}
}

// Run supervises until ctx ends, then stops the children it started. It
// waits for the server to answer first — plugins connecting before the
// listener is up would just exit and churn the restart path.
func (s *pluginSupervisor) Run(ctx context.Context) {
	if err := awaitHealthy(ctx, s.base+"/metrics"); err != nil {
		s.log.Error("dev supervisor: server did not come up", "err", err)
		return
	}
	s.reconcile(ctx)
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return // CommandContext children die with ctx; nothing to reap
		case <-s.nudgeCh:
			s.reconcile(ctx)
		case <-tick.C:
			s.reconcile(ctx)
		}
	}
}

// desiredChildren is the pure desired-set computation behind
// reconcile: which roster names must have a live child (want) and the
// operator-facing state for the rest (states). Rows the verdict lets
// run (pluginShouldRun) are wanted when the runnable predicate finds a
// buildable directory for them — a discovered checkout row is wanted,
// an install-facts row whose directory is absent is a standing
// manual-start; a pending one stays labelled so the page shows it is
// supervised but awaiting approval. An explicit extra starts a name
// with no row yet (a brand-new plugin before its first registration),
// but never overrides an existing rejected verdict.
func desiredChildren(rows []pluginRow, explicit map[string]bool, verdicts map[string]string, runnable func(string) bool) (want map[string]bool, states map[string]string) {
	want = map[string]bool{}
	states = map[string]string{}
	for _, r := range rows {
		if !pluginShouldRun(r) {
			if !r.Enabled {
				states[r.Name] = "off"
			} else {
				states[r.Name] = "rejected — not started"
			}
			continue
		}
		if runnable != nil && !runnable(r.Name) {
			states[r.Name] = fmt.Sprintf("manual: no dev command for %q", r.Name)
			continue
		}
		want[r.Name] = true
		if r.Approved == "approved" || r.Approved == "" {
			states[r.Name] = "supervised"
		} else {
			states[r.Name] = "supervised (awaiting approval)"
		}
	}
	for name := range explicit {
		if want[name] {
			continue
		}
		if v, ok := verdicts[name]; ok && v == "rejected" {
			states[name] = "rejected — not started"
			continue
		}
		want[name] = true
		delete(states, name)
	}
	return want, states
}

// reconcile drives actual toward desired: every roster row the verdict
// lets run (pluginShouldRun) with a buildable dev directory must have a
// live child — discovered checkout rows as well as install-facts rows —
// plus any explicit extras named via OMNI_DEV_PLUGINS; everything else
// must not. A pending plugin is started and registers dark so the admin
// sees its announcement — the server decides attachment, this
// supervisor only keeps the process alive.
func (s *pluginSupervisor) reconcile(ctx context.Context) {
	if time.Since(s.lastDiscover) >= discoverCheckoutInterval {
		if err := discoverCheckoutPlugins(ctx, s.pool, supervisorRepoDir(), s.trust, s.log); err != nil {
			s.log.Warn("dev supervisor: checkout discovery", "err", err)
		}
		discoverSiblingPlugins(ctx, s.pool, supervisorRepoDir(), s.siblings, s.trust, s.log)
		s.lastDiscover = time.Now()
	}
	rows, err := everyPluginRow(ctx, s.pool)
	if err != nil {
		s.log.Warn("dev supervisor: roster read", "err", err)
		return
	}
	verdicts := map[string]string{}
	for _, r := range rows {
		verdicts[r.Name] = r.Approved
	}
	runnable := func(name string) bool { return devRunnable(devSpecFor(name)) }
	want, states := desiredChildren(rows, s.explicit, verdicts, runnable)
	for name, st := range states {
		if !want[name] {
			s.noteState(name, st)
		}
	}
	// A name the supervisor cannot run (no plugin module) is logged on
	// state transitions only — it is a standing manual-start, not an
	// error to repeat every five seconds. A plugin missing its
	// configuration still starts: it registers as needs-configuration
	// (see plugin.RunUnconfigured), so the plugins page shows why it
	// cannot do its job instead of the card never appearing.
	start := func(name string) {
		spec := devSpecFor(name)
		if !devRunnable(spec) {
			s.noteState(name, fmt.Sprintf("manual: no dev command for %q", name))
			return
		}
		if ok, detail := s.ensureStarted(ctx, name, spec); ok {
			if st, ok := states[name]; ok {
				s.noteState(name, st)
			} else {
				s.noteState(name, "supervised")
			}
		} else if s.noteState(name, "error — retrying, see earlier log") {
			s.log.Warn("dev supervisor: plugin failed", "plugin", name, "detail", detail)
		}
	}
	for name := range want {
		start(name)
	}
	s.mu.Lock()
	for name, child := range s.children {
		if !want[name] {
			child.cancel()
			delete(s.children, name)
		}
	}
	s.mu.Unlock()
}

// noteState logs plugin lifecycle transitions once, not every pass,
// reporting whether the state changed so callers log details only on
// transitions (a persistently broken plugin must not re-log every 5s).
func (s *pluginSupervisor) noteState(name, state string) bool {
	s.mu.Lock()
	prev := s.states[name]
	s.states[name] = state
	s.mu.Unlock()
	if prev == state {
		return false
	}
	s.log.Info("dev supervisor: plugin state", "plugin", name, "state", state)
	return true
}

// deferBuild parks a persistently failing plugin for
// supervisorBuildRetryAfter. Callers report the returned detail through
// noteState so it logs on transitions only.
func (s *pluginSupervisor) deferBuild(name string) {
	s.mu.Lock()
	s.nextBuild[name] = time.Now().Add(supervisorBuildRetryAfter)
	s.mu.Unlock()
}

// watchPollInterval is how often a running child's watcher walks its
// watch set; watchDebounce settles an editor's write burst before the
// child is cancelled for rebuild. Polling, not inotify (see
// devwatch.go): it works on Windows and WSL-mounted drives where
// inotify does not.
const (
	watchPollInterval = 2 * time.Second
	watchDebounce     = 500 * time.Millisecond
)

// pollEvery is the watcher's walk interval: watchPoll when positive,
// otherwise watchPollInterval.
func (s *pluginSupervisor) pollEvery() time.Duration {
	if s.watchPoll > 0 {
		return s.watchPoll
	}
	return watchPollInterval
}

// settleFor is the watcher's debounce: watchSettle when positive,
// otherwise watchDebounce.
func (s *pluginSupervisor) settleFor() time.Duration {
	if s.watchSettle > 0 {
		return s.watchSettle
	}
	return watchDebounce
}

// watchSkipDirs are directory names the watcher never descends into
// unless the watch set names them explicitly: build outputs, VCS
// metadata, vendored sources, and fixtures never trigger a rebuild.
var watchSkipDirs = map[string]bool{
	"vendor": true, ".git": true, "testdata": true, "node_modules": true, "target": true,
}

// newestMTime is the newest modification time under dir's watch set:
// every file when watch is empty (the whole directory), otherwise the
// named files and directories (a directory means its whole tree) plus
// the files matching the glob entries. Skipped directories stay out
// unless named explicitly. Pure: a touched watched file advances it, a
// file under vendor/ does not.
func newestMTime(dir string, watch []string) time.Time {
	stamp, _ := newestChange(dir, watch)
	return stamp
}

// newestChange is newestMTime plus the path holding the stamp, for the
// once-per-rebuild log line.
func newestChange(dir string, watch []string) (time.Time, string) {
	var best time.Time
	var bestPath string
	consider := func(path string, info os.FileInfo) {
		if info.IsDir() {
			return
		}
		if m := info.ModTime(); m.After(best) {
			best = m
			bestPath = path
		}
	}
	if len(watch) == 0 {
		walkWatchDir(dir, dir, map[string]bool{}, consider)
		return best, bestPath
	}
	var patterns []string
	explicit := map[string]bool{}
	for _, w := range watch {
		w = filepath.Clean(w)
		if strings.ContainsRune(w, '*') {
			patterns = append(patterns, w)
			continue
		}
		explicit[w] = true
		full := filepath.Join(dir, w)
		st, err := os.Stat(full)
		if err != nil {
			continue
		}
		if !st.IsDir() {
			consider(full, st)
			continue
		}
		walkWatchDir(dir, full, explicit, consider)
	}
	if len(patterns) > 0 {
		walkWatchDir(dir, dir, explicit, func(path string, info os.FileInfo) {
			if info.IsDir() {
				return
			}
			rel, err := filepath.Rel(dir, path)
			if err != nil {
				return
			}
			relSlash := filepath.ToSlash(rel)
			for _, p := range patterns {
				if matchWatchPattern(p, relSlash) {
					consider(path, info)
					return
				}
			}
		})
	}
	return best, bestPath
}

// walkWatchDir walks root calling fn for every entry, skipping
// watchSkipDirs unless the watch set names them explicitly. top is the
// plugin directory the exemption paths are relative to.
func walkWatchDir(top, root string, explicit map[string]bool, fn func(string, os.FileInfo)) {
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() && path != root {
			rel, err := filepath.Rel(top, path)
			if err != nil {
				return nil
			}
			if watchSkipDirs[d.Name()] && !explicitWatchDir(rel, explicit) {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		fn(path, info)
		return nil
	})
}

// explicitWatchDir reports whether the watch set names dir rel
// explicitly: the entry itself, something under it (watching target
// exempts target/), or dir sitting under a named entry (watching
// vendor/foo.go still reaches into vendor/).
func explicitWatchDir(rel string, explicit map[string]bool) bool {
	relSlash := filepath.ToSlash(rel)
	for e := range explicit {
		eSlash := filepath.ToSlash(e)
		if relSlash == eSlash ||
			strings.HasPrefix(eSlash, relSlash+"/") ||
			strings.HasPrefix(relSlash, eSlash+"/") {
			return true
		}
	}
	return false
}

// matchWatchPattern matches a watch glob against a slash-relative
// path. A leading "**/" spans directories: the remainder matches the
// full relative path or the bare file name.
func matchWatchPattern(pattern, rel string) bool {
	pattern = filepath.ToSlash(pattern)
	if rest, ok := strings.CutPrefix(pattern, "**/"); ok {
		if ok, _ := path.Match(rest, rel); ok {
			return true
		}
		base := rel
		if i := strings.LastIndex(rel, "/"); i >= 0 {
			base = rel[i+1:]
		}
		if ok, _ := path.Match(rest, base); ok {
			return true
		}
		return false
	}
	ok, _ := path.Match(pattern, rel)
	return ok
}

// watchChild rebuilds a running child on edit: every two seconds it
// takes the watch set's newest mtime, and a stamp newer than the one
// taken at build time cancels the child after a 500 ms debounce. The
// existing exit watcher then clears the build backoff and nudges a
// reconcile, which rebuilds and restarts. Logging is transition-only:
// one rebuilding line per rebuild. A build that fails leaves the old
// child dead and the state at "error — retrying"; the next pass (or
// the next edit once running again) retries.
func (s *pluginSupervisor) watchChild(ctx context.Context, name, dir string, watch []string, baseline time.Time) {
	tick := time.NewTicker(s.pollEvery())
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			s.mu.Lock()
			cur, ok := s.children[name]
			s.mu.Unlock()
			if !ok || cur.ctx != ctx {
				return // child gone or replaced; the new generation owns its watcher
			}
			stamp, changed := newestChange(dir, watch)
			if !stamp.After(baseline) {
				continue
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(s.settleFor()):
			}
			s.log.Info("dev supervisor: rebuilding", "plugin", name, "changed", changed)
			s.mu.Lock()
			if cur, ok := s.children[name]; ok && cur.ctx == ctx {
				cur.cancel()
			}
			s.mu.Unlock()
			return
		}
	}
}

// ensureStarted builds then runs one plugin binary (not `go run`) so
// Ctrl-C actually kills the plugin — killing `go run` would orphan its
// compiled child, leaving it holding its connection to the server. The
// build comes from the plugin's dev spec (see pluginmanifest.go): the
// Go convention or the plugin.json manifest. It reports whether the
// child is running; detail carries the failure for transition-only
// logging by the caller.
func (s *pluginSupervisor) ensureStarted(ctx context.Context, name string, spec devPluginSpec) (bool, string) {
	s.mu.Lock()
	if _, ok := s.children[name]; ok {
		s.mu.Unlock()
		return true, ""
	}
	if time.Now().Before(s.nextBuild[name]) {
		s.mu.Unlock()
		return false, "" // backing off quietly; state already reads error
	}
	s.mu.Unlock()

	if _, err := ensureDevPluginKey(ctx, s.pool, name, spec.email); err != nil {
		s.deferBuild(name)
		return false, "issue key: " + err.Error()
	}
	// Namespaced per supervised stack: under `dev --all` every server
	// shares a machine and a temp dir, and un-namespaced outputs let
	// their build runs overwrite each other's binary mid-supervision.
	bin := filepath.Join(os.TempDir(), s.devBinName(name)+exeSuffix())
	// Build inside the plugin's own directory: each official plugin is
	// its own module (with a replace directive to the repo root), so
	// building ./plugins/<name> from the parent module fails.
	srcDir := filepath.Join(supervisorRepoDir(), spec.dir)
	if abs, err := filepath.Abs(srcDir); err == nil {
		srcDir = abs
	}
	ds, ok, err := loadDevSpec(srcDir)
	if err != nil {
		s.deferBuild(name)
		return false, "manifest: " + err.Error()
	}
	if !ok {
		// The directory vanished between the runnable check and the
		// build; the next pass labels the standing manual-start.
		return false, "sources gone: " + srcDir
	}
	// The scheme is language-agnostic — build to a temp binary, run it
	// as a child — and only the spec's build argv is Go. It runs in the
	// plugin directory with OMNI_DEV_OUT set to this supervisor's temp
	// binary path.
	buildArgs := expandDevOut(ds.build, bin)
	build := exec.CommandContext(ctx, buildArgs[0], buildArgs[1:]...)
	build.Dir = srcDir
	build.Env = append(os.Environ(), "OMNI_DEV_OUT="+bin)
	var buildOut bytes.Buffer
	build.Stdout = io.MultiWriter(os.Stderr, &buildOut)
	build.Stderr = io.MultiWriter(os.Stderr, &buildOut)
	if err := build.Run(); err != nil {
		s.deferBuild(name)
		detail := "build: " + err.Error()
		if ds.isGo && strings.Contains(buildOut.String(), "go mod tidy") {
			detail += fmt.Sprintf(" (try: cd %s && go mod tidy)", srcDir)
		}
		return false, detail
	}
	runPath := ds.run
	if runPath == "" {
		runPath = bin // the default spec runs its own build output
	}
	cctx, cancel := context.WithCancel(ctx)
	cmd := pluginCommand(cctx, runPath, s.base+"/query")
	cmd.Env = append(cmd.Env, spec.env...)
	cmd.Env = append(cmd.Env, pluginEnvFile(srcDir, cmd.Env)...)
	prefix := supervisedPrefix(s.project, name)
	cmd.Stdout = &prefixWriter{prefix: prefix, out: os.Stdout, atBOL: true}
	cmd.Stderr = &prefixWriter{prefix: prefix, out: os.Stderr, atBOL: true}
	if err := cmd.Start(); err != nil {
		cancel()
		s.deferBuild(name)
		return false, "start: " + err.Error()
	}
	// The stamp a rebuild compares against: anything touched under the
	// watch set from here on cancels this child.
	baseline := newestMTime(srcDir, ds.watch)
	s.mu.Lock()
	s.children[name] = &supervisedChild{cmd: cmd, cancel: cancel, ctx: cctx}
	delete(s.nextBuild, name)
	s.mu.Unlock()
	s.log.Info("dev supervisor: started", "plugin", name, "dir", spec.dir)
	go s.watchChild(cctx, name, srcDir, ds.watch, baseline)
	go func() {
		err := cmd.Wait()
		s.mu.Lock()
		if cur, ok := s.children[name]; ok && cur.cmd == cmd {
			delete(s.children, name)
		}
		// It ran before, so fresh sources may be waiting — rebuild
		// promptly rather than sitting out a build backoff.
		delete(s.nextBuild, name)
		s.mu.Unlock()
		if err != nil {
			s.log.Info("dev supervisor: plugin exited", "plugin", name, "err", err)
		}
		// A crash while still wanted restarts on the next pass; a
		// deliberate stop (cancelled context) reconciles to nothing.
		// Nudge promptly rather than waiting out the ticker.
		select {
		case <-cctx.Done():
		case <-time.After(2 * time.Second):
			s.Nudge()
		}
	}()
	return true, ""
}

// devBinName names this supervisor's build output for name. Two `dev
// --all` servers share a machine and a temp dir but supervise different
// plugin sets, so the project rides along — otherwise their build runs
// overwrite each other's binary mid-supervision.
func (s *pluginSupervisor) devBinName(name string) string {
	if s.project == "" {
		return "omni-dev-" + name
	}
	return "omni-dev-" + sanitizeName(s.project) + "-" + name
}

// sanitizeName maps arbitrary display text into a filename-safe token:
// runs of anything outside [A-Za-z0-9_-] collapse to a single '-'.
func sanitizeName(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range s {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			b.WriteRune(r)
			dash = false
			continue
		}
		if !dash {
			b.WriteByte('-')
			dash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

// pluginEnvFile reads the plugin's own .env (plugins/<name>/.env) as
// default configuration for a supervised child: `omni dev` and a manually
// started `go run ./plugins/<name>` then agree on values like
// SEARCH_SOURCES that live in the plugin's file and nowhere else. have
// carries the environment already assembled for the child — keys present
// there (the server environment, the OMNI_* overrides, the dev spec
// extras) keep winning, so the file only fills gaps.
func pluginEnvFile(srcDir string, have []string) []string {
	pairs, ok := iniconfig.Pairs(filepath.Join(srcDir, ".env"))
	if !ok || len(pairs) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(have)+len(pairs))
	for _, kv := range have {
		if k, _, found := strings.Cut(kv, "="); found {
			seen[k] = true
		}
	}
	var out []string
	for k, v := range pairs {
		if !seen[k] {
			out = append(out, k+"="+v)
		}
	}
	sort.Strings(out)
	return out
}

// ensureDevPluginKey makes sure the plugin's user row and a known dev API key
// exist, returning the raw key. Since Plan 153 no plugin reads a key from
// the environment (they bootstrap over loopback), so the supervisor no
// longer hands it down and the key is unused; removing it is left to the
// envconfig program's last plan. The key is
// deterministic so re-runs are idempotent: ensureAPIKey stores the hash, so
// the same key is a no-op. Dev / localhost only.
func ensureDevPluginKey(ctx context.Context, pool *pgxpool.Pool, name, email string) (string, error) {
	if err := ensurePluginUser(ctx, pool, email); err != nil {
		return "", err
	}
	key := fmt.Sprintf("dev-%s-plugin-key-000000000000000000", name)
	if err := ensureAPIKey(ctx, pool, email, key, name+"-plugin (dev)"); err != nil {
		return "", err
	}
	return key, nil
}

func exeSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

// outMu serialises writes from all children so lines from different processes
// don't interleave mid-line.
var outMu sync.Mutex

// prefixWriter tags each line it writes with prefix. It tracks whether it is at
// the start of a line so a prefix is emitted once per line even when a child
// writes a line across several Write calls. Used as a child's Stdout/Stderr, so
// os/exec drains it fully before Wait returns (no truncated tail lines).
type prefixWriter struct {
	prefix string
	out    io.Writer
	atBOL  bool
}

func (p *prefixWriter) Write(b []byte) (int, error) {
	outMu.Lock()
	defer outMu.Unlock()
	n := len(b)
	for len(b) > 0 {
		if p.atBOL {
			_, _ = io.WriteString(p.out, p.prefix)
			p.atBOL = false
		}
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			_, _ = p.out.Write(b)
			break
		}
		_, _ = p.out.Write(b[:i+1])
		p.atBOL = true
		b = b[i+1:]
	}
	return n, nil
}
