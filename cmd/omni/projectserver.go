package main

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/inischema"
)

// `omni project-server init` is the missing half of new-project setup:
// the designer scaffolds the GUI, this provisions its dev server. Given
// a project directory it creates the database, picks a port, merges
// PORT and a password-free DATABASE_URL into the project's
// configs/omni.local.ini (configuration) and PGPASSWORD plus the
// file-storage secrets into its .env (secrets) — adding, never
// overwriting — records configs/server.json when absent, and registers
// the directory for `omni dev --all`. Re-running verifies and repairs
// instead of duplicating, so it is safe to run on every project open; on
// a project from before the split it moves the .env's PORT/DATABASE_URL
// into the ini.
//
//	omni project-server init <dir> [--port N] [--db name] [--admin-url URL]
//
// --admin-url defaults to OMNI_PGADMIN_URL in the checkout's secrets
// file (.env; a credentialed DSN is a secret), then the dev-setup.sh
// convention (postgres/postgres on localhost). Dev only: it creates
// databases and claims localhost ports, which is never what a shared
// box wants — production servers are appliances, not project dirs.
func runProjectServer(args []string) {
	if len(args) < 1 || args[0] != "init" {
		fmt.Fprintln(os.Stderr, "usage: omni project-server init <dir> [--port N] [--db name] [--admin-url URL]")
		os.Exit(2)
	}
	cfg, err := parseProjectServerInit(args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "project-server:", err)
		os.Exit(2)
	}
	if err := initProjectServer(context.Background(), cfg); err != nil {
		fmt.Fprintln(os.Stderr, "project-server:", err)
		os.Exit(1)
	}
}

type projectServerConfig struct {
	dir      string
	port     int // 0 = probe
	db       string
	adminURL string
}

func parseProjectServerInit(args []string) (projectServerConfig, error) {
	cfg := projectServerConfig{}
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--port" && i+1 < len(args):
			i++
			n, err := strconv.Atoi(args[i])
			if err != nil || n < 1 || n > 65535 {
				return cfg, fmt.Errorf("bad --port %q", args[i])
			}
			cfg.port = n
		case strings.HasPrefix(a, "--port="):
			n, err := strconv.Atoi(strings.TrimPrefix(a, "--port="))
			if err != nil || n < 1 || n > 65535 {
				return cfg, fmt.Errorf("bad --port %q", a)
			}
			cfg.port = n
		case a == "--db" && i+1 < len(args):
			i++
			cfg.db = args[i]
		case strings.HasPrefix(a, "--db="):
			cfg.db = strings.TrimPrefix(a, "--db=")
		case a == "--admin-url" && i+1 < len(args):
			i++
			cfg.adminURL = args[i]
		case strings.HasPrefix(a, "--admin-url="):
			cfg.adminURL = strings.TrimPrefix(a, "--admin-url=")
		case strings.HasPrefix(a, "--"):
			return cfg, fmt.Errorf("unknown flag %q", a)
		default:
			if cfg.dir != "" {
				return cfg, fmt.Errorf("one project directory, got %q and %q", cfg.dir, a)
			}
			cfg.dir = a
		}
	}
	if cfg.dir == "" {
		return cfg, fmt.Errorf("a project directory is required")
	}
	return cfg, nil
}

// defaultPgAdminURL is the admin DSN when --admin-url is absent: the
// checkout secrets file's OMNI_PGADMIN_URL (CI, custom ports; a
// credentialed DSN is a secret, so it lives there, never in an ini), else
// the dev-setup.sh convention — local Postgres with the bootstrap
// superuser.
func defaultPgAdminURL(checkout map[string]string) string {
	if u := strings.TrimSpace(checkout["OMNI_PGADMIN_URL"]); u != "" {
		return u
	}
	return "postgres://postgres:postgres@localhost:5432/postgres?sslmode=disable"
}

// freePort claims no port — it probes sequentially from 8080 for one it
// can bind, then releases it. TOCTOU is accepted: this is a dev
// convenience, and the loser of a race fails loudly on listen.
func freePort() (int, error) {
	for port := 8080; port < 8100; port++ {
		l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
		if err != nil {
			continue
		}
		_ = l.Close()
		return port, nil
	}
	return 0, fmt.Errorf("no free port in 8080-8099 (pass --port)")
}

