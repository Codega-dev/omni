//go:build e2e

package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// The rig of TestWikiE2E (wikie2e_test.go): omni and its auth, git and wiki
// plugins as the processes they are in production, over a database, a content
// repository and a home directory that exist only for the test.

const (
	// e2eDSNEnv names the variable holding an admin DSN of a Postgres server the
	// test may create databases on. With TimescaleDB on that server the shipped
	// schema's series run as they are; see deriveSchema.
	e2eDSNEnv     = "OMNI_E2E_DATABASE_URL"
	e2eDefaultDSN = "postgres://postgres:postgres@127.0.0.1:55432/postgres?sslmode=disable"

	e2eJanitorEnv = "OMNI_E2E_JANITOR"
	e2eDirPrefix  = "omni-wiki-e2e-"
	e2eDBPrefix   = "omni_wiki_e2e_"
)

// --- cleaning up ---------------------------------------------------------------

// The janitor is this test binary run again. It learns over its standard input
// what the test made, and removes it when that input ends, which it does however
// the test ends: passed, failed, timed out, interrupted or killed. It is the only
// cleanup, so killing the janitor as well leaves the omni-wiki-e2e-* folder and the
// omni_wiki_e2e_* databases behind.
func init() {
	dsn := os.Getenv(e2eJanitorEnv)
	if dsn == "" {
		return
	}
	if err := runJanitor(dsn, os.Stdin); err != nil {
		fmt.Fprintln(os.Stderr, "janitor:", err)
		os.Exit(1)
	}
	os.Exit(0)
}

