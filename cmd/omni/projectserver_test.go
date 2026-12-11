package main

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/platform"
)

func TestParseProjectServerInit(t *testing.T) {
	cfg, err := parseProjectServerInit([]string{"../codega", "--port", "8081", "--db", "custom", "--admin-url", "postgres://x"})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if cfg.dir != "../codega" || cfg.port != 8081 || cfg.db != "custom" || cfg.adminURL != "postgres://x" {
		t.Errorf("config = %+v", cfg)
	}
	if _, err := parseProjectServerInit(nil); err == nil {
		t.Error("missing dir should fail")
	}
	if _, err := parseProjectServerInit([]string{"a", "b"}); err == nil {
		t.Error("two dirs should fail")
	}
	if _, err := parseProjectServerInit([]string{"a", "--port", "banana"}); err == nil {
		t.Error("bad port should fail")
	}
	if _, err := parseProjectServerInit([]string{"a", "--frobnicate"}); err == nil {
		t.Error("unknown flag should fail")
	}
}

func TestDatabaseURLFor(t *testing.T) {
	got, err := databaseURLFor("postgres://postgres:postgres@localhost:5432/postgres?sslmode=disable", "omni_codega")
	if err != nil {
		t.Fatalf("databaseURLFor: %v", err)
	}
	want := "postgres://postgres:postgres@localhost:5432/omni_codega?sslmode=disable"
	if got != want {
		t.Errorf("url = %q, want %q", got, want)
	}
}