// databaseURLFor derives the project's DATABASE_URL from the admin URL
// by swapping the database path — same host, user, and query as the
// connection that just proved it can create databases.
func databaseURLFor(adminURL, db string) (string, error) {
	u, err := url.Parse(adminURL)
	if err != nil {
		return "", fmt.Errorf("parse admin URL: %w", err)
	}
	u.Path = "/" + db
	return u.String(), nil
}

// ensureDatabase creates db (with ltree) when absent. The name is
// slug-safe by construction, so interpolation is injection-free.
func ensureDatabase(ctx context.Context, adminURL, db string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, adminURL)
	if err != nil {
		return fmt.Errorf("admin pool: %w", err)
	}
	defer pool.Close()
	var exists bool
	if err := pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname = $1)`, db).Scan(&exists); err != nil {
		return fmt.Errorf("database lookup: %w", err)
	}
	if !exists {
		if _, err := pool.Exec(ctx, `CREATE DATABASE "`+db+`"`); err != nil {
			return fmt.Errorf("create database %s: %w", db, err)
		}
	}
	dbURL, err := databaseURLFor(adminURL, db)
	if err != nil {
		return err
	}
	dpool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		return fmt.Errorf("project pool: %w", err)
	}
	defer dpool.Close()
	if _, err := dpool.Exec(ctx, `CREATE EXTENSION IF NOT EXISTS ltree`); err != nil {
		return fmt.Errorf("ltree extension: %w", err)
	}
	return nil
}

// dsnDatabase is the database a URL-form DSN names, or "" when it names
// none or does not parse.
func dsnDatabase(dsn string) string {
	u, err := url.Parse(dsn)
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(u.Path, "/")
}

// splitDSNPassword separates a DSN's password (a secret, bound for .env
// as PGPASSWORD) from the rest (configuration, bound for the ini). A DSN
// without a password, or one that does not parse, comes back unchanged
// with an empty password.
func splitDSNPassword(dsn string) (bare, password string) {
	u, err := url.Parse(dsn)
	if err != nil || u.User == nil {
		return dsn, ""
	}
	pw, ok := u.User.Password()
	if !ok {
		return dsn, ""
	}
	u.User = url.User(u.User.Username())
	return u.String(), pw
}

// mergeIniFile adds missing `KEY = value` lines to an ini file, the same
// add-only contract as mergeEnvFile.
func mergeIniFile(path string, add map[string]string) error {
	return mergeKeyFile(path, add, "%s = %s\n")
}

// mergeEnvFile adds missing KEY=value lines to path, preserving
// everything already there (comments, order, explicit values). A missing
// file is created with just the additions.
func mergeEnvFile(path string, add map[string]string) error {
	return mergeKeyFile(path, add, "%s=%s\n")
}

// mergeKeyFile is the shared core: lines render through format, keys
// already present are skipped, and the file's existing bytes are kept.
func mergeKeyFile(path string, add map[string]string, format string) error {
	raw, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	have := parseEnv(string(raw))
	var keys []string
	for k := range add {
		if _, ok := have[k]; !ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var extra strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&extra, format, k, add[k])
	}
	if extra.Len() == 0 {
		return nil
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	needsNL := len(raw) > 0 && raw[len(raw)-1] != '\n'
	if needsNL {
		if _, err := f.WriteString("\n"); err != nil {
			return err
		}
	}
	_, err = f.WriteString(extra.String())
	return err
}

// projectRegistryPath is where this platform registers projects:
// ~/.config/omni/projects. Writes always go here; reads merge every
// candidate (see registrySearchPaths), so it does not matter which shell
// ran `init`.
func projectRegistryPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "omni", "projects")
}

// registrySearchPaths returns every workspace file discovery merges, in
// priority order: this platform's home file first, then — under WSL —
// any Windows-home files: `init` may have run from PowerShell while
// `dev` runs here, and both belong to the same developer. A missing
// file is an empty workspace, not an error.
func registrySearchPaths() []string {
	var paths []string
	if h, err := os.UserHomeDir(); err == nil {
		paths = append(paths, filepath.Join(h, ".config", "omni", "projects"))
	}
	paths = append(paths, wslWindowsRegistries()...)
	seen := map[string]bool{}
	out := paths[:0]
	for _, p := range paths {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

// wslMountRoot is where WSL mounts the Windows drives; a variable so tests
// can supply a fake tree.
var wslMountRoot = "/mnt"

// wslWindowsRegistries finds Windows-home workspace files from inside
// WSL (standard /mnt/<drive>/Users/<name> mounts). Empty outside WSL;
// unreadable matches are filtered by the read, not here.
func wslWindowsRegistries() []string {
	if !isWSL() {
		return nil
	}
	matches, err := filepath.Glob(filepath.Join(wslMountRoot, "[c-z]", "Users", "*", ".config", "omni", "projects"))
	if err != nil {
		return nil
	}
	var out []string
	for _, m := range matches {
		if _, serr := os.Stat(m); serr == nil {
			out = append(out, m)
		}
	}
	return out
}

// registryProjectsAll merges every workspace file: one directory per
// line, first-seen order, duplicates dropped.
func registryProjectsAll() []string {
	var out []string
	seen := map[string]bool{}
	for _, path := range registrySearchPaths() {
		for _, d := range registryProjects(path) {
			if !seen[d] {
				seen[d] = true
				out = append(out, d)
			}
		}
	}
	return out
}

// registryProjects reads the workspace file: one directory per line,
// # comments and blanks skipped. A missing file is an empty workspace,
// not an error.
func registryProjects(path string) []string {
	if path == "" {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, line)
	}
	return out
}

// registerProject appends dir to the workspace file when absent.
// Comparison is by directory (parsed past any `name |` alias, and
// across the Windows/WSL path forms), so re-registering from the other
// shell never duplicates the entry.
func registerProject(path, dir string) error {
	if path == "" {
		return fmt.Errorf("no home directory for the project registry")
	}
	want := normalizeProjectDir(dir)
	for _, line := range registryProjects(path) {
		_, d := parseProjectEntry(line)
		if d == dir || normalizeProjectDir(d) == want {
			return nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(dir + "\n")
	return err
}

// writeServerJSON records the query URL when the project has no binding
// yet. An existing server.json always wins — the operator may point the
// project at a shared server instead of its dev one.
func writeServerJSON(dir, serverURL string) (bool, error) {
	path := filepath.Join(dir, "configs", "server.json")
	if _, err := os.Stat(path); err == nil {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Join(dir, "configs"), 0o755); err != nil {
		return false, err
	}
	raw := `{"serverURL": "` + serverURL + `"}` + "\n"
	if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
		return false, err
	}
	return true, nil
}

// projectServerSecrets are the server-required secrets init propagates
// into the project's .env so a supervised server boots with no extra
// step. engine.New is fatal without file-storage credentials, so a
// project server without these can never come up — unlike PORT, there
// is no probing a default. JWT/admin credentials are deliberately NOT
// here: the server generates and stores those in its own database.
var projectServerSecrets = []string{"B2_KEY_ID", "B2_APP_KEY"}

// checkoutSecrets reads the omni checkout's development secrets file
// (.env in --dev-repo-dir, else the working directory) — the file the
// server itself loads at boot. A missing file is no secrets.
func checkoutSecrets() map[string]string {
	raw, err := os.ReadFile(filepath.Join(supervisorRepoDir(), ".env"))
	if err != nil {
		return map[string]string{}
	}
	return parseEnv(string(raw))
}

// collectSecrets picks the project server's required secrets out of the
// checkout secrets file: secrets come from the secrets file only, never
// from the caller's shell. Missing keys are simply absent — the caller
// warns, init never invents credentials.
func collectSecrets(checkout map[string]string) map[string]string {
	out := map[string]string{}
	for _, k := range projectServerSecrets {
		if v := strings.TrimSpace(checkout[k]); v != "" {
			out[k] = v
		}
	}
	return out
}

// initProjectServer provisions the dev server for one project directory:
// database, port, .env merge, server.json, registry. Every step is
// repair-on-rerun — nothing is overwritten, nothing is duplicated.
func initProjectServer(ctx context.Context, cfg projectServerConfig) error {
	dir := filepath.Clean(cfg.dir)
	slug, err := inischema.ProjectSlug(filepath.Base(dir))
	if err != nil {
		return err
	}
	checkout := checkoutSecrets()
	adminURL := cfg.adminURL
	if adminURL == "" {
		adminURL = defaultPgAdminURL(checkout)
	}
	// The project's own DATABASE_URL wins over a derived one: its ini, or
	// — on a project from before the config/secret split — its .env, whose
	// value then seeds the ini. The database it names is the one to ensure.
	dbURL := projectIniValue(dir, "DATABASE_URL")
	if dbURL == "" {
		dbURL = projectEnvValue(dir, "DATABASE_URL")
	}
	db := cfg.db
	if db == "" && dbURL != "" {
		db = dsnDatabase(dbURL)
	}
	if db == "" {
		db = "omni_" + slug
	}
	if err := ensureDatabase(ctx, adminURL, db); err != nil {
		return err
	}
	if dbURL == "" {
		if dbURL, err = databaseURLFor(adminURL, db); err != nil {
			return err
		}
	}
	dsn, password := splitDSNPassword(dbURL)

	port := cfg.port
	for _, pinned := range []string{projectIniValue(dir, "PORT"), projectEnvValue(dir, "PORT")} {
		if port != 0 || pinned == "" {
			continue
		}
		if n, nerr := strconv.Atoi(pinned); nerr == nil && n >= 1 && n <= 65535 {
			port = n
		}
	}
	if port == 0 {
		if port, err = freePort(); err != nil {
			return err
		}
	}

	if err := os.MkdirAll(filepath.Join(dir, "configs"), 0o755); err != nil {
		return err
	}
	if err := mergeIniFile(projectIniPath(dir), map[string]string{
		"PORT": strconv.Itoa(port), "DATABASE_URL": dsn,
	}); err != nil {
		return fmt.Errorf("merge %s: %w", projectIniPath(dir), err)
	}
	secrets := collectSecrets(checkout)
	if password != "" {
		secrets["PGPASSWORD"] = password
	}
	if err := mergeEnvFile(filepath.Join(dir, ".env"), secrets); err != nil {
		return fmt.Errorf("merge .env: %w", err)
	}
	for _, k := range []string{"PORT", "DATABASE_URL"} {
		if projectEnvValue(dir, k) != "" {
			fmt.Printf("  note: %s in %s is ignored now (configuration lives in %s) — delete the line\n",
				k, filepath.Join(dir, ".env"), projectIniPath(dir))
		}
	}
	// A server without file-storage credentials cannot boot
	// (engine.New is fatal) — say so now, with the fix, rather than
	// failing later at first `dev --all`.
	if raw, rerr := os.ReadFile(filepath.Join(dir, ".env")); rerr == nil {
		have := parseEnv(string(raw))
		var missing []string
		for _, k := range projectServerSecrets {
			if strings.TrimSpace(have[k]) == "" {
				missing = append(missing, k)
			}
		}
		if len(missing) > 0 {
			fmt.Printf("  warning: no %s in the checkout .env —",
				strings.Join(missing, ", "))
			fmt.Printf(" the server needs file-storage credentials to boot;")
			fmt.Printf(" add them to %s and re-run, or to %s\n", filepath.Join(supervisorRepoDir(), ".env"), filepath.Join(dir, ".env"))
		}
	}
	serverURL := "http://127.0.0.1:" + strconv.Itoa(port) + "/query"
	wroteJSON, err := writeServerJSON(dir, serverURL)
	if err != nil {
		return fmt.Errorf("server.json: %w", err)
	}
	regPath := projectRegistryPath()
	if err := registerProject(regPath, dir); err != nil {
		return fmt.Errorf("registry: %w", err)
	}

	fmt.Printf("project server ready: %s\n", dir)
	fmt.Printf("  database: %s\n", db)
	fmt.Printf("  PORT=%d (%s)\n", port, projectIniPath(dir))
	fmt.Printf("  serverURL=%s\n", serverURL)
	if !wroteJSON {
		fmt.Printf("  configs/server.json kept (already bound)\n")
	}
	fmt.Printf("  registered in %s\n", regPath)
	return nil
}