func runJanitor(dsn string, in io.Reader) error {
	pids := map[int]bool{}
	var dbs, dirs []string
	for sc := bufio.NewScanner(in); sc.Scan(); {
		verb, arg, _ := strings.Cut(sc.Text(), " ")
		pid, _ := strconv.Atoi(arg)
		switch verb {
		case "pid":
			pids[pid] = true
		case "gone":
			delete(pids, pid)
		case "db":
			dbs = append(dbs, arg)
		case "dir":
			dirs = append(dirs, arg)
		}
	}
	// Each process leads a group of its own, so its children go with it.
	alive := func() bool {
		for pid := range pids {
			if syscall.Kill(-pid, 0) == nil {
				return true
			}
		}
		return false
	}
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		for pid := range pids {
			if pid > 1 {
				_ = syscall.Kill(-pid, sig)
			}
		}
		for end := time.Now().Add(3 * time.Second); alive() && time.Now().Before(end); {
			time.Sleep(20 * time.Millisecond)
		}
	}
	var errs []string
	for _, db := range dbs {
		if !strings.HasPrefix(db, e2eDBPrefix) {
			errs = append(errs, "not a test database: "+db)
		} else if err := adminExec(dsn, `DROP DATABASE IF EXISTS `+pgx.Identifier{db}.Sanitize()+` WITH (FORCE)`); err != nil {
			errs = append(errs, err.Error())
		}
	}
	for _, dir := range dirs {
		if !strings.HasPrefix(filepath.Base(dir), e2eDirPrefix) {
			errs = append(errs, "not a test directory: "+dir)
		} else if err := os.RemoveAll(dir); err != nil {
			errs = append(errs, err.Error())
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

func adminExec(dsn, sql string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	_, err = conn.Exec(ctx, sql)
	return err
}

// e2eEnv is what the installs of one run share: the built binaries, the
// database server and the janitor.
type e2eEnv struct {
	repo, dir, dsn string
	timescale      bool

	mu   sync.Mutex
	tell io.Writer
}

func (e *e2eEnv) note(verb, arg string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	fmt.Fprintln(e.tell, verb, arg)
}

// newE2EEnv skips without a database server, and builds the four programs.
func newE2EEnv(t *testing.T) *e2eEnv {
	t.Helper()
	e := &e2eEnv{dsn: os.Getenv(e2eDSNEnv)}
	if e.dsn == "" {
		e.dsn = e2eDefaultDSN
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, e.dsn)
	if err != nil {
		t.Skipf("no Postgres to test on (set %s to an admin DSN): %v", e2eDSNEnv, err)
	}
	defer conn.Close(ctx)
	if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_available_extensions WHERE name = 'timescaledb')`).Scan(&e.timescale); err != nil {
		t.Fatal(err)
	}
	if e.repo, err = filepath.Abs("../.."); err != nil {
		t.Fatal(err)
	}
	if e.dir, err = os.MkdirTemp("", e2eDirPrefix); err != nil {
		t.Fatal(err)
	}
	e.startJanitor(t)
	e.note("dir", e.dir)

	var wg sync.WaitGroup
	for name, src := range map[string]string{"omni": "cmd/omni", "auth": "plugins/auth", "git": "plugins/git", "wiki": "plugins/wiki"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cmd := exec.Command("go", "build", "-o", filepath.Join(e.dir, "build", name), ".")
			cmd.Dir = filepath.Join(e.repo, src)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("build %s: %v\n%s", src, err, out)
			}
		}()
	}
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	return e
}

func (e *e2eEnv) startJanitor(t *testing.T) {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), e2eJanitorEnv+"="+e.dsn)
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // Ctrl-C is for the test, not for it
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	e.tell = in
	t.Cleanup(func() {
		_ = in.Close()
		if err := cmd.Wait(); err != nil {
			t.Errorf("cleaning up: %v", err)
		}
		if _, err := os.Stat(e.dir); !os.IsNotExist(err) {
			t.Errorf("%s is still there", e.dir)
		}
	})
}

// --- the schema ------------------------------------------------------------------

var (
	blockStart  = regexp.MustCompile(`^([a-z]+) ([A-Za-z_.*]+).*\{`)
	storageLine = regexp.MustCompile(`^(\s*)@storage\(backblaze,.*\)\s*$`)
)

// deriveSchema copies the shipped schema into dir with only what this machine
// lacks changed: file blocks keep their bytes on local disk, and, without
// TimescaleDB, the PluginHealth series is a plain table. It reports every
// changed line and fails on a change to any other block.
//
// The local storage gets a signing secret of the test's: without one it takes a
// new one at every schema reload, and refuses uploads until omni restarts.
func (e *e2eEnv) deriveSchema(t *testing.T, dir, files, base string) {
	t.Helper()
	secret := randomText()
	allowed := map[string]bool{"file Files": true, "file WebAppFiles": true}
	if !e.timescale {
		allowed["series PluginHealth"] = true
	}
	names, err := filepath.Glob(filepath.Join(e.repo, "schema", "*.dsl"))
	if err != nil || len(names) == 0 {
		t.Fatalf("no shipped schema: %v", err)
	}
	changed := map[string]bool{}
	for _, name := range names {
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		shipped := strings.Split(string(raw), "\n")
		derived := make([]string, len(shipped))
		block := ""
		for i, line := range shipped {
			if m := blockStart.FindStringSubmatch(line); m != nil {
				block = m[1] + " " + m[2]
			}
			derived[i] = line
			if m := storageLine.FindStringSubmatch(line); m != nil {
				b := strings.ToLower(strings.TrimPrefix(block, "file "))
				derived[i] = fmt.Sprintf("%s@storage(local, root=%s/%s, base_url=%s/_local/%s, secret=%s)", m[1], files, b, base, b, secret)
			}
			if block == "series PluginHealth" && !e.timescale {
				derived[i] = strings.Replace(derived[i], "series PluginHealth", "table PluginHealth", 1)
				derived[i] = strings.Replace(derived[i], "timestamptz time pk", "timestamptz pk", 1)
				if strings.TrimSpace(line) == "@retain(30d)" {
					derived[i] = ""
				}
			}
		}
		// Compared again from the two texts, so that this check does not depend
		// on the edits above.
		block = ""
		for i, line := range shipped {
			if m := blockStart.FindStringSubmatch(line); m != nil {
				block = m[1] + " " + m[2]
			}
			if derived[i] != line {
				changed[block] = true
				t.Logf("schema: %s: %s:%d\n\tshipped: %s\n\there:    %s", block, filepath.Base(name), i+1, strings.TrimSpace(line), strings.TrimSpace(derived[i]))
				if !allowed[block] {
					t.Fatalf("schema: %q differs from the shipped one", block)
				}
			}
			if line == "}" {
				block = ""
			}
		}
		if err := os.WriteFile(filepath.Join(dir, filepath.Base(name)), []byte(strings.Join(derived, "\n")), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for b := range allowed {
		if !changed[b] {
			t.Fatalf("schema: %q was expected to need a change and did not: the shipped schema has moved on", b)
		}
	}
	t.Logf("schema: TimescaleDB available: %v; blocks changed: %d; every other block is the shipped one", e.timescale, len(changed))
}

// --- one install --------------------------------------------------------------------

// install is one omni server with its plugins, repository and database.
type install struct {
	*e2eEnv
	t      *testing.T
	dir    string // its working directory, where its configuration is
	base   string // http://127.0.0.1:port
	port   string
	origin string // the content repository, bare
	db     string
	idp    *testIdP

	mu    sync.Mutex
	procs map[string]*proc
}

type proc struct {
	cmd  *exec.Cmd
	done chan struct{}
	log  string
	// stopped is set before the test stops it. A plugin that ends by itself, and
	// not cleanly, is started again after five seconds, as its systemd unit does.
	stopped atomic.Bool
}

func e2ePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	return port
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, text := range files {
		full := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func copyFile(t *testing.T, from, to string, mode os.FileMode) {
	t.Helper()
	raw, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, raw, mode); err != nil {
		t.Fatal(err)
	}
}

// newInstall lays out an install as the packages would, on an empty database,
// and starts nothing. pages are the content repository's files.
func (e *e2eEnv) newInstall(t *testing.T, pages map[string]string) *install {
	t.Helper()
	suffix := make([]byte, 5)
	_, _ = rand.Read(suffix)
	in := &install{e2eEnv: e, t: t, port: e2ePort(t), db: e2eDBPrefix + hex.EncodeToString(suffix), procs: map[string]*proc{}}
	in.base = "http://127.0.0.1:" + in.port
	in.dir = filepath.Join(e.dir, in.db)
	in.idp = newTestIdP(t)
	for _, d := range []string{"schema", "plugins.d", "configs", "home", "tmp", "bin"} {
		if err := os.MkdirAll(filepath.Join(in.dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	e.note("db", in.db)
	if err := adminExec(e.dsn, `CREATE DATABASE `+pgx.Identifier{in.db}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	e.deriveSchema(t, filepath.Join(in.dir, "schema"), filepath.Join(in.dir, "files"), in.base)

	copyFile(t, filepath.Join(e.dir, "build", "omni"), filepath.Join(in.dir, "bin", "omni"), 0o755)
	for _, name := range []string{"omni.ini", "auth-plugin.ini", "git-plugin.ini", "git-plugin.dev.ini", "wiki-plugin.ini"} {
		copyFile(t, filepath.Join(e.repo, "configs", name), filepath.Join(in.dir, "configs", name), 0o600)
	}
	for _, p := range []string{"auth", "git", "wiki"} {
		copyFile(t, filepath.Join(e.repo, "packaging", "plugins.d", p+".json"), filepath.Join(in.dir, "plugins.d", p+".json"), 0o600)
		in.installPlugin(p)
	}

	in.origin = filepath.Join(in.dir, "origin.git")
	work := filepath.Join(in.dir, "seed")
	writeFiles(t, work, pages)
	in.git(in.dir, "init", "-q", "--bare", "-b", "main", in.origin)
	in.git(work, "init", "-q", "-b", "main")
	in.git(work, "add", "-A")
	in.git(work, "-c", "user.name=Seed", "-c", "user.email=seed@example.test", "commit", "-q", "-m", "Seed")
	in.git(work, "push", "-q", in.origin, "main")

	cfg, err := pgx.ParseConfig(e.dsn)
	if err != nil {
		t.Fatal(err)
	}
	// The DSN carries the password, as the shipped development default does:
	// omni's one-shot commands and its event listener do not read PGPASSWORD.
	in.config(fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=disable", cfg.User, cfg.Password, cfg.Host, cfg.Port, in.db), "")
	writeFiles(t, filepath.Join(in.dir, "configs"), map[string]string{
		"auth-plugin.local.ini": "OMNI_ENDPOINT = " + in.base + "/query\nAUTH_DRIVERS = oidc\n" +
			`AUTH_OIDC_PROVIDERS = [{"name":"` + idpName + `","issuer_url":"` + in.idp.url + `","client_id":"` + idpClient + `"}]` + "\n",
		"auth-plugin.secrets":  "AUTH_OIDC_" + strings.ToUpper(idpName) + "_SECRET = " + in.idp.secret + "\n",
		"git-plugin.local.ini": "OMNI_ENDPOINT = " + in.base + "/query\nGIT_REPO_URL = " + in.origin + "\nGIT_REPO_DIR = " + filepath.Join(in.dir, "clone") + "\nGIT_PULL_INTERVAL = 1s\n",
		"wiki-plugin.local.ini": "OMNI_ENDPOINT = " + in.base + "/query\n" +
			"WIKI_BACKEND = git\nWIKI_SEARCH_REPO_ID = -\n",
	})
	t.Cleanup(func() {
		if t.Failed() {
			in.showLogs()
		}
		for name := range in.procs {
			in.stop(name, syscall.SIGTERM)
		}
	})
	return in
}

// installPlugin puts a plugin's program where it runs from, and nothing beside it,
// as its package does.
func (in *install) installPlugin(name string) {
	in.t.Helper()
	copyFile(in.t, filepath.Join(in.e2eEnv.dir, "build", name), filepath.Join(in.dir, "bin", name, name), 0o755)
}

// buildBefore puts an older wiki plugin in place: today's program with the
// fragment, grants and roles built in that are in testdata/wikie2e/before.
func (in *install) buildBefore() {
	in.t.Helper()
	before, err := filepath.Abs(filepath.Join("testdata", "wikie2e", "before"))
	if err != nil {
		in.t.Fatal(err)
	}
	src := filepath.Join(in.repo, "plugins", "wiki")
	replace := map[string]string{}
	for _, f := range []string{"wiki.dsl", "permissions.txt", "roles.txt"} {
		replace[filepath.Join(src, f)] = filepath.Join(before, f)
	}
	raw, err := json.Marshal(map[string]any{"Replace": replace})
	if err != nil {
		in.t.Fatal(err)
	}
	overlay := filepath.Join(in.dir, "before.json")
	writeFiles(in.t, in.dir, map[string]string{"before.json": string(raw)})
	cmd := exec.Command("go", "build", "-overlay", overlay, "-o", filepath.Join(in.dir, "bin", "wiki", "wiki"), ".")
	cmd.Dir = src
	if out, err := cmd.CombinedOutput(); err != nil {
		in.t.Fatalf("build the older wiki: %v\n%s", err, out)
	}
}

// config writes omni's own configuration and, when password is not "", its
// secrets file.
func (in *install) config(dsn, password string) {
	in.t.Helper()
	files := map[string]string{"configs/omni.local.ini": strings.Join([]string{
		"PORT = " + in.port, "BIND_ADDR = 127.0.0.1", "DATABASE_URL = " + dsn,
		"OMNI_SCHEMA_DIR = " + filepath.Join(in.dir, "schema"), "OMNI_PLUGINS_DIR = " + filepath.Join(in.dir, "plugins.d"),
		"OAUTH_REDIRECT_BASE = " + in.base, ""}, "\n")}
	if password != "" {
		files[".env"] = "PGPASSWORD = " + password + "\n"
	}
	writeFiles(in.t, in.dir, files)
	// What configs/omni.ini would otherwise set for a production machine.
	writeFiles(in.t, in.dir, map[string]string{"configs/omni.dev.ini": "OMNI_APPS_DIR = " + filepath.Join(in.dir, "apps") + "\nOMNI_WEBAPP_DIR =\nTLS_CERT_FILE =\nTLS_KEY_FILE =\nHTTPS_PORT =\n"})
}

// environ is all the environment a process of the install gets: a home of its
// own and nobody's git settings.
func (in *install) environ() []string {
	return []string{"PATH=" + os.Getenv("PATH"), "HOME=" + filepath.Join(in.dir, "home"), "TMPDIR=" + filepath.Join(in.dir, "tmp"),
		"GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "LANG=en_US.UTF-8"}
}

func (in *install) git(dir string, args ...string) string {
	in.t.Helper()
	out, err := in.tryGit(dir, args...)
	if err != nil {
		in.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func (in *install) tryGit(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Env = dir, in.environ()
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// sql changes the install's database behind omni's back, for what only time does.
func (in *install) sql(t *testing.T, stmt string, args ...any) {
	t.Helper()
	cfg, err := pgx.ParseConfig(in.dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Database = in.db
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, stmt, args...); err != nil {
		t.Fatal(err)
	}
}

// speak has the wiki plugin start again with language folders (WIKI_LANGUAGE_FOLDERS).
func (in *install) speak(languages string) error {
	in.t.Helper()
	conf := filepath.Join(in.dir, "configs", "wiki-plugin.local.ini")
	raw, err := os.ReadFile(conf)
	if err != nil {
		return err
	}
	if err := os.WriteFile(conf, append(raw, "WIKI_LANGUAGE_FOLDERS = "+languages+"\n"...), 0o600); err != nil {
		return err
	}
	in.stop("wiki", syscall.SIGTERM)
	_, err = in.launch("wiki")
	return err
}

// pushPast commits text at path to the published branch without omni, as somebody
// working in the repository does.
func (in *install) pushPast(path, text string) {
	in.t.Helper()
	work := filepath.Join(in.dir, "seed")
	in.git(work, "pull", "-q", "--ff-only", in.origin, "main")
	writeFiles(in.t, work, map[string]string{path: text})
	in.git(work, "add", "-A")
	in.git(work, "-c", "user.name=Seed", "-c", "user.email=seed@example.test", "commit", "-q", "-m", "Past omni")
	in.git(work, "push", "-q", in.origin, "main")
}

// omni runs one of omni's operator commands to its end.
func (in *install) omni(args ...string) string {
	in.t.Helper()
	out, err := in.tryOmni(args...)
	if err != nil {
		in.t.Fatalf("omni %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func (in *install) tryOmni(args ...string) (string, error) { return in.tryOmniWith(nil, args...) }

// tryOmniWith is tryOmni with env added to the environment.
func (in *install) tryOmniWith(env []string, args ...string) (string, error) {
	cmd := exec.Command(filepath.Join(in.dir, "bin", "omni"), args...)
	cmd.Dir, cmd.Env = in.dir, append(in.environ(), env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// lastLine is where omni's commands print a key.
func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

func (in *install) start(name string) *proc {
	in.t.Helper()
	p, err := in.launch(name)
	if err != nil {
		in.t.Fatal(err)
	}
	return p
}

func (in *install) launch(name string) (*proc, error) {
	bin, args := filepath.Join(in.dir, "bin", name, name), []string{"--endpoint=" + in.base + "/query"}
	if name == "omni" {
		bin, args = filepath.Join(in.dir, "bin", "omni"), nil
	}
	p := &proc{cmd: exec.Command(bin, args...), done: make(chan struct{}), log: filepath.Join(in.dir, name+".log")}
	out, err := os.OpenFile(p.log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	defer out.Close()
	p.cmd.Dir, p.cmd.Env, p.cmd.Stdout, p.cmd.Stderr = in.dir, in.environ(), out, out
	p.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := p.cmd.Start(); err != nil {
		return nil, err
	}
	pid := strconv.Itoa(p.cmd.Process.Pid)
	in.note("pid", pid)
	in.mu.Lock()
	in.procs[name] = p
	in.mu.Unlock()
	go func() {
		err := p.cmd.Wait()
		in.note("gone", pid)
		close(p.done)
		if name == "omni" || err == nil || p.stopped.Load() {
			return
		}
		time.Sleep(5 * time.Second)
		if !p.stopped.Load() {
			_, _ = in.launch(name)
		}
	}()
	return p, nil
}

func (in *install) stop(name string, sig syscall.Signal) {
	in.t.Helper()
	in.mu.Lock()
	p := in.procs[name]
	in.mu.Unlock()
	if p == nil {
		return
	}
	p.stopped.Store(true)
	_ = p.cmd.Process.Signal(sig)
	select {
	case <-p.done:
	case <-time.After(10 * time.Second):
		in.t.Errorf("%s did not stop on %v", name, sig)
		_ = p.cmd.Process.Kill()
		<-p.done
	}
}

// startServer starts omni and waits until it answers.
func (in *install) startServer() {
	in.t.Helper()
	p := in.start("omni")
	in.eventually("omni answers", 60*time.Second, func() error {
		select {
		case <-p.done:
			in.t.Fatalf("omni stopped:\n%s", tail(p.log, 30))
		default:
		}
		res, err := http.Get(in.base + "/metrics")
		if err != nil {
			return err
		}
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return fmt.Errorf("status %d", res.StatusCode)
		}
		return nil
	})
}

// run runs f as a subtest that the install's own failures belong to.
func (in *install) run(t *testing.T, name string, f func(*testing.T)) bool {
	t.Helper()
	return t.Run(name, func(t *testing.T) {
		outer := in.t
		in.t = t
		defer func() { in.t = outer }()
		f(t)
	})
}

func (in *install) eventually(what string, limit time.Duration, ok func() error) {
	in.t.Helper()
	var err error
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if err = ok(); err == nil {
			return
		}
	}
	in.t.Fatalf("%s: not within %v: %v", what, limit, err)
}

func tail(path string, n int) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err.Error()
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}

func (in *install) showLogs() {
	for name, p := range in.procs {
		in.t.Logf("--- %s.log\n%s", name, tail(p.log, 25))
	}
}