// TestMergeEnvFile_AddsOnlyMissing: comments, order, and explicit values
// survive; only absent keys are appended.
func TestMergeEnvFile_AddsOnlyMissing(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	before := "# project env\nPORT=8099\nCUSTOM=keep\n"
	if err := os.WriteFile(path, []byte(before), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := mergeEnvFile(path, map[string]string{
		"PORT":         "8081",
		"DATABASE_URL": "postgres:///omni_x",
	}); err != nil {
		t.Fatalf("merge: %v", err)
	}
	raw, _ := os.ReadFile(path)
	got := string(raw)
	if !strings.HasPrefix(got, before) {
		t.Errorf("existing content rewritten:\n%s", got)
	}
	if strings.Contains(got, "PORT=8081") {
		t.Error("explicit PORT overwritten")
	}
	if !strings.Contains(got, "DATABASE_URL=postgres:///omni_x") {
		t.Errorf("DATABASE_URL not appended:\n%s", got)
	}

	// Missing file is created with just the additions.
	fresh := filepath.Join(t.TempDir(), ".env")
	if err := mergeEnvFile(fresh, map[string]string{"PORT": "8080"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if raw, _ := os.ReadFile(fresh); string(raw) != "PORT=8080\n" {
		t.Errorf("fresh file = %q", raw)
	}

	// Nothing missing is a no-op (byte-identical, no trailing newline added).
	if err := mergeEnvFile(path, map[string]string{"PORT": "1"}); err != nil {
		t.Fatalf("noop: %v", err)
	}
	after, _ := os.ReadFile(path)
	if string(after) != got {
		t.Errorf("noop merge rewrote the file:\n%s", after)
	}
}

func TestProjectRegistry_RoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "projects")
	if got := registryProjects(path); len(got) != 0 {
		t.Errorf("missing registry = %v, want empty", got)
	}
	for _, d := range []string{"/tmp/a", "/tmp/b", "/tmp/a"} {
		if err := registerProject(path, d); err != nil {
			t.Fatalf("register %s: %v", d, err)
		}
	}
	// Comments and blanks are tolerated on read.
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	_, _ = f.WriteString("\n# scratch\n")
	_ = f.Close()
	if got := registryProjects(path); len(got) != 2 || got[0] != "/tmp/a" || got[1] != "/tmp/b" {
		t.Errorf("registry = %v", got)
	}
}

// TestRegistryProjectsAll_Dedupes: one directory per line across files,
// first-seen order, duplicates dropped. (Multi-file merging across
// Windows/WSL homes is the same loop; here the home file carries a
// duplicated entry.)
func TestRegistryProjectsAll_Dedupes(t *testing.T) {
	t.Setenv("USERPROFILE", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	// WSL detection is real now: keep a developer's Windows-home registry
	// under /mnt out of the merge.
	oldMnt := wslMountRoot
	t.Cleanup(func() { wslMountRoot = oldMnt })
	wslMountRoot = t.TempDir()
	path := projectRegistryPath()
	for _, d := range []string{"/tmp/a", "/tmp/b", "/tmp/a"} {
		if err := registerProject(path, d); err != nil {
			t.Fatal(err)
		}
	}
	if got := registryProjectsAll(); len(got) != 2 || got[0] != "/tmp/a" || got[1] != "/tmp/b" {
		t.Errorf("merged = %v", got)
	}
}

// TestRegisterProject_AliasDedupe: an aliased line counts as the same
// directory — re-registering from either shell never duplicates.
func TestRegisterProject_AliasDedupe(t *testing.T) {
	path := filepath.Join(t.TempDir(), "projects")
	if err := os.WriteFile(path, []byte("garnish | /tmp/omni\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := registerProject(path, "/tmp/omni"); err != nil {
		t.Fatalf("register: %v", err)
	}
	raw, _ := os.ReadFile(path)
	if strings.Count(string(raw), "/tmp/omni") != 1 {
		t.Errorf("registry duplicated:\n%s", raw)
	}
}

func TestWriteServerJSON_KeepsExistingBinding(t *testing.T) {
	dir := t.TempDir()
	wrote, err := writeServerJSON(dir, "http://127.0.0.1:8081/query")
	if err != nil || !wrote {
		t.Fatalf("first write = (%v, %v), want (true, nil)", wrote, err)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "configs", "server.json"))
	if !strings.Contains(string(raw), "8081") {
		t.Errorf("server.json = %s", raw)
	}
	wrote, err = writeServerJSON(dir, "http://127.0.0.1:8099/query")
	if err != nil || wrote {
		t.Fatalf("second write = (%v, %v), want (false, nil)", wrote, err)
	}
	raw, _ = os.ReadFile(filepath.Join(dir, "configs", "server.json"))
	if strings.Contains(string(raw), "8099") {
		t.Errorf("existing binding overwritten: %s", raw)
	}
}

// TestCollectSecrets_FromTheCheckoutSecretsFileOnly: the checkout .env is
// the one source; the caller's shell is never consulted, and missing keys
// are absent (never invented).
func TestCollectSecrets_FromTheCheckoutSecretsFileOnly(t *testing.T) {
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, ".env"),
		[]byte("B2_KEY_ID=file-key\nB2_APP_KEY=file-secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	setLaunchRepo(t, repo)
	t.Setenv("B2_KEY_ID", "env-key")

	if got := collectSecrets(checkoutSecrets()); got["B2_KEY_ID"] != "file-key" || got["B2_APP_KEY"] != "file-secret" {
		t.Errorf("secrets = %v, want the checkout .env values with the shell ignored", got)
	}
}

// TestCollectSecrets_MissingIsAbsent: no checkout .env — the caller warns,
// init proceeds without credentials, whatever the shell exports.
func TestCollectSecrets_MissingIsAbsent(t *testing.T) {
	setLaunchRepo(t, t.TempDir())
	t.Setenv("B2_KEY_ID", "env-key")
	t.Setenv("B2_APP_KEY", "env-secret")
	if got := collectSecrets(checkoutSecrets()); len(got) != 0 {
		t.Errorf("secrets = %v, want none", got)
	}
}

// TestDefaultPgAdminURL_FromTheCheckoutSecretsFile: OMNI_PGADMIN_URL is a
// credentialed DSN, so it comes from the checkout secrets file; the shell
// does not move it, and absent it the dev-setup.sh convention stands.
func TestDefaultPgAdminURL_FromTheCheckoutSecretsFile(t *testing.T) {
	const conv = "postgres://postgres:postgres@localhost:5432/postgres?sslmode=disable"
	t.Setenv("OMNI_PGADMIN_URL", "postgres://env@elsewhere/postgres")
	if got := defaultPgAdminURL(map[string]string{}); got != conv {
		t.Errorf("no secrets file entry: got %q, want the dev convention", got)
	}
	want := "postgres://admin:pw@db:5433/postgres"
	if got := defaultPgAdminURL(map[string]string{"OMNI_PGADMIN_URL": " " + want + " "}); got != want {
		t.Errorf("secrets file entry: got %q, want %q", got, want)
	}
}

// setLaunchRepo points this process's --dev-repo-dir at repo for one test.
func setLaunchRepo(t *testing.T, repo string) {
	t.Helper()
	saved := launch
	launch.RepoDir = repo
	t.Cleanup(func() { launch = saved })
}

// TestDevProjectPort_PinnedWinsOtherwiseAssigned: a PORT in the project's
// ini overlay is a deliberate pin; otherwise the launcher assigns in
// order. A .env PORT is configuration in the wrong home and pins nothing.
func TestDevProjectPort_PinnedWinsOtherwiseAssigned(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("PORT=8099\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := devProjectPort(dir, 8083); got != "8083" {
		t.Errorf("unpinned port = %q, want fallback 8083 (.env is not config)", got)
	}
	if err := os.MkdirAll(filepath.Join(dir, "configs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(projectIniPath(dir), []byte("; c\nPORT = 8091\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := devProjectPort(dir, 8083); got != "8091" {
		t.Errorf("pinned port = %q, want 8091", got)
	}
}

// TestSplitDSNPassword: the password leaves for .env, the rest stays a
// DSN; passwordless and unparseable input pass through.
func TestSplitDSNPassword(t *testing.T) {
	bare, pw := splitDSNPassword("postgres://postgres:s3cret@localhost:5432/omni_codega?sslmode=disable")
	if bare != "postgres://postgres@localhost:5432/omni_codega?sslmode=disable" || pw != "s3cret" {
		t.Errorf("split = (%q, %q)", bare, pw)
	}
	for _, dsn := range []string{"postgres:///omni?host=/var/run/postgresql&user=omni-app", "postgres://u@h/db", "not a url %%"} {
		if bare, pw := splitDSNPassword(dsn); bare != dsn || pw != "" {
			t.Errorf("split(%q) = (%q, %q), want unchanged", dsn, bare, pw)
		}
	}
}

func TestFreePort_Bindable(t *testing.T) {
	port, err := freePort()
	if err != nil {
		t.Fatalf("freePort: %v", err)
	}
	if port < 8080 || port > 8099 {
		t.Errorf("port = %d, want 8080-8099", port)
	}
}

// testAdminURL gates the live-Postgres tests on an explicit admin URL,
// the same convention as CODEGEN_TEST_DATABASE_URL: unset means skip,
// never fail.
func testAdminURL(t *testing.T) string {
	t.Helper()
	u := strings.TrimSpace(os.Getenv("OMNI_TEST_PGADMIN_URL"))
	if u == "" {
		t.Skip("OMNI_TEST_PGADMIN_URL not set — live Postgres test skipped")
	}
	return u
}

func TestEnsureDatabase_Idempotent(t *testing.T) {
	adminURL := testAdminURL(t)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if err := ensureDatabase(ctx, adminURL, "omni_projectserver_test"); err != nil {
			t.Fatalf("ensure (pass %d): %v", i, err)
		}
	}
}

func TestInitProjectServer_EndToEnd(t *testing.T) {
	adminURL := testAdminURL(t)
	dir := filepath.Join(t.TempDir(), "codega")
	if err := os.MkdirAll(filepath.Join(dir, "configs"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("USERPROFILE", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	reg := projectRegistryPath()
	cfg := projectServerConfig{dir: dir, adminURL: adminURL}
	if err := initProjectServer(context.Background(), cfg); err != nil {
		t.Fatalf("init: %v", err)
	}
	port, err := strconv.Atoi(projectIniValue(dir, "PORT"))
	if err != nil || port < 8080 {
		t.Errorf("ini PORT = %q", projectIniValue(dir, "PORT"))
	}
	dsn := projectIniValue(dir, "DATABASE_URL")
	if !strings.Contains(dsn, "omni_codega") {
		t.Errorf("ini DATABASE_URL = %q, want the project database", dsn)
	}
	if _, pw := splitDSNPassword(dsn); pw != "" {
		t.Errorf("ini DATABASE_URL carries a password: the secret belongs in .env")
	}
	if _, adminPW := splitDSNPassword(adminURL); adminPW != "" && projectEnvValue(dir, "PGPASSWORD") != adminPW {
		t.Errorf(".env PGPASSWORD missing: the stripped password must land as a secret")
	}
	if projectEnvValue(dir, "PORT") != "" || projectEnvValue(dir, "DATABASE_URL") != "" {
		t.Errorf(".env carries configuration")
	}
	raw, err := os.ReadFile(filepath.Join(dir, "configs", "server.json"))
	if err != nil || !strings.Contains(string(raw), strconv.Itoa(port)) {
		t.Errorf("server.json = %s, err = %v", raw, err)
	}
	if got := registryProjects(reg); len(got) != 1 || got[0] != dir {
		t.Errorf("registry = %v", got)
	}
	// Second run repairs nothing and duplicates nothing.
	if err := initProjectServer(context.Background(), cfg); err != nil {
		t.Fatalf("re-init: %v", err)
	}
	if got := registryProjects(reg); len(got) != 1 {
		t.Errorf("re-init duplicated registry: %v", got)
	}
}

// TestInitProjectServer_MigratesLegacyEnv: a project from before the
// config/secret split keeps its own database and port — they move from
// .env into the ini (password split off as PGPASSWORD), and no stray
// omni_<dirname> database is created beside the one it names.
func TestInitProjectServer_MigratesLegacyEnv(t *testing.T) {
	adminURL := testAdminURL(t)
	dir := filepath.Join(t.TempDir(), "legacyproj")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	legacy, err := databaseURLFor(adminURL, "omni_legacy_named")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if pool, err := pgxpool.New(context.Background(), adminURL); err == nil {
			_, _ = pool.Exec(context.Background(), `DROP DATABASE IF EXISTS omni_legacy_named`)
			pool.Close()
		}
	})
	if err := os.WriteFile(filepath.Join(dir, ".env"),
		[]byte("PORT=8097\nDATABASE_URL="+legacy+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("USERPROFILE", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	if err := initProjectServer(context.Background(), projectServerConfig{dir: dir, adminURL: adminURL}); err != nil {
		t.Fatalf("init: %v", err)
	}
	if got := projectIniValue(dir, "PORT"); got != "8097" {
		t.Errorf("ini PORT = %q, want the .env's 8097", got)
	}
	bare, pw := splitDSNPassword(legacy)
	if got := projectIniValue(dir, "DATABASE_URL"); got != bare {
		t.Errorf("ini DATABASE_URL = %q, want %q", got, bare)
	}
	if pw != "" && projectEnvValue(dir, "PGPASSWORD") != pw {
		t.Errorf(".env PGPASSWORD not split off the legacy DSN")
	}
	if dsnDatabase(bare) != "omni_legacy_named" {
		t.Errorf("dsnDatabase(%q) = %q", bare, dsnDatabase(bare))
	}
}

// TestRegistryProjectsAll_FindsWindowsHomeWithoutWSLEnv replays the
// systemd-user-unit failure: WSL_DISTRO_NAME and WSL_INTEROP are absent
// there, so env-based detection missed the Windows-home registry and
// `dev --all` exited with "pass project directories". Detection now comes
// from the filesystem, so the registry is found with both unset.
func TestRegistryProjectsAll_FindsWindowsHomeWithoutWSLEnv(t *testing.T) {
	for _, k := range []string{"WSL_DISTRO_NAME", "WSL_INTEROP"} {
		t.Setenv(k, "")
		if err := os.Unsetenv(k); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())

	mnt := t.TempDir()
	regDir := filepath.Join(mnt, "c", "Users", "dev", ".config", "omni")
	if err := os.MkdirAll(regDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(regDir, "projects"), []byte("/mnt/c/Users/dev/src/proj\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldMnt, oldWSL := wslMountRoot, isWSL
	t.Cleanup(func() { wslMountRoot, isWSL = oldMnt, oldWSL })
	wslMountRoot = mnt

	proc := t.TempDir()
	interop := filepath.Join(proc, "sys", "fs", "binfmt_misc")
	if err := os.MkdirAll(interop, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(interop, "WSLInterop"), []byte("enabled\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	isWSL = func() bool { return platform.IsWSLAt(proc) }
	got := registryProjectsAll()
	if len(got) != 1 || got[0] != "/mnt/c/Users/dev/src/proj" {
		t.Fatalf("registryProjectsAll on WSL (env unset) = %v, want the Windows-home entry", got)
	}

	isWSL = func() bool { return platform.IsWSLAt(t.TempDir()) }
	if got := registryProjectsAll(); len(got) != 0 {
		t.Errorf("registryProjectsAll off WSL = %v, want none", got)
	}
}
